package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/term"

	"abr"
	"abr/internal/backup"
	"abr/internal/config"
	"abr/internal/host"
	"abr/internal/laravellog"
	"abr/internal/manager"
	"abr/internal/ports"
	"abr/internal/resources"
	"abr/internal/table"
	"abr/internal/tui"
)

const version = abr.Version

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "abr:", err)
		os.Exit(1)
	}
}

const usage = `Usage: abr [FLAGS] COMMAND [FLAGS] [APP...]

Commands:
  tui              Interactive application and server menu (default in a terminal)
  version          Print version and platform
  config validate  Validate TOML configuration
  config example   Print the bundled example configuration
  list             List applications
  register         Register /srv/apps/NAME, create its Ubuntu user and Laravel database
                   --canonical-host as-entered|www|non-www selects this app's host pair
  edit APP         Save app settings; deploy afterward to apply them
                   --domain HOST --web-workers N --queue-workers N --scheduler=true|false, etc.
  ports            Show reservations (--allocate reconciles config edits)
  doctor           Check configuration, reservations and app TCP listener ownership
  update           Upgrade apt packages, stable Caddy, Composer, global npm tools, Oh My Zsh and shell plugins
  setup            Install shared VPS packages, Caddy, Node 26, Redis, RoadRunner and Zsh for root and the SSH admin
                   Prompts for VPS name; --hostname NAME is scriptable; --panel-domain HOST adds the web panel
  git setup        Create/reuse one VPS GitHub SSH key (--key imports an existing key)
  composer auth    Save shared private-package credentials; prompts for email/token
                   --host HOST --username USER --password-stdin is scriptable
  composer proxy URL  Retry failed package downloads through this proxy, such as
                   socks5h://127.0.0.1:1080 (off removes it)
  clone URL NAME   Clone a GitHub SSH repository into /srv/apps/NAME
  env APP          Prepare .env when its example exists; fill managed Laravel MySQL and Redis values
  database APP     Create/verify MySQL database (--show prints credentials)
  database --admin TablePlus MySQL root connection details (--show prints password)
  database --redis-admin  TablePlus Redis connection details (--show prints the server password)
  backup APP... | --all | --due [--output-dir DIR]
                   Back up apps sequentially online using the saved backup destination;
                   --due backs up apps whose schedule is due and applies retention
                   --local keeps archives here even when a backup server is configured
                   --remote USER@HOST --remote-dir DIR verifies transfer then deletes local archive
  backup status    Show each app's backup schedule, retention and last result
  backup schedule APP... | --all --schedule 6h|daily|weekly|off [--keep N]
                   Set the same schedule and retention for many apps at once
  backup configure --host HOST --user USER --path DIR [--key FILE | --password-stdin]
                   Save backup server settings; generates a dedicated key by default
  backup test      Verify the saved SSH destination and private backup directory
  backup host-key  Show the backup server's SSH host fingerprint without trusting it
  backup trust --fingerprint SHA256:...
                   Pin a fingerprint verified against the backup server's console
  backup --output FILE.tar.gz
                   Online full-server backup including shared Redis and Caddy data
  restore FILE.tar.gz... | DIR --yes
                   Add app backups to this server, or restore everything on a fresh server;
                   DIR restores the newest app backup of each app in it
                   --name NEW restores one app backup as NEW: its project, user, MySQL
                   database and account, services and ports are renamed; domains are kept
  database backup APP... | --all --output-dir DIR
                   Export selected/all managed databases as private SQL files
  database import APP FILE.sql --yes
                   Import SQL using the selected database’s scoped account
  enable APP       Render, validate and start services
  disable APP      Stop services; retain users, databases and ports
  remove APP       Remove managed services/user; retain projects, databases and Redis data
                   --purge --yes permanently deletes this app and its data
  status [APP]     Show actual service status (--group NAME for a group's apps)
  disk [APP]       App sizes/totals and live filesystem capacity/used/available space
                   --refresh rescans; --json is scriptable; --filesystem-only skips app scans
  stats [APP]      Live CPU and memory per app and shared service (per service with APP)
                   --interval 1s sets the measurement window; --json is scriptable
  restart APP [SERVICE]  Restart managed services (web, queue, queue@1, etc.)
  restart --group NAME   Restart every app in a group, in order
  logs APP [SERVICE]     Show journal (--follow streams it)
  logs --all            Read all apps' journals in one timeline
                   --type journal|application|deployment|history --lines N (default 100)
  errors APP [ID]  Laravel log entries grouped into distinct errors, newest first;
                   ID shows one in full with its stack trace
  errors --all     Every Laravel app's errors in one list
                   --since 7d|24h|deploy --level error|warning|... --grep TEXT --json
  logs clear APP... | --all --yes
                   Clear file logs (--type all|application|deployment; default all)
  deploy APP...    Pull and build a new release while the current one serves, migrate,
                   switch to it, and roll back if it fails its health check
  deploy --all     Deploy every app, building two at once where the server allows
  deploy --group NAME [--no-pull]
                   Deploy a group's apps in its order; stops at the first failure
  releases APP     List the app's releases and which one serves
  rollback APP [--release ID]
                   Serve the previous (or the named) release again; the database is unchanged
  group list       Show groups and their apps in deploy order
  group create NAME APP...  Group related apps; APP order is the deploy order
  group apps NAME APP...    Replace a group's apps and their order
  group rename NAME NEW     Rename a group
  group delete NAME         Delete a group; its apps are kept
  group assign APP [GROUP...]
                   Set the groups APP belongs to; it deploys last in groups it joins
  artisan APP [COMMAND...]  Run Artisan as the Laravel app user (flags pass through)
  shell APP        Open a Laravel app shell; artisan cache:clear; exit to return
  panel enable --domain HOST
                   Serve the web panel at its own HTTPS domain and print a sign-in setup link
  panel status | reset | disable [--purge --yes]
                   Show the panel, issue a new setup link, or stop and remove it

Paths: --config /etc/abr/config.toml --state-dir /var/lib/abr
       --templates-dir /etc/abr/templates --apps-dir /srv/apps
Host commands require root on Ubuntu 26.04 AMD64; --dry-run previews on macOS.
Portable registration uses --config-only. Without a terminal, no arguments prints help.
`

