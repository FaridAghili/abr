package panel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"abr/internal/config"
	"abr/internal/laravellog"
	"abr/internal/project"
	"abr/internal/resources"
)

// appView is shared by every app page: the app, its state and the tabs.
type appView struct {
	App      config.App
	State    string
	Services Services
	Tab      string
	Tabs     [][2]string
	Groups   []string
	// ServiceNames are the services a restart can choose.
	ServiceNames []string
	Data         any
}

func (s *Server) appView(c config.Config, a config.App, tab string, data any) appView {
	services, _ := s.o.Backend.Services()
	v := appView{App: a, Services: services[a.Name], Tab: tab, Data: data, ServiceNames: appServices(a)}
	v.State = v.Services.State()
	v.Tabs = [][2]string{{"", "Overview"}, {"deployments", "Deployments"}}
	if a.Type == "laravel" {
		v.Tabs = append(v.Tabs, [2]string{"errors", "Errors"})
	}
	v.Tabs = append(v.Tabs, [2]string{"logs", "Logs"}, [2]string{"env", "Environment"}, [2]string{"settings", "Settings"})
	if a.Type == "laravel" && a.Database.Enabled {
		v.Tabs = append(v.Tabs, [2]string{"database", "Database"})
	}
	if a.Type == "laravel" {
		v.Tabs = append(v.Tabs, [2]string{"artisan", "Artisan"})
	}
	v.Tabs = append(v.Tabs, [2]string{"autodeploy", "Push to deploy"}, [2]string{"manage", "Manage"})
	for _, g := range c.Groups {
		if slices.Contains(g.Apps, a.Name) {
			v.Groups = append(v.Groups, g.Name)
		}
	}
	return v
}

func (s *Server) appList(w http.ResponseWriter, r *http.Request) {
	c, err := s.loadConfig()
	if err != nil {
		s.failPage(w, r, err)
		return
	}
	apps := s.appInfos(c)
	since := s.now().Add(-6 * time.Hour)
	points := s.history.load(since)
	for i := range apps {
		for _, p := range points {
			if v, ok := p.Apps[apps[i].Name]; ok {
				apps[i].Spark = append(apps[i].Spark, v[0])
			}
		}
		if len(apps[i].Spark) > 60 {
			apps[i].Spark = downsampleValues(apps[i].Spark, 60)
		}
	}
	s.render(w, r, "apps", view{Title: "Apps", Section: "apps", Data: apps})
}

func downsampleValues(values []float64, n int) []float64 {
	result := make([]float64, n)
	for i := range n {
		lo, hi := i*len(values)/n, (i+1)*len(values)/n
		sum := 0.0
		for _, v := range values[lo:hi] {
			sum += v
		}
		result[i] = sum / float64(max(hi-lo, 1))
	}
	return result
}

type addData struct {
	AppsDir string
	Name    string
	Repo    string
}

func (s *Server) addApp(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "add", view{Title: "Add an app", Section: "apps", Data: addData{AppsDir: s.o.AppsDir}})
}

var sshRepository = regexp.MustCompile(`^(?:git@[A-Za-z0-9.-]+:[A-Za-z0-9._/-]+?(?:\.git)?|ssh://[A-Za-z0-9@.:/_-]+|https://[A-Za-z0-9.-]+/[A-Za-z0-9._/-]+?(?:\.git)?)$`)

func (s *Server) cloneSubmit(w http.ResponseWriter, r *http.Request) {
	repo, name := value(r, "repository"), value(r, "name")
	if !sshRepository.MatchString(repo) {
		s.back(w, r, "Use the repository's SSH address, such as git@github.com:owner/project.git")
		return
	}
	if !config.ValidName(name) {
		s.back(w, r, "Use an app name of lowercase letters, digits and hyphens that starts with a letter, such as api")
		return
	}
	s.startJob(w, r, jobSpec{Title: "Clone " + name, App: name, Commands: [][]string{{"clone", repo, name}},
		Next: "/apps/new/register?name=" + name, NextLabel: "Continue to app settings"})
}

