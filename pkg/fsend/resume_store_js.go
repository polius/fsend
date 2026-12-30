//go:build js && wasm

package fsend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"syscall/js"
	"time"

	"github.com/polius/fsend/internal/resume"
)

type storedResume struct {
	R string `json:"r"`
	S string `json:"s"`
	T int64  `json:"t"`
}

func resumeStorageKey(serverKey, code string) string {
	sum := sha256.Sum256([]byte("fsend-resume-v1|" + serverKey + "|" + code))
	return "fsend.resume." + hex.EncodeToString(sum[:16])
}

// storageCall uses the host's __fsendStorage bridge when present (the
// worker engine forwards persistence to the main thread's localStorage,
// because Web Workers have no localStorage). Main-thread builds fall back
// to localStorage directly.
func storageCall(method string, args ...any) (v js.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = jsError(js.ValueOf(r))
		}
	}()
	if bridge := js.Global().Get("__fsendStorage"); bridge.Type() == js.TypeObject {
		if fn := bridge.Get(method); fn.Type() == js.TypeFunction {
			return callAwait(bridge, method, args...)
		}
	}
	storage := js.Global().Get("localStorage")
	if storage.Type() != js.TypeObject {
		return js.Undefined(), errors.New("localStorage unavailable")
	}
	return jsCall(storage, method, args...)
}

func resumeLoad(serverKey, code string) (resume.Key, bool) {
	key := resumeStorageKey(serverKey, code)
	v, err := storageCall("load", key)
	if err != nil || v.Type() != js.TypeString {
		return resume.Key{}, false
	}
	var rec storedResume
	if json.Unmarshal([]byte(v.String()), &rec) != nil || rec.R == "" || rec.S == "" {
		return resume.Key{}, false
	}
	if time.Since(time.Unix(rec.T, 0)) > 24*time.Hour {
		_, _ = storageCall("forget", key)
		return resume.Key{}, false
	}
	return resume.Key{Rendezvous: rec.R, Secret: rec.S}, true
}

func resumeSave(serverKey, code string, key resume.Key) {
	b, err := json.Marshal(storedResume{R: key.Rendezvous, S: key.Secret, T: time.Now().Unix()})
	if err != nil {
		return
	}
	_, _ = storageCall("save", resumeStorageKey(serverKey, code), string(b))
}

func resumeForget(serverKey, code string) {
	_, _ = storageCall("forget", resumeStorageKey(serverKey, code))
}

func senderRawLoad(key string) (string, bool) {
	v, err := storageCall("load", key)
	if err != nil || v.Type() != js.TypeString {
		return "", false
	}
	return v.String(), true
}

func senderRawSave(key, value string) {
	_, _ = storageCall("save", key, value)
}

func senderRawForget(key string) {
	_, _ = storageCall("forget", key)
}
