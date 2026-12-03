package host

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"abr/internal/config"
	"abr/internal/laravellog"
	"abr/internal/table"
)

type ErrorsOptions struct {
	All, JSON bool
	// Since is a window such as 24h or 7d, or "deploy" for errors since the
	// app's last successful deployment.
	Since string
	// Level is the least severe level shown; error by default.
	Level string
	// Grep keeps only entries containing this text, ignoring case.
	Grep string
}

// ErrorReport is one Laravel app's grouped log entries.
type ErrorReport struct {
	App   string    `json:"app"`
	Since time.Time `json:"since"`
	Level string    `json:"level"`
	Files []string  `json:"files"`
	// Entries counts the matching entries in Groups.
	Entries int `json:"entries"`
	// Partial reports that older log content was not read to bound the work.
	Partial  bool               `json:"partial"`
	Deployed *time.Time         `json:"last_deployment,omitempty"`
	Groups   []laravellog.Group `json:"groups"`
	// directory locates frames relative to the project in descriptions.
	directory string
}

// errorBudget bounds how many bytes of log one app's report reads.
const errorBudget = 64 << 20

// LaravelErrors lists an app's distinct errors, or describes one by its ID.
func (h Host) LaravelErrors(name, id string, o ErrorsOptions) error {
	if o.All == (name != "") || (o.All && id != "") {
		return fmt.Errorf("select APP [ID] or --all")
	}
	if err := h.guard(); err != nil {
		return err
	}
	cfg, err := config.Load(h.Manager.ConfigPath)
	if err != nil {
		return err
	}
	apps, err := selectedApps(cfg, name)
	if err != nil {
		return err
	}
	apps = slices.DeleteFunc(apps, func(a config.App) bool { return a.Type != "laravel" })
	if len(apps) == 0 {
		if name != "" {
			return fmt.Errorf("%s is not a Laravel app; read its logs with abr logs %s", name, name)
		}
		return fmt.Errorf("no Laravel apps registered")
	}
	budget := int64(errorBudget)
	if o.All {
		budget = max(budget/int64(len(apps)), 4<<20)
	}
	var reports []ErrorReport
	var failures []error
	for _, app := range apps {
		report, err := h.errorReport(app, o, budget)
		if err != nil {
			if !o.All {
				return err
			}
			failures = append(failures, fmt.Errorf("%s: %w", app.Name, err))
			continue
		}
		reports = append(reports, report)
	}
	if h.DryRun {
		return errors.Join(failures...)
	}
	if id != "" {
		return h.describeError(reports[0], id, o)
	}
	if o.JSON {
		var value any = reports
		if !o.All {
			value = reports[0]
		}
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		h.say("%s", data)
		return errors.Join(failures...)
	}
	if err := h.writeErrorTable(reports, o.All); err != nil {
		return err
	}
	return errors.Join(failures...)
}

// ErrorReport groups one Laravel app's recent log entries, for the TUI.
func (h Host) ErrorReport(name string, o ErrorsOptions) (ErrorReport, error) {
	if err := h.guard(); err != nil {
		return ErrorReport{}, err
	}
	a, _, err := h.application(name)
	if err != nil {
		return ErrorReport{}, err
	}
	if a.Type != "laravel" {
		return ErrorReport{}, fmt.Errorf("%s is not a Laravel app", name)
	}
	return h.errorReport(a, o, errorBudget)
}

