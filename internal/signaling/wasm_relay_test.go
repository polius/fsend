package signaling_test

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
)

func TestCheckAuthAndRelayWSTicket(t *testing.T) {
	const serverPw = "test-browser-relay-password-1234"

	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer func() { _ = udpConn.Close() }()

	relayCtx, relayCancel := context.WithCancel(context.Background())
	defer relayCancel()
	relaySrv := relay.NewServer(udpConn, relay.ServerConfig{})
	go func() { _ = relaySrv.Run(relayCtx) }()

	udpPort := udpConn.LocalAddr().(*net.UDPAddr).Port
	srv := server.New(server.Config{
		ServerVersion:  "1.24.1",
		ServerPassword: serverPw,
	}).WithRelay(relaySrv, udpPort)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	unauth := signaling.New(ts.URL, "1.24.1").WithPassword("wrong-password")
	if _, err := unauth.CheckAuth(ctx); !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("CheckAuth with wrong password = %v, want ErrServerAuthRequired", err)
	}

	authed := signaling.New(ts.URL, "1.24.1").WithPassword(serverPw)
	checkResp, err := authed.CheckAuth(ctx)
	if err != nil {
		t.Fatalf("CheckAuth: %v", err)
	}
	if !checkResp.Authenticated || !checkResp.PasswordRequired {
		t.Fatalf("unexpected CheckAuth response: %+v", checkResp)
	}

	created, err := authed.Create(ctx, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	alloc, err := authed.AllocateRelay(ctx, created.SessionID, created.RoleToken)
	if err != nil {
		t.Fatalf("AllocateRelay: %v", err)
	}
	if alloc.WSTicket == "" {
		t.Fatal("expected non-empty WSTicket in RelayAllocateResponse")
	}

	tok, err := relay.ParseToken(alloc.SessionToken)
	if err != nil {
		t.Fatalf("ParseToken: %v", err)
	}

	wsURL, _ := authed.RelayWSEndpoint(created.SessionID, created.RoleToken)
	subprotos := []string{relay.WSSubprotocol, relay.WSTicketSubprotocolPrefix + alloc.WSTicket}
	link, err := relay.ConnectWSWithSubprotocols(ctx, wsURL, nil, subprotos)
	if err != nil {
		t.Fatalf("ConnectWSWithSubprotocols: %v", err)
	}
	rc, err := link.Register(ctx, tok, relay.PeerIDFor(created.RoleToken))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	_ = rc.Close()

	if replay, err := relay.ConnectWSWithSubprotocols(ctx, wsURL, nil, subprotos); err == nil {
		replay.Close()
		t.Fatal("expected single-use ws_ticket replay to fail")
	}
}
