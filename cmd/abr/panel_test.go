package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"abr"
	"abr/internal/config"
)

func TestPanelCommandsPreviewAndValidate(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	example, err := abr.ExampleConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, example, 0o600); err != nil {
		t.Fatal(err)
	}
	paths := []string{"--config", configPath, "--state-dir", filepath.Join(dir, "state"), "--templates-dir", filepath.Join(dir, "templates"), "--dry-run"}
	out, err := invoke(t, append(paths, "panel", "enable", "--domain", "Panel.Example.com")...)
	if err != nil || !strings.Contains(out, "https://panel.example.com") || !strings.Contains(out, "Would print a one-hour setup link") {
		t.Fatalf("enable preview: %v\n%s", err, out)
	}
	if c, err := config.Load(configPath); err != nil || c.Panel.Domain != "" {
		t.Fatalf("preview saved the panel domain: %+v %v", c.Panel, err)
	}
	if _, err := invoke(t, append(paths, "panel", "enable", "--domain", "api.example.com")...); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("enable accepted an app's domain: %v", err)
	}
	if _, err := invoke(t, append(paths, "panel", "enable")...); err == nil {
		t.Fatal("enable accepted no domain")
	}
	if _, err := invoke(t, append(paths, "panel", "disable", "--yes")...); err == nil {
		t.Fatal("disable accepted --yes without --purge")
	}
	if _, err := invoke(t, append(paths, "panel", "disable", "--purge")...); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("purge ran without --yes: %v", err)
	}
	if _, err := invoke(t, append(paths, "panel", "reset")...); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("reset without a panel: %v", err)
	}
	if _, err := invoke(t, append(paths, "panel", "nope")...); err == nil {
		t.Fatal("unknown panel command accepted")
	}
	if _, err := invoke(t, append(paths, "panel", "job")...); err == nil {
		t.Fatal("panel job accepted no ID")
	}
	if _, err := invoke(t, append(paths, "panel", "serve", "--listen", "0.0.0.0:8080")...); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("serve listened beyond loopback: %v", err)
	}
	if _, err := invoke(t, append(paths, "setup", "--hostname", "web-1", "--panel-domain", "bad_domain")...); err == nil || !strings.Contains(err.Error(), "panel") {
		t.Fatalf("setup accepted an invalid panel domain: %v", err)
	}
}
