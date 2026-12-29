//go:build js && wasm

package webrtc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"syscall/js"
)

type jsPeer struct {
	pc       js.Value
	exchange Exchange
	ready    chan *packetConn
	fail     chan error
	failOnce sync.Once
	mu       sync.Mutex
	conn     *packetConn
	dc       js.Value
	hasDC    bool
	funcs    []js.Func
	outbox   chan Signal
	outCtx   context.Context
	outStop  context.CancelFunc
	closed   sync.Once
}

func jsError(v js.Value) error {
	if v.Type() == js.TypeObject {
		msg := v.Get("message")
		if msg.Type() == js.TypeString && msg.String() != "" {
			return fmt.Errorf("webrtc: %s", msg.String())
		}
	}
	return fmt.Errorf("webrtc: %v", v)
}

func awaitPromise(p js.Value) (js.Value, error) {
	ch := make(chan struct {
		val js.Value
		err error
	}, 1)
	var onOK, onErr js.Func
	onOK = js.FuncOf(func(_ js.Value, args []js.Value) any {
		val := js.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		select {
		case ch <- struct {
			val js.Value
			err error
		}{val: val}:
		default:
		}
		return nil
	})
	onErr = js.FuncOf(func(_ js.Value, args []js.Value) any {
		err := fmt.Errorf("webrtc: promise rejected")
		if len(args) > 0 {
			err = jsError(args[0])
		}
		select {
		case ch <- struct {
			val js.Value
			err error
		}{err: err}:
		default:
		}
		return nil
	})
	p.Call("then", onOK, onErr)
	res := <-ch
	onOK.Release()
	onErr.Release()
	return res.val, res.err
}

func jsCallSafe(fn js.Value, method string, args ...any) (val js.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("webrtc: %s: %v", method, r)
		}
	}()
	return fn.Call(method, args...), nil
}

func jsNewSafe(ctor js.Value, args ...any) (val js.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("webrtc: construct: %v", r)
		}
	}()
	return ctor.New(args...), nil
}

func callPromise(fn js.Value, method string, args ...any) (js.Value, error) {
	v, err := jsCallSafe(fn, method, args...)
	if err != nil {
		return js.Value{}, err
	}
	return awaitPromise(v)
}

var jsSafeSend js.Value

func init() {
	jsSafeSend = js.Global().Get("Function").New(
		"dc", "pc", "arr",
		"if (!dc || dc.readyState !== 'open') return 'closed';"+
			" if (!pc || pc.__fsendClosed || pc.connectionState === 'closed' || pc.connectionState === 'failed') return 'closed';"+
			" try { dc.send(arr); return ''; } catch (e) { return 'send failed: ' + (e && e.message || e); }",
	)
}

func safeDataChannelSend(dc, pc js.Value, data js.Value) error {
	// RTCDataChannel.send can throw (notably WebKit after close or under
	// backpressure). Catch inside JS so syscall/js does not surface the
	// exception as an uncaught page error.
	msg := jsSafeSend.Invoke(dc, pc, data)
	if msg.Type() == js.TypeString && msg.String() != "" {
		if msg.String() == "closed" {
			return errClosed
		}
		return fmt.Errorf("webrtc: %s", msg.String())
	}
	return nil
}

func newJSPeer(parent context.Context, opts Options, ex Exchange) (*jsPeer, error) {
	cfg := js.Global().Get("Object").New()
	if len(opts.ICEServers) > 0 {
		arr := js.Global().Get("Array").New(len(opts.ICEServers))
		for i, url := range opts.ICEServers {
			srv := js.Global().Get("Object").New()
			srv.Set("urls", url)
			arr.SetIndex(i, srv)
		}
		cfg.Set("iceServers", arr)
	}
	ctor := js.Global().Get("RTCPeerConnection")
	if ctor.Type() != js.TypeFunction {
		return nil, fmt.Errorf("webrtc: RTCPeerConnection is not available")
	}
	pc, err := jsNewSafe(ctor, cfg)
	if err != nil {
		return nil, err
	}
	outCtx, outStop := context.WithCancel(parent)
	p := &jsPeer{
		pc:       pc,
		exchange: ex,
		ready:    make(chan *packetConn, 1),
		fail:     make(chan error, 1),
		outbox:   make(chan Signal, 64),
		outCtx:   outCtx,
		outStop:  outStop,
	}

	p.keep(js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) == 0 {
			return nil
		}
		cand := args[0].Get("candidate")
		if cand.Type() == js.TypeNull || cand.Type() == js.TypeUndefined {
			return nil
		}
		raw := js.Global().Get("JSON").Call("stringify", cand.Call("toJSON")).String()
		p.enqueueSignal(Signal{Kind: "candidate", Candidate: json.RawMessage(raw)})
		return nil
	}))
	pc.Set("onicecandidate", p.funcs[len(p.funcs)-1])

	p.keep(js.FuncOf(func(_ js.Value, _ []js.Value) any {
		state := p.pc.Get("connectionState").String()
		if state == "failed" || state == "closed" {
			p.mu.Lock()
			c := p.conn
			p.mu.Unlock()
			if c != nil {
				c.shutdown(errClosed)
			}
			p.signalFail(errClosed)
		}
		return nil
	}))
	pc.Set("onconnectionstatechange", p.funcs[len(p.funcs)-1])

	go p.outboxLoop()
	return p, nil
}

