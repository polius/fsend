//go:build js && wasm

// Command fsend-wasm exposes pkg/fsend to browser JavaScript. web/fsend.js
// wraps these raw callbacks into the public library API.
package main

import (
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
		if err := run(ctx, func(res any) { finishJob(id, onDone, res) }); err != nil {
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

func stringOpt(opts js.Value, key string) string {
	v := opts.Get(key)
	if v.Type() == js.TypeString {
		return v.String()
	}
	return ""
}

func progressVal(p fsend.Progress) any {
	return map[string]any{
		"path":               p.Path,
		"transferred":        float64(p.Transferred),
		"total":              float64(p.Total),
		"overallTransferred": float64(p.OverallTransferred),
		"overallTotal":       float64(p.OverallTotal),
	}
}

func startSend(_ js.Value, args []js.Value) any {
	if len(args) == 0 {
		return ""
	}
	opts := args[0]
	onDone := opts.Get("onDone")
	id := startJob(func(ctx context.Context, done func(any)) error {
		sendOpts := fsend.SendOptions{
			Server:         stringOpt(opts, "server"),
			ServerPassword: stringOpt(opts, "serverPassword"),
			Password:       stringOpt(opts, "password"),
			DeviceName:     stringOpt(opts, "deviceName"),
			ResumeCode:     stringOpt(opts, "resumeCode"),
			OnCode: func(code string) {
				invoke(opts.Get("onCode"), code)
			},
			OnProgress: func(p fsend.Progress) {
				invoke(opts.Get("onProgress"), progressVal(p))
			},
		}
		var res *fsend.SendResult
		var err error
		if opts.Get("text").Type() == js.TypeString {
			res, err = fsend.SendText(ctx, opts.Get("text").String(), sendOpts)
		} else {
			fsVal := opts.Get("files")
			var files []fsend.FileSource
			if fsVal.Type() == js.TypeObject && !fsVal.IsNull() {
				n := fsVal.Get("length").Int()
				for i := 0; i < n; i++ {
					item := fsVal.Index(i)
					file := item.Get("file")
					path := item.Get("path").String()
					size := uint64(item.Get("size").Float())
					mod := int64(item.Get("lastModified").Float() / 1000)
					files = append(files, fsend.NewJSFileSource(file, path, size, mod))
				}
			}
			res, err = fsend.SendFiles(ctx, files, sendOpts)
		}
		if err != nil {
			return err
		}
		done(map[string]any{"ok": true, "code": res.Code})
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
		accept := opts.Get("accept")
		res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
			Code:           stringOpt(opts, "code"),
			Server:         stringOpt(opts, "server"),
			ServerPassword: stringOpt(opts, "serverPassword"),
			Password:       stringOpt(opts, "password"),
			DeviceName:     stringOpt(opts, "deviceName"),
			FileSink:       fsend.NewJSSink(opts.Get("sink")),
			ResumableSink:  fsend.NewJSResumableSink(opts.Get("sink")),
			Accept: func(offer fsend.Offer) bool {
				if accept.Type() != js.TypeFunction {
					return true
				}
				obj := js.Global().Get("Object").New()
				obj.Set("text", offer.Text)
				obj.Set("textSize", float64(offer.TextSize))
				obj.Set("totalBytes", float64(offer.TotalBytes))
				obj.Set("peer", offer.Peer)
				obj.Set("displayName", offer.DisplayName)
				obj.Set("route", offer.Route)
				obj.Set("hasPassword", offer.HasPassword)
				obj.Set("fileCount", offer.FileCount)
				arr := js.Global().Get("Array").New(len(offer.Entries))
				for i, e := range offer.Entries {
					item := js.Global().Get("Object").New()
					item.Set("path", e.Path)
					item.Set("kind", e.Kind)
					item.Set("size", float64(e.Size))
					arr.SetIndex(i, item)
				}
				obj.Set("entries", arr)
				files := js.Global().Get("Array").New(len(offer.Files))
				for i, f := range offer.Files {
					item := js.Global().Get("Object").New()
					item.Set("path", f.Path)
					item.Set("size", float64(f.Size))
					item.Set("status", f.Status)
					files.SetIndex(i, item)
				}
				obj.Set("files", files)
				ret := accept.Invoke(obj)
				if ret.Type() == js.TypeObject {
					if then := ret.Get("then"); then.Type() == js.TypeFunction {
						v, err := fsend.AwaitJSValue(ret)
						if err != nil {
							return false
						}
						ret = v
					}
				}
				return ret.Type() == js.TypeBoolean && ret.Bool()
			},
			OnProgress: func(p fsend.Progress) {
				invoke(opts.Get("onProgress"), progressVal(p))
			},
		})
		if err != nil {
			return err
		}
		files := make([]any, 0, len(res.Files))
		for _, f := range res.Files {
			files = append(files, map[string]any{"path": f.Path, "size": float64(f.Size)})
		}
		done(map[string]any{"ok": true, "files": files, "text": res.Text})
		return nil
	}, onDone)
	return id
}

func invoke(fn js.Value, args ...any) {
	if fn.Type() == js.TypeFunction {
		fn.Invoke(args...)
	}
}
