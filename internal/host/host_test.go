package host

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"abr/internal/config"
	"abr/internal/manager"
	"abr/internal/ports"
	"abr/internal/services"
)

type testExit int

func (e testExit) Error() string { return fmt.Sprintf("exit %d", e) }
func (e testExit) ExitCode() int { return int(e) }

type fakeRunner struct {
	mu               sync.Mutex // Deployments and Brotli run commands at the same time.
	calls            []Command
	users            map[string]string
	groups           map[string]string
	database         bool
	tcp              bool
	unitState        string
	fail             func(Command) error
	dirty, processes bool
	redisDatabases   string
	// Release emulation: the files a commit holds, the bare flag, ignored
	// checkout paths and whether migrations are pending.
	tracked      map[string][]byte
	bare         bool
	ignored      []string
	noMigrations bool
}

func (r *fakeRunner) Run(c Command) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.mu.Unlock()
	if r.fail != nil {
		if err := r.fail(c); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch c.Name {
	case "dpkg-query":
		if slices.Contains(c.Args, "caddy") {
			return []byte("install ok installed\n2.11.7"), nil
		}
	case "getent":
		if c.Args[0] == "group" {
			if entry, ok := r.groups[c.Args[len(c.Args)-1]]; ok {
				return []byte(entry), nil
			}
			return nil, testExit(2)
		}
		if len(c.Args) == 1 {
			var entries []string
			for _, entry := range r.users {
				entries = append(entries, entry)
			}
			return []byte(strings.Join(entries, "\n")), nil
		}
		if entry, ok := r.users[c.Args[len(c.Args)-1]]; ok {
			return []byte(entry), nil
		}
		return nil, testExit(2)
	case "useradd":
		user := c.Args[len(c.Args)-1]
		var home, comment string
		for i, arg := range c.Args {
			if arg == "--home-dir" {
				home = c.Args[i+1]
			}
			if arg == "--comment" {
				comment = c.Args[i+1]
			}
		}
		r.users[user] = fmt.Sprintf("%s:x:991:991:%s:%s:/usr/sbin/nologin", user, comment, home)
	case "userdel":
		delete(r.users, c.Args[0])
	case "groupdel":
		delete(r.groups, c.Args[0])
	case "redis-cli":
		if slices.Equal(c.Args, []string{"ACL", "LOAD"}) || slices.Equal(c.Args, []string{"--raw", "CONFIG", "SET", "appendonly", "yes"}) {
			return []byte("OK\n"), nil
		}
		if slices.Equal(c.Args, []string{"CONFIG", "GET", "databases"}) {
			if r.redisDatabases == "" {
				return []byte("databases\n1000\n"), nil // As managed setup configures it.
			}
			return []byte("databases\n" + r.redisDatabases + "\n"), nil
		}
	case "pgrep":
		if r.processes {
			return []byte("999\n"), nil
		}
		return nil, testExit(1)
	case "mysql":
		if strings.Contains(string(c.Input), "SELECT CURRENT_USER()") {
			for _, arg := range c.Args {
				if strings.HasPrefix(arg, "--defaults-file=") {
					data, err := os.ReadFile(strings.TrimPrefix(arg, "--defaults-file="))
					if err != nil {
						return nil, err
					}
					return []byte(dotenvValue(data, "user") + "@127.0.0.1\n"), nil
				}
			}
		}
		if strings.Contains(string(c.Input), "CREATE USER IF NOT EXISTS") && strings.Contains(string(c.Input), "@'127.0.0.1'") {
			r.tcp = true
			return nil, nil
		}
		if strings.Contains(string(c.Input), "SELECT COUNT(*) FROM mysql.user") && strings.Contains(string(c.Input), "Host='127.0.0.1'") {
			if r.tcp {
				return []byte("1\n"), nil
			}
			return []byte("0\n"), nil
		}
		if strings.HasPrefix(string(c.Input), "DROP DATABASE") {
			r.database = false
			return nil, nil
		}
		if string(c.Input) == "SELECT @@partial_revokes;\n" {
			return []byte("0\n"), nil
		}
		if strings.HasPrefix(string(c.Input), "SELECT") {
			if r.database {
				return []byte("2\n"), nil
			}
			return []byte("0\n"), nil
		}
		r.database = true
	case "systemctl":
		if len(c.Args) > 0 && c.Args[0] == "show" {
			if slices.Contains(c.Args, "--property=ActiveState") {
				if r.unitState != "" {
					return []byte(r.unitState + "\n"), nil
				}
				return []byte("active\n"), nil
			}
			return []byte("loaded\n"), nil
		}
	case "runuser":
		if slices.Contains(c.Args, "mktemp") && c.Args[len(c.Args)-1] == ".abr-env-XXXXXXXXXX" {
			f, err := os.CreateTemp(c.Dir, ".abr-env-")
			if err != nil {
				return nil, err
			}
			f.Close()
			return []byte(filepath.Base(f.Name()) + "\n"), nil
		}
		if slices.Contains(c.Args, "tee") && strings.HasPrefix(c.Args[len(c.Args)-1], ".abr-env-") {
			return nil, os.WriteFile(filepath.Join(c.Dir, c.Args[len(c.Args)-1]), c.Input, 0600)
		}
		if slices.Contains(c.Args, "mv") && slices.Contains(c.Args, "-fT") && c.Args[len(c.Args)-1] == ".env" {
			return nil, os.Rename(filepath.Join(c.Dir, c.Args[len(c.Args)-2]), filepath.Join(c.Dir, ".env"))
		}
		if slices.Contains(c.Args, "rm") && strings.HasPrefix(c.Args[len(c.Args)-1], ".abr-env-") {
			err := os.Remove(filepath.Join(c.Dir, c.Args[len(c.Args)-1]))
			if os.IsNotExist(err) {
				err = nil
			}
			return nil, err
		}
		if slices.Contains(c.Args, "clone") {
			if err := os.MkdirAll(c.Args[len(c.Args)-1], 0755); err != nil {
				return nil, err
			}
		}
		if out, handled, err := r.releaseCommand(c); handled {
			return out, err
		}
		text := strings.Join(c.Args, " ")
		if strings.Contains(text, "git status") && r.dirty {
			return []byte(" M tracked-file\n"), nil
		}
		if slices.Contains(c.Args, "show") && slices.Contains(c.Args, "git") {
			_, name, _ := strings.Cut(c.Args[len(c.Args)-1], ":")
			return os.ReadFile(filepath.Join(c.Dir, name))
		}
		if slices.Contains(c.Args, "cat-file") {
			_, name, _ := strings.Cut(c.Args[len(c.Args)-1], ":")
			_, err := os.Stat(filepath.Join(c.Dir, name))
			return nil, err
		}
		if strings.Contains(text, "git rev-parse") {
			return []byte(strings.Repeat("a", 40) + "\n"), nil
		}
	}
	return nil, nil
}

