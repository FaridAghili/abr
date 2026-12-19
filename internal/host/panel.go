package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"abr/internal/config"
	"abr/internal/table"
)

const (
	// PanelSocket is where the web panel listens; only root and Caddy can reach it.
	PanelSocket = "/run/abr-panel/panel.sock"
	// PanelStateDir names the panel's private directory inside the state directory.
	PanelStateDir = "panel"
	panelUnit     = "abr-panel.service"
	// App names start with a letter, so this site never collides with an app's.
	panelSite         = "/etc/caddy/abr.d/abr-_panel.caddy"
	panelJail         = "/etc/fail2ban/jail.d/abr-panel.local"
	panelFilter       = "/etc/fail2ban/filter.d/abr-panel.conf"
	panelUnitFilePath = "/etc/systemd/system/" + panelUnit
)

// EnablePanel saves the panel domain, then installs and starts the panel
// service, its Caddy site and its Fail2ban jail.
func (h Host) EnablePanel(domain string) error {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return fmt.Errorf("use abr panel enable --domain panel.example.com")
	}
	return h.locked(func() error {
		// Check the domain first, but save it only once the panel works, so a
		// failed install leaves the configuration as it was.
		if err := h.Manager.SetPanelDomain(domain, false); err != nil {
			return err
		}
		if err := h.installPanel(domain); err != nil {
			return err
		}
		return h.Manager.SetPanelDomain(domain, !h.DryRun)
	})
}

