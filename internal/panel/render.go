package panel

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"abr/internal/config"
	"abr/internal/laravellog"
)

// view is what every page template receives.
type view struct {
	Title   string
	Section string // Highlights the navigation entry.
	User    string
	CSRF    string
	Host    string
	Path    string
	Version string
	DryRun  bool
	Running []Job
	Flash   string
	Error   string
	Data    any
}

func (s *Server) loadTemplates() (map[string]*template.Template, error) {
	funcs := template.FuncMap{
		"asset":    s.assetURL,
		"ago":      func(t time.Time) string { return ago(s.now(), t) },
		"when":     func(t time.Time) string { return when(t) },
		"iso":      func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"bytes":    bytesText,
		"bytesf":   func(v float64) string { return bytesText(uint64(max(v, 0))) },
		"pct":      func(v float64) string { return fmt.Sprintf("%.0f%%", v) },
		"pct1":     func(v float64) string { return fmt.Sprintf("%.1f%%", v) },
		"num":      trimFloat,
		"short":    shortCommit,
		"dur":      duration,
		"since":    func(t time.Time) string { return duration(s.now().Sub(t)) },
		"first":    firstLine,
		"icon":     icon,
		"blocks":   renderBlocks,
		"table":    renderTable,
		"chart":    chartSVG,
		"spark":    sparkSVG,
		"dict":     dict,
		"list":     func(v ...any) []any { return v },
		"field":    newField,
		"has":      func(list []string, v string) bool { return contains(list, v) },
		"join":     strings.Join,
		"upper":    strings.ToUpper,
		"title":    func(s string) string { return headerLabel(s) },
		"add":      func(a, b int) int { return a + b },
		"query":    url.QueryEscape,
		"trunc":    truncate,
		"gauge":    gauge,
		"stateOf":  stateBadge,
		"tone":     toneClass,
		"unix":     func(t time.Time) int64 { return t.Unix() },
		"unixTime": func(v int64) time.Time { return time.Unix(v, 0) },
		"severe":   func(l laravellog.Level) bool { return l >= laravellog.Error },
		"now":      s.now,
	}
	base := template.New("base").Funcs(funcs)
	base, err := base.ParseFS(s.o.Web, "templates/_*.html")
	if err != nil {
		return nil, err
	}
	names, err := fs.Glob(s.o.Web, "templates/[a-z]*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, p := range names {
		t, err := base.Clone()
		if err != nil {
			return nil, err
		}
		if t, err = t.ParseFS(s.o.Web, p); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		pages[strings.TrimSuffix(path.Base(p), ".html")] = t
	}
	return pages, nil
}

// page returns a page's templates, parsed again on every call with Reload.
func (s *Server) page(name string) (*template.Template, error) {
	pages := s.pages
	if s.o.Reload {
		var err error
		if pages, err = s.loadTemplates(); err != nil {
			return nil, err
		}
	}
	t, ok := pages[name]
	if !ok {
		return nil, fmt.Errorf("unknown page %s", name)
	}
	return t, nil
}

