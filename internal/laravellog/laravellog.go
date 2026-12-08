// Package laravellog reads Laravel's Monolog log files and groups repeated
// entries, so the errors an app keeps raising stand out from long stack traces.
package laravellog

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"abr/internal/release"
)

// Level is a Monolog (PSR-3) severity; higher is more severe.
type Level int

const (
	Debug Level = iota
	Info
	Notice
	Warning
	Error
	Critical
	Alert
	Emergency
)

var levelNames = []string{"DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY"}

func (l Level) String() string {
	if l < Debug || l > Emergency {
		return "UNKNOWN"
	}
	return levelNames[l]
}

func (l Level) MarshalText() ([]byte, error) { return []byte(l.String()), nil }

func (l *Level) UnmarshalText(text []byte) error {
	level, ok := ParseLevel(string(text))
	if !ok {
		return fmt.Errorf("unknown log level %q", text)
	}
	*l = level
	return nil
}

// ParseLevel accepts a level name in any case, such as error or WARNING.
func ParseLevel(s string) (Level, bool) {
	i := slices.Index(levelNames, strings.ToUpper(strings.TrimSpace(s)))
	return Level(max(i, 0)), i >= 0
}

// Entry is one log record: its header line and every line until the next.
type Entry struct {
	// Stamp is the time as written. Laravel writes the app's local time
	// without a zone; Zoned reports whether Stamp carried its own offset.
	Stamp string
	Time  time.Time
	Zoned bool
	Level Level
	// Text is the whole record, bounded by MaxEntry.
	Text      string
	Truncated bool
}

// MaxEntry bounds one record's text; stack traces rarely exceed it.
const MaxEntry = 128 << 10

// maxLine bounds a single line kept in memory while scanning.
const maxLine = MaxEntry

var header = regexp.MustCompile(`^\[(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?)(Z|[+-]\d{2}:?\d{2})?\] [^\s]+?\.(DEBUG|INFO|NOTICE|WARNING|ERROR|CRITICAL|ALERT|EMERGENCY): `)

// parseHeader recognizes the first line of a record.
func parseHeader(line string) (Entry, bool) {
	match := header.FindStringSubmatch(line)
	if match == nil {
		return Entry{}, false
	}
	stamp := strings.Replace(match[1], "T", " ", 1)
	e := Entry{Stamp: stamp}
	level, _ := ParseLevel(match[3])
	e.Level = level
	var err error
	if zone := match[2]; zone != "" {
		if zone != "Z" && !strings.Contains(zone, ":") {
			zone = zone[:3] + ":" + zone[3:]
		}
		e.Time, err = time.Parse("2006-01-02 15:04:05Z07:00", stamp+zone)
		e.Zoned = true
	} else {
		e.Time, err = time.Parse("2006-01-02 15:04:05", stamp)
	}
	return e, err == nil
}

