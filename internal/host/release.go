package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"abr/internal/config"
	"abr/internal/fastcgi"
	"abr/internal/ports"
	"abr/internal/release"
	"abr/internal/services"
	"abr/internal/table"
)

// liveRelease returns the release the app's current link points to, or ""
// while the app still serves the checkout at its root, as a fresh clone, a
// restored backup or an app deployed before releases existed does.
func (h Host) liveRelease(a config.App) (string, error) {
	link := h.path(filepath.Join(a.Directory, release.Current))
	info, err := os.Lstat(link)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return "", fmt.Errorf("%s must be the link to the serving release", filepath.Join(a.Directory, release.Current))
	}
	target, err := os.Readlink(link)
	if err != nil {
		return "", err
	}
	id, ok := release.ID(target)
	if !ok {
		return "", fmt.Errorf("%s points outside %s", filepath.Join(a.Directory, release.Current), release.Directory)
	}
	for _, dir := range []string{filepath.Join(a.Directory, release.Directory), h.releaseDir(a, id)} {
		info, err := os.Lstat(h.path(dir))
		if err != nil {
			return "", fmt.Errorf("serving release: %w", err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("release directory must be a directory without links: %s", dir)
		}
	}
	return id, nil
}

func (h Host) releaseDir(a config.App, id string) string {
	return filepath.Join(a.Directory, release.Directory, id)
}

// code returns the directory with the app's served code: its serving release,
// or its checkout before the first release.
func (h Host) code(a config.App) (string, error) {
	id, err := h.liveRelease(a)
	if err != nil || id == "" {
		return a.Directory, err
	}
	return h.releaseDir(a, id), nil
}

// inCode returns a copy of a whose commands run in its served code.
func (h Host) inCode(a config.App) (config.App, error) {
	directory, err := h.code(a)
	a.Directory = directory
	return a, err
}

func (h Host) render(a config.App, r ports.Registry) (services.Plan, error) {
	id, err := h.liveRelease(a)
	if err != nil {
		return services.Plan{}, err
	}
	return services.Render(a, r, h.TemplatesDir, h.Manager.StateDir, id != "")
}

