package webrtc

import (
	"errors"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
)

func TestPacketConnSendFailureIsConnectFailed(t *testing.T) {
	pc := newPacketConn(
		func([]byte) error { return errors.New("sending payload data in non-established state: state=Closed") },
		nil,
	)
	_, err := pc.WriteTo([]byte("x"), nil)
	if !errors.Is(err, fserrors.ErrConnectFailed) {
		t.Fatalf("WriteTo error = %v, want ErrConnectFailed wrap", err)
	}
	pc.Close()
}
