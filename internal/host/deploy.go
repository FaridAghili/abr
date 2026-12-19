package host

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"abr/internal/config"
	"abr/internal/ports"
	"abr/internal/release"
	"abr/internal/services"
	"abr/internal/storage"
	"abr/internal/table"
)

type DeployOptions struct {
	All, NoPull bool
	// Group deploys a group's apps in its order and stops at the first failure.
	Group       string
	deferEnable bool
}

func (h Host) Deploy(names []string, o DeployOptions) error {
	selections := 0
	for _, selected := range []bool{len(names) > 0, o.All, o.Group != ""} {
		if selected {
			selections++
		}
	}
	if selections != 1 {
		return fmt.Errorf("select APP..., --all or --group NAME")
	}
	if err := h.guard(); err != nil {
		return err
	}
	c, err := config.Load(h.Manager.ConfigPath)
	if err != nil {
		return err
	}
	if o.All {
		for _, a := range c.Apps {
			names = append(names, a.Name)
		}
	}
	if o.Group != "" {
		g, err := c.Group(o.Group)
		if err != nil {
			return err
		}
		if len(g.Apps) == 0 {
			return fmt.Errorf("group %q has no apps; add apps to it first", o.Group)
		}
		names = g.Apps
	}
	if len(names) == 0 {
		return fmt.Errorf("no applications selected")
	}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			return fmt.Errorf("duplicate deployment selection %s", name)
		}
		seen[name] = true
		if !slices.ContainsFunc(c.Apps, func(a config.App) bool { return a.Name == name }) {
			return fmt.Errorf("unknown application %q", name)
		}
	}
	// A deployment queues behind others instead of failing: a push deploys once
	// and would otherwise be lost.
	h.lockWait = max(h.lockWait, backgroundLockWait)
	results := make([]deployResult, len(names))
	if workers := min(h.buildSlots(), len(names)); o.All && workers > 1 && !h.DryRun {
		h.deployTogether(names, o, workers, results)
	} else {
		for i, name := range names {
			results[i] = h.deployApp(name, o)
			if results[i].err != nil && len(names) > 1 {
				h.say("Deployment failed for %s: %v", name, results[i].err)
			}
			if results[i].err != nil && o.Group != "" {
				break // Later apps in a group may need this one.
			}
		}
	}
	summary := table.Table{Title: "Deployment summary", Headers: []string{"APP", "RESULT", "TIME"}, Right: []int{2}}
	if o.Group != "" {
		summary.Title = "Group " + o.Group + " · deployed in order"
	}
	var failures []error
	var skipped []string
	for i, name := range names {
		if !results[i].ran {
			skipped = append(skipped, name)
			summary.Rows = append(summary.Rows, []table.Cell{table.Styled(name, table.Strong), table.Styled("skipped", table.Muted), table.Styled("—", table.Muted)})
			continue
		}
		result := table.Styled("deployed", table.Good)
		if h.DryRun {
			result = table.Styled("previewed", table.Muted)
		}
		if err := results[i].err; err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
			result = table.Styled("failed", table.Bad)
		}
		summary.Rows = append(summary.Rows, []table.Cell{table.Styled(name, table.Strong), result, table.Text(results[i].took.Round(time.Second).String())})
	}
	if len(names) > 1 {
		if err := h.writeTable(summary); err != nil {
			return errors.Join(append(failures, err)...)
		}
	}
	if len(skipped) > 0 {
		failures = append(failures, fmt.Errorf("group %s stopped at the first failure; not deployed: %s", o.Group, strings.Join(skipped, ", ")))
	}
	return errors.Join(failures...)
}

type deployResult struct {
	ran  bool
	err  error
	took time.Duration
}

// deployApp deploys one app holding its lock, so other apps can deploy and
// change meanwhile. host.lock is taken only for the steps that need it.
func (h Host) deployApp(name string, o DeployOptions) deployResult {
	began := time.Now()
	h.Activity = "deploy of " + name
	err := h.withApps([]string{name}, func() error {
		// What a deployment does under host.lock ends soon by itself, so other
		// commands wait for it rather than fail.
		h := h
		h.background = true
		var a config.App
		var r ports.Registry
		if err := h.locked(func() (err error) {
			// Read again: the app may have changed while this deployment waited.
			a, r, err = h.application(name)
			if err == nil && !h.DryRun {
				r, err = h.Manager.Allocate()
			}
			return err
		}); err != nil {
			return err
		}
		return h.deploy(a, r, o)
	})
	return deployResult{ran: true, err: err, took: time.Since(began)}
}