func (h Host) errorReport(app config.App, o ErrorsOptions, budget int64) (ErrorReport, error) {
	report := ErrorReport{App: app.Name, Groups: []laravellog.Group{}, Files: []string{}, directory: app.Directory}
	level := laravellog.Error
	if o.Level != "" {
		var ok bool
		if level, ok = laravellog.ParseLevel(o.Level); !ok {
			return report, fmt.Errorf("--level must be debug, info, notice, warning, error, critical, alert or emergency")
		}
	}
	report.Level = level.String()
	deployed, hasDeploy, err := h.lastDeployment(app)
	if err != nil {
		return report, err
	}
	if hasDeploy {
		report.Deployed = &deployed
	}
	switch o.Since {
	case "deploy":
		if !hasDeploy {
			return report, fmt.Errorf("%s has no successful deployment yet; use --since 24h", app.Name)
		}
		report.Since = deployed
	default:
		window, err := laravellog.Since(cmp.Or(o.Since, "7d"))
		if err != nil {
			return report, fmt.Errorf("--since: %w, or deploy", err)
		}
		report.Since = time.Now().Add(-window)
	}
	logs := filepath.Join(app.Directory, "storage/logs")
	if h.DryRun {
		h.say("Would group %s's %s entries at %s or above since %s from %s", app.Name, cmp.Or(o.Grep, "all"), level, report.Since.Format(time.DateTime), logs)
		return report, nil
	}
	if err := h.project(app); err != nil {
		return report, err
	}
	root, err := openLogDirectory(h.path(app.Directory), "storage/logs")
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, err
	}
	defer root.Close()
	var files []logEntry
	entries := 0
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entries++; entries > 10000 {
			return fmt.Errorf("log directory exceeds 10000 entries; archive old logs before viewing")
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".log") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		// A file last written before the window holds no entry inside it.
		if info.Mode().IsRegular() && !info.ModTime().Before(report.Since) {
			files = append(files, logEntry{root: root, name: path, display: filepath.Join("storage/logs", path), updated: info.ModTime()})
		}
		return nil
	})
	if err != nil {
		return report, err
	}
	slices.SortFunc(files, func(a, b logEntry) int { return b.updated.Compare(a.updated) })
	grep := strings.ToLower(o.Grep)
	collector := laravellog.Collector{Directory: app.Directory}
	// Entries before covered may be unread, so first sightings after it
	// are only known to be new when the deployment came after it.
	var covered time.Time
	for _, file := range files {
		if budget <= 0 {
			report.Partial = true
			break
		}
		read, first, err := h.groupLog(file, budget, report.Since, level, grep, &collector, &report.Entries)
		if err != nil {
			return report, fmt.Errorf("%s: %w", file.display, err)
		}
		budget -= read.size
		report.Files = append(report.Files, file.display)
		if read.cut {
			report.Partial = true
			if first.After(covered) {
				covered = first
			}
		}
	}
	report.Groups = collector.Groups()
	if hasDeploy && deployed.After(report.Since) && !deployed.Before(covered) {
		for i := range report.Groups {
			report.Groups[i].New = !report.Groups[i].First.Before(deployed)
		}
	}
	return report, nil
}

type logRead struct {
	size int64
	cut  bool
}

// groupLog adds the matching entries of file's newest budget bytes. It
// returns the time of the first entry it read, from which on the file is
// complete.
func (h Host) groupLog(file logEntry, budget int64, since time.Time, level laravellog.Level, grep string, collector *laravellog.Collector, count *int) (logRead, time.Time, error) {
	f, info, err := openLog(file)
	if err != nil {
		return logRead{}, time.Time{}, err
	}
	defer f.Close()
	size := info.Size()
	start := max(0, size-budget)
	// Laravel writes the app's local time without its zone. The newest
	// entry was written when the file was last modified, which gives it.
	tail := make([]byte, min(size, 1<<20))
	if _, err := f.ReadAt(tail, size-int64(len(tail))); err != nil && !errors.Is(err, io.EOF) {
		return logRead{}, time.Time{}, err
	}
	var offset time.Duration
	if newest, ok := laravellog.LastStamp(tail); ok {
		offset = laravellog.Offset(newest, info.ModTime())
	}
	var first time.Time
	err = laravellog.Scan(io.NewSectionReader(f, start, size-start), func(e laravellog.Entry) error {
		if !e.Zoned {
			e.Time = e.Time.Add(-offset)
		}
		if first.IsZero() {
			first = e.Time
		}
		if e.Level < level || e.Time.Before(since) || (grep != "" && !strings.Contains(strings.ToLower(e.Text), grep)) {
			return nil
		}
		*count++
		collector.Add(e, file.display)
		return nil
	})
	return logRead{size: size - start, cut: start > 0}, first, err
}

