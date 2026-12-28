package qrcode

import (
	"strings"
	"testing"

	"github.com/polius/fsend/internal/code"
)

func TestEncodeAndParsePayload(t *testing.T) {
	c, err := code.Generate()
	if err != nil {
		t.Fatalf("code.Generate: %v", err)
	}
	uri := FormatQRPayload(c, "relay.example.com:443", false)
	gotCode, gotSrv, gotLocal, err := ParseQRPayload(uri)
	if err != nil {
		t.Fatalf("ParseQRPayload: %v", err)
	}
	if gotCode != c || gotSrv != "relay.example.com:443" || gotLocal {
		t.Fatalf("got (%q, %q, %v), want (%q, relay.example.com:443, false)", gotCode, gotSrv, gotLocal, c)
	}

	localURI := FormatQRPayload(c, "", true)
	locCode, locSrv, locOnly, err := ParseQRPayload(localURI)
	if err != nil || locCode != c || locSrv != "" || !locOnly {
		t.Fatalf("ParseQRPayload(local): got (%q, %q, %v, %v)", locCode, locSrv, locOnly, err)
	}

	webURL := "https://relay.example.com/#" + c
	webCode, webSrv, webLocal, err := ParseQRPayload(webURL)
	if err != nil || webCode != c || webSrv != "relay.example.com" || webLocal {
		t.Fatalf("ParseQRPayload(web): got (%q, %q, %v, %v)", webCode, webSrv, webLocal, err)
	}

	httpURL := "http://10.0.0.5:8080/#" + c
	httpCode, httpSrv, httpLocal, err := ParseQRPayload(httpURL)
	if err != nil || httpCode != c || httpSrv != "http://10.0.0.5:8080" || httpLocal {
		t.Fatalf("ParseQRPayload(http): got (%q, %q, %v, %v)", httpCode, httpSrv, httpLocal, err)
	}

	cliCmd := "fsend --server relay.example.com:443 " + c
	cliCode, cliSrv, cliLocal, err := ParseQRPayload(cliCmd)
	if err != nil || cliCode != c || cliSrv != "relay.example.com:443" || cliLocal {
		t.Fatalf("ParseQRPayload(cli): got (%q, %q, %v, %v)", cliCode, cliSrv, cliLocal, err)
	}

	grid, err := EncodeQRMatrix(uri)
	if err != nil {
		t.Fatalf("EncodeQRMatrix: %v", err)
	}
	if len(grid) != 33 {
		t.Fatalf("grid size = %d, want 33 (QR Version 4)", len(grid))
	}
	lines := RenderTerminalLines(grid, true)
	if len(lines) == 0 || !strings.Contains(lines[0], "\x1b[30;47m") {
		t.Fatalf("expected ANSI black-on-white QR terminal lines, got %d lines", len(lines))
	}
	plainLines := RenderTerminalLines(grid, false)
	if len(plainLines) != len(lines) {
		t.Fatalf("plain line count %d != color line count %d", len(plainLines), len(lines))
	}
}
