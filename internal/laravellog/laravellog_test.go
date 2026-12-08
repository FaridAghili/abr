package laravellog

import (
	"strings"
	"testing"
	"time"
)

const dir = "/srv/apps/shop"

// Laravel's LineFormatter output: exceptions carry their trace in the
// JSON context, with class names' backslashes escaped.
func queryError(stamp, id string) string {
	return `[` + stamp + `] production.ERROR: SQLSTATE[23000]: Integrity constraint violation: 1062 Duplicate entry '` + id + `' for key 'orders_number_unique' (Connection: mysql, SQL: insert into orders (number) values (` + id + `)) {"userId":7,"exception":"[object] (Illuminate\\Database\\UniqueConstraintViolationException(code: 23000): SQLSTATE[23000]: Integrity constraint violation: 1062 Duplicate entry '` + id + `' at /srv/apps/shop/vendor/laravel/framework/src/Illuminate/Database/Connection.php:825)
[stacktrace]
#0 /srv/apps/shop/vendor/laravel/framework/src/Illuminate/Database/Connection.php(779): Illuminate\\Database\\Connection->runQueryCallback()
#1 /srv/apps/shop/vendor/laravel/framework/src/Illuminate/Database/Query/Builder.php(3500): Illuminate\\Database\\Connection->insert()
#2 /srv/apps/shop/app/Services/Orders.php(41): Illuminate\\Database\\Query\\Builder->insert()
#3 /srv/apps/shop/app/Http/Controllers/OrderController.php(88): App\\Services\\Orders->create()
#4 [internal function]: App\\Http\\Controllers\\OrderController->store()
#5 /srv/apps/shop/vendor/laravel/framework/src/Illuminate/Routing/Controller.php(54): call_user_func_array()
#6 {main}

[previous exception] [object] (PDOException(code: 23000): SQLSTATE[23000]: Duplicate entry at /srv/apps/shop/vendor/laravel/framework/src/Illuminate/Database/Connection.php:580)
[stacktrace]
#0 /srv/apps/shop/vendor/laravel/framework/src/Illuminate/Database/Connection.php(580): PDOStatement->execute()
#1 {main}
"}
`
}

const appError = `[2026-12-04 10:40:00] production.ERROR: Undefined array key "total" {"exception":"[object] (ErrorException(code: 0): Undefined array key \"total\" at /srv/apps/shop/app/Support/Cart.php:19)
[stacktrace]
#0 /srv/apps/shop/vendor/laravel/framework/src/Illuminate/Foundation/Bootstrap/HandleExceptions.php(256): Illuminate\\Foundation\\Bootstrap\\HandleExceptions->handleError()
#1 /srv/apps/shop/app/Support/Cart.php(19): Illuminate\\Foundation\\Bootstrap\\HandleExceptions->Illuminate\\Foundation\\Bootstrap\\{closure}()
#2 {main}
"}
[2026-12-04 10:41:00] production.INFO: Order shipped
[2026-12-04 10:41:30] production.WARNING: Slow request
spanning two lines
`

