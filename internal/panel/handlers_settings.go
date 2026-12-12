package panel

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"
)

type panelSettingsData struct {
	Settings     Settings
	TokenHint    string
	Sessions     []sessionInfo
	Current      string
	Pending      int
	LastErr      string
	LastSent     time.Time
	Domain       string
	AutoApps     []string
	AuditEntries []Entry
}

func (s *Server) panelSettings(w http.ResponseWriter, r *http.Request) {
	st := s.settings.get()
	d := panelSettingsData{Settings: st, Sessions: s.auth.list(), Current: userOf(r).key, AuditEntries: s.audit.recent(5)}
	if t := st.Telegram.Token; len(t) > 6 {
		d.TokenHint = "…" + t[len(t)-4:]
	}
	d.Pending, d.LastErr, d.LastSent = s.notify.status()
	if c, err := s.loadConfig(); err == nil {
		d.Domain = c.Panel.Domain
	}
	for name, a := range st.Auto {
		if a.On() {
			d.AutoApps = append(d.AutoApps, name)
		}
	}
	s.render(w, r, "settings", view{Title: "Settings", Section: "settings", Data: d})
}

func (s *Server) panelSettingsSubmit(w http.ResponseWriter, r *http.Request) {
	u := userOf(r)
	switch action := r.PathValue("action"); action {
	case "telegram":
		token, chat, proxy := value(r, "token"), value(r, "chat"), value(r, "proxy")
		err := s.settings.update(func(st *Settings) error {
			if r.PostFormValue("clear") == "on" {
				st.Telegram = Telegram{}
				return nil
			}
			if token != "" {
				if err := validateBotToken(token); err != nil {
					return err
				}
				st.Telegram.Token = token
			}
			if st.Telegram.Token == "" {
				return errorf("enter the bot token from @BotFather")
			}
			if err := validateChatID(chat); err != nil {
				return err
			}
			if err := validateProxy(proxy); err != nil {
				return err
			}
			st.Telegram.ChatID, st.Telegram.Proxy = chat, proxy
			return nil
		})
		s.note(r, "Save Telegram settings", "panel", "", err == nil)
		if err != nil {
			s.back(w, r, err.Error())
			return
		}
		s.done(w, r, "/settings#telegram", "Saved Telegram settings. Send a test message to check them.")
	case "test":
		ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
		err := sendTelegram(ctx, s.settings.get().Telegram, message("👋 Test from Abr · "+s.hostname(), []string{"Alerts from this server arrive here."}, s.link("/")))
		s.note(r, "Send Telegram test", "panel", "", err == nil)
		if err != nil {
			s.back(w, r, err.Error())
			return
		}
		s.done(w, r, "/settings#telegram", "Sent a test message to Telegram.")
	case "alerts":
		err := s.settings.update(func(st *Settings) error {
			on := func(name string) bool { return r.PostFormValue(name) == "on" }
			st.Alerts = Alerts{DeployFailed: on("deploy_failed"), DeploySucceeded: on("deploy_succeeded"), BackupFailed: on("backup_failed"), NewErrors: on("new_errors"), ServiceFailed: on("service_failed"), DiskLow: on("disk_low"), Login: on("login"), DiskPercent: max(50, min(99, atoi(value(r, "disk_percent"), 90)))}
			return nil
		})
		s.note(r, "Save alert settings", "panel", "", err == nil)
		if err != nil {
			s.back(w, r, err.Error())
			return
		}
		s.done(w, r, "/settings#alerts", "Saved alert settings.")
	case "password":
		err := s.auth.changePassword(r.PostFormValue("current"), r.PostFormValue("password"), r.PostFormValue("confirm"), value(r, "code"))
		s.note(r, "Change password", "panel", "", err == nil)
		if err != nil {
			s.back(w, r, err.Error())
			return
		}
		_ = s.auth.endOthers(u.key)
		s.done(w, r, "/settings#security", "Changed your password and signed out other sessions.")
	case "signout-others":
		err := s.auth.endOthers(u.key)
		s.note(r, "Sign out other sessions", "panel", "", err == nil)
		s.done(w, r, "/settings#security", "Signed out every other session.")
	default:
		s.notFound(w, r)
	}
}

type simpleError string

func (e simpleError) Error() string { return string(e) }

func errorf(text string) error { return simpleError(text) }

func (s *Server) auditPage(w http.ResponseWriter, r *http.Request) {
	entries := s.audit.recent(500)
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	result := r.URL.Query().Get("result")
	if result != "ok" && result != "failed" {
		result = ""
	}
	q := strings.ToLower(query)
	entries = slices.DeleteFunc(entries, func(e Entry) bool {
		return result != "" && e.OK != (result == "ok") ||
			!strings.Contains(strings.ToLower(e.Action+" "+e.Target+" "+e.User+" "+e.IP+" "+e.Detail), q)
	})
	s.render(w, r, "audit", view{Title: "Audit log", Section: "settings", Data: map[string]any{"Entries": entries, "Query": query, "Result": result}})
}
