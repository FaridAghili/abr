package main

import (
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"abr/internal/disk"
	"abr/internal/laravellog"
	"abr/internal/panel"
	"abr/internal/resources"
	"abr/internal/table"
)

// demoConfig has apps in every state the panel shows, with long names and
// domains to check that pages wrap and truncate on phones.
const demoConfig = `[ports]
first = 10000
last = 19999

[panel]
domain = "panel.example.com"

[[apps]]
name = "shop"
directory = "/srv/apps/shop"
user = "abr-shop"
type = "laravel"
domain = "shop.example.com"
health_check = "https://shop.example.com/up"
[apps.database]
enabled = true
[apps.web]
driver = "octane"
workers = 4
[apps.queue]
workers = 3
[apps.scheduler]
enabled = true
[apps.nightwatch]
enabled = true
[apps.reverb]
domain = "ws.shop.example.com"
[apps.backup]
schedule = "6h"
keep = 12

[[apps]]
name = "api"
directory = "/srv/apps/api"
user = "abr-api"
type = "laravel"
domain = "api.example.com"
[apps.database]
enabled = true
[apps.web]
driver = "fpm"
[apps.queue]
workers = 2
[apps.scheduler]
enabled = true
[apps.backup]
schedule = "daily"
keep = 14

[[apps]]
name = "portal"
directory = "/srv/apps/portal"
user = "abr-portal"
type = "laravel"
domain = "portal.example.com"
[apps.database]
enabled = true
[apps.web]
driver = "fpm"
[apps.queue]
workers = 1
[apps.scheduler]
enabled = true
[apps.backup]
schedule = "weekly"
keep = 4

[[apps]]
name = "storefront"
directory = "/srv/apps/storefront"
user = "abr-storefront"
type = "nuxt"
domain = "www.example-storefront-with-a-long-name.com"
aliases = ["example-storefront-with-a-long-name.com"]

[[apps]]
name = "docs"
directory = "/srv/apps/docs"
user = "abr-docs"
type = "nuxt"
domain = "docs.example.com"

[[apps]]
name = "billing-reconciliation-service"
directory = "/srv/apps/billing-reconciliation-service"
user = "abr-billing-reconciliation"
type = "laravel"
domain = "billing-reconciliation.internal.example.com"
[apps.database]
enabled = true
[apps.web]
driver = "fpm"

[[apps]]
name = "landing"
directory = "/srv/apps/landing"
user = "abr-landing"
type = "nuxt"
domain = "landing.example.com"

[[groups]]
name = "storefront"
apps = ["shop", "storefront"]

[[groups]]
name = "internal"
apps = ["api", "portal", "billing-reconciliation-service"]
`

// demoApp is what the backend invents for each app.
type demoApp struct {
	name, kind string
	services   []string
	state      string // running, degraded, failed, disabled or new.
	cpu        float64
	memory     uint64
	deployed   bool
}

var demoApps = []demoApp{
	{name: "shop", kind: "laravel", services: []string{"web", "queue", "scheduler", "nightwatch", "reverb"}, state: "running", cpu: 9, memory: 1400 << 20, deployed: true},
	{name: "api", kind: "laravel", services: []string{"web", "queue", "scheduler"}, state: "running", cpu: 4, memory: 620 << 20, deployed: true},
	{name: "portal", kind: "laravel", services: []string{"web", "queue", "scheduler"}, state: "failed", cpu: 2, memory: 380 << 20, deployed: true},
	{name: "storefront", kind: "nuxt", services: []string{"web"}, state: "running", cpu: 3, memory: 290 << 20, deployed: true},
	{name: "docs", kind: "nuxt", services: []string{"web"}, state: "degraded", cpu: 0.4, memory: 120 << 20, deployed: true},
	{name: "billing-reconciliation-service", kind: "laravel", services: []string{"web"}, state: "disabled", deployed: true},
	{name: "landing", kind: "nuxt", services: []string{"web"}, state: "new"},
}

func findApp(name string) (demoApp, bool) {
	for _, a := range demoApps {
		if a.name == name {
			return a, true
		}
	}
	return demoApp{}, false
}

type demoBackend struct {
	latency float64
	started time.Time
}

func newDemoBackend(latency float64) *demoBackend {
	return &demoBackend{latency: max(latency, 0), started: time.Now()}
}

