package services

import (
	"bufio"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/fcgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"abr/internal/config"
	"abr/internal/ports"
)

// Recent Caddy releases flush compressed SSE responses immediately. Ensure an
// event arrives while the upstream is still running, rather than at its EOF.
func TestCaddyStreaming(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("Caddy is not installed")
	}
	for _, kind := range []string{"octane", "nuxt"} {
		t.Run(kind, func(t *testing.T) {
			release := make(chan struct{})
			event := "data: " + strings.Repeat("streaming fixture ", 64) + "\n"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, event+"\n")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			defer upstream.Close()
			defer close(release)
			_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
			upstreamPort, _ := strconv.Atoi(port)
			a := config.App{Name: "app", User: "abr-app", Directory: t.TempDir(), Type: "laravel", Domain: "app.test"}
			purpose := "octane-http"
			if kind == "nuxt" {
				a.Type, purpose = "nuxt", "nuxt-http"
			} else {
				a.Web.Driver = "octane"
			}
			r := ports.Empty()
			for i, endpoint := range a.Endpoints() {
				endpointPort := upstreamPort + i + 1
				if endpoint == purpose {
					endpointPort = upstreamPort
				}
				r.Assignments = append(r.Assignments, ports.Assignment{App: a.Name, Purpose: endpoint, Port: endpointPort})
			}
			address := startCaddyFixture(t, caddy, a, r)
			// Go's transport requests gzip and decodes it transparently.
			client := &http.Client{Timeout: 2 * time.Second}
			response, err := client.Get("http://" + address + "/events")
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK || !response.Uncompressed {
				t.Fatalf("expected compressed SSE response: status=%d uncompressed=%v", response.StatusCode, response.Uncompressed)
			}
			line, err := bufio.NewReader(response.Body).ReadString('\n')
			if err != nil || line != event {
				t.Fatalf("event did not arrive before upstream EOF: %v", err)
			}
		})
	}
}

// Exercise the actual header middleware with Caddy's own Via header and headers
// supplied by an upstream. All listeners and files belong to disposable fixtures.
func TestCaddyProxyHeaders(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("Caddy is not installed")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "fixture-server")
		w.Header().Set("Via", "1.1 fixture-proxy")
		w.Header().Set("X-Powered-By", "fixture-runtime")
		w.Header().Set("Cache-Control", "no-cache, private")
		if r.URL.Path != "/" {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, "fixture response")
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
	upstreamPort, _ := strconv.Atoi(port)
	dir := t.TempDir()
	a := config.App{Name: "app", User: "abr-app", Directory: dir, Type: "nuxt", Domain: "app.test"}
	r := ports.Registry{Version: 1, Assignments: []ports.Assignment{{App: "app", Purpose: "nuxt-http", Port: upstreamPort}}}
	address := startCaddyFixture(t, caddy, a, r)
	client := &http.Client{Timeout: time.Second}
	for _, test := range []struct {
		path string
		code int
	}{{"/", 200}, {"/missing-page", 404}, {"/_nuxt/missing-AbCd1234.css", 404}} {
		response, err := client.Get("http://" + address + test.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != test.code {
			t.Fatalf("%s: status %d; want %d", test.path, response.StatusCode, test.code)
		}
		for _, name := range []string{"Server", "Via", "X-Powered-By"} {
			if values := response.Header.Values(name); len(values) > 0 {
				t.Errorf("%s: leaked %s: %v", test.path, name, values)
			}
		}
		if test.path == "/" && response.Header.Get("Cache-Control") != "no-cache, private" {
			t.Fatal("changed the application's cache policy")
		}
	}
}

