package webrtc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
)

// handshakePeer is the small platform-specific surface (browser JS or pion)
// that the shared Offer/Answer state machine drives.
type handshakePeer interface {
	createDataChannel() error
	listenDataChannel() error
	localOffer() (string, error)
	localAnswer() (string, error)
	setRemoteOffer(sdp string) error
	setRemoteAnswer(sdp string) error
	addRemoteCandidate(raw json.RawMessage) error
	sendSignal(Signal) error
	readyCh() <-chan *packetConn
	failCh() <-chan error
	close() error
}

func waitOpen(ctx context.Context, p handshakePeer, sigCh <-chan recvResult, handle func(Signal) error) (net.PacketConn, error) {
	for {
		select {
		case c := <-p.readyCh():
			return c, nil
		case err := <-p.failCh():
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
// opened DataChannel as a PacketConn once the answer and ICE handshake open it.
func Offer(ctx context.Context, opts Options, ex Exchange) (net.PacketConn, error) {
	p, err := newPeer(ctx, opts, ex)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = p.close()
		}
	}()

	if err := p.createDataChannel(); err != nil {
		return nil, err
	}
	sdp, err := p.localOffer()
	if err != nil {
		return nil, err
	}
	if err := p.sendSignal(Signal{Kind: "offer", SDP: sdp}); err != nil {
		return nil, fmt.Errorf("send offer: %w", err)
	}

	sigCh, stopPump := startRecvPump(ctx, ex)
	defer stopPump()

	var (
		remoteSet bool
		pending   []json.RawMessage
	)
	conn, err := waitOpen(ctx, p, sigCh, func(sig Signal) error {
		switch sig.Kind {
		case "answer":
			if remoteSet {
				return nil
			}
			if err := p.setRemoteAnswer(sig.SDP); err != nil {
				return err
			}
			remoteSet = true
			for _, raw := range pending {
				if err := p.addRemoteCandidate(raw); err != nil {
					return err
				}
			}
			pending = nil
		case "candidate":
			if !remoteSet {
				if len(sig.Candidate) > 0 {
					pending = append(pending, sig.Candidate)
				}
				return nil
			}
			if err := p.addRemoteCandidate(sig.Candidate); err != nil {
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
	p, err := newPeer(ctx, opts, ex)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = p.close()
		}
	}()

	if err := p.listenDataChannel(); err != nil {
		return nil, err
	}

	sigCh, stopPump := startRecvPump(ctx, ex)
	defer stopPump()

	var pending []json.RawMessage
	for {
		select {
		case r := <-sigCh:
			if r.err != nil {
				return nil, r.err
			}
			switch r.sig.Kind {
			case "offer":
				if err := p.setRemoteOffer(r.sig.SDP); err != nil {
					return nil, err
				}
				goto gotOffer
			case "candidate":
				if len(r.sig.Candidate) > 0 {
					pending = append(pending, r.sig.Candidate)
				}
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-p.failCh():
			return nil, err
		}
	}

gotOffer:
	sdp, err := p.localAnswer()
	if err != nil {
		return nil, err
	}
	if err := p.sendSignal(Signal{Kind: "answer", SDP: sdp}); err != nil {
		return nil, fmt.Errorf("send answer: %w", err)
	}
	for _, raw := range pending {
		if err := p.addRemoteCandidate(raw); err != nil {
			return nil, err
		}
	}

	conn, err := waitOpen(ctx, p, sigCh, func(sig Signal) error {
		if sig.Kind != "candidate" {
			return nil
		}
		return p.addRemoteCandidate(sig.Candidate)
	})
	if err != nil {
		return nil, err
	}
	success = true
	return conn, nil
}
