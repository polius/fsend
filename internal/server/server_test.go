package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/wire"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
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

// postJSONAuth posts like a current client (protocol header set), with an
// optional bearer role token.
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

// setClientHeaders marks req as coming from a current fsend client.
func setClientHeaders(req *http.Request) {
	req.Header.Set(ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
}

// Rooms are 4-letter values; the wire carries their opaque room ID.
const (
	testRoom  = "abcd"
	testRoom2 = "efgh"
)

// roomFor returns a distinct valid room for each small index.
func roomFor(i int) string {
	alphabet := "abcdefghjkmnpqrstuvwxyz"
	var b [4]byte
	for j := 3; j >= 0; j-- {
		b[j] = alphabet[i%len(alphabet)]
		i /= len(alphabet)
	}
	return string(b[:])
}

func roomIDFor(room string) string {
	id, err := code.RoomID(room)
	if err != nil {
		panic(err)
	}
	return id
}

func createSessionReq(room string) CreateSessionRequest {
	return CreateSessionRequest{ClientVersion: "test", RoomID: roomIDFor(room)}
}

func joinRoomReq(room string) JoinRoomRequest {
	return JoinRoomRequest{ClientVersion: "test", RoomID: roomIDFor(room)}
}

// createSession POSTs /v1/session with the given room and decodes the
// response. Fails the test on any non-200.
func createSession(t *testing.T, baseURL, room string) CreateSessionResponse {
	t.Helper()
	resp := postJSON(t, baseURL+"/v1/session", createSessionReq(room))
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("create status = %d", resp.StatusCode)
	}
	var body CreateSessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

// joinRoom POSTs the room lookup and decodes its candidate list.
func joinRoom(t *testing.T, baseURL, room string) JoinRoomResponse {
	t.Helper()
	resp := postJSON(t, baseURL+"/v1/session/join", joinRoomReq(room))
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("join room status = %d", resp.StatusCode)
	}
	var out JoinRoomResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// pairSession claims a candidate session with a fresh nonce.
func pairSession(t *testing.T, baseURL, sessionID, nonce string) (int, JoinSessionResponse) {
	t.Helper()
	resp := postJSON(t, baseURL+"/v1/session/"+sessionID+"/pair", JoinSessionRequest{ClientVersion: "test", Nonce: nonce})
	defer func() { _ = resp.Body.Close() }()
	var out JoinSessionResponse
	if resp.StatusCode == 200 {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, out
}

func TestCreateSession_HappyPath(t *testing.T) {
	srv := newTestServer(t)
	body := createSession(t, srv.URL, testRoom)
	if body.SessionID == "" {
		t.Error("expected non-empty session_id")
	}
	if body.TTLSeconds <= 0 {
		t.Errorf("expected positive TTL, got %d", body.TTLSeconds)
	}
}

// Create requires a well-formed opaque room ID. Literal rooms, full codes
// and malformed IDs are rejected.
func TestCreateSession_RejectsMissingOrMalformedRoomID(t *testing.T) {
	srv := newTestServer(t)
	for _, tc := range []struct {
		name   string
		roomID string
	}{
		{"missing", ""},
		{"literal room", "abcd"},
		{"full code", "abc-defg-jkm"},
		{"too short", "b140b39a6d6168f7"},
		{"non-hex", "b140b39a6d6168f7111d1e3b0fbf0e4z"},
		{"uppercase", "B140B39A6D6168F7111D1E3B0FBF0E44"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := postJSON(t, srv.URL+"/v1/session", CreateSessionRequest{RoomID: tc.roomID})
			defer resp.Body.Close()
			if resp.StatusCode != 400 {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

// Multiple senders can wait in the same room; the room lookup returns a
// shuffled candidate list rather than rejecting a collision.
func TestCreateSession_MultipleWaitersSameRoom(t *testing.T) {
	srv := newTestServer(t)
	a := createSession(t, srv.URL, testRoom)
	b := createSession(t, srv.URL, testRoom)
	if a.SessionID == b.SessionID {
		t.Fatal("two create calls returned the same session ID")
	}
	cands := joinRoom(t, srv.URL, testRoom).Candidates
	if len(cands) != 2 {
		t.Fatalf("candidates = %d, want 2", len(cands))
	}
	ids := map[string]bool{cands[0].SessionID: true, cands[1].SessionID: true}
	if !ids[a.SessionID] || !ids[b.SessionID] {
		t.Errorf("candidate IDs %v do not match created %q and %q", ids, a.SessionID, b.SessionID)
	}
}

func TestJoin_HappyPath(t *testing.T) {
	srv := newTestServer(t)
	create := createSession(t, srv.URL, testRoom)

	cands := joinRoom(t, srv.URL, testRoom).Candidates
	if len(cands) != 1 || cands[0].SessionID != create.SessionID {
		t.Fatalf("candidates = %+v, want the created session %q", cands, create.SessionID)
	}
	status, pair := pairSession(t, srv.URL, create.SessionID, "n1")
	if status != 200 {
		t.Fatalf("pair status = %d", status)
	}
	if pair.SessionID != create.SessionID {
		t.Errorf("session id mismatch: %q vs %q", pair.SessionID, create.SessionID)
	}
}

// TestCreateAndJoin_AdvertiseRelayAddr locks in the deferred-allocation
// contract: create/join carry the STUN/relay address so the client can
// gather srflx candidates without allocating a slot. Empty when no relay.
func TestCreateAndJoin_AdvertiseRelayAddr(t *testing.T) {
	t.Run("with relay", func(t *testing.T) {
		s := New(Config{ServerVersion: "0.0.0-test", UnpairedTTL: 2 * time.Second, PairedTTL: 5 * time.Second, MaxSessionsPerIP: 10, MaxNewSessionsPerMin: 100})
		s.WithRelay(&fakeRelay{tok: relay.Token{1}}, 9999)
		ts := httptest.NewServer(s.Handler())
		defer ts.Close()

		create := createSession(t, ts.URL, testRoom)
		if !strings.HasSuffix(create.RelayAddr, ":9999") {
			t.Errorf("create relay_addr = %q, want host:9999", create.RelayAddr)
		}
		if create.RelayForwardingDisabled {
			t.Error("relay_forwarding_disabled should be false when forwarding is on")
		}
		roomResp := postJSON(t, ts.URL+"/v1/session/join", joinRoomReq(testRoom))
		var roomBody JoinRoomResponse
		_ = json.NewDecoder(roomResp.Body).Decode(&roomBody)
		roomResp.Body.Close()
		if !strings.HasSuffix(roomBody.RelayAddr, ":9999") {
			t.Errorf("room join relay_addr = %q, want host:9999", roomBody.RelayAddr)
		}
		status, join := pairSession(t, ts.URL, create.SessionID, "n1")
		if status != 200 || !strings.HasSuffix(join.RelayAddr, ":9999") {
			t.Errorf("pair status=%d relay_addr = %q, want host:9999", status, join.RelayAddr)
		}
	})
	t.Run("relay forwarding disabled", func(t *testing.T) {
		s := New(Config{ServerVersion: "0.0.0-test", UnpairedTTL: 2 * time.Second, PairedTTL: 5 * time.Second, MaxSessionsPerIP: 10, MaxNewSessionsPerMin: 100})
		s.WithRelay(&fakeRelay{tok: relay.Token{1}, noForward: true}, 9999)
		ts := httptest.NewServer(s.Handler())
		defer ts.Close()

		create := createSession(t, ts.URL, testRoom)
		if create.RelayAddr == "" {
			t.Error("relay_addr must still be set in STUN-only mode (it's the STUN server)")
		}
		if !create.RelayForwardingDisabled {
			t.Error("relay_forwarding_disabled should be true in STUN-only mode")
		}
	})
	t.Run("no relay", func(t *testing.T) {
		srv := newTestServer(t)
		if got := createSession(t, srv.URL, testRoom).RelayAddr; got != "" {
			t.Errorf("relay_addr = %q, want empty when no relay wired", got)
		}
	})
}

func TestJoin_NotFound(t *testing.T) {
	srv := newTestServer(t)
	resp := postJSON(t, srv.URL+"/v1/session/join", joinRoomReq(testRoom))
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
}

func TestJoin_AlreadyClaimed(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testRoom)
	if code, _ := pairSession(t, srv.URL, created.SessionID, "n1"); code != 200 {
		t.Fatalf("first pair = %d", code)
	}
	if code, _ := pairSession(t, srv.URL, created.SessionID, "n2"); code != 409 {
		t.Errorf("second pair = %d, want 409", code)
	}
}

func TestWait_PairedReleases(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testRoom)

	// Sender starts waiting in a goroutine.
	var wg sync.WaitGroup
	var waitStatus int
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.RoleToken)
		defer resp.Body.Close()
		waitStatus = resp.StatusCode
	}()
	time.Sleep(50 * time.Millisecond) // ensure waiter is parked

	// Receiver pairs → wakeup.
	if code, _ := pairSession(t, srv.URL, created.SessionID, "n1"); code != 200 {
		t.Fatalf("pair = %d", code)
	}

	wg.Wait()
	if waitStatus != 200 {
		t.Errorf("wait status = %d, want 200", waitStatus)
	}
}

func TestWait_Timeout(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testRoom)

	resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.RoleToken)
	defer resp.Body.Close()
	// LongPollTimeout in test is 500ms.
	if resp.StatusCode != 204 {
		t.Errorf("expected 204 on timeout, got %d", resp.StatusCode)
	}
}

