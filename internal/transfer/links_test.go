package transfer

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/wire"
)

// A tree with links round-trips: each link arrives as a link with the same
// target (folder, dangling and absolute ones included), and nothing is
// followed on the way.
func TestLinks_RoundTrip(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "tree", "a.txt"), []byte("data"))
	writeFile(t, filepath.Join(src, "tree", "sub", "b.txt"), []byte("bee"))
	mkSymlink(t, "a.txt", filepath.Join(src, "tree", "file-link"))
	mkSymlink(t, "sub", filepath.Join(src, "tree", "dir-link"))
	mkSymlink(t, "missing", filepath.Join(src, "tree", "dangling"))
	abs := filepath.Join(src, "tree", "a.txt")
	mkSymlink(t, abs, filepath.Join(src, "tree", "abs-link"))

	dst := t.TempDir()
	if sendErr, recvErr := fileTransfer(t, []string{filepath.Join(src, "tree")}, dst, nil); sendErr != nil || recvErr != nil {
		t.Fatalf("send=%v recv=%v", sendErr, recvErr)
	}
	root := filepath.Join(dst, "tree")
	for name, want := range map[string]string{
		"file-link": "a.txt", "dir-link": "sub", "dangling": "missing", "abs-link": abs,
	} {
		got, err := os.Readlink(filepath.Join(root, name))
		if err != nil || got != want {
			t.Errorf("%s: readlink = %q, %v; want %q", name, got, err, want)
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "data" {
		t.Errorf("a.txt = %q, %v", b, err)
	}
}

// An identical link already at the destination is skipped like an identical
// file, not treated as a conflict.
func TestLinks_IdenticalSkipped(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "tree", "a.txt"), []byte("data"))
	mkSymlink(t, "a.txt", filepath.Join(src, "tree", "l"))
	dst := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dst, "tree"), 0o755); err != nil {
		t.Fatal(err)
	}
	mkSymlink(t, "a.txt", filepath.Join(dst, "tree", "l"))

	var skipped int
	sendErr, recvErr := fileTransfer(t, []string{filepath.Join(src, "tree")}, dst, func(o *RecvOptions) {
		o.OnSkip = func(uint32) { skipped++ }
	})
	if sendErr != nil || recvErr != nil {
		t.Fatalf("send=%v recv=%v (an identical link must not be a conflict)", sendErr, recvErr)
	}
	if skipped != 1 {
		t.Errorf("skipped = %d, want the identical link", skipped)
	}
}

// A differing link is the user's file: kept by default (reported, E013) and
// replaced only with --overwrite.
func TestLinks_DifferingKeptOrReplaced(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "tree"), 0o755); err != nil {
		t.Fatal(err)
	}
	mkSymlink(t, "new-target", filepath.Join(src, "tree", "l"))

	dst := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dst, "tree"), 0o755); err != nil {
		t.Fatal(err)
	}
	mkSymlink(t, "old-target", filepath.Join(dst, "tree", "l"))

	var kept int
	sendErr, recvErr := fileTransfer(t, []string{filepath.Join(src, "tree")}, dst, func(o *RecvOptions) {
		o.OnConflictKept = func(string) { kept++ }
	})
	if sendErr != nil || recvErr != nil {
		t.Fatalf("send=%v recv=%v", sendErr, recvErr)
	}
	if got, _ := os.Readlink(filepath.Join(dst, "tree", "l")); got != "old-target" || kept != 1 {
		t.Errorf("kept link = %q (kept=%d), want the user's old-target", got, kept)
	}

	sendErr, recvErr = fileTransfer(t, []string{filepath.Join(src, "tree")}, dst, func(o *RecvOptions) {
		o.Overwrite = true
	})
	if sendErr != nil || recvErr != nil {
		t.Fatalf("overwrite: send=%v recv=%v", sendErr, recvErr)
	}
	if got, _ := os.Readlink(filepath.Join(dst, "tree", "l")); got != "new-target" {
		t.Errorf("link = %q, want new-target", got)
	}
}

// newClassifyFor makes a classifier for a direct listing test.
func newClassifyFor(t *testing.T, allowLinks bool) *classifier {
	t.Helper()
	dir := t.TempDir()
	return &classifier{targetDir: dir, allowSymlinks: allowLinks, sem: probeFS(dir), ps: newPartialStore(dir)}
}

