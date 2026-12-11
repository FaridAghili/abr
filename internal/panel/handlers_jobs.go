package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"abr/internal/config"
)

func (s *Server) jobList(w http.ResponseWriter, r *http.Request) {
	jobs := s.jobs.list(200)
	if app := r.URL.Query().Get("app"); app != "" {
		jobs = slices.DeleteFunc(jobs, func(j Job) bool { return j.App != app })
	}
	s.render(w, r, "jobs", view{Title: "Jobs", Section: "jobs", Data: jobs})
}

type jobData struct {
	Job    Job
	Output []Block
	Offset int64
}

func (s *Server) jobPage(w http.ResponseWriter, r *http.Request) {
	job, err := s.jobs.get(r.PathValue("id"))
	if err != nil {
		s.notFound(w, r)
		return
	}
	data, _ := s.jobs.readLog(job.ID, 0, 4<<20)
	blocks, consumed := parseLog(data, !job.Running())
	s.render(w, r, "job", view{Title: job.Title, Section: "jobs", Data: jobData{Job: job, Output: blocks, Offset: int64(consumed)}})
}

// jobStream sends a running job's new output as server-sent events. Each
// event's ID is the log offset, so a reconnecting browser resumes there.
func (s *Server) jobStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, err := s.jobs.get(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	offset, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	if offset == 0 {
		offset, _ = strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	idle := 0
	for {
		job, err = s.jobs.get(id)
		if err != nil {
			return
		}
		final := !job.Running()
		data, err := s.jobs.readLog(id, offset, 256<<10)
		if err != nil {
			return
		}
		blocks, consumed := parseLog(data, final && len(data) < 256<<10)
		if consumed > 0 {
			offset += int64(consumed)
			html := strings.ReplaceAll(string(renderBlocks(blocks)), "\n", "&#10;")
			fmt.Fprintf(w, "id: %d\nevent: output\ndata: %s\n\n", offset, html)
			flusher.Flush()
			idle = 0
			continue
		}
		if final {
			result, _ := json.Marshal(map[string]any{"status": job.Status(), "error": job.Error, "next": job.Next, "nextLabel": job.NextLabel, "duration": duration(job.Duration(s.now()))})
			fmt.Fprintf(w, "event: done\ndata: %s\n\n", result)
			flusher.Flush()
			return
		}
		idle++
		if idle%60 == 0 {
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
}

type groupsData struct {
	Groups []config.Group
	Apps   []string
}

func (s *Server) groupList(w http.ResponseWriter, r *http.Request) {
	c, err := s.loadConfig()
	if err != nil {
		s.failPage(w, r, err)
		return
	}
	s.render(w, r, "groups", view{Title: "Groups", Section: "groups", Data: groupsData{Groups: c.Groups, Apps: appNames(c)}})
}

func (s *Server) groupCreate(w http.ResponseWriter, r *http.Request) {
	c, err := s.loadConfig()
	if err != nil {
		s.back(w, r, err.Error())
		return
	}
	name := value(r, "name")
	if !config.ValidName(name) {
		s.back(w, r, "Use a group name of lowercase letters, digits and hyphens that starts with a letter, such as shop")
		return
	}
	apps := selectedApps(r, c)
	if len(apps) == 0 {
		s.back(w, r, "Choose at least one app for the group")
		return
	}
	s.startJob(w, r, jobSpec{Title: "Create group " + name, Commands: [][]string{append([]string{"group", "create", name}, apps...)}, Next: "/groups/" + name, NextLabel: "Open group " + name})
}

type groupData struct {
	Group  config.Group
	Others []string
}

func (s *Server) group(w http.ResponseWriter, r *http.Request) (config.Group, config.Config, bool) {
	c, err := s.loadConfig()
	if err != nil {
		s.failPage(w, r, err)
		return config.Group{}, c, false
	}
	g, err := c.Group(r.PathValue("group"))
	if err != nil {
		s.notFound(w, r)
		return g, c, false
	}
	return g, c, true
}

func (s *Server) groupPage(w http.ResponseWriter, r *http.Request) {
	g, c, ok := s.group(w, r)
	if !ok {
		return
	}
	d := groupData{Group: g}
	for _, name := range appNames(c) {
		if !slices.Contains(g.Apps, name) {
			d.Others = append(d.Others, name)
		}
	}
	s.render(w, r, "group", view{Title: "Group " + g.Name, Section: "groups", Data: d})
}

func (s *Server) groupAction(w http.ResponseWriter, r *http.Request) {
	g, c, ok := s.group(w, r)
	if !ok {
		return
	}
	spec := jobSpec{Next: "/groups/" + g.Name, NextLabel: "Back to group " + g.Name}
	switch r.PathValue("action") {
	case "deploy":
		args := []string{"deploy", "--group=" + g.Name}
		spec.Title = "Deploy group " + g.Name
		if r.PostFormValue("pull") == "off" {
			args = append(args, "--no-pull")
		}
		spec.Commands = [][]string{args}
	case "restart":
		spec.Title, spec.Commands = "Restart group "+g.Name, [][]string{{"restart", "--group=" + g.Name}}
	case "status":
		spec.Title, spec.Commands = "Status of group "+g.Name, [][]string{{"status", "--group=" + g.Name}}
	case "apps":
		// The order of the submitted list is the deploy order.
		var apps []string
		known := map[string]bool{}
		for _, a := range c.Apps {
			known[a.Name] = true
		}
		for _, name := range r.PostForm["order"] {
			if known[name] && !slices.Contains(apps, name) {
				apps = append(apps, name)
			}
		}
		if len(apps) == 0 {
			s.back(w, r, "Keep at least one app, or delete the group")
			return
		}
		spec.Title, spec.Commands = "Save group "+g.Name, [][]string{append([]string{"group", "apps", g.Name}, apps...)}
	case "rename":
		name := value(r, "name")
		if !config.ValidName(name) {
			s.back(w, r, "Use a group name of lowercase letters, digits and hyphens that starts with a letter")
			return
		}
		spec.Title, spec.Commands = "Rename group "+g.Name, [][]string{{"group", "rename", g.Name, name}}
		spec.Next, spec.NextLabel = "/groups/"+name, "Open group "+name
	case "delete":
		spec.Title, spec.Commands = "Delete group "+g.Name, [][]string{{"group", "delete", g.Name}}
		spec.Next, spec.NextLabel = "/groups", "Back to groups"
	default:
		s.notFound(w, r)
		return
	}
	s.startJob(w, r, spec)
}