// refreshPanel renders the panel's files again when it is enabled, so they
// follow this executable and its paths, and restarts it on a new executable.
func (h Host) refreshPanel() error {
	c, err := config.Load(h.Manager.ConfigPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || c.Panel.Domain == "" {
		return err
	}
	return h.installPanel(c.Panel.Domain)
}

func (h Host) installPanel(domain string) error {
	if h.DryRun {
		h.say("Would install %s, serve https://%s through Caddy and add the abr-panel Fail2ban jail", panelUnit, domain)
		return nil
	}
	changed, err := h.installUnits([][2]string{{"panel.service.tmpl", panelUnitFilePath}})
	if err != nil {
		return err
	}
	values := map[string]string{"Domain": domain, "Socket": PanelSocket}
	if err := h.setupTemplate("panel.caddy.tmpl", panelSite, values, func() error {
		if err := h.command("caddy", "validate", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"); err != nil {
			return err
		}
		return h.command("systemctl", "reload", "caddy")
	}); err != nil {
		return err
	}
	if _, err := os.Stat(h.path("/etc/fail2ban")); err == nil {
		if err := h.setupTemplate("panel-fail2ban-filter.conf.tmpl", panelFilter, nil, func() error { return nil }); err != nil {
			return err
		}
		if err := h.setupTemplate("panel-fail2ban-jail.conf.tmpl", panelJail, nil, func() error {
			return h.command("systemctl", "try-reload-or-restart", "fail2ban")
		}); err != nil {
			return err
		}
	}
	if changed {
		if err := h.command("systemctl", "daemon-reload"); err != nil {
			return err
		}
	}
	if err := h.command("systemctl", "enable", panelUnit); err != nil {
		return err
	}
	// Restart so a running panel uses this executable; its jobs keep running.
	if err := h.command("systemctl", "restart", panelUnit); err != nil {
		return err
	}
	h.say("Web panel: https://%s", domain)
	return nil
}

// DisablePanel stops the panel and removes its service, site and jail. Its
// login, history and settings are kept unless purge, which deletes them.
func (h Host) DisablePanel(purge, confirmed bool) error {
	if purge && !confirmed {
		return fmt.Errorf("panel disable --purge permanently deletes the panel login, sessions, history and settings; add --yes to confirm")
	}
	return h.locked(func() error {
		if h.DryRun {
			h.say("Would stop %s and remove its Caddy site and Fail2ban jail", panelUnit)
			if purge {
				h.say("Would delete %s", filepath.Join(h.Manager.StateDir, PanelStateDir))
			}
			return h.Manager.SetPanelDomain("", false)
		}
		if _, err := os.Stat(h.path(panelUnitFilePath)); err == nil {
			if err := h.stopAndDisable([]string{panelUnit}); err != nil {
				return err
			}
		}
		for _, path := range []string{panelUnitFilePath, panelSite, panelJail, panelFilter} {
			data, err := h.read(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !managed(data) {
				return fmt.Errorf("refusing to remove unmanaged file %s", path)
			}
			if err := h.removeFile(path); err != nil {
				return err
			}
		}
		if err := h.command("systemctl", "daemon-reload"); err != nil {
			return err
		}
		if err := h.command("systemctl", "reload", "caddy"); err != nil {
			return err
		}
		if _, err := os.Stat(h.path("/etc/fail2ban")); err == nil {
			if err := h.command("systemctl", "try-reload-or-restart", "fail2ban"); err != nil {
				return err
			}
		}
		if err := h.Manager.SetPanelDomain("", true); err != nil {
			return err
		}
		if purge {
			dir := filepath.Join(h.Manager.StateDir, PanelStateDir)
			if err := h.trustedAncestor(h.path(h.Manager.StateDir)); err != nil {
				return err
			}
			if err := os.RemoveAll(h.path(dir)); err != nil {
				return err
			}
			h.say("Deleted the panel's login, sessions, history and settings")
		}
		h.say("Web panel disabled")
		return nil
	})
}

// PanelStatus shows the panel's address and whether its service runs.
func (h Host) PanelStatus() error {
	if err := h.guard(); err != nil {
		return err
	}
	c, err := config.Load(h.Manager.ConfigPath)
	if err != nil {
		return err
	}
	if c.Panel.Domain == "" {
		h.say("Web panel is not enabled; use abr panel enable --domain panel.example.com")
		return nil
	}
	state := table.Styled("not checked", table.Muted)
	if !h.DryRun {
		out, _ := h.probe(Command{Name: "systemctl", Args: []string{"is-active", panelUnit}, Private: true})
		switch active := strings.TrimSpace(string(out)); active {
		case "active":
			state = table.Styled(active, table.Good)
		case "":
			state = table.Styled("unknown", table.Warn)
		default:
			state = table.Styled(active, table.Bad)
		}
	}
	return h.writeTable(table.Table{Headers: []string{"PANEL", "SERVICE"}, Rows: [][]table.Cell{{table.Styled("https://"+c.Panel.Domain, table.Strong), state}}})
}

// ServiceState is one systemd unit's state.
type ServiceState struct {
	Unit, Active, Sub string
}

// AppServices summarizes an app's managed services for overviews.
type AppServices struct {
	Installed, Enabled bool
	Units              []ServiceState
}

// Failed counts units that systemd reports as failed.
func (s AppServices) Failed() int {
	n := 0
	for _, u := range s.Units {
		if u.Active == "failed" {
			n++
		}
	}
	return n
}

// Running counts active units; timers count when they are waiting.
func (s AppServices) Running() int {
	n := 0
	for _, u := range s.Units {
		if u.Active == "active" {
			n++
		}
	}
	return n
}

// ServiceStates reads every app's service states with one systemctl call.
func (h Host) ServiceStates() (map[string]AppServices, error) {
	if err := h.guard(); err != nil {
		return nil, err
	}
	c, err := config.Load(h.Manager.ConfigPath)
	if err != nil {
		return nil, err
	}
	result := map[string]AppServices{}
	var units []string
	for _, a := range c.Apps {
		m, exists, err := h.loadManifest(a)
		if err != nil {
			return nil, err
		}
		s := AppServices{Installed: exists, Enabled: m.Enabled}
		for _, unit := range m.Units {
			s.Units = append(s.Units, ServiceState{Unit: unit})
			units = append(units, unit)
		}
		result[a.Name] = s
	}
	if h.DryRun || len(units) == 0 {
		return result, nil
	}
	data, err := h.probe(Command{Name: "systemctl", Args: append([]string{"show", "--no-pager", "--property=Id,ActiveState,SubState"}, units...), Private: true})
	if err != nil {
		return nil, fmt.Errorf("cannot read service status: %w", err)
	}
	states := parseUnitStates(string(data))
	for name, s := range result {
		for i, u := range s.Units {
			s.Units[i].Active, s.Units[i].Sub = states[u.Unit]["ActiveState"], states[u.Unit]["SubState"]
		}
		result[name] = s
	}
	return result, nil
}

// Deployment is one recorded deployment or rollback.
type Deployment struct {
	App, Commit, Release, Error string
	Started, Finished           time.Time
	Success, Rollback           bool
	Steps                       []DeploymentStep
}

type DeploymentStep struct {
	Step    string
	Seconds float64
}

// Deployments lists an app's recorded deployments, newest first.
func (h Host) Deployments(name string, limit int) ([]Deployment, error) {
	if err := h.guard(); err != nil {
		return nil, err
	}
	a, _, err := h.application(name)
	if err != nil {
		return nil, err
	}
	directory := h.path(filepath.Join(h.Manager.StateDir, "deployments", a.Name))
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if match := deploymentRecordName.FindStringSubmatch(entry.Name()); match != nil && match[2] == "json" && entry.Type().IsRegular() {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	slices.Reverse(names)
	if limit > 0 && len(names) > limit {
		names = names[:limit]
	}
	var result []Deployment
	for _, file := range names {
		data, err := readProjectFile(filepath.Join(directory, file), 1<<20)
		if err != nil {
			return nil, err
		}
		var record deploymentRecord
		if err := json.Unmarshal(data, &record); err != nil {
			return nil, fmt.Errorf("corrupt deployment record %s: %w", file, err)
		}
		d := Deployment{App: record.App, Commit: record.Commit, Release: record.Release, Error: record.Error, Success: record.Success, Rollback: record.Rollback}
		d.Started, _ = time.Parse(time.RFC3339Nano, record.Started)
		d.Finished, _ = time.Parse(time.RFC3339Nano, record.Finished)
		for _, s := range record.Steps {
			d.Steps = append(d.Steps, DeploymentStep{Step: s.Step, Seconds: s.Seconds})
		}
		result = append(result, d)
	}
	return result, nil
}

// BackupResult is an app's last backup attempt.
type BackupResult struct {
	LastSuccess, LastAttempt time.Time
	LastError                string
}

// BackupResults returns each app's last backup attempt, for apps backed up at least once.
func (h Host) BackupResults() (map[string]BackupResult, error) {
	if err := h.guard(); err != nil {
		return nil, err
	}
	c, err := config.Load(h.Manager.ConfigPath)
	if err != nil {
		return nil, err
	}
	result := map[string]BackupResult{}
	for _, a := range c.Apps {
		if _, err := os.Lstat(h.path(h.backupRecordPath(a.Name))); os.IsNotExist(err) {
			continue
		}
		r, err := h.loadBackupRecord(a.Name)
		if err != nil {
			return nil, err
		}
		result[a.Name] = BackupResult{LastSuccess: r.LastSuccess, LastAttempt: r.LastAttempt, LastError: r.LastError}
	}
	return result, nil
}

// ReadEnvFile returns an app's .env; exists is false when it has none yet.
func (h Host) ReadEnvFile(name string) (data []byte, exists bool, err error) {
	if err := h.guard(); err != nil {
		return nil, false, err
	}
	a, _, err := h.application(name)
	if err != nil {
		return nil, false, err
	}
	if h.DryRun {
		return nil, false, nil
	}
	if err := h.project(a); err != nil {
		return nil, false, err
	}
	data, err = readProjectEnv(h.path(filepath.Join(a.Directory, ".env")))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

// SaveEnvFile replaces an app's .env as the app user, private to it.
// Running services read it on their next deployment or restart.
func (h Host) SaveEnvFile(name string, data []byte) error {
	if len(data) > 1<<20 {
		return fmt.Errorf(".env must be at most 1 MB")
	}
	if slices.Contains(data, 0) {
		return fmt.Errorf(".env must be text")
	}
	data = []byte(strings.ReplaceAll(string(data), "\r\n", "\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	return h.lockedApp(name, func() error {
		a, _, err := h.application(name)
		if err != nil {
			return err
		}
		if h.DryRun {
			h.say("Would save %d bytes to %s", len(data), filepath.Join(a.Directory, ".env"))
			return nil
		}
		if err := h.project(a); err != nil {
			return err
		}
		if _, err := h.environmentAccount(a); err != nil {
			return err
		}
		return h.writeEnvironment(a, data)
	})
}

// RemoteState compares an app's upstream branch with what it serves.
type RemoteState struct {
	// Branch is the upstream branch, such as main.
	Branch string
	// Remote is the branch's newest commit on GitHub; Deployed is the
	// commit of the newest successful deployment, empty before one.
	Remote, Deployed string
}

var commitPattern = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

// RemoteState asks GitHub for the newest commit of an app's upstream branch
// without fetching or changing the repository.
func (h Host) RemoteState(name string) (RemoteState, error) {
	var s RemoteState
	if err := h.guard(); err != nil {
		return s, err
	}
	a, r, err := h.application(name)
	if err != nil {
		return s, err
	}
	plan, err := h.render(a, r)
	if err != nil {
		return s, err
	}
	out, err := h.asUser(a, plan.Environment, true, "git", "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		return s, fmt.Errorf("find the upstream branch: %w", err)
	}
	remote, branch, ok := strings.Cut(strings.TrimSpace(string(out)), "/")
	if h.DryRun {
		return RemoteState{Branch: "main"}, nil
	}
	if !ok || remote == "" || branch == "" || strings.HasPrefix(branch, "-") {
		return s, fmt.Errorf("the checkout has no upstream branch")
	}
	s.Branch = branch
	out, err = h.asUser(a, plan.Environment, true, "git", "ls-remote", "--exit-code", "--", remote, "refs/heads/"+branch)
	if err != nil {
		return s, fmt.Errorf("read %s on %s: %w", branch, remote, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) < 1 || !commitPattern.MatchString(fields[0]) {
		return s, fmt.Errorf("unexpected answer from git ls-remote")
	}
	s.Remote = fields[0]
	deployments, err := h.Deployments(name, 0)
	if err != nil {
		return s, err
	}
	for _, d := range deployments {
		if d.Success && commitPattern.MatchString(d.Commit) {
			s.Deployed = d.Commit
			break
		}
	}
	return s, nil
}