// /wait must sit behind the same per-IP budget as create/join.
// Before this, it answered 404/204 unthrottled for the exact lookup
// join rate-limits — a free existence oracle over the slot space.
func TestWait_UnknownSlotIsRateLimited(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 3,
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	notFound, throttled := 0, 0
	for i := 0; i < 6; i++ {
		resp := postJSON(t, srv.URL+"/v1/session/unknown-session-id/wait", WaitRequest{})
		_ = resp.Body.Close()
		switch resp.StatusCode {
		case 404:
			notFound++
		case 429:
			throttled++
		default:
			t.Fatalf("unexpected status %d at i=%d", resp.StatusCode, i)
		}
	}
	if notFound != 3 || throttled != 3 {
		t.Errorf("got %d×404 + %d×429, want 3+3 (probes must hit the budget)", notFound, throttled)
	}
}

// The sender's legitimate poll cadence must never trip the /wait rate
// limit: one Create plus a /wait every LongPollTimeout (25s in prod) is
// ~3 events/min against a 60/min budget — even five concurrent sessions
// behind one NAT stay comfortably under. Simulated against the bucket
// directly so the test covers a full hour without sleeping.
func TestWaitRateLimit_PollCadenceStaysUnderBudget(t *testing.T) {
	s := New(Config{MaxNewSessionsPerMin: 60}) // prod default: 60 new sessions/min, 25s long-poll
	const senders = 5                          // MaxSessionsPerIP default — worst legitimate case
	now := time.Now()

	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	for i := 0; i < senders; i++ {
		if !s.allowNewSessionLocked("1.2.3.4", now) {
			t.Fatalf("create #%d throttled", i+1)
		}
	}
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += s.cfg.LongPollTimeout {
		for i := 0; i < senders; i++ {
			if !s.allowNewSessionLocked("1.2.3.4", now.Add(elapsed)) {
				t.Fatalf("wait poll at +%v throttled — legitimate cadence must never 429", elapsed)
			}
		}
	}
}

