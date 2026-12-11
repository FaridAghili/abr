package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"abr/internal/table"
)

// demoJob prints invented output for the commands jobs run, at a pace like
// a real server's. Deploying portal fails, to show a failed job.
type demoJob struct{ latency float64 }

func (j demoJob) pause(d time.Duration) {
	time.Sleep(time.Duration(float64(d) * j.latency))
}

func (j demoJob) lines(out io.Writer, gap time.Duration, lines ...string) {
	for _, l := range lines {
		fmt.Fprintln(out, l)
		j.pause(gap)
	}
}

func (j demoJob) run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return nil
	}
	switch args[0] {
	case "deploy":
		var apps []string
		if slices.Contains(args, "--all") {
			for _, a := range demoApps {
				if a.state != "disabled" {
					apps = append(apps, a.name)
				}
			}
		} else {
			apps = args[1:2]
		}
		for _, name := range apps {
			if err := j.deploy(name, !slices.Contains(args, "--no-pull"), out); err != nil {
				return err
			}
		}
		return nil
	case "restart", "enable", "disable":
		j.lines(out, 700*time.Millisecond, "Restarting abr-"+strings.Join(args[1:], "-")+" services…", "web: restarted", "queue: restarted", "Done.")
		return nil
	case "backup":
		if len(args) > 1 && (args[1] == "schedule" || args[1] == "configure" || args[1] == "trust" || args[1] == "test") {
			j.lines(out, 800*time.Millisecond, "Connecting to backup.example.com:22…", "Connected; /srv/backups/web-1 is writable.", "Saved.")
			return nil
		}
		for _, name := range args[1:] {
			if strings.HasPrefix(name, "-") {
				continue
			}
			j.lines(out, 600*time.Millisecond, "Backing up "+name+"…", "  database: 412 MB dumped", "  .env and uploads: 1.1 GB", "  archive: /var/backups/abr/apps/"+name+"-20261211T101500Z.tar.gz (1.3 GB)", "  copied to backup.example.com in 42s")
		}
		return table.Write(out, table.Table{Headers: []string{"APP", "ARCHIVE", "SIZE"}, Right: []int{2}, Rows: [][]table.Cell{table.Texts("shop", "shop-20261211T101500Z.tar.gz", "1.3 GB")}})
	case "update", "setup":
		lines := []string{"Reading package lists…", "Upgrading 23 packages: php8.5-cli php8.5-fpm php8.5-mysql caddy nodejs mysql-server-8.4 …"}
		for i := 1; i <= 10; i++ {
			lines = append(lines, fmt.Sprintf("Unpacking package %d of 23 (%d%%)", i*2, i*9))
		}
		lines = append(lines, "Refreshing Abr templates", "Restarting php8.5-fpm", "Restarting caddy", "Done. A kernel update needs a reboot, which you start yourself.")
		j.lines(out, 900*time.Millisecond, lines...)
		return nil
	}
	j.lines(out, 800*time.Millisecond, "abr "+strings.Join(args, " "), "Working…", "Done.")
	return nil
}

func (j demoJob) deploy(name string, pull bool, out io.Writer) error {
	a, _ := findApp(name)
	fmt.Fprintf(out, "Deploying %s\n", name)
	if pull {
		j.lines(out, 900*time.Millisecond, "Fetching origin/main from git@github.com:example/"+name+".git", "Now at 4f9c2ab Update checkout flow and payment retries")
	}
	j.lines(out, 500*time.Millisecond, "Building release 20261211T101500Z-4f9c2ab in /srv/apps/"+name+"/releases")
	if a.kind == "laravel" {
		j.lines(out, 400*time.Millisecond,
			"composer install --no-dev --optimize-autoloader",
			"  Installing dependencies from lock file",
			"  Package operations: 0 installs, 4 updates, 0 removals",
			"  Generating optimized autoload files",
		)
	}
	j.lines(out, 350*time.Millisecond, "npm ci", "  added 812 packages in 14s", "npm run build", "  vite v7.2.4 building for production…", "  ✓ 1843 modules transformed.", "  ✓ built in 11.42s")
	if a.kind == "laravel" {
		fmt.Fprintln(out, "php artisan migrate --force")
		j.pause(1500 * time.Millisecond)
		if name == "portal" {
			fmt.Fprintln(out, "  2026_12_10_120000_add_archived_at_to_tickets ......... FAIL")
			fmt.Fprintln(out, "The previous release keeps serving.")
			return errors.New("migrate failed: SQLSTATE[42S21]: Column already exists: 1060 Duplicate column name 'archived_at'")
		}
		j.lines(out, 400*time.Millisecond, "  2026_12_10_120000_create_coupon_redemptions_table ... 38ms DONE", "php artisan optimize")
	}
	j.lines(out, 600*time.Millisecond, "Switching current to the new release", "Restarting services", "Health check https://"+name+".example.com/up: 200 OK in 91 ms", "Deployed "+name+" in 38s.")
	return nil
}
