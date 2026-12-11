package panel

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Entry is one audit record: who did what from where, and the result.
type Entry struct {
	Time   time.Time `json:"time"`
	User   string    `json:"user,omitempty"`
	IP     string    `json:"ip,omitempty"`
	Action string    `json:"action"`
	Target string    `json:"target,omitempty"`
	Detail string    `json:"detail,omitempty"`
	OK     bool      `json:"ok"`
}

// The audit log rotates at 4 MB, keeping one older file.
const auditLimit = 4 << 20

type auditLog struct {
	mu  sync.Mutex
	dir string
}

func (a *auditLog) path() string { return filepath.Join(a.dir, "audit.jsonl") }

func (a *auditLog) add(e Entry) {
	data, err := json.Marshal(e)
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ensureDir(a.dir); err != nil {
		return
	}
	if info, err := os.Stat(a.path()); err == nil && info.Size() > auditLimit {
		_ = os.Rename(a.path(), a.path()+".1")
	}
	f, err := os.OpenFile(a.path(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(data, '\n'))
}

// recent returns up to n entries, newest first.
func (a *auditLog) recent(n int) []Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	var entries []Entry
	for _, path := range []string{a.path(), a.path() + ".1"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(f, auditLimit*2))
		f.Close()
		lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
		slices.Reverse(lines)
		for _, line := range lines {
			var e Entry
			if json.Unmarshal(line, &e) == nil {
				entries = append(entries, e)
				if len(entries) >= n {
					return entries
				}
			}
		}
	}
	return entries
}