type registerData struct {
	Name, Detected, Directory string
	Exists                    bool
}

func (s *Server) registerPage(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	d := registerData{Name: name}
	if config.ValidName(name) {
		d.Directory = filepath.Join(s.o.AppsDir, name)
		if _, err := os.Stat(d.Directory); err == nil {
			d.Exists = true
			d.Detected, _ = project.Detect(d.Directory)
		}
	} else {
		d.Name = ""
	}
	s.render(w, r, "register", view{Title: "App settings", Section: "apps", Data: d})
}

func (s *Server) registerSubmit(w http.ResponseWriter, r *http.Request) {
	name, kind, domain := value(r, "name"), value(r, "type"), strings.ToLower(value(r, "domain"))
	if !config.ValidName(name) {
		s.back(w, r, "Use an app name of lowercase letters, digits and hyphens that starts with a letter, such as api")
		return
	}
	if kind != "laravel" && kind != "nuxt" {
		s.back(w, r, "Choose Laravel or Nuxt")
		return
	}
	if err := positional("Domain", domain); err != nil {
		s.back(w, r, err.Error())
		return
	}
	args := []string{"register", flagValue("name", name), flagValue("type", kind), flagValue("domain", domain)}
	canonical := value(r, "canonical")
	switch canonical {
	case config.CanonicalAsEntered, config.CanonicalWWW, config.CanonicalNonWWW:
		args = append(args, flagValue("canonical-host", canonical))
	}
	if kind == "laravel" {
		driver := value(r, "driver")
		if driver != "octane" {
			driver = "fpm"
		}
		args = append(args, flagValue("web-driver", driver))
		if r.PostFormValue("database") != "on" {
			args = append(args, "--no-database")
		}
		for _, c := range r.PostForm["components"] {
			switch c {
			case "scheduler", "nightwatch", "inertia-ssr":
				args = append(args, "--"+c)
			}
		}
		if reverb := strings.ToLower(value(r, "reverb")); reverb != "" {
			args = append(args, flagValue("reverb-domain", reverb))
		}
		if q := atoi(value(r, "queue"), 0); q > 0 {
			args = append(args, flagValue("queue-workers", fmt.Sprint(q)))
		}
	}
	for _, alias := range fieldsOf(value(r, "aliases")) {
		args = append(args, flagValue("alias", alias))
	}
	if health := value(r, "health"); health != "" {
		args = append(args, flagValue("health-check", health))
	}
	spec := jobSpec{Title: "Register " + name, App: name, Commands: [][]string{args}}
	exists, _ := project.HasEnvExample(filepath.Join(s.o.AppsDir, name))
	if exists {
		spec.Next, spec.NextLabel = "/apps/"+name+"/env?setup=1", "Continue to .env"
		spec.Commands = append(spec.Commands, []string{"env", name})
	} else {
		spec.Next, spec.NextLabel = "/apps/"+name+"?setup=1", "Continue to the first deployment"
	}
	s.startJob(w, r, spec)
}

// fieldsOf splits a list typed with spaces, commas or new lines.
func fieldsOf(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' })
}

type appOverviewData struct {
	StatusURL   string
	Deployments []Deployment
	Live        string
	Releases    []string
	Auto        AutoDeploy
	Series      []Series
	Since       time.Time
	Until       time.Time
	Setup       bool
	Domains     []string
}

