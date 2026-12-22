package panel

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"abr"
	"abr/internal/config"
	"abr/internal/disk"
	"abr/internal/laravellog"
	"abr/internal/manager"
	"abr/internal/resources"
	"abr/internal/table"
)

// The test binary stands in for abr when jobs start "abr ... panel job ID".
func TestMain(m *testing.M) {
	if len(os.Args) == 6 && os.Args[1] == "--state-dir" && os.Args[3] == "panel" && os.Args[4] == "job" {
		err := RunJob(os.Args[2], os.Args[5], func(args []string, out io.Writer) error {
			switch args[0] {
			case "fail":
				fmt.Fprintln(out, "about to fail")
				return fmt.Errorf("it failed")
			case "stdin":
				data, _ := io.ReadAll(os.Stdin)
				fmt.Fprintf(out, "read %d bytes\n", len(data))
				return nil
			}
			fmt.Fprintln(out, "hello from", strings.Join(args, " "))
			return table.Write(out, table.Table{Headers: []string{"APP", "STATE"}, Rows: [][]table.Cell{{table.Styled("api", table.Strong), table.Styled("running", table.Good)}}})
		})
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type fakeBackend struct{ runs [][]string }

func (f *fakeBackend) Run(args []string, out io.Writer) error {
	f.runs = append(f.runs, args)
	fmt.Fprintln(out, "output of", strings.Join(args, " "))
	return table.Write(out, table.Table{Headers: []string{"NAME", "VALUE"}, Rows: [][]table.Cell{table.Texts("a", "1")}})
}

func (f *fakeBackend) Usage(name string, previous *resources.Sample) (resources.Report, resources.Sample, error) {
	return resources.Report{Host: resources.Host{Cores: 4, CPUPercent: 12.5, MemoryTotal: 8 << 30, MemoryUsed: 3 << 30, MemoryPercent: 37.5, Load: [3]float64{0.4, 0.3, 0.2}},
		Apps: []resources.App{{Name: "api", Kind: "app", Known: true, CPUPercent: 3.2, MemoryBytes: 300 << 20, MemoryPercent: 3.6, Processes: 9, Threads: 20}}}, resources.Sample{}, nil
}

func (f *fakeBackend) Filesystems() ([]disk.Filesystem, error) {
	return []disk.Filesystem{{Path: "/", CapacityBytes: 80 << 30, UsedBytes: 30 << 30, AvailableBytes: 50 << 30, UsedPercent: 37.5}}, nil
}

func (f *fakeBackend) Disk(bool) (disk.Report, error) {
	fs, _ := f.Filesystems()
	return disk.Report{MeasuredAt: time.Now(), Filesystems: fs, Apps: []disk.App{{Name: "api", ProjectBytes: 1 << 30, TotalBytes: 2 << 30, DatabaseManaged: true, DatabaseBytes: 1 << 30}}}, nil
}

func (f *fakeBackend) Errors(name, since string) ([]laravellog.Group, *time.Time, error) {
	now := time.Now()
	return []laravellog.Group{{ID: "abc123", Level: laravellog.Error, Exception: "RuntimeException", Message: "Something broke", Location: "app/Http/Kernel.php:10", Count: 3, First: now.Add(-time.Hour), Last: now, New: true}}, &now, nil
}

func (f *fakeBackend) Releases(string) (string, []string, error) {
	return "20261210T120000Z-abcdef1", []string{"20261209T120000Z-1234567"}, nil
}

func (f *fakeBackend) Deployments(name string, limit int) ([]Deployment, error) {
	now := time.Now()
	return []Deployment{{App: name, Commit: "abcdef1234567890", Release: "20261210T120000Z-abcdef1", Started: now.Add(-time.Minute), Finished: now, Success: true, Steps: []Step{{Step: "composer install", Seconds: 12.5}}}}, nil
}

func (f *fakeBackend) Services() (map[string]Services, error) {
	return map[string]Services{
		"api":    {Installed: true, Enabled: true, Units: []Unit{{Name: "abr-api-web.service", Active: "active", Sub: "running"}}},
		"portal": {Installed: true, Enabled: true, Units: []Unit{{Name: "abr-portal-queue.service", Active: "failed", Sub: "failed"}}},
	}, nil
}

func (f *fakeBackend) Backups() (map[string]BackupResult, error) { return nil, nil }

func (f *fakeBackend) ReadEnv(string) ([]byte, bool, error) {
	return []byte("APP_NAME=api\n"), true, nil
}

func (f *fakeBackend) SaveEnv(string, []byte) error { return nil }

func (f *fakeBackend) Remote(string) (Remote, error) {
	return Remote{Branch: "main", Remote: "1111111111111111111111111111111111111111"}, nil
}

type testPanel struct {
	*Server
	backend       *fakeBackend
	cookie, csrf  string
	secret, state string
}

// newTestPanel starts a panel on the example configuration, signed in.
func newTestPanel(t *testing.T) *testPanel {
	t.Helper()
	state := t.TempDir()
	configPath := filepath.Join(state, "config.toml")
	example, err := abr.ExampleConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, example, 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	backend := &fakeBackend{}
	s, err := New(Options{Version: "1.0.0", ConfigPath: configPath, StateDir: state, AppsDir: filepath.Join(state, "apps"), DryRun: true,
		Executable: executable, BaseArgs: []string{"--state-dir", state}, Backend: backend})
	if err != nil {
		t.Fatal(err)
	}
	p := &testPanel{Server: s, backend: backend, state: state}
	link, err := IssueSetupLink(state)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := s.auth.openSetup(link)
	if err != nil {
		t.Fatal(err)
	}
	p.secret = opened.TOTP
	code, _ := totpCode(p.secret, time.Now().Unix()/totpStep)
	if err := s.auth.completeSetup(link, "admin", "correct horse battery", "correct horse battery", code); err != nil {
		t.Fatal(err)
	}
	if p.cookie, err = s.auth.start("127.0.0.1", "test"); err != nil {
		t.Fatal(err)
	}
	sess, _, _ := s.auth.lookup(p.cookie, "127.0.0.1")
	p.csrf = sess.CSRF
	return p
}

func (p *testPanel) do(method, target string, form url.Values, headers ...string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, "https://panel.example.com"+target, body)
	r.RemoteAddr = "127.0.0.1:1234"
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if p.cookie != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: p.cookie})
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	p.handler.ServeHTTP(w, r)
	return w
}