// A listing where an entry lives under a link entry is refused: a crafted
// sender aiming a later write through the link.
func TestLinks_ChildOfLinkRejected(t *testing.T) {
	c := newClassifyFor(t, true)
	_, err := c.run([]wire.ListingEntry{
		{Index: 0, RelativePath: "d", Type: wire.EntryDir},
		{Index: 1, RelativePath: "d/l", Type: wire.EntrySymlink, LinkTarget: "/tmp"},
		{Index: 2, RelativePath: "d/l/x", Type: wire.EntryFile, Size: 1},
	})
	if !errors.Is(err, fserrors.ErrPathTraversal) {
		t.Fatalf("run = %v, want ErrPathTraversal", err)
	}
}

// A link entry from a peer that did not negotiate CapSymlinks is refused for
// the whole listing, as an unknown type always was.
func TestLinks_UnnegotiatedRejected(t *testing.T) {
	c := newClassifyFor(t, false)
	_, err := c.run([]wire.ListingEntry{
		{Index: 0, RelativePath: "l", Type: wire.EntrySymlink, LinkTarget: "x"},
	})
	if !errors.Is(err, fserrors.ErrPathTraversal) {
		t.Fatalf("run = %v, want ErrPathTraversal", err)
	}
}

// A target that cannot be a link at all costs that entry, not the transfer.
func TestLinks_InvalidTargetRefused(t *testing.T) {
	for name, target := range map[string]string{
		"empty": "",
		"nul":   "a\x00b",
		"long":  string(make([]byte, maxLinkTarget+1)),
	} {
		c := newClassifyFor(t, true)
		plans, err := c.run([]wire.ListingEntry{
			{Index: 0, RelativePath: "l", Type: wire.EntrySymlink, LinkTarget: target},
		})
		if err != nil {
			t.Fatalf("%s: run = %v, want a per-entry refusal", name, err)
		}
		if plans[0].disp != dispRefused || plans[0].skipReason == "" {
			t.Errorf("%s: plan = %+v, want refused with a reason", name, plans[0])
		}
	}
}

// The stdout/tar sink carries links as tar symlink entries, never as empty
// files, so `fsend <code> -o - | tar x` recreates them.
func TestLinks_SinkTar(t *testing.T) {
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "tree", "a.txt"), []byte("data"))
	mkSymlink(t, "a.txt", filepath.Join(src, "tree", "l"))
	sources, err := Walk([]string{filepath.Join(src, "tree")}, nil, LinkPreserve)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	sendErr, recvErr := runTransfer(t,
		SendOptions{Mode: wire.ModeFiles, Sources: sources},
		RecvOptions{TargetDir: t.TempDir(), Sink: &buf})
	if sendErr != nil || recvErr != nil {
		t.Fatalf("send=%v recv=%v", sendErr, recvErr)
	}
	tr := tar.NewReader(&buf)
	var links int
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeSymlink {
			links++
			if h.Name != "tree/l" || h.Linkname != "a.txt" {
				t.Errorf("tar link = %q -> %q, want tree/l -> a.txt", h.Name, h.Linkname)
			}
		}
	}
	if links != 1 {
		t.Errorf("tar carried %d links, want 1", links)
	}
}

// A sender offering links to a receiver without CapSymlinks refuses the
// pairing with a reason instead of letting the old receiver fail on the
// listing.
func TestLinks_SenderRefusesOldReceiver(t *testing.T) {
	src := t.TempDir()
	mkSymlink(t, "x", filepath.Join(src, "l"))
	sources, err := Walk([]string{filepath.Join(src, "l")}, nil, LinkPreserve)
	if err != nil {
		t.Fatal(err)
	}
	sendErr, recvErr := runTransfer(t,
		SendOptions{Mode: wire.ModeFiles, Sources: sources},
		RecvOptions{TargetDir: t.TempDir(), withoutCaps: wire.CapSymlinks})
	if !errors.Is(sendErr, fserrors.ErrIncompatibleVersion) {
		t.Fatalf("send = %v, want ErrIncompatibleVersion", sendErr)
	}
	if recvErr == nil {
		t.Error("the receiver must hear why the transfer ended")
	}
}
