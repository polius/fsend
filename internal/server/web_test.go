package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBrowserStaticServedWithoutPassword(t *testing.T) {
	srv := New(Config{ServerPassword: "s3cret"}).Handler()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	for _, tc := range []struct {
		name, path, wantType, wantBody string
	}{
		{"index", "/browser/", "text/html", "fsend"},
		{"wrapper", "/browser/fsend.js", "text/javascript", "createFSend"},
	} {
		resp, err := http.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", tc.name, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, tc.wantType) {
			t.Errorf("%s: content-type = %q, want %q", tc.name, ct, tc.wantType)
		}
		if !strings.Contains(string(body), tc.wantBody) {
			t.Errorf("%s: body does not contain %q", tc.name, tc.wantBody)
		}
	}

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(ts.URL + "/browser")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/browser/" {
		t.Errorf("redirect: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// The API itself stays password-gated.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/session", strings.NewReader(`{}`))
	apiResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated API status = %d, want 401", apiResp.StatusCode)
	}
}
