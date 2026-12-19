package storage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLockAcrossProcesses(t *testing.T) {
	if dir := os.Getenv("ABR_LOCK_TEST_DIR"); dir != "" {
		for i := 0; i < 3; i++ {
			err := WithLock(filepath.Join(dir, "counter.lock"), func() error {
				data, err := os.ReadFile(filepath.Join(dir, "counter"))
				if err != nil {
					return err
				}
				n, err := strconv.Atoi(string(data))
				if err != nil {
					return err
				}
				time.Sleep(10 * time.Millisecond) // Deliberately widen the lost-update window.
				return AtomicWrite(filepath.Join(dir, "counter"), []byte(strconv.Itoa(n+1)))
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "counter"), []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	results := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockAcrossProcesses$")
			cmd.Env = append(os.Environ(), "ABR_LOCK_TEST_DIR="+dir)
			output, err := cmd.CombinedOutput()
			if err != nil {
				results <- fmt.Errorf("subprocess: %w: %s", err, output)
			}
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		t.Error(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "counter"))
	if err != nil || string(data) != "18" {
		t.Fatalf("lost update: %s (%v)", data, err)
	}
}

func TestAtomicWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state")
	if err := AtomicWrite(path, []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWrite(path, []byte("replacement")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "replacement" {
		t.Fatalf("%s %v", data, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("permissions: %v", info.Mode())
	}
	// Rename onto a directory must fail and clean up the temporary file.
	dir := filepath.Dir(path)
	if err := AtomicWrite(dir, []byte("cannot replace directory")); err == nil {
		t.Fatal("expected rename failure")
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(dir), ".abr-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temp files left: %v %v", matches, err)
	}
}

func TestLockWaitIsConfigurable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wait.lock")
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		_ = WithLock(path, func() error { close(held); <-release; return nil })
	}()
	<-held
	started := time.Now()
	err := WithLockWait(path, 200*time.Millisecond, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "200ms") || time.Since(started) > 5*time.Second {
		t.Fatalf("short wait did not time out as configured: %v", err)
	}
	go func() { time.Sleep(100 * time.Millisecond); close(release) }()
	if err := WithLockWait(path, 5*time.Second, func() error { return nil }); err != nil {
		t.Fatalf("longer wait did not acquire the lock: %v", err)
	}
}

func TestLockNamesItsHolderAndWaitsLongerForBackgroundWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.lock")
	started := time.Date(2026, 12, 4, 3, 0, 12, 0, time.UTC)
	backupHolder := Holder{PID: 4242, Activity: "scheduled backup of shop", Started: started, Background: true}
	release := make(chan struct{})
	held := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- WithHolder(path, Lock{Holder: backupHolder}, func() error { close(held); <-release; return nil })
	}()
	<-held
	short := func(h Holder) time.Duration {
		if h.Background {
			return 5 * time.Second
		}
		return 100 * time.Millisecond
	}
	var seen []Holder
	go func() { time.Sleep(300 * time.Millisecond); close(release) }()
	err := WithHolder(path, Lock{Holder: Holder{PID: 1, Activity: "abr deploy shop", Started: started}, Wait: short, Waiting: func(h Holder) { seen = append(seen, h) }}, func() error { return nil })
	if err != nil {
		t.Fatalf("did not wait for background work: %v", err)
	}
	if len(seen) != 1 || seen[0] != backupHolder {
		t.Fatalf("waiting callback: %+v", seen)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Released locks leave no record behind.
	if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
		t.Fatalf("record outlived its holder: %q %v", data, err)
	}

	// An interactive holder gets the short wait, and the error names it.
	release = make(chan struct{})
	held = make(chan struct{})
	go func() {
		_ = WithHolder(path, Lock{Holder: Holder{PID: 7, Activity: "abr deploy --group crm", Started: started}}, func() error { close(held); <-release; return nil })
	}()
	<-held
	defer close(release)
	err = WithHolder(path, Lock{Wait: short}, func() error { return nil })
	want := "timed out after 100ms waiting for abr deploy --group crm (pid 7, started 2026-12-04 03:00:12 UTC)"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error does not name the holder: %v", err)
	}
}

func TestLockWithoutRecordedHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.lock")
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		_ = WithLock(path, func() error { close(held); <-release; return nil })
	}()
	<-held
	defer close(release)
	err := WithLockWait(path, 50*time.Millisecond, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "waiting for another abr process") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAnyHolderAllowsOneProcessPerLock(t *testing.T) {
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "1.lock"), filepath.Join(dir, "2.lock")}
	release := make(chan struct{})
	held := make(chan struct{}, 2)
	done := make(chan error, 2)
	for i := range 2 {
		go func() {
			done <- WithAnyHolder(paths, Lock{Holder: Holder{PID: i + 1, Activity: "build"}}, func() error { held <- struct{}{}; <-release; return nil })
		}()
	}
	<-held
	<-held // Both run at once.
	short := func(Holder) time.Duration { return 50 * time.Millisecond }
	if err := WithAnyHolder(paths, Lock{Wait: short}, func() error { return nil }); err == nil || !strings.Contains(err.Error(), "waiting for build") {
		t.Fatalf("a third holder did not wait: %v", err)
	}
	close(release)
	if err := WithAnyHolder(paths, Lock{}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
