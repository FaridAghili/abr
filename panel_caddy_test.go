package abr

import (
	"io/fs"
	"strings"
	"testing"
)

// Caddy's header matchers take one field and one value per line; repeating a
// field makes its values alternatives. More values on a line fail validation.
func TestCaddyHeaderMatchersTakeOneValue(t *testing.T) {
	templates, err := TemplateFS()
	if err != nil {
		t.Fatal(err)
	}
	names, err := fs.Glob(templates, "*.caddy.tmpl")
	if err != nil || len(names) == 0 {
		t.Fatalf("no Caddy templates: %v", err)
	}
	for _, name := range names {
		data, err := fs.ReadFile(templates, name)
		if err != nil {
			t.Fatal(err)
		}
		depth, inMatch := 0, false
		for i, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 0 && fields[0] == "match" && strings.HasSuffix(line, "{") {
				inMatch, depth = true, 0
			}
			if inMatch && len(fields) > 0 && fields[0] == "header" && len(fields) > 3 {
				t.Errorf("%s:%d: one header value per line: %s", name, i+1, strings.TrimSpace(line))
			}
			if inMatch {
				depth += strings.Count(line, "{") - strings.Count(line, "}")
				if depth <= 0 {
					inMatch = false
				}
			}
		}
	}
}
