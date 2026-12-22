package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"abr/internal/config"
	"abr/internal/manager"
)

// telegramAPI is replaced in tests.
var telegramAPI = "https://api.telegram.org"

// sendTelegram posts one message. Errors never include the bot token,
// which is part of the request URL.
func sendTelegram(ctx context.Context, t Telegram, text string) error {
	if !t.Configured() {
		return fmt.Errorf("Telegram is not configured")
	}
	transport := &http.Transport{Proxy: nil, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 20 * time.Second}
	if t.Proxy != "" {
		u, err := url.Parse(t.Proxy)
		if err != nil {
			return fmt.Errorf("invalid proxy URL")
		}
		transport.Proxy = http.ProxyURL(u)
	}
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	defer transport.CloseIdleConnections()
	form := url.Values{"chat_id": {t.ChatID}, "text": {text}, "parse_mode": {"HTML"}, "disable_web_page_preview": {"true"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, telegramAPI+"/bot"+t.Token+"/sendMessage", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("cannot prepare the Telegram request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return fmt.Errorf("cannot reach Telegram%s: %s", viaProxy(t), strings.ReplaceAll(err.Error(), t.Token, "…"))
	}
	defer resp.Body.Close()
	var answer struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&answer)
	if resp.StatusCode != http.StatusOK || !answer.OK {
		reason := answer.Description
		if reason == "" {
			reason = resp.Status
		}
		return fmt.Errorf("Telegram refused the message: %s", strings.ReplaceAll(reason, t.Token, "…"))
	}
	return nil
}

func viaProxy(t Telegram) string {
	if t.Proxy == "" {
		return " directly; set a proxy if Telegram is blocked here"
	}
	return " through the proxy"
}

// message builds a Telegram HTML message: a bold title, lines and an
// optional link to the panel.
func message(title string, lines []string, link string) string {
	var b strings.Builder
	b.WriteString("<b>" + html.EscapeString(title) + "</b>")
	for _, l := range lines {
		b.WriteString("\n" + html.EscapeString(l))
	}
	if link != "" {
		b.WriteString("\n<a href=\"" + html.EscapeString(link) + "\">Open in Abr</a>")
	}
	if b.Len() > 3900 {
		return b.String()[:3900] + "…"
	}
	return b.String()
}

// notifier sends alerts, retrying for a while when Telegram is unreachable.
type notifier struct {
	mu       sync.Mutex
	settings *settingsStore
	outbox   []string
	lastErr  string
	lastSent time.Time
	hostname string
}

func (n *notifier) send(text string) {
	if !n.settings.get().Telegram.Configured() {
		return
	}
	n.mu.Lock()
	n.outbox = append(n.outbox, text)
	if len(n.outbox) > 50 {
		n.outbox = n.outbox[len(n.outbox)-50:]
	}
	n.mu.Unlock()
	go n.flush()
}

var flushing sync.Mutex

// flush sends queued messages in order, stopping at the first failure.
func (n *notifier) flush() {
	if !flushing.TryLock() {
		return
	}
	defer flushing.Unlock()
	t := n.settings.get().Telegram
	for {
		n.mu.Lock()
		if len(n.outbox) == 0 {
			n.mu.Unlock()
			return
		}
		text := n.outbox[0]
		n.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		err := sendTelegram(ctx, t, text)
		cancel()
		n.mu.Lock()
		if err != nil {
			n.lastErr = err.Error()
			n.mu.Unlock()
			return
		}
		n.lastErr, n.lastSent = "", time.Now()
		n.outbox = n.outbox[1:]
		n.mu.Unlock()
	}
}

func (n *notifier) status() (pending int, lastErr string, lastSent time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.outbox), n.lastErr, n.lastSent
}

// watchState remembers what was already reported, across restarts.
type watchState struct {
	Started int64 `json:",omitempty"`
	// Newest deployment start and backup attempt seen per app, Unix nanoseconds.
	Deploys map[string]int64 `json:",omitempty"`
	Backups map[string]int64 `json:",omitempty"`
	// Error groups alerted, by app and group ID, with the Unix time.
	Errors        map[string]int64 `json:",omitempty"`
	ErrorsChecked map[string]int64 `json:",omitempty"`
	// Apps and filesystems currently reported as failed or low on space.
	Failed map[string]bool `json:",omitempty"`
	Disk   map[string]bool `json:",omitempty"`
	// Addresses that signed in, with the Unix time.
	Logins map[string]int64 `json:",omitempty"`
}

