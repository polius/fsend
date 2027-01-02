// Package fserrors defines the user-facing error catalog for fsend.
//
// The User function maps any wrapped error back to a catalog entry
// (with exit code, message, and action hint) so the CLI can render
// consistent, helpful errors regardless of where in the call stack they
// originated.
//
// Design rules:
//   - First line says what failed in user terms.
//   - Second line gives an actionable next step.
//   - Never blame the user.
//   - Exit codes are stable from v1.0.0 onward.
package fserrors

import (
	"errors"
	"fmt"
	"sort"
)

// Sentinel errors. Wrap these with fmt.Errorf("…: %w", Err…) so the catalog
// renderer can find them with errors.Is.
var (
	// E001
	ErrServerUnreachable = errors.New("server unreachable")
	// E002
	ErrCodeNotFound = errors.New("code not found")
	// E003
	ErrCodeAlreadyClaimed = errors.New("code already claimed")
	// E065 — a signaling request hit a different pairing state/epoch than
	// the one it was signed for (e.g. the session was requeued or its role
	// token was replaced). Retryable protocol churn, not a password error.
	ErrSessionConflict = errors.New("pairing session conflict")
	// E004
	ErrInvalidCodeFormat = errors.New("invalid code format")
	// E006
	ErrReceiverDeclined = errors.New("receiver declined")
	// E007 — the pairing server reaped the sender's session before a
	// receiver paired (server-side UnpairedTTL hit). Distinct from E002
	// "code not found" because the failure is on the sender's side; the
	// receiver had nothing to look up to begin with.
	ErrSessionExpired = errors.New("session expired")
	// E008
	ErrDiskFull = errors.New("disk full")
	// E009
	ErrWriteFailed = errors.New("write failed")
	// E010
	ErrReadFailed = errors.New("read failed")
	// E011
	ErrHashMismatch = errors.New("file hash mismatch")
	// E012
	ErrPathTraversal = errors.New("path traversal rejected")
	// E013
	ErrTargetExists = errors.New("target file exists")
	// E014
	ErrConnectFailed = errors.New("could not connect to peer")
	// E015
	ErrProtocolError = errors.New("protocol error")
	// E016 — warning only, no exit
	ErrConfigCorrupted = errors.New("config corrupted")
	// E062 — writing the config file failed (permissions, disk, etc.).
	ErrConfigWriteFailed = errors.New("config write failed")
	// E017
	ErrRateLimited = errors.New("rate limited")
	// E018
	ErrServerRetired = errors.New("server retired")
	// E019 — sender's prefix does not match receiver's partial. Almost always
	// means the source changed between attempts.
	ErrPartialMismatch = errors.New("partial does not match source")
	// E020 — transfer was interrupted but is recoverable; surfaced when
	// retries are exhausted.
	ErrTransientFailure = errors.New("transient transfer failure")
	// E021 — receiver did not match the sender's --password challenge.
	ErrWrongPassword = errors.New("wrong password")
	// E022 — peers did not agree on the short code (or someone in the
	// middle tried to MITM): PAKE-derived key + TLS exporter mismatch.
	ErrPeerAuthFailed = errors.New("peer authentication failed")
	// E023 — relay's per-session byte cap was hit and the allocation
	// was torn down. Tells the user *why* the transfer stopped, instead
	// of "connection interrupted, retrying" forever.
	ErrRelayCapHit = errors.New("relay byte cap reached")
	// E037 — the relay's server-wide daily byte budget is spent, so it
	// stopped forwarding until the next UTC day. Distinct from E023: the
	// limit is global, not per-session, and time-based rather than size.
	ErrRelayBudgetExhausted = errors.New("relay daily budget exhausted")
	// E024 — any CLI usage error (bad flag, bad arg shape, conflicting
	// modes). Routine; never asks the user to file a bug.
	ErrUsage = errors.New("usage error")
	// E025 — the local source path the user tried to send doesn't exist.
	// Distinct from a read failure on an existing file (E010).
	ErrSourceNotFound = errors.New("source not found")
	// E026 — the user cancelled (Ctrl-C / SIGTERM). Exit 130 is the
	// shell convention for "terminated by SIGINT".
	ErrUserCancelled = errors.New("cancelled by user")
	// E027 — could not open the local-network listener (typically the
	// deterministic per-code UDP port is already bound, or mDNS init
	// failed). Distinct from E014 ("could not reach the other peer")
	// because the failure is on this side, before any peer is involved.
	ErrLANListenerFailed = errors.New("local network listener failed")
	// E028 — the pairing server returned 401: it's gated behind a
	// shared password and the client either didn't send one or sent the
	// wrong one.
	ErrServerAuthRequired = errors.New("server password required")
	// E029 — relay reaped the allocation because no datagrams flowed
	// for ~60s. Distinct from E020 so the user knows the server tore
	// the slot down (peer went away), not their own network.
	ErrRelayIdleTimeout = errors.New("relay session idle-timed out")
	// E030 — `fsend server` failed to start: a listener couldn't bind
	// (port already in use, or :443 without privileges) or the env-var
	// config was invalid. An operator error, not an fsend bug, so it does
	// not route through the E099 "file an issue" catchall.
	ErrServerStartup = errors.New("server failed to start")
	// E031 — the sender requires a password and the receiver had none to
	// offer (--quiet with no --password / FSEND_PASSWORD), so the challenge was
	// never answered. Distinct from E021: no password was entered at all.
	ErrPasswordRequired = errors.New("password required")
	// E032 — the peer deliberately cancelled (Ctrl-C) mid-transfer.
	// Distinct from E020 so the survivor knows the teardown wasn't a
	// network drop.
	ErrPeerCancelled = errors.New("peer cancelled the transfer")
	// E033 — `fsend --update` could not complete: the release lookup
	// failed or the installer exited nonzero. An environment problem,
	// not a bug, so it skips the E099 "file an issue" catchall.
	ErrUpdateFailed = errors.New("update failed")
	// E034 — the two peers speak incompatible wire-protocol versions (a
	// breaking fsend release changed the format). Resolved only by updating
	// the older side; distinct from E015 so the message can say so.
	ErrIncompatibleVersion = errors.New("incompatible fsend version")
	// E035 — `fsend --uninstall` could not remove the binary (typically a
	// privileged install dir needing sudo). A non-zero exit so scripts can
	// tell a failed uninstall from a clean one.
	ErrUninstallFailed = errors.New("uninstall failed")
	// E036 — a symlink can't be followed to real content: its target is
	// unreadable, the link cycles, or it is a broken link the user named on
	// the command line. fsend sends the pointed-to content, so such a link
	// is a hard stop (with the path, so the user can fix or --exclude it).
	// A broken link found in a folder is skipped and listed instead (E050).
	ErrUnsendableSymlink = errors.New("unsendable symlink")
	// E038 — the transfer succeeded but the --manifest record could not be
	// written. Distinct from E009 (a failed *file* write): the data landed,
	// only the sidecar CSV is missing, so the fix is the manifest path —
	// not --out.
	ErrManifestWriteFailed = errors.New("manifest write failed")
	// E039 — `fsend --update`/`--uninstall` on a Homebrew-managed binary.
	// A deliberate refusal (brew owns the binary, so self-modifying it would
	// fight the next `brew` run), not a failure — distinct from E033/E035 so
	// the message points at brew instead of "reinstall"/"remove by hand".
	ErrHomebrewManaged = errors.New("managed by Homebrew")
	// E041 — `fsend --update` from a dev build. Not an environment failure
	// at all (there is simply no release to compare with), so it gets its
	// own entry rather than E033's "check your internet connection", which
	// would send a developer chasing the wrong thing.
	ErrUpdateDevBuild = errors.New("development build")
	// E064 — the pairing server speaks an older signaling protocol than
	// this client requires (no X-Fsend-Protocol response header, or an old
	// server's malformed-slot rejection).
	ErrServerTooOld = errors.New("server too old for client")
	// E060 — the pairing server refused this client as too old (HTTP 426):
	// its wire protocol, or the operator's minimum release. Distinct from
	// E018, which means the server itself is gone.
	ErrClientTooOld = errors.New("client too old for server")
	// E061 — `fsend server` stopped because its relay UDP socket failed at
	// runtime. Exits non-zero so the container's restart policy applies.
	ErrRelayFailed = errors.New("relay failed")
	// E042 — the relay never answered over UDP (the network blocks it) and
	// the TCP fallback failed or this server doesn't offer it. Distinct from
	// E014 so the user learns the cause instead of a generic failure.
	ErrUDPBlocked = errors.New("udp blocked")
	// E043 — `fsend doctor` found at least one degraded check. The checks
	// themselves already printed the details; this gives scripts an exit code.
	ErrDoctorFailed = errors.New("doctor checks failed")
	// E046 — the sender stopped after too many wrong password attempts
	// under the separate password-failure cap.
	ErrTooManyPairingFailures = errors.New("too many failed pairing attempts")
	// E047 — the server's TLS certificate failed verification: a captive
	// portal, a TLS-intercepting proxy, or a misconfigured server.
	// Distinct from E001 because retrying the same network won't help.
	ErrServerCertUntrusted = errors.New("server certificate not trusted")
	// E050 — the transfer finished, but some files were skipped: the sender
	// could not read them, or they could not be placed safely on the
	// receiver (a name collision on a case-insensitive filesystem, a folder
	// in the way). The rest landed; the list is printed above.
	ErrFilesSkipped = errors.New("some files were skipped")
	// E051 — the listing has more entries than one transfer allows. Not a
	// version problem, so it doesn't borrow E015's wording.
	ErrTooManyEntries = errors.New("too many files in one transfer")
)

