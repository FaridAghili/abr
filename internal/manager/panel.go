package manager

import (
	"errors"
	"os"
	"strings"

	"abr/internal/config"
	"abr/internal/storage"
)

// SetPanelDomain saves the web panel's domain; empty disables it. The
// configuration check refuses a domain that an app already uses.
func (m Manager) SetPanelDomain(domain string, save bool) error {
	fn := func() error {
		c, err := config.Load(m.ConfigPath)
		if errors.Is(err, os.ErrNotExist) {
			c, err = config.Default(), nil
		}
		if err != nil {
			return err
		}
		c.Panel.Domain = strings.ToLower(strings.TrimSpace(domain))
		data, err := config.Encode(c)
		if err != nil || !save {
			return err
		}
		return storage.AtomicWrite(m.ConfigPath, data)
	}
	if save {
		return m.locked(fn)
	}
	return fn()
}
