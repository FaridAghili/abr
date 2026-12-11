package panel

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"abr/internal/backup"
	"abr/internal/resources"
)

//go:embed web/templates/*.html web/static
var webFS embed.FS

// Options connects the panel to abr's paths, its executable and the host.
type Options struct {
	Version                       string
	ConfigPath, StateDir, AppsDir string
	DryRun                        bool
	// Executable and BaseArgs start jobs: Executable BaseArgs... panel job ID.
	Executable string
	BaseArgs   []string
	Backend    Backend
	// HostKey reads the backup server's SSH host key without trusting it.
	HostKey func() (backup.HostKey, error)
	// Log receives operational messages, including failed sign-ins that
	// Fail2ban counts; the systemd journal keeps them.
	Log io.Writer
	// Now is replaced in tests.
	Now func() time.Time
	// Web holds the templates and static files; nil uses the copy built
	// into abr. With Reload, every request reads it again, so previews show
	// edits to templates and CSS without a restart.
	Web    fs.FS
	Reload bool
}

type Server struct {
	o        Options
	dir      string
	now      func() time.Time
	auth     *auth
	jobs     *jobs
	history  *history
	settings *settingsStore
	notify   *notifier
	audit    *auditLog
	auto     *autoDeploy
	pages    map[string]*template.Template
	assets   map[string]asset
	handler  http.Handler

	watchMu    sync.Mutex
	watchState watchState

	liveMu sync.Mutex
	usage  map[string]liveUsage
}

type asset struct {
	data        []byte
	hash, ctype string
}

type liveUsage struct {
	report resources.Report
	sample resources.Sample
	at     time.Time
}

func New(o Options) (*Server, error) {
	if o.Backend == nil {
		return nil, errors.New("panel requires a backend")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	if o.Web == nil {
		web, err := fs.Sub(webFS, "web")
		if err != nil {
			return nil, err
		}
		o.Web = web
	}
	dir := Dir(o.StateDir)
	if err := ensureDir(dir); err != nil {
		return nil, err
	}
	s := &Server{o: o, dir: dir, now: o.Now, usage: map[string]liveUsage{}}
	var err error
	if s.auth, err = newAuth(dir, o.Now); err != nil {
		return nil, err
	}
	if s.settings, err = loadSettings(dir); err != nil {
		return nil, err
	}
	s.jobs = &jobs{dir: filepath.Join(dir, "jobs"), executable: o.Executable, baseArgs: o.BaseArgs, now: o.Now, finished: func(j Job) { s.jobFinished(j) }}
	s.history = &history{dir: filepath.Join(dir, "history"), now: o.Now}
	s.audit = &auditLog{dir: dir}
	s.notify = &notifier{settings: s.settings}
	s.auto = &autoDeploy{pending: map[string]string{}, branches: map[string]string{}}
	if s.assets, err = loadAssets(o.Web); err != nil {
		return nil, err
	}
	if s.pages, err = s.loadTemplates(); err != nil {
		return nil, err
	}
	s.handler = s.routes()
	return s, nil
}

func (s *Server) logf(format string, args ...any) {
	fmt.Fprintf(s.o.Log, "abr-panel: "+format+"\n", args...)
}

// Handler serves the panel.
func (s *Server) Handler() http.Handler { return s.handler }

// Serve runs the panel and its background work until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go s.sample(ctx)
	go s.watch(ctx)
	go s.poll(ctx)
	go s.cleanUploads()
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          nil,
	}
	go func() {
		<-ctx.Done()
		shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = srv.Shutdown(shutdown)
	}()
	err := srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// sample records usage history once a minute.