// Replacements are old/new pairs applied to the rendered site, e.g. a test socket.
func startCaddyFixture(t *testing.T, caddy string, a config.App, r ports.Registry, replacements ...string) string {
	t.Helper()
	dir := t.TempDir()
	plan, err := Render(a, r, "../../templates", dir, false)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	var site string
	for _, file := range plan.Files {
		if strings.HasSuffix(file.Path, ".caddy") {
			// Test the managed serving block over loopback HTTP, without issuing
			// certificates or binding the production HTTP/HTTPS ports.
			site, _, _ = strings.Cut(string(file.Data), "# Explicit HTTP routes")
			site = strings.Replace(site, "app.test {", "http://"+address+" {", 1)
			if len(replacements) > 0 {
				site = strings.NewReplacer(replacements...).Replace(site)
			}
		}
	}
	path := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(path, []byte("{\n admin off\n auto_https off\n}\n"+site), 0600); err != nil {
		t.Fatal(err)
	}
	// Production formats generated files before validating and loading them.
	if output, err := exec.Command(caddy, "fmt", "--overwrite", path).CombinedOutput(); err != nil {
		t.Fatalf("Caddy could not format fixture: %v\n%s", err, output)
	}
	cmd := exec.Command(caddy, "run", "--config", path, "--adapter", "caddyfile")
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := client.Get("http://" + address + "/.git")
		if err == nil {
			_ = response.Body.Close()
			return address
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// PHP-FPM must only execute Laravel's front controller. A FastCGI fixture
// reports which script Caddy asked it to run.
func TestCaddyFrontController(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("Caddy is not installed")
	}
	socketDirectory, err := os.MkdirTemp("", "abr-fpm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDirectory) })
	socket := filepath.Join(socketDirectory, "fpm.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		_ = fcgi.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, fcgi.ProcessEnv(r)["SCRIPT_FILENAME"])
		}))
	}()
	a := config.App{Name: "app", User: "abr-app", Directory: t.TempDir(), Type: "laravel", Domain: "app.test", Web: config.Web{Driver: "fpm"}}
	root := filepath.Join(a.Directory, "public")
	for _, name := range []string{"index.php", "storage/upload.php", "storage/upload.PHP", "uploads/index.php", "robots.txt"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("public fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	address := startCaddyFixture(t, caddy, a, ports.Empty(), "unix//run/php/abr-app.sock", "unix/"+socket)
	client := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	front := filepath.Join(root, "index.php")
	for _, path := range []string{"/", "/route", "/index.php", "/index.php/route", "/storage/upload.php", "/storage/upload.PHP", "/storage/upload.php/extra", "/storage/missing.php", "/uploads/", "/uploads", "/uploads/index.php"} {
		response, err := client.Get("http://" + address + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK || string(body) != front {
			t.Fatalf("%s: status=%d script=%q; want only %s", path, response.StatusCode, body, front)
		}
	}
	response, err := client.Get("http://" + address + "/robots.txt")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "public fixture" {
		t.Fatalf("static file was not served directly: status=%d body=%q", response.StatusCode, body)
	}
}

func TestCaddyStaticCaching(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("Caddy is not installed")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if strings.Contains(r.URL.Path, "missing") {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, "dynamic response")
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
	upstreamPort, _ := strconv.Atoi(port)
	for _, kind := range []string{"fpm", "octane", "nuxt"} {
		t.Run(kind, func(t *testing.T) {
			a := config.App{Name: "app", User: "abr-app", Directory: t.TempDir(), Type: "laravel", Domain: "app.test"}
			root, build := filepath.Join(a.Directory, "public"), "/build/assets"
			purpose := "octane-http"
			if kind == "nuxt" {
				a.Type = kind
				root, build, purpose = filepath.Join(a.Directory, ".output/public"), "/_nuxt", "nuxt-http"
			} else {
				a.Web.Driver = kind
			}
			r := ports.Empty()
			for _, endpoint := range a.Endpoints() {
				endpointPort := upstreamPort
				if endpoint != purpose {
					endpointPort++
				}
				r.Assignments = append(r.Assignments, ports.Assignment{App: a.Name, Purpose: endpoint, Port: endpointPort})
			}
			write := func(path string) {
				t.Helper()
				path = filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("public image fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			const month = "public, max-age=2592000"
			const year = "public, max-age=31536000, immutable"
			paths := map[string]string{}
			for _, ext := range []string{"css", "js", "mjs", "cjs", "woff", "woff2", "ttf", "otf", "eot", "ttc", "sfnt", "png", "jpg", "jpeg", "gif", "avif", "webp", "svg", "svgz", "ico", "bmp", "tif", "tiff", "apng", "jxl", "heic", "heif", "PNG", "CSS", "WOFF2"} {
				for _, prefix := range []string{"/assets", "/vendor/livewire", "/long-directory/nested-directory", build} {
					for _, name := range []string{"plain", "logo-AbCd1234", "8ea5922c", "AbCdEfGh", "logo.8ea5922c", "8ea5922c/logo", "550e8400-e29b-41d4-a716-446655440000"} {
						path := prefix + "/" + name + "." + ext
						write(path)
						cache := year
						if name == "plain" {
							cache = month
							paths[path+"?"] = month
						}
						paths[path] = cache
						paths[path+"?id=8ea5922c"] = year
					}
				}
			}
			for _, path := range []string{"/vendor/livewire/livewire.min.js", "/css/stylesheet.css", "/js/application.js", "/fonts/regular-font.woff2"} {
				write(path)
				paths[path] = month
				paths[path+"?id=8ea5922c"] = year
				paths[path+"?v="] = year
			}
			for _, ext := range []string{"json", "xml", "txt", "csv", "pdf", "map", "webmanifest", "wasm", "mp4", "webm", "mp3", "ogg", "wav", "zip", "JSON", "XML"} {
				for _, prefix := range []string{"/data", build} {
					plain, hashed := prefix+"/plain."+ext, prefix+"/data-8ea5922c."+ext
					write(plain)
					write(hashed)
					paths[plain] = "no-cache"
					paths[plain+"?v=1"] = month
					paths[hashed] = month
				}
			}
			// Service worker entry scripts always revalidate, even with a query;
			// hashed Workbox runtime files stay immutable.
			for _, path := range []string{"/sw.js", "/service-worker.js", "/nested/app/sw.js", build + "/service-worker.js"} {
				write(path)
				paths[path] = "no-cache"
				paths[path+"?v=8ea5922c"] = "no-cache"
			}
			write("/workbox-f2d0f07d.js")
			paths["/workbox-f2d0f07d.js"] = year
			write("/not-sw.js")
			paths["/not-sw.js"] = month
			// Existing HTML/PHP paths must not gain public caching from a query.
			write("/page.html")
			write("/page-8ea5922c.html")
			write("/index.php")
			write("/.git/logo.png")
			write("/.env.logo.png")
			if kind != "nuxt" {
				storage := filepath.Join(a.Directory, "storage/app/public")
				if err := os.MkdirAll(storage, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(storage, filepath.Join(root, "storage")); err != nil {
					t.Fatal(err)
				}
				write("/storage/upload.png")
				paths["/storage/upload.png"] = month
				paths["/storage/upload.png?rev=2"] = year
			}
			address := startCaddyFixture(t, caddy, a, r)
			client := &http.Client{Timeout: time.Second}
			request := func(method, path string, headers map[string]string) *http.Response {
				t.Helper()
				req, err := http.NewRequest(method, "http://"+address+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				for key, value := range headers {
					req.Header.Set(key, value)
				}
				response, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = response.Body.Close() })
				return response
			}
			for path, cache := range paths {
				for _, method := range []string{"GET", "HEAD"} {
					response := request(method, path, nil)
					if response.StatusCode != 200 || response.Header.Get("Cache-Control") != cache {
						t.Fatalf("%s %s: status=%d cache=%q; want %q", method, path, response.StatusCode, response.Header.Get("Cache-Control"), cache)
					}
					if method == "GET" {
						body, _ := io.ReadAll(response.Body)
						if string(body) != "public image fixture" {
							t.Fatalf("image was sent to an application worker: %s", path)
						}
					}
					_ = response.Body.Close()
				}
			}
			for _, path := range []string{"/assets/plain.png", "/vendor/livewire/livewire.min.js?id=8ea5922c", "/assets/logo-AbCd1234.woff2", "/data/plain.json?v=1", "/data/plain.xml", "/sw.js"} {
				etag := request("HEAD", path, nil).Header.Get("Etag")
				if etag == "" {
					t.Fatal("static response has no ETag", path)
				}
				for _, test := range []struct {
					headers map[string]string
					status  int
				}{{map[string]string{"If-None-Match": etag}, 304}, {map[string]string{"Range": "bytes=0-3"}, 206}} {
					response := request("GET", path, test.headers)
					if response.StatusCode != test.status || response.Header.Get("Cache-Control") != paths[path] {
						t.Fatal("conditional/partial static response lost caching", path, response.StatusCode, response.Header)
					}
				}
			}
			for _, path := range []string{build + "/missing-AbCd1234.png", build + "/missing.js?id=8ea5922c", build + "/missing.json?v=1", "/.git/logo.png", "/.env.logo.png?id=8ea5922c"} {
				response := request("GET", path, nil)
				if response.StatusCode != 404 || response.Header.Get("Cache-Control") != "" {
					t.Fatal("missing or private image was publicly cached", path, response.StatusCode, response.Header)
				}
			}
			for _, path := range []string{"/dynamic.png", "/missing.png", "/missing.js?id=8ea5922c", "/api.json?v=1", "/api.xml?v=1", "/missing/sw.js", "/missing/service-worker.js?v=1", "/page.html?v=1", "/page-8ea5922c.html?v=1", "/index.php?v=1", "/?v=1"} {
				response := request("GET", path, nil)
				if strings.Contains(response.Header.Get("Cache-Control"), "public") || (kind != "fpm" && response.Header.Get("Cache-Control") != "private, no-store") {
					t.Fatal("dynamic image cache policy was overwritten", path, response.Header)
				}
			}
			for _, path := range []string{"/assets/plain.png", "/vendor/livewire/livewire.min.js?id=8ea5922c", "/data/plain.json?v=1", build + "/logo-AbCd1234.css"} {
				response := request("POST", path, nil)
				if strings.Contains(response.Header.Get("Cache-Control"), "public") {
					t.Fatal("non-read static request was publicly cached", path)
				}
			}
		})
	}
}

func TestRenderAllComponents(t *testing.T) {
	a := config.App{Name: "app", User: "abr-app", Directory: "/srv/apps/my app%", Type: "laravel", Domain: "app.test", Aliases: []string{"old.test"}, Domains: []string{"extra.test"},
		Embedding: config.Embedding{Paths: []string{"/banner.html", "/ads/*"}, Origins: []string{"*"}}, Web: config.Web{Driver: "octane"}, Queue: config.Queue{Workers: 2}, Scheduler: config.Component{Enabled: true}, Nightwatch: config.Component{Enabled: true}, InertiaSSR: config.Component{Enabled: true}}
	r := ports.Empty()
	if err := r.Ensure(a, config.Default().Ports, nil, func(int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	p, err := Render(a, r, "../../templates", "/var/lib/abr", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Units) != 6 || len(p.Files) != 8 {
		t.Fatalf("unexpected plan: %+v", p)
	}
	for _, f := range p.Files {
		text := string(f.Data)
		if strings.Contains(text, "{{") || strings.Contains(text, "Draft") {
			t.Fatalf("unrendered template %s", f.Path)
		}
		if strings.HasSuffix(f.Path, ".service") {
			for _, want := range []string{"User=abr-app\n", "NoNewPrivileges=true\n", "CapabilityBoundingSet=\n", "ProtectSystem=full\n", "ProtectHome=true\n", "PrivateTmp=true\n", "LockPersonality=true\n", "SystemCallArchitectures=native\n"} {
				if !strings.Contains(text, want) {
					t.Errorf("missing service protection %q in %s", want, f.Path)
				}
			}
		}
		if strings.HasSuffix(f.Path, ".caddy") {
			for _, want := range []string{"app.test, extra.test", "redir https://app.test{uri} 308", "reverse_proxy 127.0.0.1:10000"} {
				if !strings.Contains(text, want) {
					t.Errorf("missing %s in %s", want, text)
				}
			}
		}
		// Laravel's queue:restart, octane:stop and memory limits exit cleanly.
		if strings.HasSuffix(f.Path, ".service") && !strings.HasSuffix(f.Path, "scheduler.service") && !strings.Contains(text, "Restart=always\n") {
			t.Errorf("long-running service is not always restarted: %s", f.Path)
		}
		if strings.HasSuffix(f.Path, "octane.service") && (!strings.Contains(text, "WorkingDirectory=/srv/apps/my app%%\n") || !strings.Contains(text, "EnvironmentFile=/var/lib/abr/env/app.env\n") || !strings.Contains(text, "--rpc-host=127.0.0.1 --rpc-port=10001")) {
			t.Fatal(text)
		}
	}
	if p.Environment["NIGHTWATCH_INGEST_URI"] != "127.0.0.1:10003" || p.Environment["SSR_PORT"] != "10002" || p.Environment["APP_DEBUG"] != "false" || p.Environment["OCTANE_HTTPS"] != "true" {
		t.Fatalf("bad environment: %v", p.Environment)
	}
}

func TestNuxtAndFPMTemplates(t *testing.T) {
	for _, kind := range []string{"nuxt", "laravel"} {
		a := config.App{Name: "app", User: "abr-app", Directory: "/srv/apps/app", Type: kind, Domain: "app.test"}
		if kind == "laravel" {
			a.Web.Driver = "fpm"
		}
		r := ports.Empty()
		if err := r.Ensure(a, config.Default().Ports, nil, func(int) error { return nil }); err != nil {
			t.Fatal(err)
		}
		p, err := Render(a, r, "../../templates", "/var/lib/abr", false)
		if err != nil {
			t.Fatal(err)
		}
		if kind == "nuxt" && (len(r.Assignments) != 1 || len(p.Units) != 1 || p.FPM) {
			t.Fatalf("bad Nuxt plan: %+v", p)
		}
		if kind == "laravel" && (len(r.Assignments) != 0 || len(p.Units) != 0 || !p.FPM) {
			t.Fatalf("bad FPM plan: %+v", p)
		}
		for _, f := range p.Files {
			if strings.HasSuffix(f.Path, ".caddy") && (!strings.Contains(string(f.Data), "@private path /.env /.env.* /.git /.git/*") || !strings.Contains(string(f.Data), "handle @private {\n        respond 404")) {
				t.Fatal("private static files are not blocked", f.Path)
			}
			if strings.HasSuffix(f.Path, "nuxt.service") && (!strings.Contains(string(f.Data), "--max-old-space-size=512 --env-file-if-exists=.env .output/server/index.mjs") || !strings.Contains(string(f.Data), "\nLimitNOFILE=65536\n")) {
				t.Fatal(string(f.Data))
			}
			if strings.HasSuffix(f.Path, ".conf") && !strings.HasPrefix(string(f.Data), "; Managed by abr") {
				t.Fatal(string(f.Data))
			}
		}
	}
}

func TestTemplatesAreRequiredAndEditable(t *testing.T) {
	a := config.App{Name: "app", User: "abr-app", Directory: "/srv/apps/app", Type: "nuxt", Domain: "app.test"}
	r := ports.Empty()
	_ = r.Ensure(a, config.Default().Ports, nil, func(int) error { return nil })
	dir := t.TempDir()
	if _, err := Render(a, r, dir, t.TempDir(), false); err == nil {
		t.Fatal("missing templates accepted")
	}
	for _, name := range []string{"nuxt.service.tmpl", "caddy-site.caddy.tmpl"} {
		data, err := os.ReadFile(filepath.Join("../../templates", name))
		if err != nil {
			t.Fatal(err)
		}
		if name == "nuxt.service.tmpl" {
			data = append(data, []byte("\n# owner customization\n")...)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	p, err := Render(a, r, dir, t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(p.Files[len(p.Files)-1].Data), "owner customization") {
		t.Fatal("edits ignored")
	}
	a.Domain = "*.app.test"
	if _, err := Render(a, r, dir, t.TempDir(), false); err == nil {
		t.Fatal("wildcard domain accepted")
	}
}

func TestCanonicalRedirectsPreserveURIAndLeaveSubdomainAppsSeparate(t *testing.T) {
	for _, preference := range []string{config.CanonicalWWW, config.CanonicalNonWWW} {
		t.Run(preference, func(t *testing.T) {
			a, err := (config.App{Name: "site", User: "abr-site", Directory: "/srv/apps/site", Type: "laravel", Domain: "example.com", Web: config.Web{Driver: "fpm"}}).WithCanonicalHost(preference)
			if err != nil {
				t.Fatal(err)
			}
			api := config.App{Name: "api", User: "abr-api", Directory: "/srv/apps/api", Type: "laravel", Domain: "api.example.com", Web: config.Web{Driver: "fpm"}}
			for _, app := range []config.App{a, api} {
				plan, err := Render(app, ports.Empty(), "../../templates", t.TempDir(), false)
				if err != nil {
					t.Fatal(err)
				}
				for _, file := range plan.Files {
					if !strings.HasSuffix(file.Path, ".caddy") {
						continue
					}
					text := string(file.Data)
					if !strings.Contains(text, "redir https://{host}{uri} 308") || strings.Contains(text, "permanent") {
						t.Fatal("HTTP redirect does not preserve request method")
					}
					if app.Name == "site" {
						if !strings.Contains(text, a.Aliases[0]+" {") || !strings.Contains(text, "http://"+a.Aliases[0]+" {") || !strings.Contains(text, "redir https://"+a.Domain+"{uri} 308") || strings.Contains(text, api.Domain) {
							t.Fatalf("invalid canonical routing: %s", text)
						}
					} else if !strings.Contains(text, "api.example.com {") || strings.Contains(text, "www.") || strings.Contains(text, "redir https://example.com") {
						t.Fatalf("subdomain inherited another app's redirects: %s", text)
					}
				}
			}
		})
	}
}

// Use Caddy's parser so syntactically invalid directives cannot pass just
// because template rendering succeeded. Ubuntu CI runs this after host setup.
func TestCaddyTemplatesAdapt(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("Caddy is not installed")
	}
	for _, kind := range []string{"fpm", "octane", "nuxt"} {
		t.Run(kind, func(t *testing.T) {
			a := config.App{
				Name: "app", User: "abr-app", Directory: filepath.Join(t.TempDir(), "app"),
				Type: "laravel", Domain: "app.test", Aliases: []string{"old.test"}, Domains: []string{"extra.test"},
			}
			if kind == "nuxt" {
				a.Type = kind
			} else {
				a.Web.Driver = kind
				a.Reverb.Domain = "ws.test"
			}
			r := ports.Empty()
			if err := r.Ensure(a, config.Default().Ports, nil, func(int) error { return nil }); err != nil {
				t.Fatal(err)
			}
			plan, err := Render(a, r, "../../templates", t.TempDir(), false)
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range plan.Files {
				if !strings.HasSuffix(file.Path, ".caddy") {
					continue
				}
				path := filepath.Join(t.TempDir(), "Caddyfile")
				if err := os.WriteFile(path, file.Data, 0600); err != nil {
					t.Fatal(err)
				}
				if output, err := exec.Command(caddy, "fmt", "--overwrite", path).CombinedOutput(); err != nil {
					t.Fatalf("Caddy could not format %s template: %v\n%s", kind, err, output)
				}
				// Adapt only: never start a listener, request certificates or
				// connect to PHP-FPM/application processes during this test.
				if output, err := exec.Command(caddy, "adapt", "--config", path, "--adapter", "caddyfile").CombinedOutput(); err != nil {
					t.Fatalf("Caddy rejected %s template: %v\n%s", kind, err, output)
				}
			}
		})
	}
}

func TestCaddyEmbedding(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("Caddy is not installed")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "script-src 'self'")
		_, _ = io.WriteString(w, "banner fixture")
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
	upstreamPort, _ := strconv.Atoi(port)
	for _, origins := range [][]string{{"*"}, {"self", "https://partner.example.com"}} {
		t.Run(strings.Join(origins, ","), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, ".output/public/ads"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".output/public/ads/image.png"), []byte("static fixture"), 0644); err != nil {
				t.Fatal(err)
			}
			a := config.App{Name: "app", User: "abr-app", Directory: dir, Type: "nuxt", Domain: "app.test", Embedding: config.Embedding{Paths: []string{"/banner.html", "/ads/*"}, Origins: origins}}
			r := ports.Registry{Version: 1, Assignments: []ports.Assignment{{App: "app", Purpose: "nuxt-http", Port: upstreamPort}}}
			address := startCaddyFixture(t, caddy, a, r)
			client := &http.Client{Timeout: time.Second}
			for _, path := range []string{"/banner.html?campaign=1", "/ads/banner", "/ads/image.png", "/", "/banner.html/extra", "/ads", "/other/banner.html", "/_nuxt/missing.js"} {
				resp, err := client.Get("http://" + address + path)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				embedded := strings.HasPrefix(path, "/banner.html?") || strings.HasPrefix(path, "/ads/")
				if embedded {
					if len(resp.Header.Values("X-Frame-Options")) != 0 {
						t.Errorf("%s: embedding blocked: %v", path, resp.Header)
					}
					found := false
					for _, value := range resp.Header.Values("Content-Security-Policy") {
						if value == a.Embedding.FrameAncestors() {
							found = true
						}
					}
					if !found {
						t.Errorf("%s: missing CSP: %v", path, resp.Header)
					}
				} else if resp.Header.Get("X-Frame-Options") != "SAMEORIGIN" {
					t.Errorf("%s: lost default protection: %v", path, resp.Header)
				}
				if path == "/banner.html?campaign=1" && !strings.Contains(strings.Join(resp.Header.Values("Content-Security-Policy"), ";"), "script-src 'self'") {
					t.Fatal("lost application's other CSP directives")
				}
			}
			// A separate app with no exception must retain the default.
			a.Embedding = config.Embedding{}
			other := startCaddyFixture(t, caddy, a, r)
			resp, err := client.Get("http://" + other + "/banner.html")
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.Header.Get("X-Frame-Options") != "SAMEORIGIN" {
				t.Fatal("embedding setting leaked to another app")
			}
		})
	}
}

func reverbApp(directory string) config.App {
	return config.App{Name: "app", User: "abr-app", Directory: directory, Type: "laravel", Domain: "app.test", Web: config.Web{Driver: "fpm"}, Reverb: config.Reverb{Domain: "ws.test"}}
}

func TestRenderReverb(t *testing.T) {
	a := reverbApp("/srv/apps/app")
	r := ports.Empty()
	if err := r.Ensure(a, config.Default().Ports, nil, func(int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	p, err := Render(a, r, "../../templates", "/var/lib/abr", false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Units, "abr-app-reverb.service") {
		t.Fatalf("Reverb unit not enabled: %v", p.Units)
	}
	// Only where Reverb listens is managed; REVERB_HOST stays in .env because
	// Vite builds may copy it into the browser bundle.
	if p.Environment["REVERB_SERVER_HOST"] != "127.0.0.1" || p.Environment["REVERB_SERVER_PORT"] != "10000" || p.Environment["REVERB_HOST"] != "" {
		t.Fatalf("bad Reverb environment: %v", p.Environment)
	}
	files := map[string]string{}
	for _, f := range p.Files {
		files[f.Path] = string(f.Data)
	}
	unit := files["/etc/systemd/system/abr-app-reverb.service"]
	if !strings.Contains(unit, "artisan reverb:start --host=127.0.0.1 --port=10000 --no-interaction\n") || !strings.Contains(unit, "LimitNOFILE=65536\n") || !strings.Contains(unit, "Restart=always\n") {
		t.Fatal(unit)
	}
	site := files[SitePath(a)]
	_, reverb, ok := strings.Cut(site, "\nws.test {")
	if !ok || !strings.Contains(reverb, "@reverb path /app/* /apps/* /up") || !strings.Contains(reverb, "reverse_proxy 127.0.0.1:10000") || !strings.Contains(reverb, "stream_close_delay 30m") || !strings.Contains(site, "http://ws.test {") {
		t.Fatal(site)
	}
	if strings.Contains(site, "app.test, ws.test") {
		t.Fatal("Reverb domain serves the Laravel site")
	}
	maintenance, err := RenderMaintenance(a, "../../templates")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(maintenance.Data), "app.test, ws.test {") || !strings.Contains(string(maintenance.Data), "http://app.test, http://ws.test {") {
		t.Fatalf("stopped app's Reverb domain not covered:\n%s", maintenance.Data)
	}
}

// Caddy must pass the WebSocket upgrade through to Reverb and answer every
// other path itself, so the Reverb domain never reaches the Laravel site.
func TestCaddyReverbWebSocket(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("Caddy is not installed")
	}
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	go func() {
		for {
			conn, err := upstream.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				request, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				if request.Header.Get("Upgrade") != "websocket" {
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 15\r\n\r\n{\"health\":\"OK\"}")
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nupgraded "+request.URL.Path+"\n")
			}()
		}
	}()
	a := reverbApp(t.TempDir())
	r := ports.Empty()
	r.Assignments = append(r.Assignments, ports.Assignment{App: a.Name, Purpose: "reverb", Port: upstream.Addr().(*net.TCPAddr).Port})
	plan, err := Render(a, r, "../../templates", t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	var site string
	for _, file := range plan.Files {
		if file.Path == SitePath(a) {
			_, site, _ = strings.Cut(string(file.Data), "# Laravel Reverb")
			site, _, _ = strings.Cut(site, "http://ws.test {")
			site = strings.Replace(site, "ws.test {", "http://"+address+" {", 1)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(path, []byte("{\n admin off\n auto_https off\n}\n"+site), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(caddy, "run", "--config", path, "--adapter", "caddyfile")
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	client := &http.Client{Timeout: time.Second}
	var response *http.Response
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if response, err = client.Get("http://" + address + "/up"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != `{"health":"OK"}` {
		t.Fatalf("health check not proxied: %d %s", response.StatusCode, body)
	}
	for _, other := range []string{"/", "/index.php", "/.env", "/application"} {
		response, err := client.Get("http://" + address + other)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("%s reached past the Reverb paths: %d", other, response.StatusCode)
		}
	}
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(conn, "GET /app/key123?protocol=7 HTTP/1.1\r\nHost: "+address+"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	reader := bufio.NewReader(conn)
	upgrade, err := http.ReadResponse(reader, nil)
	if err != nil || upgrade.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("WebSocket upgrade not proxied: %v %+v", err, upgrade)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "upgraded /app/key123\n" {
		t.Fatalf("upgraded stream not passed through: %q %v", line, err)
	}
}

// A stopped app answers with its Persian maintenance page; the heredoc body
// must reach visitors without the template's indentation.
func TestCaddyMaintenancePage(t *testing.T) {
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("Caddy is not installed")
	}
	a := config.App{Name: "app", User: "abr-app", Directory: t.TempDir(), Type: "laravel", Domain: "app.test", Web: config.Web{Driver: "fpm"}}
	f, err := RenderMaintenance(a, "../../templates")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	dir := t.TempDir()
	// Serve only the HTTPS site block over loopback HTTP: its port 80
	// redirect blocks would need privileges this test does not have.
	site, _, ok := strings.Cut(string(f.Data), "\nhttp://app.test {")
	if !ok {
		t.Fatalf("maintenance site lacks its HTTP redirect:\n%s", f.Data)
	}
	site = strings.Replace(site, "\napp.test {", "\nhttp://"+address+" {", 1)
	path := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(path, []byte("{\n admin off\n auto_https off\n}\n"+site), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(caddy, "fmt", "--overwrite", path).CombinedOutput(); err != nil {
		t.Fatalf("Caddy could not format maintenance site: %v\n%s", err, output)
	}
	if output, err := exec.Command(caddy, "adapt", "--config", path, "--adapter", "caddyfile").CombinedOutput(); err != nil {
		t.Fatalf("Caddy rejected maintenance site: %v\n%s", err, output)
	}
	var output strings.Builder
	cmd := exec.Command(caddy, "run", "--config", path, "--adapter", "caddyfile")
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := client.Get("http://" + address + "/any/page")
		if err == nil {
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") != "30" || response.Header.Get("Content-Type") != "text/html; charset=utf-8" {
				t.Fatalf("bad maintenance response: %d %v", response.StatusCode, response.Header)
			}
			page := string(body)
			if !strings.HasPrefix(page, "<!doctype html>\n") || !strings.Contains(page, `<html lang="fa" dir="rtl">`) || !strings.Contains(page, "در حال به&zwnj;روزرسانی هستیم") || strings.Contains(page, "\n ") {
				t.Fatalf("bad maintenance page:\n%s", page)
			}
			return
		}
		if time.Now().After(deadline) {
			// Stop Caddy before reading what it wrote.
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("%v\n%s", err, output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The maintenance page carries its Persian font, so it never depends on a
// font CDN that visitors may not reach, and offers English beside Persian.
func TestMaintenancePageFontAndLanguages(t *testing.T) {
	a := config.App{Name: "app", User: "abr-app", Directory: "/srv/apps/app", Type: "laravel", Domain: "app.test", Web: config.Web{Driver: "fpm"}}
	f, err := RenderMaintenance(a, "../../templates")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(f.Data), "@font-face{font-family:Vazirmatn;")
	if !ok {
		t.Fatal("maintenance page lacks the Vazirmatn font face")
	}
	_, rest, ok = strings.Cut(rest, "url(data:font/woff2;base64,")
	encoded, _, closed := strings.Cut(rest, ")")
	if !ok || !closed {
		t.Fatal("Vazirmatn font is not embedded")
	}
	font, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || !strings.HasPrefix(string(font), "wOF2") {
		t.Fatalf("embedded Vazirmatn font is not WOFF2: %v", err)
	}
	if !strings.Contains(string(f.Data), "font-family:Vazirmatn,system-ui") {
		t.Fatal("maintenance page does not use Vazirmatn")
	}
	for _, want := range []string{`<html lang="fa" dir="rtl">`, `<button class="lang" id="lang" type="button">`, `<span class="t-en" lang="en">We’re updating the site</span>`, `root.dir=lang==="fa"?"rtl":"ltr"`} {
		if !strings.Contains(string(f.Data), want) {
			t.Fatalf("maintenance page lacks %q", want)
		}
	}
}

func TestSchedulersSpreadAndServicesAreBounded(t *testing.T) {
	r := ports.Empty()
	seen := map[int]string{}
	for i := range 30 {
		app := "app" + strconv.Itoa(i)
		r.Redis = append(r.Redis, ports.RedisDatabases{App: app, Database: 10 + 2*i})
		second := schedulerSecond(app, r)
		if other, taken := seen[second]; taken || second < 0 || second > 29 {
			t.Fatalf("%s starts at second %d, also used by %q", app, second, other)
		}
		seen[second] = app
	}
	a := config.App{Name: "app1", User: "abr-app1", Directory: "/srv/apps/app1", Type: "laravel", Domain: "app.test",
		Web: config.Web{Driver: "octane", Workers: 4}, Queue: config.Queue{Workers: 1}, Scheduler: config.Component{Enabled: true}}
	for i, purpose := range a.Endpoints() {
		r.Assignments = append(r.Assignments, ports.Assignment{App: a.Name, Purpose: purpose, Port: 10000 + i})
	}
	p, err := Render(a, r, "../../templates", "/var/lib/abr", true)
	if err != nil {
		t.Fatal(err)
	}
	for suffix, wants := range map[string][]string{
		"scheduler.timer":   {"\nOnCalendar=*-*-* *:*:" + strconv.Itoa(schedulerSecond("app1", r)) + "\n"},
		"scheduler.service": {"\nKillMode=process\n", "\nMemoryMax=512M\n"},
		"queue@.service":    {"\nMemoryMax=512M\n"},
		"octane.service":    {"\nMemoryMax=1536M\n"},
	} {
		i := slices.IndexFunc(p.Files, func(f File) bool { return strings.HasSuffix(f.Path, "abr-app1-"+suffix) })
		if i < 0 {
			t.Fatalf("missing %s", suffix)
		}
		for _, want := range wants {
			if !strings.Contains(string(p.Files[i].Data), want) {
				t.Errorf("%s lacks %q:\n%s", suffix, want, p.Files[i].Data)
			}
		}
	}
}