func TestTOTPMatchesRFC6238(t *testing.T) {
	// RFC 6238's SHA-1 key, base32-encoded; six digits of its test vectors.
	secret := totpEncoding.EncodeToString([]byte("12345678901234567890"))
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 2000000000: "279037"} {
		if got, _ := totpCode(secret, at/totpStep); got != want {
			t.Errorf("code at %d = %s, want %s", at, got, want)
		}
	}
	now := time.Unix(1234567890, 0)
	step, ok := verifyTOTP(secret, "005 924", now, 0)
	if !ok {
		t.Fatal("a current code with a space was refused")
	}
	if _, ok := verifyTOTP(secret, "005924", now, step); ok {
		t.Fatal("a used code was accepted again")
	}
	previous, _ := totpCode(secret, now.Unix()/totpStep-1)
	if _, ok := verifyTOTP(secret, previous, now, 0); !ok {
		t.Fatal("the previous step's code was refused")
	}
	old, _ := totpCode(secret, now.Unix()/totpStep-3)
	if _, ok := verifyTOTP(secret, old, now, 0); ok {
		t.Fatal("a code from 90 seconds ago was accepted")
	}
}

func TestLoginNeedsAllFactorsAndLimitsFailures(t *testing.T) {
	p := newTestPanel(t)
	future := time.Now().Add(2 * totpStep * time.Second)
	p.auth.now = func() time.Time { return future }
	code, _ := totpCode(p.secret, future.Unix()/totpStep)
	if err := p.auth.login("admin", "wrong password!", code); err == nil {
		t.Fatal("wrong password accepted")
	}
	if err := p.auth.login("root", "correct horse battery", code); err == nil {
		t.Fatal("wrong username accepted")
	}
	if err := p.auth.login("admin", "correct horse battery", "000000"); err == nil && code != "000000" {
		t.Fatal("wrong code accepted")
	}
	if err := p.auth.login("admin", "correct horse battery", code); err != nil {
		t.Fatalf("correct login refused: %v", err)
	}
	if err := p.auth.login("admin", "correct horse battery", code); err == nil {
		t.Fatal("a code was accepted twice")
	}
	for range maxFailures {
		p.auth.fail("203.0.113.9")
	}
	if !p.auth.blocked("203.0.113.9") || p.auth.blocked("203.0.113.10") {
		t.Fatal("failures are not limited per address")
	}
	p.auth.now = func() time.Time { return future.Add(failureWindow + time.Second) }
	if p.auth.blocked("203.0.113.9") {
		t.Fatal("an address stays blocked after the window")
	}
}

