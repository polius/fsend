package quicconn

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// A zero-length framed PAKE message must be rejected, not fed into the
// PAKE.
func TestReadFramed_RejectsEmptyFrame(t *testing.T) {
	var hdr [2]byte
	binary.BigEndian.PutUint16(hdr[:], 0)
	_, err := readFramed(bytes.NewReader(hdr[:]), maxPakeMsgLen)
	if !errors.Is(err, ErrMalformedPake) {
		t.Fatalf("empty frame: err = %v, want ErrMalformedPake", err)
	}
}