// Services in tests settle at once.
func init() { serviceSettle, opcacheTimeout = 0, 100*time.Millisecond }

func fixture(t *testing.T) (Host, *fakeRunner, *bytes.Buffer, config.App) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{users: map[string]string{}}
	var out bytes.Buffer
	h := Host{Manager: manager.Manager{ConfigPath: filepath.Join(root, "state/config.toml"), StateDir: filepath.Join(root, "state"), Probe: func(int) error { return nil }}, TemplatesDir: "../../templates", AppsDir: filepath.Join(root, "apps"), Output: &out, Runner: runner, root: root, check: func() error { return nil }}
	// Repository keys never come from the network in tests.
	h.keyFetch = func(url string, _ int64) ([]byte, error) { return []byte("fixture key from " + url), nil }
	// Apps in tests are healthy unless a test says otherwise.
	h.healthGet = func(config.App, string, bool) (int, error) { return http.StatusOK, nil }
	a := config.App{Name: "app", User: "abr-app", Directory: filepath.Join(h.AppsDir, "app"), Type: "laravel", Domain: "app.localhost", Web: config.Web{Driver: "fpm"}}
	if err := h.write("/etc/hostname", []byte("my-vps\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := h.write("/proc/meminfo", []byte("MemTotal:        8135000 kB\nMemAvailable:    6000000 kB\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Disposable hosts provide /var/tmp, where restores extract archives.
	for _, dir := range []string{"/var/lib/abr-users/" + a.User, "/var/tmp"} {
		if err := os.MkdirAll(h.path(dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"public", "storage/app/public", "bootstrap/cache", "vendor"} {
		if err := os.MkdirAll(filepath.Join(a.Directory, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"artisan", "vendor/autoload.php", "public/index.php", "composer.json", "composer.lock", "package.json", "package-lock.json"} {
		if err := os.WriteFile(filepath.Join(a.Directory, file), []byte("{}\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(a.Directory, ".env"), []byte("APP_KEY=existing-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return h, runner, &out, a
}

func TestRegisterDatabaseIsPrivateStableAndScoped(t *testing.T) {
	h, runner, out, a := fixture(t)
	a.Database.Enabled = true
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	data, err := h.read(h.credentialsPath(a.Name))
	if err != nil {
		t.Fatal(err)
	}
	var c credentials
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if c.Database != "app" || c.User != "app" || !c.Ready || len(c.Password) != 68 || strings.Contains(out.String(), c.Password) {
		t.Fatal("credential leak or invalid credentials")
	}
	info, err := os.Stat(h.credentialsEnvPath(a.Name))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("credential permissions: %v %v", info, err)
	}
	var sql string
	for _, command := range runner.calls {
		if command.Name == "mysql" && strings.Contains(string(command.Input), "GRANT") {
			sql = string(command.Input)
			if !command.Private || strings.Contains(strings.Join(command.Args, " "), c.Password) {
				t.Fatal("SQL password exposed")
			}
		}
	}
	if !strings.Contains(sql, "ON `app`.*") || strings.Contains(sql, "*.*") || strings.Contains(sql, "REVOKE") {
		t.Fatal(sql)
	}
	runner.calls = nil
	if err := h.Database(a.Name, false); err != nil {
		t.Fatal(err)
	}
	data2, _ := h.read(h.credentialsPath(a.Name))
	if !bytes.Equal(data, data2) {
		t.Fatal("credentials changed on retry")
	}
	for _, c := range runner.calls {
		if strings.Contains(string(c.Input), "GRANT ") || strings.Contains(string(c.Input), "REVOKE ") {
			t.Fatal("existing database verification rewrote grants")
		}
	}
	if err := h.Database(a.Name, true); err != nil || !strings.Contains(out.String(), "DB_PASSWORD="+c.Password) {
		t.Fatalf("explicit --show failed: %v", err)
	}
}

func TestSQLFailureKeepsCredentialsForRetry(t *testing.T) {
	h, r, _, a := fixture(t)
	a.Database.Enabled = true
	fail := true
	r.fail = func(c Command) error {
		if c.Name == "mysql" && strings.Contains(string(c.Input), "CREATE DATABASE") && fail {
			return testExit(1)
		}
		return nil
	}
	if _, err := h.Register(a, nil); err == nil {
		t.Fatal("SQL failure ignored")
	}
	saved, err := h.read(h.credentialsPath(a.Name))
	if err != nil {
		t.Fatal(err)
	}
	var pending credentials
	_ = json.Unmarshal(saved, &pending)
	fail = false
	if err := h.Database(a.Name, false); err != nil {
		t.Fatal(err)
	}
	ready, _ := h.read(h.credentialsPath(a.Name))
	var c credentials
	_ = json.Unmarshal(ready, &c)
	if c.Password != pending.Password || !c.Ready {
		t.Fatal("partial database retry rotated password")
	}
}

func TestRefuseExistingAccountAndDatabase(t *testing.T) {
	for _, kind := range []string{"user", "database"} {
		t.Run(kind, func(t *testing.T) {
			h, r, _, a := fixture(t)
			if kind == "user" {
				r.users[a.User] = "abr-app:x:1000:1000:unrelated:/home/owner:/bin/bash"
			} else {
				a.Database.Enabled = true
				r.database = true
			}
			if _, err := h.Register(a, nil); err == nil {
				t.Fatal("adopted unrelated resource")
			}
			if kind == "user" {
				for _, c := range r.calls {
					if c.Name == "chown" || c.Name == "useradd" {
						t.Fatal("changed unrelated account/project")
					}
				}
			}
		})
	}
}

func TestValidationFailureRestoresFilesAndManifest(t *testing.T) {
	for _, verb := range []string{"fmt", "validate"} {
		t.Run(verb, func(t *testing.T) {
			h, r, _, a := fixture(t)
			registry, err := h.Register(a, nil)
			if err != nil {
				t.Fatal(err)
			}
			p, err := services.Render(a, registry, h.TemplatesDir, h.Manager.StateDir, false)
			if err != nil {
				t.Fatal(err)
			}
			old := manifest{Version: 1, App: a.Name, User: a.User, FPM: true, Enabled: true}
			for _, f := range p.Files {
				old.Files = append(old.Files, f.Path)
				if err := h.write(f.Path, f.Data, f.Mode); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.saveManifest(old); err != nil {
				t.Fatal(err)
			}
			r.fail = func(c Command) error {
				if c.Name == "caddy" && c.Args[0] == verb {
					return testExit(1)
				}
				return nil
			}
			p.Files[1].Data = []byte(services.Marker + "invalid caddy configuration")
			if err := h.apply(a, registry, p, false); err == nil {
				t.Fatal("configuration failure ignored")
			}
			for _, f := range p.Files {
				data, _ := h.read(f.Path)
				if bytes.Equal(data, []byte(services.Marker+"invalid caddy configuration")) {
					t.Fatal("failed configuration retained")
				}
			}
			m, _, err := h.loadManifest(a)
			if err != nil || !m.Enabled {
				t.Fatalf("old manifest not restored: %+v %v", m, err)
			}
		})
	}
}

func TestUnmanagedFilesAndCorruptManifestRefused(t *testing.T) {
	h, _, _, a := fixture(t)
	registry, err := h.Register(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := services.Render(a, registry, h.TemplatesDir, h.Manager.StateDir, false)
	if err := h.write(p.Files[1].Path, []byte("unrelated config"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := h.apply(a, registry, p, false); err == nil {
		t.Fatal("overwrote unmanaged config")
	}
	if err := h.write(h.manifestPath(a.Name), []byte(`{"Version":1,"App":"app","User":"abr-app","Files":["/etc/passwd"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.Remove(a.Name); err == nil {
		t.Fatal("accepted unowned manifest path")
	}
}

func TestRemovalStopsBeforeUserDeletionAndPreservesData(t *testing.T) {
	h, r, _, a := fixture(t)
	a.Database.Enabled = true
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	unit := "abr-app-queue@1.service"
	path := "/etc/systemd/system/abr-app-queue@.service"
	if err := h.write(path, []byte(services.Marker+"[Service]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := h.saveManifest(manifest{Version: 1, App: a.Name, User: a.User, Files: []string{path}, Units: []string{unit}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	r.processes = true
	if err := h.Remove(a.Name); err == nil {
		t.Fatal("removed user with running processes")
	}
	c, err := config.Load(h.Manager.ConfigPath)
	if err != nil || len(c.Apps) != 1 {
		t.Fatal("failed removal unregistered app")
	}
	r.processes = false
	if err := h.Remove(a.Name); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(a.Directory, ".env"), h.credentialsPath(a.Name), h.credentialsEnvPath(a.Name)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("data removed: %s", path)
		}
	}
	stop, secure, del := -1, -1, -1
	for i, c := range r.calls {
		if c.Name == "systemctl" && len(c.Args) > 0 && c.Args[0] == "stop" {
			stop = i
		}
		if c.Name == "userdel" {
			del = i
			if len(c.Args) != 1 {
				t.Fatal("user files would be deleted")
			}
		}
		if c.Name == "chown" && strings.Contains(strings.Join(c.Args, " "), "root:root") {
			secure = i
		}
	}
	if stop < 0 || secure <= stop || del <= secure {
		t.Fatal("user deleted before services stopped and retained files secured")
	}
	c, err = config.Load(h.Manager.ConfigPath)
	if err != nil || len(c.Apps) != 0 {
		t.Fatal("removal did not unregister")
	}
}

func TestDeploymentStopsOnFailureAndRecordsResult(t *testing.T) {
	h, r, out, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	r.fail = func(c Command) error {
		if c.Name == "runuser" && strings.Contains(strings.Join(c.Args, " "), "composer install") {
			return testExit(7)
		}
		return nil
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil || !strings.Contains(err.Error(), "composer install") {
		t.Fatalf("failed install not identified: %v", err)
	}
	if strings.Contains(out.String(), "Deployed app") {
		t.Fatal("false success printed")
	}
	for _, c := range r.calls {
		if c.Name == "runuser" && strings.Contains(strings.Join(c.Args, " "), "artisan migrate") {
			t.Fatal("migration ran after dependency failure")
		}
	}
	paths, _ := filepath.Glob(filepath.Join(h.Manager.StateDir, "deployments/app/*.json"))
	if len(paths) != 1 {
		t.Fatalf("missing history: %v", paths)
	}
	data, _ := os.ReadFile(paths[0])
	if !bytes.Contains(data, []byte(`"Success": false`)) {
		t.Fatal(string(data))
	}
	info, _ := os.Stat(strings.TrimSuffix(paths[0], ".json") + ".log")
	if info.Mode().Perm() != 0600 {
		t.Fatal("log not private")
	}
}

func TestLaravelFrontendFailureStopsBeforeApplicationChanges(t *testing.T) {
	for _, order := range []string{config.BuildFrontendFirst, config.BuildComposerFirst} {
		for _, failed := range []string{"npm ci", "npm run build"} {
			t.Run(order+"/"+failed, func(t *testing.T) {
				h, r, out, a := fixture(t)
				a.BuildOrder = order
				if _, err := h.Register(a, nil); err != nil {
					t.Fatal(err)
				}
				r.fail = func(c Command) error {
					if c.Name == "runuser" && strings.Contains(strings.Join(c.Args, " "), failed) {
						return testExit(8)
					}
					return nil
				}
				if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil {
					t.Fatal("frontend failure reported success")
				}
				for _, c := range r.calls {
					args := strings.Join(c.Args, " ")
					if c.Name == "runuser" && (strings.Contains(args, "artisan ") || (order == config.BuildFrontendFirst || failed == "npm ci") && strings.Contains(args, "composer install")) {
						t.Fatalf("PHP deployment continued after frontend failure: %s", args)
					}
				}
				if strings.Contains(out.String(), "Deployed app") {
					t.Fatal("false success printed")
				}
			})
		}
	}
}

func TestComposerFirstFailureStopsBeforeBuild(t *testing.T) {
	h, r, out, a := fixture(t)
	a.BuildOrder = config.BuildComposerFirst
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	r.fail = func(c Command) error {
		if c.Name == "runuser" && strings.Contains(strings.Join(c.Args, " "), "composer install") {
			return testExit(7)
		}
		return nil
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil {
		t.Fatal("dependency failure reported success")
	}
	for _, c := range r.calls {
		args := strings.Join(c.Args, " ")
		if c.Name == "runuser" && (strings.Contains(args, "npm run build") || strings.Contains(args, "artisan ")) {
			t.Fatalf("deployment continued after Composer failed: %s", args)
		}
	}
	if strings.Contains(out.String(), "Deployed app") {
		t.Fatal("false success printed")
	}
}

func TestDeploymentGivesLaravelAppsTheirOwnRedisDatabases(t *testing.T) {
	h, r, out, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	// An app registered without a pair gets one on its next deployment, and
	// values edited by hand are set back.
	registry, err := ports.Load(h.Manager.RegistryPath())
	if err != nil {
		t.Fatal(err)
	}
	registry.Redis = nil
	if err := registry.Save(h.Manager.RegistryPath()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.Directory, ".env")
	if err := os.WriteFile(path, []byte("APP_KEY=existing\nREDIS_DB=0\nSESSION_DRIVER=redis\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r.fail = func(c Command) error {
		if args := strings.Join(c.Args, " "); strings.Contains(args, "npm ci") && !strings.Contains(args, "--dry-run") {
			return testExit(9)
		}
		return nil
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil || !strings.Contains(err.Error(), "npm ci") {
		t.Fatalf("expected the simulated npm failure: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "APP_KEY=existing\nREDIS_DB=10\nSESSION_DRIVER=redis\nREDIS_CACHE_DB=11\nREDIS_PREFIX=app-\n" {
		t.Fatalf("Redis values not set: %q %v", data, err)
	}
	if registry, err = ports.Load(h.Manager.RegistryPath()); err != nil {
		t.Fatal(err)
	}
	if database, ok := registry.RedisDatabase(a.Name); !ok || database != 10 {
		t.Fatalf("Redis databases not reserved: %d", database)
	}
	if !strings.Contains(out.String(), "REDIS_DB=10 REDIS_CACHE_DB=11 REDIS_PREFIX=app-") {
		t.Fatal("Redis change not reported")
	}
	r.calls = nil
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil {
		t.Fatal("expected the simulated npm failure")
	}
	for _, c := range r.calls {
		if slices.Contains(c.Args, "tee") {
			t.Fatal("unchanged .env rewritten")
		}
	}
	// Redis still configured with its default 16 databases stops the deployment.
	if err := h.write("/etc/redis/abr.conf", []byte("# Managed by abr\n"), 0640); err != nil {
		t.Fatal(err)
	}
	r.redisDatabases = "16"
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil || !strings.Contains(err.Error(), "npm ci") {
		t.Fatal("app within 16 Redis databases refused:", err)
	}
	registry.Redis = []ports.RedisDatabases{{App: a.Name, Database: 16}}
	if err := registry.Save(h.Manager.RegistryPath()); err != nil {
		t.Fatal(err)
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil || !strings.Contains(err.Error(), "run abr setup") {
		t.Fatalf("deployed beyond Redis databases: %v", err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "REDIS_DB=10\n") {
		t.Fatal(".env changed for databases Redis lacks")
	}
	r.redisDatabases = "1000"
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil || !strings.Contains(err.Error(), "npm ci") {
		t.Fatalf("expected the simulated npm failure: %v", err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "REDIS_DB=16\nSESSION_DRIVER=redis\nREDIS_CACHE_DB=17\n") {
		t.Fatalf("Redis values not updated: %q", data)
	}
}

func TestDeploymentBuildsAndCachesBeforeMigrating(t *testing.T) {
	for _, order := range []string{"", config.BuildFrontendFirst, config.BuildComposerFirst} {
		t.Run(order, func(t *testing.T) {
			h, r, _, a := fixture(t)
			a.BuildOrder = order
			if _, err := h.Register(a, nil); err != nil {
				t.Fatal(err)
			}
			// Stop at the migration to inspect the build sequence without
			// simulating an active FPM socket.
			r.fail = func(c Command) error {
				if strings.Contains(strings.Join(c.Args, " "), "artisan migrate --force") {
					return testExit(9)
				}
				return nil
			}
			if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil {
				t.Fatal("expected the simulated migration failure")
			}
			npmCI, npmBuild, composer, configClear, optimize, migrate := -1, -1, -1, -1, -1, -1
			for i, c := range r.calls {
				args := strings.Join(c.Args, " ")
				if strings.Contains(args, "npm ci") {
					npmCI = i
				}
				if strings.Contains(args, "npm run build") {
					npmBuild = i
				}
				if strings.Contains(args, "composer install") {
					composer = i
				}
				if strings.Contains(args, "artisan config:clear") {
					configClear = i
				}
				if strings.Contains(args, "artisan migrate --force") {
					migrate = i
				}
				if strings.Contains(args, "artisan optimize ") {
					optimize = i
				}
			}
			// The release is built and cached while the old one serves, so only
			// migrations run behind the maintenance page.
			if npmCI < 0 || npmBuild <= npmCI || composer <= npmCI || configClear <= npmBuild || configClear <= composer || optimize <= configClear || migrate <= optimize {
				t.Fatalf("unsafe first-deploy order: npm ci=%d build=%d composer=%d config=%d optimize=%d migrate=%d", npmCI, npmBuild, composer, configClear, optimize, migrate)
			}
			if (order == config.BuildComposerFirst) != (composer < npmBuild) {
				t.Fatalf("build order %q not honored: build=%d composer=%d", order, npmBuild, composer)
			}
		})
	}
}

func TestStopUnitSkipsNeverStartedService(t *testing.T) {
	h, r, _, _ := fixture(t)
	r.fail = func(c Command) error {
		if c.Name == "systemctl" && c.Args[0] == "stop" {
			return testExit(5)
		}
		return nil
	}
	h.Runner = inactiveRunner{r}
	if err := h.stopUnit("abr-app-scheduler.service"); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.calls {
		if c.Name == "systemctl" && c.Args[0] == "stop" {
			t.Fatal("attempted to stop a never-started unit")
		}
	}
}

func TestSchedulerTimerStopsBeforeItsJob(t *testing.T) {
	units := stopUnits([]string{"abr-app-scheduler.timer", "abr-app-queue@1.service"})
	if len(units) != 3 || units[0] != "abr-app-scheduler.timer" {
		t.Fatalf("timer can start a job during shutdown: %v", units)
	}
}

func TestOctaneCannotDownloadAnAppLocalRoadRunner(t *testing.T) {
	h, r, _, a := fixture(t)
	a.Web.Driver = "octane"
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.Enable(a.Name); err == nil || !strings.Contains(err.Error(), "shared RoadRunner") {
		t.Fatalf("missing shared executable was accepted: %v", err)
	}
	for _, c := range r.calls {
		if c.Name == "systemctl" && slices.Contains(c.Args, "--now") {
			t.Fatal("started Octane, which could download an app-local binary")
		}
	}
}

type inactiveRunner struct{ *fakeRunner }

func (r inactiveRunner) Run(c Command) ([]byte, error) {
	if c.Name == "systemctl" && slices.Contains(c.Args, "--property=ActiveState") {
		r.calls = append(r.calls, c)
		return []byte("inactive\n"), nil
	}
	return r.fakeRunner.Run(c)
}

func TestDryRunNeverExecutesOrWrites(t *testing.T) {
	h, r, out, a := fixture(t)
	h.DryRun = true
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 0 {
		t.Fatal("dry-run executed commands")
	}
	if _, err := os.Stat(h.Manager.ConfigPath); !os.IsNotExist(err) {
		t.Fatal("dry-run saved config")
	}
	if err := h.Setup(SetupOptions{Hostname: "my-vps", RoadRunnerVersion: DefaultRoadRunnerVersion}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Redis") && !strings.Contains(out.String(), "redis-server") {
		t.Fatal("default Redis missing")
	}
	if len(r.calls) != 0 {
		t.Fatal("setup preview executed commands")
	}
	if _, err := os.Stat(h.Manager.StateDir); !os.IsNotExist(err) {
		t.Fatal("preview created state")
	}
}

func TestPrivateRunnerDoesNotPrintInputOrErrors(t *testing.T) {
	var out bytes.Buffer
	r := ExecRunner{Output: &out}
	_, err := r.Run(Command{Name: "sh", Args: []string{"-c", "cat; exit 7"}, Input: []byte("example-secret"), Private: true})
	if err == nil || out.Len() != 0 || strings.Contains(err.Error(), "example-secret") {
		t.Fatal("private command leaked output")
	}
}

func TestRunnerKeepsDiagnosticsOutOfQueryResults(t *testing.T) {
	var out bytes.Buffer
	r := ExecRunner{Output: &out}
	data, err := r.Run(Command{Name: "sh", Args: []string{"-c", "printf '0\\n'; printf 'diagnostic warning\\n' >&2"}, Private: true})
	if err != nil || string(data) != "0\n" || out.Len() != 0 {
		t.Fatalf("diagnostic polluted query: %q %v", data, err)
	}
	h, runner, _, a := fixture(t)
	_, err = h.asUser(a, map[string]string{"APP_ENV": "production"}, true, "git", "status", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(runner.calls[0].Args, " "), "env -i HOME=") {
		t.Fatal("app command inherited root environment")
	}
}

func TestProjectEnvSymlinkCannotChangeOutsidePermissions(t *testing.T) {
	h, _, _, a := fixture(t)
	outside := filepath.Join(h.root, "outside")
	if err := os.WriteFile(outside, []byte("unchanged"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(a.Directory, ".env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(a.Directory, ".env")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Register(a, nil); err == nil {
		t.Fatal("accepted secret symlink")
	}
	info, err := os.Stat(outside)
	if err != nil || info.Mode().Perm() != 0644 {
		t.Fatal("changed symlink target")
	}
}

func TestRoadRunnerDigestAndArchiveEntryValidation(t *testing.T) {
	makeArchive := func(name string, kind byte) []byte {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		tr := tar.NewWriter(gz)
		data := make([]byte, 64)
		copy(data, "\x7fELF")
		data[4], data[5], data[18] = 2, 1, 62
		if kind != tar.TypeReg {
			data = nil
		}
		if err := tr.WriteHeader(&tar.Header{Name: name, Typeflag: kind, Size: int64(len(data)), Mode: 0755, Linkname: "/etc/passwd"}); err != nil {
			t.Fatal(err)
		}
		_, _ = tr.Write(data)
		_ = tr.Close()
		_ = gz.Close()
		return b.Bytes()
	}
	archive := makeArchive("release/rr", tar.TypeReg)
	sum := sha256.Sum256(archive)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if binary, err := verifiedRoadRunner(archive, digest); err != nil || !bytes.HasPrefix(binary, []byte("\x7fELF")) {
		t.Fatalf("%v", err)
	}
	if _, err := verifiedRoadRunner(archive, "sha256:bad"); err == nil {
		t.Fatal("bad digest accepted")
	}
	archive = makeArchive("rr", tar.TypeSymlink)
	sum = sha256.Sum256(archive)
	if _, err := verifiedRoadRunner(archive, "sha256:"+hex.EncodeToString(sum[:])); err == nil {
		t.Fatal("archive symlink accepted")
	}
}

func TestFPMReadyChecksActualSocket(t *testing.T) {
	h, _, _, a := fixture(t)
	short, err := os.MkdirTemp("", "abr-socket-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	// Unix socket paths have a small platform-dependent maximum length.
	h.root = short
	path := h.path("/run/php/abr-app.sock")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := h.ready(a, ports.Empty(), manifest{FPM: true}); err != nil {
		t.Fatal(err)
	}
}

func TestDeploymentInstallsComposerFirstWithoutVendor(t *testing.T) {
	h, r, _, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	// A fresh clone or restore has no vendor; frontend builds may import from it.
	if err := os.RemoveAll(filepath.Join(a.Directory, "vendor")); err != nil {
		t.Fatal(err)
	}
	r.fail = func(c Command) error {
		if strings.Contains(strings.Join(c.Args, " "), "artisan optimize ") {
			return testExit(9)
		}
		return nil
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil {
		t.Fatal("expected the simulated cache clear failure")
	}
	npmBuild, packages, scripts := -1, -1, -1
	for i, c := range r.calls {
		args := strings.Join(c.Args, " ")
		if strings.Contains(args, "npm run build") {
			npmBuild = i
		}
		if strings.Contains(args, "composer install --no-dev --no-scripts") {
			packages = i
		} else if strings.Contains(args, "composer install --no-dev --optimize-autoloader") {
			scripts = i
		}
	}
	// Packages exist for the build; scripts that may need built assets run after it.
	if packages < 0 || npmBuild < packages || scripts < npmBuild {
		t.Fatalf("unsafe build order without vendor: packages=%d build=%d scripts=%d", packages, npmBuild, scripts)
	}
	if !strings.Contains(h.Output.(*bytes.Buffer).String(), "No vendor directory yet") {
		t.Fatal("changed build order was not explained")
	}
}

func TestDeploymentCommandErrorPointsAtTheLog(t *testing.T) {
	a := config.App{Name: "shop", User: "abr-shop", Directory: "/srv/apps/shop"}
	err := deploymentCommandError(a, "npm", []string{"run", "build"}, errors.New("exit status 1"))
	if !strings.Contains(err.Error(), "npm run build as abr-shop") || !strings.Contains(err.Error(), "deployment log") || strings.Contains(err.Error(), "runuser") {
		t.Fatal("unexpected build failure message", err)
	}
}

func TestHealthCheckReachesThisServerForAppHostnames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "www.shop.example.invalid:"+strings.Split(r.Host, ":")[1] {
			w.WriteHeader(http.StatusMisdirectedRequest)
		}
	}))
	defer server.Close()
	port := server.URL[strings.LastIndex(server.URL, ":")+1:]
	h := Host{Output: &bytes.Buffer{}}
	// The hostname does not resolve; only this server can answer for it.
	a := config.App{Domain: "shop.example.invalid", Aliases: []string{"www.shop.example.invalid"}, HealthCheck: "http://www.shop.example.invalid:" + port + "/up"}
	if err := h.deploymentHealth(a); err != nil {
		t.Fatal("app hostname was not checked on this server", err)
	}
	a.Aliases = nil
	if err := h.deploymentHealth(a); err == nil {
		t.Fatal("another site's hostname was sent to this server")
	}
}

func TestGroupDeploymentStopsAtFirstFailureAndSummarizes(t *testing.T) {
	h, r, out, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	b := a
	b.Name, b.User, b.Directory, b.Domain = "zeta", "abr-zeta", filepath.Join(h.AppsDir, "zeta"), "zeta.localhost"
	if _, err := h.Manager.Register(b, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.Manager.CreateGroup("shop", []string{"app", "zeta"}, true); err != nil {
		t.Fatal(err)
	}
	if err := h.Deploy([]string{"app"}, DeployOptions{Group: "shop"}); err == nil {
		t.Fatal("group deploy accepted apps as well")
	}
	r.fail = func(c Command) error {
		if c.Name == "runuser" && strings.Contains(strings.Join(c.Args, " "), "composer install") {
			return testExit(7)
		}
		return nil
	}
	err := h.Deploy(nil, DeployOptions{Group: "shop", NoPull: true})
	if err == nil || !strings.Contains(err.Error(), "composer install") || !strings.Contains(err.Error(), "not deployed: zeta") {
		t.Fatalf("group did not stop at the failed app: %v", err)
	}
	for _, c := range r.calls {
		if c.Dir == b.Directory {
			t.Fatal("app after the failure was deployed", c)
		}
	}
	if !regexp.MustCompile(`app\s+failed`).MatchString(out.String()) || !regexp.MustCompile(`zeta\s+skipped`).MatchString(out.String()) {
		t.Fatal("summary lacks each app's result", out.String())
	}
}

func TestDeploymentClearsLaravelCacheAfterRestart(t *testing.T) {
	h, _, out, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	h.DryRun = true
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
		t.Fatal(err)
	}
	log := out.String()
	restart := strings.LastIndex(log, "systemctl ")
	clear := strings.LastIndex(log, "artisan cache:clear")
	done := strings.Index(log, "Deployment preview complete")
	if restart < 0 || clear < restart || done < clear {
		t.Fatalf("cache not cleared after the new release started: restart=%d clear=%d done=%d\n%s", restart, clear, done, log)
	}
}

func TestDeploymentHistoryKeepsRecentRuns(t *testing.T) {
	h, r, _, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	directory := h.path(filepath.Join(h.Manager.StateDir, "deployments", a.Name))
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	for i := range deploymentHistoryKeep + 10 {
		stamp := time.Date(2020, 1, 1, 0, 0, 0, i, time.UTC).Format("20060102T150405.000000000Z")
		for _, suffix := range []string{".log", ".json"} {
			if err := os.WriteFile(filepath.Join(directory, stamp+suffix), []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	stamps := []string{"npm.installed", "composer.installed", "notes.txt"}
	for _, name := range stamps {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Failed deployments are recorded and pruned like successful ones.
	r.fail = func(c Command) error {
		if strings.Contains(strings.Join(c.Args, " "), "artisan optimize ") {
			return testExit(1)
		}
		return nil
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err == nil {
		t.Fatal("failed optimize reported success")
	}
	logs, _ := filepath.Glob(filepath.Join(directory, "*.log"))
	records, _ := filepath.Glob(filepath.Join(directory, "*.json"))
	if len(logs) != deploymentHistoryKeep || len(records) != deploymentHistoryKeep {
		t.Fatalf("kept %d logs and %d records, want %d each", len(logs), len(records), deploymentHistoryKeep)
	}
	slices.Sort(records)
	if data, err := os.ReadFile(records[len(records)-1]); err != nil || !bytes.Contains(data, []byte(`"Success": false`)) {
		t.Fatalf("newest deployment record missing: %v", err)
	}
	if data, err := os.ReadFile(records[0]); err != nil || string(data) != "old" {
		t.Fatalf("pruning removed the wrong records: %q %v", data, err)
	}
	for _, name := range stamps {
		if _, err := os.Stat(filepath.Join(directory, name)); err != nil {
			t.Fatalf("pruning removed %s: %v", name, err)
		}
	}
}

// userCommand returns the program and arguments a runuser command runs.
func userCommand(args []string) (string, []string) {
	for i, arg := range args {
		if arg == "/usr/bin/setpriv" && i+3 < len(args) {
			return args[i+3], args[i+4:]
		}
	}
	return "", nil
}

// releaseCommand emulates the file and Git commands that build releases, so
// deployments in tests create, switch and delete real release directories.
func (r *fakeRunner) releaseCommand(c Command) ([]byte, bool, error) {
	program, args := userCommand(c.Args)
	if !strings.Contains(c.Dir, string(filepath.Separator)+"apps"+string(filepath.Separator)) {
		return nil, false, nil
	}
	at := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(c.Dir, path)
	}
	operands := func(args []string) []string {
		if i := slices.Index(args, "--"); i >= 0 {
			return args[i+1:]
		}
		return args
	}
	switch program {
	case "git":
		if len(args) > 2 && args[0] == "-c" {
			args = args[2:]
		}
		switch {
		case len(args) > 2 && args[0] == "worktree" && args[1] == "add":
			// The checkout is the commit until it is retired; tests edit it.
			if !r.bare {
				r.tracked = snapshot(c.Dir, r.ignored)
			}
			target := at(args[len(args)-2])
			for name, data := range r.tracked {
				path := filepath.Join(target, name)
				if strings.HasSuffix(name, "/") {
					if err := os.MkdirAll(path, 0755); err != nil {
						return nil, true, err
					}
					continue
				}
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					return nil, true, err
				}
				if err := os.WriteFile(path, data, 0644); err != nil {
					return nil, true, err
				}
			}
			return nil, true, os.MkdirAll(target, 0755)
		case len(args) > 1 && args[0] == "worktree" && args[1] == "prune", len(args) > 0 && args[0] == "update-ref":
			return nil, true, nil
		case len(args) > 2 && args[0] == "config" && args[1] == "core.bare":
			r.bare = args[2] == "true"
			return nil, true, nil
		case len(args) > 2 && args[0] == "config" && args[1] == "--get" && args[2] == "core.bare":
			if r.bare {
				return []byte("true\n"), true, nil
			}
			return nil, true, testExit(1)
		case len(args) > 0 && args[0] == "ls-tree" && slices.Contains(args, "--"):
			return nil, true, nil
		case len(args) > 0 && args[0] == "ls-tree" && !slices.Contains(args, "-r"):
			if r.tracked == nil {
				r.tracked = snapshot(c.Dir, r.ignored)
			}
			top := map[string]bool{}
			for name := range r.tracked {
				first, _, _ := strings.Cut(name, "/")
				top[first] = true
			}
			return []byte(strings.Join(slices.Sorted(maps.Keys(top)), "\x00")), true, nil
		case len(args) > 0 && args[0] == "status" && slices.Contains(args, "--untracked-files=all"):
			var entries []string
			if r.dirty {
				entries = append(entries, " M tracked-file")
			}
			if slices.Contains(args, "--ignored=matching") {
				for _, path := range r.ignored {
					entries = append(entries, "!! "+path)
				}
			}
			return []byte(strings.Join(entries, "\x00")), true, nil
		}
	case "php8.5", "/usr/bin/php8.5":
		if len(args) > 1 && args[1] == "migrate:status" {
			if r.noMigrations {
				return nil, true, nil
			}
			return nil, true, testExit(64)
		}
	case "mkdir":
		for _, path := range operands(args) {
			if err := os.MkdirAll(at(path), 0755); err != nil {
				return nil, true, err
			}
		}
		return nil, true, nil
	case "rm":
		for _, path := range operands(args) {
			if err := os.RemoveAll(at(path)); err != nil {
				return nil, true, err
			}
		}
		return nil, true, nil
	case "ln":
		paths := operands(args)
		if err := os.Remove(at(paths[1])); err != nil && !os.IsNotExist(err) {
			return nil, true, err
		}
		return nil, true, os.Symlink(paths[0], at(paths[1]))
	case "mv":
		paths := operands(args)
		if slices.Contains(args, "-T") && len(paths) == 2 {
			return nil, true, os.Rename(at(paths[0]), at(paths[1]))
		}
	case "cp":
		paths := operands(args)
		if slices.Contains(args, "--parents") {
			destination := paths[len(paths)-1]
			for _, path := range paths[:len(paths)-1] {
				if err := copyTree(at(path), filepath.Join(at(destination), path)); err != nil {
					return nil, true, err
				}
			}
			return nil, true, nil
		}
		return nil, true, copyTree(at(paths[0]), at(paths[1]))
	}
	return nil, false, nil
}

// snapshot records a checkout's committed files: all but dependencies,
// secrets, releases and ignored paths. Directory names end in a slash.
func snapshot(root string, ignored []string) map[string][]byte {
	files := map[string][]byte{}
	filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, skip := range ignored {
			if filepath.ToSlash(rel) == strings.TrimSuffix(skip, "/") {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		first, _, _ := strings.Cut(rel, string(filepath.Separator))
		if slices.Contains([]string{"vendor", "node_modules", ".env", ".git", "releases", "current", ".abr-current"}, first) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			files[filepath.ToSlash(rel)+"/"] = nil
			return nil
		}
		if entry.Type().IsRegular() {
			files[filepath.ToSlash(rel)], _ = os.ReadFile(path)
		}
		return nil
	})
	return files
}

func copyTree(source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
			return err
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		return os.WriteFile(destination, data, info.Mode().Perm())
	}
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(source, path)
		target := filepath.Join(destination, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0644)
	})
}