// wait stands in for the time a real server takes.
func (b *demoBackend) wait(d time.Duration) {
	time.Sleep(time.Duration(float64(d) * b.latency))
}

// noise is a repeatable value from 0 to 1 for a moment and a name.
func noise(t int64, name string) float64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%d/%s", t, name)
	return float64(h.Sum64()%10000) / 10000
}

// wave is a daily rhythm: busy in the afternoon, quiet at night.
func wave(at time.Time) float64 {
	hours := float64(at.Hour()) + float64(at.Minute())/60
	return 0.5 + 0.5*math.Sin((hours-9)/24*2*math.Pi)
}

const memoryTotal = 16 << 30

func (b *demoBackend) sampleAt(at time.Time) resources.Report {
	minute := at.Unix() / 60
	day := wave(at)
	r := resources.Report{MeasuredAt: at, Interval: time.Minute}
	var memory uint64 = 3 << 30
	for _, a := range demoApps {
		if a.cpu == 0 {
			continue
		}
		cpu := a.cpu * (0.4 + day + 0.6*noise(minute, a.name))
		// A deployment-like spike now and then.
		if noise(minute/30, a.name+"spike") > 0.97 {
			cpu *= 4
		}
		mem := uint64(float64(a.memory) * (0.9 + 0.2*noise(minute/10, a.name)))
		memory += mem
		r.Apps = append(r.Apps, resources.App{Name: a.name, Kind: "app", Type: a.kind, Known: true, CPUPercent: cpu, MemoryBytes: mem,
			MemoryPercent: float64(mem) / memoryTotal * 100, Processes: 2 + 3*len(a.services), Threads: 8 * len(a.services)})
		r.Host.CPUPercent += cpu
	}
	shared := []struct {
		name   string
		cpu    float64
		memory uint64
	}{{"MySQL", 3, 2200 << 20}, {"Redis", 0.6, 180 << 20}, {"Caddy", 0.8, 90 << 20}}
	for _, s := range shared {
		cpu := s.cpu * (0.5 + day + 0.5*noise(minute, s.name))
		r.Apps = append(r.Apps, resources.App{Name: s.name, Kind: "shared", CPUPercent: cpu, MemoryBytes: s.memory, MemoryPercent: float64(s.memory) / memoryTotal * 100, Processes: 1, Threads: 12})
		r.Host.CPUPercent += cpu
		memory += s.memory
	}
	r.Host.Cores = 8
	r.Host.MemoryTotal = memoryTotal
	r.Host.MemoryUsed = memory
	r.Host.MemoryPercent = float64(memory) / memoryTotal * 100
	r.Host.SwapTotal = 2 << 30
	load := r.Host.CPUPercent / 100 * 8
	r.Host.Load = [3]float64{load, load * 0.9, load * 0.8}
	return r
}

func (b *demoBackend) Usage(name string, previous *resources.Sample) (resources.Report, resources.Sample, error) {
	b.wait(500 * time.Millisecond)
	r := b.sampleAt(time.Now())
	if name != "" {
		apps := r.Apps[:0]
		for _, a := range r.Apps {
			if a.Name == name {
				apps = append(apps, a)
			}
		}
		r.Apps = apps
	}
	for i := range r.Apps {
		r.Apps[i].Services = []resources.Service{{Name: "php8.5-fpm", CPUPercent: r.Apps[i].CPUPercent, MemoryBytes: r.Apps[i].MemoryBytes, Processes: r.Apps[i].Processes}}
	}
	return r, resources.Sample{}, nil
}

func (b *demoBackend) Filesystems() ([]disk.Filesystem, error) {
	return []disk.Filesystem{
		{Path: "/", CapacityBytes: 160 << 30, UsedBytes: 99 << 30, AvailableBytes: 61 << 30, UsedPercent: 61.9},
		{Path: "/mnt/volume-backups-fra1-01", CapacityBytes: 500 << 30, UsedBytes: 462 << 30, AvailableBytes: 38 << 30, UsedPercent: 92.4},
	}, nil
}

