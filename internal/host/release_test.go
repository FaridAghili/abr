package host

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"abr/internal/config"
	"abr/internal/ports"
	"abr/internal/release"
	"abr/internal/services"
)

// servingFixture is a registered, enabled Laravel app whose PHP-FPM pool
// listens, as on a server, still deployed as a checkout at its root.
func servingFixture(t *testing.T) (Host, *fakeRunner, *bytes.Buffer, config.App, ports.Registry) {
	t.Helper()
	// Unix socket paths have a small maximum length; keep the root short.
	t.Setenv("TMPDIR", "/tmp")
	h, r, out, a := fixture(t)
	registry, err := h.Register(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	socket := h.path(services.PoolSocket(a))
	if err := os.MkdirAll(filepath.Dir(socket), 0755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := h.enable(a, registry); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	return h, r, out, a, registry
}

func ranCommand(r *fakeRunner, part string) int {
	for i, c := range r.calls {
		if strings.Contains(c.Name+" "+strings.Join(c.Args, " "), part) {
			return i
		}
	}
	return -1
}

func TestFirstDeployTurnsCheckoutIntoRelease(t *testing.T) {
	h, r, _, a, _ := servingFixture(t)
	if err := os.MkdirAll(filepath.Join(a.Directory, "node_modules/vite"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.Directory, "storage/app/public/upload.pdf"), []byte("upload"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
		t.Fatal(err)
	}
	live, err := h.liveRelease(a)
	if err != nil || !release.ValidID(live) {
		t.Fatalf("no serving release: %q %v", live, err)
	}
	dir := h.releaseDir(a, live)
	for name, target := range map[string]string{".env": "../../.env", "storage": "../../storage"} {
		if got, err := os.Readlink(filepath.Join(dir, name)); err != nil || got != target {
			t.Fatalf("%s is not shared: %q %v", name, got, err)
		}
	}
	for _, name := range []string{"artisan", "public/index.php", "vendor/autoload.php", "node_modules/vite"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("release lacks %s: %v", name, err)
		}
	}
	// The checkout is gone; secrets, uploads and the repository stay at the root.
	for _, name := range []string{"artisan", "public", "vendor", "node_modules", "composer.json"} {
		if _, err := os.Lstat(filepath.Join(a.Directory, name)); !os.IsNotExist(err) {
			t.Fatalf("old checkout kept %s", name)
		}
	}
	if data, err := os.ReadFile(filepath.Join(a.Directory, "storage/app/public/upload.pdf")); err != nil || string(data) != "upload" {
		t.Fatal("upload lost", err)
	}
	if data, err := os.ReadFile(filepath.Join(a.Directory, ".env")); err != nil || !bytes.Contains(data, []byte("APP_KEY=existing-key")) {
		t.Fatal(".env lost", err)
	}
	if !r.bare {
		t.Fatal("repository still has a checkout")
	}
	site, err := os.ReadFile(h.path(services.SitePath(a)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(site, []byte(`root "`+filepath.Join(a.Directory, "current/public")+`"`)) || !bytes.Contains(site, []byte("resolve_root_symlink")) {
		t.Fatalf("site does not serve the current release:\n%s", site)
	}
	// The pool's directory is the app root either way, so FPM is not reloaded.
	if i := ranCommand(r, "systemctl reload php"); i >= 0 {
		t.Fatal("first release reloaded the shared FPM")
	}
	if ranCommand(r, "git update-ref HEAD "+strings.Repeat("a", 40)) < 0 {
		t.Fatal("branch not moved to the released commit")
	}
}

func TestReleasesReuseDependenciesAndKeepThree(t *testing.T) {
	h, r, _, a, _ := servingFixture(t)
	if err := os.MkdirAll(filepath.Join(a.Directory, "node_modules/vite"), 0755); err != nil {
		t.Fatal(err)
	}
	var built []string
	for range 4 {
		r.calls = nil
		if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
			t.Fatal(err)
		}
		live, _ := h.liveRelease(a)
		built = append(built, live)
		// IDs have one-second resolution; give each release its own day.
		renamed := strings.Replace(live, live[:16], "2026010"+string(rune('1'+len(built)))+"T000000Z", 1)
		if err := os.Rename(h.releaseDir(a, live), h.releaseDir(a, renamed)); err != nil {
			t.Fatal(err)
		}
		if err := h.switchRelease(a, renamed); err != nil {
			t.Fatal(err)
		}
		built[len(built)-1] = renamed
	}
	ids, err := h.releases(a)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, built[1:]) {
		t.Fatalf("kept %v of %v", ids, built)
	}
	live := built[3]
	// Node packages moved into the newest release; vendor was copied.
	if _, err := os.Stat(filepath.Join(h.releaseDir(a, live), "node_modules/vite")); err != nil {
		t.Fatal("node_modules not reused", err)
	}
	if _, err := os.Stat(filepath.Join(h.releaseDir(a, built[2]), "node_modules")); !os.IsNotExist(err) {
		t.Fatal("node_modules kept in an older release")
	}
	if _, err := os.Stat(filepath.Join(h.releaseDir(a, built[2]), "vendor/autoload.php")); err != nil {
		t.Fatal("vendor moved out of the serving release", err)
	}
}

func TestDeployPausesOnlyForPendingMigrations(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "none", true: "pending"}[pending], func(t *testing.T) {
			h, r, _, a, _ := servingFixture(t)
			r.noMigrations = !pending
			if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
				t.Fatal(err)
			}
			migrate := ranCommand(r, "artisan migrate --force")
			maintenance := -1
			for i, c := range r.calls {
				if c.Name == "systemctl" && c.Args[0] == "reload" && c.Args[1] == "caddy" && maintenance < 0 && migrate >= 0 && i < migrate {
					maintenance = i
				}
			}
			if pending != (migrate >= 0) {
				t.Fatalf("migrations ran: %v, pending: %v", migrate >= 0, pending)
			}
			if pending != (maintenance >= 0) {
				t.Fatal("maintenance page not limited to pending migrations")
			}
		})
	}
}

