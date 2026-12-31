package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func releaseSessionReq(t *testing.T, baseURL, sessionID, token string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/session/"+sessionID+"/release", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	setClientHeaders(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func postStatus(t *testing.T, url string, body any, token string) int {
	t.Helper()
	resp := postJSONAuth(t, url, body, token)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestRoomEntry_LifecycleAndMetrics(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          time.Hour,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	created := createSession(t, srv.URL, testRoom)
	if got := s.activeRooms.Load(); got != 1 {
		t.Fatalf("rooms active after create = %d, want 1", got)
	}
	status, pair := pairSession(t, srv.URL, created.SessionID, "n1")
	if status != 200 {
		t.Fatalf("pair status = %d", status)
	}
	if got := s.activeRooms.Load(); got != 0 {
		t.Fatalf("rooms active after pair = %d, want 0 (paired session leaves the room)", got)
	}
	if got := releaseSessionReq(t, srv.URL, created.SessionID, created.RoleToken); got != 204 {
		t.Fatalf("release status = %d, want 204", got)
	}
	if got := s.activeRooms.Load(); got != 1 {
		t.Fatalf("rooms active after release = %d, want 1", got)
	}
	// The receiver's token is cleared once the sender has released the
	// pairing, so the receiver's stale release is rejected rather than
	// toggling the room again.
	if got := releaseSessionReq(t, srv.URL, created.SessionID, pair.RoleToken); got != 401 {
		t.Fatalf("stale receiver release = %d, want 401", got)
	}
	if got := releaseSessionReq(t, srv.URL, created.SessionID, created.RoleToken); got != 204 {
		t.Fatalf("idempotent sender release = %d, want 204", got)
	}
	if got := releaseSessionReq(t, srv.URL, created.SessionID, created.RoleToken); got != 204 {
		t.Fatalf("second idempotent sender release = %d, want 204", got)
	}
}

func TestRoom_WaiterCap(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		MaxWaitersPerRoom:    2,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	createSession(t, srv.URL, testRoom)
	createSession(t, srv.URL, testRoom)
	resp := postJSON(t, srv.URL+"/v1/session", CreateSessionRequest{Room: testRoom})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("third waiter status = %d, want 503", resp.StatusCode)
	}
	if got := s.met.rejRoomLimit.Load(); got != 1 {
		t.Errorf("room_limit rejections = %d, want 1", got)
	}
	// A different room is unaffected.
	createSession(t, srv.URL, testRoom2)
}

func TestGlobal_CapacityCap(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		MaxWaitingSessions:   2,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	a := createSession(t, srv.URL, testRoom)
	createSession(t, srv.URL, testRoom2)

	resp := postJSON(t, srv.URL+"/v1/session", CreateSessionRequest{Room: roomFor(7)})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("over-capacity create status = %d, want 503", resp.StatusCode)
	}
	if got := s.met.rejCapacity.Load(); got != 1 {
		t.Errorf("capacity rejections = %d, want 1", got)
	}

	// Deleting one session frees capacity.
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/session/"+a.SessionID, nil)
	req.Header.Set("Authorization", "Bearer "+a.RoleToken)
	del, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	del.Body.Close()
	if del.StatusCode != 204 {
		t.Fatalf("delete status = %d", del.StatusCode)
	}
	createSession(t, srv.URL, roomFor(7))
}

func TestRoom_PerRoomJoinLimit(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		MaxRoomJoinsPerMin:   2,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	createSession(t, srv.URL, testRoom)
	for i := 0; i < 2; i++ {
		joinRoom(t, srv.URL, testRoom)
	}
	resp := postJSON(t, srv.URL+"/v1/session/"+testRoom+"/join", JoinRoomRequest{})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third room join status = %d, want 429", resp.StatusCode)
	}
	// Another room has its own room bucket.
	createSession(t, srv.URL, testRoom2)
	joinRoom(t, srv.URL, testRoom2)
}

func TestGlobal_JoinLimit(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		MaxJoinsPerMin:       2,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	createSession(t, srv.URL, testRoom)
	for i := 0; i < 2; i++ {
		joinRoom(t, srv.URL, testRoom)
	}
	resp := postJSON(t, srv.URL+"/v1/session/"+testRoom+"/join", JoinRoomRequest{})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third global join status = %d, want 429", resp.StatusCode)
	}
}

func TestRelease_ReturnsCandidateToRoom(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	a := createSession(t, srv.URL, testRoom)
	b := createSession(t, srv.URL, testRoom)
	status, pair := pairSession(t, srv.URL, a.SessionID, "n1")
	if status != 200 {
		t.Fatalf("pair status = %d", status)
	}
	if got := releaseSessionReq(t, srv.URL, a.SessionID, pair.RoleToken); got != 204 {
		t.Fatalf("receiver release status = %d", got)
	}
	cands := joinRoom(t, srv.URL, testRoom).Candidates
	if len(cands) != 2 {
		t.Fatalf("candidates after release = %d, want 2", len(cands))
	}
	seen := map[string]bool{}
	for _, c := range cands {
		seen[c.SessionID] = true
	}
	if !seen[a.SessionID] || !seen[b.SessionID] {
		t.Errorf("candidates = %v, want both %q and %q", seen, a.SessionID, b.SessionID)
	}
}

