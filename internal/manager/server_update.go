package manager

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ServerUpdate records when the last server update ran. Package upgrades
// restart PHP, MySQL and Redis, so apps' services and logs report failures
// that are not the apps' own; the panel does not alert about them.
type ServerUpdate struct {
	Started  time.Time
	Finished time.Time `json:",omitempty"`
}

// ServerUpdateQuiet is how long after a server update failures are still
// attributed to it, while restarted services settle and error checks catch up.
const ServerUpdateQuiet = 15 * time.Minute

// serverUpdateStale ends the window of an update that never recorded its
// finish, such as one whose process was killed.
const serverUpdateStale = 2 * time.Hour

func (m Manager) ServerUpdatePath() string {
	return filepath.Join(m.StateDir, "server-update.json")
}

// LastServerUpdate reads the last server update; zero when none ran.
func (m Manager) LastServerUpdate() (ServerUpdate, error) {
	data, err := os.ReadFile(m.ServerUpdatePath())
	if errors.Is(err, os.ErrNotExist) {
		return ServerUpdate{}, nil
	}
	if err != nil {
		return ServerUpdate{}, err
	}
	var u ServerUpdate
	err = json.Unmarshal(data, &u)
	return u, err
}

// Covers reports whether t falls during the update or its quiet period.
func (u ServerUpdate) Covers(t time.Time) bool {
	if u.Started.IsZero() || t.Before(u.Started) {
		return false
	}
	end := u.Finished
	if end.IsZero() || end.Before(u.Started) {
		end = u.Started.Add(serverUpdateStale)
	}
	return !t.After(end.Add(ServerUpdateQuiet))
}
