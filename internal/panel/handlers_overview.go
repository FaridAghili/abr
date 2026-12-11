package panel

import (
	"net/http"
	"slices"
	"sort"
	"time"

	"abr/internal/config"
	"abr/internal/disk"
	"abr/internal/resources"
)

type overviewData struct {
	Apps        []appInfo
	Counts      map[string]int
	Total       int
	Deployments []Deployment
	Jobs        []Job
	Problems    []problem
	Groups      int
	Panel       string
	Live        liveData
}

type liveData struct {
	Host        resources.Host
	Filesystems []disk.Filesystem
	CPU, Memory []float64 // The last hour, for sparklines.
	Err         string
	// Pending draws placeholders that load the measurement after the page.
	Pending bool
}

type problem struct {
	Text, Link, Kind string
}

func (s *Server) appInfos(c config.Config) []appInfo {
	services, _ := s.o.Backend.Services()
	last := s.history.lastPoint()
	var apps []appInfo
	for _, a := range c.Apps {
		info := appInfo{App: a, Services: services[a.Name]}
		info.State = info.Services.State()
		if services == nil {
			info.State = "unknown"
		}
		if last != nil {
			if v, ok := last.Apps[a.Name]; ok {
				info.CPU, info.Memory = v[0], uint64(v[1])
			}
		}
		apps = append(apps, info)
	}
	return apps
}

func (s *Server) live() liveData {
	var d liveData
	report, err := s.liveUsage("")
	if err != nil {
		d.Err = err.Error()
	}
	d.Host = report.Host
	d.Filesystems, _ = s.o.Backend.Filesystems()
	for _, p := range s.history.load(s.now().Add(-time.Hour)) {
		d.CPU = append(d.CPU, p.CPU)
		d.Memory = append(d.Memory, p.Mem)
	}
	return d
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	c, err := s.loadConfig()
	if err != nil {
		s.failPage(w, r, err)
		return
	}
	d := overviewData{Apps: s.appInfos(c), Counts: map[string]int{}, Total: len(c.Apps), Groups: len(c.Groups), Panel: c.Panel.Domain, Live: liveData{Pending: true}}
	for _, a := range d.Apps {
		d.Counts[a.State]++
		switch a.State {
		case "failed":
			d.Problems = append(d.Problems, problem{Text: a.Name + " has failed services", Link: "/apps/" + a.Name, Kind: "bad"})
		case "degraded", "stopped":
			d.Problems = append(d.Problems, problem{Text: a.Name + " is " + a.State, Link: "/apps/" + a.Name, Kind: "warn"})
		}
		if deployments, err := s.o.Backend.Deployments(a.Name, 3); err == nil {
			d.Deployments = append(d.Deployments, deployments...)
		}
	}
	sort.Slice(d.Deployments, func(i, j int) bool { return d.Deployments[i].Started.After(d.Deployments[j].Started) })
	if len(d.Deployments) > 8 {
		d.Deployments = d.Deployments[:8]
	}
	filesystems, _ := s.o.Backend.Filesystems()
	for _, f := range filesystems {
		if f.UsedPercent >= float64(s.settings.get().Alerts.DiskPercent) {
			d.Problems = append(d.Problems, problem{Text: f.Path + " is " + pctText(f.UsedPercent) + " full", Link: "/server/disk", Kind: "warn"})
		}
	}
	if backups, err := s.o.Backend.Backups(); err == nil {
		for name, b := range backups {
			if b.LastError != "" && b.LastAttempt.After(b.LastSuccess) {
				d.Problems = append(d.Problems, problem{Text: "The last backup of " + name + " failed", Link: "/server/backups", Kind: "bad"})
			}
		}
	}
	slices.SortStableFunc(d.Problems, func(a, b problem) int {
		if a.Kind == b.Kind {
			return 0
		}
		if a.Kind == "bad" {
			return -1
		}
		return 1
	})
	d.Jobs = s.jobs.list(6)
	s.render(w, r, "overview", view{Title: "Overview", Section: "overview", Data: d})
}

func pctText(v float64) string { return trimFloat(v) + "%" }

func (s *Server) overviewLive(w http.ResponseWriter, r *http.Request) {
	s.fragment(w, r, "overview", "live", s.live())
}

type monitorData struct {
	Range  string
	Ranges []string
	Since  time.Time
	Until  time.Time
	Series []Series
	Live   resources.Report
	Err    string
	// Pending draws a placeholder that loads the apps' usage after the page.
	Pending bool
}

var ranges = map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}

func rangeOf(r *http.Request) (string, time.Duration) {
	name := r.URL.Query().Get("range")
	d, ok := ranges[name]
	if !ok {
		return "6h", 6 * time.Hour
	}
	return name, d
}

func (s *Server) monitor(w http.ResponseWriter, r *http.Request) {
	name, span := rangeOf(r)
	until := s.now()
	since := until.Add(-span)
	d := monitorData{Range: name, Ranges: []string{"1h", "6h", "24h", "7d"}, Since: since, Until: until, Series: s.history.serverSeries(since), Pending: true}
	s.render(w, r, "monitor", view{Title: "Monitor", Section: "monitor", Data: d})
}

func (s *Server) monitorLive(w http.ResponseWriter, r *http.Request) {
	report, err := s.liveUsage("")
	d := monitorData{Live: report}
	if err != nil {
		d.Err = err.Error()
	}
	s.fragment(w, r, "monitor", "live", d)
}

func (s *Server) more(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "more", view{Title: "More", Section: "more"})
}

func (h *history) lastPoint() *point {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.last != nil {
		return h.last
	}
	h.mu.Unlock()
	points := h.load(h.now().Add(-10 * time.Minute))
	h.mu.Lock()
	if len(points) > 0 {
		h.last = &points[len(points)-1]
	}
	return h.last
}
