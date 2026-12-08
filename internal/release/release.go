// Package release names an app's release directories and decides which to
// keep, share or rebuild. It never touches the host.
//
// An app's root holds its Git repository, the files every release shares and
// one directory per release:
//
//	/srv/apps/NAME/.git         the repository; no files are checked out
//	/srv/apps/NAME/.env         shared by every release, like storage/
//	/srv/apps/NAME/releases/ID  one built release
//	/srv/apps/NAME/current      link to the release that serves
package release

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// Directory holds the releases under an app's root.
	Directory = "releases"
	// Current is the link at an app's root to the release that serves.
	Current = "current"
	// Keep is how many releases an app keeps, the serving one included.
	Keep = 3
)

var idPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{12}$`)

// NewID names a release built from commit at now. IDs sort by build time.
func NewID(now time.Time, commit string) (string, error) {
	if !regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`).MatchString(commit) {
		return "", fmt.Errorf("invalid Git commit identifier")
	}
	return now.UTC().Format("20060102T150405Z") + "-" + commit[:12], nil
}

// ValidID reports whether id names a release.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Target is what the current link holds for release id: a path relative to
// the app's root, so the link stays valid when the root is restored elsewhere.
func Target(id string) string { return Directory + "/" + id }

// ID returns the release a current link's target names.
func ID(target string) (string, bool) {
	id, ok := strings.CutPrefix(target, Directory+"/")
	return id, ok && ValidID(id)
}

// Shared lists the paths at an app's root that each release links to instead
// of holding its own copy: secrets, private package credentials and data the
// app writes while it runs. Each is shared only when it exists at the root;
// package credentials are copied into each release instead of linked.
func Shared(laravel bool) []string {
	names := []string{".env", "auth.json", ".npmrc", "logs", ".data"}
	if laravel {
		names = append(names, "storage")
	}
	return names
}

// rebuilt lists ignored paths that every release's install and build produce
// again, so an old checkout's copies need not be carried into a release.
// Octane writes an empty .rr.yaml when it starts without one.
var rebuilt = []string{"vendor", "node_modules", "public/build", "public/hot", "public/storage", "bootstrap/cache", ".output", ".nuxt", ".nitro", ".cache", ".rr.yaml"}

// KeptPaths lists the paths Kept covers, each with everything under it.
func KeptPaths(laravel bool) []string {
	return append(append(slices.Clone(rebuilt), Shared(laravel)...), Directory, Current)
}

// Kept reports whether an ignored path in an app's checkout stays available
// once the app serves from releases: a shared path stays at the root, a
// rebuilt one is produced again, and the releases themselves are abr's.
// Paths are relative to the root; directories may end in a slash.
func Kept(path string, laravel bool) bool {
	path = strings.TrimSuffix(path, "/")
	for _, name := range KeptPaths(laravel) {
		if path == name || strings.HasPrefix(path, name+"/") {
			return true
		}
	}
	return false
}

// Prune returns the releases to delete so that at most keep remain: the
// newest ones and always the serving one.
func Prune(ids []string, live string, keep int) []string {
	ordered := slices.Clone(ids)
	slices.Sort(ordered)
	slices.Reverse(ordered)
	var remove []string
	kept := 0
	for _, id := range ordered {
		if id == live {
			continue
		}
		if kept < keep-1 {
			kept++
			continue
		}
		remove = append(remove, id)
	}
	return remove
}

// Previous returns the newest release older than live, the one a rollback
// returns to.
func Previous(ids []string, live string) (string, bool) {
	var previous string
	for _, id := range ids {
		if id < live && id > previous {
			previous = id
		}
	}
	return previous, previous != ""
}

// Time returns when release id was built.
func Time(id string) (time.Time, error) {
	if !ValidID(id) {
		return time.Time{}, fmt.Errorf("invalid release %q", id)
	}
	return time.Parse("20060102T150405Z", id[:16])
}
