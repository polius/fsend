package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/uxlog"
)

// warnIfConfigCorrupted prints the E016 warning to stderr when
// config.Load reported a corrupt file. config.Load still returns a usable
// zero-value Config in that case, so the caller proceeds on defaults —
// this just makes the silent fallback visible. No-op when quiet or when
// err is nil/not a corruption error.
func warnIfConfigCorrupted(err error, quiet bool) {
	if err == nil || quiet {
		return
	}
	entry, ok := fserrors.Lookup(err)
	if !ok {
		return
	}
	uxlog.Status(uxlog.Warn(), "["+entry.Code+"] "+entry.Message)
	// Load wraps the sentinel with the file and cause ("<path>: not valid
	// JSON", "open <path>: permission denied") — show it so the user knows
	// which file to fix and why it was rejected.
	if detail := strings.TrimPrefix(err.Error(), fserrors.ErrConfigCorrupted.Error()+": "); detail != err.Error() {
		uxlog.Line(detail)
	}
	if entry.Action != "" {
		uxlog.Line(entry.Action)
	}
}

// loadConfig loads the persisted config, surfacing the E016 corruption
// warning (unless quiet). Used by the send/receive flows, which need the
// configured server but should not fail just because the file is invalid.
func loadConfig(quiet bool) *config.Config {
	cfg, err := config.Load()
	if serverOverride == "" {
		warnIfConfigCorrupted(err, quiet)
	}
	return withServerOverride(cfg)
}

// serverOverride is the normalized --server / FSEND_SERVER address for this
// run, "" when none. Set by setServerOverride; never written to the config.
var serverOverride string

// setServerOverride validates the per-run server (the flag beats the env
// var) so a typo fails before any network work.
func setServerOverride(flag string) error {
	v, src := flag, "--server"
	if v == "" {
		v, src = os.Getenv("FSEND_SERVER"), "FSEND_SERVER"
	}
	if v == "" {
		serverOverride = ""
		return nil
	}
	s, err := normalizeServer(v)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", fserrors.ErrUsage, src, err)
	}
	serverOverride = s
	return nil
}

// withServerOverride swaps in the per-run server, leaving cfg untouched.
// The saved server password belongs to the saved server, so it is dropped;
// FSEND_SERVER_PASSWORD still applies.
func withServerOverride(cfg *config.Config) *config.Config {
	if serverOverride == "" {
		return cfg
	}
	return &config.Config{SchemaVersion: cfg.SchemaVersion, Server: serverOverride, CodeLength: cfg.CodeLength}
}

// runConnect implements `fsend --connect ...`:
//
//	fsend --connect                       → print current config + default
//	fsend --connect default               → revert to compiled-in default
//	fsend --connect <host[:port]>         → set custom server (port optional)
//	fsend --connect <host[:port]>,<pw>    → set custom server + password
func runConnect(f *flags) error {
	// A set/revert overwrites the file, so corruption there is moot. But
	// the show path (no args) must warn — otherwise a corrupt config that
	// silently reverts to the default reads as "you're on the default".
	cfg, loadErr := config.Load()

	// Strip the bare-flag sentinel cobra synthesised when the user
	// typed `fsend --connect` with no value. After filtering, an empty
	// slice means "show current server".
	args := make([]string, 0, len(f.connectArgsRaw))
	for _, a := range f.connectArgsRaw {
		if a == connectShowSentinel {
			continue
		}
		args = append(args, a)
	}

	if len(args) == 0 {
		warnIfConfigCorrupted(loadErr, f.quiet)
		printCurrentServer(cfg, f.quiet)
		return nil
	}

	switch args[0] {
	case "default":
		// `default` reverts to the compiled-in server; it takes no
		// password. Reject a stray second element rather than silently
		// dropping it (the user would think they set a password).
		if len(args) > 1 {
			return fmt.Errorf("%w: --connect default takes no password", fserrors.ErrUsage)
		}
		// "Already default" short-circuits only when the file also loaded
		// cleanly. A corrupt file loads as the zero-value (default) config,
		// and this command is E016's suggested fix — it must rewrite the
		// file, or the warning recurs forever.
		if cfg.IsDefault() && loadErr == nil {
			if !f.quiet {
				uxlog.Status(uxlog.Info(), "Already on the default server: "+config.DefaultServer)
			}
			return nil
		}
		cfg.Server = ""
		cfg.ServerPassword = ""
		if err := config.Save(cfg); err != nil {
			return fmt.Errorf("%w: %v", fserrors.ErrConfigWriteFailed, err)
		}
		if !f.quiet {
			uxlog.Status(uxlog.Check(), "Reverted to default server: "+config.DefaultServer)
		}
		return nil
	default:
		if len(args) > 2 {
			return fmt.Errorf("%w: --connect takes at most: <host[:port]>,<password>", fserrors.ErrUsage)
		}
		server, err := normalizeServer(args[0])
		if err != nil {
			return fmt.Errorf("%w: %v", fserrors.ErrUsage, err)
		}
		password := ""
		if len(args) >= 2 {
			password = args[1]
		}
		cfg.Server = server
		cfg.ServerPassword = password
		if err := config.Save(cfg); err != nil {
			return fmt.Errorf("%w: %v", fserrors.ErrConfigWriteFailed, err)
		}
		if !f.quiet {
			msg := "Server set to " + server
			if password != "" {
				msg += " (password set)"
			}
			uxlog.Status(uxlog.Check(), msg)
			warnIfUnresolvable(server)
		}
		return nil
	}
}