// lastDeployment finds when the app's newest successful deployment started.
func (h Host) lastDeployment(app config.App) (time.Time, bool, error) {
	directory := h.path(filepath.Join(h.Manager.StateDir, "deployments", app.Name))
	if h.DryRun {
		return time.Time{}, false, nil
	}
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	var names []string
	for _, entry := range entries {
		if match := deploymentRecordName.FindStringSubmatch(entry.Name()); match != nil && match[2] == "json" && entry.Type().IsRegular() {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	for _, name := range slices.Backward(names) {
		data, err := readProjectFile(filepath.Join(directory, name), 1<<20)
		if err != nil {
			return time.Time{}, false, err
		}
		var record deploymentRecord
		if json.Unmarshal(data, &record) != nil || !record.Success {
			continue
		}
		if started, err := time.Parse(time.RFC3339Nano, record.Started); err == nil {
			return started, true, nil
		}
	}
	return time.Time{}, false, nil
}

// errorRows bounds the summary so a flood of distinct errors stays readable.
const errorRows = 100

func (h Host) writeErrorTable(reports []ErrorReport, all bool) error {
	zone := time.Now().Format("MST")
	t := table.Table{Headers: []string{"ID", "COUNT", "LAST SEEN", "LEVEL", "ERROR", "WHERE"}, Right: []int{1}}
	if all {
		t.Headers = append([]string{"APP"}, t.Headers...)
		t.Right = []int{2}
	}
	var groups []struct {
		app string
		g   laravellog.Group
	}
	entries := 0
	for _, r := range reports {
		entries += r.Entries
		for _, g := range r.Groups {
			groups = append(groups, struct {
				app string
				g   laravellog.Group
			}{r.App, g})
		}
	}
	since := reports[0].Since.Local().Format("2006-01-02 15:04")
	if len(groups) == 0 {
		subject := reports[0].App
		if all {
			subject = "Laravel apps"
		}
		h.say("%s: no log entries at %s or above since %s %s", subject, reports[0].Level, since, zone)
		return h.partialNote(reports)
	}
	slices.SortStableFunc(groups, func(a, b struct {
		app string
		g   laravellog.Group
	}) int {
		return b.g.Last.Compare(a.g.Last)
	})
	subject := reports[0].App
	if all {
		subject = "all Laravel apps"
	}
	t.Title = fmt.Sprintf("Laravel errors · %s · %d entries in %d groups since %s · times in %s", subject, entries, len(groups), since, zone)
	for _, item := range groups[:min(len(groups), errorRows)] {
		g := item.g
		title := laravellog.Short(g.Title(), 64)
		tone := table.Plain
		if g.New {
			title, tone = "NEW · "+title, table.Warn
		}
		levelTone := table.Muted
		if g.Level >= laravellog.Error {
			levelTone = table.Bad
		} else if g.Level == laravellog.Warning {
			levelTone = table.Warn
		}
		row := []table.Cell{table.Styled(g.ID, table.Strong), table.Text(fmt.Sprint(g.Count)), table.Text(g.Last.Local().Format("01-02 15:04")), table.Styled(g.Level.String(), levelTone), table.Styled(title, tone), table.Styled(laravellog.Short(cmp.Or(g.Location, "—"), 48), table.Muted)}
		if all {
			row = append([]table.Cell{table.Styled(item.app, table.Strong)}, row...)
		}
		t.Rows = append(t.Rows, row)
	}
	if err := h.writeTable(t); err != nil {
		return err
	}
	if len(groups) > errorRows {
		h.say("Showing the %d most recent of %d groups; narrow with --since, --level or --grep", errorRows, len(groups))
	}
	if err := h.partialNote(reports); err != nil {
		return err
	}
	app := "APP"
	if !all {
		app = reports[0].App
	}
	h.say("Show one in full: abr errors %s ID", app)
	return nil
}

func (h Host) partialNote(reports []ErrorReport) error {
	for _, r := range reports {
		if r.Partial {
			h.say("%s: only the newest log content was read; narrow --since to see all of it", r.App)
		}
	}
	return nil
}

func (h Host) describeError(r ErrorReport, id string, o ErrorsOptions) error {
	id = strings.ToLower(strings.TrimSpace(id))
	index := slices.IndexFunc(r.Groups, func(g laravellog.Group) bool { return g.ID == id })
	if index < 0 {
		return fmt.Errorf("%s: no error %s since %s; it may be older: try --since 30d", r.App, id, r.Since.Local().Format("2006-01-02 15:04"))
	}
	g := r.Groups[index]
	if o.JSON {
		data, err := json.MarshalIndent(struct {
			laravellog.Group
			Entry string `json:"entry"`
		}{g, g.Sample.Text}, "", "  ")
		if err != nil {
			return err
		}
		h.say("%s", data)
		return nil
	}
	if h.Output == nil {
		return nil
	}
	return laravellog.Describe(h.Output, g, r.directory, time.Local)
}
