package signaling

import (
	"context"
	"errors"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
)

func TestClient_DeleteRemovesSlotImmediately(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	ctx := context.Background()
	created, err := sender.Create(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.Delete(ctx, created.SessionID, created.SenderToken); err != nil {
		t.Fatal(err)
	}
	if _, err := New(url, "test").Join(ctx, created.Code); !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Fatalf("Join after Delete: got %v, want ErrCodeNotFound", err)
	}
}

func TestClient_ReleaseRequeuesEpoch(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	receiver := New(url, "test")
	ctx := context.Background()
	created, err := sender.Create(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	joined, err := receiver.Join(ctx, created.Code)
	if err != nil {
		t.Fatal(err)
	}
	paired, err := sender.Wait(ctx, created.SessionID, created.SenderToken, created.Identity)
	if err != nil || paired.State != "paired" {
		t.Fatalf("Wait: %+v, %v", paired, err)
	}
	if err := sender.Release(ctx, created.SessionID, created.SenderToken, joined.Epoch); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// The old receiver token is invalid and the new epoch has a fresh challenge.
	if _, err := receiver.PullSignals(ctx, joined.SessionID, joined.ReceiverToken, 0); !errors.Is(err, fserrors.ErrSessionConflict) {
		t.Fatalf("old receiver token after release = %v, want ErrSessionConflict", err)
	}
	joined2, err := New(url, "test").Join(ctx, created.Code)
	if err != nil {
		t.Fatalf("Join next epoch: %v", err)
	}
	if joined2.Epoch != joined.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", joined2.Epoch, joined.Epoch+1)
	}
}
