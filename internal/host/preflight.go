package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"abr/internal/config"
	"abr/internal/services"
)

// Fetch and inspect the exact commit that will be merged, without modifying the
// live checkout. Dependency checks run in an app-owned temporary directory.
func (h Host) deploymentTarget(a config.App, env map[string]string, noPull bool) (string, error) {
	if !noPull {
		if err := h.fetch(a, env); err != nil {
			return "", fmt.Errorf("fetch repository before deployment: %w", err)
		}
	}
	ref := "HEAD"
	if !noPull {
		ref = "@{upstream}^{commit}"
	}
	out, err := h.asUser(a, env, true, "git", "rev-parse", "--verify", ref)
	if err != nil {
		return "", fmt.Errorf("resolve deployment commit (configure an upstream branch): %w", err)
	}
	sha := strings.TrimSpace(string(out))
	if h.DryRun {
		return "HEAD", nil
	}
	if !regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`).MatchString(sha) {
		return "", fmt.Errorf("invalid Git commit identifier")
	}
	if !noPull {
		if _, err := h.asUser(a, env, true, "git", "merge-base", "--is-ancestor", "HEAD", sha); err != nil {
			return "", fmt.Errorf("checkout cannot fast-forward to upstream; reconcile local commits before deployment: %w", err)
		}
	}
	return sha, nil
}

// fetchAttempts and fetchRetryDelay bound retries of an interrupted fetch.
var (
	fetchAttempts   = 3
	fetchRetryDelay = 5 * time.Second
)

// fetch retries a failed git fetch, such as a connection to GitHub that
// stalled and was ended by SSH keepalives. Fetching changes only remote
// refs, and the app keeps serving, so another attempt is safe. Failures that
// another attempt cannot fix, such as a key GitHub rejects, end at once.
func (h Host) fetch(a config.App, env map[string]string) error {
	var err error
	for attempt := 1; attempt <= fetchAttempts; attempt++ {
		var stderr commandOutput
		if _, err = h.asUserStderr(a, env, true, &stderr, "git", "fetch", "--prune"); err == nil || h.DryRun {
			return err
		}
		reason := fetchFailure(string(stderr.Bytes()))
		if reason != "" {
			err = fmt.Errorf("%w: %s", err, reason)
		}
		if permanentFetchFailure(string(stderr.Bytes())) {
			return err
		}
		if attempt < fetchAttempts {
			if reason == "" {
				reason = "no error output"
			}
			h.note("  Fetching code failed (%s); retrying (%d of %d)", reason, attempt+1, fetchAttempts)
			time.Sleep(fetchRetryDelay)
		}
	}
	return err
}

// fetchFailure is the first line of Git's error output, which names the cause
// (a timeout or rejected key); later lines are generic follow-ups.
func fetchFailure(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, line)
		if line = strings.TrimSpace(line); line != "" {
			if runes := []rune(line); len(runes) > 200 {
				line = string(runes[:200]) + "…"
			}
			return line
		}
	}
	return ""
}

func permanentFetchFailure(stderr string) bool {
	for _, message := range []string{"Permission denied (publickey)", "Host key verification failed", "Repository not found", "does not appear to be a git repository"} {
		if strings.Contains(stderr, message) {
			return true
		}
	}
	return false
}

// downloadComposerPackages fills the app's Composer cache, retrying downloads
// that a network problem interrupted. Finished packages stay in the cache, so
// each attempt continues where the last one stopped. Composer itself does not
// retry timeouts. With a proxy configured, the attempts after a failed direct
// one use it, so it carries only the packages that did not arrive directly.
func (h Host) downloadComposerPackages(a config.App, env map[string]string) error {
	args := []string{"--no-plugins", "install", "--download-only", "--no-dev", "--no-scripts", "--no-interaction", "--prefer-dist"}
	env = copyEnvironment(env)
	env["COLUMNS"] = "4096" // Composer otherwise wraps its errors, even inside URLs.
	proxy, err := h.composerProxy()
	if err != nil {
		return err
	}
	proxied := false
	for attempt := 1; ; attempt++ {
		var stderr commandOutput
		_, err := h.asUserStderr(a, env, false, &stderr, "composer", args...)
		if err == nil {
			return nil
		}
		reason, denied, signed := composerDownloadFailure(string(stderr.Bytes()))
		// Composer exits with 100 for every failed download, whatever the cause.
		var exit interface{ ExitCode() int }
		failed := errors.As(err, &exit) && exit.ExitCode() == 100
		interrupted := failed && !denied
		if failed && proxy != "" && !proxied {
			h.note("  Downloading Composer packages directly failed (%s); retrying through the proxy", reason)
			env["http_proxy"], env["https_proxy"] = proxy, proxy
			proxied = true
			continue
		}
		if interrupted && attempt < fetchAttempts {
			h.note("  Downloading Composer packages failed (%s); retrying (%d of %d)", reason, attempt+1, fetchAttempts)
			time.Sleep(fetchRetryDelay)
			continue
		}
		if signed {
			err = fmt.Errorf("%s; the package vendor accepted the request and sent a signed download link, but its file storage refused that link, so the saved credentials are not the cause: %w", reason, err)
		} else if denied {
			err = fmt.Errorf("%s; for private repositories save credentials with abr composer auth --host HOST: %w", reason, err)
		} else if interrupted {
			err = fmt.Errorf("%s; gave up after %d attempts: %w", reason, attempt, err)
		}
		if denied || interrupted {
			if proxied {
				err = fmt.Errorf("directly and through the proxy: %w", err)
			} else if signed || interrupted {
				err = fmt.Errorf("%w; if that host is slow or blocked here, set a proxy with abr composer proxy URL", err)
			}
			return fmt.Errorf("composer package download as %s: %w (its output is in the deployment log)", a.User, err)
		}
		return deploymentCommandError(a, "composer", args, err)
	}
}

var (
	composerDownloadError = regexp.MustCompile(`curl error \d+|could not be (?:downloaded|accessed)|[Cc]ould not authenticate|required authentication|Invalid credentials`)
	composerAccessDenied  = regexp.MustCompile(`HTTP(?:/[\d.]+)? 40[134]\b|[Cc]ould not authenticate|required authentication|Invalid credentials`)
	downloadURL           = regexp.MustCompile(`https?://(?:[^/\s"'@]*@)?([^/\s"'?#]+)[^\s"']*?(:?(?:[\s"']|$))`)
)