func TestHealth(t *testing.T) {
	srv := newTestServer(t)
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Errorf("health status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get(ProtocolHeader); got != "" {
		t.Errorf("/health leaked protocol header %q", got)
	}
	// Decode into a raw map: /health must expose status only — no version
	// or uptime, so an unauthenticated caller can't fingerprint the build.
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
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Errorf("root status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "up and running") {
		t.Errorf("root body = %q", body)
	}

	// {$} must not turn into a catch-all: unknown paths still 404.
	resp404, err := http.Get(srv.URL + "/nope")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp404.Body.Close() }()
	if resp404.StatusCode != 404 {
		t.Errorf("unknown path status = %d, want 404", resp404.StatusCode)
	}
}

// TestCandidates_RoutedByRoleToken proves the demux works for two peers
// sharing a public IP (same NAT) — the old source-IP heuristic mis-
// attributed every push to the first arrival and stranded the receiver
// with zero remote candidates. The bearer token decouples routing from
// IP entirely.
func TestCandidates_RoutedByRoleToken(t *testing.T) {
	srv := newTestServer(t)

	c := createSession(t, srv.URL, testRoom)

	status, j := pairSession(t, srv.URL, c.SessionID, "n1")
	if status != 200 {
		t.Fatalf("pair status = %d", status)
	}

	push := func(token, candidate string) int {
		body, _ := json.Marshal(CandidatesPushRequest{Candidates: []string{candidate}})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/session/"+c.SessionID+"/candidates", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	pull := func(token string) []string {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/session/"+c.SessionID+"/candidates?since=0", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == 204 {
			return nil
		}
		var out CandidatesPullResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.Candidates
	}

	if got := push(c.RoleToken, "sender-cand-1"); got != 204 {
		t.Fatalf("sender push status %d", got)
	}
	if got := push(j.RoleToken, "receiver-cand-1"); got != 204 {
		t.Fatalf("receiver push status %d", got)
	}

	senderSees := pull(c.RoleToken) // should see receiver's
	receiverSees := pull(j.RoleToken)
	if len(senderSees) != 1 || senderSees[0] != "receiver-cand-1" {
		t.Errorf("sender saw %v, want [receiver-cand-1]", senderSees)
	}
	if len(receiverSees) != 1 || receiverSees[0] != "sender-cand-1" {
		t.Errorf("receiver saw %v, want [sender-cand-1]", receiverSees)
	}

	// No token / wrong token → 401.
	body, _ := json.Marshal(CandidatesPushRequest{Candidates: []string{"x"}})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/session/"+c.SessionID+"/candidates", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("missing token: status = %d, want 401", resp.StatusCode)
	}
}