func (b *demoBackend) Disk(refresh bool) (disk.Report, error) {
	measured := time.Now().Add(-4 * time.Minute)
	if refresh {
		b.wait(6 * time.Second)
		measured = time.Now()
	} else {
		b.wait(2500 * time.Millisecond)
	}
	fs, _ := b.Filesystems()
	report := disk.Report{MeasuredAt: measured, Cached: !refresh, Filesystems: fs, Notes: []string{"Database sizes are estimates from MySQL's table statistics."}}
	for i, a := range demoApps {
		app := disk.App{Name: a.name, ProjectBytes: uint64(180+40*i) << 20, DeploymentBytes: uint64(600+90*i) << 20, FilesBytes: uint64(i*i) << 28, HomeBytes: 40 << 20}
		if a.kind == "laravel" {
			app.DatabaseManaged, app.DatabaseBytes = true, uint64(300*(i+1))<<20
		}
		app.TotalBytes = app.ProjectBytes + app.DeploymentBytes + app.FilesBytes + app.HomeBytes + app.DatabaseBytes
		report.Apps = append(report.Apps, app)
		report.TotalBytes += app.TotalBytes
	}
	return report, nil
}

func (b *demoBackend) Errors(name, since string) ([]laravellog.Group, *time.Time, error) {
	b.wait(1500 * time.Millisecond)
	now := time.Now()
	deployed := now.Add(-26 * time.Hour)
	var groups []laravellog.Group
	switch name {
	case "shop":
		groups = []laravellog.Group{
			{ID: "q1w2e3", Level: laravellog.Error, Exception: `Illuminate\Database\QueryException`, Message: "SQLSTATE[40001]: Serialization failure: 1213 Deadlock found when trying to get lock; try restarting transaction (Connection: mysql, SQL: update `inventory_reservations` set `released_at` = 2026-12-11 08:14:02 where `order_id` = 99812)", Location: "app/Services/Inventory/ReservationManager.php:214", Count: 37, First: now.Add(-20 * time.Hour), Last: now.Add(-12 * time.Minute), New: true},
			{ID: "r4t5y6", Level: laravellog.Critical, Exception: `GuzzleHttp\Exception\ConnectException`, Message: "cURL error 28: Operation timed out after 10001 milliseconds with 0 bytes received for https://api.payment-provider.example.com/v3/payment_intents/pi_3QhZ8k2eZvKYlo2C1abcdefgh/confirm", Location: "vendor/guzzlehttp/guzzle/src/Handler/CurlFactory.php:275", Count: 5, First: now.Add(-3 * time.Hour), Last: now.Add(-50 * time.Minute), New: true},
			{ID: "u7i8o9", Level: laravellog.Warning, Message: "Cart total recalculated for a stale session", Location: "app/Http/Controllers/CartController.php:88", Count: 214, First: now.Add(-6 * 24 * time.Hour), Last: now.Add(-2 * time.Minute)},
			{ID: "p0a1s2", Level: laravellog.Error, Exception: `Symfony\Component\HttpKernel\Exception\NotFoundHttpException`, Message: "The route products/limited-edition-holiday-bundle-2026-with-extra-long-slug could not be found.", Location: "vendor/laravel/framework/src/Illuminate/Routing/AbstractRouteCollection.php:45", Count: 12, First: now.Add(-4 * 24 * time.Hour), Last: now.Add(-5 * time.Hour)},
		}
	case "portal":
		groups = []laravellog.Group{
			{ID: "d3f4g5", Level: laravellog.Error, Exception: `RedisException`, Message: "Connection refused", Location: "vendor/laravel/framework/src/Illuminate/Redis/Connectors/PhpRedisConnector.php:159", Count: 1290, First: now.Add(-40 * time.Minute), Last: now.Add(-1 * time.Minute), New: true},
		}
	}
	var kept []laravellog.Group
	for _, g := range groups {
		switch {
		case since == "1h" && now.Sub(g.Last) > time.Hour,
			since == "24h" && now.Sub(g.Last) > 24*time.Hour,
			since == "deploy" && !g.New:
			continue
		}
		kept = append(kept, g)
	}
	return kept, &deployed, nil
}

func commit(seed string) string {
	h := fnv.New64a()
	io.WriteString(h, seed)
	sum := h.Sum64()
	return fmt.Sprintf("%016x%016x%08x", sum, sum^0x9e3779b97f4a7c15, uint32(sum>>16))
}

func release(at time.Time, c string) string {
	return at.UTC().Format("20060102T150405Z") + "-" + c[:7]
}

