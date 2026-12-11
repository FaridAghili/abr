package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"abr/internal/config"
	"abr/internal/disk"
	"abr/internal/host"
	"abr/internal/laravellog"
	"abr/internal/manager"
	"abr/internal/panel"
	"abr/internal/resources"
)

const panelUsage = `Usage: abr panel COMMAND

Commands:
  enable --domain HOST  Serve the web panel at HOST through Caddy and print a sign-in setup link
  status                Show the panel's address and service state
  reset                 Print a new one-hour setup link, replacing the panel's sign-in
  disable               Stop the panel and remove its service and site; keeps its data
                        --purge --yes also deletes its sign-in, sessions, history and settings
  serve                 Run the panel (abr-panel.service runs this)
                        --listen 127.0.0.1:8080 serves plain HTTP locally for previews
`

// runPanel handles abr panel; it parses its own flags, including the paths.
func runPanel(args []string, m manager.Manager, h host.Host, out, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" {
		fmt.Fprint(out, panelUsage)
		return nil
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("panel "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, panelUsage) }
	pathFlags(fs, &m, m.ConfigPath, m.StateDir)
	hostFlags(fs, &h, h.TemplatesDir, h.AppsDir, h.DryRun)
	var domain, listen string
	var purge, yes bool
	switch sub {
	case "enable":
		fs.StringVar(&domain, "domain", "", "the panel's own domain, such as panel.example.com; point its DNS here first")
	case "disable":
		fs.BoolVar(&purge, "purge", false, "also delete the panel's sign-in, sessions, history and settings")
		fs.BoolVar(&yes, "yes", false, "confirm --purge")
	case "serve":
		fs.StringVar(&listen, "listen", "", "serve plain HTTP on this local address instead of the Caddy socket")
	case "status", "reset", "job":
	default:
		return fmt.Errorf("unknown panel command %q; use abr panel help", sub)
	}
	if err := fs.Parse(reorderFlags(args, fs)); err != nil {
		return helpError(err)
	}
	positional := fs.Args()
	if (sub == "job") != (len(positional) == 1) {
		if sub == "job" {
			return fmt.Errorf("use abr panel job ID")
		}
		return fmt.Errorf("panel %s: unexpected arguments", sub)
	}
	var err error
	for _, path := range []*string{&m.ConfigPath, &m.StateDir, &h.TemplatesDir, &h.AppsDir} {
		if *path, err = filepath.Abs(*path); err != nil {
			return err
		}
	}
	h.Manager = m
	h.Activity = "abr panel " + sub
	base := []string{"--config", m.ConfigPath, "--state-dir", m.StateDir,
		"--templates-dir", h.TemplatesDir, "--apps-dir", h.AppsDir,
		"--dry-run=" + strconv.FormatBool(h.DryRun)}
	runCommand := func(command []string, output io.Writer) error {
		return run(append(append([]string(nil), base...), command...), output, output)
	}
	switch sub {
	case "enable":
		if err := h.EnablePanel(domain); err != nil {
			return err
		}
		return printSetupLink(out, m.StateDir, domain, h.DryRun, false)
	case "reset":
		c, err := config.Load(m.ConfigPath)
		if err != nil {
			return err
		}
		if c.Panel.Domain == "" {
			return fmt.Errorf("the web panel is not enabled; use abr panel enable --domain panel.example.com")
		}
		return printSetupLink(out, m.StateDir, c.Panel.Domain, h.DryRun, true)
	case "status":
		return h.PanelStatus()
	case "disable":
		if yes && !purge {
			return fmt.Errorf("--yes is only used with panel disable --purge")
		}
		return h.DisablePanel(purge, yes)
	case "job":
		// Jobs are started by the panel; each runs its abr commands in order.
		return panel.RunJob(m.StateDir, positional[0], runCommand)
	}
	return servePanel(m, h, base, runCommand, listen, stderr)
}

