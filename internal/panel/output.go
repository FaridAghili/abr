package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"regexp"
	"strings"
	"sync"

	"abr/internal/table"
)

// Block is a piece of command output: text, or a table drawn as HTML.
type Block struct {
	Text  string
	Table *table.Table
	// Step names the next command of a job that runs several.
	Step string
}

// Output collects a command's text and tables, for pages that show them.
type Output struct {
	mu     sync.Mutex
	blocks []Block
	size   int
}

const outputLimit = 512 * 1024

func (o *Output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.size > outputLimit {
		return len(p), nil
	}
	o.size += len(p)
	text := cleanText(string(p))
	if n := len(o.blocks); n > 0 && o.blocks[n-1].Table == nil {
		o.blocks[n-1].Text += text
	} else {
		o.blocks = append(o.blocks, Block{Text: text})
	}
	return len(p), nil
}

func (o *Output) WriteTable(t table.Table) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.blocks = append(o.blocks, Block{Table: &t})
	return nil
}

// Blocks returns the output without empty text.
func (o *Output) Blocks() []Block {
	o.mu.Lock()
	defer o.mu.Unlock()
	var result []Block
	for _, b := range o.blocks {
		if b.Table == nil && b.Step == "" {
			b.Text = strings.Trim(b.Text, "\n")
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
		}
		result = append(result, b)
	}
	return result
}

// Text is the output's text without tables, trimmed.
func (o *Output) Text() string {
	var parts []string
	for _, b := range o.Blocks() {
		if b.Table == nil {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

var ansi = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)

// cleanText removes terminal escapes and shows each line's final state when
// progress output rewrote it with carriage returns.
func cleanText(s string) string {
	s = ansi.ReplaceAllString(s, "")
	if !strings.Contains(s, "\r") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if j := strings.LastIndex(line, "\r"); j >= 0 {
			line = line[j+1:]
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

// parseLog splits a job log into blocks. Incomplete last lines are left for
// the next read unless final; it returns how many bytes it consumed.
func parseLog(data []byte, final bool) ([]Block, int) {
	consumed := len(data)
	if !final {
		consumed = bytes.LastIndexByte(data, '\n') + 1
	}
	var blocks []Block
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			blocks = append(blocks, Block{Text: cleanText(text.String())})
			text.Reset()
		}
	}
	for _, line := range bytes.SplitAfter(data[:consumed], []byte("\n")) {
		if rest, ok := bytes.CutPrefix(line, []byte(stepMark)); ok {
			flush()
			blocks = append(blocks, Block{Step: string(bytes.TrimSpace(rest))})
			continue
		}
		if rest, ok := bytes.CutPrefix(line, []byte(tableMark)); ok {
			var t table.Table
			if json.Unmarshal(bytes.TrimSpace(rest), &t) == nil {
				flush()
				blocks = append(blocks, Block{Table: &t})
				continue
			}
		}
		text.Write(line)
	}
	flush()
	return blocks, consumed
}

// renderBlocks draws output as HTML: text in a log view, tables as tables.
func renderBlocks(blocks []Block) template.HTML {
	var b strings.Builder
	for _, block := range blocks {
		if block.Step != "" {
			fmt.Fprintf(&b, `<p class="log-step">%s</p>`, template.HTMLEscapeString(block.Step))
			continue
		}
		if block.Table != nil {
			b.WriteString(string(renderTable(*block.Table)))
			continue
		}
		b.WriteString(`<pre class="log">`)
		b.WriteString(template.HTMLEscapeString(block.Text))
		b.WriteString(`</pre>`)
	}
	return template.HTML(b.String())
}

func toneClass(t table.Tone) string {
	switch t {
	case table.Strong:
		return "cell-strong"
	case table.Muted:
		return "cell-muted"
	case table.Good:
		return "cell-good"
	case table.Warn:
		return "cell-warn"
	case table.Bad:
		return "cell-bad"
	}
	return ""
}

// renderTable draws a command's table; narrow screens stack it into cards
// labeled with each column's header.
func renderTable(t table.Table) template.HTML {
	right := map[int]bool{}
	for _, i := range t.Right {
		right[i] = true
	}
	var b strings.Builder
	b.WriteString(`<div class="data-table">`)
	if t.Title != "" {
		fmt.Fprintf(&b, `<p class="data-table-title">%s</p>`, template.HTMLEscapeString(t.Title))
	}
	b.WriteString(`<div class="data-table-scroll" tabindex="0"><table>`)
	if len(t.Headers) > 0 {
		b.WriteString("<thead><tr>")
		for i, h := range t.Headers {
			class := ""
			if right[i] {
				class = ` class="num"`
			}
			fmt.Fprintf(&b, `<th scope="col"%s>%s</th>`, class, template.HTMLEscapeString(headerLabel(h)))
		}
		b.WriteString("</tr></thead>")
	}
	b.WriteString("<tbody>")
	for _, row := range t.Rows {
		b.WriteString("<tr>")
		for i, cell := range row {
			var classes []string
			if right[i] {
				classes = append(classes, "num")
			}
			if c := toneClass(cell.Tone); c != "" {
				classes = append(classes, c)
			}
			label := ""
			if i < len(t.Headers) {
				label = headerLabel(t.Headers[i])
			}
			tag := "td"
			if i == 0 {
				tag = "th"
				classes = append(classes, "row-head")
			}
			scope := ""
			if tag == "th" {
				scope = ` scope="row"`
			}
			fmt.Fprintf(&b, `<%s%s class="%s" data-label="%s">%s</%s>`, tag, scope, strings.Join(classes, " "), template.HTMLEscapeString(label), template.HTMLEscapeString(cell.Text), tag)
		}
		b.WriteString("</tr>")
	}
	b.WriteString("</tbody></table></div></div>")
	return template.HTML(b.String())
}

// headerLabel turns terminal headers such as "LAST BACKUP" into "Last backup".
func headerLabel(h string) string {
	h = strings.ToLower(h)
	if h == "" {
		return h
	}
	for _, keep := range []string{"cpu", "pid", "id", "ssh", "url"} {
		if h == keep {
			return strings.ToUpper(h)
		}
	}
	return strings.ToUpper(h[:1]) + h[1:]
}
