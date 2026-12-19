package host

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"abr/internal/config"
	"abr/internal/services"
)

// twoServingApps adds a second enabled app to servingFixture's.
func twoServingApps(t *testing.T) (Host, *fakeRunner, *bytes.Buffer, config.App, config.App) {
	t.Helper()
	h, r, out, a, _ := servingFixture(t)
	b := a
	b.Name, b.User, b.Directory, b.Domain = "zeta", "abr-zeta", filepath.Join(h.AppsDir, "zeta"), "zeta.localhost"
	if err := os.CopyFS(b.Directory, os.DirFS(a.Directory)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.path("/var/lib/abr-users/"+b.User), 0700); err != nil {
		t.Fatal(err)
	}
	registry, err := h.Register(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", h.path(services.PoolSocket(b)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := h.enable(b, registry); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	out.Reset()
	return h, r, out, a, b
}

func building(c Command) bool {
	return c.Name == "runuser" && strings.Contains(strings.Join(c.Args, " "), "npm run build")
}

func TestAppsBuildTogetherAndGoLiveInTurn(t *testing.T) {
	h, r, out, a, b := twoServingApps(t)
	if h.buildSlots() < 2 {
		t.Skip("needs two CPUs")
	}
	both := make(chan struct{})
	var builds, live atomic.Int32
	r.fail = func(c Command) error {
		if building(c) {
			if !strings.Contains(strings.Join(c.Args, " "), "/usr/bin/nice -n 10") {
				t.Error("build runs at normal priority")
			}
			if builds.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(20 * time.Second):
				t.Error("apps did not build at the same time")
			}
		}
		if c.Name == "caddy" {
			if live.Add(1) != 1 {
				t.Error("two apps changed the web server at once")
			}
			time.Sleep(5 * time.Millisecond)
			live.Add(-1)
		}
		return nil
	}
	if err := h.Deploy(nil, DeployOptions{All: true, NoPull: true}); err != nil {
		t.Fatal(err)
	}
	for _, app := range []config.App{a, b} {
		if id, err := h.liveRelease(app); err != nil || id == "" {
			t.Fatalf("%s has no serving release: %v", app.Name, err)
		}
	}
	for _, line := range []string{"app  │ Deploying app\n", "zeta │ Deploying zeta\n", "Deployment summary"} {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("%q missing:\n%s", line, out)
		}
	}
}

// waiting reports on its channel once a command says it waits.
type waiting chan string

func (w waiting) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "Waiting for") {
		select {
		case w <- string(p):
		default:
		}
	}
	return len(p), nil
}

func TestOtherCommandsDuringADeployment(t *testing.T) {
	h, r, _, a, b := twoServingApps(t)
	h.Output = io.Discard
	started, proceed := make(chan struct{}), make(chan struct{})
	var builds atomic.Int32
	r.fail = func(c Command) error {
		if building(c) && builds.Add(1) == 1 {
			close(started)
			<-proceed
		}
		return nil
	}
	first := make(chan error, 1)
	began := time.Now()
	go func() { first <- h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}) }()
	select {
	case <-started:
	case err := <-first:
		t.Fatalf("deployment ended before its build: %v", err)
	}
	// Another app can be changed; the deploying one cannot.
	if err := h.Restart(b.Name, ""); err != nil {
		t.Errorf("another app's build blocked a restart: %v", err)
	}
	short := h
	short.lockWait = 50 * time.Millisecond
	if err := short.Restart(a.Name, ""); err == nil || !strings.Contains(err.Error(), "waiting for deploy of app") {
		t.Errorf("restarted an app during its deployment: %v", err)
	}
	if live, others, err := h.ReleaseChoices(a.Name); err != nil || live != "" || len(others) != 0 {
		t.Errorf("unfinished release offered: %q %v %v", live, others, err)
	}
	// A second deployment and a server update wait instead of failing.
	wait := func(h Host, run func(Host) error) chan error {
		notes := make(waiting, 1)
		h.Output = notes
		done := make(chan error, 1)
		go func() { done <- run(h) }()
		select {
		case note := <-notes:
			if !strings.Contains(note, "deploy of app") {
				t.Errorf("waits for something else: %s", note)
			}
		case err := <-done:
			t.Errorf("did not wait for the deployment: %v", err)
			done <- err
		case <-time.After(10 * time.Second):
			t.Error("says nothing while waiting")
		}
		return done
	}
	second := wait(h, func(h Host) error { return h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}) })
	update := wait(h, func(h Host) error {
		return h.lockedServer(func() error {
			if live, err := h.liveRelease(a); err != nil || live == "" {
				t.Errorf("server changed during a build: %q %v", live, err)
			}
			return nil
		})
	})
	// Release IDs have one-second resolution.
	time.Sleep(time.Until(began.Add(1100 * time.Millisecond)))
	close(proceed)
	for name, done := range map[string]chan error{"first deployment": first, "second deployment": second, "server update": update} {
		if err := <-done; err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if ids, err := h.releases(a); err != nil || len(ids) != 2 {
		t.Errorf("expected both releases: %v %v", ids, err)
	}
}

func TestLocksRefuseUnknownApps(t *testing.T) {
	h, _, _, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.Restart("../../escape", ""); err == nil || !strings.Contains(err.Error(), "unknown application") {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(h.Manager.StateDir, "locks/*escape*")); len(files) != 0 {
		t.Fatal("lock created for an unknown app", files)
	}
}

func TestSmallServersBuildOneAppAtATime(t *testing.T) {
	h, _, _, _ := fixture(t)
	if err := h.write("/proc/meminfo", []byte("MemTotal:        2000000 kB\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if slots := h.buildSlots(); slots != 1 {
		t.Fatalf("%d builds at once with 2 GB of memory", slots)
	}
}

func TestHealthCheckLooksAgainBeforeRollingBack(t *testing.T) {
	h, _, _, a, _ := servingFixture(t)
	requests := 0
	h.healthGet = func(config.App, string, bool) (int, error) {
		requests++
		if requests == 2 { // The first check after the switch.
			return http.StatusBadGateway, nil
		}
		return http.StatusOK, nil
	}
	if err := h.Deploy([]string{a.Name}, DeployOptions{NoPull: true}); err != nil {
		t.Fatal(err)
	}
	if live, _ := h.liveRelease(a); live == "" || requests != 3 {
		t.Fatalf("serving %q after %d checks", live, requests)
	}
}