func TestFailedMigrationServesPreviousReleaseAgain(t *testing.T) {
	h, r, _, a, _ := servingFixture(t)
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
		t.Fatal(err)
	}
	previous, _ := h.liveRelease(a)
	if err := os.Rename(h.releaseDir(a, previous), h.releaseDir(a, "20260101T000000Z-aaaaaaaaaaaa")); err != nil {
		t.Fatal(err)
	}
	previous = "20260101T000000Z-aaaaaaaaaaaa"
	if err := h.switchRelease(a, previous); err != nil {
		t.Fatal(err)
	}
	r.fail = func(c Command) error {
		if strings.Contains(strings.Join(c.Args, " "), "artisan migrate --force") {
			return testExit(1)
		}
		return nil
	}
	err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true})
	if err == nil || !strings.Contains(err.Error(), "previous release serves again") {
		t.Fatalf("failed migration not reported: %v", err)
	}
	if live, _ := h.liveRelease(a); live != previous {
		t.Fatalf("serving %s, not the previous release", live)
	}
	if !h.serving(a) {
		t.Fatal("previous release not started again")
	}
	if ids, _ := h.releases(a); !slices.Equal(ids, []string{previous}) {
		t.Fatalf("failed release kept: %v", ids)
	}
}

func TestFailedHealthCheckRollsBack(t *testing.T) {
	for _, checkout := range []bool{true, false} {
		t.Run(map[bool]string{true: "first release", false: "later release"}[checkout], func(t *testing.T) {
			h, _, _, a, _ := servingFixture(t)
			previous := ""
			if !checkout {
				if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
					t.Fatal(err)
				}
				previous = "20260101T000000Z-aaaaaaaaaaaa"
				live, _ := h.liveRelease(a)
				if err := os.Rename(h.releaseDir(a, live), h.releaseDir(a, previous)); err != nil {
					t.Fatal(err)
				}
				if err := h.switchRelease(a, previous); err != nil {
					t.Fatal(err)
				}
			}
			// Healthy before the switch, a server error after it.
			requests := 0
			h.healthGet = func(_ config.App, url string, _ bool) (int, error) {
				requests++
				if requests <= 1 {
					return http.StatusOK, nil
				}
				return http.StatusInternalServerError, nil
			}
			err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true})
			if err == nil || !strings.Contains(err.Error(), "Rolled back") || !strings.Contains(err.Error(), "/up returned HTTP 500") {
				t.Fatalf("unhealthy release kept: %v", err)
			}
			if live, _ := h.liveRelease(a); live != previous {
				t.Fatalf("serving %q after rollback, want %q", live, previous)
			}
			if checkout {
				if _, err := os.Stat(filepath.Join(a.Directory, "artisan")); err != nil {
					t.Fatal("checkout deleted although its release was rolled back", err)
				}
			}
			ids, _ := h.releases(a)
			if !checkout && !slices.Equal(ids, []string{previous}) || checkout && len(ids) != 0 {
				t.Fatalf("failed release kept: %v", ids)
			}
		})
	}
}

