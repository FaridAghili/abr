// Package config describes applications without inspecting the host filesystem.
package config

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

type Config struct {
	Ports  Range   `toml:"ports"`
	Apps   []App   `toml:"apps"`
	Groups []Group `toml:"groups,omitempty"`
	Panel  Panel   `toml:"panel,omitempty"`
}

// Panel is the web panel's public address. Caddy serves it over HTTPS; an
// empty domain means the panel is not enabled.
type Panel struct {
	Domain string `toml:"domain,omitempty"`
}

type Range struct {
	First int `toml:"first"`
	Last  int `toml:"last"`
}

type App struct {
	Name        string    `toml:"name"`
	Directory   string    `toml:"directory"`
	User        string    `toml:"user"`
	Type        string    `toml:"type"`
	Domain      string    `toml:"domain"`
	Aliases     []string  `toml:"aliases,omitempty"`
	Domains     []string  `toml:"domains,omitempty"`
	Embedding   Embedding `toml:"embedding,omitempty"`
	HealthCheck string    `toml:"health_check,omitempty"`
	BuildOrder  string    `toml:"build_order,omitempty"`
	Web         Web       `toml:"web,omitempty"`
	Queue       Queue     `toml:"queue,omitempty"`
	Scheduler   Component `toml:"scheduler,omitempty"`
	Nightwatch  Component `toml:"nightwatch,omitempty"`
	InertiaSSR  Component `toml:"inertia_ssr,omitempty"`
	Reverb      Reverb    `toml:"reverb,omitempty"`
	Database    Database  `toml:"database,omitempty"`
	Backup      Backup    `toml:"backup,omitempty"`
}

type Embedding struct {
	Paths   []string `toml:"paths,omitempty"`
	Origins []string `toml:"origins,omitempty"`
}

// Web selects the Laravel web server. Workers is the number of Octane
// processes or PHP-FPM's pm.max_children; 0 uses the default of each.
type Web struct {
	Driver  string `toml:"driver,omitempty"`
	Workers int    `toml:"workers,omitempty"`
}

type Queue struct {
	Workers int `toml:"workers,omitempty"`
}
type Component struct {
	Enabled bool `toml:"enabled,omitempty"`
}

// Reverb runs a Laravel Reverb WebSocket server for the app. Its own domain,
// such as ws.example.com, serves only Reverb; setting it enables Reverb.
type Reverb struct {
	Domain string `toml:"domain,omitempty"`
}

func (r Reverb) Enabled() bool { return r.Domain != "" }

type Database struct {
	Enabled bool `toml:"enabled,omitempty"`
}

// Backup schedules automatic app backups: every N hours as "Nh" (1-23),
// "daily" or "weekly". Keep retains that many newest archives; 0 keeps all.
type Backup struct {
	Schedule string `toml:"schedule,omitempty"`
	Keep     int    `toml:"keep,omitempty"`
}

var backupSchedulePattern = regexp.MustCompile(`^(?:[1-9]|1[0-9]|2[0-3])h$`)

func (b Backup) Validate() error {
	if b.Schedule != "" && b.Schedule != "daily" && b.Schedule != "weekly" && !backupSchedulePattern.MatchString(b.Schedule) {
		return fmt.Errorf("backup.schedule must be Nh (every 1-23 hours), daily or weekly")
	}
	if b.Keep < 0 || b.Keep > 1000 {
		return fmt.Errorf("backup.keep must be between 0 (keep all) and 1000")
	}
	return nil
}

// Interval is the time between scheduled backups; 0 means not scheduled.
func (b Backup) Interval() time.Duration {
	switch b.Schedule {
	case "":
		return 0
	case "daily":
		return 24 * time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	}
	hours, _ := strconv.Atoi(strings.TrimSuffix(b.Schedule, "h"))
	return time.Duration(hours) * time.Hour
}

const (
	BuildFrontendFirst = "frontend-first"
	BuildComposerFirst = "composer-first"
)

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var userPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
var hostnamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func ValidName(name string) bool { return namePattern.MatchString(name) }

// A VPS name is one DNS label, also suitable for an SSH key comment.
func ValidateHostname(name string) error {
	if !hostnamePattern.MatchString(name) || name == "localhost" {
		return fmt.Errorf("use 1–63 lowercase letters, digits or hyphens; start and end with a letter or digit (example: my-vps)")
	}
	return nil
}

func Default() Config { return Config{Ports: Range{First: 10000, Last: 19999}, Apps: []App{}} }

func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	return Parse(data)
}

func Parse(data []byte) (Config, error) {
	c := Default()
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&c); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func Encode(c Config) ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return toml.Marshal(c)
}