func (b *demoBackend) Releases(name string) (string, []string, error) {
	b.wait(100 * time.Millisecond)
	a, ok := findApp(name)
	if !ok || !a.deployed {
		return "", nil, nil
	}
	ds, _ := b.Deployments(name, 10)
	var live string
	var others []string
	for _, d := range ds {
		if !d.Success || d.Rollback {
			continue
		}
		if live == "" {
			live = d.Release
		} else if len(others) < 3 {
			others = append(others, d.Release)
		}
	}
	return live, others, nil
}

func (b *demoBackend) Deployments(name string, limit int) ([]panel.Deployment, error) {
	a, ok := findApp(name)
	if !ok || !a.deployed {
		return nil, nil
	}
	steps := []string{"fetch", "release", "composer install", "npm ci", "npm run build", "migrate", "cache", "switch", "restart", "health check"}
	if a.kind == "nuxt" {
		steps = []string{"fetch", "release", "npm ci", "npm run build", "switch", "restart", "health check"}
	}
	var result []panel.Deployment
	start := b.started.Truncate(time.Hour).Add(-time.Duration(len(name)) * 37 * time.Minute)
	for i := range 14 {
		at := start.Add(-time.Duration(i) * (19*time.Hour + time.Duration(len(name))*11*time.Minute))
		c := commit(fmt.Sprintf("%s-%d", name, i))
		d := panel.Deployment{App: name, Commit: c, Release: release(at, c), Started: at, Success: true}
		total := 0.0
		for j, s := range steps {
			sec := 0.4 + 8*noise(int64(i*31+j), name)
			if strings.HasPrefix(s, "npm run") || s == "composer install" {
				sec += 25
			}
			d.Steps = append(d.Steps, panel.Step{Step: s, Seconds: math.Round(sec*10) / 10})
			total += sec
		}
		switch {
		case name == "portal" && i == 0:
			d.Success = false
			d.Steps = d.Steps[:6]
			d.Error = "migrate failed: SQLSTATE[42S21]: Column already exists: 1060 Duplicate column name 'archived_at' (Connection: mysql, SQL: alter table `tickets` add `archived_at` timestamp null)\nThe previous release keeps serving."
			total /= 2
		case i == 3 && name == "shop":
			d.Success = false
			d.Steps = d.Steps[:9]
			d.Error = "health check failed: https://shop.example.com/up answered 502 after 30 seconds; rolled back to the previous release"
		case i == 5:
			d.Rollback = true
			d.Steps = []panel.Step{{Step: "switch", Seconds: 0.3}, {Step: "restart", Seconds: 2.1}}
			total = 2.4
		}
		d.Finished = at.Add(time.Duration(total * float64(time.Second)))
		result = append(result, d)
		if len(result) == limit {
			break
		}
	}
	return result, nil
}

func (b *demoBackend) Services() (map[string]panel.Services, error) {
	b.wait(150 * time.Millisecond)
	result := map[string]panel.Services{}
	for _, a := range demoApps {
		s := panel.Services{Installed: a.state != "new", Enabled: a.state != "new" && a.state != "disabled"}
		for i, svc := range a.services {
			u := panel.Unit{Name: "abr-" + a.name + "-" + svc + ".service", Active: "active", Sub: "running"}
			switch {
			case !s.Enabled:
				u.Active, u.Sub = "inactive", "dead"
			case a.state == "failed" && svc == "queue":
				u.Active, u.Sub = "failed", "failed"
			case a.state == "degraded" && i == 0:
				u.Active, u.Sub = "activating", "auto-restart"
			}
			s.Units = append(s.Units, u)
		}
		result[a.name] = s
	}
	return result, nil
}

func (b *demoBackend) Backups() (map[string]panel.BackupResult, error) {
	now := time.Now()
	return map[string]panel.BackupResult{
		"shop":   {LastSuccess: now.Add(-2 * time.Hour), LastAttempt: now.Add(-2 * time.Hour)},
		"api":    {LastSuccess: now.Add(-9 * time.Hour), LastAttempt: now.Add(-9 * time.Hour)},
		"portal": {LastSuccess: now.Add(-8 * 24 * time.Hour), LastAttempt: now.Add(-20 * time.Hour), LastError: "ssh: connect to host backup.example.com port 22: Connection timed out"},
	}, nil
}