func (s *Server) appOverview(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	if part(r) == "status" {
		s.outputPart(w, r, "app", []string{"status", a.Name})
		return
	}
	d := appOverviewData{Setup: r.URL.Query().Get("setup") == "1", Until: s.now(), Since: s.now().Add(-24 * time.Hour), StatusURL: partURL(r, "status")}
	d.Deployments, _ = s.o.Backend.Deployments(a.Name, 5)
	d.Live, d.Releases, _ = s.o.Backend.Releases(a.Name)
	d.Auto = s.settings.get().Auto[a.Name]
	d.Series = s.history.appSeries(a.Name, d.Since)
	d.Domains = append(append([]string{a.Domain}, a.Domains...), a.Aliases...)
	s.render(w, r, "app", view{Title: a.Name, Section: "apps", Data: s.appView(c, a, "", d)})
}

type appLiveData struct {
	App    resources.App
	Found  bool
	Err    string
	Report resources.Report
}

func (s *Server) appLive(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("app")
	report, err := s.liveUsage(name)
	d := appLiveData{Report: report}
	if err != nil {
		d.Err = err.Error()
	}
	for _, a := range report.Apps {
		if a.Name == name {
			d.App, d.Found = a, true
		}
	}
	s.fragment(w, r, "app", "live", d)
}

type deploymentsData struct {
	Deployments []Deployment
	Live        string
	Releases    []string
	Err         string
}

func (s *Server) appDeployments(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	var d deploymentsData
	var err error
	if d.Deployments, err = s.o.Backend.Deployments(a.Name, 50); err != nil {
		d.Err = err.Error()
	}
	d.Live, d.Releases, _ = s.o.Backend.Releases(a.Name)
	s.render(w, r, "deployments", view{Title: a.Name + " · Deployments", Section: "apps", Data: s.appView(c, a, "deployments", d)})
}

type errorsData struct {
	Name, ListURL string
	Since, Query  string
	Groups        []laravellog.Group
	Deployed      *time.Time
	Err           string
	NewCount      int
}

func (s *Server) appErrors(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	d := errorsData{Name: a.Name, Since: r.URL.Query().Get("since"), Query: strings.TrimSpace(r.URL.Query().Get("q"))}
	if !slices.Contains([]string{"24h", "7d", "deploy", "1h"}, d.Since) {
		d.Since = "7d"
	}
	if part(r) != "list" {
		d.ListURL = partURL(r, "list")
		s.render(w, r, "errors", view{Title: a.Name + " · Errors", Section: "apps", Data: s.appView(c, a, "errors", d)})
		return
	}
	groups, deployed, err := s.o.Backend.Errors(a.Name, d.Since)
	if err != nil {
		d.Err = err.Error()
	}
	d.Deployed = deployed
	for _, g := range groups {
		if d.Query != "" && !strings.Contains(strings.ToLower(g.Title()+" "+g.Location+" "+g.Message), strings.ToLower(d.Query)) {
			continue
		}
		if g.New {
			d.NewCount++
		}
		d.Groups = append(d.Groups, g)
	}
	s.fragment(w, r, "errors", "list", d)
}

var errorID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (s *Server) appError(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !errorID.MatchString(id) {
		s.notFound(w, r)
		return
	}
	since := r.URL.Query().Get("since")
	if !slices.Contains([]string{"24h", "7d", "deploy", "1h"}, since) {
		since = "7d"
	}
	if part(r) == "detail" {
		s.outputPart(w, r, "error", []string{"errors", a.Name, id, flagValue("since", since)})
		return
	}
	d := map[string]any{"ID": id, "Since": since, "DetailURL": partURL(r, "detail")}
	s.render(w, r, "error", view{Title: a.Name + " · Error", Section: "apps", Data: s.appView(c, a, "errors", d)})
}

type logsData struct {
	Type, Service string
	Lines         int
	Output        []Block
	Err           string
	Services      []string
	OutputURL     string
}

func appServices(a config.App) []string {
	if a.Type == "nuxt" {
		return []string{"web"}
	}
	services := []string{"web"}
	if a.Queue.Workers > 0 {
		services = append(services, "queue")
	}
	if a.Scheduler.Enabled {
		services = append(services, "scheduler")
	}
	if a.Nightwatch.Enabled {
		services = append(services, "nightwatch")
	}
	if a.InertiaSSR.Enabled {
		services = append(services, "inertia-ssr")
	}
	if a.Reverb.Enabled() {
		services = append(services, "reverb")
	}
	return services
}

