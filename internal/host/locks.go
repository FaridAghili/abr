package host

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"time"

	"abr/internal/config"
	"abr/internal/storage"
)

// Locks are always taken in this order, so no two abr processes can wait for
// each other: app locks sorted by name, then a build slot, then host.lock.
//
//   - An app's lock covers everything that changes that app. A deployment holds
//     it from start to end.
//   - A build slot covers a deployment's package installs and build, which need
//     the most memory and CPU.
//   - host.lock covers what apps share: accounts, ports, systemd, Caddy and
//     PHP-FPM. Deployments hold it only to prepare and to go live.

// backgroundLockWait bounds waits for work that finishes on its own, such as a
// scheduled backup's capture, and that work's own wait for a long deployment.
// Deployments also queue this long for each one ahead of them.
const backgroundLockWait = 30 * time.Minute

func (h Host) lock() storage.Lock {
	return storage.Lock{
		Holder: storage.Holder{PID: os.Getpid(), Activity: cmp.Or(h.Activity, "an abr command"), Started: time.Now().UTC(), Background: h.background},
		Wait: func(other storage.Holder) time.Duration {
			wait := cmp.Or(h.lockWait, storage.DefaultLockWait)
			if other.Background {
				// Background work finishes on its own; failing would only make
				// the owner retry by hand.
				wait = max(wait, backgroundLockWait)
			}
			return wait
		},
		Waiting: func(other storage.Holder) { h.note("Waiting for %s to finish", other) },
	}
}

// prepareLocks checks the host and its private state directory.
func (h Host) prepareLocks() error {
	if err := h.guard(); err != nil {
		return err
	}
	if err := h.trustedAncestor(h.path(h.Manager.StateDir)); err != nil {
		return err
	}
	if err := os.MkdirAll(h.path(h.Manager.StateDir), 0700); err != nil {
		return err
	}
	return h.trustedDirectory(h.path(h.Manager.StateDir))
}

// locked runs fn holding host.lock.
func (h Host) locked(fn func() error) error {
	if h.DryRun || h.lockHeld {
		if err := h.guard(); err != nil {
			return err
		}
		return fn()
	}
	if err := h.prepareLocks(); err != nil {
		return err
	}
	return storage.WithHolder(filepath.Join(h.Manager.StateDir, "host.lock"), h.lock(), fn)
}

func (h Host) lockPath(name string) (string, error) {
	path := h.path(filepath.Join(h.Manager.StateDir, "locks", name+".lock"))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	if err := h.trustedDirectory(filepath.Dir(path)); err != nil {
		return "", err
	}
	if err := h.trustedFile(path); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return path, nil
}

// withApps runs fn holding the locks of registered apps, without host.lock.
func (h Host) withApps(names []string, fn func() error) error {
	if h.DryRun || h.lockHeld || len(names) == 0 {
		return fn()
	}
	if err := h.prepareLocks(); err != nil {
		return err
	}
	c, err := config.Load(h.Manager.ConfigPath)
	if err != nil {
		return err
	}
	// Names become file names, so only registered ones are accepted.
	for _, name := range names {
		if !slices.ContainsFunc(c.Apps, func(a config.App) bool { return a.Name == name }) {
			return fmt.Errorf("unknown application %q", name)
		}
	}
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	var next func(int) error
	next = func(i int) error {
		if i == len(names) {
			return fn()
		}
		path, err := h.lockPath("app-" + names[i])
		if err != nil {
			return err
		}
		return storage.WithHolder(path, h.lock(), func() error { return next(i + 1) })
	}
	return next(0)
}

// lockedApp runs fn holding one app's lock and host.lock.
func (h Host) lockedApp(name string, fn func() error) error {
	return h.withApps([]string{name}, func() error { return h.locked(fn) })
}

// lockedServer runs fn while no app is deployed or changed: it replaces what
// builds use, such as PHP, Node or shared credentials, or captures every app.
// It waits for running deployments, and new ones wait for it.
func (h Host) lockedServer(fn func() error) error {
	if h.DryRun || h.lockHeld {
		return h.locked(fn)
	}
	h.lockWait = max(h.lockWait, backgroundLockWait)
	appNames := func() ([]string, error) {
		c, err := config.Load(h.Manager.ConfigPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		var names []string
		for _, a := range c.Apps {
			names = append(names, a.Name)
		}
		return names, err
	}
	for {
		names, err := appNames()
		if err != nil {
			return err
		}
		changed := false
		err = h.withApps(names, func() error {
			return h.locked(func() error {
				now, err := appNames()
				if err != nil {
					return err
				}
				for _, name := range now {
					if !slices.Contains(names, name) {
						changed = true // Registered meanwhile; take its lock too.
						return nil
					}
				}
				return fn()
			})
		})
		if err != nil || !changed {
			return err
		}
	}
}

// changing reports whether an abr process holds the app's lock, such as a
// deployment whose new release is not complete yet.
func (h Host) changing(name string) bool {
	if h.DryRun || h.lockHeld {
		return false
	}
	path, err := h.lockPath("app-" + name)
	return err == nil && storage.WithLockWait(path, 0, func() error { return nil }) != nil
}

// buildSlots is how many deployments build at once. Frontend builds can take
// more than 1 GB of memory each, so a small server builds one at a time.
func (h Host) buildSlots() int {
	memory, err := h.totalMemory()
	if err != nil || memory < 7<<29 || runtime.NumCPU() < 2 { // 3.5 GiB; a 4 GB VPS reports a little less than 4.
		return 1
	}
	return 2
}

func (h Host) withBuildSlot(fn func() error) error {
	if h.DryRun || h.lockHeld {
		return fn()
	}
	var paths []string
	for i := range h.buildSlots() {
		path, err := h.lockPath("build-" + strconv.Itoa(i+1))
		if err != nil {
			return err
		}
		paths = append(paths, path)
	}
	return storage.WithAnyHolder(paths, h.lock(), fn)
}

// withSharedAccess serializes setfacl on paths all app users share: it reads
// and rewrites the whole list, so two at once could drop an app's entry.
func (h Host) withSharedAccess(fn func() error) error {
	if h.DryRun {
		return fn()
	}
	path, err := h.lockPath("access")
	if err != nil {
		return err
	}
	return storage.WithLock(path, fn)
}