func (p *jsPeer) keep(fn js.Func) {
	p.funcs = append(p.funcs, fn)
}

func (p *jsPeer) enqueueSignal(sig Signal) {
	select {
	case p.outbox <- sig:
	case <-p.outCtx.Done():
	default:
	}
}

func (p *jsPeer) outboxLoop() {
	for {
		select {
		case <-p.outCtx.Done():
			return
		case sig := <-p.outbox:
			if err := p.exchange.Send(p.outCtx, sig); err != nil {
				if p.outCtx.Err() == nil {
					p.signalFail(err)
				}
			}
		}
	}
}

func (p *jsPeer) signalFail(err error) {
	p.failOnce.Do(func() {
		select {
		case p.fail <- err:
		default:
		}
	})
}

func (p *jsPeer) close() error {
	p.closed.Do(func() {
		p.outStop()
		p.mu.Lock()
		c := p.conn
		dc := p.dc
		hasDC := p.hasDC
		funcs := append([]js.Func(nil), p.funcs...)
		p.funcs = nil
		p.mu.Unlock()
		// Detach JS handlers before releasing their Go callbacks; otherwise
		// late ICE/connection events after close hit released functions.
		p.pc.Set("__fsendClosed", true)
		p.pc.Set("onicecandidate", js.Null())
		p.pc.Set("onconnectionstatechange", js.Null())
		p.pc.Set("ondatachannel", js.Null())
		if hasDC {
			dc.Set("onmessage", js.Null())
			dc.Set("onopen", js.Null())
			dc.Set("onclose", js.Null())
			dc.Set("onerror", js.Null())
		}
		if c != nil {
			c.shutdown(errClosed)
		}
		_, _ = jsCallSafe(p.pc, "close")
		for _, fn := range funcs {
			fn.Release()
		}
	})
	return nil
}

func (p *jsPeer) bindDataChannel(dc js.Value) {
	dc.Set("binaryType", "arraybuffer")
	conn := newPacketConn(
		func(b []byte) error {
			arr := js.Global().Get("Uint8Array").New(len(b))
			js.CopyBytesToJS(arr, b)
			return safeDataChannelSend(dc, p.pc, arr)
		},
		func() error { return p.close() },
	)
	p.mu.Lock()
	p.conn = conn
	p.dc = dc
	p.hasDC = true
	p.mu.Unlock()

	msgFn := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) == 0 {
			return nil
		}
		data := args[0].Get("data")
		if data.Type() == js.TypeString {
			return nil
		}
		u8 := js.Global().Get("Uint8Array").New(data)
		buf := make([]byte, u8.Get("length").Int())
		js.CopyBytesToGo(buf, u8)
		conn.push(buf)
		return nil
	})
	closeFn := js.FuncOf(func(_ js.Value, _ []js.Value) any {
		conn.shutdown(errClosed)
		return nil
	})
	errFn := js.FuncOf(func(_ js.Value, _ []js.Value) any {
		conn.shutdown(errClosed)
		return nil
	})
	openFn := js.FuncOf(func(_ js.Value, _ []js.Value) any {
		select {
		case p.ready <- conn:
		default:
		}
		return nil
	})
	p.mu.Lock()
	p.keep(msgFn)
	p.keep(closeFn)
	p.keep(errFn)
	p.keep(openFn)
	p.mu.Unlock()
	dc.Set("onmessage", msgFn)
	dc.Set("onclose", closeFn)
	dc.Set("onerror", errFn)
	dc.Set("onopen", openFn)
	if dc.Get("readyState").String() == "open" {
		select {
		case p.ready <- conn:
		default:
		}
	}
}

func waitJSReady(ctx context.Context, p *jsPeer, sigCh <-chan recvResult, handle func(Signal) error) (net.PacketConn, error) {
	for {
		select {
		case c := <-p.ready:
			return c, nil
		case err := <-p.fail:
			return nil, err
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-sigCh:
			if r.err != nil {
				return nil, r.err
			}
			if err := handle(r.sig); err != nil {
				return nil, err
			}
		}
	}
}

