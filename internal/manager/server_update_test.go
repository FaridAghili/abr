package manager

import (
	"os"
	"testing"
	"time"
)

func TestServerUpdateCoversItsRunAndQuietPeriod(t *testing.T) {
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	finished := ServerUpdate{Started: start, Finished: start.Add(10 * time.Minute)}
	unfinished := ServerUpdate{Started: start}
	for _, c := range []struct {
		u    ServerUpdate
		at   time.Duration
		want bool
	}{
		{finished, -time.Second, false},
		{finished, 0, true},
		{finished, 10*time.Minute + ServerUpdateQuiet, true},
		{finished, 10*time.Minute + ServerUpdateQuiet + time.Second, false},
		{unfinished, time.Hour, true},
		{unfinished, serverUpdateStale + ServerUpdateQuiet + time.Second, false},
		{ServerUpdate{}, 0, false},
	} {
		if got := c.u.Covers(start.Add(c.at)); got != c.want {
			t.Errorf("%+v covers +%v = %v; want %v", c.u, c.at, got, c.want)
		}
	}
	m := Manager{StateDir: t.TempDir()}
	if u, err := m.LastServerUpdate(); err != nil || !u.Started.IsZero() {
		t.Fatalf("no update recorded: %+v %v", u, err)
	}
	if err := os.WriteFile(m.ServerUpdatePath(), []byte(`{"Started":"2026-12-15T10:00:00Z"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if u, err := m.LastServerUpdate(); err != nil || !u.Started.Equal(start) || !u.Finished.IsZero() {
		t.Fatalf("recorded update: %+v %v", u, err)
	}
}
