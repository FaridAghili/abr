package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"abr"
	"abr/internal/config"
	"abr/internal/panel"
)

// The preview renders every kind of page from the source templates, signed
// in, with the demo configuration.
func TestPreviewServesPages(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(configPath, []byte(demoConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(configPath); err != nil {
		t.Fatalf("demo configuration: %v", err)
	}
	backend := newDemoBackend(0)
	server, err := panel.New(panel.Options{Version: abr.Version, ConfigPath: configPath, StateDir: dir, AppsDir: filepath.Join(dir, "apps"),
		Backend: backend, Web: os.DirFS("../../internal/panel/web"), Reload: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.PreviewHistory(backend.sampleAt); err != nil {
		t.Fatal(err)
	}
	if err := server.PreviewSignIn("admin", "preview-password"); err != nil {
		t.Fatal(err)
	}
	for _, page := range []string{"/", "/overview/live", "/apps", "/apps/shop", "/apps/shop?part=status", "/apps/portal/errors?part=list",
		"/apps/landing", "/monitor", "/monitor/live", "/server/diagnostics?part=output", "/server/disk?part=output", "/server/backups?part=output", "/login"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1:8080"+page, nil)
		r.RemoteAddr = "127.0.0.1:5000"
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		if body := w.Body.String(); w.Code != 200 || strings.Contains(body, "cannot show") || strings.Contains(body, "<no value>") {
			t.Errorf("GET %s: %d %s", page, w.Code, body)
		}
		for _, c := range w.Result().Cookies() {
			if c.Secure {
				t.Errorf("GET %s set the Secure cookie %s, which phones refuse over HTTP", page, c.Name)
			}
		}
	}
}