func parseCandidate(raw json.RawMessage) (js.Value, error) {
	if len(raw) == 0 {
		return js.Value{}, fmt.Errorf("empty candidate")
	}
	return js.Global().Get("JSON").Call("parse", string(raw)), nil
}

// Offer creates a WebRTC offer with the fsend DataChannel and returns the
// opened DataChannel as a PacketConn.
func Offer(ctx context.Context, opts Options, ex Exchange) (net.PacketConn, error) {
	p, err := newJSPeer(ctx, opts, ex)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = p.close()
		}
	}()

	dc, err := jsCallSafe(p.pc, "createDataChannel", "fsend")
	if err != nil {
		return nil, err
	}
	p.bindDataChannel(dc)

	offer, err := callPromise(p.pc, "createOffer")
	if err != nil {
		return nil, err
	}
	if _, err := callPromise(p.pc, "setLocalDescription", offer); err != nil {
		return nil, err
	}
	sdp := offer.Get("sdp")
	if local := p.pc.Get("localDescription"); local.Type() == js.TypeObject {
		if s := local.Get("sdp"); s.Type() == js.TypeString && s.String() != "" {
			sdp = s
		}
	}
	p.enqueueSignal(Signal{Kind: "offer", SDP: sdp.String()})

	sigCh, stopPump := startRecvPump(ctx, ex)
	defer stopPump()

	var (
		remoteSet bool
		pending   []js.Value
	)
	conn, err := waitJSReady(ctx, p, sigCh, func(sig Signal) error {
		switch sig.Kind {
		case "answer":
			if remoteSet {
				return nil
			}
			desc := js.Global().Get("Object").New()
			desc.Set("type", "answer")
			desc.Set("sdp", sig.SDP)
			if _, err := callPromise(p.pc, "setRemoteDescription", desc); err != nil {
				return err
			}
			remoteSet = true
			for _, cand := range pending {
				if _, err := callPromise(p.pc, "addIceCandidate", cand); err != nil {
					return err
				}
			}
			pending = nil
		case "candidate":
			cand, err := parseCandidate(sig.Candidate)
			if err != nil {
				return err
			}
			if !remoteSet {
				pending = append(pending, cand)
				return nil
			}
			if _, err := callPromise(p.pc, "addIceCandidate", cand); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	success = true
	return conn, nil
}

// Answer waits for a remote offer, answers it, and returns the opened
// DataChannel as a PacketConn.
func Answer(ctx context.Context, opts Options, ex Exchange) (net.PacketConn, error) {
	p, err := newJSPeer(ctx, opts, ex)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = p.close()
		}
	}()

	onDC := js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) > 0 {
			p.bindDataChannel(args[0].Get("channel"))
		}
		return nil
	})
	p.mu.Lock()
	p.keep(onDC)
	p.mu.Unlock()
	p.pc.Set("ondatachannel", onDC)

	sigCh, stopPump := startRecvPump(ctx, ex)
	defer stopPump()

	var pending []js.Value
	for {
		select {
		case r := <-sigCh:
			if r.err != nil {
				return nil, r.err
			}
			switch r.sig.Kind {
			case "offer":
				desc := js.Global().Get("Object").New()
				desc.Set("type", "offer")
				desc.Set("sdp", r.sig.SDP)
				if _, err := callPromise(p.pc, "setRemoteDescription", desc); err != nil {
					return nil, err
				}
				goto gotOffer
			case "candidate":
				cand, err := parseCandidate(r.sig.Candidate)
				if err != nil {
					return nil, err
				}
				pending = append(pending, cand)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-p.fail:
			return nil, err
		}
	}

gotOffer:
	answer, err := callPromise(p.pc, "createAnswer")
	if err != nil {
		return nil, err
	}
	if _, err := callPromise(p.pc, "setLocalDescription", answer); err != nil {
		return nil, err
	}
	sdp := answer.Get("sdp")
	if local := p.pc.Get("localDescription"); local.Type() == js.TypeObject {
		if s := local.Get("sdp"); s.Type() == js.TypeString && s.String() != "" {
			sdp = s
		}
	}
	p.enqueueSignal(Signal{Kind: "answer", SDP: sdp.String()})
	for _, cand := range pending {
		if _, err := callPromise(p.pc, "addIceCandidate", cand); err != nil {
			return nil, err
		}
	}

	conn, err := waitJSReady(ctx, p, sigCh, func(sig Signal) error {
		if sig.Kind != "candidate" {
			return nil
		}
		cand, err := parseCandidate(sig.Candidate)
		if err != nil {
			return err
		}
		if _, err := callPromise(p.pc, "addIceCandidate", cand); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	success = true
	return conn, nil
}
