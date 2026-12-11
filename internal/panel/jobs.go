package panel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"abr/internal/table"
)

// A job is one abr command started from the panel. It runs as a child
// process in its own session, writes its output to a log and its result to
// a file, so it finishes and records its result even when the panel
// restarts or the browser disconnects.
type Job struct {
	ID    string
	Title string
	// Commands are abr commands run in order until one fails. Secrets go to
	// the first command's standard input, never into arguments.
	Commands [][]string
	// Cleanup lists private files, such as an uploaded SQL file, removed
	// when the job ends.
	Cleanup []string `json:",omitempty"`
	// App is the app the job acts on, for the app's job list.
	App string `json:",omitempty"`
	// Source is panel, webhook or poll.
	Source    string
	User, IP  string `json:",omitempty"`
	Started   time.Time
	PID       int    `json:",omitempty"`
	Next      string `json:",omitempty"` // Page to continue with after success.
	NextLabel string `json:",omitempty"`

	// Set from the result file.
	Finished time.Time `json:"-"`
	OK       bool      `json:"-"`
	Error    string    `json:"-"`
	// Interrupted is set when the process ended without recording a result.
	Interrupted bool `json:"-"`
}

type jobResult struct {
	Finished time.Time
	OK       bool
	Error    string `json:",omitempty"`
}

// Running reports whether the job has not finished yet.
func (j Job) Running() bool { return j.Finished.IsZero() && !j.Interrupted }

// Status is running, succeeded, failed or interrupted.
func (j Job) Status() string {
	switch {
	case j.Interrupted:
		return "interrupted"
	case j.Running():
		return "running"
	case j.OK:
		return "succeeded"
	}
	return "failed"
}

func (j Job) Duration(now time.Time) time.Duration {
	if j.Finished.IsZero() {
		return now.Sub(j.Started)
	}
	return j.Finished.Sub(j.Started)
}

// Args is the first command's arguments.
func (j Job) Args() []string {
	if len(j.Commands) == 0 {
		return nil
	}
	return j.Commands[0]
}

// Command is the job as it would be typed in a terminal.
func (j Job) Command() string {
	var lines []string
	for _, c := range j.Commands {
		lines = append(lines, "abr "+strings.Join(c, " "))
	}
	return strings.Join(lines, " && ")
}

type jobSpec struct {
	Title, App, Source, User, IP string
	Commands                     [][]string
	Cleanup                      []string
	Next, NextLabel              string
	// Stdin is passed to the command, never stored: passwords and tokens.
	Stdin []byte
}

const keepJobs = 300

type jobs struct {
	mu         sync.Mutex
	dir        string
	executable string
	baseArgs   []string
	now        func() time.Time
	// finished is called once a job started by this process ends.
	finished func(Job)
}

func (j *jobs) metaPath(id string) string   { return filepath.Join(j.dir, id+".json") }
func (j *jobs) resultPath(id string) string { return filepath.Join(j.dir, id+".result.json") }
func (j *jobs) logPath(id string) string    { return filepath.Join(j.dir, id+".log") }

func validJobID(id string) bool {
	if len(id) < 10 || len(id) > 40 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// start runs an abr command as a job; a running job with the same command
// is returned instead of starting it twice.
func (j *jobs) start(spec jobSpec) (Job, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(spec.Stdin) == 0 {
		for _, other := range j.listLocked(50) {
			if other.Running() && slices.EqualFunc(other.Commands, spec.Commands, slices.Equal[[]string]) {
				return other, nil
			}
		}
	}
	if err := ensureDir(j.dir); err != nil {
		return Job{}, err
	}
	job := Job{
		ID: j.now().UTC().Format("20060102T150405") + "-" + token(6), Title: spec.Title, Commands: spec.Commands, Cleanup: spec.Cleanup,
		App: spec.App, Source: spec.Source, User: spec.User, IP: spec.IP, Started: j.now(),
		Next: spec.Next, NextLabel: spec.NextLabel,
	}
	if job.Source == "" {
		job.Source = "panel"
	}
	if err := writeJSON(j.metaPath(job.ID), job); err != nil {
		return Job{}, err
	}
	log, err := os.OpenFile(j.logPath(job.ID), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return Job{}, err
	}
	defer log.Close()
	cmd := exec.Command(j.executable, append(append([]string(nil), j.baseArgs...), "panel", "job", job.ID)...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Dir = "/"
	// Its own session: the panel's restarts and signals do not reach it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	if err := cmd.Start(); err != nil {
		_ = writeJSON(j.resultPath(job.ID), jobResult{Finished: j.now(), Error: err.Error()})
		return Job{}, err
	}
	job.PID = cmd.Process.Pid
	if err := writeJSON(j.metaPath(job.ID), job); err != nil {
		return Job{}, err
	}
	go func() {
		_ = cmd.Wait()
		if j.finished != nil {
			if done, err := j.get(job.ID); err == nil {
				j.finished(done)
			}
		}
	}()
	j.pruneLocked()
	return job, nil
}

func (j *jobs) get(id string) (Job, error) {
	if !validJobID(id) {
		return Job{}, os.ErrNotExist
	}
	var job Job
	if err := readJSON(j.metaPath(id), &job); err != nil {
		return Job{}, err
	}
	var result jobResult
	err := readJSON(j.resultPath(id), &result)
	switch {
	case err == nil:
		job.Finished, job.OK, job.Error = result.Finished, result.OK, result.Error
	case errors.Is(err, os.ErrNotExist):
		if job.PID == 0 || !alive(job.PID) {
			// Give a job that just started a moment to record its PID.
			if job.PID != 0 || j.now().Sub(job.Started) > time.Minute {
				// Another look: the result may have been written meanwhile.
				if readJSON(j.resultPath(id), &result) == nil {
					job.Finished, job.OK, job.Error = result.Finished, result.OK, result.Error
				} else {
					job.Interrupted = true
				}
			}
		}
	default:
		return Job{}, err
	}
	return job, nil
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (j *jobs) list(limit int) []Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.listLocked(limit)
}

func (j *jobs) listLocked(limit int) []Job {
	ids := j.ids()
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	var result []Job
	for _, id := range ids {
		if job, err := j.get(id); err == nil {
			result = append(result, job)
		}
	}
	return result
}

// ids lists job IDs, newest first.
func (j *jobs) ids() []string {
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return nil
	}
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".json") && !strings.HasSuffix(name, ".result.json") {
			if id := strings.TrimSuffix(name, ".json"); validJobID(id) {
				ids = append(ids, id)
			}
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	return ids
}