// Scan calls emit for each record in r, in file order. Text before the first
// record, such as the end of a record cut by reading only a file's tail, is
// skipped. Lines longer than maxLine are cut, never held whole.
func Scan(r io.Reader, emit func(Entry) error) error {
	reader := bufio.NewReaderSize(r, 64<<10)
	var current *Entry
	var text strings.Builder
	flush := func() error {
		if current == nil {
			return nil
		}
		current.Text = strings.TrimRight(text.String(), "\r\n")
		err := emit(*current)
		current = nil
		text.Reset()
		return err
	}
	for {
		line, err := readLine(reader)
		if len(line) > 0 {
			if line[0] == '[' {
				if e, ok := parseHeader(line); ok {
					if err := flush(); err != nil {
						return err
					}
					current = &e
				}
			}
			if current != nil {
				if text.Len()+len(line) <= MaxEntry {
					text.WriteString(line)
				} else {
					current.Truncated = true
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return flush()
		}
		if err != nil {
			return err
		}
	}
}

// readLine returns the next line with its newline, keeping at most maxLine
// bytes of it and discarding the rest.
func readLine(r *bufio.Reader) (string, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if room := maxLine - len(line); room > 0 {
			line = append(line, chunk[:min(len(chunk), room)]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return string(line), err
	}
}

// LastStamp finds the newest record header in data, a file's final bytes.
func LastStamp(data []byte) (Entry, bool) {
	for end := len(data); end > 0; {
		start := bytes.LastIndexByte(data[:end], '\n') + 1
		if line := data[start:end]; len(line) > 0 && line[0] == '[' {
			if e, ok := parseHeader(string(line)); ok {
				return e, true
			}
		}
		end = max(start-1, 0)
	}
	return Entry{}, false
}

// Offset estimates the zone of a file's unzoned stamps: its newest record was
// written when the file was last modified. It is rounded to the quarter hour
// every time zone uses, and is zero when the estimate is implausible.
func Offset(newest Entry, modified time.Time) time.Duration {
	if newest.Zoned {
		return 0
	}
	offset := newest.Time.Sub(modified).Round(15 * time.Minute)
	if offset < -12*time.Hour || offset > 14*time.Hour {
		return 0
	}
	return offset
}

// Details are the parts of a record that identify and explain it.
type Details struct {
	Message   string
	Exception string // Exception class, when the record carries one.
	Code      string
	Location  string // Where it happened, relative to the app directory.
	Context   string // Other context values logged with it.
	Frames    []Frame
	Previous  []string // Exceptions that caused it, innermost last.
}

type Frame struct {
	Path, Line, Call string
	Vendor           bool
}

var (
	exceptionStart = regexp.MustCompile(`"exception":"\[object\] \(([^\s(]+)\(code: ([^)]*)\): `)
	thrownAt       = regexp.MustCompile(` at (/[^\s]*?):(\d+)\)(?:"\})?\s*$`)
	frameLine      = regexp.MustCompile(`^#\d+ (?:(/[^\s(]+)\((\d+)\): |\[internal function\]: |\{main\})(.*)$`)
	viewPath       = regexp.MustCompile(`\(View: (/[^\s)]+)\)`)
	previousLine   = regexp.MustCompile(`^\[previous exception\] \[object\] \(([^\s(]+)\(code: ([^)]*)\): (.*)$`)
)

// unescape undoes the JSON escaping of context strings that Monolog writes,
// such as class names' backslashes and quotes.
func unescape(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\/`, `/`).Replace(s)
}

// Parse splits a record into its message, exception, location and frames.
// directory is the app's project directory; paths under it become relative.
func Parse(e Entry, directory string) Details {
	text := e.Text
	if m := header.FindStringIndex(text); m != nil {
		text = text[m[1]:]
	}
	var d Details
	message, rest := text, ""
	if i := strings.Index(text, `{"exception":"[object] (`); i >= 0 {
		message, rest = text[:i], text[i:]
	} else if i := strings.Index(text, `,"exception":"[object] (`); i >= 0 {
		// Other context values precede the exception.
		open := strings.LastIndex(text[:i], " {")
		if open >= 0 {
			message, rest = text[:open], text[open+1:]
			d.Context = text[open+1:i] + "}"
		}
	}
	d.Message = strings.TrimSpace(message)
	if rest == "" {
		return d
	}
	head, trace, _ := strings.Cut(rest, "\n[stacktrace]\n")
	if m := exceptionStart.FindStringSubmatchIndex(head); m != nil {
		d.Exception = unescape(head[m[2]:m[3]])
		d.Code = head[m[4]:m[5]]
		if at := thrownAt.FindStringSubmatch(head[m[1]:]); at != nil {
			d.Location = relative(at[1], directory) + ":" + at[2]
		}
	}
	vendorThrow := strings.Contains(d.Location, "vendor/") || strings.HasPrefix(d.Location, "/")
	firstApp := ""
	for _, line := range strings.Split(trace, "\n") {
		line = strings.TrimRight(line, "\r")
		// Frames after a cause belong to that cause's own trace.
		if m := frameLine.FindStringSubmatch(line); m != nil && len(d.Previous) == 0 {
			f := Frame{Line: m[2], Call: cmp.Or(unescape(strings.TrimSpace(m[3])), "{main}")}
			if m[1] != "" {
				f.Path = relative(m[1], directory)
				f.Vendor = strings.HasPrefix(f.Path, "vendor/") || strings.HasPrefix(f.Path, "/")
				if !f.Vendor && firstApp == "" {
					firstApp = f.Path + ":" + f.Line
				}
			} else {
				f.Vendor = true
			}
			d.Frames = append(d.Frames, f)
		} else if m := previousLine.FindStringSubmatch(line); m != nil {
			cause := unescape(m[1]) + ": " + unescape(m[3])
			if at := thrownAt.FindStringSubmatchIndex(cause); at != nil {
				cause = cause[:at[0]] + " at " + relative(cause[at[2]:at[3]], directory) + ":" + cause[at[4]:at[5]]
			}
			d.Previous = append(d.Previous, cause)
		}
	}
	// The thrower is most useful when it is the app's own code; a framework
	// exception is better located by the app frame that led to it.
	if vendorThrow && firstApp != "" {
		d.Location = firstApp
	}
	if m := viewPath.FindStringSubmatch(d.Message); m != nil {
		d.Location = relative(m[1], directory)
	}
	return d
}

// relative makes a path under the app directory relative to its code. Code
// in a release, releases/ID/app/..., becomes app/..., so one error groups as
// one across releases.
func relative(path, directory string) string {
	if directory != "" && strings.HasPrefix(path, strings.TrimSuffix(directory, "/")+"/") {
		path = path[len(strings.TrimSuffix(directory, "/"))+1:]
		if rest, ok := strings.CutPrefix(path, release.Directory+"/"); ok {
			if id, inside, ok := strings.Cut(rest, "/"); ok && release.ValidID(id) {
				return inside
			}
		}
	}
	return path
}

// Group is one distinct error with how often and when it occurred.
type Group struct {
	ID        string    `json:"id"`
	Level     Level     `json:"level"`
	Exception string    `json:"exception,omitempty"`
	Message   string    `json:"message"`
	Location  string    `json:"location,omitempty"`
	Count     int       `json:"count"`
	First     time.Time `json:"first_seen"`
	Last      time.Time `json:"last_seen"`
	// New marks errors first seen after the app's last successful deployment.
	New  bool   `json:"new"`
	File string `json:"file"`
	// Sample is the newest occurrence's record.
	Sample          Entry `json:"-"`
	SampleTruncated bool  `json:"-"`
}

var (
	uuids   = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	hexes   = regexp.MustCompile(`(?i)\b(?:0x)?[0-9a-f]*[0-9][0-9a-f]*\b`)
	quoted  = regexp.MustCompile(`'[^']*'|"[^"]*"|` + "`[^`]*`")
	numbers = regexp.MustCompile(`\d+`)
	spaces  = regexp.MustCompile(`\s+`)
	// Laravel appends the query with its bound values to database errors.
	query = regexp.MustCompile(`(?s) \(Connection: [^,]*, SQL: .*\)$`)
)

// normalize removes what varies between occurrences of one error, such as
// IDs, numbers and quoted values in SQL, so repeats share a key.
func normalize(message string) string {
	s := query.ReplaceAllString(strings.TrimSpace(message), "")
	s = uuids.ReplaceAllString(s, "#")
	s = quoted.ReplaceAllString(s, "?")
	s = hexes.ReplaceAllString(s, "#")
	s = numbers.ReplaceAllString(s, "#")
	s = strings.TrimSpace(spaces.ReplaceAllString(s, " "))
	if len(s) > 400 {
		s = s[:400]
	}
	return s
}

// Key identifies a record's group: its severity, exception, normalized
// message and location.
func Key(e Entry, d Details) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s", e.Level, d.Exception, normalize(d.Message), numbers.ReplaceAllString(d.Location, "#"))
}

// ID is a short, stable name for a group, used to show it again.
func ID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:4])
}