func (w *watchState) init() {
	for _, m := range []*map[string]int64{&w.Deploys, &w.Backups, &w.Errors, &w.ErrorsChecked, &w.Logins} {
		if *m == nil {
			*m = map[string]int64{}
		}
	}
	for _, m := range []*map[string]bool{&w.Failed, &w.Disk} {
		if *m == nil {
			*m = map[string]bool{}
		}
	}
}

// watch checks for events worth an alert once a minute.
func (s *Server) watch(ctx context.Context) {
	path := filepath.Join(s.dir, "alerts.json")
	var state watchState
	if err := readJSON(path, &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.logf("alerts: %v", err)
	}
	state.init()
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	round := 0
	for {
		s.watchOnce(&state, round%10 == 0)
		round++
		s.watchMu.Lock()
		s.watchState = state
		err := writeJSON(path, state)
		s.watchMu.Unlock()
		if err != nil {
			s.logf("alerts: %v", err)
		}
		s.notify.flush()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) watchOnce(state *watchState, checkErrors bool) {
	settings := s.settings.get()
	alerts := settings.Alerts
	c, err := config.Load(s.o.ConfigPath)
	if err != nil {
		return
	}
	// The first round only learns the current state, so enabling alerts does
	// not report old events.
	quiet := state.Started == 0
	if quiet {
		state.Started = s.now().Unix()
	}
	alert := func(on bool, text string) {
		if on && !quiet {
			s.notify.send(text)
		}
	}
	for _, a := range c.Apps {
		deployments, err := s.o.Backend.Deployments(a.Name, 5)
		if err != nil || len(deployments) == 0 {
			continue
		}
		seen := state.Deploys[a.Name]
		for i := len(deployments) - 1; i >= 0; i-- {
			d := deployments[i]
			if d.Started.UnixNano() <= seen || d.Finished.IsZero() {
				continue
			}
			kind := "Deploy"
			if d.Rollback {
				kind = "Rollback"
			}
			if d.Success {
				alert(alerts.DeploySucceeded, message(fmt.Sprintf("✅ %s succeeded · %s", kind, a.Name), []string{"Commit " + shortCommit(d.Commit) + " · " + d.Duration().Round(time.Second).String()}, s.link("/apps/"+a.Name+"/deployments")))
			} else {
				alert(alerts.DeployFailed, message(fmt.Sprintf("❌ %s failed · %s", kind, a.Name), []string{firstLine(d.Error)}, s.link("/apps/"+a.Name+"/deployments")))
			}
		}
		state.Deploys[a.Name] = max(seen, deployments[0].Started.UnixNano())
	}
	if backups, err := s.o.Backend.Backups(); err == nil {
		for name, b := range backups {
			attempt := b.LastAttempt.UnixNano()
			if attempt > state.Backups[name] {
				if b.LastError != "" && b.LastAttempt.After(b.LastSuccess) {
					alert(alerts.BackupFailed, message("❌ Backup failed · "+name, []string{firstLine(b.LastError)}, s.link("/server/backups")))
				}
				state.Backups[name] = attempt
			}
		}
	}
	// Failures that begin while a server update restarts services are its own;
	// those that last past its quiet period are reported then.
	update, err := manager.Manager{StateDir: s.o.StateDir}.LastServerUpdate()
	if err != nil {
		s.logf("alerts: %v", err)
	}
	if services, err := s.o.Backend.Services(); err == nil {
		for name, sv := range services {
			failed := sv.State() == "failed"
			if failed && !state.Failed[name] && update.Covers(s.now()) {
				continue
			}
			if failed && !state.Failed[name] {
				var units []string
				for _, u := range sv.Units {
					if u.Active == "failed" {
						units = append(units, u.Name)
					}
				}
				alert(alerts.ServiceFailed, message("🔴 Service failed · "+name, []string{strings.Join(units, ", ")}, s.link("/apps/"+name)))
			}
			if !failed && state.Failed[name] {
				alert(alerts.ServiceFailed, message("🟢 Services recovered · "+name, nil, s.link("/apps/"+name)))
			}
			if failed {
				state.Failed[name] = true
			} else {
				delete(state.Failed, name)
			}
		}
	}
	if filesystems, err := s.o.Backend.Filesystems(); err == nil {
		for _, f := range filesystems {
			low := f.UsedPercent >= float64(alerts.DiskPercent)
			if low && !state.Disk[f.Path] {
				alert(alerts.DiskLow, message("🟠 Low disk space · "+s.hostname(), []string{fmt.Sprintf("%s is %.0f%% full, %s free", f.Path, f.UsedPercent, bytesText(f.AvailableBytes))}, s.link("/server/disk")))
			}
			if low {
				state.Disk[f.Path] = true
			} else if f.UsedPercent < float64(alerts.DiskPercent)-3 {
				delete(state.Disk, f.Path)
			}
		}
	}
	if checkErrors && alerts.NewErrors && settings.Telegram.Configured() {
		s.watchErrors(c, state, quiet, update)
	}
	// Forget old alerts and logins.
	for k, t := range state.Errors {
		if s.now().Unix()-t > 7*24*3600 {
			delete(state.Errors, k)
		}
	}
	// Sign-ins add to the same map while this runs.
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	for k, t := range state.Logins {
		if s.now().Unix()-t > 90*24*3600 {
			delete(state.Logins, k)
		}
	}
}

// watchErrors reports error groups first seen since the last check, except
// those first logged during a server update or its quiet period.
func (s *Server) watchErrors(c config.Config, state *watchState, quiet bool, update manager.ServerUpdate) {
	for _, a := range c.Apps {
		if a.Type != "laravel" {
			continue
		}
		checked := state.ErrorsChecked[a.Name]
		now := s.now().Unix()
		groups, _, err := s.o.Backend.Errors(a.Name, "2h")
		if err != nil {
			continue
		}
		state.ErrorsChecked[a.Name] = now
		if checked == 0 || quiet {
			for _, g := range groups {
				state.Errors[a.Name+"/"+g.ID] = now
			}
			continue
		}
		var lines []string
		for _, g := range groups {
			key := a.Name + "/" + g.ID
			if g.First.Unix() <= checked || now-state.Errors[key] < 24*3600 {
				continue
			}
			if update.Covers(g.First) {
				state.Errors[key] = now
				continue
			}
			state.Errors[key] = now
			if len(lines) < 5 {
				lines = append(lines, fmt.Sprintf("• %s ×%d", truncate(g.Title(), 160), g.Count))
			}
		}
		if len(lines) > 0 {
			s.notify.send(message("🐞 New errors · "+a.Name, lines, s.link("/apps/"+a.Name+"/errors")))
		}
	}
}

// loginAlert reports a sign-in from an address not seen in 90 days.
func (s *Server) loginAlert(ip, agent string) {
	if !s.settings.get().Alerts.Login {
		return
	}
	s.watchMu.Lock()
	state := &s.watchState
	state.init()
	_, known := state.Logins[ip]
	state.Logins[ip] = s.now().Unix()
	s.watchMu.Unlock()
	if !known {
		s.notify.send(message("🔐 New sign-in · "+s.hostname(), []string{"From " + ip, truncate(agent, 120)}, s.link("/settings")))
	}
}

func (s *Server) hostname() string {
	if s.notify.hostname != "" {
		return s.notify.hostname
	}
	name, _ := os.Hostname()
	return name
}

// link is an absolute panel URL for alerts, when the panel has a domain.
func (s *Server) link(path string) string {
	c, err := config.Load(s.o.ConfigPath)
	if err != nil || c.Panel.Domain == "" {
		return ""
	}
	return "https://" + c.Panel.Domain + path
}

func shortCommit(c string) string {
	if len(c) > 7 {
		return c[:7]
	}
	if c == "" {
		return "—"
	}
	return c
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return truncate(line, 300)
}

func bytesText(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
