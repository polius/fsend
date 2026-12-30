//go:build js && wasm

package fsend

import (
	"errors"
	"fmt"
	"io"
	"syscall/js"
)

func jsError(v js.Value) error {
	if v.Type() == js.TypeObject {
		if msg := v.Get("message"); msg.Type() == js.TypeString && msg.String() != "" {
			return fmt.Errorf("fsend: %s", msg.String())
		}
	}
	return fmt.Errorf("fsend: %v", v)
}

func jsCall(fn js.Value, method string, args ...any) (val js.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("fsend: %s: %v", method, r)
		}
	}()
	return fn.Call(method, args...), nil
}

func awaitJS(v js.Value) (js.Value, error) {
	if v.Type() != js.TypeObject {
		return v, nil
	}
	then := v.Get("then")
	if then.Type() != js.TypeFunction {
		return v, nil
	}
	ch := make(chan struct {
		v   js.Value
		err error
	}, 1)
	var onOK, onErr js.Func
	onOK = js.FuncOf(func(_ js.Value, args []js.Value) any {
		val := js.Undefined()
		if len(args) > 0 {
			val = args[0]
		}
		select {
		case ch <- struct {
			v   js.Value
			err error
		}{v: val}:
		default:
		}
		return nil
	})
	onErr = js.FuncOf(func(_ js.Value, args []js.Value) any {
		err := errors.New("fsend: promise rejected")
		if len(args) > 0 {
			err = jsError(args[0])
		}
		select {
		case ch <- struct {
			v   js.Value
			err error
		}{err: err}:
		default:
		}
		return nil
	})
	_, err := jsCall(v, "then", onOK, onErr)
	if err != nil {
		onOK.Release()
		onErr.Release()
		return js.Value{}, err
	}
	res := <-ch
	onOK.Release()
	onErr.Release()
	return res.v, res.err
}

func callAwait(obj js.Value, method string, args ...any) (js.Value, error) {
	v, err := jsCall(obj, method, args...)
	if err != nil {
		return js.Value{}, err
	}
	return awaitJS(v)
}

// AwaitJSValue waits for v if it is a Promise, returning non-promise values
// unchanged. It lets a JS callback invoked from Go resolve asynchronously
// while the calling Go goroutine yields to the browser event loop.
func AwaitJSValue(v js.Value) (js.Value, error) {
	return awaitJS(v)
}

// jsFileReader reads slices of a browser File via JS promises. It
// implements SourceReader so the existing transfer sender can hash/read it.
type jsFileReader struct {
	file js.Value
	size int64
	pos  int64
}

func (r *jsFileReader) Read(p []byte) (int, error) {
	if r.pos >= r.size {
		return 0, io.EOF
	}
	n, err := r.ReadAt(p, r.pos)
	if n > 0 {
		r.pos += int64(n)
	}
	if err == io.EOF && n > 0 {
		return n, nil
	}
	return n, err
}

func (r *jsFileReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= r.size {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	end := off + int64(len(p))
	if end > r.size {
		end = r.size
	}
	blob := r.file.Call("slice", float64(off), float64(end))
	ab, err := awaitJS(blob.Call("arrayBuffer"))
	if err != nil {
		return 0, err
	}
	u8 := js.Global().Get("Uint8Array").New(ab)
	n := u8.Get("length").Int()
	if n > len(p) {
		n = len(p)
	}
	js.CopyBytesToGo(p[:n], u8)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *jsFileReader) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = r.pos + offset
	case io.SeekEnd:
		next = r.size + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative position")
	}
	r.pos = next
	return next, nil
}

func (r *jsFileReader) Close() error { return nil }

// NewJSFileSource wraps a browser File object as a FileSource.
func NewJSFileSource(file js.Value, path string, size uint64, modTimeSec int64) FileSource {
	return FileSource{
		Path:    path,
		Size:    size,
		ModTime: modTimeSec,
		Open: func() (SourceReader, error) {
			return &jsFileReader{file: file, size: int64(size)}, nil
		},
	}
}

// jsSink bridges the automatic JS storage sink to the Go Sink interface.
type jsSink struct {
	obj js.Value
}

func NewJSSink(obj js.Value) FileSink { return &jsSink{obj: obj} }

func (s *jsSink) OpenDir(path string) error {
	_, err := callAwait(s.obj, "openDir", path)
	return err
}

func (s *jsSink) OpenFile(path string, size uint64, modTime int64) (FileWriter, error) {
	v, err := callAwait(s.obj, "openFile", path, float64(size), float64(modTime))
	if err != nil {
		return nil, err
	}
	return &jsFileWriter{obj: v}, nil
}

func (s *jsSink) Finish() error {
	_, err := callAwait(s.obj, "finish")
	return err
}

func (s *jsSink) Abort(err error) error {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	_, aerr := callAwait(s.obj, "abort", msg)
	return aerr
}

type jsFileWriter struct {
	obj js.Value
}

func (w *jsFileWriter) Write(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	arr := js.Global().Get("Uint8Array").New(len(p))
	js.CopyBytesToJS(arr, p)
	_, err := callAwait(w.obj, "write", arr)
	return err
}

func (w *jsFileWriter) Close() error {
	_, err := callAwait(w.obj, "close")
	return err
}

func (w *jsFileWriter) Abort() error {
	_, err := callAwait(w.obj, "abort")
	return err
}
