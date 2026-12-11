package panel

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	passwordIterations = 600_000
	minPasswordLength  = 12
	// Sessions end after a day without use, and after 30 days in any case.
	sessionIdle     = 24 * time.Hour
	sessionLifetime = 30 * 24 * time.Hour
	setupLifetime   = time.Hour
	// An address is refused for a while after this many failed sign-ins.
	maxFailures   = 5
	failureWindow = 15 * time.Minute
)

type admin struct {
	Username   string
	Salt, Hash []byte
	Iterations int
	TOTP       string
	// LastStep is the newest authenticator step used, refused afterwards.
	LastStep int64
	Changed  time.Time
}

type session struct {
	CSRF          string
	Created, Seen time.Time
	IP, Agent     string
}

// setupLink lets whoever holds it choose the admin login once.
type setupLink struct {
	Hash    string
	Expires time.Time
	// TOTP is chosen when the link is first opened, so reloading keeps the QR code.
	TOTP string `json:",omitempty"`
}

type auth struct {
	mu       sync.Mutex
	dir      string
	now      func() time.Time
	admin    *admin
	sessions map[string]*session // By SHA-256 of the cookie token.
	saved    time.Time
	failures map[string][]time.Time
}

func newAuth(dir string, now func() time.Time) (*auth, error) {
	a := &auth{dir: dir, now: now, sessions: map[string]*session{}, failures: map[string][]time.Time{}}
	var ad admin
	if err := readJSON(a.adminPath(), &ad); err == nil {
		a.admin = &ad
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := readJSON(a.sessionsPath(), &a.sessions); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if a.sessions == nil {
		a.sessions = map[string]*session{}
	}
	return a, nil
}

func (a *auth) adminPath() string    { return filepath.Join(a.dir, "admin.json") }
func (a *auth) sessionsPath() string { return filepath.Join(a.dir, "sessions.json") }
func setupPath(dir string) string    { return filepath.Join(dir, "setup.json") }

// IssueSetupLink returns a token for /setup/TOKEN, valid for an hour. The
// current login keeps working until the link is used.
func IssueSetupLink(stateDir string) (string, error) {
	dir := Dir(stateDir)
	if err := ensureDir(dir); err != nil {
		return "", err
	}
	t := token(24)
	sum := sha256.Sum256([]byte(t))
	return t, writeJSON(setupPath(dir), setupLink{Hash: hex.EncodeToString(sum[:]), Expires: time.Now().Add(setupLifetime)})
}

// Configured reports whether an admin login exists.
func Configured(stateDir string) bool {
	_, err := os.Stat(filepath.Join(Dir(stateDir), "admin.json"))
	return err == nil
}

// openSetup returns the pending setup link when t matches it.
func (a *auth) openSetup(t string) (*setupLink, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.setup(t)
}

// setup returns the pending setup link when t matches it; the caller holds mu.
func (a *auth) setup(t string) (*setupLink, error) {
	var link setupLink
	if err := readJSON(setupPath(a.dir), &link); err != nil {
		return nil, errInvalidLink
	}
	sum := sha256.Sum256([]byte(t))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(link.Hash)) != 1 || a.now().After(link.Expires) {
		return nil, errInvalidLink
	}
	if link.TOTP == "" {
		link.TOTP = newTOTPSecret()
		if err := writeJSON(setupPath(a.dir), link); err != nil {
			return nil, err
		}
	}
	return &link, nil
}

var errInvalidLink = errors.New("this setup link is invalid or has expired; run sudo abr panel reset for a new one")

func validatePassword(username, password, confirm string) error {
	switch {
	case !validUsername(username):
		return fmt.Errorf("use 1–32 lowercase letters, digits, dots, hyphens or underscores for the username")
	case utf8.RuneCountInString(password) < minPasswordLength:
		return fmt.Errorf("use at least %d characters for the password", minPasswordLength)
	case len(password) > 1024:
		return fmt.Errorf("use at most 1024 bytes for the password")
	case password != confirm:
		return fmt.Errorf("the passwords do not match")
	case strings.EqualFold(password, username):
		return fmt.Errorf("the password must differ from the username")
	}
	return nil
}

func validUsername(s string) bool {
	if len(s) < 1 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func hashPassword(password string, salt []byte, iterations int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, iterations, 32)
}

// completeSetup saves the new login from a setup link, ends every session
// and consumes the link.
func (a *auth) completeSetup(t, username, password, confirm, code string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	link, err := a.setup(t)
	if err != nil {
		return err
	}
	if err := validatePassword(username, password, confirm); err != nil {
		return err
	}
	step, ok := verifyTOTP(link.TOTP, code, a.now(), 0)
	if !ok {
		return fmt.Errorf("the authenticator code is not correct; check the time on your phone and try the newest code")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	hash, err := hashPassword(password, salt, passwordIterations)
	if err != nil {
		return err
	}
	ad := &admin{Username: username, Salt: salt, Hash: hash, Iterations: passwordIterations, TOTP: link.TOTP, LastStep: step, Changed: a.now()}
	if err := writeJSON(a.adminPath(), ad); err != nil {
		return err
	}
	a.admin = ad
	a.sessions = map[string]*session{}
	if err := a.saveSessions(); err != nil {
		return err
	}
	return os.Remove(setupPath(a.dir))
}

// blocked reports whether ip failed too often recently.
func (a *auth) blocked(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.recentFailures(ip)) >= maxFailures
}

