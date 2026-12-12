package panel

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"abr/internal/backup"
	"abr/internal/config"
	"abr/internal/disk"
)

type serverData struct {
	Page    string
	Apps    []config.App
	Output  []Block
	Err     string
	Setup   map[string]any
	Disk    *disk.Report
	HostKey *backup.HostKey
	Archive []archive
	Since   string
	Type    string
	Default map[string]string
	// PartURL loads the page's slow section after the page shows.
	PartURL string
	CSRF    string
}

type archive struct {
	Path     string
	Size     uint64
	Modified time.Time
}

func (s *Server) serverPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "server", view{Title: "Server", Section: "server", Data: serverData{Page: ""}})
}

var serverPages = map[string]string{
	"setup": "Set up the server", "update": "Update the server", "backups": "Backups", "restore": "Restore",
	"credentials": "Credentials", "diagnostics": "Diagnostics", "disk": "Disk usage", "logs": "Logs of all apps",
	"errors": "Errors of all apps", "deploy": "Deploy all apps",
}

func (s *Server) serverSubpage(w http.ResponseWriter, r *http.Request) {
	page := r.PathValue("page")
	title, ok := serverPages[page]
	if !ok {
		s.notFound(w, r)
		return
	}
	c, err := s.loadConfig()
	if err != nil {
		s.failPage(w, r, err)
		return
	}
	d := serverData{Page: page, Apps: c.Apps, Default: map[string]string{}, CSRF: userOf(r).csrf}
	// These pages run slow commands: the page shows first, then its output.
	slow := slices.Contains([]string{"backups", "diagnostics", "disk", "logs", "errors"}, page)
	partial := slow && part(r) == "output"
	if slow && !partial {
		d.PartURL = partURL(r, "output")
	}
	run := func(args ...string) {
		if !partial {
			return
		}
		var out Output
		if err := s.o.Backend.Run(args, &out); err != nil {
			d.Err = err.Error()
		}
		d.Output = out.Blocks()
	}
	section := "server"
	switch page {
	case "setup":
		d.Setup = map[string]any{}
		_ = readJSON(filepath.Join(s.o.StateDir, "setup.json"), &d.Setup)
		if d.Setup["Hostname"] == nil {
			d.Setup["Hostname"] = s.hostname()
		}
	case "backups":
		section = "backups"
		run("backup", "status")
		d.Default["directory"] = "/var/backups/abr/apps"
		d.Default["full"] = "/var/backups/abr/full-" + s.now().UTC().Format("20060102T150405Z") + ".tar.gz"
		if r.URL.Query().Get("hostkey") == "1" {
			d.Default["hostkey"] = "1"
		}
		if partial && r.URL.Query().Get("hostkey") == "1" && s.o.HostKey != nil {
			key, err := s.o.HostKey()
			if err != nil {
				d.Err = err.Error()
			} else {
				d.HostKey = &key
			}
		}
	case "credentials":
		d.Default["proxy"] = s.composerProxy()
	case "restore":
		section = "backups"
		d.Archive = localArchives("/var/backups/abr")
	case "diagnostics":
		run("doctor")
		if partial {
			var ports Output
			_ = s.o.Backend.Run([]string{"ports"}, &ports)
			d.Output = append(d.Output, ports.Blocks()...)
		}
	case "disk":
		if r.URL.Query().Get("refresh") == "1" {
			d.Type = "refresh"
		}
		if partial {
			report, err := s.o.Backend.Disk(r.URL.Query().Get("refresh") == "1")
			if err != nil {
				d.Err = err.Error()
			} else {
				d.Disk = &report
			}
		}
	case "logs":
		d.Type = r.URL.Query().Get("type")
		if !slices.Contains([]string{"journal", "application", "deployment", "history"}, d.Type) {
			d.Type = "journal"
		}
		run("logs", "--all", flagValue("type", d.Type), "--lines=200")
	case "errors":
		d.Since = r.URL.Query().Get("since")
		if !slices.Contains([]string{"1h", "24h", "7d", "deploy"}, d.Since) {
			d.Since = "7d"
		}
		run("errors", "--all", flagValue("since", d.Since))
	}
	if partial {
		s.fragment(w, r, "server", "part-"+page, d)
		return
	}
	s.render(w, r, "server", view{Title: title, Section: section, Data: d})
}

