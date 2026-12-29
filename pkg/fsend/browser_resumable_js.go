//go:build js && wasm

package fsend

import (
	"errors"
	"io"
	"syscall/js"
)

// NewJSResumableSink wraps a JS auto-sink object implementing the
// resumable methods.
func NewJSResumableSink(obj js.Value) ResumableSink { return &jsSink{obj: obj} }

func (s *jsSink) OpenPartial(path string, size uint64, modTime int64) (PartialFile, bool, error) {
	v, err := callAwait(s.obj, "openPartial", path, float64(size), float64(modTime))
	if err != nil {
		return nil, false, err
	}
	if v.Type() == js.TypeNull || v.Type() == js.TypeUndefined {
		return nil, false, nil
	}
	return &jsPartialFile{obj: v, size: uint64(v.Get("size").Float())}, true, nil
}

func (s *jsSink) OpenPartialWriter(path string, size uint64, modTime int64, offset uint64, resume bool) (PartialWriter, error) {
	v, err := callAwait(s.obj, "openPartialWriter", path, float64(size), float64(modTime), float64(offset), resume)
	if err != nil {
		return nil, err
	}
	return &jsPartialWriter{obj: v}, nil
}

func (s *jsSink) CommitPartial(path string, size uint64, modTime int64) error {
	_, err := callAwait(s.obj, "commitPartial", path, float64(size), float64(modTime))
	return err
}

func (s *jsSink) DiscardPartial(path string, size uint64, modTime int64) error {
	_, err := callAwait(s.obj, "discardPartial", path, float64(size), float64(modTime))
	return err
}

func (s *jsSink) IsComplete(path string, size uint64, modTime int64) (bool, error) {
	v, err := callAwait(s.obj, "isComplete", path, float64(size), float64(modTime))
	if err != nil {
		return false, err
	}
	return v.Type() == js.TypeBoolean && v.Bool(), nil
}

type jsPartialFile struct {
	obj  js.Value
	size uint64
}

func (f *jsPartialFile) Size() uint64 { return f.size }

func (f *jsPartialFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if uint64(off) >= f.size {
		return 0, io.EOF
	}
	n := len(p)
	if uint64(off)+uint64(n) > f.size {
		n = int(f.size - uint64(off))
	}
	if n == 0 {
		return 0, nil
	}
	v, err := callAwait(f.obj, "read", float64(off), float64(n))
	if err != nil {
		return 0, err
	}
	if v.Type() != js.TypeObject {
		return 0, errors.New("fsend: partial read returned no data")
	}
	got := v.Get("length").Int()
	if got > n {
		got = n
	}
	js.CopyBytesToGo(p[:got], v)
	if got < len(p) {
		return got, io.EOF
	}
	return got, nil
}

func (f *jsPartialFile) Close() error {
	_, err := callAwait(f.obj, "close")
	return err
}

type jsPartialWriter struct {
	obj js.Value
}

func (w *jsPartialWriter) Write(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	arr := js.Global().Get("Uint8Array").New(len(p))
	js.CopyBytesToJS(arr, p)
	_, err := callAwait(w.obj, "write", arr)
	return err
}

func (w *jsPartialWriter) Truncate(size uint64) error {
	_, err := callAwait(w.obj, "truncate", float64(size))
	return err
}

func (w *jsPartialWriter) Close() error {
	_, err := callAwait(w.obj, "close")
	return err
}

func (w *jsPartialWriter) Abort() error {
	_, err := callAwait(w.obj, "abort")
	return err
}