// A negative since used to slice theirs[-1:] and panic the handler.
func TestPullCandidates_NegativeSince(t *testing.T) {
	srv := newTestServer(t)

	c := createSession(t, srv.URL, testRoom)

	status, j := pairSession(t, srv.URL, c.SessionID, "n1")
	if status != 200 {
		t.Fatalf("pair status = %d", status)
	}

	body, _ := json.Marshal(CandidatesPushRequest{Candidates: []string{"receiver-cand-1"}})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/session/"+c.SessionID+"/candidates", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+j.RoleToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/session/"+c.SessionID+"/candidates?since=-1", nil)
	req.Header.Set("Authorization", "Bearer "+c.RoleToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("since=-1 request failed (handler panic?): %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("since=-1: status = %d, want 200", resp.StatusCode)
	}
	var out CandidatesPullResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if len(out.Candidates) != 1 || out.Candidates[0] != "receiver-cand-1" {
		t.Errorf("since=-1 candidates = %v, want [receiver-cand-1]", out.Candidates)
	}
}

func TestDeleteSession(t *testing.T) {
	srv := newTestServer(t)
	c := createSession(t, srv.URL, testRoom)

	// Delete without the role token must be rejected.
	noTok, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/session/"+c.SessionID, nil)
	noTokResp, err := http.DefaultClient.Do(noTok)
	if err != nil {
		t.Fatal(err)
	}
	noTokResp.Body.Close()
	if noTokResp.StatusCode != 401 {
		t.Errorf("delete without token: status = %d, want 401", noTokResp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/session/"+c.SessionID, nil)
	req.Header.Set("Authorization", "Bearer "+c.RoleToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 204 {
		t.Errorf("delete status = %d", resp.StatusCode)
	}

	// Looking up the deleted session's room should 404.
	jr := postJSON(t, srv.URL+"/v1/session/join", joinRoomReq(testRoom))
	defer jr.Body.Close()
	if jr.StatusCode != 404 {
		t.Errorf("expected 404 after delete, got %d", jr.StatusCode)
	}
}

// TestServerPassword_Gate verifies that the password-gated handler
// rejects unauthenticated requests with 401, accepts the configured
// password, and always leaves /health open so monitoring works
// without the secret.
func TestServerPassword_Gate(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
		ServerPassword:       "swordfish",
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	post := func(t *testing.T, path string, header string) int {
		t.Helper()
		body, _ := json.Marshal(createSessionReq(testRoom))
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		setClientHeaders(req)
		if header != "" {
			req.Header.Set(AuthHeader, header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if got := post(t, "/v1/session", ""); got != 401 {
		t.Errorf("missing X-Fsend-Auth: status = %d, want 401", got)
	}
	if got := post(t, "/v1/session", "wrong"); got != 401 {
		t.Errorf("wrong password: status = %d, want 401", got)
	}
	if got := post(t, "/v1/session", "swordfish"); got != 200 {
		t.Errorf("correct password: status = %d, want 200", got)
	}

	// /health is always open — monitoring must not need the secret.
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("health without auth: status = %d, want 200", resp.StatusCode)
	}
}

// TestServerPassword_OpenByDefault confirms the default config (no
// password) leaves every endpoint reachable — the public pairing server
// must not accidentally require auth after this feature lands.
func TestServerPassword_OpenByDefault(t *testing.T) {
	srv := newTestServer(t) // no ServerPassword set
	resp := postJSON(t, srv.URL+"/v1/session", createSessionReq(testRoom))
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("open server: status = %d, want 200", resp.StatusCode)
	}
}

// fakeRelay implements RelayAllocator with fixed responses, so the
// relay-status handler can be exercised without standing up a UDP relay.
type fakeRelay struct {
	tok         relay.Token
	reason      string
	maxBytes    uint64
	dead        bool
	noForward   bool
	allocErr    error
	allocCalls  int // number of Allocate() invocations
	budgetAfter int // if >0, Allocate reports the budget spent once allocCalls exceeds it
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

// /health must flip to 503/degraded once the relay read loop has died,
// so an orchestrator restarts the container instead of trusting a zombie.
func TestHealth_DegradedWhenRelayDead(t *testing.T) {
	s := New(Config{ServerVersion: "0.0.0-test"})
	s.WithRelay(&fakeRelay{dead: true}, 443)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	var h HealthResponse
	_ = json.NewDecoder(resp.Body).Decode(&h)
	if h.Status != "degraded" {
		t.Fatalf("status = %q, want degraded", h.Status)
	}
}

// /v1/relay/status must echo back the operator-set byte ceiling so the
// CLI can render a concrete error ("server limit 100 MB") instead of a
// generic "limit reached." Cap-hit carries the limit; idle just carries
// the reason (the timeout is fixed, no value to surface).
func TestRelayStatus_IncludesConfiguredLimits(t *testing.T) {
	cases := []struct {
		name      string
		reason    string
		wantBytes uint64
	}{
		{name: "cap_hit", reason: relay.ReasonCapHit, wantBytes: 100 * 1000 * 1000},
		{name: "idle", reason: relay.ReasonIdle},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			s := New(Config{
				ServerVersion:        "0.0.0-test",
				UnpairedTTL:          2 * time.Second,
				PairedTTL:            5 * time.Second,
				LongPollTimeout:      500 * time.Millisecond,
				MaxSessionsPerIP:     10,
				MaxNewSessionsPerMin: 100,
			})
			alloc := &fakeRelay{
				tok:      relay.Token{1, 2, 3, 4},
				reason:   c.reason,
				maxBytes: 100 * 1000 * 1000,
			}
			s.WithRelay(alloc, 9999)
			ts := httptest.NewServer(s.Handler())
			defer ts.Close()

			// Pair: create a session and allocate the relay token so
			// /relay/status has a token to look up.
			cr := createSession(t, ts.URL, testRoom)
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/relay/allocate",
				bytes.NewReader(mustJSON(t, RelayAllocateRequest{SessionID: cr.SessionID})))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+cr.RoleToken)
			alloced, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			alloced.Body.Close()
			if alloced.StatusCode != 200 {
				t.Fatalf("allocate: status = %d", alloced.StatusCode)
			}

			statusReq, _ := http.NewRequest(http.MethodGet,
				ts.URL+"/v1/relay/status?session_id="+cr.SessionID, nil)
			statusReq.Header.Set("Authorization", "Bearer "+cr.RoleToken)
			resp, err := http.DefaultClient.Do(statusReq)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var body RelayStatusResponse
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.State != "evicted" {
				t.Fatalf("state = %q, want evicted", body.State)
			}
			if body.Reason != c.reason {
				t.Errorf("reason = %q, want %q", body.Reason, c.reason)
			}
			if body.LimitBytes != c.wantBytes {
				t.Errorf("limit_bytes = %d, want %d", body.LimitBytes, c.wantBytes)
			}
		})
	}
}

// TestRelayAllocate_BudgetExhausted checks a spent daily budget surfaces as
// a 200 with the budget_exhausted flag (mirroring forwarding_disabled), so
// the client fails fast with a specific reason instead of reading an opaque
// 5xx as a generic connectivity failure.
func TestRelayAllocate_BudgetExhausted(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	s.WithRelay(&fakeRelay{tok: relay.Token{1, 2, 3, 4}, allocErr: relay.ErrBudgetExhausted}, 9999)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	cr := createSession(t, ts.URL, testRoom)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/relay/allocate",
		bytes.NewReader(mustJSON(t, RelayAllocateRequest{SessionID: cr.SessionID})))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cr.RoleToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body RelayAllocateResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if !body.BudgetExhausted {
		t.Errorf("budget_exhausted = false, want true")
	}
}