func (b *demoBackend) ReadEnv(name string) ([]byte, bool, error) {
	b.wait(100 * time.Millisecond)
	a, ok := findApp(name)
	if !ok || a.state == "new" {
		return nil, false, nil
	}
	return []byte(`APP_NAME="` + name + `"
APP_ENV=production
APP_KEY=base64:3q2+7wAbCdEfGhIjKlMnOpQrStUvWxYz0123456789+/AbCdE=
APP_DEBUG=false
APP_URL=https://` + name + `.example.com

LOG_CHANNEL=daily
LOG_LEVEL=warning

DB_CONNECTION=mysql
DB_HOST=127.0.0.1
DB_PORT=3306
DB_DATABASE=` + name + `
DB_USERNAME=` + name + `
DB_PASSWORD=vY8#kQ2!mZ7pL4@xN9wR3tB6

REDIS_HOST=127.0.0.1
REDIS_PASSWORD=Tq7mWx2Lp9Rv4Nz8Kc3Hb6Jd
REDIS_DB=3

MAIL_MAILER=smtp
MAIL_HOST=smtp.mailprovider.example.com
MAIL_FROM_ADDRESS="no-reply@` + name + `.example.com"

PAYMENT_SECRET=preview-only-made-up-value-that-is-long-enough-to-wrap-on-a-phone-0000
SENTRY_LARAVEL_DSN=https://0123456789abcdef0123456789abcdef@o123456.ingest.sentry.example.com/4504123456789
`), true, nil
}

func (b *demoBackend) SaveEnv(string, []byte) error {
	b.wait(300 * time.Millisecond)
	return nil
}

func (b *demoBackend) Remote(name string) (panel.Remote, error) {
	b.wait(800 * time.Millisecond)
	return panel.Remote{Branch: "main", Remote: commit(name + "-0"), Deployed: commit(name + "-0")}, nil
}

// Run answers the read-only commands pages show.
func (b *demoBackend) Run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return nil
	}
	rest := args[1:]
	switch args[0] {
	case "status":
		b.wait(1200 * time.Millisecond)
		return demoStatus(rest[0], out)
	case "backup":
		b.wait(1000 * time.Millisecond)
		fmt.Fprintln(out, "Backup server: backup@backup.example.com:/srv/backups/web-1 (port 22), trusted")
		return table.Write(out, table.Table{Headers: []string{"APP", "SCHEDULE", "KEEP", "LAST BACKUP", "SIZE", "RESULT"}, Right: []int{2, 4}, Rows: [][]table.Cell{
			{table.Styled("shop", table.Strong), table.Text("every 6h"), table.Text("12"), table.Text("2h ago"), table.Text("1.4 GB"), table.Styled("ok", table.Good)},
			{table.Styled("api", table.Strong), table.Text("daily"), table.Text("14"), table.Text("9h ago"), table.Text("310 MB"), table.Styled("ok", table.Good)},
			{table.Styled("portal", table.Strong), table.Text("weekly"), table.Text("4"), table.Text("8d ago"), table.Text("95 MB"), table.Styled("ssh: connect to host backup.example.com port 22: Connection timed out", table.Bad)},
			{table.Styled("storefront", table.Strong), table.Styled("off", table.Muted), table.Text("—"), table.Styled("never", table.Muted), table.Text("—"), table.Styled("—", table.Muted)},
		}})
	case "doctor":
		b.wait(3500 * time.Millisecond)
		return demoDoctor(out)
	case "ports":
		b.wait(400 * time.Millisecond)
		t := table.Table{Title: "Ports", Headers: []string{"APP", "SERVICE", "PORT", "STATE"}, Right: []int{2}}
		port := 10000
		for _, a := range demoApps {
			for _, s := range a.services {
				if s == "web" || s == "reverb" {
					state := table.Styled("listening", table.Good)
					if a.state == "disabled" || a.state == "new" {
						state = table.Styled("free", table.Muted)
					}
					t.Rows = append(t.Rows, []table.Cell{table.Styled(a.name, table.Strong), table.Text(s), table.Text(fmt.Sprint(port)), state})
					port++
				}
			}
		}
		return table.Write(out, t)
	case "logs":
		b.wait(1000 * time.Millisecond)
		return demoLogs(rest, out)
	case "errors":
		b.wait(1500 * time.Millisecond)
		if len(rest) >= 2 && !strings.HasPrefix(rest[1], "-") {
			return demoErrorDetail(rest[0], rest[1], out)
		}
		return table.Write(out, table.Table{Headers: []string{"APP", "ERROR", "COUNT", "LAST"}, Right: []int{2}, Rows: [][]table.Cell{
			{table.Styled("portal", table.Strong), table.Styled("RedisException: Connection refused", table.Bad), table.Text("1290"), table.Text("1m ago")},
			{table.Styled("shop", table.Strong), table.Styled("QueryException: SQLSTATE[40001]: Serialization failure: 1213 Deadlock found when trying to get lock", table.Bad), table.Text("37"), table.Text("12m ago")},
			{table.Styled("shop", table.Strong), table.Text("Cart total recalculated for a stale session"), table.Text("214"), table.Text("2m ago")},
		}})
	case "disk":
		b.wait(2000 * time.Millisecond)
		return table.Write(out, table.Table{Headers: []string{"PART", "SIZE"}, Right: []int{1}, Rows: [][]table.Cell{
			table.Texts("Project", "220 MB"), table.Texts("Releases (4)", "690 MB"), table.Texts("Uploads", "1.2 GB"), table.Texts("Home", "40 MB"), table.Texts("Database (estimated)", "600 MB"), {table.Styled("Total", table.Strong), table.Styled("2.7 GB", table.Strong)},
		}})
	case "database":
		b.wait(600 * time.Millisecond)
		user := "root"
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			user = rest[0]
		} else if slices.Contains(rest, "--redis-admin") {
			user = "default"
		}
		return table.Write(out, table.Table{Headers: []string{"SETTING", "VALUE"}, Rows: [][]table.Cell{
			table.Texts("Host", "127.0.0.1"), table.Texts("Port", "3306"), table.Texts("Database", user), table.Texts("Username", user),
			table.Texts("Password", "Xk9#vQ2mL7pZ4wR8tN3bH6jD1cF5gS0aE2yU7iO4"),
			table.Texts("SSH tunnel", "ssh -L 3307:127.0.0.1:3306 ubuntu@web-1.example.com"),
		}})
	}
	fmt.Fprintf(out, "abr %s: nothing to show in the preview.\n", strings.Join(args, " "))
	return nil
}

