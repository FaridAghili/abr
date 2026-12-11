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
	"strings"
	"sync"
	"time"

	"abr/internal/config"
)

// autoDeploy starts deployments for push-to-deploy and remembers which apps
// should deploy again once their running deployment ends.
type autoDeploy struct {
	mu      sync.Mutex
	pending map[string]string // App to the source of a push during its deployment.
	// branches caches each app's upstream branch for webhooks.
	branches map[string]string
}

// trigger deploys an app, or queues one more deployment if one runs.
func (s *Server) trigger(name, source, detail string) {
	for _, job := range s.jobs.running() {
		if job.App == name && len(job.Args()) > 0 && job.Args()[0] == "deploy" {
			s.auto.mu.Lock()
			s.auto.pending[name] = source
			s.auto.mu.Unlock()
			return
		}
	}
	job, err := s.jobs.start(jobSpec{Title: "Deploy " + name, App: name, Source: source, Commands: [][]string{{"deploy", name}}})
	s.audit.add(Entry{Time: s.now(), User: source, Action: "auto-deploy", Target: name, Detail: detail + " · job " + job.ID, OK: err == nil})
	if err != nil {
		s.logf("push-to-deploy %s: %v", name, err)
	}
	_ = s.settings.update(func(st *Settings) error {
		a := st.Auto[name]
		a.LastTrigger = s.now().Unix()
		st.Auto[name] = a
		return nil
	})
}

// jobFinished runs a push that arrived while the app was deploying.
func (s *Server) jobFinished(job Job) {
	if job.App == "" || len(job.Args()) == 0 || job.Args()[0] != "deploy" {
		return
	}
	s.auto.mu.Lock()
	source, ok := s.auto.pending[job.App]
	delete(s.auto.pending, job.App)
	s.auto.mu.Unlock()
	if ok {
		s.trigger(job.App, source, "a push arrived during the previous deployment")
	}
}

// webhook accepts GitHub push events at /hooks/github/APP. It answers
// without revealing whether an app exists or has webhooks on.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("app")
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		http.Error(w, "cannot read request", http.StatusBadRequest)
		return
	}
	auto := s.settings.get().Auto[name]
	if !auto.Webhook || auto.Secret == "" || !validSignature(auto.Secret, body, r.Header.Get("X-Hub-Signature-256")) {
		s.logf("webhook for %q refused: signature does not match (from %s)", truncate(name, 64), clientIP(r))
		http.Error(w, "signature does not match", http.StatusUnauthorized)
		return
	}
	switch event := r.Header.Get("X-GitHub-Event"); event {
	case "ping":
		fmt.Fprintln(w, "pong")
		return
	case "push":
	default:
		fmt.Fprintf(w, "ignored %s event\n", truncate(event, 40))
		return
	}
	var push struct {
		Ref     string `json:"ref"`
		After   string `json:"after"`
		Deleted bool   `json:"deleted"`
	}
	if err := json.Unmarshal(body, &push); err != nil {
		http.Error(w, "invalid push payload", http.StatusBadRequest)
		return
	}
	branch, err := s.branch(name)
	if err != nil {
		http.Error(w, "cannot read the app's branch", http.StatusServiceUnavailable)
		return
	}
	if push.Deleted || push.Ref != "refs/heads/"+branch {
		fmt.Fprintf(w, "ignored: %s is not %s\n", truncate(push.Ref, 100), branch)
		return
	}
	_ = s.settings.update(func(st *Settings) error {
		a := st.Auto[name]
		a.Seen = push.After
		st.Auto[name] = a
		return nil
	})
	s.trigger(name, "webhook", "push "+shortCommit(push.After)+" to "+branch)
	w.WriteHeader(http.StatusAccepted)
	fmt.Fprintln(w, "deploying")
}

func validSignature(secret string, body []byte, header string) bool {
	sig, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// branch returns the app's upstream branch, cached for an hour.
func (s *Server) branch(name string) (string, error) {
	s.auto.mu.Lock()
	b, ok := s.auto.branches[name]
	s.auto.mu.Unlock()
	if ok {
		return b, nil
	}
	remote, err := s.o.Backend.Remote(name)
	if err != nil {
		return "", err
	}
	s.auto.mu.Lock()
	s.auto.branches[name] = remote.Branch
	s.auto.mu.Unlock()
	time.AfterFunc(time.Hour, func() {
		s.auto.mu.Lock()
		delete(s.auto.branches, name)
		s.auto.mu.Unlock()
	})
	return remote.Branch, nil
}

// poll checks apps with polling on when their interval is due.
func (s *Server) poll(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		c, err := config.Load(s.o.ConfigPath)
		if err != nil {
			continue
		}
		settings := s.settings.get()
		for _, a := range c.Apps {
			auto := settings.Auto[a.Name]
			interval := time.Duration(max(auto.Interval, 1)) * time.Minute
			if !auto.Poll || s.now().Sub(time.Unix(auto.LastCheck, 0)) < interval {
				continue
			}
			s.checkRemote(a.Name)
		}
	}
}

// checkRemote deploys an app when its branch has a commit not seen before.
func (s *Server) checkRemote(name string) {
	remote, err := s.o.Backend.Remote(name)
	var deploy bool
	_ = s.settings.update(func(st *Settings) error {
		a := st.Auto[name]
		a.LastCheck = s.now().Unix()
		a.LastError = ""
		if err != nil {
			a.LastError = firstLine(err.Error())
		} else if remote.Remote != a.Seen {
			// The first check only learns the commit; later ones deploy new ones.
			deploy = a.Seen != "" && remote.Remote != remote.Deployed
			a.Seen = remote.Remote
		}
		st.Auto[name] = a
		return nil
	})
	if deploy {
		s.trigger(name, "poll", "new commit "+shortCommit(remote.Remote)+" on "+remote.Branch)
	}
}
