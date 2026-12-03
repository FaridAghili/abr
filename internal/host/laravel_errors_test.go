package host

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"abr/internal/laravellog"
)

// laravelLog writes Laravel's own format: the app's local time, here
// UTC+03:30, without a zone, last modified when its newest entry was written.
func laravelLog(t *testing.T, dir string, now time.Time) {
	t.Helper()
	zone := time.FixedZone("", 3*3600+1800)
	stamp := func(ago time.Duration) string { return now.Add(-ago).In(zone).Format(time.DateTime) }
	query := func(ago time.Duration, id int) string {
		return fmt.Sprintf(`[%s] production.ERROR: SQLSTATE[23000]: Duplicate entry '%d' (Connection: mysql, SQL: insert into orders values (%d)) {"exception":"[object] (Illuminate\\Database\\QueryException(code: 23000): SQLSTATE[23000]: Duplicate entry '%d' at %s/vendor/laravel/framework/src/Illuminate/Database/Connection.php:825)
[stacktrace]
#0 %s/app/Services/Orders.php(41): Illuminate\\Database\\Query\\Builder->insert()
#1 {main}
"}
`, stamp(ago), id, id, id, dir, dir)
	}
	text := "[" + stamp(10*24*time.Hour) + "] production.ERROR: Old failure\n" +
		query(2*time.Hour, 1) +
		"[" + stamp(40*time.Minute) + "] production.ERROR: Payment gateway timeout\n" +
		"[" + stamp(35*time.Minute) + "] production.INFO: Order shipped\n" +
		query(30*time.Minute, 2)
	path := filepath.Join(dir, "storage/logs/laravel.log")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now.Add(-30*time.Minute), now.Add(-30*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestLaravelErrorsGroupAndMarkNewSinceDeployment(t *testing.T) {
	h, _, out, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	laravelLog(t, a.Directory, now)
	history := filepath.Join(h.Manager.StateDir, "deployments", a.Name)
	for i, ago := range []time.Duration{3 * time.Hour, time.Hour} {
		record, _ := json.Marshal(deploymentRecord{App: a.Name, Started: now.Add(-ago).Format(time.RFC3339Nano), Success: true})
		if err := h.write(filepath.Join(history, fmt.Sprintf("20261204T00000%d.000000000Z.json", i)), record, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A failed deployment is not the release errors are compared with.
	failed, _ := json.Marshal(deploymentRecord{App: a.Name, Started: now.Add(-10 * time.Minute).Format(time.RFC3339Nano)})
	if err := h.write(filepath.Join(history, "20261204T000009.000000000Z.json"), failed, 0600); err != nil {
		t.Fatal(err)
	}

	report, err := h.ErrorReport(a.Name, ErrorsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Groups) != 2 || report.Entries != 3 || report.Partial {
		t.Fatalf("report: %+v", report)
	}
	query, payment := report.Groups[0], report.Groups[1]
	if query.Count != 2 || query.New || query.Location != "app/Services/Orders.php:41" || !query.Last.Equal(now.Add(-30*time.Minute)) {
		t.Fatalf("repeated error: %+v", query)
	}
	if payment.Message != "Payment gateway timeout" || !payment.New {
		t.Fatalf("error that began after the deployment: %+v", payment)
	}

	for _, c := range []struct {
		o    ErrorsOptions
		want int
	}{
		{ErrorsOptions{Grep: "GATEWAY"}, 1},
		{ErrorsOptions{Level: "info"}, 3},
		{ErrorsOptions{Since: "30d"}, 3},
		{ErrorsOptions{Since: "deploy"}, 2},
		{ErrorsOptions{Since: "1h"}, 2},
	} {
		r, err := h.ErrorReport(a.Name, c.o)
		if err != nil || len(r.Groups) != c.want {
			t.Errorf("%+v: %d groups, %v", c.o, len(r.Groups), err)
		}
		// Without the deployment's earlier history, nothing is known to be new.
		if c.o.Since == "deploy" && (r.Groups[0].New || r.Groups[1].New) {
			t.Error("marked new without reading before the deployment")
		}
	}
	if _, err := h.ErrorReport(a.Name, ErrorsOptions{Level: "loud"}); err == nil {
		t.Error("accepted an unknown level")
	}

	out.Reset()
	if err := h.LaravelErrors(a.Name, "", ErrorsOptions{}); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{query.ID, "QueryException: SQLSTATE[23000]: Duplicate entry '2'", "NEW · Payment gateway timeout", "abr errors app ID"} {
		if !strings.Contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	}
	out.Reset()
	if err := h.LaravelErrors(a.Name, query.ID, ErrorsOptions{}); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); !strings.Contains(text, "Where: app/Services/Orders.php:41") || !strings.Contains(text, `Illuminate\Database\QueryException (code 23000) · ERROR · 2×`) {
		t.Fatalf("detail:\n%s", text)
	}
	if err := h.LaravelErrors(a.Name, "ffffffff", ErrorsOptions{}); err == nil || !strings.Contains(err.Error(), "--since 30d") {
		t.Fatalf("unknown ID: %v", err)
	}
	out.Reset()
	if err := h.LaravelErrors("", "", ErrorsOptions{All: true, JSON: true}); err != nil {
		t.Fatal(err)
	}
	var reports []ErrorReport
	if err := json.Unmarshal(out.Bytes(), &reports); err != nil || len(reports) != 1 || len(reports[0].Groups) != 2 || reports[0].Groups[1].Level != laravellog.Error {
		t.Fatalf("JSON: %v %s", err, out.String())
	}
}

func TestLaravelErrorsReadOnlyAppLogs(t *testing.T) {
	h, _, _, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(a.Directory, "storage/logs")
	if err := os.MkdirAll(logs, 0755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "secret.log")
	if err := os.WriteFile(secret, []byte("[2026-12-04 10:00:00] production.ERROR: root secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(logs, "laravel.log")); err != nil {
		t.Fatal(err)
	}
	report, err := h.ErrorReport(a.Name, ErrorsOptions{Since: "365d"})
	if err != nil || len(report.Groups) != 0 {
		t.Fatalf("followed a symlink: %+v %v", report, err)
	}
	if err := os.Remove(filepath.Join(logs, "laravel.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(logs, "laravel.log")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ErrorReport(a.Name, ErrorsOptions{Since: "365d"}); err == nil {
		t.Fatal("read a hard link to another file")
	}
}

func TestLaravelErrorsReadsNewestContentWithinBudget(t *testing.T) {
	h, _, _, a := fixture(t)
	if _, err := h.Register(a, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	laravelLog(t, a.Directory, now)
	path := filepath.Join(a.Directory, "storage/logs/laravel.log")
	data, _ := os.ReadFile(path)
	padding := "[" + now.Add(-3*time.Hour).In(time.FixedZone("", 3*3600+1800)).Format(time.DateTime) + "] production.ERROR: filler " + strings.Repeat("x", 1024) + "\n"
	big := strings.Repeat(padding, errorBudget/len(padding)+10) + string(data)
	if err := os.WriteFile(path, []byte(big), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now.Add(-30*time.Minute), now.Add(-30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	record, _ := json.Marshal(deploymentRecord{App: a.Name, Started: now.Add(-time.Hour).Format(time.RFC3339Nano), Success: true})
	if err := h.write(filepath.Join(h.Manager.StateDir, "deployments", a.Name, "20261204T000000.000000000Z.json"), record, 0600); err != nil {
		t.Fatal(err)
	}
	report, err := h.ErrorReport(a.Name, ErrorsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Partial || len(report.Groups) != 3 {
		t.Fatalf("bounded read: partial=%v groups=%d", report.Partial, len(report.Groups))
	}
	for _, g := range report.Groups {
		if g.Message == "Payment gateway timeout" && !g.New {
			t.Fatal("deployment within the read content not used")
		}
	}
}
