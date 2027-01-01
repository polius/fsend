package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
)

// --json turns stdout into NDJSON: one JSON object per line, schema
// versioned by "v" and evolved additively only (documented in
// docs/usage.md). Human output stays on stderr, untouched.
//
// Events:
//   - "code": the sender's pairing code, emitted as soon as it is issued
//     so a script can relay it before the transfer completes.
//   - "peer": the other side's device name and the route, once per peer.
//   - "accepted": the receiver agreed (the sender hears it when the
//     receiver's decisions arrive; the receiver emits it on its own yes).
//   - "retry": a dropped connection is being retried (attempt of max).
//   - "progress": bytes so far, at most once a second while data moves.
//   - "done": the final outcome, emitted exactly once per run — from the
//     summary path when the transfer reached one (rich: bytes/files/route),
//     or from renderError otherwise (ok/error/exit only).
//
// jsonOut is package-level state, mirroring errorRole: renderError
// runs after the transfer stack has unwound, and the once-guard is what
// lets the rich summary event win over the generic failure event.
var jsonOut struct {
	mu      sync.Mutex
	enabled bool
	done    bool
}

func jsonEnable() {
	jsonOut.mu.Lock()
	jsonOut.enabled = true
	jsonOut.mu.Unlock()
}

func jsonEnabled() bool {
	jsonOut.mu.Lock()
	defer jsonOut.mu.Unlock()
	return jsonOut.enabled
}

// jsonEvent marshals and prints one NDJSON line. Events are small structs
// of strings/ints; a marshal failure is a programming error, but stdout is
// the machine channel so it must never carry a half-written line — drop
// the event instead.
func jsonEvent(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(os.Stdout, string(b))
}

type jsonCodeEvent struct {
	V          int    `json:"v"`
	Event      string `json:"event"`
	Code       string `json:"code"`
	CodeLength int    `json:"code_length"`
	// Install is the one-liner that installs fsend and receives with the
	// code; omitted when the send uses a server of its own.
	Install string `json:"install,omitempty"`
	// InstallPowerShell is Install for a Windows receiver, to run in
	// PowerShell; present exactly when Install is.
	InstallPowerShell string `json:"install_powershell,omitempty"`
}

type jsonPeerEvent struct {
	V     int    `json:"v"`
	Event string `json:"event"`
	Name  string `json:"name"`            // the peer's self-reported device name, sanitized
	Route string `json:"route,omitempty"` // local | direct | relay
}

type jsonBareEvent struct {
	V     int    `json:"v"`
	Event string `json:"event"`
}

type jsonRetryEvent struct {
	V       int    `json:"v"`
	Event   string `json:"event"`
	Attempt int    `json:"attempt"` // the attempt about to start
	Of      int    `json:"of"`      // the attempt cap
	WaitMS  int64  `json:"wait_ms"` // the backoff before it
}

type jsonProgressEvent struct {
	V     int    `json:"v"`
	Event string `json:"event"`
	Bytes int64  `json:"bytes"`           // transferred so far, resumed prefixes included
	Total *int64 `json:"total,omitempty"` // omitted when unknown (a stdin stream)
	File  string `json:"file,omitempty"`  // the file being transferred, when there are several
}

// jsonEmit prints an event when --json is on. The done event has its own
// once-guarded path (jsonEmitDone).
func jsonEmit(v any) {
	if jsonEnabled() {
		jsonEvent(v)
	}
}

func jsonEmitPeer(name, route string) {
	jsonEmit(jsonPeerEvent{V: 1, Event: "peer", Name: name, Route: route})
}

func jsonEmitAccepted() { jsonEmit(jsonBareEvent{V: 1, Event: "accepted"}) }

func jsonEmitRetry(attempt, of int, wait time.Duration) {
	jsonEmit(jsonRetryEvent{V: 1, Event: "retry", Attempt: attempt, Of: of, WaitMS: wait.Milliseconds()})
}

// jsonProgressInterval throttles progress events: enough for a wrapper's
// bar, little enough that a log of a long transfer stays readable.
const jsonProgressInterval = time.Second

// jsonProgress throttles one role's progress events.
type jsonProgress struct {
	mu   sync.Mutex
	last time.Time
}