func (s *Server) appLogs(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	d := logsData{Type: q.Get("type"), Service: q.Get("service"), Lines: atoi(q.Get("lines"), 200), Services: appServices(a)}
	if !slices.Contains([]string{"journal", "application", "deployment", "history"}, d.Type) {
		d.Type = "journal"
	}
	if !slices.Contains(d.Services, d.Service) {
		d.Service = ""
	}
	d.Lines = max(10, min(d.Lines, 1000))
	args := []string{"logs", a.Name}
	if d.Type == "journal" && d.Service != "" {
		args = append(args, d.Service)
	}
	args = append(args, flagValue("type", d.Type), flagValue("lines", fmt.Sprint(d.Lines)))
	if part(r) != "output" && !(r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-Target") == "log-output") {
		d.OutputURL = partURL(r, "output")
		s.render(w, r, "logs", view{Title: a.Name + " · Logs", Section: "apps", Data: s.appView(c, a, "logs", d)})
		return
	}
	var out Output
	if err := s.o.Backend.Run(args, &out); err != nil {
		d.Err = err.Error()
	}
	d.Output = out.Blocks()
	s.fragment(w, r, "logs", "output", d)
}

// followLogs streams the app's journal as server-sent events until the
// browser leaves; a child process follows it, as abr logs --follow does.
func (s *Server) followLogs(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.app(w, r)
	if !ok {
		return
	}
	service := r.URL.Query().Get("service")
	args := append(append([]string(nil), s.o.BaseArgs...), "logs", a.Name)
	if slices.Contains(appServices(a), service) {
		args = append(args, service)
	}
	args = append(args, "--follow", "--lines=50")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.o.Executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() { _ = cmd.Wait() }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	lines := make(chan string)
	go func() {
		defer close(lines)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	var batch []string
	flush := time.NewTicker(250 * time.Millisecond)
	defer flush.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-lines:
			if !ok {
				fmt.Fprint(w, "event: end\ndata: ended\n\n")
				flusher.Flush()
				return
			}
			batch = append(batch, cleanText(line))
		case <-flush.C:
			if len(batch) > 0 {
				fmt.Fprintf(w, "data: %s\n\n", template.HTMLEscapeString(strings.Join(batch, "\n")))
				batch = batch[:0]
				flusher.Flush()
			}
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

type envData struct {
	Content string
	Exists  bool
	Example bool
	Setup   bool
	Err     string
}

func (s *Server) envPage(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	d := envData{Setup: r.URL.Query().Get("setup") == "1"}
	data, exists, err := s.o.Backend.ReadEnv(a.Name)
	if err != nil {
		d.Err = err.Error()
	}
	d.Content, d.Exists = string(data), exists
	d.Example, _ = project.HasEnvExample(a.Directory)
	s.note(r, "View .env", a.Name, "", err == nil)
	s.render(w, r, "env", view{Title: a.Name + " · Environment", Section: "apps", Data: s.appView(c, a, "env", d)})
}

func (s *Server) envSave(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.app(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	content := r.PostFormValue("content")
	err := s.o.Backend.SaveEnv(a.Name, []byte(content))
	s.note(r, "Save .env", a.Name, fmt.Sprintf("%d bytes", len(content)), err == nil)
	if err != nil {
		s.back(w, r, "Could not save .env: "+err.Error())
		return
	}
	switch r.PostFormValue("then") {
	case "deploy":
		s.startJob(w, r, jobSpec{Title: "Deploy " + a.Name, App: a.Name, Commands: [][]string{{"deploy", a.Name, "--no-pull"}}, Next: "/apps/" + a.Name, NextLabel: "Open " + a.Name})
	case "restart":
		s.startJob(w, r, jobSpec{Title: "Restart " + a.Name, App: a.Name, Commands: [][]string{{"restart", a.Name}}, Next: "/apps/" + a.Name, NextLabel: "Open " + a.Name})
	default:
		s.done(w, r, "/apps/"+a.Name+"/env", "Saved .env. Services read it when they restart or on the next deployment.")
	}
}

func (s *Server) envPrepare(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.app(w, r)
	if !ok {
		return
	}
	s.startJob(w, r, jobSpec{Title: "Prepare .env for " + a.Name, App: a.Name, Commands: [][]string{{"env", a.Name}}, Next: "/apps/" + a.Name + "/env", NextLabel: "Review .env"})
}

type settingsData struct {
	Canonical string
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	s.render(w, r, "appsettings", view{Title: a.Name + " · Settings", Section: "apps", Data: s.appView(c, a, "settings", settingsData{})})
}

// settingsSubmit saves one section of an app's settings with abr edit.
func (s *Server) settingsSubmit(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.app(w, r)
	if !ok {
		return
	}
	args := []string{"edit", a.Name}
	list := func(flag, field string) {
		items := fieldsOf(value(r, field))
		if len(items) == 0 {
			args = append(args, "--"+flag+"=")
		}
		for _, item := range items {
			args = append(args, flagValue(flag, item))
		}
	}
	section := r.PostFormValue("section")
	switch section {
	case "domains":
		domain := strings.ToLower(value(r, "domain"))
		if err := positional("Domain", domain); err != nil {
			s.back(w, r, err.Error())
			return
		}
		args = append(args, flagValue("domain", domain))
		switch c := value(r, "canonical"); c {
		case config.CanonicalAsEntered, config.CanonicalWWW, config.CanonicalNonWWW:
			args = append(args, flagValue("canonical-host", c))
		}
		list("alias", "aliases")
		list("serving-domain", "domains")
	case "health":
		args = append(args, flagValue("health-check", value(r, "health")))
	case "workers":
		if a.Type == "laravel" {
			driver := value(r, "driver")
			if driver != "octane" {
				driver = "fpm"
			}
			args = append(args, flagValue("web-driver", driver), flagValue("web-workers", fmt.Sprint(max(0, atoi(value(r, "web"), 0)))), flagValue("queue-workers", fmt.Sprint(max(0, atoi(value(r, "queue"), 0)))))
		}
	case "components":
		for _, c := range []string{"scheduler", "nightwatch", "inertia-ssr", "database"} {
			args = append(args, fmt.Sprintf("--%s=%t", c, r.PostFormValue(c) == "on"))
		}
	case "reverb":
		args = append(args, flagValue("reverb-domain", strings.ToLower(value(r, "reverb"))))
	case "build":
		order := value(r, "order")
		if order != config.BuildComposerFirst {
			order = config.BuildFrontendFirst
		}
		args = append(args, flagValue("build-order", order))
	case "embedding":
		list("embed-path", "paths")
		list("embed-origin", "origins")
	case "backups":
		schedule := value(r, "schedule")
		if schedule == "hours" {
			schedule = fmt.Sprintf("%dh", max(1, min(23, atoi(value(r, "hours"), 6))))
		}
		if !slices.Contains([]string{"off", "daily", "weekly"}, schedule) && !regexp.MustCompile(`^([1-9]|1[0-9]|2[0-3])h$`).MatchString(schedule) {
			s.back(w, r, "Choose how often to back up")
			return
		}
		args = append(args, flagValue("backup-schedule", schedule), flagValue("backup-keep", fmt.Sprint(max(0, atoi(value(r, "keep"), 0)))))
	default:
		s.back(w, r, "Unknown settings section")
		return
	}
	s.startJob(w, r, jobSpec{Title: "Save settings: " + a.Name, App: a.Name, Commands: [][]string{args}, Next: "/apps/" + a.Name + "/settings", NextLabel: "Back to settings"})
}

type databaseData struct {
	Credentials []Block
	Revealed    bool
	BackupDir   string
}

func (s *Server) databasePage(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	s.render(w, r, "database", view{Title: a.Name + " · Database", Section: "apps", Data: s.appView(c, a, "database", databaseData{BackupDir: filepath.Join(s.o.StateDir, "backups")})})
}

func (s *Server) databaseReveal(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	var out Output
	err := s.o.Backend.Run([]string{"database", a.Name, "--show"}, &out)
	s.note(r, "Show database credentials", a.Name, "", err == nil)
	d := databaseData{Credentials: out.Blocks(), Revealed: true, BackupDir: filepath.Join(s.o.StateDir, "backups")}
	v := view{Title: a.Name + " · Database", Section: "apps", Data: s.appView(c, a, "database", d)}
	if err != nil {
		v.Error = err.Error()
	}
	s.render(w, r, "database", v)
}

// databaseImport imports an uploaded SQL file, or one already on the server.
func (s *Server) databaseImport(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.app(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<30)
	reader, err := r.MultipartReader()
	if err != nil {
		s.back(w, r, "Choose an SQL file to import")
		return
	}
	fields := map[string]string{}
	var upload string
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.back(w, r, "Upload failed: "+err.Error())
			return
		}
		if part.FormName() == "file" && part.FileName() != "" {
			if upload, err = s.saveUpload(part, ".sql"); err != nil {
				s.back(w, r, "Upload failed: "+err.Error())
				return
			}
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(part, 4096))
		fields[part.FormName()] = strings.TrimSpace(string(data))
	}
	remove := func() {
		if upload != "" {
			_ = os.Remove(upload)
		}
	}
	if err := s.auth.confirm(fields["code"]); err != nil {
		remove()
		s.back(w, r, err.Error())
		return
	}
	path := upload
	if path == "" {
		path = fields["path"]
		if err := absolutePath("SQL file", path); err != nil {
			s.back(w, r, "Upload an SQL file or enter its path on the server")
			return
		}
	}
	spec := jobSpec{Title: "Import SQL into " + a.Name, App: a.Name, Commands: [][]string{{"database", "import", a.Name, path, "--yes"}}, Next: "/apps/" + a.Name, NextLabel: "Open " + a.Name}
	if upload != "" {
		spec.Cleanup = []string{upload}
	}
	s.startJob(w, r, spec)
}

// saveUpload stores an upload privately for a job, which deletes it.
func (s *Server) saveUpload(part *multipart.Part, ext string) (string, error) {
	if err := ensureDir(s.uploadsDir()); err != nil {
		return "", err
	}
	path := filepath.Join(s.uploadsDir(), s.now().UTC().Format("20060102T150405")+"-"+token(6)+ext)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, part); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	return path, f.Close()
}