func TestRelease_EvictsOldestWhenRoomRefills(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		MaxWaitersPerRoom:    2,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	a := createSession(t, srv.URL, testRoom)
	b := createSession(t, srv.URL, testRoom)
	if code, _ := pairSession(t, srv.URL, a.SessionID, "n1"); code != 200 {
		t.Fatalf("pair status = %d", code)
	}
	c := createSession(t, srv.URL, testRoom) // room now has b, c
	if got := releaseSessionReq(t, srv.URL, a.SessionID, a.RoleToken); got != 204 {
		t.Fatalf("release status = %d", got)
	}
	cands := joinRoom(t, srv.URL, testRoom).Candidates
	seen := map[string]bool{}
	for _, cand := range cands {
		seen[cand.SessionID] = true
	}
	if len(cands) != 2 || !seen[a.SessionID] || !seen[c.SessionID] || seen[b.SessionID] {
		t.Fatalf("candidates after release = %v, want a and c (oldest b evicted)", seen)
	}
	if code, _ := pairSession(t, srv.URL, b.SessionID, "nb"); code != http.StatusNotFound {
		t.Errorf("evicted candidate pair = %d, want 404", code)
	}
}

func TestJoinRoom_EmptyLookupDoesNotAllocate(t *testing.T) {
	s := New(Config{ServerVersion: "0.0.0-test"})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	resp := postJSON(t, srv.URL+"/v1/session/"+testRoom+"/join", JoinRoomRequest{})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("empty room join status = %d, want 404", resp.StatusCode)
	}
	if got := s.activeRooms.Load(); got != 0 {
		t.Errorf("rooms active = %d, want 0", got)
	}
}

func TestShardFor_ConsistentAndDistributed(t *testing.T) {
	s := New(Config{})
	seen := map[*roomShard]bool{}
	for k := uint32(0); k < roomShardCount; k++ {
		same := s.shardFor(k)
		if same != s.shardFor(k) {
			t.Fatalf("shardFor(%d) is not deterministic", k)
		}
		seen[same] = true
	}
	if len(seen) != roomShardCount {
		t.Errorf("keys 0..%d hit %d shards, want all %d", roomShardCount-1, len(seen), roomShardCount)
	}
}

func TestPair_TentativeExpiresBackToRoomAndConfirmStopsIt(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          time.Hour,
		PairedTTL:            time.Hour,
		TentativeTTL:         time.Hour,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	created := createSession(t, srv.URL, testRoom)
	if code, _ := pairSession(t, srv.URL, created.SessionID, "n1"); code != 200 {
		t.Fatalf("pair status = %d", code)
	}
	waitResp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.RoleToken)
	var wr WaitResponse
	_ = json.NewDecoder(waitResp.Body).Decode(&wr)
	waitResp.Body.Close()
	if wr.PairID == "" {
		t.Fatal("WaitResponse missing pair_id")
	}
	// Before confirmation, push the tentative start past its lease and ask
	// state: the sender should be back in the room, not hidden.
	sh, sess, ok := s.lockSession(created.SessionID)
	if !ok {
		t.Fatal("session not found")
	}
	sess.PairedAt = time.Now().Add(-2 * time.Hour)
	sh.mu.Unlock()
	st := getJSONReq(t, srv.URL+"/v1/session/"+created.SessionID+"/state", created.RoleToken)
	if st.State != "waiting" || st.PairID != "" {
		t.Fatalf("expired tentative state = %+v, want waiting", st)
	}
	cands := joinRoom(t, srv.URL, testRoom).Candidates
	if len(cands) != 1 || cands[0].SessionID != created.SessionID {
		t.Fatalf("expired tentative sender not back in room: %+v", cands)
	}

	// Pair again, confirm with the new pair ID: the room is released and the
	// session stays paired past the tentative TTL.
	if code, _ := pairSession(t, srv.URL, created.SessionID, "n2"); code != 200 {
		t.Fatalf("second pair status = %d", code)
	}
	waitResp = postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.RoleToken)
	wr = WaitResponse{}
	_ = json.NewDecoder(waitResp.Body).Decode(&wr)
	waitResp.Body.Close()
	if wr.PairID == "" {
		t.Fatal("second WaitResponse missing pair_id")
	}
	confirmURL := srv.URL + "/v1/session/" + created.SessionID + "/confirm"
	if got := postStatus(t, confirmURL, ConfirmRequest{PairID: "wrong"}, created.RoleToken); got != http.StatusConflict {
		t.Fatalf("confirm wrong pair_id = %d, want 409", got)
	}
	if got := postStatus(t, confirmURL, ConfirmRequest{PairID: wr.PairID}, "receiver-token"); got != http.StatusUnauthorized {
		t.Fatalf("confirm with bad token = %d, want 401", got)
	}
	if got := postStatus(t, confirmURL, ConfirmRequest{PairID: wr.PairID}, created.RoleToken); got != http.StatusNoContent {
		t.Fatalf("confirm status = %d, want 204", got)
	}
	if got := s.snapshot().SessionsPairedTotal; got != 1 {
		t.Errorf("sessions_paired_total = %d, want 1 (confirm only)", got)
	}
	sh, sess, ok = s.lockSession(created.SessionID)
	if !ok {
		t.Fatal("session not found after confirm")
	}
	sess.PairedAt = time.Now().Add(-2 * time.Hour)
	sh.mu.Unlock()
	st = getJSONReq(t, srv.URL+"/v1/session/"+created.SessionID+"/state", created.RoleToken)
	if st.State != "paired" || st.PairID != wr.PairID {
		t.Fatalf("confirmed state = %+v, want paired with pair id", st)
	}
	if got := releaseSessionReq(t, srv.URL, created.SessionID, created.RoleToken); got != 204 {
		t.Fatalf("release = %d", got)
	}
	st = getJSONReq(t, srv.URL+"/v1/session/"+created.SessionID+"/state", created.RoleToken)
	if st.State != "waiting" {
		t.Fatalf("state after release = %+v, want waiting", st)
	}
}