func (s *Server) sample(ctx context.Context) {
	var previous *resources.Sample
	tick := time.NewTicker(historyInterval)
	defer tick.Stop()
	for round := 0; ; round++ {
		report, current, err := s.o.Backend.Usage("", previous)
		if err == nil {
			if previous != nil {
				diskUsed := 0.0
				if filesystems, err := s.o.Backend.Filesystems(); err == nil {
					for _, f := range filesystems {
						diskUsed = max(diskUsed, f.UsedPercent)
					}
				}
				if err := s.history.record(report, diskUsed); err != nil {
					s.logf("usage history: %v", err)
				}
			}
			previous = &current
		} else if round == 0 {
			s.logf("usage history: %v", err)
		}
		if round%60 == 0 {
			s.history.prune()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// liveUsage measures since the previous live view of the same scope, so
// CPU covers the time between refreshes.
func (s *Server) liveUsage(name string) (resources.Report, error) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	last, ok := s.usage[name]
	if ok && s.now().Sub(last.at) < 1500*time.Millisecond {
		return last.report, nil
	}
	var previous *resources.Sample
	if ok && s.now().Sub(last.at) < time.Minute {
		previous = &last.sample
	}
	report, sample, err := s.o.Backend.Usage(name, previous)
	if err != nil {
		return report, err
	}
	s.usage[name] = liveUsage{report: report, sample: sample, at: s.now()}
	return report, nil
}

func (s *Server) uploadsDir() string { return filepath.Join(s.dir, "uploads") }

// cleanUploads deletes uploads that no job uses, left by a restart.
func (s *Server) cleanUploads() {
	entries, err := os.ReadDir(s.uploadsDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err == nil && s.now().Sub(info.ModTime()) > 24*time.Hour {
			_ = os.Remove(filepath.Join(s.uploadsDir(), e.Name()))
		}
	}
}

func loadAssets(web fs.FS) (map[string]asset, error) {
	assets := map[string]asset{}
	return assets, fs.WalkDir(web, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		a, err := readAsset(web, p)
		if err != nil {
			return err
		}
		assets[strings.TrimPrefix(p, "static/")] = a
		return nil
	})
}

func readAsset(web fs.FS, p string) (asset, error) {
	data, err := fs.ReadFile(web, p)
	if err != nil {
		return asset{}, err
	}
	sum := sha256.Sum256(data)
	ctype := mime.TypeByExtension(path.Ext(p))
	switch path.Ext(p) {
	case ".js":
		ctype = "text/javascript; charset=utf-8"
	case ".css":
		ctype = "text/css; charset=utf-8"
	case ".woff2":
		ctype = "font/woff2"
	case ".svg":
		ctype = "image/svg+xml"
	}
	return asset{data: data, hash: hex.EncodeToString(sum[:])[:12], ctype: ctype}, nil
}

// asset returns a static file, read again on every call with Reload.
func (s *Server) asset(name string) (asset, bool) {
	if s.o.Reload {
		if !fs.ValidPath(name) {
			return asset{}, false
		}
		a, err := readAsset(s.o.Web, "static/"+name)
		return a, err == nil
	}
	a, ok := s.assets[name]
	return a, ok
}

// static serves embedded assets; versioned URLs are cached for a year.
func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/static/")
	a, ok := s.asset(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", a.ctype)
	if r.URL.Query().Get("v") == a.hash {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Header().Set("ETag", `"`+a.hash+`"`)
	if r.Header.Get("If-None-Match") == `"`+a.hash+`"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(a.data)
}

func (s *Server) assetURL(name string) string {
	if a, ok := s.asset(name); ok {
		return "/static/" + name + "?v=" + a.hash
	}
	return "/static/" + name
}

// securityHeaders sets a strict policy: the panel loads nothing from other
// origins and runs no inline scripts or styles.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// clientIP is the visitor's address. Behind Caddy on the local socket it
// comes from X-Forwarded-For, which Caddy sets from the connection.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || host == "" {
		if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
			first, _, _ := strings.Cut(forwarded, ",")
			if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
				return ip.String()
			}
		}
		return "local"
	}
	return host
}

const sessionCookie = "__Host-abr_session"

type requestUser struct {
	name, csrf, key, ip string
}

type ctxKey struct{}

func userOf(r *http.Request) requestUser {
	u, _ := r.Context().Value(ctxKey{}).(requestUser)
	return u
}

// authenticated serves signed-in requests and checks CSRF tokens on changes.
func (s *Server) authenticated(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		c, _ := r.Cookie(sessionCookie)
		var sess *session
		var key string
		var ok bool
		if c != nil {
			sess, key, ok = s.auth.lookup(c.Value, ip)
		}
		if !ok {
			target := "/login"
			if r.Method == http.MethodGet && r.URL.Path != "/" {
				target += "?next=" + url.QueryEscape(r.URL.RequestURI())
			}
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", target)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !sameOrigin(r) {
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
			got := r.Header.Get("X-CSRF-Token")
			if got == "" && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				// Uploads stream to disk; the token is in the form's URL so
				// the body is not read before the handler.
				got = r.URL.Query().Get("_csrf")
			} else if got == "" {
				got = r.PostFormValue("_csrf")
			}
			if got == "" || got != sess.CSRF {
				http.Error(w, "this form has expired; reload the page and try again", http.StatusForbidden)
				return
			}
		}
		ctx := context.WithValue(r.Context(), ctxKey{}, requestUser{name: s.auth.username(), csrf: sess.CSRF, key: key, ip: ip})
		next(w, r.WithContext(ctx))
	}
}

// sameOrigin refuses requests that browsers mark as coming from other sites.
func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != "null" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	return true
}
