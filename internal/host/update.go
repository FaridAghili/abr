package host

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"abr/internal/manager"
)

// Update refreshes shared host packages and tools; application deployments use
// their own commands and lockfiles.
func (h Host) Update() error {
	return h.locked(func() error {
		if err := h.requireShell(); err != nil {
			return err
		}
		if !h.DryRun {
			if _, err := h.nodeToolsDirectory(); err != nil {
				return fmt.Errorf("run abr setup before updating the server: %w", err)
			}
			if err := h.trustedDirectory(h.path("/usr/local/bin")); err != nil {
				return err
			}
			if err := h.trustedFile(h.path("/usr/local/bin/composer")); err != nil {
				return fmt.Errorf("Composer installation: %w", err)
			}
			// The panel stays quiet about failures while upgrades restart services.
			update := manager.ServerUpdate{Started: time.Now()}
			if err := h.recordServerUpdate(update); err != nil {
				return err
			}
			defer func() {
				update.Finished = time.Now()
				if err := h.recordServerUpdate(update); err != nil {
					h.note("! Could not record the server update's finish: %v", err)
				}
			}()
		}
		// Refresh upstream signing keys first: a rotated key fails apt-get update.
		repos := []aptRepository{nodeRepository}
		if _, err := os.Lstat(h.path("/etc/apt/sources.list.d/abr-redis.sources")); err == nil {
			repos = append(repos, redisRepository)
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := h.configureAPTRepositories(repos); err != nil {
			return err
		}
		for _, operation := range [][]string{
			{"-o", "APT::Update::Error-Mode=any", "update"},
			{"-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "full-upgrade", "-y"},
			{"autoremove", "-y"},
			{"autoclean", "-y"},
		} {
			args := append([]string{"-o", "DPkg::Lock::Timeout=120"}, operation...)
			if _, err := h.run("apt-get "+strings.Join(operation, " "), Command{Name: "apt-get", Args: args, Env: []string{"DEBIAN_FRONTEND=noninteractive"}, Stream: true}); err != nil {
				return err
			}
		}
		if err := h.installCaddy(); err != nil {
			return err
		}
		// Keep self-update's keys and backups separate from app repository auth.
		home := filepath.Join(h.Manager.StateDir, "composer-update")
		if !h.DryRun {
			if err := h.trustedAncestor(h.path(home)); err != nil {
				return err
			}
			if err := os.MkdirAll(h.path(home), 0700); err != nil {
				return err
			}
			if err := h.trustedDirectory(h.path(home)); err != nil {
				return err
			}
		}
		if _, err := h.run("composer self-update --stable --no-interaction", Command{
			Name: "/usr/local/bin/composer", Dir: "/",
			Args: []string{"--no-plugins", "--no-scripts", "--no-interaction", "self-update", "--stable"},
			Env:  []string{"COMPOSER_ALLOW_SUPERUSER=1", "COMPOSER_HOME=" + home}, Stream: true,
		}); err != nil {
			return err
		}
		if err := h.verifyNode(); err != nil {
			return err
		}
		if err := h.updateNodeTools(); err != nil {
			return err
		}
		if err := h.updateShell(); err != nil {
			return err
		}
		if err := h.refreshPanel(); err != nil {
			return fmt.Errorf("web panel: %w", err)
		}
		if h.DryRun {
			h.say("Server update preview complete; no commands executed or files changed")
		} else {
			h.say("Server update complete; apt packages (including Zsh), latest stable Caddy, Composer, global npm tools, Oh My Zsh and shell plugins updated")
		}
		return nil
	})
}

func (h Host) recordServerUpdate(u manager.ServerUpdate) error {
	data, err := json.Marshal(u)
	if err != nil {
		return err
	}
	return h.write(h.Manager.ServerUpdatePath(), data, 0600)
}