func (c Config) Validate() error {
	if c.Ports.First < 1024 || c.Ports.Last > 65535 || c.Ports.Last < c.Ports.First {
		return fmt.Errorf("ports: require 1024 <= first <= last <= 65535")
	}
	names, directories, domains := map[string]bool{}, map[string]string{}, map[string]string{}
	for _, a := range c.Apps {
		if err := a.Validate(); err != nil {
			return fmt.Errorf("app %q: %w", a.Name, err)
		}
		if names[a.Name] {
			return fmt.Errorf("duplicate application name %q", a.Name)
		}
		names[a.Name] = true
		dir := filepath.Clean(a.Directory)
		if owner, ok := directories[dir]; ok {
			return fmt.Errorf("apps %q and %q use the same directory", owner, a.Name)
		}
		directories[dir] = a.Name
		all := append([]string{a.Domain}, a.Aliases...)
		all = append(all, a.Domains...)
		if a.Reverb.Enabled() {
			all = append(all, a.Reverb.Domain)
		}
		for _, d := range all {
			d = strings.ToLower(d)
			if owner, ok := domains[d]; ok {
				return fmt.Errorf("duplicate domain %q in apps %q and %q", d, owner, a.Name)
			}
			domains[d] = a.Name
		}
	}
	if c.Panel.Domain != "" {
		d := c.Panel.Domain
		if err := ValidatePanelDomain(d); err != nil {
			return err
		}
		if owner, ok := domains[d]; ok {
			return fmt.Errorf("panel domain %q is already used by app %q", d, owner)
		}
	}
	if err := c.validateGroups(names); err != nil {
		return err
	}
	// Sorted, separator-terminated paths put a parent immediately before its
	// first child. Avoid comparing every pair each time a menu loads config.
	users := make(map[string]string, len(c.Apps))
	paths := make([]string, 0, len(c.Apps))
	for _, a := range c.Apps {
		if owner, ok := users[a.User]; ok {
			return fmt.Errorf("apps %q and %q share runtime user %q", owner, a.Name, a.User)
		}
		users[a.User] = a.Name
		path := strings.TrimSuffix(filepath.Clean(a.Directory), string(filepath.Separator)) + string(filepath.Separator)
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for i := 1; i < len(paths); i++ {
		if strings.HasPrefix(paths[i], paths[i-1]) {
			return fmt.Errorf("apps %q and %q have overlapping directory trees", directories[filepath.Clean(paths[i-1])], directories[filepath.Clean(paths[i])])
		}
	}
	return nil
}

func (a App) Validate() error {
	if !ValidName(a.Name) {
		return fmt.Errorf("name must start with a lowercase letter and contain only lowercase letters, digits, or hyphens (max 63 characters)")
	}
	if !filepath.IsAbs(a.Directory) || strings.ContainsAny(a.Directory, "\x00\r\n") {
		return fmt.Errorf("directory must be an absolute path")
	}
	if !userPattern.MatchString(a.User) {
		return fmt.Errorf("user must be a valid Unix username")
	}
	if a.User == "root" {
		return fmt.Errorf("runtime user must not be root")
	}
	if !validDomain(a.Domain) {
		return fmt.Errorf("invalid main domain %q", a.Domain)
	}
	for _, d := range append(append([]string{}, a.Aliases...), a.Domains...) {
		if !validDomain(d) {
			return fmt.Errorf("invalid domain %q", d)
		}
	}
	if a.Reverb.Enabled() && !validDomain(a.Reverb.Domain) {
		return fmt.Errorf("invalid Reverb domain %q", a.Reverb.Domain)
	}
	if err := a.Embedding.Validate(); err != nil {
		return err
	}
	if err := a.Backup.Validate(); err != nil {
		return err
	}
	if a.HealthCheck != "" {
		u, err := url.Parse(a.HealthCheck)
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("health_check must be an http(s) URL without embedded credentials")
		}
	}
	if a.Queue.Workers < 0 || a.Queue.Workers > 256 || a.Web.Workers < 0 || a.Web.Workers > 256 {
		return fmt.Errorf("worker counts must be between 0 and 256")
	}
	switch a.Type {
	case "laravel":
		if a.BuildOrder != "" && a.BuildOrder != BuildFrontendFirst && a.BuildOrder != BuildComposerFirst {
			return fmt.Errorf("build_order must be frontend-first or composer-first")
		}
		if a.Web.Driver != "fpm" && a.Web.Driver != "octane" {
			return fmt.Errorf("web.driver must be fpm or octane")
		}
	case "nuxt":
		if a.BuildOrder != "" || a.Web.Driver != "" || a.Web.Workers != 0 || a.Queue.Workers != 0 || a.Scheduler.Enabled || a.Nightwatch.Enabled || a.InertiaSSR.Enabled || a.Reverb.Enabled() || a.Database.Enabled {
			return fmt.Errorf("Laravel components cannot be enabled for Nuxt apps")
		}
	default:
		return fmt.Errorf("type must be laravel or nuxt")
	}
	return nil
}

// ValidatePanelDomain checks the web panel's domain before it is saved.
func ValidatePanelDomain(d string) error {
	if !validDomain(d) || strings.ToLower(d) != d {
		return fmt.Errorf("panel: domain must be a lowercase host name such as panel.example.com")
	}
	return nil
}

func validDomain(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, ch := range strings.ToLower(label) {
			if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
				return false
			}
		}
	}
	return true
}

// Endpoints returns only components with TCP listeners, in allocation order.
func (a App) Endpoints() []string {
	var purposes []string
	if a.Type == "laravel" && a.Web.Driver == "octane" {
		purposes = append(purposes, "octane-http", "roadrunner-rpc")
	}
	if a.Type == "nuxt" {
		purposes = append(purposes, "nuxt-http")
	}
	if a.InertiaSSR.Enabled {
		purposes = append(purposes, "inertia-ssr")
	}
	if a.Nightwatch.Enabled {
		purposes = append(purposes, "nightwatch-ingest")
	}
	if a.Reverb.Enabled() {
		purposes = append(purposes, "reverb")
	}
	return purposes
}