func TestSetupLinkWorksOnce(t *testing.T) {
	p := newTestPanel(t)
	if _, err := p.auth.openSetup("anything"); err == nil {
		t.Fatal("a used setup link still opens")
	}
	link, err := IssueSetupLink(p.state)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.auth.completeSetup(link, "admin", "short", "short", "123456"); err == nil {
		t.Fatal("a short password was accepted")
	}
	w := p.do("GET", "/setup/"+link, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Add Abr to your authenticator") {
		t.Fatalf("setup page: %d %s", w.Code, w.Body.String())
	}
}

func TestPagesRequireSignInAndRender(t *testing.T) {
	p := newTestPanel(t)
	cookie := p.cookie
	p.cookie = ""
	if w := p.do("GET", "/apps", nil); w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login?next=") {
		t.Fatalf("signed-out request: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := p.do("GET", "/login", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `autocomplete="one-time-code"`) {
		t.Fatalf("login page: %d", w.Code)
	}
	p.cookie = cookie
	pages := []string{"/", "/overview/live", "/monitor", "/monitor?range=7d", "/monitor/live", "/more", "/apps", "/apps/new", "/apps/new/register", "/apps/new/register?name=api",
		"/apps/api", "/apps/api/live", "/apps/api/deployments", "/apps/api/errors", "/apps/api/errors?since=deploy&q=broke", "/apps/api/errors/abc123", "/apps/api/logs", "/apps/api/logs?type=application&lines=50",
		"/apps/api/env", "/apps/api/env?setup=1", "/apps/api/settings", "/apps/api/database", "/apps/api/artisan", "/apps/api/autodeploy", "/apps/api/manage", "/apps/api/manage?disk=1",
		"/apps/frontend", "/apps/frontend/settings", "/apps/portal/manage",
		"/groups", "/jobs", "/server", "/settings", "/audit",
		// Slow sections that pages load after they show.
		"/apps/api?part=status", "/apps/api/errors?part=list", "/apps/api/errors?since=deploy&q=broke&part=list", "/apps/api/errors/abc123?part=detail",
		"/apps/api/logs?part=output", "/apps/api/manage?disk=1&part=disk", "/server/backups?hostkey=1&part=output", "/server/disk?refresh=1&part=output"}
	for page := range serverPages {
		pages = append(pages, "/server/"+page, "/server/"+page+"?part=output")
	}
	for _, page := range pages {
		w := p.do("GET", page, nil)
		if w.Code != 200 {
			t.Errorf("GET %s: %d %s", page, w.Code, w.Body.String())
			continue
		}
		body := w.Body.String()
		if strings.Contains(body, "cannot show") || strings.Contains(body, "ZgotmplZ") || strings.Contains(body, "<no value>") {
			t.Errorf("GET %s rendered a template error:\n%s", page, body)
		}
	}
	for _, page := range []string{"/apps/missing", "/groups/missing", "/jobs/20260101T000000-abcdefgh", "/server/nope"} {
		if w := p.do("GET", page, nil); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", page, w.Code)
		}
	}
	if w := p.do("GET", "/apps/api/logs", nil, "HX-Request", "true", "HX-Target", "log-output"); strings.Contains(w.Body.String(), "<html") || !strings.Contains(w.Body.String(), "output of logs api") {
		t.Errorf("log refresh did not render only the output: %s", w.Body.String())
	}
}

