package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/qrcode"
)

func TestRenderSendQRBlock(t *testing.T) {
	c, err := code.Generate()
	if err != nil {
		t.Fatalf("code.Generate: %v", err)
	}

	var offBuf bytes.Buffer
	renderSendQRBlock(&offBuf, &flags{qr: false}, c)
	if offBuf.Len() != 0 {
		t.Fatalf("expected empty output when --qr is false, got %d bytes", offBuf.Len())
	}

	var onBuf bytes.Buffer
	renderSendQRBlock(&onBuf, &flags{qr: true, local: true}, c)
	if onBuf.Len() == 0 {
		t.Fatal("expected non-empty QR block when --qr is true")
	}

	uri := qrcode.FormatQRPayload(c, "", true)
	gotCode, _, gotLocal, err := qrcode.ParseQRPayload(uri)
	if err != nil || gotCode != c || !gotLocal {
		t.Fatalf("ParseQRPayload(%q) = (%q, %v, %v)", uri, gotCode, gotLocal, err)
	}

	cmd := rootCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--qr", c})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--qr is a send-side flag") {
		t.Fatalf("expected send-side flag error for --qr on receive, got %v", err)
	}
}