func TestHealthCheckThatFailedBeforeDoesNotRollBack(t *testing.T) {
	h, _, out, a, _ := servingFixture(t)
	h.healthGet = func(config.App, string, bool) (int, error) { return http.StatusServiceUnavailable, nil }
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
		t.Fatal(err)
	}
	if live, _ := h.liveRelease(a); live == "" {
		t.Fatal("release rolled back for a check that already failed")
	}
	if !strings.Contains(out.String(), "failed before this release too") {
		t.Fatal(out.String())
	}
}

func TestDefaultHealthCheck(t *testing.T) {
	h, _, _, a := fixture(t)
	answers := map[string]int{}
	h.healthGet = func(a config.App, url string, follow bool) (int, error) {
		if follow != (a.HealthCheck != "") {
			t.Fatal("only an explicit health check URL follows redirects")
		}
		return answers[url], nil
	}
	for _, c := range []struct {
		up, home int
		healthy  bool
	}{{200, 0, true}, {404, 302, true}, {404, 404, true}, {404, 500, false}, {503, 0, false}} {
		answers = map[string]int{"https://app.localhost/up": c.up, "https://app.localhost/": c.home}
		if healthy, detail := h.probeHealth(a); healthy != c.healthy {
			t.Errorf("up %d home %d: healthy %v (%s)", c.up, c.home, healthy, detail)
		}
	}
	a.HealthCheck = "https://app.localhost/health"
	answers = map[string]int{a.HealthCheck: 302}
	if healthy, _ := h.probeHealth(a); healthy {
		t.Error("explicit check accepted a redirect as healthy")
	}
}

func TestFilesOnlyTheCheckoutHasStopTheFirstRelease(t *testing.T) {
	h, r, _, a, _ := servingFixture(t)
	if err := os.MkdirAll(filepath.Join(a.Directory, "public/uploads"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.Directory, "public/uploads/photo.jpg"), []byte("photo"), 0644); err != nil {
		t.Fatal(err)
	}
	// Ignored by the app's .gitignore, so no release contains it.
	r.ignored = []string{"public/uploads/", "vendor/", "storage/logs/laravel.log"}
	err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true})
	if err == nil || !strings.Contains(err.Error(), "public/uploads/photo.jpg") || strings.Contains(err.Error(), "vendor") {
		t.Fatalf("missing file not reported: %v", err)
	}
	if live, _ := h.liveRelease(a); live != "" {
		t.Fatal("switched to a release that lacks the checkout's files")
	}
	if _, err := os.Stat(filepath.Join(a.Directory, "artisan")); err != nil {
		t.Fatal("checkout changed", err)
	}
}

func TestRollbackServesPreviousRelease(t *testing.T) {
	h, r, out, a, _ := servingFixture(t)
	var ids []string
	for i := range 2 {
		if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
			t.Fatal(err)
		}
		live, _ := h.liveRelease(a)
		id := "2026010" + string(rune('1'+i)) + "T000000Z-aaaaaaaaaaaa"
		if err := os.Rename(h.releaseDir(a, live), h.releaseDir(a, id)); err != nil {
			t.Fatal(err)
		}
		if err := h.switchRelease(a, id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	r.calls = nil
	if err := h.Rollback(a.Name, ""); err != nil {
		t.Fatal(err)
	}
	if live, _ := h.liveRelease(a); live != ids[0] {
		t.Fatalf("serving %s after rollback", live)
	}
	if !strings.Contains(out.String(), "database was not changed") || ranCommand(r, "git update-ref HEAD") < 0 {
		t.Fatal("rollback not reported or branch not moved")
	}
	if err := h.Rollback(a.Name, ""); err == nil || !strings.Contains(err.Error(), "no earlier release") {
		t.Fatalf("rolled back past the oldest release: %v", err)
	}
	if err := h.Rollback(a.Name, ids[1]); err != nil {
		t.Fatal(err)
	}
	if live, _ := h.liveRelease(a); live != ids[1] {
		t.Fatal("rollback to a named release failed")
	}
	if err := h.Rollback(a.Name, "20990101T000000Z-aaaaaaaaaaaa"); err == nil {
		t.Fatal("rolled back to an unknown release")
	}
	paths, _ := filepath.Glob(filepath.Join(h.Manager.StateDir, "deployments/app/*.json"))
	rollbacks := 0
	for _, path := range paths {
		if data, _ := os.ReadFile(path); bytes.Contains(data, []byte(`"Rollback": true`)) {
			rollbacks++
		}
	}
	if rollbacks != 2 {
		t.Fatalf("%d rollbacks in the history", rollbacks)
	}
}

func TestLiveReleaseRefusesLinksOutsideReleases(t *testing.T) {
	h, _, _, a := fixture(t)
	if err := os.Symlink("/etc", filepath.Join(a.Directory, "current")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.liveRelease(a); err == nil {
		t.Fatal("followed current outside the releases")
	}
	if _, err := h.code(a); err == nil {
		t.Fatal("served code outside the releases")
	}
}

func TestEditedServingReleaseStopsTheDeploy(t *testing.T) {
	h, r, _, a, _ := servingFixture(t)
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
		t.Fatal(err)
	}
	live, _ := h.liveRelease(a)
	r.dirty = true
	err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true})
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes (tracked-file)") {
		t.Fatalf("deployed over edits in the serving release: %v", err)
	}
	if now, _ := h.liveRelease(a); now != live {
		t.Fatalf("serving %s, want %s", now, live)
	}
}