// Every "filter" bar names a list on its page and the list's rows carry the
// text and values it searches; every dialog has a close button.
func TestListsCarryTheirFilters(t *testing.T) {
	p := newTestPanel(t)
	bar := regexp.MustCompile(`data-filter="([^"]+)"`)
	for page, wants := range map[string][]string{
		"/apps":                 {`data-item="api `, `data-state="`, `data-type="laravel"`, `data-type="nuxt"`},
		"/apps/api/deployments": nil,
		"/groups":               nil,
		"/server/backups":       nil,
	} {
		body := p.do("GET", page, nil).Body.String()
		bars := bar.FindAllStringSubmatch(body, -1)
		if len(bars) == 0 {
			t.Errorf("%s has no filter", page)
		}
		for _, m := range bars {
			if n := strings.Count(body, ` id="`+m[1]+`"`); n != 1 {
				t.Errorf("%s filters %q, which is on the page %d times", page, m[1], n)
			}
		}
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %s", page, want)
			}
		}
		if strings.Count(body, "<dialog") != strings.Count(body, `aria-label="Close"`) {
			t.Errorf("%s has a dialog without a close button", page)
		}
	}
}

func TestAuditFiltersBySearchAndResult(t *testing.T) {
	p := newTestPanel(t)
	p.audit.add(Entry{Action: "Deploy shop", Target: "shop", OK: true})
	p.audit.add(Entry{Action: "Deploy blog", Target: "blog"})
	for query, want := range map[string][2]bool{
		"": {true, true}, "?result=ok": {true, false}, "?result=failed": {false, true}, "?q=SHOP": {true, false},
		"?q=shop&result=failed": {false, false}, "?result=nonsense": {true, true},
	} {
		body := p.do("GET", "/audit"+query, nil).Body.String()
		if got := [2]bool{strings.Contains(body, "Deploy shop"), strings.Contains(body, "Deploy blog")}; got != want {
			t.Errorf("/audit%s shows shop, blog = %v, want %v", query, got, want)
		}
	}
}

func TestSlowSectionsLoadAfterThePage(t *testing.T) {
	p := newTestPanel(t)
	for _, c := range []struct{ page, part, command, want string }{
		{"/server/diagnostics", "output", "doctor", "output of doctor"},
		{"/server/logs?type=history", "output", "logs", "output of logs --all --type=history"},
		{"/apps/api", "status", "status", "output of status api"},
		{"/apps/api/logs", "output", "logs", "output of logs api"},
		{"/apps/api/errors/abc123", "detail", "errors", "output of errors api abc123"},
	} {
		p.backend.runs = nil
		w := p.do("GET", c.page, nil)
		body := w.Body.String()
		if w.Code != 200 || len(p.backend.runs) != 0 {
			t.Errorf("GET %s: %d, ran %v before showing the page", c.page, w.Code, p.backend.runs)
		}
		if !strings.Contains(body, "data-deferred") || !strings.Contains(body, "part="+c.part) {
			t.Errorf("GET %s has no placeholder loading part=%s", c.page, c.part)
		}
		sep := "?"
		if strings.Contains(c.page, "?") {
			sep = "&"
		}
		w = p.do("GET", c.page+sep+"part="+c.part, nil, "HX-Request", "true")
		body = w.Body.String()
		if w.Code != 200 || strings.Contains(body, "<html") || !strings.Contains(body, c.want) {
			t.Errorf("GET %s part %s: %d %s", c.page, c.part, w.Code, body)
		}
		if len(p.backend.runs) == 0 || p.backend.runs[0][0] != c.command {
			t.Errorf("GET %s part %s ran %v, want %s", c.page, c.part, p.backend.runs, c.command)
		}
	}
	// Overview and monitor measure usage after they show.
	for _, page := range []string{"/", "/monitor"} {
		if body := p.do("GET", page, nil).Body.String(); !strings.Contains(body, `hx-trigger="load`) {
			t.Errorf("GET %s does not load its usage after showing", page)
		}
	}
}

func TestChangesNeedCSRFAndSameOrigin(t *testing.T) {
	p := newTestPanel(t)
	form := url.Values{"pull": {"on"}}
	if w := p.do("POST", "/apps/api/action/deploy", form); w.Code != http.StatusForbidden {
		t.Fatalf("POST without a CSRF token: %d", w.Code)
	}
	form.Set("_csrf", p.csrf)
	if w := p.do("POST", "/apps/api/action/deploy", form, "Sec-Fetch-Site", "cross-site"); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST: %d", w.Code)
	}
	if w := p.do("POST", "/apps/api/action/deploy", form, "Origin", "https://evil.example"); w.Code != http.StatusForbidden {
		t.Fatalf("POST from another origin: %d", w.Code)
	}
	w := p.do("POST", "/apps/api/action/deploy", form, "Origin", "https://panel.example.com")
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/jobs/") {
		t.Fatalf("deploy: %d %q", w.Code, w.Header().Get("Location"))
	}
	job := waitJob(t, p, strings.TrimPrefix(w.Header().Get("Location"), "/jobs/"))
	if !job.OK || job.Commands[0][0] != "deploy" || job.User != "admin" {
		t.Fatalf("deploy job: %+v", job)
	}
	entries := p.audit.recent(10)
	if len(entries) == 0 || entries[0].Action != "Deploy api" {
		t.Fatalf("deploy not audited: %+v", entries)
	}
}

