package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/polius/fsend/internal/atomicfile"
	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/resume"
)

// resumeTTL bounds how long a receiver keeps a resume key on disk. A
// sender waits at most an hour per round; a day covers any realistic
// rerun and keeps stale keys from piling up.
const resumeTTL = 24 * time.Hour

// resumeRecordVersion discards old (pre-v5) resume records.
const resumeRecordVersion = 3

type resumeRecord struct {
	Version    int       `json:"version"`
	Rendezvous string    `json:"rendezvous"`
	Secret     string    `json:"secret"`
	Saved      time.Time `json:"saved"`
}

// resumePath names the receiver's resume key for c. The file name is a
// hash of the code; once a key exists the code alone no longer pairs, so
// the name reveals nothing useful.
func resumePath(c string) (string, error) {
	dir, err := config.Dir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte("fsend-resume-file-v1/" + c))
	return filepath.Join(dir, "resume", hex.EncodeToString(sum[:16])), nil
}

// saveResumeKey records k so a rerun `fsend <code>` on this device can
// resume after the process dies. Best effort: without it only in-process
// retries can resume.
func saveResumeKey(c string, k resume.Key) {
	p, err := resumePath(c)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	pruneResumeDir(p)
	// G117: storing the secret is the point; the file is 0600 in a 0700 dir.
	b, err := json.Marshal(resumeRecord{ //nolint:gosec // G117: storing the resume secret is the point; file is 0600 in a 0700 dir
		Version:    resumeRecordVersion,
		Rendezvous: k.Rendezvous,
		Secret:     k.Secret,
		Saved:      time.Now(),
	})
	if err != nil {
		return
	}
	_ = atomicfile.Write(p, b, 0o600)
}

// resumeFileName reports whether name is one of resumePath's 32-hex names.
// Anything else (dot-prefixed atomicfile temp files, stray files) is left
// alone: a concurrent save must not have its in-progress tempfile pruned.
func resumeFileName(name string) bool {
	if len(name) != 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// pruneResumeDir removes old-format or expired records for other codes so
// pre-v5 secrets do not linger once any new record is read or written.
func pruneResumeDir(keep string) {
	dir := filepath.Dir(keep)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !resumeFileName(name) {
			continue
		}
		p := filepath.Join(dir, name)
		if p == keep {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var r resumeRecord
		if json.Unmarshal(b, &r) != nil || r.Version != resumeRecordVersion ||
			len(r.Rendezvous) != 16 || len(r.Secret) != 64 || time.Since(r.Saved) > resumeTTL {
			_ = os.Remove(p)
		}
	}
}

// loadResumeKey returns the saved v3 key for c, if a fresh one exists.
func loadResumeKey(c string) (resume.Key, bool) {
	p, err := resumePath(c)
	if err != nil {
		return resume.Key{}, false
	}
	pruneResumeDir(p)
	b, err := os.ReadFile(p)
	if err != nil {
		return resume.Key{}, false
	}
	var r resumeRecord
	if json.Unmarshal(b, &r) != nil || r.Version != resumeRecordVersion ||
		len(r.Rendezvous) != 16 || len(r.Secret) != 64 || time.Since(r.Saved) > resumeTTL {
		_ = os.Remove(p)
		return resume.Key{}, false
	}
	k := resume.Key{Rendezvous: r.Rendezvous, Secret: r.Secret}
	if k.SecretBytes() == nil {
		_ = os.Remove(p)
		return resume.Key{}, false
	}
	return k, true
}

// forgetResumeKey drops c's saved key once the transfer is done.
func forgetResumeKey(c string) {
	if p, err := resumePath(c); err == nil {
		_ = os.Remove(p)
	}
}
