// Package panel serves Abr's web panel. Like the TUI, it presents the CLI's
// operations without implementing host logic: pages read through a Backend,
// and changes run as abr commands in child processes (jobs).
package panel

import (
	"io"
	"time"

	"abr/internal/disk"
	"abr/internal/laravellog"
	"abr/internal/resources"
)

// Backend reads the host for pages. Every method is read-only except SaveEnv.
type Backend interface {
	// Run runs a read-only abr command in this process, as the TUI does.
	// Tables reach out through table.Renderer.
	Run(args []string, out io.Writer) error
	// Usage measures since previous, or over a short window when it is nil.
	Usage(name string, previous *resources.Sample) (resources.Report, resources.Sample, error)
	// Filesystems reads live filesystem space without scanning apps.
	Filesystems() ([]disk.Filesystem, error)
	// Disk measures apps' sizes; refresh skips the one-minute cache.
	Disk(refresh bool) (disk.Report, error)
	// Errors groups a Laravel app's log entries since a window such as 24h,
	// or "deploy"; deployed is the last successful deployment.
	Errors(name, since string) (groups []laravellog.Group, deployed *time.Time, err error)
	// Releases returns an app's serving release and the others, newest first.
	Releases(name string) (live string, others []string, err error)
	Deployments(name string, limit int) ([]Deployment, error)
	Services() (map[string]Services, error)
	Backups() (map[string]BackupResult, error)
	ReadEnv(name string) (data []byte, exists bool, err error)
	SaveEnv(name string, data []byte) error
	// Remote asks GitHub for the newest commit of the app's upstream branch.
	Remote(name string) (Remote, error)
}

// Deployment is one recorded deployment or rollback.
type Deployment struct {
	App, Commit, Release, Error string
	Started, Finished           time.Time
	Success, Rollback           bool
	Steps                       []Step
}

type Step struct {
	Step    string
	Seconds float64
}

// Duration is the deployment's wall time.
func (d Deployment) Duration() time.Duration {
	if d.Finished.IsZero() || d.Started.IsZero() {
		return 0
	}
	return d.Finished.Sub(d.Started)
}

// Services is an app's managed services.
type Services struct {
	Installed, Enabled bool
	Units              []Unit
}

type Unit struct{ Name, Active, Sub string }

// Failed counts units systemd reports as failed.
func (s Services) Failed() int {
	n := 0
	for _, u := range s.Units {
		if u.Active == "failed" {
			n++
		}
	}
	return n
}

// State is one word for an app's services: running, degraded, failed,
// stopped, disabled or new (never enabled).
func (s Services) State() string {
	switch {
	case !s.Installed:
		return "new"
	case !s.Enabled:
		return "disabled"
	case s.Failed() > 0:
		return "failed"
	}
	active := 0
	for _, u := range s.Units {
		if u.Active == "active" || u.Active == "activating" || u.Active == "reloading" {
			active++
		}
	}
	switch {
	case len(s.Units) == 0 || active == len(s.Units):
		return "running"
	case active == 0:
		return "stopped"
	}
	return "degraded"
}

// BackupResult is an app's last backup attempt.
type BackupResult struct {
	LastSuccess, LastAttempt time.Time
	LastError                string
}

// Remote compares an app's upstream branch with what it serves.
type Remote struct {
	Branch           string
	Remote, Deployed string
}
