package fsend_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/polius/fsend/pkg/fsend"
)

type dropController struct {
	mu     sync.Mutex
	conns  []*countingConn
	total  int64
	dropAt int64
	fired  bool
}

type countingConn struct {
	net.PacketConn
	c *dropController
}

func (c *dropController) wrap(pc net.PacketConn) net.PacketConn {
	cc := &countingConn{PacketConn: pc, c: c}
	c.mu.Lock()
	c.conns = append(c.conns, cc)
	c.mu.Unlock()
	return cc
}

func (cc *countingConn) add(n int) {
	cc.c.mu.Lock()
	if cc.c.fired {
		cc.c.mu.Unlock()
		return
	}
	cc.c.total += int64(n)
	if cc.c.total < cc.c.dropAt {
		cc.c.mu.Unlock()
		return
	}
	cc.c.mu.Unlock()
	cc.c.fire()
}

// fire closes every wrapped connection once, simulating a transport drop.
func (c *dropController) fire() {
	c.mu.Lock()
	if c.fired {
		c.mu.Unlock()
		return
	}
	c.fired = true
	conns := append([]*countingConn(nil), c.conns...)
	c.mu.Unlock()
	for _, cc := range conns {
		_ = cc.Close()
	}
}

func (cc *countingConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := cc.PacketConn.ReadFrom(p)
	if err == nil {
		cc.add(n)
	}
	return n, addr, err
}

func (cc *countingConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := cc.PacketConn.WriteTo(p, addr)
	if err == nil {
		cc.add(n)
	}
	return n, err
}

type memResumableSink struct {
	mu        sync.Mutex
	meta      map[string]fsend.FileInfo
	partials  map[string][]byte
	completed map[string][]byte
	failAfter int
	wrote     int
	resumedAt uint64
	finished  bool
	onWrote   func(int)
}

type memPartialFile struct {
	data []byte
}

func (f *memPartialFile) Size() uint64 { return uint64(len(f.data)) }
func (f *memPartialFile) ReadAt(p []byte, off int64) (int, error) {
	return bytes.NewReader(f.data).ReadAt(p, off)
}
func (f *memPartialFile) Close() error { return nil }

type memPartialWriter struct {
	sink *memResumableSink
	path string
	meta fsend.FileInfo
	buf  []byte
}

func (w *memPartialWriter) Write(p []byte) error {
	w.sink.mu.Lock()
	if w.sink.failAfter > 0 && w.sink.wrote+len(p) > w.sink.failAfter {
		w.sink.mu.Unlock()
		return errors.New("injected drop")
	}
	w.sink.wrote += len(p)
	w.buf = append(w.buf, p...)
	wrote := w.sink.wrote
	hook := w.sink.onWrote
	w.sink.mu.Unlock()
	if hook != nil {
		hook(wrote)
	}
	return nil
}

func (w *memPartialWriter) Truncate(n uint64) error {
	if n > uint64(len(w.buf)) {
		return errors.New("truncate beyond end")
	}
	w.buf = w.buf[:n]
	return nil
}

func (w *memPartialWriter) Close() error {
	w.sink.mu.Lock()
	defer w.sink.mu.Unlock()
	w.sink.partials[w.path] = append([]byte(nil), w.buf...)
	w.sink.meta[w.path] = w.meta
	return nil
}

func (w *memPartialWriter) Abort() error {
	w.sink.mu.Lock()
	defer w.sink.mu.Unlock()
	delete(w.sink.partials, w.path)
	delete(w.sink.meta, w.path)
	return nil
}

func newMemResumableSink(failAfter int) *memResumableSink {
	return &memResumableSink{
		meta:      make(map[string]fsend.FileInfo),
		partials:  make(map[string][]byte),
		completed: make(map[string][]byte),
		failAfter: failAfter,
	}
}

func (s *memResumableSink) OpenDir(string) error { return nil }

func (s *memResumableSink) OpenPartial(path string, size uint64, modTime int64) (fsend.PartialFile, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.partials[path]
	if !ok || s.meta[path].Size != size {
		return nil, false, nil
	}
	return &memPartialFile{data: append([]byte(nil), data...)}, true, nil
}

func (s *memResumableSink) OpenPartialWriter(path string, size uint64, modTime int64, offset uint64, resume bool) (fsend.PartialWriter, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var buf []byte
	if resume {
		buf = append([]byte(nil), s.partials[path]...)
		if offset < uint64(len(buf)) {
			buf = buf[:offset]
		}
		if offset > s.resumedAt {
			s.resumedAt = offset
		}
	}
	return &memPartialWriter{sink: s, path: path, meta: fsend.FileInfo{Path: path, Size: size}, buf: buf}, nil
}

func (s *memResumableSink) CommitPartial(path string, _ uint64, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completed[path] = append([]byte(nil), s.partials[path]...)
	delete(s.partials, path)
	delete(s.meta, path)
	return nil
}

func (s *memResumableSink) DiscardPartial(path string, _ uint64, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.partials, path)
	delete(s.meta, path)
	return nil
}

func (s *memResumableSink) IsComplete(path string, size uint64, modTime int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.completed[path]
	return ok && uint64(len(data)) == size, nil
}

func (s *memResumableSink) Finish() error {
	s.mu.Lock()
	s.finished = true
	s.mu.Unlock()
	return nil
}

func (s *memResumableSink) Abort(error) error { return nil }

func TestResumableRetryAfterDrop(t *testing.T) {
	serverURL := startTestServer(t, "resume-test-password-1234")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	drop := &dropController{dropAt: 1 << 62}
	restore := fsend.SetTestPacketConnWrapper(drop.wrap)
	defer restore()

	data := make([]byte, 5<<20+12345)
	if _, err := rand.Read(data); err != nil {
		t.Fatalf("rand: %v", err)
	}
	size := uint64(len(data))
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.SendFiles(ctx, []fsend.FileSource{
			{
				Path:    "big.bin",
				Size:    size,
				ModTime: 1_700_000_000,
				Open: func() (fsend.SourceReader, error) {
					return memSource{bytes.NewReader(data)}, nil
				},
			},
		}, fsend.SendOptions{
			Server:         serverURL,
			ServerPassword: "resume-test-password-1234",
			OnCode:         func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()

	sink := newMemResumableSink(0)
	sink.onWrote = func(written int) {
		if written >= 1<<20 {
			drop.fire()
		}
	}
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           <-codeCh,
		Server:         serverURL,
		ServerPassword: "resume-test-password-1234",
		FileSink:       newMemSink(),
		ResumableSink:  sink,
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("SendFiles: %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].Path != "big.bin" || res.Files[0].Size != size {
		t.Fatalf("result = %+v", res)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if !bytes.Equal(sink.completed["big.bin"], data) {
		t.Fatalf("received %d bytes, want %d", len(sink.completed["big.bin"]), len(data))
	}
	t.Logf("drop fired=%v total=%d resumedAt=%d wrote=%d partials=%d completed=%d", drop.fired, drop.total, sink.resumedAt, sink.wrote, len(sink.partials), len(sink.completed))
	if sink.resumedAt == 0 {
		t.Fatal("retry did not resume from a partial offset")
	}
	if !drop.fired {
		t.Fatal("drop was never injected")
	}
	if sink.wrote >= len(data)+512*1024 {
		t.Fatalf("wrote %d bytes across attempts for a %d-byte file; expected resume savings (resumed at %d)", sink.wrote, len(data), sink.resumedAt)
	}
	if !sink.finished {
		t.Fatal("sink Finish not called")
	}
}

var _ io.ReaderAt = (*memPartialFile)(nil)
