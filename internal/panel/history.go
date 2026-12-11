package panel

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"abr/internal/resources"
)

// Usage history keeps one sample a minute for a week, one file a day.
const (
	historyDays     = 7
	historyInterval = time.Minute
)

// point is one minute of server and per-app usage.
type point struct {
	T int64 `json:"t"` // Unix seconds.
	// Server CPU and memory percent, memory bytes used, 1-minute load, and
	// the fullest filesystem's used percent.
	CPU  float64 `json:"c"`
	Mem  float64 `json:"m"`
	MemB uint64  `json:"mb"`
	Load float64 `json:"l"`
	Disk float64 `json:"d"`
	// Apps maps app name to CPU percent and memory bytes.
	Apps map[string][2]float64 `json:"a,omitempty"`
}

type history struct {
	mu   sync.Mutex
	dir  string
	now  func() time.Time
	last *point
}

func (h *history) file(day time.Time) string {
	return filepath.Join(h.dir, day.UTC().Format("2006-01-02")+".jsonl")
}

func (h *history) record(r resources.Report, disk float64) error {
	p := point{T: r.MeasuredAt.Unix(), CPU: round1(r.Host.CPUPercent), Mem: round1(r.Host.MemoryPercent), MemB: r.Host.MemoryUsed, Load: r.Host.Load[0], Disk: round1(disk), Apps: map[string][2]float64{}}
	if p.T <= 0 {
		p.T = h.now().Unix()
	}
	for _, a := range r.Apps {
		if a.Kind == "app" {
			p.Apps[a.Name] = [2]float64{round1(a.CPUPercent), float64(a.MemoryBytes)}
		}
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last = &p
	if err := ensureDir(h.dir); err != nil {
		return err
	}
	f, err := os.OpenFile(h.file(time.Unix(p.T, 0)), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	return errors.Join(err, f.Close())
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// prune deletes days older than the history keeps.
func (h *history) prune() {
	h.mu.Lock()
	defer h.mu.Unlock()
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return
	}
	oldest := h.now().UTC().AddDate(0, 0, -historyDays).Format("2006-01-02")
	for _, e := range entries {
		if day, ok := strings.CutSuffix(e.Name(), ".jsonl"); ok && day < oldest {
			_ = os.Remove(filepath.Join(h.dir, e.Name()))
		}
	}
}

// load returns samples since a time, oldest first.
func (h *history) load(since time.Time) []point {
	h.mu.Lock()
	defer h.mu.Unlock()
	var result []point
	for day := since.UTC().Truncate(24 * time.Hour); !day.After(h.now().UTC()); day = day.Add(24 * time.Hour) {
		f, err := os.Open(h.file(day))
		if err != nil {
			continue
		}
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 0, 64*1024), 4<<20)
		for s.Scan() {
			var p point
			if json.Unmarshal(s.Bytes(), &p) == nil && p.T >= since.Unix() {
				result = append(result, p)
			}
		}
		f.Close()
	}
	sort.Slice(result, func(i, j int) bool { return result[i].T < result[j].T })
	return result
}

// Series is one measure over time, downsampled for a chart.
type Series struct {
	Label, Unit string
	Points      [][2]float64 // Unix seconds and value.
	// Max fixes the chart's top, such as 100 for percentages; 0 fits the data.
	Max float64
}

func (s Series) Latest() float64 {
	if len(s.Points) == 0 {
		return 0
	}
	return s.Points[len(s.Points)-1][1]
}

func (s Series) Peak() float64 {
	peak := 0.0
	for _, p := range s.Points {
		peak = max(peak, p[1])
	}
	return peak
}

func (s Series) Average() float64 {
	if len(s.Points) == 0 {
		return 0
	}
	sum := 0.0
	for _, p := range s.Points {
		sum += p[1]
	}
	return sum / float64(len(s.Points))
}

// downsample averages samples into at most n buckets, keeping gaps: a
// bucket without samples is left out, so the chart breaks there.
func downsample(points [][2]float64, since, until time.Time, n int) [][2]float64 {
	if len(points) <= n {
		return points
	}
	span := float64(until.Unix()-since.Unix()) / float64(n)
	sums := make([]float64, n)
	counts := make([]int, n)
	for _, p := range points {
		i := int((p[0] - float64(since.Unix())) / span)
		if i >= 0 && i < n {
			sums[i] += p[1]
			counts[i]++
		}
	}
	var result [][2]float64
	for i := range n {
		if counts[i] > 0 {
			result = append(result, [2]float64{float64(since.Unix()) + span*(float64(i)+0.5), sums[i] / float64(counts[i])})
		}
	}
	return result
}

