// Package storage provides local file locking and atomic replacement on macOS and Linux.
package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// WithLock locks a separate, permanent file: locking a replaced data file is unsafe.
// All writers must use the same path. The lock is released on process exit too.
func WithLock(path string, fn func() error) error {
	return WithLockWait(path, DefaultLockWait, fn)
}

// DefaultLockWait is how long interactive commands wait for another abr process.
const DefaultLockWait = 10 * time.Second

// WithLockWait waits up to wait for the lock; background jobs such as
// scheduled backups can wait out a long deployment instead of failing.
func WithLockWait(path string, wait time.Duration, fn func() error) error {
	return WithHolder(path, Lock{Wait: func(Holder) time.Duration { return wait }}, fn)
}

// Holder describes a lock's owner to the processes waiting for it. The lock
// file records it while held, so it must never contain secrets.
type Holder struct {
	PID      int       `json:"pid"`
	Activity string    `json:"activity"`
	Started  time.Time `json:"started"`
	// Background work, such as a scheduled backup, finishes on its own; waiters
	// may wait longer for it than for an interactive command.
	Background bool `json:"background,omitempty"`
}

func (h Holder) String() string {
	if h.Activity == "" || h.PID <= 0 {
		return "another abr process"
	}
	return fmt.Sprintf("%s (pid %d, started %s)", h.Activity, h.PID, h.Started.UTC().Format("2006-01-02 15:04:05 UTC"))
}

// Lock configures WithHolder.
type Lock struct {
	// Recorded in the lock file while held; an empty Activity records nothing.
	Holder Holder
	// Wait returns how long to wait for the current holder, measured from when
	// it was first seen; nil means DefaultLockWait.
	Wait func(Holder) time.Duration
	// Waiting, if set, is called once for each identified holder that blocks.
	Waiting func(Holder)
}

// WithHolder is WithLockWait that tells waiting processes who holds the lock
// and lets the wait depend on that holder.
func WithHolder(path string, l Lock, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open lock %s: %w", path, err)
	}
	defer f.Close()
	if err := acquire(f, l); err != nil {
		return fmt.Errorf("lock %s: %w", path, err)
	}
	defer unlock(f)
	if l.Holder.Activity != "" {
		data, err := json.Marshal(l.Holder)
		if err != nil {
			return err
		}
		// Clear the record before unlocking so it never outlives the holder.
		defer f.Truncate(0)
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.WriteAt(data, 0); err != nil {
			return err
		}
	}
	return fn()
}

func acquire(f *os.File, l Lock) error {
	wait := l.Wait
	if wait == nil {
		wait = func(Holder) time.Duration { return DefaultLockWait }
	}
	var current Holder
	since := time.Now()
	for {
		locked, err := tryLock(f)
		if err != nil || locked {
			return err
		}
		// The record is briefly empty while a new holder writes it.
		if holder, ok := readHolder(f); ok && holder != current {
			current, since = holder, time.Now()
			if l.Waiting != nil {
				l.Waiting(holder)
			}
		}
		if limit := wait(current); time.Since(since) > limit {
			return fmt.Errorf("timed out after %s waiting for %s", limit, current)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func readHolder(f *os.File) (Holder, bool) {
	data := make([]byte, 4096)
	n, err := f.ReadAt(data, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return Holder{}, false
	}
	var h Holder
	if n == 0 || json.Unmarshal(data[:n], &h) != nil || h.Activity == "" || h.PID <= 0 {
		return Holder{}, false
	}
	return h, true
}

// AtomicWrite never truncates the old file. Temp files stay on the same filesystem.
func AtomicWrite(path string, data []byte) error {
	return AtomicWriteMode(path, data, 0600)
}

// AtomicWriteMode sets permissions before exposing the replacement file.
func AtomicWriteMode(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".abr-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
