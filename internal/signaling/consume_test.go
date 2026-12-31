package signaling

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
)

// With room collisions there is no room-level tombstone: consuming a
// session removes it, and a late receiver asking for the same room reads
// as "no sender" (E002) unless another sender is still waiting in that
// room.
func TestClient_Consume_LateRoomLookupNotFound(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	ctx := context.Background()

	created, err := sender.Create(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.Consume(ctx, created.SessionID, created.RoleToken); err != nil {
		t.Fatalf("Consume: %v", err)
	}
	if _, err := New(url, "test").JoinRoom(ctx, created.Code); !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Fatalf("late JoinRoom: got %v, want ErrCodeNotFound", err)
	}
	// The same room can be registered again by a fresh sender; a room is
	// not a permanently consumed slot.
	if _, err := New(url, "test").Create(ctx, created.Code); err != nil {
		t.Fatalf("re-Create in the same room: %v", err)
	}
}

// A plain Delete leaves no state: the room reads as empty.
func TestClient_Delete_LeavesNoState(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	ctx := context.Background()
	created, err := sender.Create(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.Delete(ctx, created.SessionID, created.RoleToken); err != nil {
		t.Fatal(err)
	}
	if _, err := New(url, "test").JoinRoom(ctx, created.Code); !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Fatalf("JoinRoom after Delete: got %v, want ErrCodeNotFound", err)
	}
}

// A refused connection says so, instead of the old blanket "(timeout)".
func TestClient_RefusedNamesTheReason(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	_, err = New("http://"+addr, "test").JoinRoom(context.Background(), "abc-defg-jkm")
	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		t.Fatalf("got %v, want ErrServerUnreachable", err)
	}
	var ne *NetError
	if !errors.As(err, &ne) || ne.Reason != "connection refused" {
		t.Fatalf("reason = %v, want \"connection refused\"", err)
	}
}

// An untrusted certificate (captive portal, intercepting proxy) maps to
// its own error, not "unreachable".
func TestClient_UntrustedCertificate(t *testing.T) {
	ts := httptest.NewTLSServer(http.NotFoundHandler())
	defer ts.Close()
	_, err := New(ts.URL, "test").JoinRoom(context.Background(), "abc-defg-jkm")
	if !errors.Is(err, fserrors.ErrServerCertUntrusted) {
		t.Fatalf("got %v, want ErrServerCertUntrusted", err)
	}
}
