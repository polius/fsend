# Headless Go API

`pkg/fsend` exposes fsend's end-to-end encrypted transfer engine to Go
applications, mobile bindings and desktop GUIs without invoking the CLI or
embedding a browser runtime. It uses the same protocol, crypto, ICE/QUIC
direct path, relay fallback, LAN discovery and resume engine as the CLI.

## Install

Install the latest released version:

```sh
go get github.com/polius/fsend/pkg/fsend@latest
```

`@latest` selects the newest tagged release (not `main`) and records that exact
version in your application's `go.mod` and `go.sum`, so subsequent builds are
pinned and reproducible.

Then import the package by its module path:

```go
import "github.com/polius/fsend/pkg/fsend"
```

The import path itself is versionless because Go modules resolve the version
from `go.mod` (and `go.sum`), not from the import string.

See the API reference at
[pkg.go.dev/github.com/polius/fsend/pkg/fsend](https://pkg.go.dev/github.com/polius/fsend/pkg/fsend).

## Send files or folders

```go
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
defer cancel()

res, err := fsend.Send(ctx, fsend.SendOptions{
    Paths:          []string{"/path/to/file-or-folder"},
    Server:         "https://fsend.example", // optional; default server if empty
    ServerPassword: os.Getenv("FSEND_SERVER_PASSWORD"),
    Password:       "optional transfer passphrase",
    DeviceName:     "my-app",
    OnCode: func(code string) {
        fmt.Println("share code:", code)
    },
    OnPeer: func(peer, route string, accepted bool) {
        fmt.Println("paired with", peer, "over", route)
    },
    OnProgress: func(p fsend.Progress) {
        fmt.Printf("%s: %d/%d bytes\n", p.Path, p.Transferred, p.Total)
    },
})
if err != nil {
    log.Fatal(err)
}
fmt.Println("sent", res.Code, "to", res.Peer, res.VerifiedFiles, "verified files")
```

Folders are sent with their relative tree. `Paths` can contain multiple files
and folders. `Paths` and `Stream` are mutually exclusive.

## Send text or a stream

```go
codeCh := make(chan string, 1)
go func() {
    _, err := fsend.Send(ctx, fsend.SendOptions{
        Stream:  strings.NewReader("hello from my Go app\n"),
        IsText:  true,
        Server:  "https://fsend.example",
        OnCode:  func(code string) { codeCh <- code },
    })
    if err != nil {
        log.Println("send:", err)
    }
}()
fmt.Println("share code:", <-codeCh)
```

`fsend.SendText(ctx, text, opts)` is a shorthand for the text case. Use
`Stream` with `IsText: false` for an opaque byte stream.

## Receive files

```go
res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
    Code:           code,
    TargetDir:      "/path/to/downloads",
    Server:         "https://fsend.example",
    ServerPassword: os.Getenv("FSEND_SERVER_PASSWORD"),
    Overwrite:      false,
    Accept: func(offer fsend.Offer) bool {
        fmt.Printf("incoming from %s: %d files, %d bytes\n",
            offer.Peer, len(offer.Files), offer.TotalBytes)
        return true
    },
    PromptPassword: func(attempt int) (string, error) {
        return promptForPassphrase(attempt)
    },
    OnProgress: func(p fsend.Progress) {
        fmt.Printf("%s: %d/%d bytes\n", p.Path, p.Transferred, p.Total)
    },
})
if err != nil {
    log.Fatal(err)
}
fmt.Println("received", len(res.Files), "files from", res.Peer, "over", res.Route)
```

`Accept` may inspect `Offer.Files` (path, size and classification status:
`"new"`, `"identical"`, `"differs"`, `"resume"` or `"refused"`), `Text`,
`TotalBytes`, `Peer`, `Route` and `HasPassword` before accepting. `Overwrite`
replaces conflicting files instead of keeping both copies.

Callbacks run in sequence on the goroutine running `Send` or `Receive`.
`Accept` and `PromptPassword` are synchronous and may block for user input; the
transfer waits for them and stops when `ctx` is cancelled. Notification
callbacks (`OnCode`, `OnPeer`, `OnProgress`, `OnText`) should return promptly
and must not call `Send` or `Receive` recursively. Use your own synchronization
if they read state shared with other goroutines.

Peer-supplied display strings exposed through `Offer`, `Progress` and the
`Peer`/`DisplayName` fields are sanitized: control characters, Unicode format
characters and bidirectional overrides are stripped before your UI sees them.

## Receive text or a stream

Use `Sink` to receive raw bytes for a single file or stream, or a tar archive
for a folder/multiple files:

```go
var text bytes.Buffer
res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
    Code:   code,
    Sink:   &text,
    Server: "https://fsend.example",
    OnText: func(s string) { fmt.Println("received text:", s) },
})
if err != nil {
    log.Fatal(err)
}
fmt.Println(text.String(), res.Text)
```

Use a file or `io.Writer` as `Sink` for non-text streams. `Receive` writes
files into `TargetDir` when `Sink` is nil; `TargetDir` and `Sink` are mutually
exclusive.

## LAN discovery and fallback

By default, `Send` announces the share code on the local network over mDNS
while also pairing through the configured server. `Receive` probes the local
network first and falls back to the server, then relay, when no LAN sender is
found.

Use `LocalOnly: true` when the transfer must never contact a pairing server.

## Local network only

Set `LocalOnly: true` on both `Send` and `Receive` to use LAN mDNS discovery
and QUIC without contacting any pairing server:

```go
// sender
fsend.Send(ctx, fsend.SendOptions{
    Paths:     []string{"/path/to/file"},
    LocalOnly: true,
    OnCode:    showCode,
})

// receiver
fsend.Receive(ctx, fsend.ReceiveOptions{
    Code:      code,
    TargetDir: "/path/to/downloads",
    LocalOnly: true,
})
```

## Passwords, cancellation and retries

- `Password` enables the sender's extra Argon2id + PSK passphrase check.
- `PromptPassword` is called by `Receive` when a passphrase is required or rejected.
- Cancel by cancelling `ctx`; active sockets and operations stop promptly.
- File transfers retry and resume automatically on transient drops within the
  same `Receive` call: partial files stay under `TargetDir` and are reused by
  the next attempt.

## Errors

`Send`, `SendText` and `Receive` return wrapped sentinel errors that can be
matched with `errors.Is`:

```go
if errors.Is(err, fsend.ErrServerAuthRequired) {
    // ask the user for the server password
}
```

Exported sentinels cover invalid codes, server and pairing failures
(`ErrServerUnreachable`, `ErrServerAuthRequired`, `ErrRateLimited`,
`ErrCodeNotFound`, `ErrCodeAlreadyClaimed`, `ErrSessionExpired`,
`ErrTooManyPairingFailures`), transfer outcomes (`ErrReceiverDeclined`,
`ErrWrongPassword`, `ErrPasswordRequired`, `ErrPeerCancelled`,
`ErrPeerAuthFailed`, `ErrTransientFailure`, `ErrConnectFailed`), and file
errors (`ErrUsage`, `ErrTargetExists`, `ErrPathTraversal`, `ErrHashMismatch`,
`ErrDiskFull`, `ErrWriteFailed`, `ErrReadFailed`). See the package reference
for the full list. Cancelling `ctx` returns `context.Canceled` or
`context.DeadlineExceeded`.

## Testing

```sh
go test ./pkg/fsend
go test ./test/e2e -run 'Headless'
```

The package tests cover paths/target directories, streams/sinks, LAN-only
transfers, server/transfer passwords and prompt retries, overwrite conflicts,
declined offers, callback cancellation, option validation, metadata
sanitization and retry/resume after a dropped connection. The E2E tests run
the Go API against the built CLI binary in both directions for files, raw
streams and text, password prompts, overwrite conflicts, declines, server
fallback and `LocalOnly`.