// TestRelayAllocate_BothPeersReuseToken locks in the lazy-once contract:
// the relay token is minted on the first peer's allocate and reused for the
// second, so the second peer never re-invokes Allocate. That's why a budget
// spent between the two calls can't refuse the second peer — it gets the
// cached token and converges via the in-flight breaker instead. The fake is
// rigged to report the budget spent on any *second* Allocate; that must
// never fire, proving the reuse.
func TestRelayAllocate_BothPeersReuseToken(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	fr := &fakeRelay{tok: relay.Token{9, 9, 9}, budgetAfter: 1}
	s.WithRelay(fr, 9999)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	cr := createSession(t, ts.URL, testRoom)
	status, jr := pairSession(t, ts.URL, cr.SessionID, "n1")
	if status != 200 {
		t.Fatalf("pair status = %d", status)
	}

	sStatus, sBody := postRelayAllocate(t, ts.URL, cr.SessionID, cr.RoleToken)
	rStatus, rBody := postRelayAllocate(t, ts.URL, jr.SessionID, jr.RoleToken)

	if sStatus != 200 || rStatus != 200 {
		t.Fatalf("allocate status: sender=%d receiver=%d, want 200/200", sStatus, rStatus)
	}
	if sBody.SessionToken == "" {
		t.Fatal("sender got an empty relay token")
	}
	if rBody.SessionToken != sBody.SessionToken {
		t.Errorf("token mismatch: sender=%q receiver=%q (both peers must share one token)",
			sBody.SessionToken, rBody.SessionToken)
	}
	if rBody.BudgetExhausted {
		t.Error("second peer got budget_exhausted; it must reuse the cached token, not re-allocate")
	}
	if fr.allocCalls != 1 {
		t.Errorf("Allocate called %d times, want 1 (second peer must reuse the cached token)", fr.allocCalls)
	}
}