// composerProxy is the proxy saved by abr composer proxy; empty when off.
func (s *Server) composerProxy() string {
	data, err := os.ReadFile(filepath.Join(s.o.StateDir, "composer-proxy"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// localArchives lists backup archives on this server, newest first.
func localArchives(root string) []archive {
	var result []archive
	_ = filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if e.IsDir() && strings.Count(strings.TrimPrefix(path, root), "/") > 2 {
			return filepath.SkipDir
		}
		if !e.IsDir() && strings.HasSuffix(path, ".tar.gz") {
			if info, err := e.Info(); err == nil {
				result = append(result, archive{Path: path, Size: uint64(info.Size()), Modified: info.ModTime()})
			}
		}
		return nil
	})
	sort.Slice(result, func(i, j int) bool { return result[i].Modified.After(result[j].Modified) })
	if len(result) > 50 {
		result = result[:50]
	}
	return result
}

var (
	hostnamePattern    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	fingerprintPattern = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}=?$`)
	userPattern        = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

func (s *Server) serverAction(w http.ResponseWriter, r *http.Request) {
	c, err := s.loadConfig()
	if err != nil {
		s.back(w, r, err.Error())
		return
	}
	spec := jobSpec{Next: "/server", NextLabel: "Back to server"}
	switch r.PathValue("action") {
	case "setup":
		name := value(r, "hostname")
		if err := config.ValidateHostname(name); err != nil {
			s.back(w, r, "Server name: "+err.Error())
			return
		}
		if err := s.auth.confirm(value(r, "code")); err != nil {
			s.back(w, r, err.Error())
			return
		}
		args := []string{"setup", flagValue("hostname", name)}
		if admin := value(r, "admin"); admin != "" {
			if !userPattern.MatchString(admin) {
				s.back(w, r, "Use an existing Ubuntu account name for the SSH administrator, such as ubuntu")
				return
			}
			args = append(args, flagValue("admin-user", admin))
		}
		if port := atoi(value(r, "ssh"), 0); port > 0 && port < 65536 {
			args = append(args, flagValue("ssh-port", fmt.Sprint(port)))
		}
		if rr := value(r, "roadrunner"); rr != "" && rr != "latest" {
			if err := positional("RoadRunner version", rr); err != nil {
				s.back(w, r, err.Error())
				return
			}
			args = append(args, flagValue("roadrunner-version", rr))
		}
		for _, feature := range []string{"redis", "images", "firewall"} {
			if r.PostFormValue(feature) != "on" {
				args = append(args, "--no-"+feature)
			}
		}
		spec.Title, spec.Commands = "Set up the server", [][]string{args, {"git", "setup"}, {"database", "--admin", "--show"}}
		spec.Next, spec.NextLabel = "/server/credentials", "Continue to credentials"
	case "update":
		spec.Title, spec.Commands = "Update the server", [][]string{{"update"}}
	case "git":
		spec.Title, spec.Commands = "GitHub key", [][]string{{"git", "setup"}}
		spec.Next, spec.NextLabel = "/server/credentials", "Back to credentials"
	case "composer":
		host, username, password := value(r, "host"), value(r, "username"), r.PostFormValue("password")
		if host == "" {
			host = "nova.laravel.com"
		}
		if err := positional("Repository host", host); err != nil {
			s.back(w, r, err.Error())
			return
		}
		if username == "" || password == "" || strings.ContainsAny(password, "\r\n") {
			s.back(w, r, "Enter the username and the token or license key")
			return
		}
		spec.Title = "Save Composer credentials"
		spec.Commands = [][]string{{"composer", "auth", flagValue("host", host), flagValue("username", username), "--password-stdin"}}
		spec.Stdin = []byte(password + "\n")
		spec.Next, spec.NextLabel = "/server/credentials", "Back to credentials"
	case "composer-proxy":
		proxy := value(r, "proxy")
		// The job list keeps the command, so refuse a password before it starts.
		if err := validateProxy(proxy); err != nil || strings.Contains(proxy, "@") {
			if err == nil {
				err = errorf("the Composer proxy cannot use a username or password")
			}
			s.back(w, r, err.Error())
			return
		}
		spec.Title = "Save the Composer proxy"
		if proxy == "" {
			spec.Title, proxy = "Turn off the Composer proxy", "off"
		}
		spec.Commands = [][]string{{"composer", "proxy", proxy}}
		spec.Next, spec.NextLabel = "/server/credentials", "Back to credentials"
	case "backup":
		apps := selectedApps(r, c)
		if len(apps) == 0 {
			s.back(w, r, "Choose at least one app to back up")
			return
		}
		args := append([]string{"backup"}, apps...)
		if r.PostFormValue("where") == "local" {
			dir := value(r, "directory")
			if err := absolutePath("Backup directory", dir); err != nil {
				s.back(w, r, err.Error())
				return
			}
			args = append(args, "--local", flagValue("output-dir", dir))
		}
		spec.Title, spec.Commands = "Back up "+strings.Join(apps, ", "), [][]string{args}
		spec.Next, spec.NextLabel = "/server/backups", "Back to backups"
	case "schedule":
		apps := selectedApps(r, c)
		if len(apps) == 0 {
			s.back(w, r, "Choose at least one app")
			return
		}
		schedule := value(r, "schedule")
		if schedule == "hours" {
			schedule = fmt.Sprintf("%dh", max(1, min(23, atoi(value(r, "hours"), 6))))
		}
		if !slices.Contains([]string{"off", "daily", "weekly"}, schedule) && !regexp.MustCompile(`^([1-9]|1[0-9]|2[0-3])h$`).MatchString(schedule) {
			s.back(w, r, "Choose how often to back up")
			return
		}
		args := append([]string{"backup", "schedule"}, apps...)
		args = append(args, flagValue("schedule", schedule))
		if keep := value(r, "keep"); keep != "" {
			args = append(args, flagValue("keep", fmt.Sprint(max(0, atoi(keep, 0)))))
		}
		spec.Title, spec.Commands = "Save backup schedules", [][]string{args}
		spec.Next, spec.NextLabel = "/server/backups", "Back to backups"
	case "backup-server":
		host, user, dir := value(r, "host"), value(r, "user"), value(r, "path")
		for _, f := range [][2]string{{"Backup server", host}, {"SSH user", user}} {
			if err := positional(f[0], f[1]); err != nil {
				s.back(w, r, err.Error())
				return
			}
		}
		if err := absolutePath("Backup directory", dir); err != nil {
			s.back(w, r, err.Error())
			return
		}
		args := []string{"backup", "configure", flagValue("host", host), flagValue("user", user), flagValue("path", dir)}
		if port := atoi(value(r, "port"), 22); port != 22 && port > 0 && port < 65536 {
			args = append(args, flagValue("ssh-port", fmt.Sprint(port)))
		}
		if r.PostFormValue("auth") == "password" {
			password := r.PostFormValue("password")
			if password == "" || strings.ContainsAny(password, "\r\n") {
				s.back(w, r, "Enter the backup server's SSH password")
				return
			}
			args = append(args, "--password-stdin")
			spec.Stdin = []byte(password + "\n")
		} else if key := value(r, "key"); key != "" {
			if err := absolutePath("Private key file", key); err != nil {
				s.back(w, r, err.Error())
				return
			}
			args = append(args, flagValue("key", key))
		}
		spec.Title, spec.Commands = "Save backup server", [][]string{args}
		spec.Next, spec.NextLabel = "/server/backups?hostkey=1", "Check the server's identity"
	case "trust":
		fingerprint := value(r, "fingerprint")
		if !fingerprintPattern.MatchString(fingerprint) {
			s.back(w, r, "Check the backup server's identity again")
			return
		}
		spec.Title, spec.Commands = "Trust and test the backup server", [][]string{{"backup", "trust", flagValue("fingerprint", fingerprint)}, {"backup", "test"}}
		spec.Next, spec.NextLabel = "/server/backups", "Back to backups"
	case "test":
		spec.Title, spec.Commands = "Test the backup server", [][]string{{"backup", "test"}}
		spec.Next, spec.NextLabel = "/server/backups", "Back to backups"
	case "full":
		output := value(r, "output")
		if err := absolutePath("Archive", output); err != nil || !strings.HasSuffix(output, ".tar.gz") {
			s.back(w, r, "Use an absolute .tar.gz path, such as /var/backups/abr/full.tar.gz")
			return
		}
		spec.Title, spec.Commands = "Full server backup", [][]string{{"backup", flagValue("output", output)}}
		spec.Next, spec.NextLabel = "/server/backups", "Back to backups"
	case "databases":
		dir := value(r, "directory")
		if err := absolutePath("Backup directory", dir); err != nil {
			s.back(w, r, err.Error())
			return
		}
		spec.Title, spec.Commands = "Back up all databases", [][]string{{"database", "backup", "--all", flagValue("output-dir", dir)}}
	case "restore":
		path := value(r, "path")
		if err := absolutePath("Backup", path); err != nil {
			s.back(w, r, err.Error())
			return
		}
		if err := s.auth.confirm(value(r, "code")); err != nil {
			s.back(w, r, err.Error())
			return
		}
		args := []string{"restore", path, "--yes"}
		if name := value(r, "name"); name != "" {
			if !config.ValidName(name) {
				s.back(w, r, "Use an app name of lowercase letters, digits and hyphens that starts with a letter")
				return
			}
			args = append(args, flagValue("name", name))
		}
		spec.Title, spec.Commands = "Restore "+filepath.Base(path), [][]string{args}
		spec.Next, spec.NextLabel = "/apps", "Open apps"
	case "ports":
		spec.Title, spec.Commands = "Reconcile ports", [][]string{{"ports", "--allocate"}}
		spec.Next, spec.NextLabel = "/server/diagnostics", "Back to diagnostics"
	case "validate":
		spec.Title, spec.Commands = "Validate configuration", [][]string{{"config", "validate"}}
		spec.Next, spec.NextLabel = "/server/diagnostics", "Back to diagnostics"
	case "deploy":
		args := []string{"deploy", "--all"}
		if r.PostFormValue("pull") == "off" {
			args = append(args, "--no-pull")
		}
		spec.Title, spec.Commands = "Deploy all apps", [][]string{args}
		spec.Next, spec.NextLabel = "/apps", "Open apps"
	default:
		s.notFound(w, r)
		return
	}
	s.startJob(w, r, spec)
}

// serverReveal shows server-wide credentials after a deliberate click.
func (s *Server) serverReveal(w http.ResponseWriter, r *http.Request) {
	var args []string
	switch r.PathValue("what") {
	case "mysql":
		args = []string{"database", "--admin", "--show"}
	case "redis":
		args = []string{"database", "--redis-admin", "--show"}
	default:
		s.notFound(w, r)
		return
	}
	var out Output
	err := s.o.Backend.Run(args, &out)
	s.note(r, "Show "+r.PathValue("what")+" credentials", "server", "", err == nil)
	c, _ := s.loadConfig()
	d := serverData{Page: "credentials", Apps: c.Apps, Output: out.Blocks(), Type: r.PathValue("what"), Default: map[string]string{"proxy": s.composerProxy()}}
	if err != nil {
		d.Err = err.Error()
	}
	s.render(w, r, "server", view{Title: "Credentials", Section: "server", Data: d})
}
