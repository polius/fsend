//go:build !js

package fsend

import (
	"sync"
	"time"

	"github.com/polius/fsend/internal/resume"
)

type memResumeEntry struct {
	key   resume.Key
	saved time.Time
}

var (
	resumeMu  sync.Mutex
	resumeMem = make(map[string]memResumeEntry)
	senderMem = make(map[string]string)
)

func resumeLoad(serverKey, code string) (resume.Key, bool) {
	resumeMu.Lock()
	defer resumeMu.Unlock()
	e, ok := resumeMem[serverKey+"|"+code]
	if !ok || time.Since(e.saved) > 24*time.Hour {
		delete(resumeMem, serverKey+"|"+code)
		return resume.Key{}, false
	}
	return e.key, true
}

func resumeSave(serverKey, code string, key resume.Key) {
	resumeMu.Lock()
	resumeMem[serverKey+"|"+code] = memResumeEntry{key: key, saved: time.Now()}
	resumeMu.Unlock()
}

func resumeForget(serverKey, code string) {
	resumeMu.Lock()
	delete(resumeMem, serverKey+"|"+code)
	resumeMu.Unlock()
}

func senderRawLoad(key string) (string, bool) {
	resumeMu.Lock()
	defer resumeMu.Unlock()
	v, ok := senderMem[key]
	return v, ok
}

func senderRawSave(key, value string) {
	resumeMu.Lock()
	senderMem[key] = value
	resumeMu.Unlock()
}

func senderRawForget(key string) {
	resumeMu.Lock()
	delete(senderMem, key)
	resumeMu.Unlock()
}