// composerDownloadFailure finds why a download failed in Composer's error
// output, and whether the server refused access, which a retry cannot fix.
// signed reports that file storage refused a link the vendor had signed (as
// Laravel Nova does), which happens only after the vendor accepts the login.
// Composer repeats the deciding error last. URLs are shortened to their host,
// since they can contain tokens.
func composerDownloadFailure(stderr string) (reason string, denied, signed bool) {
	for _, line := range strings.Split(stderr, "\n") {
		if composerDownloadError.MatchString(line) {
			reason, denied = line, composerAccessDenied.MatchString(line)
			signed = denied && strings.Contains(line, "X-Amz-Signature=")
		}
	}
	if reason == "" {
		return "no reason reported", false, false
	}
	return fetchFailure(downloadURL.ReplaceAllString(reason, "$1$2")), denied, signed
}

func (h Host) preflight(a config.App, env map[string]string, commit string, noPull bool) error {
	if h.DryRun {
		checks := "dependency manifests/locks and Node runtime requirements"
		if a.Type == "laravel" {
			checks = ".env, dependency manifests/locks, runtime requirements and credential configuration"
		}
		h.say("Would check %s before stopping %s", checks, a.Name)
		return nil
	}
	if a.Type == "laravel" {
		if a.Database.Enabled {
			if err := h.database(a, false); err != nil {
				return err
			}
		}
		if err := h.laravelEnv(a); err != nil {
			return err
		}
		if err := h.checkRoadRunner(a); err != nil {
			return err
		}
	}
	stage, err := os.MkdirTemp(h.path(h.AppsDir), ".abr-preflight-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	code, err := h.code(a)
	if err != nil {
		return err
	}
	read := func(name string, optional bool) ([]byte, error) {
		if noPull {
			data, err := readProjectFile(h.path(filepath.Join(code, name)), maxCommandOutput)
			if optional && os.IsNotExist(err) {
				return nil, nil
			}
			return data, err
		}
		if _, err := h.asUser(a, env, true, "git", "cat-file", "-e", commit+":"+name); err != nil {
			if optional {
				return nil, nil
			}
			return nil, fmt.Errorf("commit %s before deployment", name)
		}
		return h.asUser(a, env, true, "git", "show", commit+":"+name)
	}
	staged := map[string][]byte{}
	copyFile := func(name string, data []byte) error {
		staged[name] = data
		return os.WriteFile(filepath.Join(stage, name), data, 0600)
	}
	// Packages this exact lock already installed need no download check.
	alreadyInstalled := func(tool, runtime string, names []string) bool {
		files := map[string][]byte{}
		for _, name := range names {
			if data, ok := staged[name]; ok {
				files[name] = data
			}
		}
		return h.installed(a, tool, dependencyKey(runtime, files))
	}
	for _, name := range []string{"composer.json", "composer.lock"} {
		if a.Type != "laravel" {
			break
		}
		data, err := read(name, false)
		if err != nil {
			return fmt.Errorf("commit %s before deployment: %w", name, err)
		}
		if !json.Valid(data) {
			return fmt.Errorf("%s is not valid JSON", name)
		}
		if err := copyFile(name, data); err != nil {
			return err
		}
	}
	packageJSON, err := read("package.json", a.Type != "nuxt")
	if err != nil {
		return fmt.Errorf("read package.json: %w", err)
	}
	frontend := packageJSON != nil
	if frontend {
		for _, name := range []string{"package.json", "package-lock.json"} {
			data := packageJSON
			if name != "package.json" {
				data, err = read(name, false)
				if err != nil {
					return fmt.Errorf("commit %s before deployment: %w", name, err)
				}
			}
			if !json.Valid(data) {
				return fmt.Errorf("%s is not valid JSON", name)
			}
			if err := copyFile(name, data); err != nil {
				return err
			}
		}
	}
	// Local private auth is not committed. Do not print it or copy the app's .env.
	for _, name := range []string{"auth.json", ".npmrc"} {
		data, err := readProjectFile(h.path(filepath.Join(a.Directory, name)), 1<<20)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read project %s: %w", name, err)
		}
		if err := copyFile(name, data); err != nil {
			return err
		}
	}
	if !noPull && frontend {
		data, err := read(".npmrc", true)
		if err != nil {
			return err
		}
		if data != nil {
			if err := copyFile(".npmrc", data); err != nil {
				return err
			}
		}
	}
	if _, err := h.run("Give the app private access to its preflight directory", Command{Name: "chown", Args: []string{"-R", a.User + ":" + a.User, "--", stage}}); err != nil {
		return err
	}
	candidate := a
	candidate.Directory = stage
	run := func(name string, args ...string) error {
		if _, err := h.asUser(candidate, env, false, name, args...); err != nil {
			return fmt.Errorf("preflight: %w", deploymentCommandError(a, name, args, err))
		}
		return nil
	}
	if a.Type == "laravel" {
		if err := run("/usr/bin/php"+services.PHPVersion, "--version"); err != nil {
			return err
		}
		if err := run("composer", "--no-plugins", "validate", "--no-check-publish", "--check-lock", "--no-interaction"); err != nil {
			return err
		}
		if err := run("composer", "--no-plugins", "check-platform-reqs", "--lock", "--no-dev", "--no-interaction"); err != nil {
			return err
		}
		if alreadyInstalled("composer", h.composerRuntime(), composerInputs) {
			h.say("Composer packages unchanged since the last install; skipping the download check")
		} else if err := h.downloadComposerPackages(candidate, env); err != nil {
			return fmt.Errorf("preflight: %w", err)
		}
	}
	if frontend {
		if err := run("node", "--version"); err != nil {
			return err
		}
		if alreadyInstalled("npm", h.nodeRuntime(), npmInputs) {
			h.say("Node packages unchanged since the last install; skipping the npm ci check")
		} else if a.Type == "laravel" {
			// A Laravel app installs its Node packages while it is stopped.
			// Installing them here first fills the npm cache, so that install
			// only extracts files instead of downloading them.
			if err := run("npm", "ci", "--ignore-scripts", "--include=dev", "--engine-strict", "--no-audit", "--no-fund", "--prefer-offline"); err != nil {
				return err
			}
		} else if err := run("npm", "ci", "--dry-run", "--ignore-scripts", "--include=dev", "--engine-strict", "--no-audit", "--no-fund"); err != nil {
			return err
		}
	}
	h.say("Preflight passed for %s", a.Name)
	return nil
}

func (h Host) checkRoadRunner(a config.App) error {
	if a.Web.Driver != "octane" {
		return nil
	}
	info, err := os.Stat(h.path("/usr/local/bin/rr"))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("shared RoadRunner is missing or not executable; run abr setup before enabling Octane")
	}
	code, err := h.code(a)
	if err != nil {
		return err
	}
	local := h.path(filepath.Join(code, "rr"))
	if _, err := os.Lstat(local); err == nil {
		resolved, err := filepath.EvalSymlinks(local)
		shared, sharedErr := filepath.EvalSymlinks(h.path("/usr/local/bin/rr"))
		if err != nil || sharedErr != nil || resolved != shared {
			return fmt.Errorf("%s: app-local rr overrides shared RoadRunner; remove that copy before enabling", a.Name)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}