// render draws a page inside the layout, or only its "content" block for
// htmx requests that target the main area.
func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, v view) {
	t, err := s.page(page)
	if err != nil {
		s.logf("render %s: %v", page, err)
		http.Error(w, "cannot show this page", http.StatusInternalServerError)
		return
	}
	u := userOf(r)
	v.User, v.CSRF, v.Path, v.Version, v.DryRun = u.name, u.csrf, r.URL.Path, s.o.Version, s.o.DryRun
	v.Host = s.hostname()
	if v.User != "" {
		v.Running = s.jobs.running()
	}
	if c, err := r.Cookie("abr_flash"); err == nil {
		if text, err := url.QueryUnescape(c.Value); err == nil {
			// A leading "!" marks an error from the previous form.
			if rest, bad := strings.CutPrefix(text, "!"); bad {
				if v.Error == "" {
					v.Error = rest
				}
			} else if v.Flash == "" {
				v.Flash = text
			}
		}
		http.SetCookie(w, &http.Cookie{Name: "abr_flash", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	}
	name := "layout"
	if page == "login" || page == "setup" {
		name = "bare"
	}
	if target := r.Header.Get("HX-Target"); target != "" && r.Header.Get("HX-Boosted") != "true" {
		name = "content"
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, v); err != nil {
		s.logf("render %s: %v", page, err)
		http.Error(w, "cannot show this page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// fragment draws one named template of a page, for htmx updates.
func (s *Server) fragment(w http.ResponseWriter, r *http.Request, page, name string, data any) {
	t, err := s.page(page)
	if err != nil {
		s.logf("render %s: %v", page, err)
		http.Error(w, "cannot show this part", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, data); err != nil {
		s.logf("render %s/%s: %v", page, name, err)
		http.Error(w, "cannot show this part", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// Pages that run slow commands show at once with a placeholder (the
// "deferred" template), which then loads the slow section from the same
// URL with ?part=NAME.

// part names the section a request asks for, or "" for the whole page.
func part(r *http.Request) string { return r.URL.Query().Get("part") }

// partURL is the request's own URL asking for one section.
func partURL(r *http.Request, name string) string {
	q := r.URL.Query()
	q.Set("part", name)
	return r.URL.Path + "?" + q.Encode()
}

// outputData is a read-only command's output for a deferred section.
type outputData struct {
	Output []Block
	Err    string
}

// outputPart runs a read-only command and draws its output as one of a
// page's deferred sections.
func (s *Server) outputPart(w http.ResponseWriter, r *http.Request, page string, args []string) {
	var out Output
	var d outputData
	if err := s.o.Backend.Run(args, &out); err != nil {
		d.Err = err.Error()
	}
	d.Output = out.Blocks()
	s.fragment(w, r, page, "outputpart", d)
}

// flash shows a short message on the next page.
func flash(w http.ResponseWriter, text string) {
	http.SetCookie(w, &http.Cookie{Name: "abr_flash", Value: url.QueryEscape(truncate(text, 300)), Path: "/", MaxAge: 60, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

// redirect sends the browser on after a form, also for htmx requests.
func redirect(w http.ResponseWriter, r *http.Request, to string) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Location", to)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func ago(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := now.Sub(t)
	switch {
	case d < 0:
		return "just now"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Local().Format("Jan 2, 2006")
}

func when(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("Jan 2, 15:04")
}

func duration(d time.Duration) string {
	switch {
	case d <= 0:
		return "—"
	case d < time.Second:
		return "<1s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}

func dict(values ...any) (map[string]any, error) {
	if len(values)%2 != 0 {
		return nil, fmt.Errorf("dict needs pairs")
	}
	m := make(map[string]any, len(values)/2)
	for i := 0; i < len(values); i += 2 {
		k, ok := values[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict keys are strings")
		}
		m[k] = values[i+1]
	}
	return m, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Field describes a form field: every field has a short description and an
// example, as in the TUI.
type Field struct {
	Name, Label, Help, Example string
	Value                      any
}

func newField(name, label, help, example string, value any) Field {
	return Field{Name: name, Label: label, Help: help, Example: example, Value: value}
}

// gauge draws a thin bar for a percentage; the SVG needs no inline style.
func gauge(v float64) template.HTML {
	v = max(0, min(v, 100))
	class := "gauge-ok"
	switch {
	case v >= 90:
		class = "gauge-bad"
	case v >= 75:
		class = "gauge-warn"
	}
	return template.HTML(fmt.Sprintf(`<svg class="gauge %s" viewBox="0 0 100 6" preserveAspectRatio="none" aria-hidden="true"><rect class="gauge-track" width="100" height="6" rx="3"/><rect class="gauge-fill" width="%.1f" height="6" rx="3"/></svg>`, class, v))
}

// stateBadge names a CSS class for a service state.
func stateBadge(state string) string {
	switch state {
	case "running", "succeeded", "active", "deployed":
		return "badge-good"
	case "degraded", "running-job", "activating", "new", "interrupted":
		return "badge-warn"
	case "failed", "error":
		return "badge-bad"
	}
	return "badge-muted"
}

// appInfo is an app with its state for lists.
type appInfo struct {
	config.App
	State    string
	Services Services
	CPU      float64
	Memory   uint64
	Spark    []float64
}

func (s *Server) loadConfig() (config.Config, error) {
	c, err := config.Load(s.o.ConfigPath)
	if errors.Is(err, os.ErrNotExist) {
		return config.Default(), nil
	}
	return c, err
}