func waitJob(t *testing.T, p *testPanel, id string) Job {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		job, err := p.jobs.get(id)
		if err != nil {
			t.Fatal(err)
		}
		if !job.Running() {
			return job
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", id)
	return Job{}
}

func TestJobsRecordOutputTablesAndFailures(t *testing.T) {
	p := newTestPanel(t)
	ok, err := p.jobs.start(jobSpec{Title: "Two steps", Commands: [][]string{{"status", "api"}, {"stdin"}}, Stdin: []byte("secret\n")})
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, p, ok.ID)
	data, _ := p.jobs.readLog(job.ID, 0, 1<<20)
	blocks, _ := parseLog(data, true)
	html := string(renderBlocks(blocks))
	if !job.OK || !strings.Contains(html, `<p class="log-step">abr status api</p>`) || !strings.Contains(html, `data-label="State"`) || !strings.Contains(html, "read 7 bytes") {
		t.Fatalf("job %+v rendered:\n%s", job, html)
	}
	if strings.Contains(string(data), "secret") {
		t.Fatal("standard input reached the log")
	}
	failed, err := p.jobs.start(jobSpec{Title: "Fails", Commands: [][]string{{"fail"}, {"status"}}})
	if err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, p, failed.ID)
	data, _ = p.jobs.readLog(job.ID, 0, 1<<20)
	if job.OK || job.Error != "it failed" || job.Status() != "failed" || strings.Contains(string(data), "hello from status") {
		t.Fatalf("failed job %+v log:\n%s", job, data)
	}
}

func TestParseLogKeepsPartialLines(t *testing.T) {
	data := []byte("one\ntwo\x1b[32m!\x1b[0m\n" + stepMark + "abr deploy api\nprogress 10%\rprogress 100%\npart")
	blocks, consumed := parseLog(data, false)
	if consumed != len(data)-len("part") {
		t.Fatalf("consumed %d of %d", consumed, len(data))
	}
	if len(blocks) != 3 || blocks[0].Text != "one\ntwo!\n" || blocks[1].Step != "abr deploy api" || blocks[2].Text != "progress 100%\n" {
		t.Fatalf("blocks: %#v", blocks)
	}
	if blocks, _ = parseLog(data, true); blocks[len(blocks)-1].Text != "progress 100%\npart" {
		t.Fatalf("final read lost the partial line: %#v", blocks)
	}
}

