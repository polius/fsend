//go:build !js

package webrtc

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/wire"
)

type memExchange struct {
	sendCh chan<- Signal
	recvCh <-chan Signal
	mu     sync.Mutex
}

func newMemPair() (*memExchange, *memExchange) {
	aToB := make(chan Signal, 64)
	bToA := make(chan Signal, 64)
	return &memExchange{sendCh: aToB, recvCh: bToA}, &memExchange{sendCh: bToA, recvCh: aToB}
}

func (e *memExchange) Send(ctx context.Context, sig Signal) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case e.sendCh <- sig:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *memExchange) Recv(ctx context.Context) (Signal, error) {
	select {
	case sig := <-e.recvCh:
		return sig, nil
	case <-ctx.Done():
		return Signal{}, ctx.Err()
	}
}

func dataChannelPair(t *testing.T, ctx context.Context) (net.PacketConn, net.PacketConn) {
	t.Helper()
	offerEx, answerEx := newMemPair()

	type answerResult struct {
		conn net.PacketConn
		err  error
	}
	answerCh := make(chan answerResult, 1)
	go func() {
		c, err := Answer(ctx, Options{}, answerEx)
		answerCh <- answerResult{c, err}
	}()

	offerConn, err := Offer(ctx, Options{}, offerEx)
	if err != nil {
		t.Fatalf("Offer: %v", err)
	}
	res := <-answerCh
	if res.err != nil {
		_ = offerConn.Close()
		t.Fatalf("Answer: %v", res.err)
	}
	return offerConn, res.conn
}

func TestDataChannelConn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	offerConn, answerConn := dataChannelPair(t, ctx)
	defer offerConn.Close()
	defer answerConn.Close()

	msg := []byte("hello over webrtc datachannel")
	if _, err := offerConn.WriteTo(msg, nil); err != nil {
		t.Fatalf("offer WriteTo: %v", err)
	}
	buf := make([]byte, 2048)
	_ = answerConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _, err := answerConn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("answer ReadFrom: %v", err)
	}
	if !bytes.Equal(buf[:n], msg) {
		t.Fatalf("got %q, want %q", buf[:n], msg)
	}

	reply := []byte("reply over webrtc datachannel")
	if _, err := answerConn.WriteTo(reply, nil); err != nil {
		t.Fatalf("answer WriteTo: %v", err)
	}
	_ = offerConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _, err = offerConn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("offer ReadFrom: %v", err)
	}
	if !bytes.Equal(buf[:n], reply) {
		t.Fatalf("got %q, want %q", buf[:n], reply)
	}
}

func TestQUICTransferOverDataChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	offerConn, answerConn := dataChannelPair(t, ctx)
	defer offerConn.Close()
	defer answerConn.Close()

	const secret = "webrtc-quic-test-code"
	sendTr := quicconn.NewTransport(offerConn)
	defer sendTr.Close()
	tlsCfg, err := quicconn.SenderTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	qln, err := sendTr.Listen(tlsCfg, quicconn.QuicConfig())
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ln := quicconn.NewListener(qln, secret)
	defer ln.Close()

	sendRes := make(chan error, 1)
	go func() {
		res, err := ln.Accept(ctx)
		if err != nil {
			sendRes <- err
			return
		}
		defer res.Close()
		sendRes <- transfer.Send(ctx, &res.Streams, transfer.SendOptions{
			Hostname: "webrtc-test",
			Mode:     wire.ModeStream,
			Stream:   strings.NewReader("hello over quic-in-webrtc"),
			IsText:   true,
		})
	}()

	recvTr := quicconn.NewTransport(answerConn)
	defer recvTr.Close()
	qc, err := recvTr.Dial(ctx, relay.SyntheticPeer, quicconn.ReceiverTLSConfig(), quicconn.QuicConfig())
	if err != nil {
		t.Fatalf("QUIC dial: %v", err)
	}
	res, err := quicconn.ReceiverHandshakeOver(ctx, recvTr, qc, secret)
	if err != nil {
		t.Fatalf("ReceiverHandshakeOver: %v", err)
	}
	defer res.Close()
	var sink bytes.Buffer
	if err := transfer.Recv(ctx, &res.Streams, transfer.RecvOptions{Sink: &sink}); err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if err := <-sendRes; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got, want := sink.String(), "hello over quic-in-webrtc"; got != want {
		t.Fatalf("received %q, want %q", got, want)
	}
}