// releases lists the app's release directories, oldest first.
func (h Host) releases(a config.App) ([]string, error) {
	entries, err := os.ReadDir(h.path(filepath.Join(a.Directory, release.Directory)))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		if release.ValidID(entry.Name()) && entry.IsDir() {
			ids = append(ids, entry.Name())
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// completeReleases leaves out a release that a running deployment may still be
// building: one newer than the serving release.
func (h Host) completeReleases(a config.App, ids []string, live string) []string {
	if !h.changing(a.Name) {
		return ids
	}
	return slices.DeleteFunc(ids, func(id string) bool { return id > live })
}

// switchRelease points current at release id in one step: requests start on
// one release or the other, never on a mix. With id empty, the app serves
// its checkout again.
func (h Host) switchRelease(a config.App, id string) error {
	link := filepath.Join(a.Directory, release.Current)
	if h.DryRun {
		h.say("Would point %s at %s", link, release.Target(id))
		return nil
	}
	if id == "" {
		if err := os.Remove(h.path(link)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	temporary := h.path(filepath.Join(a.Directory, ".abr-current"))
	if err := os.Remove(temporary); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Symlink(release.Target(id), temporary); err != nil {
		return err
	}
	// rename replaces the old link atomically and never follows it.
	if err := os.Rename(temporary, h.path(link)); err != nil {
		return errors.Join(err, os.Remove(temporary))
	}
	return nil
}

// releaseBuild is one release under construction.
type releaseBuild struct {
	id, dir    string
	from       string // Code the release reuses dependencies from.
	movedNode  bool   // node_modules was moved from the serving code.
	repository config.App
}

// newRelease checks out commit into a new release directory, links the
// files every release shares and reuses the serving code's dependencies, so
// installs only change what the new lock files change.
func (h Host) newRelease(a config.App, env map[string]string, commit, from string) (*releaseBuild, error) {
	id, err := release.NewID(time.Now(), commit)
	if h.DryRun {
		id = "ID"
	} else if err != nil {
		return nil, err
	}
	b := &releaseBuild{id: id, dir: h.releaseDir(a, id), from: from, repository: a}
	relative := filepath.Join(release.Directory, id)
	if _, err := h.asUser(a, env, true, "mkdir", "-p", "--", release.Directory); err != nil {
		return nil, err
	}
	// The app's own hooks would run as the app, but a release must hold
	// exactly the commit.
	if _, err := h.asUser(a, env, true, "git", "-c", "core.hooksPath=/dev/null", "worktree", "add", "--detach", relative, commit); err != nil {
		return nil, fmt.Errorf("check out release %s: %w", id, err)
	}
	if err := h.linkShared(a, env, relative); err != nil {
		return b, err
	}
	if err := h.reuseDependencies(a, env, b); err != nil {
		return b, err
	}
	return b, nil
}

// linkShared replaces a release's copies of the shared paths with links to
// the app root's, so secrets, uploads and logs outlive every release.
// Package credentials are copies instead; see below.
func (h Host) linkShared(a config.App, env map[string]string, relative string) error {
	for _, name := range release.Shared(a.Type == "laravel") {
		if !h.DryRun {
			info, err := os.Lstat(h.path(filepath.Join(a.Directory, name)))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%s must not be a link", filepath.Join(a.Directory, name))
			}
			_, err = os.Lstat(h.path(filepath.Join(a.Directory, relative, name)))
			// A committed copy of a credentials file or log directory stays;
			// .env and Laravel's storage always come from the root.
			if err == nil && name != ".env" && name != "storage" {
				continue
			}
			if err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		target := filepath.Join(relative, name)
		if _, err := h.asUser(a, nil, true, "rm", "-rf", "--", target); err != nil {
			return err
		}
		// Package credentials are copied: abr reads them as install inputs and
		// never follows a link in app-owned code. A change applies to the next release.
		if name == "auth.json" || name == ".npmrc" {
			if _, err := h.asUser(a, nil, true, "cp", "-p", "--", name, target); err != nil {
				return err
			}
			continue
		}
		if _, err := h.asUser(a, nil, true, "ln", "-s", "--", filepath.Join("..", "..", name), target); err != nil {
			return err
		}
	}
	return nil
}

// reuseDependencies starts the release from the serving code's packages.
// vendor is copied, since the serving code still runs it. node_modules is
// only needed to build, so it moves, unless Inertia's SSR server needs it.
func (h Host) reuseDependencies(a config.App, env map[string]string, b *releaseBuild) error {
	for _, name := range []string{"vendor", "node_modules"} {
		source := filepath.Join(b.from, name)
		if !h.DryRun {
			info, err := os.Lstat(h.path(source))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("%s must be a directory", source)
			}
			if _, err := os.Lstat(h.path(filepath.Join(b.dir, name))); err == nil {
				continue // Committed to the repository.
			}
		}
		if name == "node_modules" && !a.InertiaSSR.Enabled {
			if _, err := h.asUser(a, env, true, "mv", "-T", "--", source, filepath.Join(b.dir, name)); err != nil {
				return err
			}
			b.movedNode = true
			continue
		}
		if _, err := h.asUser(a, env, true, "cp", "-a", "--", source, filepath.Join(b.dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// discardRelease deletes a release that never served or no longer does,
// returning the node_modules it took from the serving code first.
func (h Host) discardRelease(a config.App, b *releaseBuild) error {
	if b == nil {
		return nil
	}
	var errs []error
	if b.movedNode {
		source := filepath.Join(b.from, "node_modules")
		if _, err := os.Lstat(h.path(source)); os.IsNotExist(err) {
			if _, err := h.asUser(a, nil, true, "mv", "-T", "--", filepath.Join(b.dir, "node_modules"), source); err != nil {
				errs = append(errs, err)
			}
		}
	}
	errs = append(errs, h.removeRelease(a, b.id))
	return errors.Join(errs...)
}

func (h Host) removeRelease(a config.App, id string) error {
	if !release.ValidID(id) && !h.DryRun {
		return fmt.Errorf("invalid release %q", id)
	}
	if _, err := h.asUser(a, nil, true, "rm", "-rf", "--", filepath.Join(release.Directory, id)); err != nil {
		return err
	}
	_, err := h.asUser(a, nil, true, "git", "worktree", "prune")
	return err
}

// pruneReleases deletes releases beyond release.Keep, never the serving one.
func (h Host) pruneReleases(a config.App, live string) error {
	ids, err := h.releases(a)
	if err != nil {
		return err
	}
	for _, id := range release.Prune(ids, live, release.Keep) {
		if err := h.removeRelease(a, id); err != nil {
			return err
		}
	}
	return nil
}

// checkoutChanges lists what the checkout at the app root holds besides its
// commit: changed or untracked files, which only a restore may carry into a
// release, and ignored paths, which must stay available after the switch.
func (h Host) checkoutChanges(a config.App, env map[string]string) (changed, ignored []string, err error) {
	return h.workingChanges(a, env, true)
}

// workingChanges runs git status in a.Directory. Paths a release keeps or
// rebuilds are left out: vendor/, node_modules/ and uploads hold too many files
// to list. An ignored directory is listed once, not file by file.
func (h Host) workingChanges(a config.App, env map[string]string, withIgnored bool) (changed, ignored []string, err error) {
	args := []string{"status", "--porcelain=v1", "-z", "--untracked-files=all"}
	if withIgnored {
		args = append(args, "--ignored=matching")
	}
	args = append(args, "--", ".")
	for _, path := range release.KeptPaths(a.Type == "laravel") {
		args = append(args, ":(exclude,top,literal)"+path)
	}
	out, err := h.asUser(a, env, true, "git", args...)
	if err != nil {
		return nil, nil, err
	}
	entries := strings.Split(string(out), "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 {
			continue
		}
		status, path := entry[:2], entry[3:]
		if status[0] == 'R' || status[0] == 'C' {
			i++ // The source path of a rename or copy follows.
		}
		if path == release.Current || path == ".abr-current" || strings.HasPrefix(path, release.Directory+"/") {
			continue
		}
		if status == "!!" {
			if !release.Kept(path, a.Type == "laravel") {
				ignored = append(ignored, path)
			}
			continue
		}
		changed = append(changed, path)
	}
	return changed, ignored, nil
}

// releaseChanges lists the files in release directory dir that differ from
// its commit. The links to shared paths, which Git sees as changes, are not.
func (h Host) releaseChanges(a config.App, env map[string]string, dir string) ([]string, error) {
	served := a
	served.Directory = dir
	changed, _, err := h.workingChanges(served, env, false)
	if err != nil {
		return nil, err
	}
	var edited []string
	for _, path := range changed {
		// Builds rewrite their outputs even where a repository commits them.
		if !release.Kept(path, a.Type == "laravel") {
			edited = append(edited, path)
		}
	}
	return edited, nil
}

// compiledViews is where a Laravel release compiles its Blade views. Laravel
// names a compiled view by its path inside the app, so releases sharing
// storage/ would overwrite each other's: the building release the serving
// one's, and a rollback would render the newer release's views. Commands set
// VIEW_COMPILED_PATH, which the configuration cache keeps. It is empty for
// commands that do not run in a release.
func compiledViews(a config.App) string {
	parent, id := filepath.Split(filepath.Clean(a.Directory))
	if a.Type != "laravel" || filepath.Base(parent) != release.Directory || !release.ValidID(id) {
		return ""
	}
	return filepath.Join(a.Directory, "bootstrap", "cache", "views")
}

// refreshCachedCode drops the serving release's cached configuration, routes
// and compiled views from OPcache after a command may have rebuilt them. PHP-FPM
// does not re-check files, since release code never changes otherwise.
func (h Host) refreshCachedCode(a config.App) {
	code, err := h.code(a)
	if err != nil || code == a.Directory {
		return
	}
	h.forgetCompiledCode(a, filepath.Join(code, "bootstrap", "cache"), "")
}

// carryChanges copies a restored checkout's working changes into the first
// release, as a restore deployed them before releases existed.
func (h Host) carryChanges(a config.App, env map[string]string, b *releaseBuild, changed []string) error {
	var copied, deleted []string
	for _, path := range changed {
		if _, err := os.Lstat(h.path(filepath.Join(a.Directory, path))); os.IsNotExist(err) {
			deleted = append(deleted, filepath.Join(release.Directory, b.id, path))
		} else if err != nil {
			return err
		} else {
			copied = append(copied, path)
		}
	}
	if len(copied) > 0 {
		args := append(append([]string{"-a", "--parents", "--"}, copied...), filepath.Join(release.Directory, b.id))
		if _, err := h.asUser(a, env, true, "cp", args...); err != nil {
			return err
		}
	}
	if len(deleted) > 0 {
		if _, err := h.asUser(a, env, true, "rm", append([]string{"-f", "--"}, deleted...)...); err != nil {
			return err
		}
	}
	if len(changed) > 0 {
		h.note("  Carried %d restored working changes into the release; commit them, since the next release is built from Git", len(changed))
	}
	return nil
}

// missingFromRelease returns the files under the checkout's ignored paths
// that the built release lacks. Deleting the checkout would lose them.
func (h Host) missingFromRelease(a config.App, b *releaseBuild, ignored []string) ([]string, error) {
	var missing []string
	for _, path := range ignored {
		root := h.path(filepath.Join(a.Directory, path))
		err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(h.path(a.Directory), name)
			if err != nil {
				return err
			}
			if _, err := os.Lstat(h.path(filepath.Join(b.dir, rel))); os.IsNotExist(err) {
				missing = append(missing, rel)
			} else if err != nil {
				return err
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return missing, nil
}

// retireCheckout deletes the checkout at the app root once a release serves.
// The repository, the shared paths and the releases stay; the repository
// becomes bare, with its branch at the released commit.
func (h Host) retireCheckout(a config.App, env map[string]string) error {
	out, err := h.asUser(a, env, true, "git", "ls-tree", "-z", "--name-only", "HEAD")
	if err != nil {
		return err
	}
	tracked := strings.Split(string(out), "\x00")
	keep := map[string]bool{".git": true, release.Directory: true, release.Current: true, ".env": true}
	for _, name := range release.Shared(a.Type == "laravel") {
		// Laravel's storage is committed as empty directories but holds data.
		if name == "storage" || !slices.Contains(tracked, name) {
			keep[name] = true
		}
	}
	var remove []string
	if !h.DryRun {
		entries, err := os.ReadDir(h.path(a.Directory))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !keep[entry.Name()] {
				remove = append(remove, entry.Name())
			}
		}
	}
	if len(remove) > 0 {
		if _, err := h.asUser(a, env, true, "rm", append([]string{"-rf", "--"}, remove...)...); err != nil {
			return fmt.Errorf("delete the old checkout: %w", err)
		}
	}
	_, err = h.asUser(a, env, true, "git", "config", "core.bare", "true")
	return err
}

// bare reports whether the app's repository no longer has a checkout.
func (h Host) bare(a config.App, env map[string]string) bool {
	out, err := h.asUser(a, env, true, "git", "config", "--get", "core.bare")
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// releaseAccess lets Caddy reach a release's public files, as permissions
// does for a checkout.
func (h Host) releaseAccess(a config.App, dir string) error {
	if _, err := h.asUser(a, nil, false, "setfacl", "-m", "u:caddy:--x", "--", filepath.Join(a.Directory, release.Directory), dir); err != nil {
		return err
	}
	public := []string{filepath.Join(dir, "public")}
	if a.Type == "nuxt" {
		if _, err := h.asUser(a, nil, false, "setfacl", "-m", "u:caddy:--x", "--", filepath.Join(dir, ".output")); err != nil {
			return err
		}
		public = []string{filepath.Join(dir, ".output/public")}
	}
	for _, path := range public {
		if !h.DryRun {
			if _, err := os.Lstat(h.path(path)); os.IsNotExist(err) {
				continue
			}
		}
		if _, err := h.asUser(a, nil, false, "setfacl", "-R", "-P", "-m", "u:caddy:rX", "--", path); err != nil {
			return err
		}
		// Files the app writes there later, such as a sitemap, inherit access.
		if _, err := h.asUser(a, nil, false, "find", "-P", path, "-type", "d", "-exec", "setfacl", "-m", "d:u:caddy:rx", "--", "{}", "+"); err != nil {
			return err
		}
	}
	return nil
}

// opcacheScript drops a release's compiled files from PHP-FPM's shared
// OPcache. Their memory is then reused when OPcache next fills, as for a
// file changed in place; otherwise each release would keep its own copy.
const opcacheScript = `<?php
// Managed by abr: run through an app's own PHP-FPM pool after a release.
$forget = rtrim((string) ($_SERVER['ABR_FORGET'] ?? ''), '/') . '/';
$keep = rtrim((string) ($_SERVER['ABR_KEEP'] ?? ''), '/');
$status = function_exists('opcache_get_status') ? opcache_get_status(true) : false;
$count = 0;
if ($forget !== '/' && is_array($status)) {
    foreach (array_keys($status['scripts'] ?? []) as $file) {
        if (str_starts_with($file, $forget) && ($keep === '' || !str_starts_with($file, $keep . '/'))) {
            opcache_invalidate($file, true);
            $count++;
        }
    }
}
echo $count;
`

// opcacheTimeout bounds the request; a busy pool answers within it.
var opcacheTimeout = 10 * time.Second

// forgetCompiledCode drops one directory's compiled PHP files, except those
// under keep, through the app's FPM pool: PHP-FPM's pools share one OPcache.
func (h Host) forgetCompiledCode(a config.App, directory, keep string) {
	if a.Type != "laravel" || a.Web.Driver != "fpm" || h.DryRun {
		return
	}
	const script = "/run/abr/opcache-forget.php"
	if err := h.write(script, []byte(opcacheScript), 0644); err != nil {
		h.note("  Could not drop the old release's compiled PHP: %v", err)
		return
	}
	_, err := fastcgi.Do("unix", h.path(services.PoolSocket(a)), map[string]string{
		"SCRIPT_FILENAME": script, "SCRIPT_NAME": "/opcache-forget.php", "REQUEST_METHOD": "GET",
		"SERVER_PROTOCOL": "HTTP/1.1", "GATEWAY_INTERFACE": "CGI/1.1",
		"ABR_FORGET": directory, "ABR_KEEP": keep,
	}, opcacheTimeout)
	if err != nil {
		// OPcache still restarts once it fills; this only frees memory sooner.
		h.say("Could not drop %s's old compiled PHP from OPcache: %v", a.Name, err)
	}
}

// Releases lists an app's releases, newest first, and which one serves.
func (h Host) Releases(name string) error {
	return h.locked(func() error {
		a, _, err := h.application(name)
		if err != nil {
			return err
		}
		live, err := h.liveRelease(a)
		if err != nil {
			return err
		}
		ids, err := h.releases(a)
		if err != nil {
			return err
		}
		ids = h.completeReleases(a, ids, live)
		if len(ids) == 0 {
			h.say("%s has no releases yet; abr deploy %s builds its first", a.Name, a.Name)
			return nil
		}
		t := table.Table{Title: fmt.Sprintf("Releases · %s · newest first · times in %s", a.Name, time.Now().Format("MST")), Headers: []string{"RELEASE", "BUILT", "COMMIT", "STATUS"}}
		for _, id := range slices.Backward(ids) {
			built, _ := release.Time(id)
			status := table.Styled("rollback target", table.Muted)
			if id == live {
				status = table.Styled("serving", table.Good)
			} else if id > live {
				status = table.Styled("newer than serving", table.Muted)
			}
			t.Rows = append(t.Rows, []table.Cell{table.Styled(id, table.Strong), table.Text(built.Local().Format("2006-01-02 15:04")), table.Text(id[len(id)-12:]), status})
		}
		return h.writeTable(t)
	})
}

// ReleaseChoices returns an app's releases other than the serving one,
// newest first, for the menu.
func (h Host) ReleaseChoices(name string) (live string, others []string, err error) {
	err = h.locked(func() error {
		a, _, err := h.application(name)
		if err != nil {
			return err
		}
		if live, err = h.liveRelease(a); err != nil {
			return err
		}
		ids, err := h.releases(a)
		if err != nil {
			return err
		}
		for _, id := range slices.Backward(h.completeReleases(a, ids, live)) {
			if id != live {
				others = append(others, id)
			}
		}
		return nil
	})
	return live, others, err
}

// Rollback serves an earlier release again: by default the newest one older
// than the serving release. The database stays as it is.
func (h Host) Rollback(name, to string) error {
	return h.lockedApp(name, func() error {
		a, r, err := h.application(name)
		if err != nil {
			return err
		}
		if !h.DryRun {
			if r, err = h.Manager.Allocate(); err != nil {
				return err
			}
		}
		return h.rollback(a, r, to)
	})
}

func (h Host) rollback(a config.App, r ports.Registry, to string) (result error) {
	started := time.Now().UTC()
	live, err := h.liveRelease(a)
	if err != nil {
		return err
	}
	if live == "" {
		return fmt.Errorf("%s has no releases yet; deploy it first", a.Name)
	}
	ids, err := h.releases(a)
	if err != nil {
		return err
	}
	if to == "" {
		var ok bool
		if to, ok = release.Previous(ids, live); !ok {
			return fmt.Errorf("%s has no earlier release to roll back to; abr releases %s lists them", a.Name, a.Name)
		}
	}
	if to == live {
		return fmt.Errorf("%s already serves release %s", a.Name, to)
	}
	if !slices.Contains(ids, to) {
		return fmt.Errorf("%s has no release %q; abr releases %s lists them", a.Name, to, a.Name)
	}
	target := a
	target.Directory = h.releaseDir(a, to)
	commit, err := h.asUser(target, nil, true, "git", "rev-parse", "--verify", "HEAD")
	if err != nil {
		return fmt.Errorf("read release %s's commit: %w", to, err)
	}
	if h.DryRun {
		h.say("Would serve release %s of %s again and restart its services; the database stays as it is", to, a.Name)
		return nil
	}
	defer func() {
		record := deploymentRecord{App: a.Name, Commit: strings.TrimSpace(string(commit)), Release: to, Rollback: true, Started: started.Format(time.RFC3339Nano), Finished: time.Now().UTC().Format(time.RFC3339Nano), Success: result == nil}
		if result != nil {
			record.Error = result.Error()
		}
		result = errors.Join(result, h.saveRecord(a, started, record))
	}()
	if err := h.switchRelease(a, to); err != nil {
		return err
	}
	if err := h.start(a, r, true); err != nil {
		// The release that served a moment ago is known to start.
		return errors.Join(fmt.Errorf("release %s did not start: %w", to, err), h.switchRelease(a, live), h.start(a, r, true))
	}
	h.forgetCompiledCode(a, h.path(h.releaseDir(a, live)), "")
	if _, err := h.asUser(a, nil, true, "git", "update-ref", "HEAD", strings.TrimSpace(string(commit))); err != nil {
		return err
	}
	if ok, detail := h.checkHealth(a, time.Now()); !ok {
		return fmt.Errorf("%s now serves release %s, but its health check failed: %s", a.Name, to, detail)
	}
	h.say("%s serves release %s again (commit %.12s). The database was not changed; migrations of newer releases stay applied.", a.Name, to, strings.TrimSpace(string(commit)))
	return nil
}
