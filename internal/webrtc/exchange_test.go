//go:build !js

package webrtc

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
)

func TestSignalingExchangeOfferAnswer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(server.Config{Logger: logger})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	senderSig := signaling.New(ts.URL, "test")
	created, err := senderSig.Create(ctx, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	receiverSig := signaling.New(ts.URL, "test")
	joined, err := receiverSig.Join(ctx, created.Code)
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	senderEx := NewSignalingExchange(senderSig, created.SessionID, created.RoleToken)
	receiverEx := NewSignalingExchange(receiverSig, joined.SessionID, joined.RoleToken)

	type answerResult struct {
		conn net.PacketConn
		err  error
	}
	answerCh := make(chan answerResult, 1)
	go func() {
		c, err := Answer(ctx, Options{}, senderEx)
		answerCh <- answerResult{c, err}
	}()
	offerConn, err := Offer(ctx, Options{}, receiverEx)
	if err != nil {
		t.Fatalf("Offer: %v", err)
	}
	defer offerConn.Close()
	res := <-answerCh
	if res.err != nil {
		t.Fatalf("Answer: %v", res.err)
	}
	answerConn := res.conn
	defer answerConn.Close()

	if _, err := offerConn.WriteTo([]byte("via signal mailbox"), nil); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	_ = answerConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, _, err := answerConn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if !bytes.Equal(buf[:n], []byte("via signal mailbox")) {
		t.Fatalf("got %q", buf[:n])
	}
}