// running lists unfinished jobs, newest first.
func (j *jobs) running() []Job {
	var result []Job
	for _, job := range j.list(100) {
		if job.Running() {
			result = append(result, job)
		}
	}
	return result
}

func (j *jobs) pruneLocked() {
	ids := j.ids()
	for _, id := range ids[min(len(ids), keepJobs):] {
		if job, err := j.get(id); err == nil && job.Running() {
			continue
		}
		for _, path := range []string{j.metaPath(id), j.resultPath(id), j.logPath(id)} {
			_ = os.Remove(path)
		}
	}
}

// readLog returns the job's output from offset, at most limit bytes.
func (j *jobs) readLog(id string, offset int64, limit int) ([]byte, error) {
	if !validJobID(id) {
		return nil, os.ErrNotExist
	}
	f, err := os.Open(j.logPath(id))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, int64(limit)))
}

// tableMark starts a line that holds a table as JSON in a job's log, and
// stepMark one that names the next command.
const (
	tableMark = "\x1eTABLE "
	stepMark  = "\x1fSTEP "
)

// jobOutput writes a job's text and keeps tables structured for the panel.
type jobOutput struct {
	w       io.Writer
	mu      sync.Mutex
	newline bool
}

func (o *jobOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(p) > 0 {
		o.newline = p[len(p)-1] == '\n'
	}
	return o.w.Write(p)
}

func (o *jobOutput) WriteTable(t table.Table) error {
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	prefix := tableMark
	if !o.newline {
		prefix = "\n" + prefix
	}
	_, err = o.w.Write(append([]byte(prefix), append(data, '\n')...))
	o.newline = true
	return err
}

// RunJob runs a job inside its child process: abr panel job ID. The job's
// output goes to standard output, which the panel opened as the job's log.
func RunJob(stateDir, id string, run func(args []string, out io.Writer) error) error {
	dir := filepath.Join(Dir(stateDir), "jobs")
	j := &jobs{dir: dir, now: time.Now}
	if !validJobID(id) {
		return fmt.Errorf("invalid job ID")
	}
	var job Job
	if err := readJSON(j.metaPath(id), &job); err != nil {
		return err
	}
	if _, err := os.Stat(j.resultPath(id)); err == nil {
		return fmt.Errorf("job %s already ran", id)
	}
	out := &jobOutput{w: os.Stdout, newline: true}
	var err error
	for i, command := range job.Commands {
		if len(job.Commands) > 1 {
			if i > 0 {
				fmt.Fprintln(out)
			}
			fmt.Fprintf(out, "%s%s\n", stepMark, strings.Join(append([]string{"abr"}, command...), " "))
		}
		err = func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("abr stopped unexpectedly: %v", r)
				}
			}()
			return run(command, out)
		}()
		if err != nil {
			break
		}
	}
	for _, path := range job.Cleanup {
		if strings.HasPrefix(path, filepath.Join(Dir(stateDir), "uploads")+string(filepath.Separator)) {
			_ = os.Remove(path)
		}
	}
	result := jobResult{Finished: time.Now(), OK: err == nil}
	if err != nil {
		result.Error = err.Error()
		fmt.Fprintf(out, "\nabr: %v\n", err)
	}
	if werr := writeJSON(j.resultPath(id), result); werr != nil {
		return errors.Join(err, werr)
	}
	return err
}