func run(args []string, out, stderr io.Writer) error {
	m := manager.Manager{}
	h := host.Host{Output: out}
	root := flag.NewFlagSet("abr", flag.ContinueOnError)
	root.SetOutput(stderr)
	pathFlags(root, &m, "/etc/abr/config.toml", "/var/lib/abr")
	hostFlags(root, &h, "/etc/abr/templates", "/srv/apps", false)
	root.Usage = func() { fmt.Fprint(stderr, usage) }
	if err := root.Parse(args); err != nil {
		return helpError(err)
	}
	args = root.Args()
	if len(args) == 0 && terminalAvailable(out) {
		args = []string{"tui"}
	}
	if len(args) == 0 || args[0] == "help" {
		fmt.Fprint(out, usage)
		return nil
	}
	command, args := args[0], args[1:]
	if command == "panel" {
		return runPanel(args, m, h, out, stderr)
	}
	h.Activity = commandActivity(command, args)
	if command == "config" {
		if len(args) == 0 || (args[0] != "validate" && args[0] != "example") {
			return fmt.Errorf("use abr config validate or abr config example")
		}
		command, args = "config "+args[0], args[1:]
	}
	if command == "git" {
		if len(args) == 0 || args[0] != "setup" {
			return fmt.Errorf("use abr git setup [--key PATH]")
		}
		command, args = "git setup", args[1:]
	}
	if command == "composer" {
		if len(args) == 0 || (args[0] != "auth" && args[0] != "proxy") {
			return fmt.Errorf("use abr composer auth --host HOST [--username USER --password-stdin], or abr composer proxy URL|off")
		}
		command, args = "composer "+args[0], args[1:]
	}
	if command == "database" && len(args) > 0 && (args[0] == "backup" || args[0] == "import") {
		command, args = "database "+args[0], args[1:]
	}
	if command == "group" {
		if len(args) == 0 || !slices.Contains([]string{"list", "create", "apps", "rename", "delete", "assign"}, args[0]) {
			return fmt.Errorf("use abr group list|create|apps|rename|delete|assign")
		}
		command, args = "group "+args[0], args[1:]
	}
	if command == "logs" && len(args) > 0 && args[0] == "clear" {
		command, args = "logs clear", args[1:]
	}
	if command == "backup" && len(args) > 0 && (args[0] == "configure" || args[0] == "test" || args[0] == "host-key" || args[0] == "trust" || args[0] == "status" || args[0] == "schedule") {
		command, args = "backup "+args[0], args[1:]
	}
	switch command {
	case "backup", "backup configure", "backup test", "backup host-key", "backup trust", "backup status", "backup schedule", "restore", "tui", "version", "config validate", "config example", "list", "register", "edit", "ports", "doctor", "setup", "update", "git setup", "composer auth", "composer proxy", "clone", "env", "database", "database backup", "database import", "enable", "disable", "remove", "status", "disk", "stats", "restart", "logs", "logs clear", "errors", "deploy", "releases", "rollback", "artisan", "shell", "group list", "group create", "group apps", "group rename", "group delete", "group assign":
	default:
		return fmt.Errorf("unknown command %q; use abr help", command)
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	pathFlags(fs, &m, m.ConfigPath, m.StateDir)
	hostFlags(fs, &h, h.TemplatesDir, h.AppsDir, h.DryRun)
	var allocate, configOnly, noDatabase, show, databaseAdmin, redisAdmin bool
	var app config.App
	var imports portFlags
	var setup host.SetupOptions
	var deploy host.DeployOptions
	var rollbackTo string
	var gitKey, backupDirectory, fullBackupOutput string
	var hostFingerprint string
	var restore host.RestoreOptions
	var appBackup host.BackupOptions
	var destination backup.Destination
	var canonicalHost string
	var backupAll, importYes, purge, removeYes bool
	var backupSchedule string
	var backupKeep int
	var composerHost, composerUsername string
	var passwordStdin bool
	var changes config.AppChanges
	var clearLogs host.ClearLogsOptions
	var readLogs host.ReadLogsOptions
	var laravelErrors host.ErrorsOptions
	var diskUsage host.DiskOptions
	var resourceUsage host.UsageOptions
	var group string
	switch command {
	case "backup":
		fs.StringVar(&fullBackupOutput, "output", "", "online full-server backup FILE.tar.gz including shared persistence")
		fs.BoolVar(&appBackup.All, "all", false, "back up all registered apps sequentially")
		fs.StringVar(&appBackup.OutputDir, "output-dir", "", "absolute private directory for per-app archives")
		fs.StringVar(&appBackup.Remote, "remote", "", "backup SSH destination USER@HOST")
		fs.StringVar(&appBackup.RemoteDir, "remote-dir", "", "existing private directory on the backup server (0700)")
		fs.IntVar(&appBackup.SSHPort, "ssh-port", 0, "backup server SSH port (default: 22)")
		fs.BoolVar(&appBackup.Transfer, "transfer", false, "require a remote destination; remove local archive only after verified transfer")
		fs.BoolVar(&appBackup.Due, "due", false, "back up only apps whose backup schedule is due (run hourly by abr-backup.timer)")
		fs.BoolVar(&appBackup.Local, "local", false, "keep archives on this server in --output-dir, even when a backup server is configured")
	case "backup schedule":
		fs.BoolVar(&backupAll, "all", false, "apply to all registered apps")
		fs.StringVar(&backupSchedule, "schedule", "", "automatic backups: 6h (every 1-23 hours), daily, weekly or off")
		fs.IntVar(&backupKeep, "keep", -1, "newest backups to keep on the backup server, or locally without one (0 keeps all; omitted keeps each app's value)")
	case "backup configure":
		fs.StringVar(&destination.Host, "host", "", "backup server IP or hostname")
		fs.StringVar(&destination.User, "user", "", "backup server SSH user")
		fs.StringVar(&destination.Directory, "path", "", "private absolute backup directory on the backup server")
		fs.IntVar(&destination.Port, "ssh-port", 22, "backup server SSH port")
		fs.StringVar(&gitKey, "key", "", "import an unencrypted SSH private key; blank generates/reuses a dedicated key")
		fs.BoolVar(&passwordStdin, "password-stdin", false, "read the backup SSH password from stdin; never pass it as an argument")
	case "backup trust":
		fs.StringVar(&hostFingerprint, "fingerprint", "", "SHA256 host fingerprint verified against the backup server's console")
	case "restore":
		fs.BoolVar(&restore.Yes, "yes", false, "confirm SQL imports, and Redis data from a full backup")
		fs.StringVar(&restore.AdminUser, "admin-user", "", "existing administrator on this new server")
		fs.IntVar(&restore.SSHPort, "ssh-port", 0, "SSH port to preserve on this new server (default: discover)")
		fs.StringVar(&restore.Name, "name", "", "restore one app backup under this new app name, e.g. beside an app with the same name")
	case "disk":
		fs.BoolVar(&diskUsage.All, "all", false, "report all registered apps (default without APP)")
		fs.BoolVar(&diskUsage.Refresh, "refresh", false, "bypass the one-minute app-size cache")
		fs.BoolVar(&diskUsage.JSON, "json", false, "print structured measurements in bytes")
		fs.BoolVar(&diskUsage.FilesystemOnly, "filesystem-only", false, "read live filesystem space without scanning apps or querying MySQL")
	case "stats":
		fs.DurationVar(&resourceUsage.Interval, "interval", time.Second, "CPU measurement window (100ms-1m)")
		fs.BoolVar(&resourceUsage.JSON, "json", false, "print structured measurements")
	case "edit":
		fs.Var((*stringsFlag)(&app.Embedding.Paths), "embed-path", "replace embeddable paths: /banner.html or /ads/* (repeatable; empty clears)")
		fs.Var((*stringsFlag)(&app.Embedding.Origins), "embed-origin", "replace embedding origins: * for any website, self, or http(s) origin (repeatable; empty clears)")
		fs.StringVar(&app.Domain, "domain", "", "primary domain")
		fs.StringVar(&canonicalHost, "canonical-host", "", "as-entered, www or non-www")
		fs.Var((*stringsFlag)(&app.Aliases), "alias", "replace redirect domains (repeatable; empty clears)")
		fs.Var((*stringsFlag)(&app.Domains), "serving-domain", "replace additional serving domains (repeatable; empty clears)")
		fs.StringVar(&app.HealthCheck, "health-check", "", "deployment health-check URL (empty clears)")
		fs.StringVar(&app.BuildOrder, "build-order", "", "Laravel: frontend-first (default) or composer-first")
		fs.StringVar(&app.Web.Driver, "web-driver", "", "Laravel: fpm or octane")
		fs.IntVar(&app.Web.Workers, "web-workers", 0, "Octane processes or PHP-FPM max children (0 restores the default)")
		fs.IntVar(&app.Queue.Workers, "queue-workers", 0, "queue worker count (0 disables)")
		fs.BoolVar(&app.Scheduler.Enabled, "scheduler", false, "enable/disable scheduler")
		fs.BoolVar(&app.Nightwatch.Enabled, "nightwatch", false, "enable/disable Nightwatch")
		fs.BoolVar(&app.InertiaSSR.Enabled, "inertia-ssr", false, "enable/disable Inertia SSR")
		fs.StringVar(&app.Reverb.Domain, "reverb-domain", "", "Laravel Reverb WebSocket domain, e.g. ws.example.com (empty disables)")
		fs.BoolVar(&app.Database.Enabled, "database", false, "enable/disable managed database; existing data retained")
		fs.StringVar(&app.Backup.Schedule, "backup-schedule", "", "automatic backups: 6h (every 1-23 hours), daily, weekly or off")
		fs.IntVar(&app.Backup.Keep, "backup-keep", 0, "newest backups to keep on the backup server, or locally without one (0 keeps all)")
		fs.BoolVar(&configOnly, "config-only", false, "save portable config/ports without host operations")
	case "remove":
		fs.BoolVar(&purge, "purge", false, "permanently delete project, uploads, managed database/account, home, credentials and history")
		fs.BoolVar(&removeYes, "yes", false, "confirm full removal with --purge")
	case "composer auth":
		fs.StringVar(&composerHost, "host", "nova.laravel.com", "private Composer repository hostname")
		fs.StringVar(&composerUsername, "username", "", "repository username/email (default: prompt)")
		fs.BoolVar(&passwordStdin, "password-stdin", false, "read token from standard input instead of a hidden prompt")
	case "git setup":
		fs.StringVar(&gitKey, "key", "", "import an existing unencrypted SSH private key (default: generate/reuse VPS key)")
	case "ports":
		fs.BoolVar(&allocate, "allocate", false, "reserve missing endpoints; retain assignments")
	case "register":
		fs.Var((*stringsFlag)(&app.Embedding.Paths), "embed-path", "embeddable path: /banner.html or /ads/* (repeatable)")
		fs.Var((*stringsFlag)(&app.Embedding.Origins), "embed-origin", "embedding origin: * for any website, self, or http(s) origin (repeatable)")
		fs.StringVar(&app.Name, "name", "", "unique application name (required)")
		fs.StringVar(&app.Directory, "dir", "", "project directory override (default: apps-dir/NAME)")
		fs.StringVar(&app.User, "user", "", "dedicated runtime user (default: abr-NAME)")
		fs.StringVar(&app.Type, "type", "", "laravel or nuxt (required)")
		fs.StringVar(&app.Domain, "domain", "", "main domain (required)")
		fs.StringVar(&canonicalHost, "canonical-host", config.CanonicalAsEntered, "canonical host: as-entered, www or non-www (only this app's www pair)")
		fs.Var((*stringsFlag)(&app.Aliases), "alias", "redirect domain (repeatable)")
		fs.Var((*stringsFlag)(&app.Domains), "serving-domain", "additional serving domain (repeatable)")
		fs.StringVar(&app.HealthCheck, "health-check", "", "optional deployment health-check URL")
		fs.StringVar(&app.BuildOrder, "build-order", "", "Laravel: frontend-first (default) or composer-first")
		fs.StringVar(&app.Web.Driver, "web-driver", "", "Laravel: fpm (default) or octane")
		fs.IntVar(&app.Web.Workers, "web-workers", 0, "Octane processes (default 2) or PHP-FPM max children (default 8)")
		fs.IntVar(&app.Queue.Workers, "queue-workers", 0, "Laravel queue worker count")
		fs.BoolVar(&app.Scheduler.Enabled, "scheduler", false, "enable Laravel scheduler")
		fs.BoolVar(&app.Nightwatch.Enabled, "nightwatch", false, "enable Laravel Nightwatch")
		fs.BoolVar(&app.InertiaSSR.Enabled, "inertia-ssr", false, "enable Inertia SSR (bundle must honor SSR_PORT)")
		fs.StringVar(&app.Reverb.Domain, "reverb-domain", "", "enable Laravel Reverb at its own WebSocket domain, e.g. ws.example.com")
		fs.BoolVar(&configOnly, "config-only", false, "save portable config/ports only; do not create host users/databases")
		fs.BoolVar(&noDatabase, "no-database", false, "Laravel: use an existing/self-managed database")
		fs.Var(&imports, "port", "import free ENDPOINT=PORT (repeatable)")
	case "setup":
		fs.StringVar(&setup.Hostname, "hostname", "", "VPS name: Ubuntu hostname and GitHub key label (default: prompt)")
		fs.StringVar(&setup.RoadRunnerVersion, "roadrunner-version", host.DefaultRoadRunnerVersion, "shared RoadRunner release (default: latest stable in Octane-compatible 3.x series)")
		fs.StringVar(&setup.AdminUser, "admin-user", "", "existing SSH administrator (default: sudo user or root); must already have authorized keys")
		fs.IntVar(&setup.SSHPort, "ssh-port", 0, "SSH port to preserve (default: discover effective sshd ports)")
		fs.BoolVar(&setup.NoFirewall, "no-firewall", false, "leave firewall unchanged")
		fs.BoolVar(&setup.NoRedis, "no-redis", false, "skip Redis server")
		fs.BoolVar(&setup.NoImages, "no-images", false, "skip image-processing utilities")
		fs.StringVar(&setup.PanelDomain, "panel-domain", "", "also serve the web panel at this domain, such as panel.example.com")
	case "database backup":
		fs.BoolVar(&backupAll, "all", false, "export all registered managed databases")
		fs.StringVar(&backupDirectory, "output-dir", "", "private backup directory (required)")
	case "database import":
		fs.BoolVar(&importYes, "yes", false, "confirm SQL import may overwrite data")
	case "database":
		fs.BoolVar(&databaseAdmin, "admin", false, "show server admin connection details instead of an app database")
		fs.BoolVar(&redisAdmin, "redis-admin", false, "show the Redis server connection details instead of an app database")
		fs.BoolVar(&show, "show", false, "print existing/generated credentials explicitly")
	case "logs":
		fs.BoolVar(&readLogs.Follow, "follow", false, "stream journal logs (CLI only)")
		fs.BoolVar(&readLogs.All, "all", false, "read all registered apps' logs in one view")
		fs.StringVar(&readLogs.Type, "type", "journal", "logs to read: journal, application, deployment or history (deployment results)")
		fs.IntVar(&readLogs.Lines, "lines", 100, "recent lines per file or combined journal (1-1000; byte limits also apply)")
	case "errors":
		fs.BoolVar(&laravelErrors.All, "all", false, "list every Laravel app's errors together")
		fs.StringVar(&laravelErrors.Since, "since", "7d", "time window such as 30m, 24h or 7d, or deploy for since the last successful deployment")
		fs.StringVar(&laravelErrors.Level, "level", "error", "least severe level shown: debug, info, notice, warning, error, critical, alert or emergency")
		fs.StringVar(&laravelErrors.Grep, "grep", "", "only entries containing this text, ignoring case")
		fs.BoolVar(&laravelErrors.JSON, "json", false, "print structured groups")
	case "logs clear":
		fs.BoolVar(&clearLogs.All, "all", false, "clear file logs for all registered apps")
		fs.BoolVar(&clearLogs.Yes, "yes", false, "confirm permanent loss of selected log contents")
		fs.StringVar(&clearLogs.Type, "type", "all", "file logs to clear: all, application or deployment")
	case "rollback":
		fs.StringVar(&rollbackTo, "release", "", "release to serve (default: the one before the serving release)")
	case "deploy":
		fs.BoolVar(&deploy.All, "all", false, "deploy every app, building two at once where memory and CPUs allow")
		fs.BoolVar(&deploy.NoPull, "no-pull", false, "rebuild the deployed commit without git pull")
		fs.StringVar(&deploy.Group, "group", "", "deploy this group's apps in order; stop at the first failure")
	case "restart", "status":
		fs.StringVar(&group, "group", "", "act on every app in this group, in order")
	}
	parseArgs := reorderFlags(args, fs)
	if command == "artisan" {
		// Parse Abr options only before APP. Every argument after APP belongs
		// to Artisan, including --force, --help and flags named like Abr options.
		parseArgs = args
	}
	if err := fs.Parse(parseArgs); err != nil {
		return helpError(err)
	}
	positional := fs.Args()
	if command == "edit" {
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "embed-path", "embed-origin", "domain", "canonical-host", "alias", "serving-domain", "health-check", "build-order", "web-driver", "web-workers", "queue-workers", "scheduler", "nightwatch", "inertia-ssr", "reverb-domain", "database", "backup-schedule", "backup-keep":
				changes.Fields = append(changes.Fields, f.Name)
			}
		})
		// An explicit empty list flag clears the corresponding setting.
		if len(app.Aliases) == 1 && app.Aliases[0] == "" {
			app.Aliases = nil
		}
		if len(app.Domains) == 1 && app.Domains[0] == "" {
			app.Domains = nil
		}
		for _, list := range []*[]string{&app.Embedding.Paths, &app.Embedding.Origins} {
			if len(*list) == 1 && (*list)[0] == "" {
				*list = nil
			}
		}
		changes.Values, changes.CanonicalHost = app, canonicalHost
		if len(changes.Fields) == 0 {
			return fmt.Errorf("use abr edit APP with settings, for example --queue-workers 2 --scheduler=false")
		}
	}
	switch command {
	case "backup":
		if fullBackupOutput != "" {
			if len(positional) != 0 || appBackup != (host.BackupOptions{}) {
				return fmt.Errorf("--output is a separate full-server backup; use APP... or --all with --output-dir for app backups")
			}
		} else if err := appBackup.Validate(positional); err != nil {
			return err
		}
	case "backup schedule":
		if backupAll == (len(positional) > 0) || backupSchedule == "" {
			return fmt.Errorf("use abr backup schedule APP... --schedule 6h|daily|weekly|off [--keep N], or --all instead of APP...")
		}
		b := config.Backup{Schedule: backupSchedule, Keep: max(backupKeep, 0)}
		if b.Schedule == "off" {
			b.Schedule = ""
		}
		if backupKeep < -1 {
			b.Keep = backupKeep
		}
		if err := b.Validate(); err != nil {
			return err
		}
	case "restore":
		if len(positional) < 1 {
			return fmt.Errorf("use abr restore /absolute/backup.tar.gz... --yes, or abr restore /absolute/directory --yes")
		}
	case "artisan":
		if len(positional) < 1 {
			return fmt.Errorf("use abr artisan APP [COMMAND...] (Abr flags go before APP)")
		}
	case "errors":
		if (laravelErrors.All && len(positional) != 0) || (!laravelErrors.All && (len(positional) < 1 || len(positional) > 2)) {
			return fmt.Errorf("use abr errors APP [ID], or abr errors --all")
		}
	case "logs clear":
		if clearLogs.All == (len(positional) > 0) {
			return fmt.Errorf("use abr logs clear APP... --yes, or abr logs clear --all --yes")
		}
	case "database backup":
		if backupAll == (len(positional) > 0) || backupDirectory == "" {
			return fmt.Errorf("use abr database backup APP... --output-dir DIR, or --all --output-dir DIR")
		}
	case "database import":
		if len(positional) != 2 {
			return fmt.Errorf("use abr database import APP FILE.sql --yes")
		}
	case "composer proxy":
		if len(positional) != 1 {
			return fmt.Errorf("use abr composer proxy socks5h://127.0.0.1:1080, or abr composer proxy off")
		}
	case "clone":
		if len(positional) != 2 {
			return fmt.Errorf("use abr clone git@github.com:OWNER/REPO.git APP")
		}
	case "database":
		if (databaseAdmin && redisAdmin) || ((databaseAdmin || redisAdmin) && len(positional) != 0) || (!databaseAdmin && !redisAdmin && len(positional) != 1) {
			return fmt.Errorf("use abr database APP [--show], abr database --admin [--show] or abr database --redis-admin [--show]")
		}
	case "enable", "disable", "remove", "edit", "env", "shell", "releases", "rollback":
		if len(positional) != 1 {
			return fmt.Errorf("use abr %s APP", command)
		}
	case "logs":
		if readLogs.Lines < 1 || readLogs.Lines > 1000 {
			return fmt.Errorf("--lines must be between 1 and 1000")
		}
		if (readLogs.All && len(positional) != 0) || (!readLogs.All && (len(positional) < 1 || len(positional) > 2)) {
			return fmt.Errorf("use abr logs APP [SERVICE], or abr logs --all [--type journal|application|deployment|history]")
		}
	case "restart":
		if group != "" && len(positional) != 0 {
			return fmt.Errorf("use abr restart --group NAME without APP or SERVICE")
		}
		if group == "" && (len(positional) < 1 || len(positional) > 2) {
			return fmt.Errorf("use abr %s APP [SERVICE], or abr restart --group NAME", command)
		}
	case "stats":
		if resourceUsage.Interval < 100*time.Millisecond || resourceUsage.Interval > time.Minute {
			return fmt.Errorf("--interval must be between 100ms and 1m")
		}
		fallthrough
	case "status", "disk":
		if len(positional) > 1 || (group != "" && len(positional) != 0) {
			return fmt.Errorf("use abr %s [APP]", command)
		}
	case "group create", "group apps":
		if len(positional) < 2 {
			return fmt.Errorf("use abr %s NAME APP... (apps deploy in this order)", command)
		}
	case "group rename":
		if len(positional) != 2 {
			return fmt.Errorf("use abr group rename NAME NEW")
		}
	case "group delete":
		if len(positional) != 1 {
			return fmt.Errorf("use abr group delete NAME")
		}
	case "group assign":
		if len(positional) < 1 {
			return fmt.Errorf("use abr group assign APP [GROUP...]; no GROUP removes APP from all groups")
		}
	case "deploy":
	default:
		if len(positional) != 0 {
			return fmt.Errorf("%s: unexpected arguments: %s", command, strings.Join(positional, " "))
		}
	}
	if m.ConfigPath == "" || m.StateDir == "" || h.TemplatesDir == "" || h.AppsDir == "" {
		return fmt.Errorf("paths must not be empty")
	}
	var err error
	for _, path := range []*string{&m.ConfigPath, &m.StateDir, &h.TemplatesDir, &h.AppsDir} {
		*path, err = filepath.Abs(*path)
		if err != nil {
			return err
		}
	}
	h.Manager = m
	switch command {
	case "backup":
		if fullBackupOutput != "" {
			return h.FullBackup(fullBackupOutput)
		}
		return h.BackupApps(positional, appBackup)
	case "backup configure":
		destination.Auth = "key"
		if passwordStdin {
			if gitKey != "" {
				return fmt.Errorf("choose --key or --password-stdin")
			}
			destination.Auth = "password"
			if h.DryRun {
				destination.Password = "preview"
			} else {
				if err := host.Require(); err != nil {
					return err
				}
				data, err := io.ReadAll(io.LimitReader(os.Stdin, 4098))
				if err != nil || len(data) > 4097 {
					return fmt.Errorf("cannot read SSH password (max 4096 bytes)")
				}
				destination.Password = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
			}
		}
		return h.ConfigureBackup(destination, gitKey)
	case "backup test":
		return h.TestBackupDestination()
	case "backup status":
		return h.BackupStatus()
	case "backup schedule":
		return h.ScheduleBackups(positional, backupAll, backupSchedule, backupKeep)
	case "backup host-key":
		_, err := h.BackupHostKey()
		return err
	case "backup trust":
		return h.TrustBackupHostKey(hostFingerprint)
	case "restore":
		return h.RestoreArchives(positional, restore)
	case "artisan", "shell":
		if command == "shell" && !h.DryRun && !terminalAvailable(out) {
			return fmt.Errorf("shell requires a terminal; use abr artisan APP COMMAND for scripts")
		}
		process, refresh, err := h.LaravelProcess(positional[0], positional[1:], command == "shell")
		if err != nil || process == nil {
			return err
		}
		process.Stdin, process.Stdout, process.Stderr = os.Stdin, out, stderr
		err = process.Run()
		refresh()
		return err
	case "disk":
		name := ""
		if len(positional) == 1 {
			name = positional[0]
		}
		return h.DiskUsage(name, diskUsage)
	case "stats":
		name := ""
		if len(positional) == 1 {
			name = positional[0]
		}
		return h.Usage(name, resourceUsage)
	case "edit":
		if configOnly {
			if err := m.Edit(positional[0], changes, !h.DryRun); err != nil {
				return err
			}
			if h.DryRun {
				fmt.Fprintln(out, "Settings preview validated; no files changed")
			} else {
				fmt.Fprintln(out, "Settings saved; deploy on the VPS to apply them")
			}
			return nil
		}
		return h.Edit(positional[0], changes)
	case "composer auth":
		if !h.DryRun {
			if err := host.Require(); err != nil {
				return err
			}
		}
		username, password, err := composerLogin(os.Stdin, stderr, composerUsername, passwordStdin, h.DryRun)
		if err != nil {
			return err
		}
		return h.ComposerAuth(composerHost, username, password)
	case "composer proxy":
		if positional[0] == "off" {
			return h.ComposerProxy("")
		}
		return h.ComposerProxy(positional[0])
	case "git setup":
		return h.GitSetup(gitKey)
	case "clone":
		if !config.ValidName(positional[1]) {
			return fmt.Errorf("use an application name: lowercase letters, digits and hyphens; start with a letter (max 63)")
		}
		return h.Clone(positional[0], filepath.Join(h.AppsDir, positional[1]))
	case "tui":
		if !terminalAvailable(out) {
			return fmt.Errorf("tui requires terminal input and output; use abr help for scriptable commands")
		}
		base := []string{"--config", m.ConfigPath, "--state-dir", m.StateDir,
			"--templates-dir", h.TemplatesDir, "--apps-dir", h.AppsDir,
			"--dry-run=" + strconv.FormatBool(h.DryRun)}
		editorHost := h
		editorHost.Output = io.Discard
		return tui.Run(tui.Options{
			Version: version, ConfigPath: m.ConfigPath, StateDir: m.StateDir,
			TemplatesDir: h.TemplatesDir, AppsDir: h.AppsDir, DryRun: h.DryRun,
			RoadRunnerVersion: host.DefaultRoadRunnerVersion, Input: os.Stdin, Output: out,
			RunCommand: func(command []string, output io.Writer) error {
				return run(append(append([]string(nil), base...), command...), output, output)
			},
			EnvEditor:      editorHost.EnvEditor,
			ReleaseChoices: editorHost.ReleaseChoices,
			ArtisanShell: func(name string) (*exec.Cmd, func(), error) {
				return editorHost.LaravelProcess(name, nil, true)
			},
			ComposerAuth: func(repository, username, password string, output io.Writer) error {
				commandHost := h
				commandHost.Output = output
				return commandHost.ComposerAuth(repository, username, password)
			},
			BackupConfigure: func(destination backup.Destination, key string, output io.Writer) error {
				commandHost := h
				commandHost.Output = output
				return commandHost.ConfigureBackup(destination, key)
			},
			BackupHostKey: func(output io.Writer) (backup.HostKey, error) {
				commandHost := h
				commandHost.Output = output
				return commandHost.BackupHostKey()
			},
			LaravelErrors: func(name string) ([]laravellog.Group, error) {
				report, err := editorHost.ErrorReport(name, host.ErrorsOptions{})
				return report.Groups, err
			},
			Usage: func(name string, previous *resources.Sample) (resources.Report, resources.Sample, error) {
				return editorHost.UsageReport(name, previous, 500*time.Millisecond)
			},
			BackupTrust: func(fingerprint string, output io.Writer) error {
				commandHost := h
				commandHost.Output = output
				return commandHost.TrustBackupHostKey(fingerprint)
			},
		})
	case "version":
		fmt.Fprintf(out, "abr %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
	case "config example":
		data, err := abr.ExampleConfig()
		if err != nil {
			return err
		}
		_, err = out.Write(data)
		return err
	case "config validate":
		c, err := config.Load(m.ConfigPath)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Configuration valid: %d applications\n", len(c.Apps))
	case "list":
		c, err := config.Load(m.ConfigPath)
		if err != nil {
			return err
		}
		apps := table.Table{Headers: []string{"NAME", "TYPE", "WEB", "USER", "DOMAIN", "DIRECTORY"}}
		for _, a := range c.Apps {
			web := a.Web.Driver
			if a.Type == "nuxt" {
				web = "node"
			}
			apps.Rows = append(apps.Rows, append([]table.Cell{table.Styled(a.Name, table.Strong)}, table.Texts(a.Type, web, a.User, a.Domain, a.Directory)...))
		}
		return table.Write(out, apps)
	case "register":
		if app.Directory == "" {
			app.Directory = filepath.Join(h.AppsDir, app.Name)
		}
		app, err = app.WithCanonicalHost(canonicalHost)
		if err != nil {
			return err
		}
		if app.User == "" && config.ValidName(app.Name) {
			app.User = host.RuntimeUser(app.Name)
		}
		if app.Type == "laravel" {
			if app.Web.Driver == "" {
				app.Web.Driver = "fpm"
			}
			app.Database.Enabled = !noDatabase
		}
		if err := app.Validate(); err != nil {
			return err
		}
		var r ports.Registry
		if configOnly {
			if h.DryRun {
				r, err = m.PreviewRegister(app, imports)
			} else {
				r, err = m.Register(app, imports)
			}
			if err == nil {
				if h.DryRun {
					fmt.Fprintf(out, "Would register %s in config only\n", app.Name)
				} else {
					fmt.Fprintf(out, "Registered %s in config only; host user/database not created\n", app.Name)
				}
			}
		} else {
			r, err = h.Register(app, imports)
		}
		if err != nil {
			return err
		}
		var selected []ports.Assignment
		for _, assignment := range r.Assignments {
			if assignment.App == app.Name {
				selected = append(selected, assignment)
			}
		}
		return printPorts(out, selected)
	case "ports":
		var r ports.Registry
		if allocate {
			if h.DryRun {
				return fmt.Errorf("ports --allocate does not support --dry-run")
			}
			r, err = m.Allocate()
		} else {
			r, err = m.Registry()
		}
		if err != nil {
			return err
		}
		return printPorts(out, r.Assignments)
	case "doctor":
		return h.Doctor()
	case "setup":
		if setup.PanelDomain != "" {
			setup.PanelDomain = strings.ToLower(setup.PanelDomain)
			if err := config.ValidatePanelDomain(setup.PanelDomain); err != nil {
				return err
			}
		}
		name, err := setupHostname(os.Stdin, stderr, setup.Hostname, terminalAvailable(out))
		if err != nil {
			return err
		}
		setup.Hostname = name
		if err := h.Setup(setup); err != nil {
			return err
		}
		if setup.PanelDomain != "" {
			return printSetupLink(out, m.StateDir, setup.PanelDomain, h.DryRun, false)
		}
		return nil
	case "update":
		return h.Update()
	case "database backup":
		return h.BackupDatabases(positional, backupAll, backupDirectory)
	case "database import":
		return h.ImportDatabase(positional[0], positional[1], importYes)
	case "database":
		if databaseAdmin {
			return h.MySQLAdmin(show)
		}
		if redisAdmin {
			return h.RedisAdmin(show)
		}
		return h.Database(positional[0], show)
	case "env":
		return h.PrepareEnv(positional[0])
	case "enable":
		return h.Enable(positional[0])
	case "disable":
		return h.Disable(positional[0])
	case "remove":
		if purge {
			return h.Purge(positional[0], removeYes)
		}
		if removeYes {
			return fmt.Errorf("--yes is only used with remove --purge")
		}
		return h.Remove(positional[0])
	case "deploy":
		return h.Deploy(positional, deploy)
	case "releases":
		return h.Releases(positional[0])
	case "rollback":
		return h.Rollback(positional[0], rollbackTo)
	case "logs clear":
		return h.ClearLogs(positional, clearLogs)
	case "errors":
		name, id := "", ""
		if len(positional) > 0 {
			name = positional[0]
		}
		if len(positional) > 1 {
			id = positional[1]
		}
		return h.LaravelErrors(name, id, laravelErrors)
	case "restart", "logs":
		if group != "" {
			names, err := groupApps(m, group)
			if err != nil {
				return err
			}
			var failures []error
			for _, name := range names {
				if err := h.Restart(name, ""); err != nil {
					fmt.Fprintf(out, "Restart failed for %s: %v\n", name, err)
					failures = append(failures, fmt.Errorf("%s: %w", name, err))
				}
			}
			return errors.Join(failures...)
		}
		service := ""
		if len(positional) == 2 {
			service = positional[1]
		}
		if command == "restart" {
			return h.Restart(positional[0], service)
		}
		name := ""
		if len(positional) > 0 {
			name = positional[0]
		}
		return h.ReadLogs(name, service, readLogs)
	case "status":
		if len(positional) == 1 {
			return h.Status(positional[0])
		}
		if !h.DryRun {
			if err := host.Require(); err != nil {
				return err
			}
		}
		c, err := config.Load(m.ConfigPath)
		if err != nil {
			return err
		}
		var names []string
		for _, a := range c.Apps {
			names = append(names, a.Name)
		}
		if group != "" {
			if names, err = groupApps(m, group); err != nil {
				return err
			}
		}
		var failures []error
		for _, name := range names {
			if err := h.Status(name); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	case "group list":
		c, err := config.Load(m.ConfigPath)
		if err != nil {
			return err
		}
		groups := table.Table{Headers: []string{"GROUP", "APPS", "DEPLOY ORDER"}, Right: []int{1}}
		for _, g := range c.Groups {
			order := table.Text(strings.Join(g.Apps, " → "))
			if len(g.Apps) == 0 {
				order = table.Styled("no apps", table.Muted)
			}
			groups.Rows = append(groups.Rows, []table.Cell{table.Styled(g.Name, table.Strong), table.Text(strconv.Itoa(len(g.Apps))), order})
		}
		if len(groups.Rows) == 0 {
			fmt.Fprintln(out, "No groups yet; create one with abr group create NAME APP...")
			return nil
		}
		return table.Write(out, groups)
	case "group create", "group apps", "group rename", "group delete", "group assign":
		return editGroup(m, out, command, positional, !h.DryRun)
	}
	return nil
}

// groupApps lists a group's apps in order, for commands acting on each.
func groupApps(m manager.Manager, name string) ([]string, error) {
	c, err := config.Load(m.ConfigPath)
	if err != nil {
		return nil, err
	}
	g, err := c.Group(name)
	if err != nil {
		return nil, err
	}
	if len(g.Apps) == 0 {
		return nil, fmt.Errorf("group %q has no apps; add apps to it first", name)
	}
	return g.Apps, nil
}

// editGroup changes only the configuration, so a preview validates the change
// without saving it.
func editGroup(m manager.Manager, out io.Writer, command string, args []string, save bool) error {
	var err error
	var verb, done string
	switch command {
	case "group create":
		err = m.CreateGroup(args[0], args[1:], save)
		verb, done = "Create", fmt.Sprintf("group %s: %s", args[0], strings.Join(args[1:], " → "))
	case "group apps":
		err = m.SetGroupApps(args[0], args[1:], save)
		verb, done = "Save", fmt.Sprintf("group %s: %s", args[0], strings.Join(args[1:], " → "))
	case "group rename":
		err = m.RenameGroup(args[0], args[1], save)
		verb, done = "Rename", fmt.Sprintf("group %s to %s", args[0], args[1])
	case "group delete":
		err = m.DeleteGroup(args[0], save)
		verb, done = "Delete", fmt.Sprintf("group %s; its apps are kept", args[0])
	case "group assign":
		err = m.AssignGroups(args[0], args[1:], save)
		verb, done = "Save", fmt.Sprintf("%s in groups: %s", args[0], strings.Join(args[1:], ", "))
		if len(args) == 1 {
			done = args[0] + " in no groups"
		}
	}
	if err != nil {
		return err
	}
	if save {
		fmt.Fprintf(out, "%sed %s\n", strings.TrimSuffix(verb, "e"), done)
	} else {
		fmt.Fprintf(out, "Would %s %s\n", strings.ToLower(verb), done)
	}
	return nil
}

func setupHostname(input io.Reader, output io.Writer, name string, interactive bool) (string, error) {
	if name != "" {
		return name, config.ValidateHostname(name)
	}
	if !interactive {
		return "", fmt.Errorf("use abr setup --hostname NAME outside a terminal (example: my-vps)")
	}
	fmt.Fprintln(output, "VPS name · sets Ubuntu's hostname and labels the GitHub SSH key.")
	fmt.Fprintln(output, "Use lowercase letters, digits and hyphens. Example: my-vps")
	reader := bufio.NewReader(io.LimitReader(input, 4097))
	for {
		fmt.Fprint(output, "VPS name: ")
		line, err := reader.ReadString('\n')
		if err != nil || len(line) > 4096 {
			return "", fmt.Errorf("cannot read VPS name; use --hostname NAME")
		}
		name = strings.TrimSpace(line)
		if err := config.ValidateHostname(name); err != nil {
			fmt.Fprintln(output, err)
			continue
		}
		return name, nil
	}
}

func composerLogin(input io.Reader, output io.Writer, username string, passwordStdin, dryRun bool) (string, string, error) {
	if dryRun {
		return username, "", nil
	}
	if passwordStdin {
		if strings.TrimSpace(username) == "" {
			return "", "", fmt.Errorf("--password-stdin requires --username")
		}
		data, err := io.ReadAll(io.LimitReader(input, 4097))
		if err != nil || len(data) > 4096 {
			return "", "", fmt.Errorf("cannot read Composer token (max 4096 bytes)")
		}
		password := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
		if password == "" || strings.ContainsAny(password, "\x00\r\n") {
			return "", "", fmt.Errorf("Composer token must be one nonempty line")
		}
		return username, password, nil
	}
	file, ok := input.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) {
		return "", "", fmt.Errorf("use --username USER --password-stdin outside a terminal")
	}
	if username == "" {
		fmt.Fprint(output, "Composer username / email: ")
		line, err := bufio.NewReader(io.LimitReader(input, 4097)).ReadString('\n')
		if err != nil || len(line) > 4096 {
			return "", "", fmt.Errorf("cannot read Composer username")
		}
		username = strings.TrimSpace(line)
	}
	fmt.Fprint(output, "Composer token / license key (hidden): ")
	data, err := term.ReadPassword(int(file.Fd()))
	fmt.Fprintln(output)
	if err != nil {
		return "", "", fmt.Errorf("cannot read Composer token")
	}
	return username, string(data), nil
}