// Collector groups records as they are read.
type Collector struct {
	Directory string
	groups    map[string]*Group
}

// Add counts a record whose Time is already absolute.
func (c *Collector) Add(e Entry, file string) {
	if c.groups == nil {
		c.groups = map[string]*Group{}
	}
	d := Parse(e, c.Directory)
	key := Key(e, d)
	g := c.groups[key]
	if g == nil {
		g = &Group{ID: ID(key), Level: e.Level, Exception: d.Exception, Location: d.Location, First: e.Time, Last: e.Time}
		c.groups[key] = g
	}
	g.Count++
	if e.Time.Before(g.First) {
		g.First = e.Time
	}
	if !e.Time.Before(g.Last) || g.Sample.Text == "" {
		g.Last = e.Time
		g.Message = firstLine(d.Message)
		g.File = file
		g.Sample = e
		g.SampleTruncated = e.Truncated
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// Groups returns the groups, most recently seen first.
func (c *Collector) Groups() []Group {
	groups := make([]Group, 0, len(c.groups))
	for _, g := range c.groups {
		groups = append(groups, *g)
	}
	slices.SortFunc(groups, func(a, b Group) int {
		return cmp.Or(b.Last.Compare(a.Last), b.Count-a.Count, strings.Compare(a.ID, b.ID))
	})
	return groups
}

// Since parses a time window such as 30m, 24h or 7d.
func Since(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 1 || n > 365 {
			return 0, fmt.Errorf("use 1d to 365d, such as 7d")
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Minute || d > 365*24*time.Hour {
		return 0, fmt.Errorf("use a window such as 30m, 24h or 7d")
	}
	return d, nil
}

// Short cuts s to n characters on one line, marking the cut with an ellipsis.
func Short(s string, n int) string {
	s = strings.Join(strings.Fields(printable(s)), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n-1]) + "…"
}

// Title names a group: its exception's short class name and message.
// The query of a database error is left to its full description.
func (g Group) Title() string {
	message := query.ReplaceAllString(g.Message, "")
	if g.Exception == "" {
		return message
	}
	class := g.Exception[strings.LastIndex(g.Exception, `\`)+1:]
	if message == "" {
		return class
	}
	return class + ": " + message
}

// Describe writes a group's details: the full message, its cause and the
// newest occurrence's stack trace with runs of framework frames collapsed.
func Describe(w io.Writer, g Group, directory string, local *time.Location) error {
	d := Parse(g.Sample, directory)
	var b strings.Builder
	title := g.Exception
	if title == "" {
		title = "Log entry"
	}
	if d.Code != "" && d.Code != "0" {
		title += " (code " + d.Code + ")"
	}
	fmt.Fprintf(&b, "%s · %s · %d×\n", title, g.Level, g.Count)
	format := "2006-01-02 15:04:05 MST"
	fmt.Fprintf(&b, "First seen %s · last seen %s", g.First.In(local).Format(format), g.Last.In(local).Format(format))
	if g.New {
		b.WriteString(" · NEW since the last deployment")
	}
	b.WriteString("\n")
	if d.Location != "" {
		fmt.Fprintf(&b, "Where: %s\n", d.Location)
	}
	fmt.Fprintf(&b, "Log: %s\n\nMessage\n%s\n", g.File, indent(d.Message))
	if d.Context != "" {
		fmt.Fprintf(&b, "\nContext\n%s\n", indent(unescape(d.Context)))
	}
	for _, cause := range d.Previous {
		fmt.Fprintf(&b, "\nCaused by\n%s\n", indent(cause))
	}
	if len(d.Frames) > 0 {
		b.WriteString("\nStack trace of the newest occurrence; framework frames collapsed\n")
		vendor := 0
		flush := func() {
			if vendor > 0 {
				fmt.Fprintf(&b, "  … %d framework frame%s\n", vendor, plural(vendor))
				vendor = 0
			}
		}
		for i, f := range d.Frames {
			// The first frame and the app's own frames are always shown.
			if f.Vendor && i > 0 {
				vendor++
				continue
			}
			flush()
			if f.Path == "" {
				fmt.Fprintf(&b, "  #%d %s\n", i, f.Call)
			} else {
				fmt.Fprintf(&b, "  #%d %s:%s  %s\n", i, f.Path, f.Line, Short(f.Call, 120))
			}
		}
		flush()
	}
	if g.SampleTruncated {
		b.WriteString("\n[Entry cut at 128 KB]\n")
	}
	_, err := io.WriteString(w, printable(b.String()))
	return err
}

// printable replaces control characters, such as terminal escape sequences
// that logged input can carry, keeping line breaks and tabs.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

func indent(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > 60 {
		lines = append(lines[:60], fmt.Sprintf("… %d more lines", len(lines)-60))
	}
	for i, line := range lines {
		lines[i] = "  " + strings.TrimRight(line, "\r")
	}
	return strings.Join(lines, "\n")
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
