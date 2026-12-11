package panel

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"abr/internal/config"
)

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	a := s.authenticated
	mux.HandleFunc("GET /static/", s.static)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, s.assetURL("favicon.svg"), http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("POST /hooks/github/{app}", s.webhook)

	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("GET /setup/{token}", s.setupPage)
	mux.HandleFunc("POST /setup/{token}", s.setupSubmit)
	mux.HandleFunc("POST /logout", a(s.logout))

	mux.HandleFunc("GET /{$}", a(s.overview))
	mux.HandleFunc("GET /overview/live", a(s.overviewLive))
	mux.HandleFunc("GET /monitor", a(s.monitor))
	mux.HandleFunc("GET /monitor/live", a(s.monitorLive))
	mux.HandleFunc("GET /more", a(s.more))

	mux.HandleFunc("GET /apps", a(s.appList))
	mux.HandleFunc("GET /apps/new", a(s.addApp))
	mux.HandleFunc("POST /apps/new/clone", a(s.cloneSubmit))
	mux.HandleFunc("GET /apps/new/register", a(s.registerPage))
	mux.HandleFunc("POST /apps/new/register", a(s.registerSubmit))
	mux.HandleFunc("GET /apps/{app}", a(s.appOverview))
	mux.HandleFunc("GET /apps/{app}/live", a(s.appLive))
	mux.HandleFunc("GET /apps/{app}/deployments", a(s.appDeployments))
	mux.HandleFunc("GET /apps/{app}/errors", a(s.appErrors))
	mux.HandleFunc("GET /apps/{app}/errors/{id}", a(s.appError))
	mux.HandleFunc("GET /apps/{app}/logs", a(s.appLogs))
	mux.HandleFunc("GET /apps/{app}/logs/follow", a(s.followLogs))
	mux.HandleFunc("GET /apps/{app}/env", a(s.envPage))
	mux.HandleFunc("POST /apps/{app}/env", a(s.envSave))
	mux.HandleFunc("POST /apps/{app}/env/prepare", a(s.envPrepare))
	mux.HandleFunc("GET /apps/{app}/settings", a(s.settingsPage))
	mux.HandleFunc("POST /apps/{app}/settings", a(s.settingsSubmit))
	mux.HandleFunc("GET /apps/{app}/database", a(s.databasePage))
	mux.HandleFunc("POST /apps/{app}/database/reveal", a(s.databaseReveal))
	mux.HandleFunc("POST /apps/{app}/database/import", a(s.databaseImport))
	mux.HandleFunc("GET /apps/{app}/artisan", a(s.artisanPage))
	mux.HandleFunc("POST /apps/{app}/artisan", a(s.artisanSubmit))
	mux.HandleFunc("GET /apps/{app}/autodeploy", a(s.autoPage))
	mux.HandleFunc("POST /apps/{app}/autodeploy", a(s.autoSubmit))
	mux.HandleFunc("GET /apps/{app}/manage", a(s.managePage))
	mux.HandleFunc("POST /apps/{app}/action/{action}", a(s.appAction))

	mux.HandleFunc("GET /groups", a(s.groupList))
	mux.HandleFunc("POST /groups", a(s.groupCreate))
	mux.HandleFunc("GET /groups/{group}", a(s.groupPage))
	mux.HandleFunc("POST /groups/{group}/{action}", a(s.groupAction))

	mux.HandleFunc("GET /jobs", a(s.jobList))
	mux.HandleFunc("GET /jobs/{id}", a(s.jobPage))
	mux.HandleFunc("GET /jobs/{id}/stream", a(s.jobStream))

	mux.HandleFunc("GET /server", a(s.serverPage))
	mux.HandleFunc("GET /server/{page}", a(s.serverSubpage))
	mux.HandleFunc("POST /server/action/{action}", a(s.serverAction))
	mux.HandleFunc("POST /server/reveal/{what}", a(s.serverReveal))

	mux.HandleFunc("GET /settings", a(s.panelSettings))
	mux.HandleFunc("POST /settings/{action}", a(s.panelSettingsSubmit))
	mux.HandleFunc("GET /audit", a(s.auditPage))
	return securityHeaders(mux)
}

