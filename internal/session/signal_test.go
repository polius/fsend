package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/wire"
)

func TestSignalChannel_SendsAndVerifies(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	senderClient := signaling.New(baseURL, "test")
	receiverClient := signaling.New(baseURL, "test")
	ctx := context.Background()
	created, err := senderClient.Create(ctx, testCode, 0)
	if err != nil {
		t.Fatal(err)
	}
	joined, err := receiverClient.Join(ctx, testCode)
	if err != nil {
		t.Fatal(err)
	}
	senderCh := NewSignalChannel(senderClient, created.SessionID, created.SenderToken, joined.Epoch, "sender", created.Identity)
	receiverCh := NewSignalChannel(receiverClient, joined.SessionID, joined.ReceiverToken, joined.Epoch, "receiver", joined.Identity)
	if err := senderCh.SendCandidates(ctx, []string{"cand-1"}); err != nil {
		t.Fatal(err)
	}
	if got, err := senderCh.Pull(ctx); err != nil || len(got) != 0 {
		t.Fatalf("sender self-pull = %v, %v", got, err)
	}
	got, err := receiverCh.Pull(ctx)
	if err != nil || len(got) != 1 || got[0].Kind != SignalKindCandidate {
		t.Fatalf("receiver pull = %+v, %v", got, err)
	}
	var msg server.CandidatesPushRequest
	if err := json.Unmarshal(got[0].Body, &msg); err != nil || len(msg.Candidates) != 1 || msg.Candidates[0] != "cand-1" {
		t.Fatalf("candidate body = %+v, %v", msg, err)
	}
	if got, err := receiverCh.Pull(ctx); err != nil || len(got) != 0 {
		t.Fatalf("second pull = %v, %v", got, err)
	}
}

// A compromised server can drop or withhold signaling (availability is not
// protected) but cannot inject a forged, replayed, wrong-role, or
// wrong-epoch envelope: the receiver's SignalChannel rejects it before any
// JSON parsing.
func TestSignalChannel_RejectsMaliciousServerInjection(t *testing.T) {
	mutations := map[string]func([]server.SignalEnvelope) []server.SignalEnvelope{
		"forged_signature": func(in []server.SignalEnvelope) []server.SignalEnvelope {
			in[0].Signature = strings.Repeat("0", 2*protocol.SignatureSize)
			return in
		},
		"tampered_body": func(in []server.SignalEnvelope) []server.SignalEnvelope {
			in[0].Body = protocol.EncodeBlob([]byte(`{"control":"forged"}`))
			return in
		},
		"wrong_role": func(in []server.SignalEnvelope) []server.SignalEnvelope {
			in[0].Role = "receiver"
			return in
		},
		"wrong_epoch": func(in []server.SignalEnvelope) []server.SignalEnvelope {
			in[0].Epoch = 2
			return in
		},
		"wrong_slot": func(in []server.SignalEnvelope) []server.SignalEnvelope {
			in[0].Slot = strings.Repeat("a", 64)
			return in
		},
		"replayed_sequence": func(in []server.SignalEnvelope) []server.SignalEnvelope {
			return append(in, in[0])
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			_, baseURL := newSignalingTestServer(t)
			proxyURL := signalMutatingProxy(t, baseURL, mutate)
			senderClient := signaling.New(baseURL, "test")
			receiverClient := signaling.New(proxyURL, "test")
			ctx := context.Background()
			created, err := senderClient.Create(ctx, testCode, 0)
			if err != nil {
				t.Fatal(err)
			}
			joined, err := receiverClient.Join(ctx, testCode)
			if err != nil {
				t.Fatal(err)
			}
			senderCh := NewSignalChannel(senderClient, created.SessionID, created.SenderToken, joined.Epoch, "sender", created.Identity)
			if err := senderCh.SendControl(ctx, "ok"); err != nil {
				t.Fatal(err)
			}
			receiverCh := NewSignalChannel(receiverClient, joined.SessionID, joined.ReceiverToken, joined.Epoch, "receiver", joined.Identity)
			if _, err := receiverCh.Pull(ctx); !errors.Is(err, fserrors.ErrPeerAuthFailed) {
				t.Fatalf("Pull with malicious server = %v, want ErrPeerAuthFailed", err)
			}
		})
	}
}

func signalMutatingProxy(t *testing.T, baseURL string, mutate func([]server.SignalEnvelope) []server.SignalEnvelope) string {
	t.Helper()
	target, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.Method != http.MethodGet || !strings.HasSuffix(resp.Request.URL.Path, "/signal") {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		var out server.SignalPullResponse
		if err := json.Unmarshal(body, &out); err != nil {
			return err
		}
		out.Envelopes = mutate(out.Envelopes)
		encoded, err := json.Marshal(out)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(encoded))
		resp.ContentLength = int64(len(encoded))
		resp.Header.Del("Content-Length")
		return nil
	}
	ts := httptest.NewServer(proxy)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestSignalChannel_SendSerializesSequence(t *testing.T) {
	id, err := code.Derive(testCode)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []uint64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		if r.Header.Get(server.ProtocolHeader) == "" {
			t.Error("missing protocol header")
		}
		var env server.SignalEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			t.Errorf("decode signal: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if env.Seq == 1 {
			// If two uploads race, seq 2 overtakes this one and the real
			// server would reject the delayed seq 1 as stale.
			time.Sleep(100 * time.Millisecond)
		}
		mu.Lock()
		order = append(order, env.Seq)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()
	ch := NewSignalChannel(signaling.New(ts.URL, "test"), "01ARZ3NDEKTSV4RRFFQ69G5FAV", strings.Repeat("a", 64), 1, "sender", id)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, body := range [][]byte{[]byte("one"), []byte("two")} {
		wg.Add(1)
		go func(b []byte) {
			defer wg.Done()
			<-start
			errs <- ch.Send(ctx, SignalKindCandidate, b)
		}(body)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Fatalf("server saw sequence order %v, want [1 2]", order)
	}
}
