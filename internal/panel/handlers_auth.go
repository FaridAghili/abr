package panel

import (
	"html/template"
	"net/http"
	"strings"
	"time"
)

type loginData struct {
	Next       string
	Username   string
	Configured bool
}

func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	return next
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if _, _, ok := s.auth.lookup(c.Value, clientIP(r)); ok {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
	}
	s.render(w, r, "login", view{Title: "Sign in", Data: loginData{Next: safeNext(r.URL.Query().Get("next")), Configured: s.auth.username() != ""}})
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	next := safeNext(r.PostFormValue("next"))
	data := loginData{Next: next, Username: strings.TrimSpace(r.PostFormValue("username")), Configured: true}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if s.auth.blocked(ip) {
		s.logf("authentication failure from %s", ip)
		w.WriteHeader(http.StatusTooManyRequests)
		s.render(w, r, "login", view{Title: "Sign in", Error: "Too many failed attempts. Wait 15 minutes, then try again.", Data: data})
		return
	}
	err := s.auth.login(data.Username, r.PostFormValue("password"), r.PostFormValue("code"))
	if err != nil {
		s.auth.fail(ip)
		// Fail2ban counts these journal lines; see the abr-panel jail.
		s.logf("authentication failure from %s", ip)
		s.audit.add(Entry{Time: s.now(), User: truncate(data.Username, 32), IP: ip, Action: "Sign in", Detail: err.Error()})
		// Slow down guessing a little more for every failure.
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
		s.render(w, r, "login", view{Title: "Sign in", Error: err.Error(), Data: data})
		return
	}
	t, err := s.auth.start(ip, r.UserAgent())
	if err != nil {
		s.failPage(w, r, err)
		return
	}
	setSession(w, t)
	s.audit.add(Entry{Time: s.now(), User: data.Username, IP: ip, Action: "Sign in", OK: true})
	s.loginAlert(ip, r.UserAgent())
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func setSession(w http.ResponseWriter, t string) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: t, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(sessionLifetime.Seconds())})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	u := userOf(r)
	_ = s.auth.end(u.key)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	s.note(r, "Sign out", "", "", true)
	redirect(w, r, "/login")
}

type setupData struct {
	Token, Secret, Username string
	QR                      template.HTML
	Replacing               bool
}

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	t := r.PathValue("token")
	link, err := s.auth.openSetup(t)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		s.render(w, r, "setup", view{Title: "Set up sign-in", Error: err.Error()})
		return
	}
	s.render(w, r, "setup", view{Title: "Set up sign-in", Data: s.setupData(t, link, "admin")})
}

func (s *Server) setupData(t string, link *setupLink, username string) setupData {
	account := username + "@" + s.hostname()
	qr, _ := qrSVG(otpauthURI("Abr", account, link.TOTP))
	// Group the secret in fours for typing it into an app by hand.
	var groups []string
	for i := 0; i < len(link.TOTP); i += 4 {
		groups = append(groups, link.TOTP[i:min(i+4, len(link.TOTP))])
	}
	return setupData{Token: t, Secret: strings.Join(groups, " "), Username: username, QR: qr, Replacing: s.auth.username() != ""}
}

func (s *Server) setupSubmit(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	t := r.PathValue("token")
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if s.auth.blocked(ip) {
		w.WriteHeader(http.StatusTooManyRequests)
		s.render(w, r, "setup", view{Title: "Set up sign-in", Error: "Too many failed attempts. Wait 15 minutes, then try again."})
		return
	}
	username := strings.TrimSpace(r.PostFormValue("username"))
	err := s.auth.completeSetup(t, username, r.PostFormValue("password"), r.PostFormValue("confirm"), r.PostFormValue("code"))
	if err != nil {
		if err == errInvalidLink {
			s.auth.fail(ip)
			s.logf("authentication failure from %s", ip)
		}
		link, linkErr := s.auth.openSetup(t)
		v := view{Title: "Set up sign-in", Error: err.Error()}
		if linkErr == nil {
			v.Data = s.setupData(t, link, username)
		}
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "setup", v)
		return
	}
	s.audit.add(Entry{Time: s.now(), User: username, IP: ip, Action: "Set up sign-in", OK: true})
	session, err := s.auth.start(ip, r.UserAgent())
	if err != nil {
		s.failPage(w, r, err)
		return
	}
	setSession(w, session)
	flash(w, "Welcome to Abr. Your sign-in is ready.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