func (s *Server) artisanPage(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	var recent []Job
	for _, j := range s.jobs.list(100) {
		if j.App == a.Name && len(j.Args()) > 0 && j.Args()[0] == "artisan" {
			recent = append(recent, j)
		}
	}
	if len(recent) > 8 {
		recent = recent[:8]
	}
	s.render(w, r, "artisan", view{Title: a.Name + " · Artisan", Section: "apps", Data: s.appView(c, a, "artisan", recent)})
}

// splitCommand splits like a shell: spaces separate words, quotes group them.
func splitCommand(line string) ([]string, error) {
	var words []string
	var cur strings.Builder
	var quote rune
	inWord := false
	for _, r := range line {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("a quote is not closed")
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

func (s *Server) artisanSubmit(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.app(w, r)
	if !ok {
		return
	}
	line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value(r, "command")), "php artisan "))
	words, err := splitCommand(line)
	if err != nil || len(words) == 0 || strings.ContainsAny(line, "\x00\r\n") {
		s.back(w, r, "Enter an Artisan command, such as migrate:status")
		return
	}
	if strings.HasPrefix(words[0], "-") {
		s.back(w, r, "Start with the command name, such as migrate:status")
		return
	}
	if !slices.Contains(words, "--no-interaction") && !slices.Contains(words, "-n") {
		words = append(words, "--no-interaction")
	}
	s.startJob(w, r, jobSpec{Title: "php artisan " + truncate(line, 60) + " · " + a.Name, App: a.Name, Commands: [][]string{append([]string{"artisan", a.Name}, words...)}, Next: "/apps/" + a.Name + "/artisan", NextLabel: "Run another command"})
}

