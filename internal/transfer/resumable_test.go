package transfer

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/polius/fsend/internal/wire"
)

type memPartial struct {
	data []byte
}

func (p *memPartial) Size() uint64 { return uint64(len(p.data)) }
func (p *memPartial) ReadAt(b []byte, off int64) (int, error) {
	r := bytes.NewReader(p.data)
	return r.ReadAt(b, off)
}
func (p *memPartial) Close() error { return nil }

type memResumableSink struct {
	meta       map[string]wire.ListingEntry
	partials   map[string][]byte
	completed  map[string][]byte
	failAfter  int
	bytesWrote int
	finished   bool
}

type memPartialWriter struct {
	sink *memResumableSink
	path string
	meta wire.ListingEntry
	buf  []byte
}

func (w *memPartialWriter) Write(p []byte) error {
	if w.sink.failAfter > 0 && w.sink.bytesWrote+len(p) > w.sink.failAfter {
		// Simulate a connection drop: keep what was written so far.
		return errors.New("injected transfer drop")
	}
	w.sink.bytesWrote += len(p)
	w.buf = append(w.buf, p...)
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
	w.sink.partials[w.path] = append([]byte(nil), w.buf...)
	w.sink.meta[w.path] = w.meta
	return nil
}

func (w *memPartialWriter) Abort() error {
	delete(w.sink.partials, w.path)
	delete(w.sink.meta, w.path)
	return nil
}

func newMemResumableSink(failAfter int) *memResumableSink {
	return &memResumableSink{
		meta:      make(map[string]wire.ListingEntry),
		partials:  make(map[string][]byte),
		completed: make(map[string][]byte),
		failAfter: failAfter,
	}
}

func (s *memResumableSink) OpenDir(string) error { return nil }

func (s *memResumableSink) OpenPartial(path string, size uint64, modTime int64) (PartialFile, bool, error) {
	data, ok := s.partials[path]
	if !ok {
		return nil, false, nil
	}
	meta := s.meta[path]
	if meta.Size != size || meta.ModTimeSec != modTime {
		delete(s.partials, path)
		delete(s.meta, path)
		return nil, false, nil
	}
	return &memPartial{data: data}, true, nil
}

func (s *memResumableSink) OpenPartialWriter(path string, size uint64, modTime int64, offset uint64, resume bool) (PartialWriter, error) {
	meta := wire.ListingEntry{RelativePath: path, Size: size, ModTimeSec: modTime}
	var buf []byte
	if resume {
		buf = append([]byte(nil), s.partials[path]...)
		if offset < uint64(len(buf)) {
			buf = buf[:offset]
		}
	}
	return &memPartialWriter{sink: s, path: path, meta: meta, buf: buf}, nil
}

func (s *memResumableSink) CommitPartial(path string, _ uint64, _ int64) error {
	s.completed[path] = append([]byte(nil), s.partials[path]...)
	delete(s.partials, path)
	delete(s.meta, path)
	return nil
}

func (s *memResumableSink) DiscardPartial(path string, _ uint64, _ int64) error {
	delete(s.partials, path)
	delete(s.meta, path)
	return nil
}

func (s *memResumableSink) IsComplete(path string, size uint64, modTime int64) (bool, error) {
	if data, ok := s.completed[path]; ok {
		meta := s.meta[path]
		return uint64(len(data)) == size && (meta.ModTimeSec == 0 || meta.ModTimeSec == modTime), nil
	}
	return false, nil
}

func (s *memResumableSink) Finish() error {
	s.finished = true
	return nil
}

func (s *memResumableSink) Abort(error) error { return nil }

func TestResumableSinkResumesAfterDrop(t *testing.T) {
	src := t.TempDir()
	data := randBytes(5*wire.MaxChunkSize + 12345)
	path := filepath.Join(src, "large.bin")
	writeFile(t, path, data)
	sources, err := Walk([]string{path}, nil, LinkPreserve)
	if err != nil {
		t.Fatal(err)
	}
	sink := newMemResumableSink(2*wire.MaxChunkSize + 1000)
	_, recvErr := runTransfer(t, SendOptions{Mode: wire.ModeFiles, Sources: sources},
		RecvOptions{ResumableSink: sink})
	if recvErr == nil {
		t.Fatal("expected first attempt to fail")
	}
	t.Logf("after drop: recvErr=%v bytesWrote=%d partials=%d completed=%d", recvErr, sink.bytesWrote, len(sink.partials), len(sink.completed))
	if len(sink.partials["large.bin"]) == 0 {
		t.Fatal("first attempt kept no partial")
	}
	firstWritten := sink.bytesWrote

	sink.failAfter = 0
	var resumedOffset uint64
	se, re := runTransfer(t, SendOptions{Mode: wire.ModeFiles, Sources: sources},
		RecvOptions{
			ResumableSink: sink,
			OnResume: func(_ uint32, offset, _ uint64) {
				resumedOffset = offset
			},
		})
	if se != nil || re != nil {
		t.Fatalf("resume send=%v recv=%v", se, re)
	}
	if resumedOffset == 0 {
		t.Fatal("second attempt did not resume from a partial offset")
	}
	if !bytes.Equal(sink.completed["large.bin"], data) {
		t.Fatalf("resumed content mismatch: got %d bytes, want %d", len(sink.completed["large.bin"]), len(data))
	}
	if sink.bytesWrote-firstWritten >= len(data) {
		t.Fatalf("second attempt re-sent everything: first=%d second=%d size=%d",
			firstWritten, sink.bytesWrote-firstWritten, len(data))
	}
	if !sink.finished {
		t.Fatal("sink Finish not called")
	}
}
