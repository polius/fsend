package signaling

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/server"
)

func mutatingProxy(t *testing.T, baseURL string, modify func(path string, body []byte) []byte) string {
	t.Helper()
	target, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if !strings.HasPrefix(resp.Request.URL.Path, "/v1/") {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		out := modify(resp.Request.URL.Path, body)
		resp.Body = io.NopCloser(strings.NewReader(string(out)))
		resp.ContentLength = int64(len(out))
		resp.Header.Del("Content-Length")
		return nil
	}
	ts := httptest.NewServer(proxy)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestClient_RejectsTamperedPeerBlobs(t *testing.T) {
	url, _ := setupServer(t)
	ctx := context.Background()

	t.Run("sender_blob_on_join", func(t *testing.T) {
		sender := New(url, "test")
		created, err := sender.Create(ctx, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		proxy := mutatingProxy(t, url, func(path string, body []byte) []byte {
			if path == "/v1/session/join" {
				var out server.JoinSessionResponse
				if json.Unmarshal(body, &out) == nil {
					out.SenderBlob.Signature = strings.Repeat("0", 2*protocol.SignatureSize)
					body, _ = json.Marshal(out)
				}
			}
			return body
		})
		_, err = New(proxy, "test").Join(ctx, created.Code)
		if !errors.Is(err, fserrors.ErrPeerAuthFailed) {
			t.Fatalf("Join with tampered sender blob = %v, want ErrPeerAuthFailed", err)
		}
	})

	t.Run("receiver_blob_on_wait", func(t *testing.T) {
		proxy := mutatingProxy(t, url, func(path string, body []byte) []byte {
			if strings.HasSuffix(path, "/wait") {
				var out server.WaitResponse
				if json.Unmarshal(body, &out) == nil && out.ReceiverBlob != nil {
					out.ReceiverBlob.Signature = strings.Repeat("0", 2*protocol.SignatureSize)
					body, _ = json.Marshal(out)
				}
			}
			return body
		})
		sender := New(proxy, "test")
		created, err := sender.Create(ctx, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		receiver := New(url, "test")
		if _, err := receiver.Join(ctx, created.Code); err != nil {
			t.Fatal(err)
		}
		_, err = sender.Wait(ctx, created.SessionID, created.SenderToken, created.Identity)
		if !errors.Is(err, fserrors.ErrPeerAuthFailed) {
			t.Fatalf("Wait with tampered receiver blob = %v, want ErrPeerAuthFailed", err)
		}
	})
}

// Lost Create: the request may have reached the server, so the generated
// code is discarded and a fresh code is tried (same length), never reused.
func TestClient_Create_RetriesFreshCodeOnLostResponse(t *testing.T) {
	var calls int32
	var slots []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req server.CreateSessionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		slots = append(slots, req.Slot)
		if atomic.AddInt32(&calls, 1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("X-Fsend-Protocol", "5")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"session_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","sender_token":"` + strings.Repeat("a", 64) + `","ttl_seconds":60}`))
	}))
	t.Cleanup(ts.Close)
	created, err := New(ts.URL, "test").Create(context.Background(), "", 32)
	if err != nil {
		t.Fatalf("Create after lost response: %v", err)
	}
	if len(created.Code) != 32 || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("code length=%d calls=%d, want 32/2", len(created.Code), calls)
	}
	if len(slots) != 2 || slots[0] == slots[1] {
		t.Fatalf("slots = %v, want two distinct fresh-code slots", slots)
	}
}

// Lost Join response: the client cannot replay its signed Join; it reports
// an uncertain outcome while the server holds paired_unconfirmed. After the
// sender releases the epoch, a fresh challenge/Join succeeds in epoch 2.
func TestClient_Join_LostResponseRequiresFreshEpoch(t *testing.T) {
	baseURL, _ := setupServer(t)
	ctx := context.Background()
	sender := New(baseURL, "test")
	created, err := sender.Create(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var dropped atomic.Bool
	target, _ := url.Parse(baseURL)
	passthrough := httputil.NewSingleHostReverseProxy(target)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/session/join" && dropped.CompareAndSwap(false, true) {
			body, _ := io.ReadAll(r.Body)
			req, _ := http.NewRequestWithContext(r.Context(), r.Method, baseURL+r.URL.Path, strings.NewReader(string(body)))
			req.Header = r.Header.Clone()
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		passthrough.ServeHTTP(w, r)
	}))
	defer ts.Close()

	receiver := New(ts.URL, "test")
	_, err = receiver.Join(ctx, created.Code)
	if !errors.Is(err, ErrJoinOutcomeUnknown) {
		t.Fatalf("lost Join = %v, want ErrJoinOutcomeUnknown", err)
	}
	// The server paired_unconfirmed though the receiver never heard back.
	ch, err := func() (server.JoinChallengeResponse, error) {
		var out server.JoinChallengeResponse
		err := receiver.do(ctx, http.MethodPost, "/v1/session/join/challenge",
			server.JoinChallengeRequest{ClientVersion: "test", Slot: created.Identity.Slot}, &out, nil)
		return out, err
	}()
	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Fatalf("challenge while paired_unconfirmed = %v, want 404", err)
	}
	_ = ch
	paired, err := sender.Wait(ctx, created.SessionID, created.SenderToken, created.Identity)
	if err != nil || paired.State != "paired" {
		t.Fatalf("sender wait = %+v, %v", paired, err)
	}
	if err := sender.Release(ctx, created.SessionID, created.SenderToken, paired.Epoch); err != nil {
		t.Fatalf("release: %v", err)
	}
	joined, err := New(baseURL, "test").Join(ctx, created.Code)
	if err != nil {
		t.Fatalf("Join in fresh epoch: %v", err)
	}
	if joined.Epoch != paired.Epoch+1 {
		t.Fatalf("epoch = %d, want %d", joined.Epoch, paired.Epoch+1)
	}
}
