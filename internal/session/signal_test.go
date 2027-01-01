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
	"strings"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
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
			in[0].Signature = strings.Repeat("0", 128)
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
