package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func signalRequest(t *testing.T, method, url, token string, body any) *http.Response {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		rdr = bytes.NewReader(mustJSON(t, body))
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(ProtocolHeader, "4")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestSignalMailbox(t *testing.T) {
	srv := newTestServer(t)
	cr := createSession(t, srv.URL, testSlot)

	jresp := postJSON(t, srv.URL+"/v1/session/"+testSlot+"/join", JoinSessionRequest{})
	defer jresp.Body.Close()
	if jresp.StatusCode != http.StatusOK {
		t.Fatalf("join status = %d", jresp.StatusCode)
	}
	var joined JoinSessionResponse
	if err := json.NewDecoder(jresp.Body).Decode(&joined); err != nil {
		t.Fatal(err)
	}

	base := srv.URL + "/v1/session/" + cr.SessionID + "/signal"
	resp := signalRequest(t, http.MethodPost, base, cr.RoleToken, SignalPushRequest{Payload: `{"kind":"offer"}`})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("push status = %d, want 204", resp.StatusCode)
	}

	resp = signalRequest(t, http.MethodGet, base+"?since=0", joined.RoleToken, nil)
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("pull status = %d", resp.StatusCode)
	}
	var pull SignalPullResponse
	if err := json.NewDecoder(resp.Body).Decode(&pull); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(pull.Messages) != 1 || pull.Messages[0] != `{"kind":"offer"}` || pull.NextSince != 1 {
		t.Fatalf("pull = %+v", pull)
	}

	// The other direction is independent.
	resp = signalRequest(t, http.MethodPost, base, joined.RoleToken, SignalPushRequest{Payload: "answer"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("reverse push status = %d", resp.StatusCode)
	}
	resp = signalRequest(t, http.MethodGet, base+"?since=0", cr.RoleToken, nil)
	if err := json.NewDecoder(resp.Body).Decode(&pull); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(pull.Messages) != 1 || pull.Messages[0] != "answer" {
		t.Fatalf("reverse pull = %+v", pull)
	}

	// Auth: third party and missing token are refused.
	bad := signalRequest(t, http.MethodPost, base, "", SignalPushRequest{Payload: "x"})
	bad.Body.Close()
	if bad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated push = %d, want 401", bad.StatusCode)
	}
	bad = signalRequest(t, http.MethodGet, base+"?since=0", "", nil)
	bad.Body.Close()
	if bad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated pull = %d, want 401", bad.StatusCode)
	}

	// Bounds.
	big := strings.Repeat("x", maxSignalPayloadBytes+1)
	resp = signalRequest(t, http.MethodPost, base, cr.RoleToken, SignalPushRequest{Payload: big})
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized payload status = %d, want 413", resp.StatusCode)
	}
	for i := len(pull.Messages); i < maxSignalsPerSide; i++ {
		r := signalRequest(t, http.MethodPost, base, cr.RoleToken, SignalPushRequest{Payload: "x"})
		r.Body.Close()
		if r.StatusCode != http.StatusNoContent {
			t.Fatalf("fill push %d status = %d", i, r.StatusCode)
		}
	}
	resp = signalRequest(t, http.MethodPost, base, cr.RoleToken, SignalPushRequest{Payload: "x"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("full queue status = %d, want 413", resp.StatusCode)
	}
}

func TestSignalMailboxUnknownSession(t *testing.T) {
	srv := newTestServer(t)
	resp := signalRequest(t, http.MethodPost, srv.URL+"/v1/session/nope/signal", "token", SignalPushRequest{Payload: "x"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown session status = %d, want 404", resp.StatusCode)
	}
}
