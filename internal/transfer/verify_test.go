package transfer

import (
	"path/filepath"
	"testing"

	"github.com/polius/fsend/internal/wire"
)

// A successful receive reports the files it confirmed — BLAKE3 matches plus
// empty files, whose content is fixed by the zero-size entry — to the UI,
// and (when both sides speak CapVerifiedCount) back to the sender in the
// final ack.
func TestVerifiedCountReachesBothSides(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	writeFile(t, filepath.Join(src, "a.txt"), []byte("alpha"))
	writeFile(t, filepath.Join(src, "b.txt"), []byte("bravo"))
	writeFile(t, filepath.Join(src, "empty.txt"), nil)

	sources, err := Walk([]string{src}, nil, LinkPreserve)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	recvCount, sendCount := 0, 0
	sendErr, recvErr := runTransfer(t,
		SendOptions{Mode: wire.ModeFiles, Sources: sources,
			OnVerified: func(n int) { sendCount = n }},
		RecvOptions{TargetDir: dst,
			OnFileVerified: func(uint32) { recvCount++ }})
	if sendErr != nil || recvErr != nil {
		t.Fatalf("transfer = send %v, recv %v", sendErr, recvErr)
	}
	if recvCount != 3 {
		t.Errorf("receiver verified %d files, want 3 (two hashed, one empty)", recvCount)
	}
	if sendCount != 3 {
		t.Errorf("sender saw %d verified, want 3", sendCount)
	}
}

// An old receiver advertises no CapVerifiedCount, so the verified count
// stays local: the sender has no count to show and must not invent one.
func TestVerifiedCountOldReceiverDoesNotReport(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	writeFile(t, filepath.Join(src, "a.txt"), []byte("alpha"))

	sources, err := Walk([]string{src}, nil, LinkPreserve)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	recvCount, sendCount := 0, 0
	sendErr, recvErr := runTransfer(t,
		SendOptions{Mode: wire.ModeFiles, Sources: sources,
			OnVerified: func(n int) { sendCount = n }},
		RecvOptions{TargetDir: dst, withoutCaps: wire.CapVerifiedCount,
			OnFileVerified: func(uint32) { recvCount++ }})
	if sendErr != nil || recvErr != nil {
		t.Fatalf("transfer = send %v, recv %v", sendErr, recvErr)
	}
	if recvCount != 1 {
		t.Errorf("receiver verified %d files, want 1", recvCount)
	}
	if sendCount != 0 {
		t.Errorf("old receiver reported %d verified, want no count", sendCount)
	}
}