// Entry is one row of the user-facing error catalog.
type Entry struct {
	Code    string // e.g., "E001"
	Exit    int    // process exit code
	Message string // first line, what went wrong in user terms
	Action  string // second (and subsequent) lines, what to do next

	// Sender-side wording for errors that originate on the receiver and
	// are mirrored across the wire (wrong password, overwrite refused).
	// Empty means Message/Action read correctly on both sides.
	SenderMessage string
	SenderAction  string
}

// ForSender returns the entry with sender-side wording swapped in.
func (e Entry) ForSender() Entry {
	if e.SenderMessage != "" {
		e.Message = e.SenderMessage
	}
	if e.SenderAction != "" {
		e.Action = e.SenderAction
	}
	return e
}

// Format renders the entry as a multi-line message ready for stderr.
// Format does not add the leading "✗ "; the caller is expected to add color
// and the cross/check glyph appropriate to the output mode.
func (e Entry) Format() string {
	if e.Action == "" {
		return e.Message
	}
	return e.Message + "\n  " + e.Action
}

// Render is the user-facing form: "<message> [Exxx]\n  <action>". The
// sentence leads; the catalog code follows it as a stable identifier users
// can quote in bug reports or scripts (exit codes are unique per entry,
// but a textual tag is easier to refer to in chat).
func (e Entry) Render() string {
	if e.Code == "" {
		return e.Format()
	}
	head := e.Message + " [" + e.Code + "]"
	if e.Action == "" {
		return head
	}
	return head + "\n  " + e.Action
}