func terminalAvailable(out io.Writer) bool {
	file, ok := out.(*os.File)
	return ok && term.IsTerminal(int(file.Fd())) && term.IsTerminal(int(os.Stdin.Fd()))
}

func hostFlags(fs *flag.FlagSet, h *host.Host, templates, apps string, dryRun bool) {
	fs.StringVar(&h.TemplatesDir, "templates-dir", templates, "standalone template directory")
	fs.StringVar(&h.AppsDir, "apps-dir", apps, "dedicated parent directory for project clones")
	fs.BoolVar(&h.DryRun, "dry-run", dryRun, "preview host operations without commands or writes")
}

// Go's flag parser stops at the first positional argument. Permit APP --flags too.
func reorderFlags(args []string, fs *flag.FlagSet) []string {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		flags = append(flags, arg)
		name := strings.TrimLeft(arg, "-")
		if strings.Contains(name, "=") {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		boolFlag, ok := f.Value.(interface{ IsBoolFlag() bool })
		if ok && boolFlag.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return append(append(flags, "--"), positional...)
}

func helpError(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func pathFlags(fs *flag.FlagSet, m *manager.Manager, configPath, stateDir string) {
	fs.StringVar(&m.ConfigPath, "config", configPath, "TOML configuration file")
	fs.StringVar(&m.StateDir, "state-dir", stateDir, "registry and lock directory")
}

func printPorts(out io.Writer, assignments []ports.Assignment) error {
	reservations := table.Table{Headers: []string{"APP", "ENDPOINT", "PORT"}, Right: []int{2}}
	for _, a := range assignments {
		reservations.Rows = append(reservations.Rows, []table.Cell{table.Styled(a.App, table.Strong), table.Text(a.Purpose), table.Text(strconv.Itoa(a.Port))})
	}
	return table.Write(out, reservations)
}

type stringsFlag []string

func (s *stringsFlag) String() string         { return strings.Join(*s, ",") }
func (s *stringsFlag) Set(value string) error { *s = append(*s, value); return nil }

type portFlags map[string]int

func (p *portFlags) String() string { return "ENDPOINT=PORT" }
func (p *portFlags) Set(value string) error {
	parts := strings.Split(value, "=")
	if len(parts) != 2 || !ports.ValidPurpose(parts[0]) {
		return fmt.Errorf("expected ENDPOINT=PORT (octane-http, roadrunner-rpc, nuxt-http, inertia-ssr, nightwatch-ingest, reverb)")
	}
	port, err := strconv.Atoi(parts[1])
	if err != nil || port < 1024 || port > 65535 {
		return fmt.Errorf("port must be between 1024 and 65535")
	}
	if *p == nil {
		*p = portFlags{}
	}
	if _, ok := (*p)[parts[0]]; ok {
		return fmt.Errorf("duplicate endpoint %s", parts[0])
	}
	(*p)[parts[0]] = port
	return nil
}

// commandActivity names this command to other abr processes waiting for the
// host lock. Arguments carry no secrets: those are passed on stdin or in files.
func commandActivity(command string, args []string) string {
	if command == "tui" {
		return "an abr menu action"
	}
	text := strings.Join(append([]string{"abr", command}, args...), " ")
	text = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, text)
	if runes := []rune(text); len(runes) > 120 {
		text = string(runes[:117]) + "..."
	}
	return text
}
