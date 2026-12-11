package manager

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"abr"
	"abr/internal/config"
)

func TestSetPanelDomainSavesAndRefusesAppDomains(t *testing.T) {
	dir := t.TempDir()
	m := Manager{ConfigPath: filepath.Join(dir, "config.toml"), StateDir: filepath.Join(dir, "state")}
	if err := m.SetPanelDomain("panel.example.com", true); err != nil {
		t.Fatal(err)
	}
	if c, err := config.Load(m.ConfigPath); err != nil || c.Panel.Domain != "panel.example.com" {
		t.Fatalf("a missing configuration did not get the panel: %+v %v", c.Panel, err)
	}
	example, err := abr.ExampleConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.ConfigPath, example, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.SetPanelDomain(" Panel.Example.com ", true); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(m.ConfigPath)
	if err != nil || c.Panel.Domain != "panel.example.com" || len(c.Apps) == 0 {
		t.Fatalf("panel domain not saved beside the apps: %+v %v", c.Panel, err)
	}
	if err := m.SetPanelDomain("api.example.com", true); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("an app's domain was accepted: %v", err)
	}
	if err := m.SetPanelDomain("", true); err != nil {
		t.Fatal(err)
	}
	if c, _ := config.Load(m.ConfigPath); c.Panel.Domain != "" {
		t.Fatal("the panel domain was not cleared")
	}
}
