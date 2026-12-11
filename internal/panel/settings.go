package panel

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Settings are the panel's own settings, kept with its private state since
// they include the Telegram bot token and webhook secrets.
type Settings struct {
	Telegram Telegram
	Alerts   Alerts
	// Auto maps app names to their push-to-deploy settings.
	Auto map[string]AutoDeploy
}

type Telegram struct {
	Token  string
	ChatID string
	// Proxy reaches Telegram where it is blocked, such as
	// socks5://127.0.0.1:1080 or http://127.0.0.1:8080; empty connects directly.
	Proxy string
}

func (t Telegram) Configured() bool { return t.Token != "" && t.ChatID != "" }

// Alerts chooses which events are sent to Telegram.
type Alerts struct {
	DeployFailed, DeploySucceeded, BackupFailed, NewErrors, ServiceFailed, DiskLow, Login bool
	// DiskPercent is the used share of a filesystem that counts as low space.
	DiskPercent int
}

func defaultAlerts() Alerts {
	return Alerts{DeployFailed: true, BackupFailed: true, NewErrors: true, ServiceFailed: true, DiskLow: true, Login: true, DiskPercent: 90}
}

// AutoDeploy deploys an app when its upstream branch gets new commits.
type AutoDeploy struct {
	// Webhook accepts GitHub push events signed with Secret.
	Webhook bool
	Secret  string `json:",omitempty"`
	// Poll asks GitHub for the branch's newest commit every Interval minutes.
	Poll     bool
	Interval int `json:",omitempty"`
	// Seen is the newest remote commit noticed; a commit is deployed
	// automatically once, so a failed one is not retried in a loop and a
	// rollback stays until the next push.
	Seen        string `json:",omitempty"`
	LastCheck   int64  `json:",omitempty"`
	LastError   string `json:",omitempty"`
	LastTrigger int64  `json:",omitempty"`
}

func (a AutoDeploy) On() bool { return a.Webhook || a.Poll }

const defaultPollMinutes = 5

type settingsStore struct {
	mu   sync.Mutex
	path string
	s    Settings
}

func loadSettings(dir string) (*settingsStore, error) {
	st := &settingsStore{path: filepath.Join(dir, "settings.json")}
	st.s.Alerts = defaultAlerts()
	if err := readJSON(st.path, &st.s); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if st.s.Auto == nil {
		st.s.Auto = map[string]AutoDeploy{}
	}
	if st.s.Alerts.DiskPercent < 50 || st.s.Alerts.DiskPercent > 99 {
		st.s.Alerts.DiskPercent = 90
	}
	return st, nil
}

// get returns a copy of the settings.
func (st *settingsStore) get() Settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	c := st.s
	c.Auto = make(map[string]AutoDeploy, len(st.s.Auto))
	for k, v := range st.s.Auto {
		c.Auto[k] = v
	}
	return c
}

// update changes the settings under the lock and saves them.
func (st *settingsStore) update(fn func(*Settings) error) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	next := st.s
	next.Auto = make(map[string]AutoDeploy, len(st.s.Auto))
	for k, v := range st.s.Auto {
		next.Auto[k] = v
	}
	if err := fn(&next); err != nil {
		return err
	}
	if err := writeJSON(st.path, next); err != nil {
		return err
	}
	st.s = next
	return nil
}

func validateProxy(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return fmt.Errorf("use a proxy URL such as socks5://127.0.0.1:1080 or http://127.0.0.1:8080")
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("the proxy URL takes no path")
	}
	return nil
}

func validateChatID(id string) error {
	if strings.HasPrefix(id, "@") && len(id) > 5 && len(id) <= 64 {
		return nil
	}
	if _, err := strconv.ParseInt(id, 10, 64); err == nil {
		return nil
	}
	return fmt.Errorf("use a numeric chat ID such as 123456789 or -1001234567890, or a channel such as @mychannel")
}

func validateBotToken(t string) error {
	id, secret, ok := strings.Cut(t, ":")
	if !ok || len(secret) < 20 || len(t) > 100 {
		return fmt.Errorf("use the token from @BotFather, such as 123456789:AAE…")
	}
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return fmt.Errorf("use the token from @BotFather, such as 123456789:AAE…")
	}
	for _, r := range secret {
		if !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-' || r == '_') {
			return fmt.Errorf("use the token from @BotFather, such as 123456789:AAE…")
		}
	}
	return nil
}