// catalog maps each sentinel to its presentation.
//
// Exit codes are kept in lockstep with the Exxx number (E001 → exit 1,
// E024 → exit 24, etc.) so scripts can match on either. The only
// exceptions are E016 (a non-fatal warning, exit 0) and E026 (Ctrl-C,
// exit 130 by shell convention). Codes are stable from v1.0.0 onward.
//
// Placeholders like {addr}, {code}, {path} are filled in by the caller via
// fmt.Sprintf when known; we use plain text so unknown contexts still render.

// selfHostHint closes every server-limit error: the limits are the operator's
// choice, so the surest fix is running your own server. Kept identical across
// the rate-limit entries so the guidance never drifts.
const selfHostHint = "\n  Or run your own fsend server, where you set the limits:\n" +
	"    https://github.com/polius/fsend/blob/main/docs/self-hosting.md"

var catalog = map[error]Entry{
	ErrServerUnreachable: {
		Code: "E001", Exit: 1,
		Message: "Could not reach the server.",
		Action: "Check your internet connection, or use a different server:\n" +
			"    fsend --connect <host:port>",
	},
	ErrCodeNotFound: {
		Code: "E002", Exit: 2,
		Message: "No sender is waiting on that code.",
		Action: "Double-check the code with the sender and make sure their fsend is\n" +
			"  still running. Both sides must run compatible fsend versions; if one\n" +
			"  side is older, run fsend --update there.",
	},
	ErrCodeAlreadyClaimed: {
		Code: "E003", Exit: 3,
		Message: "That code has already been claimed by another receiver.",
		Action:  "Ask the sender to generate a fresh code.",
	},
	ErrSessionConflict: {
		Code: "E065", Exit: 65,
		Message: "The pairing session changed state.",
		Action: "If the sender is still running, try again; otherwise ask for a new\n" +
			"  code and start a fresh transfer.",
	},
	ErrInvalidCodeFormat: {
		Code: "E004", Exit: 4,
		Message: "Invalid code format.",
		Action: "Codes look like: 7K3M-9Q2X-4V8B-R5TZ\n" +
			"  If the sender is on an older fsend, update it: fsend --update",
	},
	ErrReceiverDeclined: {
		Code: "E006", Exit: 6,
		// Receiver-side wording: this is the decliner's own deliberate
		// choice, so don't narrate it back in the third person.
		Message:       "Declined.",
		SenderMessage: "Receiver declined the transfer.",
	},
	ErrSessionExpired: {
		Code: "E007", Exit: 7,
		Message: "Your code timed out before anyone received it.",
		Action:  "Run the command again to get a fresh code.",
	},
	ErrDiskFull: {
		Code: "E008", Exit: 8,
		Message:       "Not enough disk space.",
		Action:        "Free up space or use --out <dir> to save somewhere else.",
		SenderMessage: "The receiver does not have enough disk space.",
		SenderAction:  "They can free up space, or save somewhere else with --out <dir>.",
	},
	ErrWriteFailed: {
		Code: "E009", Exit: 9,
		Message:       "Could not write to the target file.",
		Action:        "Try --out <dir> to save somewhere writable.",
		SenderMessage: "The receiver could not write the file to disk.",
		SenderAction:  "They can retry with --out <dir> to save somewhere writable.",
	},
	ErrReadFailed: {
		Code: "E010", Exit: 10,
		// Base wording is receiver-side (the error is mirrored across the
		// wire): the receiver can't check the sender's permissions.
		Message:       "The sender could not read the source file.",
		Action:        "Ask them to check its permissions and run fsend again.",
		SenderMessage: "Could not read the source file.",
		SenderAction:  "Check the file permissions and try again.",
	},
	ErrHashMismatch: {
		Code: "E011", Exit: 11,
		Message: "The file arrived corrupted — it doesn't match the sender's original.",
		Action: "Usually this means the source changed during the transfer, or data\n" +
			"  was damaged in transit. The partial file has been deleted.\n" +
			"  Ask the sender to try again.",
	},
	ErrPathTraversal: {
		Code: "E012", Exit: 12,
		Message: "Sender tried to write outside the target directory. Transfer rejected.",
		Action: "This is a security check — please report at:\n" +
			"    https://github.com/polius/fsend/issues/new?labels=security",
	},
	ErrTargetExists: {
		Code: "E013", Exit: 13,
		Message:       "Kept your existing files; nothing replaced them.",
		Action:        "Run again with --overwrite to replace them, or --rename to keep both.",
		SenderMessage: "The receiver already has a file with this name.",
		SenderAction:  "They can rerun with --overwrite to replace it.",
	},
	ErrConnectFailed: {
		Code: "E014", Exit: 14,
		Message: "Could not reach the other side.",
		Action: "fsend tried a direct connection and the server-relayed fallback;\n" +
			"  neither worked. Common causes:\n" +
			"    - The other side's fsend stopped or lost network.\n" +
			"    - A firewall on either end blocks outbound traffic.\n" +
			"    - The server is unreachable from your network.\n" +
			"  Try a different server (fsend --connect <host:port>)\n" +
			"  or re-run with --debug for details.",
	},
	ErrProtocolError: {
		Code: "E015", Exit: 15,
		Message: "The two sides could not agree on how to transfer.",
		Action:  "Make sure sender and receiver are on compatible fsend versions.",
	},
	ErrConfigCorrupted: {
		Code: "E016", Exit: 0, // warning, not fatal
		Message: "Your config file could not be used. Falling back to defaults.",
		Action:  "To reset:  fsend --connect default",
	},
	ErrConfigWriteFailed: {
		Code: "E062", Exit: 62,
		Message: "Could not save your config.",
		Action:  "Check that the config folder is writable, then try again.",
	},
	ErrRateLimited: {
		Code: "E017", Exit: 17,
		Message: "Too many attempts from your network — rate limit hit on the server.",
		Action: "Wait a minute and try again, or switch servers:\n" +
			"    fsend --connect <host:port>" +
			selfHostHint,
	},
	ErrServerRetired: {
		Code: "E018", Exit: 18,
		// No hardcoded host: any server (including self-hosted ones) can
		// return 410. renderError appends "Server: <addr>" as the detail.
		Message: "This server has been retired.",
		Action: "Switch to a different server with:\n" +
			"    fsend --connect <host:port>\n" +
			"  Or self-host: https://github.com/polius/fsend/blob/main/docs/self-hosting.md",
	},
	ErrPartialMismatch: {
		Code: "E019", Exit: 19,
		Message: "The source file changed since the last attempt — the incomplete download was discarded.",
		Action:  "Run the same command again to start fresh.",
	},
	ErrTransientFailure: {
		Code: "E020", Exit: 20,
		Message: "Transfer was interrupted and retries did not recover.",
		// Receiver wording: while the sender's fsend is still up it re-enters
		// pairing and re-registers the same code, so rerunning the same
		// `fsend <code>` resumes. Once the sender is gone the code is dead
		// (one-shot) and resume needs a fresh one.
		Action: "If the sender is still running, run the same fsend command again to\n" +
			"  resume. Otherwise ask the sender to run fsend again, then use the new\n" +
			"  code — the transfer will resume in this same directory.",
		SenderAction: "Check your network connection and try again — fsend will resume\n" +
			"  from where it left off.",
	},
	ErrWrongPassword: {
		Code: "E021", Exit: 21,
		Message: "Wrong password. Transfer aborted.",
		// The sender keeps the code alive for a few more rounds, so a
		// rerun with the right password usually still works.
		Action: "Check the password with the sender, then run the same command\n" +
			"  again on this device while their fsend is still waiting.",
		SenderMessage: "The receiver entered the wrong password too many times. Transfer aborted.",
		SenderAction: "Run fsend again to issue a fresh code, and re-share the\n" +
			"  password with the receiver.",
	},
	ErrPeerAuthFailed: {
		Code: "E022", Exit: 22,
		Message: "Could not verify the other side.",
		Action: "Either the code you used doesn't match the one the sender shared,\n" +
			"  or someone on the network tried to interfere. Re-share the code\n" +
			"  and try again.",
	},
	ErrRelayCapHit: {
		Code: "E023", Exit: 23,
		Message: "The server's transfer-size limit was reached. Transfer aborted.",
		Action: "Only fallback transfers routed through the server count against this\n" +
			"  limit; same-network and direct internet transfers are uncapped.\n" +
			"  Run again from a different network so fsend can connect you directly." +
			selfHostHint,
	},
	ErrRelayBudgetExhausted: {
		Code: "E037", Exit: 37,
		Message: "The server hit its daily transfer budget. Transfer aborted.",
		Action: "Only fallback transfers routed through the server count against this\n" +
			"  budget; same-network and direct internet transfers don't.\n" +
			"  Run again from a different network so fsend can connect you directly,\n" +
			"  or try again after 00:00 UTC, when the budget resets." +
			selfHostHint,
	},
	ErrUsage: {
		Code: "E024", Exit: 24,
		Message: "Invalid usage.",
		Action:  "Run fsend --help for the full command surface.",
	},
	ErrSourceNotFound: {
		Code: "E025", Exit: 25,
		Message: "No such file or directory.",
		Action:  "Check the path for typos, and quote it if it contains spaces.",
	},
	ErrUserCancelled: {
		Code: "E026", Exit: 130,
		Message: "Cancelled.",
	},
	ErrLANListenerFailed: {
		Code: "E027", Exit: 27,
		Message: "Could not open the port fsend uses to find the other side on your local network.",
		Action: "Another fsend (or another program) may already be using that port.\n" +
			"  Try again — most codes pick a different port.",
	},
	ErrServerAuthRequired: {
		Code: "E028", Exit: 28,
		Message: "The server requires a password.",
		Action: "Set it with:\n" +
			"    fsend --connect <host:port>,<password>\n" +
			"  Ask the server operator for the password if you don't have it.",
	},
	ErrRelayIdleTimeout: {
		Code: "E029", Exit: 29,
		Message: "The server closed the connection because no data was flowing. Transfer aborted.",
		Action:  "The other side likely went away. Try again.",
	},
	ErrServerStartup: {
		Code: "E030", Exit: 30,
		Message: "The server could not start.",
		Action: "Fix the setting named above, or check that the ports are free and you\n" +
			"  have permission to bind them (FSEND_SERVER_ADDR, FSEND_RELAY_ADDR).\n" +
			"  Binding :443 may need elevated privileges.",
	},
	ErrPasswordRequired: {
		Code: "E031", Exit: 31,
		Message:       "This transfer requires a password.",
		Action:        "Rerun with --password=<password> (or set FSEND_PASSWORD).",
		SenderMessage: "The receiver couldn't supply the password.",
		SenderAction: "Run fsend again to issue a fresh code, and ask them to rerun with\n" +
			"  --password=<password> (or FSEND_PASSWORD).",
	},
	ErrPeerCancelled: {
		Code: "E032", Exit: 32,
		// Only the sender posts cancel notices today, so the base wording
		// is receiver-facing.
		Message: "The sender cancelled the transfer.",
		Action: "Ask the sender to run fsend again, then use the new code — the\n" +
			"  transfer will resume in this same directory.",
	},
	ErrUpdateFailed: {
		Code: "E033", Exit: 33,
		Message: "Could not update fsend.",
		Action: "Check your internet connection and try again, or reinstall:\n" +
			"    https://github.com/polius/fsend#install",
	},
	ErrIncompatibleVersion: {
		Code: "E034", Exit: 34,
		Message: "The other device is running an incompatible version of fsend.",
		Action: "Update both sides to the latest version, then try again:\n" +
			"    fsend --update",
	},
	ErrUninstallFailed: {
		Code: "E035", Exit: 35,
		Message: "fsend was not fully uninstalled.",
		Action: "Remove the binary by hand (the path is printed above), " +
			"possibly with sudo.",
	},
	ErrUnsendableSymlink: {
		Code: "E036", Exit: 36,
		// fsend follows symlinks; only a link it can't resolve to real
		// content (unreadable, cyclic, or broken and named by the user) is
		// a hard stop.
		Message: "Cannot follow this symlink.",
		Action:  "Fix the link, or skip it with --exclude.",
	},
	ErrManifestWriteFailed: {
		Code: "E038", Exit: 38,
		Message: "Files received, but the --manifest record could not be written.",
		Action:  "Check that the --manifest path is writable.",
	},
	// The specific brew command rides the wrapped detail (upgrade vs
	// uninstall), so the Action is left empty rather than contradicting it.
	ErrHomebrewManaged: {
		Code: "E039", Exit: 39,
		Message: "This fsend is managed by a package manager.",
	},
	ErrTooManyPairingFailures: {
		Code: "E046", Exit: 46,
		Message: "Stopped: too many wrong password attempts.",
		Action: "Run fsend again for a fresh code and password, and share them\n" +
			"  only with the receiver.",
	},
	ErrServerCertUntrusted: {
		Code: "E047", Exit: 47,
		Message: "The server's certificate is not trusted.",
		Action: "A Wi-Fi login page or a filtering proxy may be intercepting the\n" +
			"  connection. Sign in to the network (open any website), or try\n" +
			"  another network.",
	},
	ErrFilesSkipped: {
		Code: "E050", Exit: 50,
		Message: "Some files were skipped — everything else arrived.",
		Action: "The skipped files and the reason are listed above. Fix the cause and\n" +
			"  run fsend again; files that already arrived are not sent twice.",
	},
	ErrTooManyEntries: {
		Code: "E051", Exit: 51,
		Message: "This transfer has too many files and folders.",
		Action:  "Send it in parts, for example one subfolder at a time.",
	},
	ErrUpdateDevBuild: {
		Code: "E041", Exit: 41,
		Message: "This is a development build — there is no release to update to.",
		Action: "Install a release build instead:\n" +
			"    https://github.com/polius/fsend#install",
	},
	ErrServerTooOld: {
		Code: "E064", Exit: 64,
		Message: "The pairing server is too old for this version of fsend.",
		Action: "Switch to a different server, or update the server:\n" +
			"    fsend --connect <host:port>\n" +
			"  Self-hosted with Docker Compose:\n" +
			"    docker compose pull && docker compose up -d",
	},
	ErrClientTooOld: {
		Code: "E060", Exit: 60,
		Message: "This version of fsend is too old for the pairing server.",
		Action: "Update fsend, then try again:\n" +
			"    fsend --update",
	},
	ErrRelayFailed: {
		Code: "E061", Exit: 61,
		Message: "The server stopped: its relay UDP socket failed.",
		Action: "A restart policy (Docker: restart: unless-stopped) brings it back.\n" +
			"  The socket error is logged above.",
	},
	ErrUDPBlocked: {
		Code: "E042", Exit: 42,
		Message: "This network seems to block the UDP traffic fsend uses.",
		Action: "Try another network (a phone hotspot works), or ask the network admin\n" +
			"  to allow outbound UDP port 443. fsend doctor checks both paths.",
	},
	ErrDoctorFailed: {
		Code: "E043", Exit: 43,
		Message: "Some checks found a problem — see the warnings above.",
		Action:  "Each one says what it affects and what still works.",
	},
}