// deployTogether deploys several apps at once, starting each line of their
// progress with the app's name.
func (h Host) deployTogether(names []string, o DeployOptions, workers int, results []deployResult) {
	width := 0
	for _, name := range names {
		width = max(width, len(name))
	}
	var output sync.Mutex
	var group sync.WaitGroup
	next := make(chan int)
	for range workers {
		group.Go(func() {
			for i := range next {
				app := h
				if h.Output != nil {
					app.Output = &prefixWriter{mu: &output, w: h.Output, prefix: fmt.Sprintf("%-*s │ ", width, names[i])}
				}
				results[i] = app.deployApp(names[i], o)
				if results[i].err != nil {
					app.say("Deployment failed for %s: %v", names[i], results[i].err)
				}
			}
		})
	}
	for i := range names {
		next <- i
	}
	close(next)
	group.Wait()
}

// prefixWriter starts every line with prefix. Each write holds whole lines,
// and writers sharing mu never interleave them.
type prefixWriter struct {
	mu     *sync.Mutex
	w      io.Writer
	prefix string
}

func (p *prefixWriter) Write(data []byte) (int, error) {
	text := strings.TrimSuffix(string(data), "\n")
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := io.WriteString(p.w, p.prefix+strings.ReplaceAll(text, "\n", "\n"+p.prefix)+"\n"); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (h Host) asUser(a config.App, environment map[string]string, private bool, name string, args ...string) ([]byte, error) {
	return h.asUserStderr(a, environment, private, nil, name, args...)
}

// asUserStderr also captures the command's error output in stderr, for callers
// that report why a command failed. Use it only for output free of secrets.
func (h Host) asUserStderr(a config.App, environment map[string]string, private bool, stderr io.Writer, name string, args ...string) ([]byte, error) {
	if a.User == "" || a.User == "root" {
		return nil, fmt.Errorf("application commands require a dedicated non-root user")
	}
	if name == "composer" {
		_, configured, err := h.sharedComposer()
		if err != nil {
			return nil, err
		}
		if configured {
			if err := h.composerAccess(a, false); err != nil {
				return nil, err
			}
			environment = copyEnvironment(environment)
			environment["COMPOSER_HOME"] = h.composerDir()
			environment["COMPOSER_CACHE_DIR"] = "/var/lib/abr-users/" + a.User + "/.cache/composer"
		}
	}
	if name == "git" {
		environment = copyEnvironment(environment)
		environment["GIT_TERMINAL_PROMPT"] = "0"
		configured, err := h.sharedGit()
		if err != nil {
			return nil, err
		}
		if configured {
			if err := h.gitAccess(a, false); err != nil {
				return nil, err
			}
			environment["GIT_SSH_COMMAND"] = h.gitSSH()
		}
	}
	if views := compiledViews(a); views != "" {
		environment = copyEnvironment(environment)
		environment["VIEW_COMPILED_PATH"] = views
	}
	return h.unprivilegedStderr(a.User, "/var/lib/abr-users/"+a.User, a.Directory, environment, private, stderr, name, args...)
}

func (h Host) unprivileged(user, home, directory string, environment map[string]string, private bool, name string, args ...string) ([]byte, error) {
	return h.unprivilegedStderr(user, home, directory, environment, private, nil, name, args...)
}

func (h Host) unprivilegedStderr(user, home, directory string, environment map[string]string, private bool, stderr io.Writer, name string, args ...string) ([]byte, error) {
	if user == "" || user == "root" {
		return nil, fmt.Errorf("refusing to run application/tool commands as root")
	}
	command := []string{"--user", user, "--", "env", "-i", "HOME=" + home, "USER=" + user, "LOGNAME=" + user, "LANG=C.UTF-8", "PATH=/usr/local/bin:/usr/bin:/bin"}
	keys := make([]string, 0, len(environment))
	for key := range environment {
		if key != "PATH" && key != "HOME" && key != "USER" && key != "LOGNAME" {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		command = append(command, key+"="+environment[key])
	}
	if h.lowPriority {
		command = append(command, "/usr/bin/nice", "-n", "10")
	}
	// Inherited by all dependency scripts and child processes, including execs
	// of setuid programs. runuser alone does not prevent privilege escalation.
	command = append(command, "/usr/bin/setpriv", "--no-new-privs", "--", name)
	command = append(command, args...)
	return h.run(fmt.Sprintf("Run %s as %s", strings.Join(append([]string{name}, args...), " "), user), Command{Name: "runuser", Args: command, Dir: directory, Private: private, Stream: !private || name != "git", Stderr: stderr})
}

func (h Host) deploy(a config.App, r ports.Registry, o DeployOptions) (result error) {
	plan, err := h.render(a, r)
	if err != nil {
		return err
	}
	started := time.Now().UTC()
	commit, releaseID := "", ""
	// Each step's duration goes to the log and history to show where time goes.
	// The terminal gets one line per step that matters to the owner.
	var steps []deployStep
	timed := func(step string, fn func() error) error {
		began := time.Now()
		err := fn()
		if h.DryRun {
			return err
		}
		elapsed := time.Since(began).Seconds()
		steps = append(steps, deployStep{Step: step, Seconds: elapsed})
		label := stepLabels[step]
		if err != nil {
			h.note("  ✗ %s failed", step)
		} else if label != "" {
			h.note("  ✓ %-28s %s", label, formatSeconds(elapsed))
		}
		return err
	}
	// Every deployment has a private log and result, including failed commands.
	// Commands and their output go only to the log.
	if !h.DryRun {
		logPath := h.deploymentLogPath(a.Name, started)
		if err := os.MkdirAll(filepath.Dir(h.path(logPath)), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(h.path(logPath+".log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		h.progress, h.Output = h.Output, f
		if h.Runner == nil {
			h.Runner = ExecRunner{f}
		}
		h.note("Deploying %s", a.Name)
		defer func() {
			record := deploymentRecord{App: a.Name, Commit: commit, Release: releaseID, Started: started.Format(time.RFC3339Nano), Finished: time.Now().UTC().Format(time.RFC3339Nano), Success: result == nil, Steps: steps}
			if result != nil {
				record.Error = result.Error()
			}
			if len(steps) > 0 {
				if err := h.writeTable(stepTable(a.Name, steps)); err != nil {
					result = errors.Join(result, err)
				}
			}
			if err := h.saveRecord(a, started, record); err != nil {
				result = errors.Join(result, err)
			}
			if result != nil {
				result = fmt.Errorf("%w\nFull log: %s.log", result, logPath)
			}
		}()
	}
	if err := h.project(a); err != nil {
		return err
	}
	if err := h.locked(func() error { return h.ensureUser(a) }); err != nil {
		return err
	}
	if err := h.permissions(a); err != nil {
		return err
	}
	env := plan.Environment
	live, err := h.liveRelease(a)
	if err != nil {
		return err
	}
	// Before its first release an app serves the checkout at its root. The
	// first release is built beside it; the checkout goes once the release serves.
	checkout := live == ""
	from := a.Directory
	if !checkout {
		from = h.releaseDir(a, live)
	}
	// Restores keep captured local changes and deploy without pulling, also
	// when a failed restored app is deployed again by hand.
	_, pendingErr := os.Lstat(h.path(h.restorePendingPath(a.Name)))
	if pendingErr != nil && !os.IsNotExist(pendingErr) {
		return pendingErr
	}
	restoring := o.NoPull && (o.deferEnable || pendingErr == nil)
	var changed, ignored []string
	if checkout {
		out, err := h.asUser(a, env, true, "git", "ls-tree", "--name-only", "HEAD", "--", release.Directory, release.Current)
		if err != nil {
			return err
		}
		if len(strings.TrimSpace(string(out))) > 0 {
			return fmt.Errorf("the repository has its own %s or %s at its root, which abr needs for releases; rename it, then deploy again", release.Directory, release.Current)
		}
		if changed, ignored, err = h.checkoutChanges(a, env); err != nil {
			return err
		}
		if len(changed) > 0 && !restoring {
			return fmt.Errorf("working tree is dirty; commit/stash changes before deployment")
		}
	} else {
		if !h.DryRun && !h.bare(a, env) {
			// An earlier first release ended before its checkout was deleted.
			if err := h.retireCheckout(a, env); err != nil {
				return err
			}
		}
		// A new release is built from the commit, so edits made by hand in
		// the serving release would be lost.
		edited, err := h.releaseChanges(a, env, from)
		if err != nil {
			return err
		}
		if len(edited) > 0 {
			return fmt.Errorf("the serving release has uncommitted changes (%s); commit them or delete them, then deploy again", strings.Join(edited, ", "))
		}
	}
	if err := timed("fetch", func() (err error) {
		commit, err = h.deploymentTarget(a, env, o.NoPull)
		return err
	}); err != nil {
		return err
	}
	if err := timed("preflight", func() error { return h.preflight(a, env, commit, o.NoPull) }); err != nil {
		return fmt.Errorf("preflight failed; the serving release was not changed: %w", err)
	}
	// Until the switch, a failure leaves the serving code as it was and
	// discards the unfinished release.
	var b *releaseBuild
	switched := false
	defer func() {
		if result != nil && !switched && b != nil && !h.DryRun {
			if err := h.discardRelease(a, b); err != nil {
				result = errors.Join(result, fmt.Errorf("delete the unfinished release: %w", err))
			}
		}
	}()
	build := a
	php := "/usr/bin/php" + services.PHPVersion
	run := func(name string, args ...string) error {
		// Command output goes to the root-only deployment log, never to the
		// terminal, so a failed build can be read while .env secrets that
		// PHP or npm may print stay as private as .env itself.
		err := timed(stepName(name, args), func() error {
			h := h
			h.lowPriority = name == "npm" || name == "composer"
			_, err := h.asUser(build, env, false, name, args...)
			return err
		})
		if err == nil {
			return nil
		}
		return deploymentCommandError(a, name, args, err)
	}
	// Only the work that needs memory and CPU takes a build slot; downloads
	// before it and the switch after it do not hold up other builds.
	queued := time.Now()
	if err := h.withBuildSlot(func() error {
		if waited := time.Since(queued).Seconds(); waited >= 1 && !h.DryRun {
			steps = append(steps, deployStep{Step: "wait for other builds", Seconds: waited})
		}
		if err := timed("create release", func() (err error) {
			b, err = h.newRelease(a, env, commit, from)
			return err
		}); err != nil {
			return err
		}
		releaseID = b.id
		if restoring && checkout {
			// A restore reproduces the backed-up working tree, ignored local
			// configuration included, in its first release.
			if err := h.carryChanges(a, env, b, append(changed, ignored...)); err != nil {
				return err
			}
			ignored = nil
		}
		build.Directory = b.dir
		installPackages := func() error {
			if !h.DryRun {
				if _, err := os.Stat(h.path(filepath.Join(b.dir, "package-lock.json"))); err != nil {
					return fmt.Errorf("commit package-lock.json before deployment: %w", err)
				}
			}
			return h.installAppPackages(build, run)
		}
		// Frontend-first is the default; apps whose builds invoke Artisan can opt
		// into installing Composer dependencies before the frontend build.
		_, packageErr := os.Stat(h.path(filepath.Join(b.dir, "package.json")))
		frontend := a.Type == "nuxt" || packageErr == nil || h.DryRun
		if packageErr != nil && !os.IsNotExist(packageErr) && !h.DryRun {
			return packageErr
		}
		if a.Type == "laravel" {
			if err := h.useOwnRedis(a, r); err != nil {
				return err
			}
			if err := h.useOwnReverb(a); err != nil {
				return err
			}
		}
		if frontend {
			if err := installPackages(); err != nil {
				return err
			}
		}
		composerFirst := a.BuildOrder == config.BuildComposerFirst
		var composerKey string
		if a.Type == "laravel" && !h.DryRun {
			files, err := h.projectInputs(build, composerInputs)
			if err != nil {
				return err
			}
			composerKey = dependencyKey(h.composerRuntime(), files)
			if err := h.forgetInstall(a, "composer"); err != nil {
				return err
			}
		}
		// A first release has no vendor directory to reuse, and frontend builds
		// may import from it. Install the packages without Composer scripts first,
		// since frontend-first apps' scripts may need the built assets.
		if a.Type == "laravel" && frontend && !composerFirst {
			if _, err := os.Stat(h.path(filepath.Join(b.dir, "vendor/autoload.php"))); os.IsNotExist(err) {
				h.note("  No vendor directory yet; installing Composer packages without scripts before the frontend build")
				if err := run("composer", "install", "--no-dev", "--no-scripts", "--no-interaction", "--prefer-dist"); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
		}
		installComposer := func() error {
			if err := run("composer", "install", "--no-dev", "--optimize-autoloader", "--no-interaction", "--prefer-dist"); err != nil {
				return err
			}
			if err := run("composer", "check-platform-reqs", "--no-dev"); err != nil {
				return err
			}
			// Lets the next preflight skip downloading packages this lock already has.
			if h.DryRun {
				return nil
			}
			return h.rememberInstall(a, "composer", composerKey)
		}
		if a.Type == "laravel" && composerFirst {
			if err := installComposer(); err != nil {
				return err
			}
		}
		if frontend {
			if err := run("npm", "run", "build"); err != nil {
				return err
			}
		}
		if a.Type == "laravel" {
			if !composerFirst {
				if err := installComposer(); err != nil {
					return err
				}
			}
			if h.DryRun {
				h.say("Would generate APP_KEY only if missing")
			} else {
				data, err := readProjectEnv(h.path(filepath.Join(a.Directory, ".env")))
				if err != nil {
					return err
				}
				if dotenvValue(data, "APP_KEY") == "" {
					if err := run(php, "artisan", "key:generate", "--force", "--no-interaction"); err != nil {
						return err
					}
				}
			}
			// Clearing the application cache before the first migration fails when
			// Laravel uses its default database cache store and the table is absent.
			if err := run(php, "artisan", "config:clear", "--no-interaction"); err != nil {
				return err
			}
			if h.DryRun {
				h.say("Would create public/storage link if absent")
			} else {
				path := h.path(filepath.Join(b.dir, "public/storage"))
				if info, err := os.Lstat(path); os.IsNotExist(err) {
					if err := run(php, "artisan", "storage:link", "--no-interaction"); err != nil {
						return err
					}
				} else if err != nil {
					return err
				} else if info.Mode()&os.ModeSymlink == 0 {
					return fmt.Errorf("public/storage exists but is not a symlink")
				}
			}
			// optimize clears each cache it rebuilds (config, events, routes, views),
			// and the application cache is cleared once the new release serves.
			if err := run("mkdir", "-p", "--", compiledViews(build)); err != nil {
				return err
			}
			if err := run(php, "artisan", "optimize", "--no-interaction"); err != nil {
				return err
			}
		}
		if frontend {
			// The release does not serve yet, so its assets are compressed before
			// any visitor requests them.
			if err := timed("brotli", func() error { return h.compressAssets(build, env, from) }); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if checkout && !h.DryRun {
		missing, err := h.missingFromRelease(a, b, ignored)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			shown := missing[:min(len(missing), 10)]
			return fmt.Errorf("%d files in %s are not in Git and the new release does not build them, so they would be lost when releases replace the checkout: %s\nMove files the app writes into storage/, commit the others or delete them, then deploy again; %s keeps serving meanwhile", len(missing), a.Directory, strings.Join(shown, ", "), a.Name)
		}
	}
	if err := h.releaseAccess(a, b.dir); err != nil {
		return err
	}
	serving := !o.deferEnable && h.serving(a)
	// A failed check that already failed before is not the new release's fault.
	healthyBefore := false
	if serving {
		healthyBefore, _ = h.probeHealth(a)
	}
	pending := a.Type == "laravel"
	if pending && !h.DryRun {
		// Exits with 64 when migrations are pending, 1 without a migrations table.
		_, err := h.asUser(build, env, false, php, "artisan", "migrate:status", "--pending=64", "--no-interaction")
		if pending = err != nil; !pending {
			h.note("  ✓ No pending migrations; the app keeps serving")
		}
	}
	migrate := func() error { return run(php, "artisan", "migrate", "--force", "--no-interaction") }
	if pending && !serving {
		if err := migrate(); err != nil {
			return err
		}
	}
	paused := false
	// revert handles a release that failed once it was switched to. The caller
	// holds host.lock.
	revert := func(err error) error {
		if h.DryRun {
			return err
		}
		if !serving {
			// Nothing served before this release, so it stays in place.
			if finishErr := h.finishRelease(a, env, b, commit, live, checkout); finishErr != nil {
				err = errors.Join(err, finishErr)
			}
			return fmt.Errorf("%w\nThe app did not serve before this deployment, so this release stays in place", err)
		}
		// The previous code is known to have served; return to it.
		h.note("  Returning to the previous release")
		back := errors.Join(h.switchRelease(a, live), h.start(a, r, true))
		if back != nil {
			return errors.Join(err, fmt.Errorf("return to the previous release: %w", back))
		}
		switched = false
		if paused {
			return fmt.Errorf("%w\nRolled back: the previous release serves again; this release's migrations stay applied", err)
		}
		return fmt.Errorf("%w\nRolled back: the previous release serves again", err)
	}
	var servicesStarted time.Time
	// host.lock is held from the maintenance page until the new release starts,
	// so no other command can make visitors wait longer for this app.
	if err := h.locked(func() error {
		if pending && serving {
			// The serving release must not run against a schema it may not
			// know, so visitors get the maintenance page while migrations run.
			if err := timed("pause for migrations", func() error { return h.stop(a, true) }); err != nil {
				return err
			}
			paused = true
			if err := migrate(); err != nil {
				if startErr := h.start(a, r, true); startErr != nil {
					return errors.Join(err, fmt.Errorf("restart the previous release: %w", startErr))
				}
				return fmt.Errorf("%w\nThe previous release serves again. Migrations that ran before the failure stay applied", err)
			}
		}
		if err := timed("switch release", func() error { return h.switchRelease(a, b.id) }); err != nil {
			if paused {
				err = errors.Join(err, h.start(a, r, true))
			}
			return err
		}
		switched = true
		if o.deferEnable {
			return nil
		}
		servicesStarted = time.Now()
		if err := timed("start app", func() error { return h.start(a, r, true) }); err != nil {
			return revert(err)
		}
		return nil
	}); err != nil {
		return err
	}
	if o.deferEnable {
		if err := h.finishRelease(a, env, b, commit, live, checkout); err != nil {
			return err
		}
		h.note("Built %s in %s", a.Name, formatSeconds(time.Since(started).Seconds()))
		return nil
	}
	err = timed("cache:clear", func() error { return h.clearReleasedCache(build, env) })
	if err == nil && !serving {
		// Its first deployment: its domain may not be ready yet, such as
		// before its certificate, and there is no release to return to.
		h.note("  ✓ First deployment; health check skipped")
	}
	if err == nil && serving {
		err = timed("health check", func() error {
			healthy, detail := h.checkHealth(a, servicesStarted)
			if !healthy && healthyBefore {
				// Another app going live may have reloaded PHP-FPM or Caddy
				// during the check. Look again while none can.
				h.say("Health check failed (%s); checking once more", detail)
				if err := h.locked(func() error {
					healthy, detail = h.checkHealth(a, servicesStarted)
					return nil
				}); err != nil {
					return err
				}
			}
			if !healthy {
				return fmt.Errorf("health check failed: %s", detail)
			}
			return nil
		})
		if err != nil && !healthyBefore {
			h.note("  ! It failed before this release too, so the new release stays: %v", err)
			err = nil
		}
	}
	if err != nil {
		var reverted error
		if lockErr := h.locked(func() error { reverted = revert(err); return nil }); lockErr != nil {
			return errors.Join(err, fmt.Errorf("the new release still serves; returning to the previous one failed: %w", lockErr))
		}
		return reverted
	}
	if err := h.finishRelease(a, env, b, commit, live, checkout); err != nil {
		return fmt.Errorf("the new release serves, but finishing it failed: %w", err)
	}
	if err := h.finishRestore(a.Name); err != nil {
		return err
	}
	if h.DryRun {
		h.say("Deployment preview complete for %s; no commands executed or files changed", a.Name)
	} else {
		h.note("Deployed %s at %.12s in %s", a.Name, commit, formatSeconds(time.Since(started).Seconds()))
	}
	return nil
}

// finishRelease runs once a release serves: the old checkout goes, the
// repository's branch records the released commit for backups and the next
// deployment, and old releases beyond release.Keep are deleted.
func (h Host) finishRelease(a config.App, env map[string]string, b *releaseBuild, commit, previous string, checkout bool) error {
	if checkout {
		if err := h.retireCheckout(a, env); err != nil {
			return err
		}
		h.note("  ✓ %s now deploys in releases under %s", a.Name, filepath.Join(a.Directory, release.Directory))
		h.forgetCompiledCode(a, h.path(a.Directory), h.path(filepath.Join(a.Directory, release.Directory)))
	} else {
		h.forgetCompiledCode(a, h.path(h.releaseDir(a, previous)), "")
	}
	if !h.DryRun {
		if _, err := h.asUser(a, env, true, "git", "update-ref", "HEAD", commit); err != nil {
			return err
		}
	}
	return h.pruneReleases(a, b.id)
}

// serving reports whether the app's services are enabled, so visitors reach it.
func (h Host) serving(a config.App) bool {
	m, exists, err := h.loadManifest(a)
	return err == nil && exists && m.Enabled
}

func (h Host) deploymentLogPath(app string, started time.Time) string {
	return filepath.Join(h.Manager.StateDir, "deployments", app, started.Format("20060102T150405.000000000Z"))
}

// saveRecord stores a deployment's or rollback's result for the history view.
func (h Host) saveRecord(a config.App, started time.Time, record deploymentRecord) error {
	path := h.path(h.deploymentLogPath(a.Name, started))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(record, "", "  ")
	if err := storage.AtomicWrite(path+".json", data); err != nil {
		return fmt.Errorf("save deployment history: %w", err)
	}
	if err := h.pruneDeploymentHistory(a.Name); err != nil {
		return fmt.Errorf("prune deployment history: %w", err)
	}
	return nil
}

// deploymentHistoryKeep is how many deployments keep their log and record per
// app. Logs hold every command's output, so an app deployed several times a
// day would otherwise fill the disk and the log view over time.
const deploymentHistoryKeep = 50

var deploymentRecordName = regexp.MustCompile(`^([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)\.(log|json)$`)

// pruneDeploymentHistory deletes the app's oldest deployment logs and records
// beyond deploymentHistoryKeep. Dependency stamps in the same directory stay.
func (h Host) pruneDeploymentHistory(app string) error {
	directory := h.path(filepath.Join(h.Manager.StateDir, "deployments", app))
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	stamps := map[string]bool{}
	for _, entry := range entries {
		if match := deploymentRecordName.FindStringSubmatch(entry.Name()); match != nil && entry.Type().IsRegular() {
			stamps[match[1]] = true
		}
	}
	ordered := slices.Sorted(maps.Keys(stamps))
	for _, stamp := range ordered[:max(len(ordered)-deploymentHistoryKeep, 0)] {
		for _, suffix := range []string{".log", ".json"} {
			if err := os.Remove(filepath.Join(directory, stamp+suffix)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// healthClient sends requests for the app's own hostnames to this server, so
// a deployment or restore checks this server's app even while DNS still
// points elsewhere. Other hosts resolve normally.
func healthClient(a config.App) *http.Client {
	local := map[string]bool{}
	for _, name := range append(append([]string{a.Domain}, a.Domains...), a.Aliases...) {
		local[strings.ToLower(name)] = true
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if host, port, err := net.SplitHostPort(address); err == nil && local[strings.ToLower(host)] {
			address = net.JoinHostPort("127.0.0.1", port)
		}
		return dialer.DialContext(ctx, network, address)
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: transport}
}

// This reads only selected dotenv values for validation, not a general dotenv parser.
func dotenvValue(data []byte, key string) string {
	for _, line := range strings.Split(string(data), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && name == key {
			return strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	return ""
}

func (h Host) laravelEnv(a config.App) error {
	data, err := readProjectEnv(h.path(filepath.Join(a.Directory, ".env")))
	if err != nil {
		return fmt.Errorf("prepare the project's .env before deployment: %w", err)
	}
	if !a.Database.Enabled {
		return nil
	}
	saved, err := h.read(h.credentialsPath(a.Name))
	if err != nil {
		return err
	}
	var c credentials
	if err := json.Unmarshal(saved, &c); err != nil {
		return err
	}
	for key, want := range map[string]string{"DB_CONNECTION": "mysql", "DB_HOST": "127.0.0.1", "DB_PORT": "3306", "DB_DATABASE": c.Database, "DB_USERNAME": c.User, "DB_PASSWORD": c.Password} {
		if dotenvValue(data, key) != want {
			return fmt.Errorf("%s: .env %s does not match the managed database; copy values from %s", a.Name, key, h.credentialsEnvPath(a.Name))
		}
	}
	return nil
}

func deploymentCommandError(a config.App, name string, args []string, err error) error {
	var exit interface{ ExitCode() int }
	if name == "composer" && errors.As(err, &exit) && exit.ExitCode() == 100 {
		err = fmt.Errorf("package download failed, from a network problem or refused access (for private repositories save credentials with abr composer auth --host HOST): %w", err)
	}
	command := strings.Join(append([]string{name}, args...), " ")
	return fmt.Errorf("%s as %s: %w (its output is in the deployment log)", command, a.User, err)
}

// clearReleasedCache empties a Laravel app's application cache once the new
// release serves requests, so entries that the previous release's PHP workers
// wrote during deployment do not outlive it.
func (h Host) clearReleasedCache(a config.App, environment map[string]string) error {
	if a.Type != "laravel" {
		return nil
	}
	php := "/usr/bin/php" + services.PHPVersion
	args := []string{"artisan", "cache:clear", "--no-interaction"}
	// Output is private unless it goes to a deployment log.
	if _, err := h.asUser(a, environment, h.progress == nil, php, args...); err != nil {
		return deploymentCommandError(a, php, args, err)
	}
	return nil
}

// serviceSettle is how long services run before the health check trusts
// them: a worker that fails while booting is restarting by then.
var serviceSettle = 5 * time.Second

// checkHealth checks an app that started serving at started: its health
// check URL or, without one, its own pages, and that its services still run.
func (h Host) checkHealth(a config.App, started time.Time) (bool, string) {
	if h.DryRun {
		h.say("Would check %s's health and that its services keep running", a.Name)
		return true, ""
	}
	if healthy, detail := h.probeHealth(a); !healthy {
		return false, detail
	}
	time.Sleep(time.Until(started.Add(serviceSettle)))
	m, _, err := h.loadManifest(a)
	if err != nil {
		return false, err.Error()
	}
	for _, unit := range m.Units {
		if err := h.command("systemctl", "is-active", "--quiet", unit); err != nil {
			return false, unit + " stopped running; see abr logs " + a.Name
		}
	}
	return true, ""
}

// probeHealth requests the app's health check URL, which must answer 2xx.
// Without one it requests the app's home page, after Laravel's /up health
// route where the app has it. Any answer below 500, such as a redirect to a
// login page, shows that the code runs; a server error or no answer does not.
func (h Host) probeHealth(a config.App) (bool, string) {
	get := h.healthGet
	if get == nil {
		get = func(a config.App, url string, follow bool) (int, error) {
			client := healthClient(a)
			if !follow {
				// The app's own pages are always requested from this server's
				// Caddy, so its certificate, which may not be issued yet, is not
				// what the check is about.
				client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
				client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			}
			response, err := client.Get(url)
			if err != nil {
				return 0, err
			}
			response.Body.Close()
			return response.StatusCode, nil
		}
	}
	if a.HealthCheck != "" {
		status, err := get(a, a.HealthCheck, true)
		if err != nil {
			return false, fmt.Sprintf("%s: %v", a.HealthCheck, err)
		}
		if status < 200 || status >= 300 {
			return false, fmt.Sprintf("%s returned HTTP %d", a.HealthCheck, status)
		}
		return true, ""
	}
	paths := []string{"/"}
	if a.Type == "laravel" {
		paths = []string{"/up", "/"}
	}
	for i, path := range paths {
		url := "https://" + a.Domain + path
		status, err := get(a, url, false)
		if err != nil {
			return false, fmt.Sprintf("%s: %v", url, err)
		}
		if status == http.StatusNotFound && i < len(paths)-1 {
			continue
		}
		if status >= 500 {
			return false, fmt.Sprintf("%s returned HTTP %d", url, status)
		}
		return true, ""
	}
	return true, ""
}

// deploymentHealth checks a restored app's health check URL, if it has one.
// Its domain may not point here yet, so its pages are not requested.
func (h Host) deploymentHealth(a config.App) error {
	if a.HealthCheck != "" {
		if h.DryRun {
			h.say("Would check application health at %s", a.HealthCheck)
		} else {
			response, err := healthClient(a).Get(a.HealthCheck)
			if err != nil {
				return fmt.Errorf("health check failed: %w", err)
			}
			response.Body.Close()
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				return fmt.Errorf("health check returned HTTP %d", response.StatusCode)
			}
		}
	}
	return nil
}

// stepLabels names the deployment steps shown in the terminal. Other steps,
// such as clearing caches, appear only in the log and history.
var stepLabels = map[string]string{
	"fetch":                "Fetched code",
	"preflight":            "Checked before stopping",
	"npm ci":               "Installed Node packages",
	"npm run build":        "Built frontend",
	"composer install":     "Installed Composer packages",
	"artisan migrate":      "Ran migrations",
	"artisan optimize":     "Cached config, routes and views",
	"create release":       "Created release",
	"brotli":               "Compressed assets",
	"pause for migrations": "Paused for migrations",
	"switch release":       "Switched to new release",
	"start app":            "Started app",
	"health check":         "Passed health check",
}

type deployStep struct {
	Step    string
	Seconds float64
}

// deploymentRecord is one deployment's saved outcome, shown by abr logs --type history.
type deploymentRecord struct {
	App, Commit, Started, Finished, Error string
	// Release is the release built, or rolled back to when Rollback is set.
	Release  string `json:",omitempty"`
	Rollback bool   `json:",omitempty"`
	Success  bool
	Steps    []deployStep
}

// stepName shortens a command to what identifies the step, such as
// "npm run build" or "artisan migrate", without options or paths.
func stepName(name string, args []string) string {
	words := []string{filepath.Base(name)}
	if strings.HasPrefix(words[0], "php") && len(args) > 0 && args[0] == "artisan" {
		words = nil
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") || len(words) == 3 {
			break
		}
		words = append(words, arg)
	}
	return strings.Join(words, " ")
}

func stepTable(app string, steps []deployStep) table.Table {
	t := table.Table{Title: "Step times · " + app, Headers: []string{"STEP", "TIME"}, Right: []int{1}}
	total := 0.0
	for _, s := range steps {
		total += s.Seconds
		t.Rows = append(t.Rows, []table.Cell{table.Text(s.Step), table.Text(formatSeconds(s.Seconds))})
	}
	t.Rows = append(t.Rows, []table.Cell{table.Styled("total", table.Strong), table.Styled(formatSeconds(total), table.Strong)})
	return t
}

func formatSeconds(seconds float64) string {
	if seconds < 10 {
		return fmt.Sprintf("%.1fs", seconds)
	}
	return (time.Duration(seconds) * time.Second).Round(time.Second).String()
}