// postRelayAllocate POSTs /v1/relay/allocate as one session peer and returns
// the status and decoded body.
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

// TestRelayAllocate_ForwardingDisabledFlag checks the allocate response
// mirrors the relay's forwarding mode: the flag is set only in stun-only
// mode, and RelayAddr is always populated (it's the STUN server).
func TestRelayAllocate_ForwardingDisabledFlag(t *testing.T) {
	cases := []struct {
		name      string
		noForward bool
		want      bool
	}{
		{name: "forwarding", noForward: false, want: false},
		{name: "stun_only", noForward: true, want: true},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			s := New(Config{
				ServerVersion:        "0.0.0-test",
				UnpairedTTL:          2 * time.Second,
				PairedTTL:            5 * time.Second,
				MaxSessionsPerIP:     10,
				MaxNewSessionsPerMin: 100,
			})
			s.WithRelay(&fakeRelay{tok: relay.Token{1, 2, 3, 4}, noForward: c.noForward}, 9999)
			ts := httptest.NewServer(s.Handler())
			defer ts.Close()

			cr := createSession(t, ts.URL, testRoom)
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/relay/allocate",
				bytes.NewReader(mustJSON(t, RelayAllocateRequest{SessionID: cr.SessionID})))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+cr.RoleToken)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var body RelayAllocateResponse
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.ForwardingDisabled != c.want {
				t.Errorf("forwarding_disabled = %v, want %v", body.ForwardingDisabled, c.want)
			}
			if body.RelayAddr == "" {
				t.Error("relay_addr must be set even in stun-only mode (it's the STUN server)")
			}
		})
	}
}