// startJob starts commands as a job, records it in the audit log and opens
// the job's page.
func (s *Server) startJob(w http.ResponseWriter, r *http.Request, spec jobSpec) {
	u := userOf(r)
	spec.User, spec.IP = u.name, u.ip
	job, err := s.jobs.start(spec)
	detail := job.Command()
	if err != nil {
		detail = err.Error()
	}
	s.audit.add(Entry{Time: s.now(), User: u.name, IP: u.ip, Action: spec.Title, Target: spec.App, Detail: detail, OK: err == nil})
	if err != nil {
		s.back(w, r, "Could not start: "+err.Error())
		return
	}
	redirect(w, r, "/jobs/"+job.ID)
}

// back returns to the form's page with an error message.
func (s *Server) back(w http.ResponseWriter, r *http.Request, message string) {
	flash(w, "!"+message)
	to := "/"
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host && strings.HasPrefix(ref.Path, "/") {
		to = ref.RequestURI()
	}
	redirect(w, r, to)
}

// done returns to a page with a success message.
func (s *Server) done(w http.ResponseWriter, r *http.Request, to, message string) {
	flash(w, message)
	redirect(w, r, to)
}

func (s *Server) note(r *http.Request, action, target, detail string, ok bool) {
	u := userOf(r)
	s.audit.add(Entry{Time: s.now(), User: u.name, IP: u.ip, Action: action, Target: target, Detail: detail, OK: ok})
}

// app returns the named app, or answers 404.
func (s *Server) app(w http.ResponseWriter, r *http.Request) (config.App, config.Config, bool) {
	c, err := s.loadConfig()
	if err != nil {
		s.failPage(w, r, err)
		return config.App{}, c, false
	}
	name := r.PathValue("app")
	for _, a := range c.Apps {
		if a.Name == name {
			return a, c, true
		}
	}
	s.notFound(w, r)
	return config.App{}, c, false
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
	s.render(w, r, "message", view{Title: "Not found", Data: map[string]string{"Heading": "Not found", "Text": "This page does not exist, or the app was removed."}})
}

func (s *Server) failPage(w http.ResponseWriter, r *http.Request, err error) {
	w.WriteHeader(http.StatusInternalServerError)
	s.render(w, r, "message", view{Title: "Something went wrong", Data: map[string]string{"Heading": "Something went wrong", "Text": err.Error()}})
}

// value is a trimmed form value that cannot be read as a command flag.
func value(r *http.Request, name string) string {
	return strings.TrimSpace(r.PostFormValue(name))
}

// positional checks a value that becomes a positional argument: abr reads
// anything starting with "-" as a flag.
func positional(label, v string) error {
	if v == "" {
		return fmt.Errorf("%s is required", label)
	}
	if strings.HasPrefix(v, "-") {
		return fmt.Errorf("%s must not start with -", label)
	}
	if strings.ContainsAny(v, "\x00\r\n") {
		return fmt.Errorf("%s must be one line", label)
	}
	return nil
}

func absolutePath(label, v string) error {
	if err := positional(label, v); err != nil {
		return err
	}
	if !strings.HasPrefix(v, "/") {
		return fmt.Errorf("%s must be an absolute path, such as /var/backups/abr/apps", label)
	}
	return nil
}

// flagValue builds --name=value, which abr never splits or reads as another flag.
func flagValue(name, v string) string { return "--" + name + "=" + v }

func atoi(v string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return fallback
	}
	return n
}

// appNames returns the app names in config order.
func appNames(c config.Config) []string {
	var names []string
	for _, a := range c.Apps {
		names = append(names, a.Name)
	}
	return names
}

// selectedApps returns the checked apps that exist, in config order.
func selectedApps(r *http.Request, c config.Config) []string {
	chosen := map[string]bool{}
	for _, v := range r.PostForm["apps"] {
		chosen[v] = true
	}
	var names []string
	for _, a := range c.Apps {
		if chosen[a.Name] {
			names = append(names, a.Name)
		}
	}
	return names
}
