//go:build js && wasm

// Command fsend-wasm exposes pkg/fsend to browser JavaScript. The web
// wrapper (fsend.js) hides the raw callbacks behind an ES module API.
package main

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"syscall/js"

	"github.com/polius/fsend/pkg/fsend"
)

type job struct {
	cancel context.CancelFunc
}

var (
	jobsMu sync.Mutex
	jobs   = make(map[string]*job)
	nextID uint64
)

func main() {
	js.Global().Set("__fsendStartSend", js.FuncOf(startSend))
	js.Global().Set("__fsendStartReceive", js.FuncOf(startReceive))
	js.Global().Set("__fsendCancel", js.FuncOf(cancelJob))
	if ready := js.Global().Get("__fsendReady"); ready.Type() == js.TypeFunction {
		ready.Invoke()
	}
	select {}
}

func startJob(run func(ctx context.Context, done func(any)) error, onDone js.Value) string {
	jobsMu.Lock()
	nextID++
	id := fmt.Sprintf("%d", nextID)
	ctx, cancel := context.WithCancel(context.Background())
	jobs[id] = &job{cancel: cancel}
	jobsMu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				finishJob(id, onDone, map[string]any{"ok": false, "error": fmt.Sprint(r)})
			}
		}()
		err := run(ctx, func(result any) {
			finishJob(id, onDone, result)
		})
		if err != nil {
			finishJob(id, onDone, map[string]any{"ok": false, "error": err.Error()})
		}
	}()
	return id
}

func finishJob(id string, onDone js.Value, result any) {
	jobsMu.Lock()
	_, active := jobs[id]
	if active {
		delete(jobs, id)
	}
	jobsMu.Unlock()
	if !active {
		return
	}
	if onDone.Type() == js.TypeFunction {
		onDone.Invoke(result)
	}
}

func cancelJob(_ js.Value, args []js.Value) any {
	if len(args) == 0 {
		return nil
	}
	id := args[0].String()
	jobsMu.Lock()
	j := jobs[id]
	jobsMu.Unlock()
	if j != nil {
		j.cancel()
	}
	return nil
}

func startSend(_ js.Value, args []js.Value) any {
	if len(args) == 0 {
		return ""
	}
	opts := args[0]
	onDone := opts.Get("onDone")
	id := startJob(func(ctx context.Context, done func(any)) error {
		data, err := readBytes(opts.Get("data"))
		if err != nil {
			return err
		}
		res, err := fsend.Send(ctx, fsend.SendOptions{
			Stream:         bytes.NewReader(data),
			Name:           stringOpt(opts, "name"),
			IsText:         boolOpt(opts, "isText"),
			Server:         stringOpt(opts, "server"),
			ServerPassword: stringOpt(opts, "serverPassword"),
			Password:       stringOpt(opts, "password"),
			DeviceName:     stringOpt(opts, "deviceName"),
			OnCode: func(c string) {
				invoke(opts.Get("onCode"), c)
			},
			OnPeer: func(name string) {
				invoke(opts.Get("onPeer"), name)
			},
			OnProgress: func(n uint64) {
				invoke(opts.Get("onProgress"), float64(n))
			},
		})
		if err != nil {
			return err
		}
		done(map[string]any{"ok": true, "code": res.Code, "peer": res.Peer})
		return nil
	}, onDone)
	return id
}

func startReceive(_ js.Value, args []js.Value) any {
	if len(args) == 0 {
		return ""
	}
	opts := args[0]
	onDone := opts.Get("onDone")
	id := startJob(func(ctx context.Context, done func(any)) error {
		var sink bytes.Buffer
		res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
			Code:           stringOpt(opts, "code"),
			Sink:           &sink,
			Server:         stringOpt(opts, "server"),
			ServerPassword: stringOpt(opts, "serverPassword"),
			Password:       stringOpt(opts, "password"),
			DeviceName:     stringOpt(opts, "deviceName"),
			Accept: func(offer fsend.Offer) bool {
				fn := opts.Get("accept")
				if fn.Type() != js.TypeFunction {
					return true
				}
				obj := js.Global().Get("Object").New()
				obj.Set("name", offer.Name)
				obj.Set("size", float64(offer.Size))
				obj.Set("fileCount", offer.FileCount)
				obj.Set("isText", offer.IsText)
				ret := fn.Invoke(obj)
				return ret.Type() == js.TypeBoolean && ret.Bool()
			},
			OnProgress: func(n uint64) {
				invoke(opts.Get("onProgress"), float64(n))
			},
		})
		if err != nil {
			return err
		}
		data := js.Global().Get("Uint8Array").New(sink.Len())
		js.CopyBytesToJS(data, sink.Bytes())
		done(map[string]any{
			"ok":        true,
			"data":      data,
			"name":      res.Name,
			"isText":    res.IsText,
			"size":      float64(res.Size),
			"fileCount": res.FileCount,
		})
		return nil
	}, onDone)
	return id
}

func readBytes(v js.Value) ([]byte, error) {
	if v.Type() == js.TypeString {
		return []byte(v.String()), nil
	}
	if v.Type() != js.TypeObject {
		return nil, fmt.Errorf("data is required")
	}
	length := v.Get("length")
	if length.Type() != js.TypeNumber {
		return nil, fmt.Errorf("data must be a Uint8Array")
	}
	buf := make([]byte, length.Int())
	js.CopyBytesToGo(buf, v)
	return buf, nil
}

func stringOpt(opts js.Value, key string) string {
	v := opts.Get(key)
	if v.Type() == js.TypeString {
		return v.String()
	}
	return ""
}

func boolOpt(opts js.Value, key string) bool {
	v := opts.Get(key)
	return v.Type() == js.TypeBoolean && v.Bool()
}

func invoke(fn js.Value, args ...any) {
	if fn.Type() == js.TypeFunction {
		fn.Invoke(args...)
	}
}
