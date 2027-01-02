# Headless Go API

`pkg/fsend` exposes fsend's end-to-end encrypted transfer engine to Go
applications and desktop GUIs on the platforms fsend supports without invoking
the CLI or embedding a browser runtime. It uses the same protocol, crypto,
ICE/QUIC direct path, relay fallback, LAN discovery and resume engine as the
CLI.

## Install

```sh
go get github.com/polius/fsend/pkg/fsend@latest
```

Then import it by module path (the import is versionless; `go.mod` pins the
release):

```go
import "github.com/polius/fsend/pkg/fsend"
```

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
    CodeLength:     16, // 16 (default, 80 bits) or 32 (160 bits)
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
and folders and is mutually exclusive with `Stream`.

## Send text or a stream

```go
codeCh := make(chan string, 1)
errCh := make(chan error, 1)
go func() {
    _, err := fsend.Send(ctx, fsend.SendOptions{
        Stream:  strings.NewReader("hello from my Go app\n"),
        IsText:  true,
        Server:  "https://fsend.example",
        OnCode:  func(code string) { codeCh <- code },
    })
    errCh <- err
}()
select {
case code := <-codeCh:
    fmt.Println("share code:", code)
case err := <-errCh:
    if err != nil {
        log.Fatal("send:", err)
    }
}
```

`OnCode` fires when the code is usable to share: after the server accepts
Create, or when local-network pairing begins/wins. It may fire again if an
uncertain Create outcome replaces the code, and it may not fire at all if the
send fails before either path succeeds, so select on the send error as above
instead of blocking on the code channel unconditionally.

`fsend.SendText(ctx, text, opts)` is shorthand for the text case. Use `Stream`
with `IsText: false` for an opaque byte stream.

## Receive files

```go
res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
    Code:           code, // share code from the sender (display or canonical form)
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
        return promptForPassphrase(attempt) // provided by your app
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
`TotalBytes`, `Peer`, `Route` and `HasPassword`. `Overwrite` replaces conflicting
files instead of keeping both copies.

## Receive text or a stream

Use `Sink` to receive raw bytes for a single file or stream, or a tar archive
for a folder/multiple files:

```go
var text bytes.Buffer
res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
    Code:   code,
    Sink:   &text,
    Server: "https://fsend.example",
})
if err != nil {
    log.Fatal(err)
}
fmt.Print(text.String()) // for text transfers res.Text holds the same string
```

`OnText` also delivers decoded text payloads. `TargetDir` and `Sink` are
mutually exclusive.

## LAN discovery and `LocalOnly`

By default, `Send` announces the share code on the local network over mDNS
while also pairing through the configured server; `Receive` probes the local
network first and falls back to the server, then relay.

Set `LocalOnly: true` on both sides to use LAN mDNS and QUIC without contacting
any pairing server:

```go
// sender
fsend.Send(ctx, fsend.SendOptions{Paths: []string{"/path/to/file"}, LocalOnly: true, OnCode: showCode})

// receiver
fsend.Receive(ctx, fsend.ReceiveOptions{Code: code, TargetDir: "/path/to/downloads", LocalOnly: true})
```

## Callbacks and sanitization

Callbacks are invoked in sequence and are not called concurrently with each
other. `OnCode` may run on a pairing goroutine rather than the goroutine
running `Send`. `Accept` and `PromptPassword` are synchronous and may block
for user input; the transfer waits for them and stops when `ctx` is
cancelled. Notification callbacks (`OnCode`, `OnPeer`, `OnProgress`,
`OnText`) should return promptly and must not call `Send` or `Receive`
recursively. Use your own synchronization if they read state shared with
other goroutines.

Peer-supplied display strings exposed through `Offer`, `Progress` and the
`Peer`/`DisplayName` fields are sanitized: control characters, Unicode format
characters and bidirectional overrides are stripped before your UI sees them.

## Passwords, cancellation, retries and errors

- `Password` enables the sender's Argon2id + PSK passphrase check;
  `PromptPassword` is called by `Receive` when a passphrase is required or
  rejected.
- Cancel through `ctx`; active sockets and operations stop promptly.
- Transient file-transfer drops retry and resume within the same `Receive`
  call: partial files stay under `TargetDir` and are reused by the next attempt.
- Errors wrap exported sentinels, usable with `errors.Is`:

```go
if errors.Is(err, fsend.ErrServerAuthRequired) {
    // ask the user for the server password
}
```

Common sentinels include `ErrServerUnreachable`, `ErrServerAuthRequired`,
`ErrServerTooOld`, `ErrClientTooOld`,
`ErrCodeNotFound`, `ErrSessionConflict`, `ErrReceiverDeclined`,
`ErrWrongPassword`, `ErrPasswordRequired`,
`ErrTransientFailure`, `ErrConnectFailed`, `ErrTargetExists`, `ErrUsage` and
`ErrInvalidCodeFormat`. See the package reference for the full list. Cancelling
`ctx` returns `context.Canceled` or `context.DeadlineExceeded`.