func TestWebhookChecksSignatureAndBranch(t *testing.T) {
	p := newTestPanel(t)
	secret := "s3cret"
	if err := p.settings.update(func(st *Settings) error {
		st.Auto["api"] = AutoDeploy{Webhook: true, Secret: secret}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	post := func(app, event, body, signature string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/hooks/github/"+app, strings.NewReader(body))
		r.Header.Set("X-GitHub-Event", event)
		r.Header.Set("X-Hub-Signature-256", signature)
		w := httptest.NewRecorder()
		p.handler.ServeHTTP(w, r)
		return w
	}
	sign := func(body string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(body))
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	push := `{"ref":"refs/heads/main","after":"2222222222222222222222222222222222222222"}`
	if w := post("api", "push", push, "sha256=00"); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature: %d", w.Code)
	}
	if w := post("portal", "push", push, sign(push)); w.Code != http.StatusUnauthorized {
		t.Fatalf("app without webhooks: %d", w.Code)
	}
	if w := post("api", "ping", "{}", sign("{}")); w.Code != 200 {
		t.Fatalf("ping: %d", w.Code)
	}
	other := `{"ref":"refs/heads/dev","after":"3333333333333333333333333333333333333333"}`
	if w := post("api", "push", other, sign(other)); w.Code != 200 || !strings.Contains(w.Body.String(), "ignored") {
		t.Fatalf("push to another branch: %d %s", w.Code, w.Body.String())
	}
	if w := post("api", "push", push, sign(push)); w.Code != http.StatusAccepted {
		t.Fatalf("push: %d %s", w.Code, w.Body.String())
	}
	if got := p.settings.get().Auto["api"].Seen; got != "2222222222222222222222222222222222222222" {
		t.Fatalf("seen commit %q", got)
	}
	jobs := p.jobs.list(5)
	if len(jobs) != 1 || jobs[0].Source != "webhook" || jobs[0].Commands[0][1] != "api" {
		t.Fatalf("jobs: %+v", jobs)
	}
	waitJob(t, p, jobs[0].ID)
}

func TestPollingDeploysEachNewCommitOnce(t *testing.T) {
	p := newTestPanel(t)
	_ = p.settings.update(func(st *Settings) error {
		st.Auto["api"] = AutoDeploy{Poll: true, Interval: 5}
		return nil
	})
	p.checkRemote("api")
	if len(p.jobs.list(5)) != 0 || p.settings.get().Auto["api"].Seen == "" {
		t.Fatal("the first check deployed instead of learning the commit")
	}
	_ = p.settings.update(func(st *Settings) error {
		a := st.Auto["api"]
		a.Seen = "0000000000000000000000000000000000000000"
		st.Auto["api"] = a
		return nil
	})
	p.checkRemote("api")
	jobs := p.jobs.list(5)
	if len(jobs) != 1 || jobs[0].Source != "poll" {
		t.Fatalf("a new commit did not deploy: %+v", jobs)
	}
	waitJob(t, p, jobs[0].ID)
	p.checkRemote("api")
	if len(p.jobs.list(5)) != 1 {
		t.Fatal("the same commit deployed twice")
	}
}

func TestSettingsValidation(t *testing.T) {
	for _, proxy := range []string{"", "socks5h://127.0.0.1:1080", "socks5://127.0.0.1:1080", "http://127.0.0.1:8080"} {
		if err := validateProxy(proxy); err != nil {
			t.Errorf("proxy %q: %v", proxy, err)
		}
	}
	for _, proxy := range []string{"127.0.0.1:1080", "ftp://x:1", "http://x:1/path"} {
		if validateProxy(proxy) == nil {
			t.Errorf("proxy %q accepted", proxy)
		}
	}
	if validateChatID("123456789") != nil || validateChatID("-1001234567890") != nil || validateChatID("@mychannel") != nil || validateChatID("me") == nil {
		t.Error("chat IDs are not checked")
	}
	if validateBotToken("123456789:AAEabcdefghijklmnopqrstuvwxyz_-") != nil || validateBotToken("abc:def") == nil {
		t.Error("bot tokens are not checked")
	}
}

func TestTelegramUsesProxyAndHidesToken(t *testing.T) {
	token := "123456789:AAEabcdefghijklmnopqrstuvwxyz"
	var proxied bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A forward proxy receives the absolute URL.
		proxied = r.URL.Host == "telegram.invalid" && r.URL.Path == "/bot"+token+"/sendMessage"
		if err := r.ParseForm(); err != nil || r.PostForm.Get("chat_id") != "42" {
			w.WriteHeader(http.StatusBadRequest)
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"ok":false,"description":"bad token %s"}`, token)
	}))
	defer proxy.Close()
	saved := telegramAPI
	telegramAPI = "http://telegram.invalid"
	defer func() { telegramAPI = saved }()
	err := sendTelegram(context.Background(), Telegram{Token: token, ChatID: "42", Proxy: proxy.URL}, "hi")
	if err == nil || !proxied {
		t.Fatalf("error %v, proxied %v", err, proxied)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("the error shows the token: %v", err)
	}
	err = sendTelegram(context.Background(), Telegram{Token: token, ChatID: "42", Proxy: "http://127.0.0.1:1"}, "hi")
	if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "proxy") {
		t.Fatalf("unreachable proxy: %v", err)
	}
}

func TestDownsampleAveragesBuckets(t *testing.T) {
	since := time.Unix(0, 0)
	var points [][2]float64
	for i := range 100 {
		points = append(points, [2]float64{float64(i * 6), float64(i % 2 * 10)})
	}
	got := downsample(points, since, since.Add(600*time.Second), 10)
	if len(got) != 10 {
		t.Fatalf("%d points", len(got))
	}
	for _, p := range got {
		if p[1] != 5 {
			t.Fatalf("bucket average %v", p)
		}
	}
}

func TestComposerProxyIsSavedByCommandAndShown(t *testing.T) {
	p := newTestPanel(t)
	for proxy, want := range map[string]string{"socks5h://127.0.0.1:1080": "socks5h://127.0.0.1:1080", "": "off"} {
		w := p.do("POST", "/server/action/composer-proxy", url.Values{"_csrf": {p.csrf}, "proxy": {proxy}})
		if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/jobs/") {
			t.Fatalf("save %q: %d %q", proxy, w.Code, w.Header().Get("Location"))
		}
		job := waitJob(t, p, strings.TrimPrefix(w.Header().Get("Location"), "/jobs/"))
		if !slices.Equal(job.Commands[0], []string{"composer", "proxy", want}) {
			t.Fatalf("save %q ran %v", proxy, job.Commands)
		}
	}
	for _, proxy := range []string{"127.0.0.1:1080", "socks5h://user:secret@127.0.0.1:1080"} {
		w := p.do("POST", "/server/action/composer-proxy", url.Values{"_csrf": {p.csrf}, "proxy": {proxy}})
		if strings.HasPrefix(w.Header().Get("Location"), "/jobs/") {
			t.Fatalf("proxy %q accepted", proxy)
		}
	}
	if p.settings.get().Telegram.Proxy != "" {
		t.Fatal("the Composer proxy changed Telegram's")
	}
	if err := os.WriteFile(filepath.Join(p.state, "composer-proxy"), []byte("socks5h://127.0.0.1:1080\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := p.do("GET", "/server/credentials", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `value="socks5h://127.0.0.1:1080"`) {
		t.Fatalf("saved proxy not shown: %d", w.Code)
	}
}

func TestServerUpdateSilencesItsServiceFailuresAndErrors(t *testing.T) {
	// Alerts stay queued: holding the flush lock keeps them from being sent.
	flushing.Lock()
	defer flushing.Unlock()
	for _, updating := range []bool{true, false} {
		t.Run(fmt.Sprint("updating=", updating), func(t *testing.T) {
			p := newTestPanel(t)
			if err := p.settings.update(func(s *Settings) error {
				s.Telegram = Telegram{Token: "123456789:AAEabcdefghijklmnopqrstuvwxyz", ChatID: "42"}
				s.Alerts = Alerts{ServiceFailed: true, NewErrors: true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			if updating {
				// The fake backend's error group was first logged an hour ago.
				data, _ := json.Marshal(manager.ServerUpdate{Started: now.Add(-2 * time.Hour), Finished: now.Add(-5 * time.Minute)})
				if err := os.WriteFile(manager.Manager{StateDir: p.state}.ServerUpdatePath(), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			state := watchState{Started: now.Add(-3 * time.Hour).Unix()}
			state.init()
			c, err := config.Load(p.o.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range c.Apps {
				state.ErrorsChecked[a.Name] = now.Add(-2 * time.Hour).Unix()
			}
			p.watchOnce(&state, true)
			pending, _, _ := p.notify.status()
			if updating && (pending != 0 || state.Failed["portal"] || len(state.Errors) == 0) {
				t.Fatalf("alerts during a server update: %d pending, failed %v, errors %v", pending, state.Failed, state.Errors)
			}
			if !updating && (pending == 0 || !state.Failed["portal"]) {
				t.Fatalf("no alerts without a server update: %d pending, failed %v", pending, state.Failed)
			}
		})
	}
}

// Sign-ins and the alert check share a map; without a lock the panel crashes.
func TestSignInsDuringAlertChecks(t *testing.T) {
	p := newTestPanel(t)
	if err := p.settings.update(func(s *Settings) error { s.Alerts.Login = true; return nil }); err != nil {
		t.Fatal(err)
	}
	var state watchState
	state.init()
	p.watchState = state
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 2000 {
			p.loginAlert(fmt.Sprintf("10.0.%d.%d", i/250, i%250), "test")
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
			p.watchOnce(&state, false)
		}
	}
	if len(state.Logins) != 2000 {
		t.Fatalf("recorded %d sign-ins, want 2000", len(state.Logins))
	}
}