func demoStatus(name string, out io.Writer) error {
	a, _ := findApp(name)
	fmt.Fprintf(out, "%s serves https://%s.example.com from /srv/apps/%s/current\n", name, name, name)
	t := table.Table{Title: "Services", Headers: []string{"SERVICE", "UNIT", "STATE", "SINCE", "MEMORY"}, Right: []int{4}}
	for i, s := range a.services {
		state := table.Styled("running", table.Good)
		switch {
		case a.state == "disabled":
			state = table.Styled("disabled", table.Muted)
		case a.state == "new":
			state = table.Styled("not installed", table.Muted)
		case a.state == "failed" && s == "queue":
			state = table.Styled("failed (exit 1, restarted 5 times)", table.Bad)
		case a.state == "degraded" && i == 0:
			state = table.Styled("restarting", table.Warn)
		}
		t.Rows = append(t.Rows, []table.Cell{table.Styled(s, table.Strong), table.Styled("abr-"+name+"-"+s+".service", table.Muted), state, table.Text("Dec 10, 09:14"), table.Text(fmt.Sprintf("%d MB", 40+60*i))})
	}
	if err := table.Write(out, t); err != nil {
		return err
	}
	return table.Write(out, table.Table{Title: "Checks", Headers: []string{"CHECK", "RESULT"}, Rows: [][]table.Cell{
		{table.Text("HTTPS certificate"), table.Styled("valid until Mar 9, 2027", table.Good)},
		{table.Text("Health check"), table.Styled("200 OK in 84 ms", table.Good)},
		{table.Text("Disk"), table.Text("2.7 GB")},
	}})
}