// printSetupLink issues a one-time link for choosing the panel's sign-in.
func printSetupLink(out io.Writer, stateDir, domain string, dryRun, replace bool) error {
	if dryRun {
		fmt.Fprintf(out, "Would print a one-hour setup link for https://%s\n", domain)
		return nil
	}
	if panel.Configured(stateDir) && !replace {
		fmt.Fprintln(out, "Sign in with your existing account; abr panel reset prints a link to set up a new one.")
		return nil
	}
	if err := host.Require(); err != nil {
		return err
	}
	token, err := panel.IssueSetupLink(stateDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Open this link within one hour to choose your username, password and authenticator:\nhttps://%s/setup/%s\n", domain, token)
	if replace {
		fmt.Fprintln(out, "Finishing setup replaces the current sign-in and signs out every session.")
	}
	return nil
}

func servePanel(m manager.Manager, h host.Host, base []string, runCommand func([]string, io.Writer) error, listen string, stderr io.Writer) error {
	if !h.DryRun {
		if err := host.Require(); err != nil {
			return err
		}
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if executable, err = filepath.EvalSymlinks(executable); err != nil {
		return err
	}
	quiet := h
	quiet.Output = io.Discard
	server, err := panel.New(panel.Options{
		Version: version, ConfigPath: m.ConfigPath, StateDir: m.StateDir, AppsDir: h.AppsDir,
		DryRun: h.DryRun, Executable: executable, BaseArgs: base,
		Backend: panelBackend{host: quiet, run: runCommand},
		HostKey: quiet.BackupHostKey,
		Log:     stderr,
	})
	if err != nil {
		return err
	}
	listener, err := panelListener(listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(stderr, "abr-panel: serving on %s\n", listener.Addr())
	return server.Serve(ctx, listener)
}

// panelListener listens on the socket Caddy proxies to, which only root and
// the caddy group can reach, or on a local TCP address for previews.
func panelListener(listen string) (net.Listener, error) {
	if listen != "" {
		addr, err := net.ResolveTCPAddr("tcp", listen)
		if err != nil || addr.IP == nil || !addr.IP.IsLoopback() {
			return nil, fmt.Errorf("--listen must be a loopback address, such as 127.0.0.1:8080")
		}
		return net.Listen("tcp", listen)
	}
	dir := filepath.Dir(host.PanelSocket)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	if err := os.Remove(host.PanelSocket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.Listen("unix", host.PanelSocket)
	if err != nil {
		return nil, err
	}
	gid := -1
	if g, err := user.LookupGroup("caddy"); err == nil {
		gid, _ = strconv.Atoi(g.Gid)
	}
	for path, mode := range map[string]os.FileMode{dir: 0o750, host.PanelSocket: 0o660} {
		if err := os.Chown(path, 0, gid); err != nil {
			listener.Close()
			return nil, err
		}
		if err := os.Chmod(path, mode); err != nil {
			listener.Close()
			return nil, err
		}
	}
	return listener, nil
}

// panelBackend reads the host for the panel's pages.
type panelBackend struct {
	host host.Host
	run  func([]string, io.Writer) error
}

func (b panelBackend) Run(args []string, out io.Writer) error { return b.run(args, out) }

func (b panelBackend) Usage(name string, previous *resources.Sample) (resources.Report, resources.Sample, error) {
	return b.host.UsageReport(name, previous, 500*time.Millisecond)
}

func (b panelBackend) disk(o host.DiskOptions) (disk.Report, error) {
	var buf bytes.Buffer
	h := b.host
	h.Output = &buf
	o.JSON = true
	if err := h.DiskUsage("", o); err != nil {
		return disk.Report{}, err
	}
	var report disk.Report
	if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
		return disk.Report{}, fmt.Errorf("cannot read disk usage: %w", err)
	}
	return report, nil
}

func (b panelBackend) Filesystems() ([]disk.Filesystem, error) {
	report, err := b.disk(host.DiskOptions{FilesystemOnly: true})
	return report.Filesystems, err
}

func (b panelBackend) Disk(refresh bool) (disk.Report, error) {
	return b.disk(host.DiskOptions{All: true, Refresh: refresh})
}

func (b panelBackend) Errors(name, since string) ([]laravellog.Group, *time.Time, error) {
	report, err := b.host.ErrorReport(name, host.ErrorsOptions{Since: since})
	return report.Groups, report.Deployed, err
}

func (b panelBackend) Releases(name string) (string, []string, error) {
	return b.host.ReleaseChoices(name)
}

func (b panelBackend) Deployments(name string, limit int) ([]panel.Deployment, error) {
	records, err := b.host.Deployments(name, limit)
	result := make([]panel.Deployment, 0, len(records))
	for _, d := range records {
		p := panel.Deployment{App: d.App, Commit: d.Commit, Release: d.Release, Error: d.Error, Started: d.Started, Finished: d.Finished, Success: d.Success, Rollback: d.Rollback}
		for _, s := range d.Steps {
			p.Steps = append(p.Steps, panel.Step{Step: s.Step, Seconds: s.Seconds})
		}
		result = append(result, p)
	}
	return result, err
}

func (b panelBackend) Services() (map[string]panel.Services, error) {
	states, err := b.host.ServiceStates()
	if err != nil {
		return nil, err
	}
	result := make(map[string]panel.Services, len(states))
	for name, s := range states {
		p := panel.Services{Installed: s.Installed, Enabled: s.Enabled}
		for _, u := range s.Units {
			p.Units = append(p.Units, panel.Unit{Name: u.Unit, Active: u.Active, Sub: u.Sub})
		}
		result[name] = p
	}
	return result, nil
}

func (b panelBackend) Backups() (map[string]panel.BackupResult, error) {
	results, err := b.host.BackupResults()
	if err != nil {
		return nil, err
	}
	out := make(map[string]panel.BackupResult, len(results))
	for name, r := range results {
		out[name] = panel.BackupResult{LastSuccess: r.LastSuccess, LastAttempt: r.LastAttempt, LastError: r.LastError}
	}
	return out, nil
}

func (b panelBackend) ReadEnv(name string) ([]byte, bool, error) { return b.host.ReadEnvFile(name) }

func (b panelBackend) SaveEnv(name string, data []byte) error { return b.host.SaveEnvFile(name, data) }

func (b panelBackend) Remote(name string) (panel.Remote, error) {
	r, err := b.host.RemoteState(name)
	return panel.Remote{Branch: r.Branch, Remote: r.Remote, Deployed: r.Deployed}, err
}