// TestRelayStatus_RequiresRoleToken confirms a caller who knows only the
// session_id (no role token) can't probe relay state: the handler returns
// "unknown", indistinguishable from a nonexistent session.
func TestRelayStatus_RequiresRoleToken(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	s.WithRelay(&fakeRelay{tok: relay.Token{1, 2, 3, 4}, reason: relay.ReasonCapHit, maxBytes: 1}, 9999)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	cr := createSession(t, ts.URL, testRoom)
	allocReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/relay/allocate",
		bytes.NewReader(mustJSON(t, RelayAllocateRequest{SessionID: cr.SessionID})))
	allocReq.Header.Set("Authorization", "Bearer "+cr.RoleToken)
	alloced, err := http.DefaultClient.Do(allocReq)
	if err != nil {
		t.Fatal(err)
	}
	alloced.Body.Close()

	// No Authorization header → must not reveal the evicted state.
	resp, err := http.Get(ts.URL + "/v1/relay/status?session_id=" + cr.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body RelayStatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.State != "unknown" {
		t.Errorf("unauthorized status probe = %q, want unknown", body.State)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestRateLimitKey nails down the abuse-prevention contract: every IP
// inside one v6 /64 must map to the same key, every v4 host gets its
// own. We deliberately do NOT depend on whether the input was
// shortest-form or canonical (CIDR comparisons should be transparent to
// that). Garbage in (non-IP strings) is preserved verbatim so callers
// that pass arbitrary tokens stay coherent.
func TestRateLimitKey(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		// v4: full /32 preserved.
		{"1.2.3.4", "1.2.3.4"},
		{"127.0.0.1", "127.0.0.1"},

		// v6: collapse to /64 (low 64 bits zeroed).
		{"2001:db8:abcd:1234::1", "2001:db8:abcd:1234::/64"},
		{"2001:db8:abcd:1234::dead:beef", "2001:db8:abcd:1234::/64"},
		{"2001:db8:abcd:1234:5678:9abc:def0:1234", "2001:db8:abcd:1234::/64"},

		// v6 loopback: a /128 in ::/0, masked /64 is still ::/0 → "::".
		{"::1", "::/64"},

		// Garbage passes through.
		{"not-an-ip", "not-an-ip"},
		{"", ""},
	}
	for _, c := range cases {
		if got := rateLimitKey(c.in); got != c.want {
			t.Errorf("rateLimitKey(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestRateLimitKey_V6CollapsesDistinct128s is the empirical contract: two
// different /128s in the same /64 must hit the same rate-limit identity.
// If this regresses, the abuse scenario where one peer rotates its /128
// to bypass MaxNewSessionsPerMin re-opens silently.
func TestRateLimitKey_V6CollapsesDistinct128s(t *testing.T) {
	a := rateLimitKey("2001:db8:abcd:1234::1")
	b := rateLimitKey("2001:db8:abcd:1234:ffff:ffff:ffff:fffe")
	if a != b {
		t.Fatalf("two /128s in the same /64 produced different keys: %q vs %q", a, b)
	}
	// Different /64s must NOT collide.
	c := rateLimitKey("2001:db8:abcd:5678::1")
	if a == c {
		t.Fatalf("different /64s produced the same key: %q", a)
	}
}

// TestRateLimit_V6BypassClosed exercises the end-to-end abuse path: the
// pre-fix server treats every /128 as a fresh identity, so 35 sessions
// from different /128 inside one /64 sailed through. After the fix the
// per-/64 cap (MaxSessionsPerIP) bites at request N+1.
func TestRateLimit_V6BypassClosed(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     5,
		MaxNewSessionsPerMin: 1000, // we want concurrent-sessions cap to bite, not rate
	})
	h := s.Handler()

	ok, throttled := 0, 0
	for i := 0; i < 20; i++ {
		// Distinct slot per request so the concurrent-sessions cap is
		// what bites, not a slot collision.
		code := postCreateDirect(t, h,
			"[2001:db8:abcd:1234::"+itoaHex(i+1)+"]:443",
			roomFor(i+1))
		switch code {
		case 200:
			ok++
		case 429:
			throttled++
		default:
			t.Fatalf("unexpected status %d at i=%d", code, i)
		}
	}
	if ok != 5 {
		t.Errorf("ok = %d, want 5 (MaxSessionsPerIP must clamp the /64)", ok)
	}
	if throttled != 15 {
		t.Errorf("throttled = %d, want 15", throttled)
	}
}

// postCreateDirect drives the create handler with a forged RemoteAddr —
// the only way to vary the source address across requests, since clientIP
// keys on the connection peer rather than spoofable headers.
func postCreateDirect(t *testing.T, h http.Handler, remote, room string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "/v1/session",
		bytes.NewReader(mustJSON(t, createSessionReq(room))))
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

// TestRateLimit_ProxyHeadersIgnored locks in the spoofing fix: X-Real-IP
// and X-Forwarded-For are attacker-controlled, so rotating them must not
// mint fresh rate-limit identities.
func TestRateLimit_ProxyHeadersIgnored(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          time.Hour,
		PairedTTL:            time.Hour,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     0,
		MaxNewSessionsPerMin: 3,
	})
	h := s.Handler()

	ok, throttled := 0, 0
	for i := 0; i < 8; i++ {
		req, err := http.NewRequest(http.MethodPost, "/v1/session",
			bytes.NewReader(mustJSON(t, createSessionReq(roomFor(i+1)))))
		if err != nil {
			t.Fatal(err)
		}
		req.RemoteAddr = "203.0.113.7:4444"
		setClientHeaders(req)
		req.Header.Set("X-Real-IP", fmt.Sprintf("10.99.0.%d", i+1))
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("10.99.1.%d, 10.0.0.1", i+1))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		switch rec.Code {
		case 200:
			ok++
		case 429:
			throttled++
		default:
			t.Fatalf("unexpected status %d at i=%d", rec.Code, i)
		}
	}
	if ok != 3 || throttled != 5 {
		t.Errorf("ok=%d throttled=%d, want 3/5 (spoofed headers must not bypass the cap)", ok, throttled)
	}
}

