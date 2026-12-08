package host

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"abr/internal/config"
	"abr/internal/services"
)

func TestDisableServesMaintenancePageAndRemoveDeletesIt(t *testing.T) {
	h, r, _, a := fixture(t)
	a.Aliases = []string{"www.app.localhost"}
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	site := services.SitePath(a)
	pool := "/etc/php/" + services.PHPVersion + "/fpm/pool.d/abr-app.conf"
	for _, path := range []string{site, pool} {
		if err := h.write(path, []byte(services.Marker+"live\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.saveManifest(manifest{Version: 1, App: a.Name, User: a.User, Files: []string{site, pool}, FPM: true, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.disable(a); err != nil {
		t.Fatal(err)
	}
	data, err := h.read(site)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{services.Marker, "app.localhost {", "503", "Retry-After", "www.app.localhost {", "redir https://app.localhost{uri} 308"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("maintenance site lacks %q:\n%s", want, data)
		}
	}
	if _, err := os.Lstat(h.path(pool)); !os.IsNotExist(err) {
		t.Fatal("FPM pool kept while disabled")
	}
	reloaded := false
	for _, c := range r.calls {
		if c.Name == "systemctl" && slices.Equal(c.Args, []string{"reload", "caddy"}) {
			reloaded = true
		}
	}
	if !reloaded {
		t.Fatal("Caddy not reloaded with the maintenance site")
	}
	if err := h.Remove(a.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(h.path(site)); !os.IsNotExist(err) {
		t.Fatal("removed app kept its site")
	}
}

func TestFailedBuildKeepsServingAndDiscardsTheRelease(t *testing.T) {
	for _, kind := range []string{"nuxt", "laravel"} {
		t.Run(kind, func(t *testing.T) {
			h, r, _, a := fixture(t)
			a.Type = kind
			if kind == "nuxt" {
				a.Web = config.Web{}
				if err := os.MkdirAll(filepath.Join(a.Directory, ".output/server"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(a.Directory, ".output/server/index.mjs"), nil, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Join(a.Directory, "node_modules"), 0755); err != nil {
				t.Fatal(err)
			}
			if _, err := h.Register(a, nil); err != nil {
				t.Fatal(err)
			}
			unit := "abr-app-nuxt.service"
			if kind == "laravel" {
				unit = "abr-app-queue@1.service"
			}
			if err := h.saveManifest(manifest{Version: 1, App: a.Name, User: a.User, Units: []string{unit}, Enabled: true}); err != nil {
				t.Fatal(err)
			}
			r.fail = func(c Command) error {
				if strings.Contains(strings.Join(c.Args, " "), "npm run build") {
					return testExit(1)
				}
				return nil
			}
			if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil {
				t.Fatal("simulated build failure reported success")
			}
			install := -1
			for i, c := range r.calls {
				args := strings.Join(c.Args, " ")
				if c.Name == "runuser" && strings.Contains(args, "npm ci --include=dev") {
					install = i
				}
				if c.Name == "systemctl" && (c.Args[0] == "stop" || c.Args[0] == "disable") {
					t.Fatalf("a failed build stopped the serving app: %v", c.Args)
				}
			}
			if install < 0 {
				t.Fatal("packages not installed")
			}
			// The unfinished release is gone and the moved packages are back.
			if ids, err := h.releases(a); err != nil || len(ids) != 0 {
				t.Fatalf("unfinished release kept: %v %v", ids, err)
			}
			if _, err := os.Stat(filepath.Join(a.Directory, "node_modules")); err != nil {
				t.Fatal("node_modules not returned to the serving code", err)
			}
			if _, err := os.Lstat(filepath.Join(a.Directory, "current")); !os.IsNotExist(err) {
				t.Fatal("current switched after a failed build")
			}
		})
	}
}

func fpmReloads(r *fakeRunner) int {
	n := 0
	for _, c := range r.calls {
		if c.Name == "systemctl" && slices.Equal(c.Args, []string{"reload", "php" + services.PHPVersion + "-fpm"}) {
			n++
		}
	}
	return n
}

func TestDeployKeepsUnchangedFPMPoolLoaded(t *testing.T) {
	// Unix socket paths have a small maximum length; keep the root short.
	t.Setenv("TMPDIR", "/tmp")
	h, r, _, a := fixture(t)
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
	defer listener.Close()
	if err := h.enable(a, registry); err != nil {
		t.Fatal(err)
	}
	if fpmReloads(r) != 1 {
		t.Fatal("first enable did not load the new pool")
	}
	r.calls = nil
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
		t.Fatal(err)
	}
	if n := fpmReloads(r); n != 0 {
		t.Fatalf("deploy with an unchanged pool reloaded the shared FPM %d times", n)
	}
	if _, err := os.Stat(h.path(services.PoolPath(a))); err != nil {
		t.Fatal("deploy removed the pool", err)
	}

	// A changed pool must be loaded.
	a.Web.Workers = 7
	r.calls = nil
	if err := h.start(a, registry, true); err != nil {
		t.Fatal(err)
	}
	if fpmReloads(r) != 1 {
		t.Fatal("changed pool was not reloaded")
	}

	// FPM no longer serving the pool, as after a failed reload, loads it again.
	listener.Close()
	r.calls = nil
	r.fail = func(c Command) error {
		if c.Name == "systemctl" && c.Args[0] == "reload" && strings.HasPrefix(c.Args[1], "php") {
			listener, err = net.Listen("unix", socket)
		}
		return err
	}
	if err := h.stop(a, true); err != nil {
		t.Fatal(err)
	}
	if err := h.start(a, registry, true); err != nil || fpmReloads(r) != 1 {
		t.Fatalf("unserved pool not reloaded: %v", err)
	}
	defer listener.Close()
	r.fail = nil

	// Disabling removes the pool, which needs the reload.
	r.calls = nil
	if err := h.disable(a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.path(services.PoolPath(a))); !os.IsNotExist(err) || fpmReloads(r) != 1 {
		t.Fatal("disable kept the pool loaded", err)
	}
}