func TestEvict_TentativeExpiryRequeuesAndReleasesReceiver(t *testing.T) {
	s := New(Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          time.Hour,
		PairedTTL:            time.Hour,
		TentativeTTL:         time.Hour,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	created := createSession(t, srv.URL, testRoom)
	if code, _ := pairSession(t, srv.URL, created.SessionID, "n1"); code != 200 {
		t.Fatalf("pair status = %d", code)
	}
	sh, sess, ok := s.lockSession(created.SessionID)
	if !ok {
		t.Fatal("session not found")
	}
	sess.PairedAt = time.Now().Add(-2 * time.Hour)
	sh.mu.Unlock()

	s.evict(time.Now())

	st := getJSONReq(t, srv.URL+"/v1/session/"+created.SessionID+"/state", created.RoleToken)
	if st.State != "waiting" || st.PairID != "" {
		t.Fatalf("state after janitor expiry = %+v, want waiting", st)
	}
	cands := joinRoom(t, srv.URL, testRoom).Candidates
	if len(cands) != 1 || cands[0].SessionID != created.SessionID {
		t.Fatalf("candidates after janitor expiry = %+v, want the requeued sender", cands)
	}
}

func TestRelease_StalePairIDDoesNotClearNewPairing(t *testing.T) {
	s := New(Config{ServerVersion: "0.0.0-test", TentativeTTL: time.Hour, MaxNewSessionsPerMin: 100})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	created := createSession(t, srv.URL, testRoom)
	if code, _ := pairSession(t, srv.URL, created.SessionID, "n1"); code != 200 {
		t.Fatalf("pair status = %d", code)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/session/"+created.SessionID+"/release",
		bytes.NewBufferString(`{"pair_id":"stale-id"}`))
	req.Header.Set("Authorization", "Bearer "+created.RoleToken)
	req.Header.Set("Content-Type", "application/json")
	setClientHeaders(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("stale release = %d, want 204 no-op", resp.StatusCode)
	}
	st := getJSONReq(t, srv.URL+"/v1/session/"+created.SessionID+"/state", created.RoleToken)
	if st.State != "paired" || st.PairID == "" {
		t.Fatalf("stale release disturbed current pairing: %+v", st)
	}
}

func getJSONReq(t *testing.T, url, token string) SessionStateResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	setClientHeaders(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", url, resp.StatusCode)
	}
	var out SessionStateResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRateBucket_O1LimitsAndRefill(t *testing.T) {
	var b rateBucket
	t0 := time.Unix(1000, 0)
	if !b.allow(t0, 2, time.Minute) {
		t.Fatal("first token should pass")
	}
	if !b.allow(t0, 2, time.Minute) {
		t.Fatal("second token should pass")
	}
	if b.allow(t0, 2, time.Minute) {
		t.Fatal("third immediate token should fail")
	}
	if b.allow(t0.Add(10*time.Second), 2, time.Minute) {
		t.Fatal("10s should not refill a 2/min bucket enough for a token")
	}
	if !b.allow(t0.Add(30*time.Second), 2, time.Minute) {
		t.Fatal("30s should refill one token")
	}
	b.prune(t0.Add(2 * time.Minute))
	if !b.last.IsZero() {
		t.Fatal("stale bucket was not reset")
	}
}