func collect(t *testing.T, text string) []Group {
	t.Helper()
	c := Collector{Directory: dir}
	if err := Scan(strings.NewReader(text), func(e Entry) error {
		c.Add(e, "storage/logs/laravel.log")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return c.Groups()
}

func TestRepeatsGroupWithVaryingValues(t *testing.T) {
	// A cut first record, as when only a file's tail is read, is skipped.
	text := "#9 {main}\n\"} \n" + queryError("2026-12-04 10:00:00", "A-1001") + queryError("2026-12-04 10:42:13", "B-2002") + appError
	groups := collect(t, text)
	if len(groups) != 4 {
		t.Fatalf("got %d groups: %+v", len(groups), groups)
	}
	var query Group
	for _, g := range groups {
		if g.Count == 2 {
			query = g
		}
	}
	if query.Exception != `Illuminate\Database\UniqueConstraintViolationException` || query.Location != "app/Services/Orders.php:41" {
		t.Fatalf("query group: %+v", query)
	}
	if !strings.Contains(query.Message, "B-2002") || query.First.Format(time.DateTime) != "2026-12-04 10:00:00" || query.Last.Format(time.DateTime) != "2026-12-04 10:42:13" {
		t.Fatalf("newest occurrence not kept: %+v", query)
	}
	if groups[0].ID != query.ID {
		t.Fatal("groups not ordered by last seen")
	}
	if g := groups[3]; g.Exception != "ErrorException" || g.Location != "app/Support/Cart.php:19" || g.Message != `Undefined array key "total"` {
		t.Fatalf("app error: %+v", g)
	}
	if g := groups[1]; g.Level != Warning || g.Message != "Slow request" {
		t.Fatalf("multi-line warning: %+v", g)
	}
	if ID(Key(query.Sample, Parse(query.Sample, dir))) != query.ID {
		t.Fatal("ID is not stable")
	}
}

func TestDescribeCollapsesFrameworkFrames(t *testing.T) {
	groups := collect(t, queryError("2026-12-04 10:42:13", "A-1"))
	var out strings.Builder
	if err := Describe(&out, groups[0], dir, time.UTC); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		`Illuminate\Database\UniqueConstraintViolationException (code 23000) · ERROR · 1×`,
		"Where: app/Services/Orders.php:41",
		`{"userId":7}`,
		"PDOException: SQLSTATE[23000]: Duplicate entry at vendor/laravel/framework/src/Illuminate/Database/Connection.php:580",
		"#0 vendor/laravel/framework/src/Illuminate/Database/Connection.php:779",
		"… 1 framework frame\n",
		`#2 app/Services/Orders.php:41  Illuminate\Database\Query\Builder->insert()`,
		"#3 app/Http/Controllers/OrderController.php:88",
		"… 3 framework frames\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "PDOStatement->execute") {
		t.Error("cause's frames shown as the error's own")
	}
}

func TestZonesAndOffsets(t *testing.T) {
	e, ok := parseHeader("[2026-12-04T10:42:13.123456+03:30] local.ERROR: x")
	if !ok || !e.Zoned || e.Time.UTC().Format(time.DateTime) != "2026-12-04 07:12:13" {
		t.Fatalf("zoned stamp: %+v", e)
	}
	newest, ok := LastStamp([]byte(appError))
	if !ok || newest.Stamp != "2026-12-04 10:41:30" {
		t.Fatalf("last stamp: %+v", newest)
	}
	// Written at 07:11:31 UTC by an app whose local time is UTC+03:30.
	if got := Offset(newest, time.Date(2026, 12, 4, 7, 11, 31, 0, time.UTC)); got != 3*time.Hour+30*time.Minute {
		t.Fatalf("offset %v", got)
	}
	if got := Offset(newest, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)); got != 0 {
		t.Fatalf("implausible offset used: %v", got)
	}
}

func TestLongLinesAreBounded(t *testing.T) {
	text := "[2026-12-04 10:00:00] production.ERROR: " + strings.Repeat("x", 3*MaxEntry) + "\n[2026-12-04 10:00:01] production.ERROR: next\n"
	var entries []Entry
	if err := Scan(strings.NewReader(text), func(e Entry) error { entries = append(entries, e); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || len(entries[0].Text) > MaxEntry || !strings.HasSuffix(entries[1].Text, "next") {
		t.Fatalf("entries: %d, first %d bytes", len(entries), len(entries[0].Text))
	}
}

func TestSinceAndLevels(t *testing.T) {
	for in, want := range map[string]time.Duration{"7d": 7 * 24 * time.Hour, "24h": 24 * time.Hour, "30m": 30 * time.Minute} {
		if got, err := Since(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"0d", "1s", "soon", "400d"} {
		if _, err := Since(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if l, ok := ParseLevel("warning"); !ok || l != Warning {
		t.Fatal("level")
	}
}

func TestErrorsGroupAcrossReleases(t *testing.T) {
	first := strings.ReplaceAll(queryError("2026-12-04 10:00:00", "A-1"), "/srv/apps/shop/", "/srv/apps/shop/releases/20261204T090000Z-aaaaaaaaaaaa/")
	second := strings.ReplaceAll(queryError("2026-12-04 11:00:00", "B-2"), "/srv/apps/shop/", "/srv/apps/shop/releases/20261204T103000Z-bbbbbbbbbbbb/")
	groups := collect(t, first+second)
	if len(groups) != 1 || groups[0].Count != 2 || groups[0].Location != "app/Services/Orders.php:41" {
		t.Fatalf("%+v", groups)
	}
}