// Lookup returns the catalog entry for the sentinel (or its wrapped chain),
// plus ok=true if a match was found. If no sentinel matches, returns the
// "catchall" entry (E099) and ok=false — callers can use the boolean to
// decide whether to include the underlying error text under DEBUG.
func Lookup(err error) (Entry, bool) {
	if err == nil {
		return Entry{}, false
	}
	for _, sentinel := range catalogOrder {
		if errors.Is(err, sentinel) {
			return catalog[sentinel], true
		}
	}
	return Entry{
		Code:    "E099",
		Exit:    99,
		Message: fmt.Sprintf("Unexpected error: %v", err),
		Action: "Re-run with --debug and include the output when filing the issue:\n" +
			"    https://github.com/polius/fsend/issues",
	}, false
}

// catalogOrder pins Lookup's scan order by code: an error whose wrap chain
// matches two sentinels (multi-%w) must render deterministically, not by
// map iteration luck.
var catalogOrder = func() []error {
	keys := make([]error, 0, len(catalog))
	for k := range catalog {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return catalog[keys[i]].Code < catalog[keys[j]].Code
	})
	return keys
}()

// Chain returns the full wrap chain of err as a slice of error strings,
// outermost first. Used by --debug rendering to expose the underlying
// technical details after the friendly catalog message.
func Chain(err error) []string {
	var out []string
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		out = append(out, e.Error())
		switch x := e.(type) {
		case interface{ Unwrap() []error }:
			for _, sub := range x.Unwrap() {
				walk(sub)
			}
		case interface{ Unwrap() error }:
			walk(x.Unwrap())
		}
	}
	walk(err)
	return out
}