type autoData struct {
	Auto   AutoDeploy
	URL    string
	Branch string
	Err    string
}

func (s *Server) autoPage(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	d := autoData{Auto: s.settings.get().Auto[a.Name]}
	if c.Panel.Domain != "" {
		d.URL = "https://" + c.Panel.Domain + "/hooks/github/" + a.Name
	} else {
		d.URL = "https://PANEL-DOMAIN/hooks/github/" + a.Name
	}
	if d.Auto.Interval == 0 {
		d.Auto.Interval = defaultPollMinutes
	}
	s.render(w, r, "autodeploy", view{Title: a.Name + " · Push to deploy", Section: "apps", Data: s.appView(c, a, "autodeploy", d)})
}

func (s *Server) autoSubmit(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.app(w, r)
	if !ok {
		return
	}
	action := r.PostFormValue("do")
	if action == "check" {
		s.checkRemote(a.Name)
		auto := s.settings.get().Auto[a.Name]
		if auto.LastError != "" {
			s.back(w, r, "Could not check GitHub: "+auto.LastError)
			return
		}
		s.done(w, r, "/apps/"+a.Name+"/autodeploy", "Checked GitHub: the newest commit is "+shortCommit(auto.Seen)+".")
		return
	}
	err := s.settings.update(func(st *Settings) error {
		auto := st.Auto[a.Name]
		switch action {
		case "secret":
			auto.Secret = token(32)
		default:
			auto.Webhook = r.PostFormValue("webhook") == "on"
			auto.Poll = r.PostFormValue("poll") == "on"
			auto.Interval = max(1, min(atoi(value(r, "interval"), defaultPollMinutes), 1440))
			if auto.Webhook && auto.Secret == "" {
				auto.Secret = token(32)
			}
			if !auto.Poll {
				auto.LastError = ""
			}
		}
		if auto.On() || auto.Secret != "" {
			st.Auto[a.Name] = auto
		} else {
			delete(st.Auto, a.Name)
		}
		return nil
	})
	s.note(r, "Push to deploy settings", a.Name, action, err == nil)
	if err != nil {
		s.back(w, r, err.Error())
		return
	}
	message := "Saved push-to-deploy settings."
	if action == "secret" {
		message = "Created a new webhook secret; update it in GitHub."
	}
	s.done(w, r, "/apps/"+a.Name+"/autodeploy", message)
}