func TestUnhealthyFirstServingReleaseStays(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "default check", true: "health check URL"}[explicit], func(t *testing.T) {
			t.Setenv("TMPDIR", "/tmp")
			h, _, out, a := fixture(t)
			a.HealthCheck = ""
			if explicit {
				a.HealthCheck = "https://" + a.Domain + "/health"
			}
			if _, err := h.Register(a, nil); err != nil {
				t.Fatal(err)
			}
			socket := h.path(services.PoolSocket(a))
			if err := os.MkdirAll(filepath.Dir(socket), 0755); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { listener.Close() })
			// The app never served, so there is nothing to return to.
			h.healthGet = func(config.App, string, bool) (int, error) {
				return http.StatusInternalServerError, nil
			}
			err = h.Deploy([]string{a.Name}, DeployOptions{NoPull: true})
			if explicit && (err == nil || !strings.Contains(err.Error(), "stays in place") || strings.Contains(err.Error(), "Rolled back")) {
				t.Fatalf("explicit health check failure: %v", err)
			}
			if !explicit && (err != nil || !strings.Contains(out.String(), "did not serve before")) {
				t.Fatalf("default health check failure: %v\n%s", err, out)
			}
			if live, _ := h.liveRelease(a); live == "" {
				t.Fatal("the new release does not serve")
			}
			if _, err := os.Stat(filepath.Join(a.Directory, "artisan")); !os.IsNotExist(err) {
				t.Fatal("checkout kept beside the serving release", err)
			}
		})
	}
}

func TestReleasesCompileTheirOwnViews(t *testing.T) {
	h, r, _, a, _ := servingFixture(t)
	if compiledViews(a) != "" {
		t.Fatal("a checkout has release views")
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
		t.Fatal(err)
	}
	live, _ := h.liveRelease(a)
	views := "VIEW_COMPILED_PATH=" + filepath.Join(h.releaseDir(a, live), "bootstrap", "cache", "views")
	made, optimized := -1, -1
	for i, c := range r.calls {
		text := strings.Join(c.Args, " ")
		if strings.Contains(text, "mkdir -p -- "+strings.TrimPrefix(views, "VIEW_COMPILED_PATH=")) {
			made = i
		}
		if strings.Contains(text, "artisan optimize") {
			optimized = i
			if !slices.Contains(c.Args, views) {
				t.Fatalf("optimize without the release's view path: %s", text)
			}
		}
	}
	if made < 0 || optimized < made {
		t.Fatalf("views directory made at %d, optimize at %d", made, optimized)
	}
	process, refresh, err := h.LaravelProcess(a.Name, []string{"view:cache"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(process.Args, views) || refresh == nil {
		t.Fatalf("artisan without the serving release's view path: %v", process.Args)
	}
	refresh()
}

func TestWorkingTreeChecksSkipDependencies(t *testing.T) {
	h, r, _, a, _ := servingFixture(t)
	for range 2 {
		if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
			t.Fatal(err)
		}
	}
	var checks []string
	for _, c := range r.calls {
		if text := strings.Join(c.Args, " "); strings.Contains(text, "git status") {
			checks = append(checks, text)
		}
	}
	if len(checks) != 2 {
		t.Fatalf("status checks: %q", checks)
	}
	for i, text := range checks {
		for _, path := range []string{"vendor", "node_modules", "storage"} {
			if !strings.Contains(text, ":(exclude,top,literal)"+path) {
				t.Fatalf("status lists %s: %s", path, text)
			}
		}
		// Ignored files matter only when a checkout becomes the first release.
		if strings.Contains(text, "--ignored") != (i == 0) || strings.Contains(text, "--ignored ") {
			t.Fatalf("status %d: %s", i, text)
		}
	}
}