// emit sends a progress event unless one went out within the interval.
// total <= 0 is "unknown" and omitted.
func (p *jsonProgress) emit(bytes, total int64, file string) {
	if !jsonEnabled() {
		return
	}
	p.mu.Lock()
	now := time.Now()
	if !p.last.IsZero() && now.Sub(p.last) < jsonProgressInterval {
		p.mu.Unlock()
		return
	}
	p.last = now
	p.mu.Unlock()
	ev := jsonProgressEvent{V: 1, Event: "progress", Bytes: bytes, File: file}
	if total > 0 {
		ev.Total = ptr64(total)
	}
	jsonEvent(ev)
}

// jsonDoneEvent is the terminal event. Omitted fields mean "not known at
// this exit path" (a failure before the summary has no byte counts; a
// flag-parse failure has no role yet — documented in docs/usage.md).
type jsonDoneEvent struct {
	V          int    `json:"v"`
	Event      string `json:"event"`
	Ok         bool   `json:"ok"`
	Role       string `json:"role,omitempty"`
	Error      string `json:"error,omitempty"` // catalog code, e.g. "E013"
	Exit       int    `json:"exit"`
	BytesTotal *int64 `json:"bytes_total,omitempty"`
	BytesMoved *int64 `json:"bytes_moved,omitempty"`
	// Sender: files_sent / files_skipped (receiver-declined, reason
	// unknown for old peers) / files_kept. Receiver: files_saved /
	// files_up_to_date / files_kept. Both: files_verified, the count the
	// receiver checked against the sender's BLAKE3 roots.
	FilesSent     *int   `json:"files_sent,omitempty"`
	FilesSkipped  *int   `json:"files_skipped,omitempty"`
	FilesSaved    *int   `json:"files_saved,omitempty"`
	FilesSame     *int   `json:"files_up_to_date,omitempty"`
	FilesKept     *int   `json:"files_kept,omitempty"`
	FilesVerified *int   `json:"files_verified,omitempty"`
	DurationMS    *int64 `json:"duration_ms,omitempty"`
	Route         string `json:"route,omitempty"`
	Dir           string `json:"dir,omitempty"`  // receiver: where files landed
	Text          string `json:"text,omitempty"` // receiver: --text payload (replaces raw stdout)
}

func jsonEmitCode(codeStr, install, installPowerShell string) {
	length := 0
	if canonical, ok := code.Normalize(codeStr); ok {
		length = len(canonical)
	}
	jsonEmit(jsonCodeEvent{V: 1, Event: "code", Code: codeStr, CodeLength: length, Install: install, InstallPowerShell: installPowerShell})
}

// jsonEmitDone emits the done event once; later calls are no-ops.
func jsonEmitDone(ev jsonDoneEvent) {
	jsonOut.mu.Lock()
	defer jsonOut.mu.Unlock()
	if !jsonOut.enabled || jsonOut.done {
		return
	}
	jsonOut.done = true
	ev.V, ev.Event = 1, "done"
	jsonEvent(ev)
}

// jsonDoneFromErr builds the generic failure event renderError emits when
// no summary ran. err == nil is a clean exit some caller narrated itself.
// role is errorRole — "" (field omitted) when the run failed before a
// send/receive path was entered, e.g. a flag-parse error.
func jsonDoneFromErr(err error, exit int, role string) jsonDoneEvent {
	ev := jsonDoneEvent{Ok: err == nil && exit == 0, Role: role, Exit: exit}
	if err != nil {
		entry, _ := fserrors.Lookup(err)
		ev.Error = entry.Code
	}
	return ev
}

// jsonRoute maps a connection path to its stable machine name; "" (omitted)
// when the path was never established.
func jsonRoute(k connpath.Kind) string {
	switch k {
	case connpath.KindLocal:
		return "local"
	case connpath.KindDirectNAT:
		return "direct"
	case connpath.KindRelay:
		return "relay"
	}
	return ""
}

func ptr64(v int64) *int64 { return &v }
func ptrInt(v int) *int    { return &v }

func msPtr(d time.Duration) *int64 { return ptr64(d.Milliseconds()) }
