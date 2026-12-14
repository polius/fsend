//go:build darwin || freebsd || openbsd || netbsd || dragonfly || linux

package uxlog

import (
	"bytes"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// bgQuery asks for the background colour (OSC 11) and then for the device
// attributes (DA1). Every terminal answers DA1 and answers in order, so its
// reply marks the end: no guessing whether an OSC 11 answer is still on the
// way, and nothing of ours is left in the input buffer.
const bgQuery = "\x1b]11;?\x1b\\\x1b[c"

// bgQuerySilence is how long the terminal may stay silent before fsend
// gives up (a pseudo-terminal with no emulator behind it never answers).
// Real terminals answer within milliseconds; the read ends as soon as the
// DA1 reply arrives. In tenths of a second, the unit termios VTIME uses.
const bgQuerySilence = 3

// queryBackground asks the controlling terminal for its background colour
// and classifies it. Any failure — no terminal, a background job, a
// terminal that stays silent — is themeUnknown, which renders in the
// terminal's own ANSI colours.
func queryBackground() theme {
	// The query reads and writes the controlling terminal. Only query when
	// stdin is that same interactive terminal; otherwise typed input has no
	// business being touched.
	if !IsTTY(os.Stdin) {
		return themeUnknown
	}
	f, err := os.OpenFile("/dev/tty", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return themeUnknown
	}
	defer func() { _ = f.Close() }()
	fd := int(f.Fd())
	// Only the foreground job may change terminal modes; a background job
	// that tried would be stopped by SIGTTOU.
	if pgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); err != nil || pgrp != unix.Getpgrp() {
		return themeUnknown
	}
	// Never touch the terminal when the user already has input queued.
	if n, err := unix.IoctlGetInt(fd, ioctlBytesAvailable); err == nil && n > 0 {
		return themeUnknown
	}
	old, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return themeUnknown
	}
	raw := *old
	raw.Lflag &^= unix.ECHO | unix.ICANON
	raw.Cc[unix.VMIN] = 0
	raw.Cc[unix.VTIME] = bgQuerySilence
	if err := unix.IoctlSetTermios(fd, ioctlSetTermios, &raw); err != nil {
		return themeUnknown
	}
	defer func() { _ = unix.IoctlSetTermios(fd, ioctlSetTermios, old) }()
	if _, err := unix.Write(fd, []byte(bgQuery)); err != nil {
		return themeUnknown
	}
	var reply []byte
	buf := make([]byte, 64)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && len(reply) < 4096 {
		n, err := unix.Read(fd, buf)
		if err == unix.EINTR {
			continue
		}
		if n <= 0 {
			break // silence: the terminal has said all it will
		}
		chunk := buf[:n]
		if len(reply) == 0 && chunk[0] != 0x1b {
			// User input, not a terminal reply: keep every byte for the
			// next prompt and stop asking.
			stashPendingInput(append([]byte(nil), chunk...))
			return themeUnknown
		}
		reply = append(reply, chunk...)
		if end, ok := daReplyEnd(reply); ok {
			if end < len(reply) {
				stashPendingInput(append([]byte(nil), reply[end:]...))
				reply = reply[:end]
			}
			break
		}
	}
	if th, ok := parseOSC11(reply); ok {
		return th
	}
	return themeUnknown
}

// daReplyEnd returns the byte offset just past a complete DA1 answer.
func daReplyEnd(reply []byte) (int, bool) {
	i := bytes.Index(reply, []byte("\x1b[?"))
	if i < 0 {
		return 0, false
	}
	if j := bytes.IndexByte(reply[i:], 'c'); j > 0 {
		return i + j + 1, true
	}
	return 0, false
}
