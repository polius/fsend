//go:build !js

package webrtc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"

	"github.com/pion/webrtc/v4"
)

type nativePeer struct {
	pc       *webrtc.PeerConnection
	ready    chan *packetConn
	fail     chan error
	failOnce sync.Once
	mu       sync.Mutex
	conn     *packetConn
	sendMu   sync.Mutex
	exchange Exchange
	ctx      context.Context
}

func newNativePeer(ctx context.Context, opts Options, ex Exchange) (*nativePeer, error) {
	cfg := webrtc.Configuration{}
	if len(opts.ICEServers) > 0 {
		cfg.ICEServers = []webrtc.ICEServer{{URLs: append([]string(nil), opts.ICEServers...)}}
	}
	pc, err := webrtc.NewPeerConnection(cfg)
	if err != nil {
		return nil, err
	}
	p := &nativePeer{
		pc:       pc,
		ready:    make(chan *packetConn, 1),
		fail:     make(chan error, 1),
		exchange: ex,
		ctx:      ctx,
	}
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			p.mu.Lock()
			c := p.conn
			p.mu.Unlock()
			if c != nil {
				c.shutdown(errClosed)
			}
			p.signalFail(errClosed)
		}
	})
	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand == nil {
			return
		}
		raw, err := json.Marshal(cand.ToJSON())
		if err != nil {
			return
		}
		_ = p.sendSignal(Signal{Kind: "candidate", Candidate: raw})
	})
	return p, nil
}

func (p *nativePeer) sendSignal(sig Signal) error {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	return p.exchange.Send(p.ctx, sig)
}

func (p *nativePeer) signalFail(err error) {
	p.failOnce.Do(func() {
		select {
		case p.fail <- err:
		default:
		}
	})
}

func (p *nativePeer) bindDataChannel(dc *webrtc.DataChannel) {
	conn := newPacketConn(
		func(b []byte) error { return dc.Send(b) },
		func() error { return p.pc.Close() },
	)
	p.mu.Lock()
	p.conn = conn
	p.mu.Unlock()

	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		conn.push(append([]byte(nil), msg.Data...))
	})
	dc.OnClose(func() { conn.shutdown(errClosed) })
	dc.OnError(func(err error) { conn.shutdown(err) })
	open := func() {
		select {
		case p.ready <- conn:
		default:
		}
	}
	dc.OnOpen(open)
	if dc.ReadyState() == webrtc.DataChannelStateOpen {
		open()
	}
}

func waitNativeOpen(ctx context.Context, p *nativePeer, sigCh <-chan recvResult, handle func(Signal) error) (net.PacketConn, error) {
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

// Offer creates a WebRTC offer with the fsend DataChannel and returns the
// DataChannel as a PacketConn once the answer and ICE handshake open it.
func Offer(ctx context.Context, opts Options, ex Exchange) (net.PacketConn, error) {
	p, err := newNativePeer(ctx, opts, ex)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = p.pc.Close()
		}
	}()

	dc, err := p.pc.CreateDataChannel("fsend", nil)
	if err != nil {
		return nil, fmt.Errorf("create data channel: %w", err)
	}
	p.bindDataChannel(dc)

	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return nil, fmt.Errorf("create offer: %w", err)
	}
	if err := p.pc.SetLocalDescription(offer); err != nil {
		return nil, fmt.Errorf("set local offer: %w", err)
	}
	sdp := offer.SDP
	if local := p.pc.LocalDescription(); local != nil && local.SDP != "" {
		sdp = local.SDP
	}
	if err := p.sendSignal(Signal{Kind: "offer", SDP: sdp}); err != nil {
		return nil, fmt.Errorf("send offer: %w", err)
	}

	sigCh, stopPump := startRecvPump(ctx, ex)
	defer stopPump()

	var (
		remoteSet bool
		pending   []webrtc.ICECandidateInit
	)
	pc, err := waitNativeOpen(ctx, p, sigCh, func(sig Signal) error {
		switch sig.Kind {
		case "answer":
			if remoteSet {
				return nil
			}
			if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{
				Type: webrtc.SDPTypeAnswer,
				SDP:  sig.SDP,
			}); err != nil {
				return fmt.Errorf("set remote answer: %w", err)
			}
			remoteSet = true
			for _, cand := range pending {
				if err := p.pc.AddICECandidate(cand); err != nil {
					return fmt.Errorf("add remote candidate: %w", err)
				}
			}
			pending = nil
		case "candidate":
			if len(sig.Candidate) == 0 {
				return nil
			}
			var cand webrtc.ICECandidateInit
			if err := json.Unmarshal(sig.Candidate, &cand); err != nil {
				return fmt.Errorf("decode remote candidate: %w", err)
			}
			if !remoteSet {
				pending = append(pending, cand)
				return nil
			}
			if err := p.pc.AddICECandidate(cand); err != nil {
				return fmt.Errorf("add remote candidate: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	success = true
	return pc, nil
}

// Answer waits for a remote offer, answers it, and returns the opened
// DataChannel as a PacketConn.
func Answer(ctx context.Context, opts Options, ex Exchange) (net.PacketConn, error) {
	p, err := newNativePeer(ctx, opts, ex)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = p.pc.Close()
		}
	}()

	p.pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		p.bindDataChannel(dc)
	})

	sigCh, stopPump := startRecvPump(ctx, ex)
	defer stopPump()

	var pending []webrtc.ICECandidateInit
	// Wait for the offer first, buffering any candidates that trickled in.
	for {
		select {
		case r := <-sigCh:
			if r.err != nil {
				return nil, r.err
			}
			switch r.sig.Kind {
			case "offer":
				if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{
					Type: webrtc.SDPTypeOffer,
					SDP:  r.sig.SDP,
				}); err != nil {
					return nil, fmt.Errorf("set remote offer: %w", err)
				}
				goto gotOffer
			case "candidate":
				if len(r.sig.Candidate) > 0 {
					var cand webrtc.ICECandidateInit
					if err := json.Unmarshal(r.sig.Candidate, &cand); err != nil {
						return nil, fmt.Errorf("decode remote candidate: %w", err)
					}
					pending = append(pending, cand)
				}
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-p.fail:
			return nil, err
		}
	}

gotOffer:
	answer, err := p.pc.CreateAnswer(nil)
	if err != nil {
		return nil, fmt.Errorf("create answer: %w", err)
	}
	if err := p.pc.SetLocalDescription(answer); err != nil {
		return nil, fmt.Errorf("set local answer: %w", err)
	}
	sdp := answer.SDP
	if local := p.pc.LocalDescription(); local != nil && local.SDP != "" {
		sdp = local.SDP
	}
	if err := p.sendSignal(Signal{Kind: "answer", SDP: sdp}); err != nil {
		return nil, fmt.Errorf("send answer: %w", err)
	}
	for _, cand := range pending {
		if err := p.pc.AddICECandidate(cand); err != nil {
			return nil, fmt.Errorf("add remote candidate: %w", err)
		}
	}

	pc, err := waitNativeOpen(ctx, p, sigCh, func(sig Signal) error {
		if sig.Kind != "candidate" || len(sig.Candidate) == 0 {
			return nil
		}
		var cand webrtc.ICECandidateInit
		if err := json.Unmarshal(sig.Candidate, &cand); err != nil {
			return fmt.Errorf("decode remote candidate: %w", err)
		}
		if err := p.pc.AddICECandidate(cand); err != nil {
			return fmt.Errorf("add remote candidate: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	success = true
	return pc, nil
}