func (a *auth) recentFailures(ip string) []time.Time {
	var recent []time.Time
	for _, t := range a.failures[ip] {
		if a.now().Sub(t) < failureWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 {
		delete(a.failures, ip)
	} else {
		a.failures[ip] = recent
	}
	return recent
}

func (a *auth) fail(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failures[ip] = append(a.recentFailures(ip), a.now())
	// Bound memory when many addresses fail.
	if len(a.failures) > 10000 {
		for k := range a.failures {
			delete(a.failures, k)
			if len(a.failures) <= 5000 {
				break
			}
		}
	}
}

var errLogin = errors.New("the username, password or authenticator code is not correct")

// login checks all three factors with the same work whether or not the
// username exists, so timing does not reveal it.
func (a *auth) login(username, password, code string) error {
	a.mu.Lock()
	ad := a.admin
	a.mu.Unlock()
	if ad == nil {
		return fmt.Errorf("no login yet; run sudo abr panel reset on the server for a setup link")
	}
	hash, err := hashPassword(password, ad.Salt, ad.Iterations)
	if err != nil {
		return err
	}
	passwordOK := subtle.ConstantTimeCompare(hash, ad.Hash) == 1
	userOK := subtle.ConstantTimeCompare([]byte(username), []byte(ad.Username)) == 1
	if !passwordOK || !userOK {
		return errLogin
	}
	return a.checkCode(code)
}

// checkCode verifies an authenticator code and remembers its step.
func (a *auth) checkCode(code string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.admin == nil {
		return errLogin
	}
	step, ok := verifyTOTP(a.admin.TOTP, code, a.now(), a.admin.LastStep)
	if !ok {
		return errLogin
	}
	updated := *a.admin
	updated.LastStep = step
	if err := writeJSON(a.adminPath(), &updated); err != nil {
		return err
	}
	a.admin = &updated
	return nil
}

// confirm verifies a code for a dangerous action. The step used to sign in
// may be used again, since the session already proved it.
func (a *auth) confirm(code string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.admin == nil {
		return errLogin
	}
	if _, ok := verifyTOTP(a.admin.TOTP, code, a.now(), a.admin.LastStep-2); !ok {
		return fmt.Errorf("the authenticator code is not correct")
	}
	return nil
}

func (a *auth) username() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.admin == nil {
		return ""
	}
	return a.admin.Username
}

func sessionKey(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// start creates a session and returns its cookie token.
func (a *auth) start(ip, agent string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := token(32)
	now := a.now()
	a.sessions[sessionKey(t)] = &session{CSRF: token(24), Created: now, Seen: now, IP: ip, Agent: truncate(agent, 200)}
	return t, a.saveSessions()
}

// lookup returns the live session for a cookie token and marks it used.
func (a *auth) lookup(t, ip string) (*session, string, bool) {
	if t == "" {
		return nil, "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	key := sessionKey(t)
	s, ok := a.sessions[key]
	now := a.now()
	if !ok || now.Sub(s.Seen) > sessionIdle || now.Sub(s.Created) > sessionLifetime {
		if ok {
			delete(a.sessions, key)
			_ = a.saveSessions()
		}
		return nil, "", false
	}
	s.Seen, s.IP = now, ip
	// Persist activity at most once a minute.
	if now.Sub(a.saved) > time.Minute {
		_ = a.saveSessions()
	}
	copy := *s
	return &copy, key, true
}

func (a *auth) end(key string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, key)
	return a.saveSessions()
}

// endOthers signs out every session except keep.
func (a *auth) endOthers(keep string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k := range a.sessions {
		if k != keep {
			delete(a.sessions, k)
		}
	}
	return a.saveSessions()
}

type sessionInfo struct {
	Key           string
	Created, Seen time.Time
	IP, Agent     string
}

func (a *auth) list() []sessionInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	var result []sessionInfo
	for k, s := range a.sessions {
		result = append(result, sessionInfo{Key: k, Created: s.Created, Seen: s.Seen, IP: s.IP, Agent: s.Agent})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Seen.After(result[j].Seen) })
	return result
}

// changePassword replaces the password after checking the current one and a code.
func (a *auth) changePassword(current, password, confirm, code string) error {
	a.mu.Lock()
	ad := a.admin
	a.mu.Unlock()
	if ad == nil {
		return errLogin
	}
	hash, err := hashPassword(current, ad.Salt, ad.Iterations)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(hash, ad.Hash) != 1 {
		return fmt.Errorf("the current password is not correct")
	}
	if err := validatePassword(ad.Username, password, confirm); err != nil {
		return err
	}
	if err := a.confirm(code); err != nil {
		return err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	if hash, err = hashPassword(password, salt, passwordIterations); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	updated := *a.admin
	updated.Salt, updated.Hash, updated.Iterations, updated.Changed = salt, hash, passwordIterations, a.now()
	if err := writeJSON(a.adminPath(), &updated); err != nil {
		return err
	}
	a.admin = &updated
	return nil
}

// saveSessions writes live sessions; the caller holds mu.
func (a *auth) saveSessions() error {
	now := a.now()
	for k, s := range a.sessions {
		if now.Sub(s.Seen) > sessionIdle || now.Sub(s.Created) > sessionLifetime {
			delete(a.sessions, k)
		}
	}
	a.saved = now
	return writeJSON(a.sessionsPath(), a.sessions)
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