// serverSeries returns the server's measures since a time.
func (h *history) serverSeries(since time.Time) []Series {
	points := h.load(since)
	pick := func(label, unit string, top float64, value func(point) float64) Series {
		s := Series{Label: label, Unit: unit, Max: top}
		for _, p := range points {
			s.Points = append(s.Points, [2]float64{float64(p.T), value(p)})
		}
		s.Points = downsample(s.Points, since, h.now(), 240)
		return s
	}
	return []Series{
		pick("CPU", "%", 100, func(p point) float64 { return p.CPU }),
		pick("Memory", "%", 100, func(p point) float64 { return p.Mem }),
		pick("Load", "", 0, func(p point) float64 { return p.Load }),
		pick("Disk", "%", 100, func(p point) float64 { return p.Disk }),
	}
}

// appSeries returns one app's CPU and memory since a time.
func (h *history) appSeries(name string, since time.Time) []Series {
	cpu := Series{Label: "CPU", Unit: "%"}
	mem := Series{Label: "Memory", Unit: "B"}
	for _, p := range h.load(since) {
		if v, ok := p.Apps[name]; ok {
			cpu.Points = append(cpu.Points, [2]float64{float64(p.T), v[0]})
			mem.Points = append(mem.Points, [2]float64{float64(p.T), v[1]})
		}
	}
	cpu.Points = downsample(cpu.Points, since, h.now(), 240)
	mem.Points = downsample(mem.Points, since, h.now(), 240)
	return []Series{cpu, mem}
}

// chartSVG draws a series as an area chart. Points carry their values for
// the hover readout; the SVG uses attributes only, which the page's
// Content-Security-Policy allows.
func chartSVG(s Series, since, until time.Time) template.HTML {
	const w, h = 600.0, 140.0
	top := s.Max
	if top == 0 {
		top = s.Peak() * 1.2
	}
	if top <= 0 {
		top = 1
	}
	x := func(t float64) float64 {
		return (t - float64(since.Unix())) / float64(until.Unix()-since.Unix()) * w
	}
	y := func(v float64) float64 { return h - math.Min(v/top, 1)*h }
	var line, area strings.Builder
	var data []string
	gap := float64(until.Unix()-since.Unix()) / 240 * 3 // Break the line over missing samples.
	for i, p := range s.Points {
		px, py := x(p[0]), y(p[1])
		if i == 0 || p[0]-s.Points[i-1][0] > gap {
			if i > 0 {
				fmt.Fprintf(&area, "L%.1f %.1fZ", x(s.Points[i-1][0]), h)
			}
			fmt.Fprintf(&line, "M%.1f %.1f", px, py)
			fmt.Fprintf(&area, "M%.1f %.1fL%.1f %.1f", px, h, px, py)
		} else {
			fmt.Fprintf(&line, "L%.1f %.1f", px, py)
			fmt.Fprintf(&area, "L%.1f %.1f", px, py)
		}
		data = append(data, fmt.Sprintf("%d:%s", int64(p[0]), trimFloat(p[1])))
	}
	if n := len(s.Points); n > 0 {
		fmt.Fprintf(&area, "L%.1f %.1fZ", x(s.Points[n-1][0]), h)
	}
	var grid strings.Builder
	for _, f := range []float64{0.25, 0.5, 0.75} {
		fmt.Fprintf(&grid, `<line x1="0" x2="%g" y1="%.1f" y2="%.1f" class="chart-grid"/>`, w, h*f, h*f)
	}
	return template.HTML(fmt.Sprintf(`<svg class="chart" viewBox="0 0 %g %g" preserveAspectRatio="none" role="img" aria-label="%s over time" data-chart="%s" data-unit="%s" data-start="%d" data-end="%d">%s<path class="chart-area" d="%s"/><path class="chart-line" d="%s" vector-effect="non-scaling-stroke"/><line class="chart-cursor" x1="-10" x2="-10" y1="0" y2="%g" vector-effect="non-scaling-stroke"/></svg>`,
		w, h, template.HTMLEscapeString(s.Label), strings.Join(data, ","), template.HTMLEscapeString(s.Unit), since.Unix(), until.Unix(), grid.String(), area.String(), line.String(), h))
}

func trimFloat(v float64) string {
	if v >= 1e6 {
		return fmt.Sprintf("%.0f", v)
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f", v), "0"), ".")
}

// sparkSVG draws a small line for overview cards.
func sparkSVG(values []float64, top float64) template.HTML {
	if len(values) < 2 {
		return ""
	}
	const w, h = 100.0, 28.0
	if top <= 0 {
		for _, v := range values {
			top = max(top, v*1.2)
		}
		if top <= 0 {
			top = 1
		}
	}
	var d strings.Builder
	for i, v := range values {
		cmd := "L"
		if i == 0 {
			cmd = "M"
		}
		fmt.Fprintf(&d, "%s%.1f %.1f", cmd, float64(i)/float64(len(values)-1)*w, h-math.Min(v/top, 1)*(h-2)-1)
	}
	return template.HTML(fmt.Sprintf(`<svg class="spark" viewBox="0 0 %g %g" preserveAspectRatio="none" aria-hidden="true"><path d="%s" vector-effect="non-scaling-stroke"/></svg>`, w, h, d.String()))
}