// TestSessionCaps_ZeroMeansUnlimited locks in the operator escape hatch:
// 0 disables the per-IP concurrency and per-minute rate caps entirely.
// A regression here (e.g. Default() re-mapping 0→5) would silently
// re-impose a limit the operator explicitly removed — or, worse, turn 0
// into "block everything" via the >= comparison.
func TestSessionCaps_ZeroMeansUnlimited(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          time.Hour,
		PairedTTL:            time.Hour,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     0, // unlimited concurrency
		MaxNewSessionsPerMin: 0, // unlimited rate
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	// 20 sessions from one IP would clamp to 5 (or 429 on rate) under the
	// defaults; with both caps at 0 every create must succeed.
	const n = 20
	for i := 0; i < n; i++ {
		body := mustJSON(t, createSessionReq(testRoom))
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/session", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		setClientHeaders(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("create #%d: status %d, want 200 (caps disabled)", i+1, resp.StatusCode)
		}
	}
}

// TestEvict_PrunesIPBucket locks in the cleanup contract: rate-limit
// buckets whose stamps have all aged out must be evicted, so the map
// doesn't grow unbounded as new IPs touch the server.
func TestEvict_PrunesIPBucket(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          time.Hour,
		PairedTTL:            time.Hour,
		MaxSessionsPerIP:     100,
		MaxNewSessionsPerMin: 100,
	})
	// Seed buckets directly (the public path requires HTTP requests, but
	// the eviction contract is on the data structure).
	now := time.Now()
	s.limitMu.Lock()
	s.ipBucket["fresh"] = &rateBucket{tokens: 1, last: now.Add(-10 * time.Second)}
	s.ipBucket["stale"] = &rateBucket{tokens: 1, last: now.Add(-2 * time.Minute)}
	s.limitMu.Unlock()

	s.evict(now)

	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	if _, ok := s.ipBucket["fresh"]; !ok {
		t.Error("fresh bucket should still be present")
	}
	if _, ok := s.ipBucket["stale"]; ok {
		t.Error("stale bucket should have been evicted")
	}
}

// TestEvict_AbandonedSession: a waiting session whose sender stopped
// polling /wait is reclaimed after AbandonedTTL (freeing its per-IP
// slot) long before UnpairedTTL; a still-polling one survives.
func TestEvict_AbandonedSession(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          time.Hour,
		AbandonedTTL:         5 * time.Minute,
		PairedTTL:            time.Hour,
		MaxSessionsPerIP:     100,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	alive := createSession(t, srv.URL, testRoom)
	dead := createSession(t, srv.URL, testRoom2)
	now := time.Now()
	for _, tc := range []struct {
		id       string
		lastSeen time.Time
	}{{alive.SessionID, now.Add(-30 * time.Second)}, {dead.SessionID, now.Add(-6 * time.Minute)}} {
		sh, sess, ok := s.lockSession(tc.id)
		if !ok {
			t.Fatalf("session %s not found", tc.id)
		}
		sess.CreatedAt = now.Add(-10 * time.Minute)
		sess.LastSeen = tc.lastSeen
		sh.mu.Unlock()
	}

	s.evict(now)

	if sh, _, ok := s.lockSession(alive.SessionID); ok {
		sh.mu.Unlock()
	} else {
		t.Error("recently-polled session should survive")
	}
	if sh, _, ok := s.lockSession(dead.SessionID); ok {
		sh.mu.Unlock()
		t.Error("abandoned session should have been reclaimed")
	}
	s.limitMu.Lock()
	got := s.ipCounts[rateLimitKey("127.0.0.1")]
	s.limitMu.Unlock()
	if got != 1 {
		t.Errorf("ipCounts = %d, want 1 (dead session's slot freed)", got)
	}
}

func itoaHex(n int) string {
	const hex = "0123456789abcdef"
	if n == 0 {
		return "0"
	}
	var buf [16]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = hex[n&0xF]
		n >>= 4
	}
	return string(buf[i:])
}