type manageData struct {
	AllGroups []string
	DiskURL   string
	Info      [][2]string
}

func (s *Server) managePage(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	d := manageData{}
	for _, g := range c.Groups {
		d.AllGroups = append(d.AllGroups, g.Name)
	}
	d.Info = [][2]string{{"Ubuntu user", a.User}, {"Project", a.Directory}, {"Serving release", filepath.Join(a.Directory, "current")}, {"Environment", filepath.Join(a.Directory, ".env")}}
	if r.URL.Query().Get("disk") == "1" {
		if part(r) == "disk" {
			s.outputPart(w, r, "manage", []string{"disk", a.Name})
			return
		}
		d.DiskURL = partURL(r, "disk")
	}
	s.render(w, r, "manage", view{Title: a.Name + " · Manage", Section: "apps", Data: s.appView(c, a, "manage", d)})
}

// appAction starts an app's operation as a job.
func (s *Server) appAction(w http.ResponseWriter, r *http.Request) {
	a, c, ok := s.app(w, r)
	if !ok {
		return
	}
	name := a.Name
	next, nextLabel := "/apps/"+name, "Open "+name
	spec := jobSpec{App: name, Next: next, NextLabel: nextLabel}
	switch r.PathValue("action") {
	case "deploy":
		args := []string{"deploy", name}
		spec.Title = "Deploy " + name
		if r.PostFormValue("pull") == "off" {
			args = append(args, "--no-pull")
			spec.Title = "Redeploy " + name
		}
		spec.Commands = [][]string{args}
	case "rollback":
		args := []string{"rollback", name}
		if release := value(r, "release"); release != "" {
			if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`).MatchString(release) || strings.HasPrefix(release, "-") {
				s.back(w, r, "Choose a release")
				return
			}
			args = append(args, flagValue("release", release))
		}
		spec.Title, spec.Commands = "Roll back "+name, [][]string{args}
	case "restart":
		args := []string{"restart", name}
		if service := value(r, "service"); service != "" {
			if !regexp.MustCompile(`^[a-z][a-z0-9@-]{0,40}$`).MatchString(service) {
				s.back(w, r, "Choose a service")
				return
			}
			args = append(args, service)
		}
		spec.Title, spec.Commands = "Restart "+name, [][]string{args}
	case "enable":
		spec.Title, spec.Commands = "Enable "+name, [][]string{{"enable", name}}
	case "disable":
		spec.Title, spec.Commands = "Disable "+name, [][]string{{"disable", name}}
	case "database":
		spec.Title, spec.Commands = "Create or verify the database of "+name, [][]string{{"database", name}}
	case "database-backup":
		dir := value(r, "directory")
		if err := absolutePath("Backup directory", dir); err != nil {
			s.back(w, r, err.Error())
			return
		}
		spec.Title, spec.Commands = "Back up the database of "+name, [][]string{{"database", "backup", name, flagValue("output-dir", dir)}}
	case "clear-logs":
		kind := value(r, "type")
		if kind != "application" && kind != "deployment" {
			kind = "all"
		}
		spec.Title, spec.Commands = "Clear logs of "+name, [][]string{{"logs", "clear", name, flagValue("type", kind), "--yes"}}
	case "groups":
		chosen := map[string]bool{}
		for _, g := range r.PostForm["groups"] {
			chosen[g] = true
		}
		args := []string{"group", "assign", name}
		for _, g := range c.Groups {
			if chosen[g.Name] {
				args = append(args, g.Name)
			}
		}
		spec.Title, spec.Commands = "Save groups of "+name, [][]string{args}
		spec.Next, spec.NextLabel = "/apps/"+name+"/manage", "Back to "+name
	case "remove":
		if r.PostFormValue("purge") == "on" {
			if value(r, "confirm") != name {
				s.back(w, r, "Type the app's name to delete it permanently")
				return
			}
			if err := s.auth.confirm(value(r, "code")); err != nil {
				s.back(w, r, err.Error())
				return
			}
			spec.Title, spec.Commands = "Delete "+name+" permanently", [][]string{{"remove", name, "--purge", "--yes"}}
		} else {
			spec.Title, spec.Commands = "Remove "+name, [][]string{{"remove", name}}
		}
		spec.Next, spec.NextLabel = "/apps", "Back to apps"
		_ = s.settings.update(func(st *Settings) error {
			delete(st.Auto, name)
			return nil
		})
	default:
		s.notFound(w, r)
		return
	}
	s.startJob(w, r, spec)
}

// sortedGroups lists group names alphabetically.
func sortedGroups(c config.Config) []string {
	var names []string
	for _, g := range c.Groups {
		names = append(names, g.Name)
	}
	sort.Strings(names)
	return names
}
