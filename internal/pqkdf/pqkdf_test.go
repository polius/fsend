//go:build v5

package pqkdf

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"testing"
)

func TestLV(t *testing.T) {
	if got := LV(nil); !bytes.Equal(got, []byte{0, 0}) {
		t.Fatalf("LV(nil) = %x", got)
	}
	if got := LV([]byte{1, 2}); !bytes.Equal(got, []byte{0, 2, 1, 2}) {
		t.Fatalf("LV({1,2}) = %x", got)
	}
	if got := LVCat([]byte{1}, []byte{2, 3}); !bytes.Equal(got, []byte{0, 1, 1, 0, 2, 2, 3}) {
		t.Fatalf("LVCat = %x", got)
	}
}

func TestTHFraming(t *testing.T) {
	dst := []byte{0x01, 0x02}
	fields := [][]byte{{0x03}, {0x04, 0x05}}
	got := TH(dst, "X", fields...)

	salt := Concat(dst, []byte("TH-X"))
	ikm := LVCat(fields...)
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	want := mac.Sum(nil)
	if !bytes.Equal(got, want) {
		t.Fatalf("TH = %x, want %x", got, want)
	}
}

func TestLVRejectsLongField(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("LV accepted a field longer than 65535 bytes")
		}
	}()
	LV(make([]byte, 1<<16))
}