func demoDoctor(out io.Writer) error {
	ok := func(s string) table.Cell { return table.Styled(s, table.Good) }
	rows := [][]table.Cell{
		{table.Text("Ubuntu"), ok("ok"), table.Text("24.04.3 LTS (noble), kernel 6.8.0-90-generic")},
		{table.Text("Caddy"), ok("ok"), table.Text("2.10.2, serving 9 sites")},
		{table.Text("PHP"), ok("ok"), table.Text("8.5.1 with 27 extensions")},
		{table.Text("Node.js"), ok("ok"), table.Text("24.12.0")},
		{table.Text("MySQL"), ok("ok"), table.Text("8.4.7, 5 databases")},
		{table.Text("Redis"), ok("ok"), table.Text("8.2.3, password required")},
		{table.Text("Fail2ban"), ok("ok"), table.Text("3 jails, 14 addresses banned")},
		{table.Text("Firewall"), ok("ok"), table.Text("UFW allows 22/tcp, 80/tcp, 443/tcp, 443/udp")},
		{table.Text("Swap"), table.Styled("warning", table.Warn), table.Text("2 GB, 0% used; consider 4 GB for 16 GB of memory")},
		{table.Text("Reboot"), table.Styled("warning", table.Warn), table.Text("A kernel update needs a reboot: /var/run/reboot-required exists since Dec 9")},
		{table.Text("Backups"), table.Styled("failed", table.Bad), table.Text("portal: ssh: connect to host backup.example.com port 22: Connection timed out")},
		{table.Text("Time"), ok("ok"), table.Text("synchronized with ntp.ubuntu.com")},
	}
	return table.Write(out, table.Table{Headers: []string{"CHECK", "STATUS", "DETAIL"}, Rows: rows})
}

func demoLogs(args []string, out io.Writer) error {
	kind := "journal"
	var apps []string
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "--type="):
			kind = strings.TrimPrefix(a, "--type=")
		case a == "--all":
			for _, d := range demoApps {
				apps = append(apps, d.name)
			}
		case !strings.HasPrefix(a, "-") && len(apps) == 0:
			apps = append(apps, a)
		}
	}
	now := time.Now()
	for _, name := range apps {
		if len(apps) > 1 {
			fmt.Fprintf(out, "==> %s <==\n", name)
		}
		for i := 12; i > 0; i-- {
			at := now.Add(-time.Duration(i) * 97 * time.Second).Format("Jan 02 15:04:05")
			switch kind {
			case "application":
				fmt.Fprintf(out, "[%s] production.ERROR: SQLSTATE[40001]: Serialization failure: 1213 Deadlock found when trying to get lock; try restarting transaction {\"userId\":4412,\"exception\":\"[object] (Illuminate\\\\Database\\\\QueryException(code: 40001) at /srv/apps/%s/releases/20261211T093012Z-a1b2c3d/vendor/laravel/framework/src/Illuminate/Database/Connection.php:825)\"}\n", at, name)
			case "deployment", "history":
				fmt.Fprintf(out, "%s deploy %s: step %d finished in %.1fs\n", at, name, 13-i, 0.5+noise(int64(i), name)*20)
			default:
				fmt.Fprintf(out, "%s web-1 abr-%s-web[%d]: GET /api/v2/catalog/products?filter[category]=seasonal&include=variants,images,inventory&page[size]=48 200 84ms\n", at, name, 41000+i)
			}
		}
	}
	return nil
}

func demoErrorDetail(name, id string, out io.Writer) error {
	fmt.Fprintf(out, "%s · error %s\n\n", name, id)
	fmt.Fprintln(out, `[2026-12-11 08:14:02] production.ERROR: SQLSTATE[40001]: Serialization failure: 1213 Deadlock found when trying to get lock; try restarting transaction (Connection: mysql, SQL: update inventory_reservations set released_at = 2026-12-11 08:14:02 where order_id = 99812)`)
	fmt.Fprintln(out, "#0 /srv/apps/"+name+"/releases/20261211T093012Z-a1b2c3d/vendor/laravel/framework/src/Illuminate/Database/Connection.php(779): Illuminate\\Database\\Connection->runQueryCallback('update `invento...', Array, Object(Closure))")
	for i := 1; i < 14; i++ {
		fmt.Fprintf(out, "#%d /srv/apps/%s/releases/20261211T093012Z-a1b2c3d/vendor/laravel/framework/src/Illuminate/Pipeline/Pipeline.php(%d): Illuminate\\Pipeline\\Pipeline->Illuminate\\Pipeline\\{closure}(Object(Illuminate\\Http\\Request))\n", i, name, 160+i)
	}
	return table.Write(out, table.Table{Headers: []string{"FIELD", "VALUE"}, Rows: [][]table.Cell{
		table.Texts("Seen", "37 times"), table.Texts("First", "20h ago"), table.Texts("Last", "12m ago"), table.Texts("Location", "app/Services/Inventory/ReservationManager.php:214"),
	}})
}