// warnIfUnresolvable flags a server whose host doesn't resolve — almost
// always a typo that would otherwise only surface later as E001 on
// every transfer. The config is saved either way (the user may simply
// be offline, or the name may exist only on another network).
func warnIfUnresolvable(server string) {
	host, _, err := net.SplitHostPort(hostPortOf(server))
	if err != nil || net.ParseIP(host) != nil || host == "localhost" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := net.DefaultResolver.LookupHost(ctx, host); err != nil {
		uxlog.Status(uxlog.Warn(), fmt.Sprintf("%q does not resolve from here — saved anyway.", host))
		uxlog.Line("Check the address, or revert with: fsend --connect default")
	}
}

// normalizeServer validates a user-supplied server address and returns
// the form the config stores and serverBaseURL dials.
//
// Accepted shapes:
//   - "host[:port]"               → HTTPS (443 by default); plain HTTP
//     (80) for loopback, so dev loops work without a cert
//   - "http(s)://host[:port][/]"  → the scheme is kept, with its default
//     port when none is given
//
// The stored form is "host:port" when the scheme is the one serverBaseURL
// infers, else "scheme://host:port" — so `--connect http://10.0.0.5`
// really dials plain HTTP instead of HTTPS on port 80.
func normalizeServer(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("server address is empty")
	}
	s = strings.TrimSuffix(s, "/")
	scheme := ""
	if rest, ok := strings.CutPrefix(s, "http://"); ok {
		s, scheme = rest, "http"
	} else if rest, ok := strings.CutPrefix(s, "https://"); ok {
		s, scheme = rest, "https"
	}
	if s == "" {
		return "", fmt.Errorf("server address is empty")
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		// No port supplied — treat the whole input as the host.
		// Strip optional IPv6 brackets so net.JoinHostPort re-adds them.
		host = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
		port = defaultPortFor(scheme, host)
	} else {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("port must be 1-65535, got %q", port)
		}
	}
	if strings.TrimSpace(host) == "" {
		return "", fmt.Errorf("host part is empty in %q", s)
	}
	if !validHost(host) {
		return "", fmt.Errorf("invalid server hostname %q", host)
	}
	addr := net.JoinHostPort(host, port)
	if scheme != "" && scheme != inferredScheme(addr) {
		return scheme + "://" + addr, nil
	}
	return addr, nil
}

// inferredScheme is the scheme serverBaseURL dials a bare host:port with.
func inferredScheme(addr string) string {
	if isLocalAddr(addr) {
		return "http"
	}
	return "https"
}

// hostPortOf strips an explicit scheme from a stored server address.
func hostPortOf(server string) string {
	if _, rest, ok := strings.Cut(server, "://"); ok {
		return rest
	}
	return server
}

// validHost reports whether host is an IP literal or a plausible DNS name.
// Persisting a syntactically impossible host ("not a host!") would break
// every later transfer as E001, so it must be rejected here — unlike a
// well-formed name that merely fails to resolve, which only warns (the
// user may be offline or on another network).
func validHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	host = strings.TrimSuffix(host, ".") // tolerate a FQDN's trailing dot
	for _, label := range strings.Split(host, ".") {
		if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			case r == '-', r == '_': // '_' is invalid DNS but common on LANs
			default:
				return false
			}
		}
	}
	return true
}

// defaultPortFor returns the implicit port for an address where the user
// did not supply one: the scheme's port when one was given, else the port
// of the scheme the host will be dialled with (HTTP for loopback, HTTPS
// for everything else).
func defaultPortFor(scheme, host string) string {
	if scheme == "" {
		scheme = inferredScheme(host)
	}
	if scheme == "http" {
		return "80"
	}
	return "443"
}

// printCurrentServer answers the `fsend --connect` query. The answer
// lines go to stdout (the result of a query, greppable — same
// convention as `git config` / `gh`); the surrounding guidance stays on
// stderr so `fsend --connect | grep` sees only the data.
func printCurrentServer(cfg *config.Config, quiet ...bool) {
	q := len(quiet) > 0 && quiet[0]
	answer := uxlog.On(os.Stdout)
	if !q {
		uxlog.Blank()
	}
	if cfg.IsDefault() {
		answer.Line("Current server: " + config.DefaultServer + " (default)")
		if !q {
			uxlog.Blank()
			uxlog.Line("Set a custom server:  fsend --connect <host[:port]>[,<password>]")
		}
	} else {
		tag := "custom"
		if cfg.ServerPassword != "" {
			tag = "custom, password set"
		}
		answer.Line(fmt.Sprintf("Current server: %s  (%s)", cfg.Server, tag))
		answer.Line("Default server: " + config.DefaultServer)
		if !q {
			uxlog.Blank()
			uxlog.Line("Revert to the default:  fsend --connect default")
			uxlog.Line("Set a new server:       fsend --connect <host[:port]>[,<password>]")
		}
	}
	if !q {
		if p, err := config.Path(); err == nil {
			uxlog.Line("Config file: " + p)
		}
		if v := os.Getenv("FSEND_SERVER"); v != "" {
			// A neutral notice like any other: its marker belongs in the
			// gutter, its text in column 2.
			uxlog.Status(uxlog.Info(), fmt.Sprintf("FSEND_SERVER=%s overrides this for every run in this shell.", v))
		}
		uxlog.Blank()
	}
}
