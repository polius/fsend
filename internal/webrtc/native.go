//go:build !js

package webrtc

import (
	"context"
	"encoding/json"
	"fmt"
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
	dc.OnError(func(err error) { conn.shutdown(fmt.Errorf("%w: %v", errClosed, err)) })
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

func newPeer(ctx context.Context, opts Options, ex Exchange) (handshakePeer, error) {
	return newNativePeer(ctx, opts, ex)
}

func (p *nativePeer) createDataChannel() error {
	dc, err := p.pc.CreateDataChannel("fsend", nil)
	if err != nil {
		return fmt.Errorf("create data channel: %w", err)
	}
	p.bindDataChannel(dc)
	return nil
}

func (p *nativePeer) listenDataChannel() error {
	p.pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		p.bindDataChannel(dc)
	})
	return nil
}

func (p *nativePeer) localOffer() (string, error) {
	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return "", fmt.Errorf("create offer: %w", err)
	}
	if err := p.pc.SetLocalDescription(offer); err != nil {
		return "", fmt.Errorf("set local offer: %w", err)
	}
	sdp := offer.SDP
	if local := p.pc.LocalDescription(); local != nil && local.SDP != "" {
		sdp = local.SDP
	}
	return sdp, nil
}

func (p *nativePeer) localAnswer() (string, error) {
	answer, err := p.pc.CreateAnswer(nil)
	if err != nil {
		return "", fmt.Errorf("create answer: %w", err)
	}
	if err := p.pc.SetLocalDescription(answer); err != nil {
		return "", fmt.Errorf("set local answer: %w", err)
	}
	sdp := answer.SDP
	if local := p.pc.LocalDescription(); local != nil && local.SDP != "" {
		sdp = local.SDP
	}
	return sdp, nil
}

func (p *nativePeer) setRemoteOffer(sdp string) error {
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp}); err != nil {
		return fmt.Errorf("set remote offer: %w", err)
	}
	return nil
}

func (p *nativePeer) setRemoteAnswer(sdp string) error {
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
		return fmt.Errorf("set remote answer: %w", err)
	}
	return nil
}

func (p *nativePeer) addRemoteCandidate(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var cand webrtc.ICECandidateInit
	if err := json.Unmarshal(raw, &cand); err != nil {
		return fmt.Errorf("decode remote candidate: %w", err)
	}
	if err := p.pc.AddICECandidate(cand); err != nil {
		return fmt.Errorf("add remote candidate: %w", err)
	}
	return nil
}

func (p *nativePeer) close() error                { return p.pc.Close() }
func (p *nativePeer) readyCh() <-chan *packetConn { return p.ready }
func (p *nativePeer) failCh() <-chan error        { return p.fail }
