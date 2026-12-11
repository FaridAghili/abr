package panel

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"abr/internal/resources"
)

// Preview support for cmd/panel-preview, which serves the panel on a
// developer's computer with made-up data. abr itself never calls these.

// PreviewSignIn signs every visitor in as username and serves the panel
// over plain HTTP: it adds a session to each request and drops the Secure
// flag from cookies, so a phone on the same network can open it too. The
// sign-in page still renders for previews of its own.
func (s *Server) PreviewSignIn(username, password string) error {
	if s.auth.username() == "" {
		link, err := IssueSetupLink(s.o.StateDir)
		if err != nil {
			return err
		}
		opened, err := s.auth.openSetup(link)
		if err != nil {
			return err
		}
		code, err := totpCode(opened.TOTP, s.now().Unix()/totpStep)
		if err != nil {
			return err
		}
		if err := s.auth.completeSetup(link, username, password, password, code); err != nil {
			return err
		}
	}
	var mu sync.Mutex
	tokens := map[string]string{}
	inner := s.handler
	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/static/") && r.URL.Path != "/login" && !strings.HasPrefix(r.URL.Path, "/setup/") {
			ip := clientIP(r)
			mu.Lock()
			t := tokens[ip]
			if _, _, ok := s.auth.lookup(t, ip); !ok {
				var err error
				if t, err = s.auth.start(ip, r.UserAgent()); err != nil {
					mu.Unlock()
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				tokens[ip] = t
			}
			mu.Unlock()
			r = r.Clone(r.Context())
			var kept []string
			for _, c := range r.Cookies() {
				if c.Name != sessionCookie {
					kept = append(kept, c.String())
				}
			}
			r.Header.Set("Cookie", strings.Join(append(kept, (&http.Cookie{Name: sessionCookie, Value: t}).String()), "; "))
		}
		inner.ServeHTTP(&plainCookies{ResponseWriter: w}, r)
	})
	return nil
}

// plainCookies drops the Secure flag, which browsers refuse over HTTP from
// other devices.
type plainCookies struct {
	http.ResponseWriter
	wrote bool
}

func (p *plainCookies) rewrite() {
	if p.wrote {
		return
	}
	p.wrote = true
	h := p.Header()
	for i, c := range h["Set-Cookie"] {
		h["Set-Cookie"][i] = strings.ReplaceAll(c, "; Secure", "")
	}
}

func (p *plainCookies) WriteHeader(code int) {
	p.rewrite()
	p.ResponseWriter.WriteHeader(code)
}

func (p *plainCookies) Write(b []byte) (int, error) {
	p.rewrite()
	return p.ResponseWriter.Write(b)
}

func (p *plainCookies) Flush() {
	p.rewrite()
	if f, ok := p.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (p *plainCookies) Unwrap() http.ResponseWriter { return p.ResponseWriter }

// PreviewHistory records a sample for every minute of the past week, unless
// the history already has samples, so charts have something to draw.
func (s *Server) PreviewHistory(sample func(at time.Time) resources.Report) error {
	if points := s.history.load(s.now().Add(-historyDays * 24 * time.Hour)); len(points) > 0 {
		return nil
	}
	if err := ensureDir(s.history.dir); err != nil {
		return err
	}
	files := map[string]*bufio.Writer{}
	var open []*os.File
	defer func() {
		for _, f := range open {
			f.Close()
		}
	}()
	now := s.now().Truncate(historyInterval)
	for at := now.Add(-historyDays * 24 * time.Hour).Add(historyInterval); !at.After(now); at = at.Add(historyInterval) {
		r := sample(at)
		p := point{T: at.Unix(), CPU: round1(r.Host.CPUPercent), Mem: round1(r.Host.MemoryPercent), MemB: r.Host.MemoryUsed, Load: r.Host.Load[0], Apps: map[string][2]float64{}}
		for _, a := range r.Apps {
			if a.Kind == "app" {
				p.Apps[a.Name] = [2]float64{round1(a.CPUPercent), float64(a.MemoryBytes)}
			}
		}
		p.Disk = 61.5 + float64(now.Sub(at).Hours())*-0.01
		name := s.history.file(at)
		w, ok := files[name]
		if !ok {
			f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
			if err != nil {
				return err
			}
			open = append(open, f)
			w = bufio.NewWriter(f)
			files[name] = w
		}
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := w.Write(append(data, '\n')); err != nil {
			return err
		}
	}
	var errs []error
	for _, w := range files {
		errs = append(errs, w.Flush())
	}
	return errors.Join(errs...)
}

// PreviewHostname shows name as the server's hostname instead of this
// computer's.
func (s *Server) PreviewHostname(name string) { s.notify.hostname = name }
