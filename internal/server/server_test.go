package server

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/wire"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		TentativeTTL:         45 * time.Second,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func postJSON(t *testing.T, url string, body any) *http.Response {
	t.Helper()
	return postJSONAuth(t, url, body, "")
}

func postJSONAuth(t *testing.T, url string, body any, token string) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(http.MethodPost, url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	setClientHeaders(req)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func setClientHeaders(req *http.Request) {
	req.Header.Set(ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
}

func mustTestKey(seed []byte) *mldsa.PrivateKey {
	priv, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		panic(err)
	}
	return priv
}

func mustSlot(pub []byte) string {
	slot, err := protocol.SlotForPublicKey(pub)
	if err != nil {
		panic(err)
	}
	return protocol.Hex(slot)
}

var (
	testKey   = mustTestKey(bytes.Repeat([]byte{1}, mldsa.PrivateKeySize))
	testKey2  = mustTestKey(bytes.Repeat([]byte{2}, mldsa.PrivateKeySize))
	testSlot  = mustSlot(testKey.PublicKey().Bytes())
	testSlot2 = mustSlot(testKey2.PublicKey().Bytes())
)

const (
	testSenderSignaling   = `{"ufrag":"sender-ufrag","pwd":"sender-password-0123456789"}`
	testReceiverSignaling = `{"ufrag":"recv-ufrag","pwd":"recv-password-0123456789ab"}`
)

func newTestKey(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	seed := make([]byte, mldsa.PrivateKeySize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	priv, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func slotOf(priv *mldsa.PrivateKey) string {
	return mustSlot(priv.PublicKey().Bytes())
}

func mustCreateInput(t *testing.T, pub []byte, nonce, signaling []byte) []byte {
	t.Helper()
	in, err := protocol.CreateInput(pub, nonce, signaling)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func mustJoinInput(t *testing.T, pub []byte, sessionID string, epoch uint64, challenge, nonce, signaling []byte) []byte {
	t.Helper()
	in, err := protocol.JoinInput(pub, sessionID, epoch, challenge, nonce, signaling)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func mustSignalInput(t *testing.T, pub []byte, sessionID string, epoch uint64, role string, seq uint64, kind string, body []byte) []byte {
	t.Helper()
	in, err := protocol.SignalInput(pub, sessionID, epoch, role, seq, kind, body)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func createRequest(t *testing.T, priv *mldsa.PrivateKey, signaling string) CreateSessionRequest {
	t.Helper()
	pub := priv.PublicKey().Bytes()
	slot, err := protocol.SlotForPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := protocol.Random32()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := protocol.Sign(priv, mustCreateInput(t, slot, nonce, []byte(signaling)))
	if err != nil {
		t.Fatal(err)
	}
	return CreateSessionRequest{
		ClientVersion:   "test",
		Slot:            protocol.Hex(slot),
		SenderPublicKey: protocol.Hex(pub),
		SenderNonce:     protocol.Hex(nonce),
		SenderSignaling: protocol.EncodeBlob([]byte(signaling)),
		Signature:       protocol.Hex(sig),
	}
}

func createSessionKey(t *testing.T, baseURL string, priv *mldsa.PrivateKey) CreateSessionResponse {
	t.Helper()
	resp := postJSON(t, baseURL+"/v1/session", createRequest(t, priv, testSenderSignaling))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		t.Fatalf("create status = %d: %s", resp.StatusCode, b.String())
	}
	var body CreateSessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

// createSession keeps the fixed-key convenience used by several tests.
func createSession(t *testing.T, baseURL, slot string) CreateSessionResponse {
	t.Helper()
	switch slot {
	case testSlot:
		return createSessionKey(t, baseURL, testKey)
	case testSlot2:
		return createSessionKey(t, baseURL, testKey2)
	default:
		t.Fatalf("createSession: unknown test slot %q", slot)
		return CreateSessionResponse{}
	}
}

func joinChallenge(t *testing.T, baseURL string, slot string) (int, JoinChallengeResponse) {
	t.Helper()
	resp := postJSON(t, baseURL+"/v1/session/join/challenge", JoinChallengeRequest{ClientVersion: "test", Slot: slot})
	defer resp.Body.Close()
	var out JoinChallengeResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, out
}

func signedJoinRequest(t *testing.T, priv *mldsa.PrivateKey, ch JoinChallengeResponse, signaling string) JoinSessionRequest {
	t.Helper()
	slot, err := protocol.SlotForPublicKey(priv.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	challenge, err := protocol.ParseNonce(ch.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := protocol.Random32()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := protocol.Sign(priv, mustJoinInput(t, slot, ch.SessionID, ch.Epoch, challenge, nonce, []byte(signaling)))
	if err != nil {
		t.Fatal(err)
	}
	return JoinSessionRequest{
		ClientVersion:     "test",
		Slot:              protocol.Hex(slot),
		SessionID:         ch.SessionID,
		Epoch:             ch.Epoch,
		Challenge:         ch.Challenge,
		ReceiverNonce:     protocol.Hex(nonce),
		ReceiverSignaling: protocol.EncodeBlob([]byte(signaling)),
		Signature:         protocol.Hex(sig),
	}
}

func joinSessionKey(t *testing.T, baseURL string, priv *mldsa.PrivateKey, created CreateSessionResponse) JoinSessionResponse {
	t.Helper()
	status, ch := joinChallenge(t, baseURL, slotOf(priv))
	if status != http.StatusOK {
		t.Fatalf("challenge status = %d", status)
	}
	if ch.SessionID != created.SessionID {
		t.Fatalf("challenge session = %q, want %q", ch.SessionID, created.SessionID)
	}
	jResp := postJSON(t, baseURL+"/v1/session/join", signedJoinRequest(t, priv, ch, testReceiverSignaling))
	defer jResp.Body.Close()
	if jResp.StatusCode != http.StatusOK {
		t.Fatalf("join status = %d", jResp.StatusCode)
	}
	var joined JoinSessionResponse
	if err := json.NewDecoder(jResp.Body).Decode(&joined); err != nil {
		t.Fatal(err)
	}
	return joined
}

func signalEnvelope(t *testing.T, priv *mldsa.PrivateKey, sessionID string, epoch uint64, role string, seq uint64, kind, body string) SignalEnvelope {
	t.Helper()
	slot, err := protocol.SlotForPublicKey(priv.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sig, err := protocol.Sign(priv, mustSignalInput(t, slot, sessionID, epoch, role, seq, kind, []byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	return SignalEnvelope{
		Slot:      protocol.Hex(slot),
		SessionID: sessionID,
		Epoch:     epoch,
		Role:      role,
		Seq:       seq,
		Kind:      kind,
		Body:      protocol.EncodeBlob([]byte(body)),
		Signature: protocol.Hex(sig),
	}
}

func TestProtocolHeaderAndLegacyJoinUpgrade(t *testing.T) {
	s := New(Config{ServerVersion: "0.0.0-test"})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	// Current /v1 responses carry X-Fsend-Protocol: 5; probes stay version-free.
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get(ProtocolHeader); got != "" {
		t.Errorf("/health protocol header = %q, want empty", got)
	}
	r := postJSON(t, srv.URL+"/v1/session/join/challenge", JoinChallengeRequest{Slot: testSlot})
	r.Body.Close()
	if got := r.Header.Get(ProtocolHeader); got != "5" {
		t.Errorf("challenge protocol header = %q, want 5", got)
	}

	// An old protocol-4 join path gets 426/E060, not a mux 404.
	req := httptest.NewRequest(http.MethodPost, "/v1/session/"+testSlot+"/join", nil)
	req.Header.Set(ProtocolHeader, "4")
	req.Header.Set("User-Agent", "fsend/1.25.0")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUpgradeRequired {
		t.Fatalf("old join path status = %d, want 426", rec.Code)
	}
	if got := rec.Header().Get(ProtocolHeader); got != "5" {
		t.Errorf("426 protocol header = %q, want 5", got)
	}
	// A current client must not get an empty 200 from the removed route.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/session/"+testSlot+"/join", nil)
	setClientHeaders(req2)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Errorf("current client on legacy join path = %d, want 404", rec2.Code)
	}
}

func TestCreateSession_HappyPath(t *testing.T) {
	srv := newTestServer(t)
	body := createSession(t, srv.URL, testSlot)
	if body.SessionID == "" || body.SenderToken == "" {
		t.Fatalf("missing create response fields: %+v", body)
	}
	if len(body.SenderToken) != 64 || body.SenderToken != strings.ToLower(body.SenderToken) {
		t.Errorf("sender_token = %q, want 64 lowercase hex", body.SenderToken)
	}
	if body.TTLSeconds <= 0 {
		t.Errorf("expected positive TTL, got %d", body.TTLSeconds)
	}
}

func TestCreateSession_RejectsMalformedAndTampered(t *testing.T) {
	srv := newTestServer(t)
	valid := createRequest(t, testKey, testSenderSignaling)
	cases := []struct {
		name string
		mod  func(r *CreateSessionRequest)
		want int
	}{
		{"missing slot", func(r *CreateSessionRequest) { r.Slot = "" }, 400},
		{"raw code instead of slot", func(r *CreateSessionRequest) { r.Slot = "7K3M9Q2X4V8BR5TZ" }, 400},
		{"missing public key", func(r *CreateSessionRequest) { r.SenderPublicKey = "" }, 400},
		{"public key does not match slot", func(r *CreateSessionRequest) { r.SenderPublicKey = protocol.Hex(testKey2.PublicKey().Bytes()) }, 400},
		{"uppercase signature", func(r *CreateSessionRequest) { r.Signature = strings.ToUpper(r.Signature) }, 400},
		{"short nonce", func(r *CreateSessionRequest) { r.SenderNonce = "00" }, 400},
		{"padded base64", func(r *CreateSessionRequest) { r.SenderSignaling += "=" }, 400},
		{"tampered signature", func(r *CreateSessionRequest) {
			b := []byte(r.Signature)
			if b[0] == '0' {
				b[0] = '1'
			} else {
				b[0] = '0'
			}
			r.Signature = string(b)
		}, 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := valid
			tc.mod(&req)
			resp := postJSON(t, srv.URL+"/v1/session", req)
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestCreateSession_TakenSlotConflicts(t *testing.T) {
	srv := newTestServer(t)
	_ = createSession(t, srv.URL, testSlot)
	resp := postJSON(t, srv.URL+"/v1/session", createRequest(t, testKey, testSenderSignaling))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("duplicate slot: status = %d, want 409", resp.StatusCode)
	}
	_ = createSession(t, srv.URL, testSlot2)
}

func TestJoinChallenge_HappyAndGenericNotFound(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	status, ch := joinChallenge(t, srv.URL, testSlot)
	if status != http.StatusOK {
		t.Fatalf("challenge status = %d", status)
	}
	if ch.SessionID != created.SessionID || ch.Epoch != 1 || len(ch.Challenge) != 64 {
		t.Fatalf("challenge = %+v", ch)
	}
	// Unknown slot.
	if status, _ := joinChallenge(t, srv.URL, testSlot2); status != http.StatusNotFound {
		t.Errorf("unknown slot challenge = %d, want 404", status)
	}
	// Paired session is indistinguishable from absent.
	_ = joinSessionKey(t, srv.URL, testKey, created)
	if status, _ := joinChallenge(t, srv.URL, testSlot); status != http.StatusNotFound {
		t.Errorf("paired session challenge = %d, want generic 404", status)
	}
}

func TestJoinSession_HappyAndConflicts(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	status, ch := joinChallenge(t, srv.URL, testSlot)
	if status != http.StatusOK {
		t.Fatalf("challenge status = %d", status)
	}
	joinReq := signedJoinRequest(t, testKey, ch, testReceiverSignaling)
	jResp := postJSON(t, srv.URL+"/v1/session/join", joinReq)
	defer jResp.Body.Close()
	if jResp.StatusCode != http.StatusOK {
		t.Fatalf("join status = %d", jResp.StatusCode)
	}
	var joined JoinSessionResponse
	if err := json.NewDecoder(jResp.Body).Decode(&joined); err != nil {
		t.Fatal(err)
	}
	if joined.SessionID != created.SessionID || joined.Epoch != 1 || joined.ReceiverToken == "" {
		t.Fatalf("join response = %+v", joined)
	}
	if joined.SenderBlob.Signature == "" || joined.SenderBlob.SenderSignaling == "" {
		t.Fatalf("missing sender blob: %+v", joined.SenderBlob)
	}

	// Replaying the same signed Join against the now-paired epoch conflicts.
	replay := postJSON(t, srv.URL+"/v1/session/join", joinReq)
	replay.Body.Close()
	if replay.StatusCode != http.StatusConflict {
		t.Errorf("replayed join status = %d, want 409", replay.StatusCode)
	}
	// A second receiver cannot get a challenge while paired.
	if status, _ := joinChallenge(t, srv.URL, testSlot); status != http.StatusNotFound {
		t.Errorf("challenge while paired = %d, want 404", status)
	}

	// Wait wakes on pairing and returns the receiver blob.
	wResp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.SenderToken)
	defer wResp.Body.Close()
	if wResp.StatusCode != http.StatusOK {
		t.Fatalf("wait status = %d", wResp.StatusCode)
	}
	var wait WaitResponse
	if err := json.NewDecoder(wResp.Body).Decode(&wait); err != nil {
		t.Fatal(err)
	}
	if wait.State != "paired" || wait.ReceiverBlob == nil || wait.ReceiverBlob.Signature != joinReq.Signature {
		t.Fatalf("wait = %+v", wait)
	}
}

func TestJoin_StaleChallengeAndWrongSignatureRejected(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	_, ch := joinChallenge(t, srv.URL, testSlot)
	req := signedJoinRequest(t, testKey, ch, testReceiverSignaling)

	bad := req
	bad.Challenge = strings.Repeat("0", 64)
	resp := postJSON(t, srv.URL+"/v1/session/join", bad)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusConflict && resp.StatusCode != http.StatusBadRequest {
		t.Errorf("tampered challenge status = %d", resp.StatusCode)
	}

	bad2 := req
	bad2.Slot = testSlot2
	resp2 := postJSON(t, srv.URL+"/v1/session/join", bad2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("wrong slot status = %d, want 404", resp2.StatusCode)
	}
	// Valid join still works.
	joined := joinSessionKey(t, srv.URL, testKey, created)
	if joined.SessionID != created.SessionID {
		t.Fatal("valid join failed after rejected attempts")
	}
}

func TestWait_TimeoutAndAuth(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)

	resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.SenderToken)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("wait timeout status = %d, want 200", resp.StatusCode)
	}
	var wait WaitResponse
	_ = json.NewDecoder(resp.Body).Decode(&wait)
	if wait.State != "waiting" {
		t.Fatalf("wait timeout state = %q, want waiting", wait.State)
	}

	joined := joinSessionKey(t, srv.URL, testKey, created)
	for _, tc := range []struct {
		name, tok string
		want      int
	}{
		{"none", "", 401},
		{"receiver", joined.ReceiverToken, 403},
		{"bogus", "AAAA", 401},
		{"sender", created.SenderToken, 200},
	} {
		r := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, tc.tok)
		r.Body.Close()
		if r.StatusCode != tc.want {
			t.Errorf("%s token: status %d, want %d", tc.name, r.StatusCode, tc.want)
		}
	}
	// Unknown session id.
	r := postJSONAuth(t, srv.URL+"/v1/session/01ARZ3NDEKTSV4RRFFQ69G5FAV/wait", WaitRequest{}, created.SenderToken)
	r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Errorf("unknown session wait = %d, want 404", r.StatusCode)
	}
}

func TestWait_PairedWakesParkedLongPoll(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	done := make(chan int, 1)
	go func() {
		resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.SenderToken)
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	time.Sleep(20 * time.Millisecond)
	_ = joinSessionKey(t, srv.URL, testKey, created)
	if got := <-done; got != http.StatusOK {
		t.Errorf("woken wait status = %d, want 200", got)
	}
}

func TestConfirmReleaseDelete(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	joined := joinSessionKey(t, srv.URL, testKey, created)

	// Receiver cannot confirm or delete.
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/confirm", ConfirmRequest{Epoch: 1}, joined.ReceiverToken); resp.StatusCode != http.StatusForbidden {
		t.Errorf("receiver confirm = %d, want 403", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Wrong epoch cannot confirm.
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/confirm", ConfirmRequest{Epoch: 2}, created.SenderToken); resp.StatusCode != http.StatusConflict {
		t.Errorf("wrong epoch confirm = %d, want 409", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Receiver release requeues.
	rel := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/release", ReleaseRequest{Epoch: 1}, joined.ReceiverToken)
	rel.Body.Close()
	if rel.StatusCode != http.StatusNoContent {
		t.Fatalf("receiver release = %d, want 204", rel.StatusCode)
	}
	// Old receiver token is dead.
	r := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/release", ReleaseRequest{Epoch: 2}, joined.ReceiverToken)
	r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Errorf("old receiver token = %d, want 401", r.StatusCode)
	}
	// New epoch joins, sender confirms.
	joined2 := joinSessionKey(t, srv.URL, testKey, created)
	if joined2.Epoch != 2 || joined2.SessionID != created.SessionID {
		t.Fatalf("second epoch join = %+v", joined2)
	}
	conf := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/confirm", ConfirmRequest{Epoch: 2}, created.SenderToken)
	conf.Body.Close()
	if conf.StatusCode != http.StatusNoContent {
		t.Fatalf("confirm = %d, want 204", conf.StatusCode)
	}
	// Release is not allowed once confirmed.
	rel2 := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/release", ReleaseRequest{Epoch: 2}, joined2.ReceiverToken)
	rel2.Body.Close()
	if rel2.StatusCode != http.StatusConflict {
		t.Errorf("release confirmed = %d, want 409", rel2.StatusCode)
	}
	// Receiver cannot delete; sender delete removes it.
	delR := http.MethodDelete
	reqR, _ := http.NewRequest(delR, srv.URL+"/v1/session/"+created.SessionID, nil)
	setClientHeaders(reqR)
	reqR.Header.Set("Authorization", "Bearer "+joined2.ReceiverToken)
	respR, _ := http.DefaultClient.Do(reqR)
	respR.Body.Close()
	if respR.StatusCode != http.StatusForbidden {
		t.Errorf("receiver delete = %d, want 403", respR.StatusCode)
	}
	reqD, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/session/"+created.SessionID, nil)
	setClientHeaders(reqD)
	reqD.Header.Set("Authorization", "Bearer "+created.SenderToken)
	respD, _ := http.DefaultClient.Do(reqD)
	respD.Body.Close()
	if respD.StatusCode != http.StatusNoContent {
		t.Fatalf("sender delete = %d, want 204", respD.StatusCode)
	}
	if status, _ := joinChallenge(t, srv.URL, testSlot); status != http.StatusNotFound {
		t.Errorf("challenge after delete = %d, want 404", status)
	}
}

func TestTentativeTTLRequeuesEpoch(t *testing.T) {
	s := New(Config{
		ServerVersion:   "0.0.0-test",
		UnpairedTTL:     time.Hour,
		TentativeTTL:    time.Second,
		PairedTTL:       time.Hour,
		LongPollTimeout: 10 * time.Millisecond,
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	created := createSession(t, srv.URL, testSlot)
	joined := joinSessionKey(t, srv.URL, testKey, created)
	if joined.Epoch != 1 {
		t.Fatalf("initial epoch = %d", joined.Epoch)
	}
	now := time.Now().Add(2 * time.Second)
	s.evict(now)
	// Requeued: challenge available again at epoch 2, old receiver token invalid.
	status, ch := joinChallenge(t, srv.URL, testSlot)
	if status != http.StatusOK {
		t.Fatalf("challenge after tentative TTL = %d", status)
	}
	if ch.Epoch != 2 || ch.SessionID != created.SessionID {
		t.Fatalf("requeued challenge = %+v, want epoch 2 same session", ch)
	}
	rel := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/release", ReleaseRequest{Epoch: 2}, joined.ReceiverToken)
	rel.Body.Close()
	if rel.StatusCode != http.StatusUnauthorized {
		t.Errorf("old receiver token after auto-requeue = %d, want 401", rel.StatusCode)
	}
}

func TestSignals_SignedOrderedAndIdempotent(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	joined := joinSessionKey(t, srv.URL, testKey, created)

	senderEnv := signalEnvelope(t, testKey, created.SessionID, 1, "sender", 1, "candidate", `{"candidates":["a"]}`)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", senderEnv, created.SenderToken); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("sender push = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Idempotent retry with identical envelope succeeds without duplicating.
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", senderEnv, created.SenderToken); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("idempotent push = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Same sequence with different content conflicts.
	conflict := signalEnvelope(t, testKey, created.SessionID, 1, "sender", 1, "candidate", `{"candidates":["b"]}`)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", conflict, created.SenderToken); resp.StatusCode != http.StatusConflict {
		t.Errorf("seq conflict = %d, want 409", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Receiver pulls only the sender's envelope.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/session/"+created.SessionID+"/signal?after_seq=0", nil)
	setClientHeaders(req)
	req.Header.Set("Authorization", "Bearer "+joined.ReceiverToken)
	pullResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer pullResp.Body.Close()
	var pulled SignalPullResponse
	if err := json.NewDecoder(pullResp.Body).Decode(&pulled); err != nil {
		t.Fatal(err)
	}
	if len(pulled.Envelopes) != 1 || pulled.Envelopes[0] != senderEnv {
		t.Fatalf("pulled = %+v, want [%+v]", pulled.Envelopes, senderEnv)
	}
	// after_seq filters it out and returns [] not null.
	req2, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/session/"+created.SessionID+"/signal?after_seq=1", nil)
	setClientHeaders(req2)
	req2.Header.Set("Authorization", "Bearer "+joined.ReceiverToken)
	p2, _ := http.DefaultClient.Do(req2)
	var pulled2 SignalPullResponse
	_ = json.NewDecoder(p2.Body).Decode(&pulled2)
	p2.Body.Close()
	if pulled2.Envelopes == nil || len(pulled2.Envelopes) != 0 {
		t.Fatalf("after_seq=1 envelopes = %#v, want empty slice", pulled2.Envelopes)
	}

	// Receiver sends a signal; sender sees it.
	recvEnv := signalEnvelope(t, testKey, created.SessionID, 1, "receiver", 1, "control", `{"control":"fsend-path relay"}`)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", recvEnv, joined.ReceiverToken); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("receiver push = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	req3, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/session/"+created.SessionID+"/signal?after_seq=0", nil)
	setClientHeaders(req3)
	req3.Header.Set("Authorization", "Bearer "+created.SenderToken)
	p3, _ := http.DefaultClient.Do(req3)
	var pulled3 SignalPullResponse
	_ = json.NewDecoder(p3.Body).Decode(&pulled3)
	p3.Body.Close()
	if len(pulled3.Envelopes) != 1 || pulled3.Envelopes[0].Role != "receiver" {
		t.Fatalf("sender pulled = %+v", pulled3.Envelopes)
	}
}

func TestSignals_RejectForgedWrongRoleAndLimits(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	joined := joinSessionKey(t, srv.URL, testKey, created)

	valid := signalEnvelope(t, testKey, created.SessionID, 1, "sender", 1, "candidate", `{"candidates":["a"]}`)
	// Wrong token role.
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", valid, joined.ReceiverToken); resp.StatusCode != http.StatusForbidden {
		t.Errorf("receiver token role = %d, want 403", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Tampered signature.
	tampered := valid
	tampered.Signature = strings.Repeat("0", 2*protocol.SignatureSize)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", tampered, created.SenderToken); resp.StatusCode != http.StatusForbidden {
		t.Errorf("tampered signature = %d, want 403", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Wrong epoch/session state.
	wrongEpoch := signalEnvelope(t, testKey, created.SessionID, 2, "sender", 1, "candidate", `{"candidates":["a"]}`)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", wrongEpoch, created.SenderToken); resp.StatusCode != http.StatusConflict {
		t.Errorf("wrong epoch = %d, want 409", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Stale sequence.
	seq1 := signalEnvelope(t, testKey, created.SessionID, 1, "sender", 1, "candidate", `{"candidates":["a"]}`)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", seq1, created.SenderToken); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("seq 1 push = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	seq2 := signalEnvelope(t, testKey, created.SessionID, 1, "sender", 2, "candidate", `{"candidates":["b"]}`)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", seq2, created.SenderToken); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("seq 2 push = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", seq1, created.SenderToken); resp.StatusCode != http.StatusNoContent {
		t.Errorf("old seq exact replay = %d", resp.StatusCode)
		resp.Body.Close()
	}
	stale := signalEnvelope(t, testKey, created.SessionID, 1, "sender", 1, "candidate", `{"candidates":["c"]}`)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", stale, created.SenderToken); resp.StatusCode != http.StatusConflict {
		t.Errorf("stale conflicting seq = %d, want 409", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Oversized body blob.
	bigBody := `{"candidates":["` + strings.Repeat("x", maxSignalingBlobBytes) + `"]}`
	big := signalEnvelope(t, testKey, created.SessionID, 1, "sender", 3, "candidate", bigBody)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", big, created.SenderToken); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized blob = %d, want 413", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Envelope cap 128 per role/epoch.
	for i := uint64(10); i < 10+maxSignalEnvelopesPerRolePerEpoch; i++ {
		env := signalEnvelope(t, testKey, created.SessionID, 1, "sender", i, "candidate", `{"candidates":["x"]}`)
		resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", env, created.SenderToken)
		status := resp.StatusCode
		resp.Body.Close()
		if status != http.StatusNoContent && status != http.StatusRequestEntityTooLarge {
			t.Fatalf("cap loop i=%d status %d", i, status)
		}
		if status == http.StatusRequestEntityTooLarge {
			return
		}
	}
	t.Fatal("signal envelope cap never triggered")
}

func TestMaxSizedRequestsFitRequestCap(t *testing.T) {
	srv := newTestServer(t)
	// Create carries the large public key and signature alongside a
	// max-sized signaling blob; it must still fit under the request cap.
	big := createRequest(t, testKey, strings.Repeat("x", maxSignalingBlobBytes))
	resp := postJSON(t, srv.URL+"/v1/session", big)
	if resp.StatusCode != http.StatusOK {
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		resp.Body.Close()
		t.Fatalf("max-sized Create = %d: %s", resp.StatusCode, b.String())
	}
	resp.Body.Close()
	// A fresh server gives the signaling half a clean session.
	srv2 := newTestServer(t)
	created := createSessionKey(t, srv2.URL, testKey)
	_ = joinSessionKey(t, srv2.URL, testKey, created)
	env := signalEnvelope(t, testKey, created.SessionID, 1, "sender", 1, "candidate", strings.Repeat("x", maxSignalingBlobBytes))
	sresp := postJSONAuth(t, srv2.URL+"/v1/session/"+created.SessionID+"/signal", env, created.SenderToken)
	sresp.Body.Close()
	if sresp.StatusCode != http.StatusNoContent {
		t.Fatalf("max-sized signal = %d, want 204", sresp.StatusCode)
	}
}

func TestSignalRequestTooLarge(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	_ = joinSessionKey(t, srv.URL, testKey, created)
	body := strings.Repeat("a", maxRequestBodyBytes+1)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/session/"+created.SessionID+"/signal", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+created.SenderToken)
	req.Header.Set("Content-Type", "application/json")
	setClientHeaders(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized request body = %d, want 413", resp.StatusCode)
	}
}

func TestCreateAndJoin_AdvertiseRelayAddr(t *testing.T) {
	t.Run("with relay", func(t *testing.T) {
		s := New(Config{ServerVersion: "0.0.0-test", UnpairedTTL: 2 * time.Second, PairedTTL: 5 * time.Second})
		s.WithRelay(&fakeRelay{tok: relay.Token{1}}, 9999)
		ts := httptest.NewServer(s.Handler())
		t.Cleanup(ts.Close)
		create := createSessionKey(t, ts.URL, testKey)
		if !strings.HasSuffix(create.RelayAddr, ":9999") {
			t.Errorf("create relay_addr = %q, want host:9999", create.RelayAddr)
		}
		joined := joinSessionKey(t, ts.URL, testKey, create)
		if !strings.HasSuffix(joined.RelayAddr, ":9999") {
			t.Errorf("join relay_addr = %q, want host:9999", joined.RelayAddr)
		}
	})
	t.Run("relay forwarding disabled", func(t *testing.T) {
		s := New(Config{ServerVersion: "0.0.0-test", UnpairedTTL: 2 * time.Second, PairedTTL: 5 * time.Second})
		s.WithRelay(&fakeRelay{tok: relay.Token{1}, noForward: true}, 9999)
		ts := httptest.NewServer(s.Handler())
		t.Cleanup(ts.Close)
		create := createSessionKey(t, ts.URL, testKey)
		if create.RelayAddr == "" || !create.RelayForwardingDisabled {
			t.Errorf("create = %+v, want relay_addr and forwarding disabled", create)
		}
	})
	t.Run("no relay", func(t *testing.T) {
		srv := newTestServer(t)
		if got := createSession(t, srv.URL, testSlot).RelayAddr; got != "" {
			t.Errorf("relay_addr = %q, want empty", got)
		}
	})
}

func TestHealth(t *testing.T) {
	srv := newTestServer(t)
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("health status = %d", resp.StatusCode)
	}
	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if raw["status"] != "ok" {
		t.Errorf("status = %q", raw["status"])
	}
	for _, leaked := range []string{"version", "uptime_seconds"} {
		if _, ok := raw[leaked]; ok {
			t.Errorf("/health leaked %q: %v", leaked, raw)
		}
	}
}

func TestRoot(t *testing.T) {
	srv := newTestServer(t)
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Error("root not 200")
	}
	resp404, err := http.Get(srv.URL + "/nope")
	if err != nil {
		t.Fatal(err)
	}
	defer resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Errorf("unknown path status = %d, want 404", resp404.StatusCode)
	}
}

func TestServerPassword_Gate(t *testing.T) {
	s := New(Config{ServerPassword: "swordfish", LongPollTimeout: 100 * time.Millisecond})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	reqBody := createRequest(t, testKey, testSenderSignaling)
	for _, tc := range []struct {
		header string
		want   int
	}{
		{"", http.StatusUnauthorized},
		{"wrong", http.StatusUnauthorized},
		{"swordfish", http.StatusOK},
	} {
		body, _ := json.Marshal(reqBody)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/session", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		setClientHeaders(req)
		if tc.header != "" {
			req.Header.Set(AuthHeader, tc.header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("header %q: status %d, want %d", tc.header, resp.StatusCode, tc.want)
		}
	}
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("health without auth = %d", resp.StatusCode)
	}
}

func TestTokenHash_VectorAndNoRawStorage(t *testing.T) {
	raw, err := hex.DecodeString("a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf")
	if err != nil {
		t.Fatal(err)
	}
	want := "00e988677eecf94c0bb9233371c7c0d6f4db8ebdcdecb7c5ebaa666f17249227"
	got, ok := tokenHash(hex.EncodeToString(raw))
	if !ok || hex.EncodeToString(got[:]) != want {
		t.Fatalf("tokenHash = %x, %v; want %s", got, ok, want)
	}
	if _, ok := tokenHash("not-hex"); ok {
		t.Error("tokenHash accepted non-hex token")
	}
	if _, ok := tokenHash(strings.Repeat("A", 64)); ok {
		t.Error("tokenHash accepted uppercase token")
	}
}

func TestRelayAllocate_BudgetAndReuse(t *testing.T) {
	s := New(Config{ServerVersion: "0.0.0-test", PairedTTL: 5 * time.Second})
	fr := &fakeRelay{tok: relay.Token{9, 9, 9}, budgetAfter: 1}
	s.WithRelay(fr, 9999)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	created := createSessionKey(t, ts.URL, testKey)
	joined := joinSessionKey(t, ts.URL, testKey, created)
	sStatus, sBody := postRelayAllocate(t, ts.URL, created.SessionID, created.SenderToken)
	rStatus, rBody := postRelayAllocate(t, ts.URL, created.SessionID, joined.ReceiverToken)
	if sStatus != 200 || rStatus != 200 || sBody.SessionToken == "" || rBody.SessionToken != sBody.SessionToken || rBody.BudgetExhausted {
		t.Fatalf("alloc: sender=%d %+v receiver=%d %+v", sStatus, sBody, rStatus, rBody)
	}
	if fr.allocCalls != 1 {
		t.Errorf("Allocate called %d times, want 1", fr.allocCalls)
	}
}

func TestRelayAllocate_BudgetExhaustedAndForwardingDisabled(t *testing.T) {
	s := New(Config{ServerVersion: "0.0.0-test"})
	s.WithRelay(&fakeRelay{tok: relay.Token{1}, allocErr: relay.ErrBudgetExhausted}, 9999)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	created := createSessionKey(t, ts.URL, testKey)
	status, body := postRelayAllocate(t, ts.URL, created.SessionID, created.SenderToken)
	if status != 200 || !body.BudgetExhausted {
		t.Fatalf("budget exhausted: %d %+v", status, body)
	}

	s2 := New(Config{ServerVersion: "0.0.0-test"})
	s2.WithRelay(&fakeRelay{tok: relay.Token{1}, noForward: true}, 9999)
	ts2 := httptest.NewServer(s2.Handler())
	t.Cleanup(ts2.Close)
	created2 := createSessionKey(t, ts2.URL, testKey2)
	status2, body2 := postRelayAllocate(t, ts2.URL, created2.SessionID, created2.SenderToken)
	if status2 != 200 || !body2.ForwardingDisabled || body2.RelayAddr == "" {
		t.Fatalf("forwarding disabled: %d %+v", status2, body2)
	}
}

func TestRelayStatus_RequiresRoleTokenAndLimits(t *testing.T) {
	s := New(Config{ServerVersion: "0.0.0-test", PairedTTL: 5 * time.Second})
	s.WithRelay(&fakeRelay{tok: relay.Token{1, 2, 3, 4}, reason: relay.ReasonCapHit, maxBytes: 100}, 9999)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	created := createSessionKey(t, ts.URL, testKey)
	joined := joinSessionKey(t, ts.URL, testKey, created)
	if status, _ := postRelayAllocate(t, ts.URL, created.SessionID, created.SenderToken); status != http.StatusOK {
		t.Fatalf("allocate = %d", status)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/relay/status?session_id="+created.SessionID, nil)
	statusReq, _ := http.DefaultClient.Do(req)
	var body RelayStatusResponse
	_ = json.NewDecoder(statusReq.Body).Decode(&body)
	statusReq.Body.Close()
	if body.State != "unknown" {
		t.Errorf("unauthorized status = %q, want unknown", body.State)
	}
	req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/relay/status?session_id="+created.SessionID, nil)
	setClientHeaders(req2)
	req2.Header.Set("Authorization", "Bearer "+joined.ReceiverToken)
	resp2, _ := http.DefaultClient.Do(req2)
	var body2 RelayStatusResponse
	_ = json.NewDecoder(resp2.Body).Decode(&body2)
	resp2.Body.Close()
	if body2.State != "evicted" || body2.Reason != relay.ReasonCapHit || body2.LimitBytes != 100 {
		t.Errorf("status = %+v", body2)
	}
}

func postRelayAllocate(t *testing.T, baseURL, sessionID, roleToken string) (int, RelayAllocateResponse) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/relay/allocate",
		bytes.NewReader(mustJSON(t, RelayAllocateRequest{SessionID: sessionID})))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+roleToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body RelayAllocateResponse
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRateLimitKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"1.2.3.4", "1.2.3.4"},
		{"2001:db8:abcd:1234::1", "2001:db8:abcd:1234::/64"},
		{"::1", "::/64"},
		{"not-an-ip", "not-an-ip"},
		{"", ""},
	}
	for _, c := range cases {
		if got := rateLimitKey(c.in); got != c.want {
			t.Errorf("rateLimitKey(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func postCreateDirect(t *testing.T, h http.Handler, remote string, priv *mldsa.PrivateKey) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "/v1/session",
		bytes.NewReader(mustJSON(t, createRequest(t, priv, testSenderSignaling))))
	if err != nil {
		t.Fatal(err)
	}
	req.RemoteAddr = remote
	req.Header.Set("Content-Type", "application/json")
	setClientHeaders(req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestRateLimit_V6SiteBudgetAndConcurrentCaps(t *testing.T) {
	s := New(Config{MaxNewSessionsPerMin: 2, MaxSessionsPerIP: 100})
	h := s.Handler()
	ok := 0
	for i := range 20 {
		priv := newTestKey(t)
		remote := fmt.Sprintf("[2001:db8:abcd:%x::1]:443", i+1)
		if postCreateDirect(t, h, remote, priv) == http.StatusOK {
			ok++
		}
	}
	if ok != 2*v6SiteFactor {
		t.Errorf("ok = %d, want %d", ok, 2*v6SiteFactor)
	}
	if got := postCreateDirect(t, h, "[2001:db8:ffff::1]:443", newTestKey(t)); got != http.StatusOK {
		t.Errorf("other /48: status %d, want 200", got)
	}
}

func TestRateLimit_JoinCaps(t *testing.T) {
	s := New(Config{MaxJoinsPerIPPerMin: 2})
	h := s.Handler()
	req := JoinChallengeRequest{ClientVersion: "test", Slot: testSlot}
	codes := make([]int, 4)
	for i := range codes {
		body, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPost, "/v1/session/join/challenge", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.9:1234"
		setClientHeaders(r)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		codes[i] = rec.Code
	}
	if codes[0] != 404 || codes[1] != 404 || codes[2] != 429 || codes[3] != 429 {
		t.Errorf("join challenge statuses = %v, want [404 404 429 429]", codes)
	}
}

func TestRateLimit_ProxyHeadersIgnored(t *testing.T) {
	s := New(Config{MaxNewSessionsPerMin: 3})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	ok, throttled := 0, 0
	for i := range 8 {
		req := createRequest(t, newTestKey(t), testSenderSignaling)
		body, _ := json.Marshal(req)
		r, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/session", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		setClientHeaders(r)
		r.Header.Set("X-Real-IP", fmt.Sprintf("10.99.0.%d", i+1))
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("10.99.1.%d, 10.0.0.1", i+1))
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case 200:
			ok++
		case 429:
			throttled++
		default:
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	if ok != 3 || throttled != 5 {
		t.Errorf("ok=%d throttled=%d, want 3/5", ok, throttled)
	}
}

func TestSessionCaps_ZeroMeansUnlimited(t *testing.T) {
	s := New(Config{MaxSessionsPerIP: 0, MaxNewSessionsPerMin: 0, MaxJoinsPerIPPerMin: 0, MaxJoinsPerMin: 0, MaxWaitingSessions: 0})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	for i := range 20 {
		if code := func() int {
			body, _ := json.Marshal(createRequest(t, newTestKey(t), testSenderSignaling))
			r, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/session", bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			setClientHeaders(r)
			resp, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp.StatusCode
		}(); code != 200 {
			t.Fatalf("create #%d = %d, want 200", i+1, code)
		}
	}
}

func TestEvict_PrunesIPBucket(t *testing.T) {
	s := New(Config{})
	now := time.Now()
	s.mu.Lock()
	s.ipBucket["fresh"] = &rateBucket{stamps: []time.Time{now.Add(-10 * time.Second)}}
	s.ipBucket["stale"] = &rateBucket{stamps: []time.Time{now.Add(-2 * time.Minute)}}
	s.ipBucket["mixed"] = &rateBucket{stamps: []time.Time{now.Add(-2 * time.Minute), now.Add(-5 * time.Second)}}
	s.mu.Unlock()
	s.evict(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ipBucket["fresh"]; !ok {
		t.Error("fresh bucket missing")
	}
	if _, ok := s.ipBucket["stale"]; ok {
		t.Error("stale bucket not pruned")
	}
	if b, ok := s.ipBucket["mixed"]; !ok || len(b.stamps) != 1 {
		t.Error("mixed bucket not pruned correctly")
	}
}

func TestEvict_AbandonedSession(t *testing.T) {
	s := New(Config{UnpairedTTL: time.Hour, AbandonedTTL: 5 * time.Minute})
	now := time.Now()
	mk := func(id, slot string, lastSeen time.Time) {
		sess := &session{
			ID: id, Slot: slot, State: "waiting",
			SenderRateKey: "1.2.3.4",
			CreatedAt:     now.Add(-10 * time.Minute),
			LastSeen:      lastSeen,
			waiters:       make(chan struct{}),
			signals:       map[string][]SignalEnvelope{},
			maxSeq:        map[string]uint64{},
		}
		s.byID[id] = sess
		s.bySlot[slot] = sess
		s.ipCounts["1.2.3.4"]++
	}
	s.mu.Lock()
	mk("alive", testSlot, now.Add(-30*time.Second))
	mk("dead", testSlot2, now.Add(-6*time.Minute))
	s.mu.Unlock()
	s.evict(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byID["alive"]; !ok {
		t.Error("recently-polled session evicted")
	}
	if _, ok := s.byID["dead"]; ok {
		t.Error("abandoned session not evicted")
	}
	if got := s.ipCounts["1.2.3.4"]; got != 1 {
		t.Errorf("ipCounts = %d, want 1", got)
	}
}

func TestSignalEnvelopeReplayAcrossEpochRejected(t *testing.T) {
	s := New(Config{UnpairedTTL: time.Hour, TentativeTTL: time.Second, PairedTTL: time.Hour})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	created := createSessionKey(t, srv.URL, testKey)
	joined := joinSessionKey(t, srv.URL, testKey, created)
	env := signalEnvelope(t, testKey, created.SessionID, joined.Epoch, "sender", 1, "candidate", `{"candidates":["a"]}`)
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", env, created.SenderToken); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("push epoch 1 = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	s.evict(time.Now().Add(2 * time.Second))
	if resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/signal", env, created.SenderToken); resp.StatusCode != http.StatusConflict {
		t.Errorf("push old epoch after requeue = %d, want 409", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
}

// fakeRelay implements RelayAllocator with fixed responses.
type fakeRelay struct {
	tok         relay.Token
	reason      string
	maxBytes    uint64
	dead        bool
	noForward   bool
	allocErr    error
	allocCalls  int
	budgetAfter int
}

func (f *fakeRelay) Allocate() (relay.Token, error) {
	f.allocCalls++
	if f.budgetAfter > 0 && f.allocCalls > f.budgetAfter {
		return relay.Token{}, relay.ErrBudgetExhausted
	}
	return f.tok, f.allocErr
}
func (f *fakeRelay) Status(t relay.Token) string { return f.reason }
func (f *fakeRelay) MaxBytesPerSession() uint64  { return f.maxBytes }
func (f *fakeRelay) Healthy() bool               { return !f.dead }
func (f *fakeRelay) Forwarding() bool            { return !f.noForward }
func (f *fakeRelay) Metrics() relay.Metrics {
	return relay.Metrics{Forwarding: !f.noForward, Healthy: !f.dead}
}

func TestRateLimit_BeforeSignatureVerification(t *testing.T) {
	s := New(Config{MaxNewSessionsPerMin: 1, LongPollTimeout: time.Millisecond})
	h := s.Handler()
	priv := newTestKey(t)
	bad := createRequest(t, priv, testSenderSignaling)
	bad.Signature = strings.Repeat("0", 2*protocol.SignatureSize)
	body, _ := json.Marshal(bad)
	makeReq := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/session", bytes.NewReader(body))
		r.RemoteAddr = "203.0.113.44:1234"
		r.Header.Set("Content-Type", "application/json")
		setClientHeaders(r)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	if got := makeReq().Code; got != http.StatusForbidden {
		t.Fatalf("invalid signature status = %d, want 403", got)
	}
	// The failed attempt consumed the IP's rate budget; the next Create must
	// be rejected before signature verification.
	valid := createRequest(t, priv, testSenderSignaling)
	body, _ = json.Marshal(valid)
	if got := makeReq().Code; got != http.StatusTooManyRequests {
		t.Fatalf("valid Create after invalid attempt = %d, want 429", got)
	}
}

func TestWaitingSessionCapTracksState(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          time.Hour,
		PairedTTL:            time.Hour,
		TentativeTTL:         time.Hour,
		LongPollTimeout:      50 * time.Millisecond,
		MaxWaitingSessions:   1,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	first := createSessionKey(t, srv.URL, testKey)
	resp := postJSON(t, srv.URL+"/v1/session", createRequest(t, testKey2, testSenderSignaling))
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second waiting session = %d, want 429", resp.StatusCode)
	}

	joined := joinSessionKey(t, srv.URL, testKey, first)
	// Joining moves the session out of waiting, freeing the slot.
	second := createSessionKey(t, srv.URL, testKey2)
	// Deleting one frees the slot again.
	del := func(sid, tok string) {
		delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/session/"+sid, nil)
		setClientHeaders(delReq)
		delReq.Header.Set("Authorization", "Bearer "+tok)
		delResp, err := http.DefaultClient.Do(delReq)
		if err != nil {
			t.Fatal(err)
		}
		delResp.Body.Close()
		if delResp.StatusCode != http.StatusNoContent {
			t.Fatalf("delete = %d, want 204", delResp.StatusCode)
		}
	}
	del(second.SessionID, second.SenderToken)
	third := createSessionKey(t, srv.URL, newTestKey(t))
	// Releasing a paired session cannot raise waiting above the cap; the
	// release is refused and the session is removed rather than left paired.
	rel := postJSONAuth(t, srv.URL+"/v1/session/"+first.SessionID+"/release", ReleaseRequest{Epoch: joined.Epoch}, first.SenderToken)
	rel.Body.Close()
	if rel.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("release at waiting cap = %d, want 429", rel.StatusCode)
	}
	del(third.SessionID, third.SenderToken)
	createSessionKey(t, srv.URL, newTestKey(t))
}
