package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPeerBrowserPropagation(t *testing.T) {
	srv := newTestServer(t)
	resp := postJSON(t, srv.URL+"/v1/session", CreateSessionRequest{Slot: testSlot, Browser: true})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create status = %d", resp.StatusCode)
	}
	var cr CreateSessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		t.Fatal(err)
	}
	jresp := postJSON(t, srv.URL+"/v1/session/"+testSlot+"/join", JoinSessionRequest{Browser: false})
	defer jresp.Body.Close()
	if jresp.StatusCode != http.StatusOK {
		t.Fatalf("join status = %d", jresp.StatusCode)
	}
	var joined JoinSessionResponse
	if err := json.NewDecoder(jresp.Body).Decode(&joined); err != nil {
		t.Fatal(err)
	}
	if !joined.PeerBrowser {
		t.Fatal("receiver did not learn that the sender is a browser")
	}
	wresp := postJSONAuth(t, srv.URL+"/v1/session/"+testSlot+"/wait", WaitRequest{}, cr.RoleToken)
	defer wresp.Body.Close()
	if wresp.StatusCode != http.StatusOK {
		t.Fatalf("wait status = %d", wresp.StatusCode)
	}
	var waited WaitResponse
	if err := json.NewDecoder(wresp.Body).Decode(&waited); err != nil {
		t.Fatal(err)
	}
	if waited.PeerBrowser {
		t.Fatal("sender saw PeerBrowser true for a non-browser receiver")
	}
}

func TestCORSAllowsBrowserLibraryCrossOrigin(t *testing.T) {
	srv := New(Config{ServerPassword: "secret-password-1234"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodOptions, ts.URL+"/v1/session", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type,x-fsend-auth,x-fsend-protocol")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("allow-origin = %q", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Headers"); got != "content-type,x-fsend-auth,x-fsend-protocol" {
		t.Errorf("allow-headers = %q", got)
	}
}
