package fsend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/wire"
)

const (
	// senderResumePrefix is shared with web/fsend.js' pendingSends().
	senderResumePrefix = "fsend.resume.sender."
	senderResumeTTL    = 24 * time.Hour
)

// SenderFile describes one source file recorded in an interrupted send.
type SenderFile struct {
	Path    string `json:"path"`
	Size    uint64 `json:"size"`
	ModTime int64  `json:"modTime"`
}

// SenderRecord is durable state for a browser/Go sender that dropped after
// pairing so it can resume with the same code and resume key.
type SenderRecord struct {
	Code       string       `json:"code"`
	Server     string       `json:"server"`
	Rendezvous string       `json:"rendezvous"`
	Secret     string       `json:"secret"`
	Saved      int64        `json:"saved"` // Unix seconds
	Files      []SenderFile `json:"files"`
}

func senderStorageKey(serverKey, code string) string {
	sum := sha256.Sum256([]byte("fsend-sender-resume-v1|" + serverKey + "|" + code))
	return senderResumePrefix + hex.EncodeToString(sum[:16])
}

func senderFiles(sources []transfer.Source) []SenderFile {
	out := make([]SenderFile, 0)
	for _, src := range sources {
		if src.Entry.Type != wire.EntryFile {
			continue
		}
		out = append(out, SenderFile{
			Path:    src.Entry.RelativePath,
			Size:    src.Entry.Size,
			ModTime: src.Entry.ModTimeSec,
		})
	}
	return out
}

func senderStateLoad(serverKey, code string) (SenderRecord, bool) {
	raw, ok := senderRawLoad(senderStorageKey(serverKey, code))
	if !ok {
		return SenderRecord{}, false
	}
	var rec SenderRecord
	if json.Unmarshal([]byte(raw), &rec) != nil || rec.Rendezvous == "" || rec.Secret == "" {
		return SenderRecord{}, false
	}
	if time.Since(time.Unix(rec.Saved, 0)) > senderResumeTTL {
		senderRawForget(senderStorageKey(serverKey, code))
		return SenderRecord{}, false
	}
	return rec, true
}

func senderStateSave(serverKey, serverRaw, code string, key resume.Key, sources []transfer.Source) {
	b, err := json.Marshal(SenderRecord{ //nolint:gosec // G117: the PAKE resume key must persist for reload resume.
		Code:       code,
		Server:     serverRaw,
		Rendezvous: key.Rendezvous,
		Secret:     key.Secret,
		Saved:      time.Now().Unix(),
		Files:      senderFiles(sources),
	})
	if err != nil {
		return
	}
	senderRawSave(senderStorageKey(serverKey, code), string(b))
}

func senderStateForget(serverKey, code string) {
	senderRawForget(senderStorageKey(serverKey, code))
}
