package host

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"abr/internal/backup"
	"abr/internal/config"
	"abr/internal/storage"
)

func addSecondBackupApp(t *testing.T, h Host) {
	t.Helper()
	a := config.App{Name: "second", User: "abr-second", Directory: filepath.Join(h.AppsDir, "second"), Type: "nuxt", Domain: "second.localhost"}
	if err := os.MkdirAll(a.Directory, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Manager.Register(a, nil); err != nil {
		t.Fatal(err)
	}
}

func TestAppBackupSequentialVerifiedCleanupAndMerge(t *testing.T) {
	h, runner, output, cleanup := fullFixture(t, true)
	defer cleanup()
	addSecondBackupApp(t, h)
	runner.base.calls = nil
	directory := filepath.Dir(output)
	remote := t.TempDir()
	var received []string
	runner.onCommand = func(c Command) error {
		if c.Name == "systemctl" || c.Name == "pgrep" || c.Name == "redis-cli" {
			t.Fatal("online app backup touched shared services", c.Name, c.Args)
		}
		if c.Name == "runuser" && c.Dir == filepath.Join(h.AppsDir, "second") {
			if len(received) != 1 {
				t.Fatal("next app started before transfer")
			}
			files, _ := filepath.Glob(filepath.Join(directory, "app-*.tar.gz"))
			if len(files) != 0 {
				t.Fatal("previous app archive not cleaned before next app")
			}
		}
		return nil
	}
	h.Runner = backupSSHRunner{base: runner, ssh: func(c Command) ([]byte, error) {
		data, err := io.ReadAll(c.Stdin)
		if err != nil {
			return nil, err
		}
		f := c.Stdin.(*os.File)
		name := filepath.Base(f.Name())
		if !regexp.MustCompile(`^(app|second)-[0-9]{14}\.tar\.gz$`).MatchString(name) {
			t.Fatal("archive lacks compact app/timestamp filename", name)
		}
		path := filepath.Join(remote, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			return nil, err
		}
		m, stage := readFullArchive(t, path)
		if m.Scope != "app" || len(m.Apps) != 1 {
			t.Fatal("not a scoped app archive")
		}
		if _, ok := m.Files["redis/dump.rdb"]; ok {
			t.Fatal("included shared persistence")
		}
		if m.Apps[0].Name == "app" {
			if data, _ := os.ReadFile(filepath.Join(stage, "apps/app/storage/app/private/private.txt")); string(data) != "private fixture upload" {
				t.Fatal("private uploads missing")
			}
		}
		received = append(received, path)
		hash := sha256.Sum256(data)
		return []byte("ABR_BACKUP_OK " + hex.EncodeToString(hash[:]) + " " + name + " 0\n"), nil
	}}
	if err := h.BackupApps(nil, BackupOptions{All: true, OutputDir: directory, Remote: "backup@fixture", RemoteDir: "/srv/backups/abr"}); err != nil {
		t.Fatal(err)
	}
	if len(received) != 2 {
		t.Fatal("not all apps transferred")
	}
	files, _ := filepath.Glob(filepath.Join(directory, "*.tar.gz"))
	if len(files) != 0 {
		t.Fatal("local archives remain")
	}
	stages, _ := filepath.Glob(filepath.Join(h.Manager.StateDir, ".app-backup*"))
	if len(stages) != 0 {
		t.Fatal("staging data retained")
	}
	fresh := freshFullHost(t)
	fresh.DryRun = true
	if err := fresh.RestoreArchives(received, RestoreOptions{}); err != nil {
		t.Fatal("separate archives cannot be restored together", err)
	}
	if err := fresh.RestoreArchives([]string{received[0], received[0]}, RestoreOptions{}); err == nil {
		t.Fatal("duplicate app accepted")
	}
	if _, err := os.Stat(fresh.Manager.StateDir); !os.IsNotExist(err) {
		t.Fatal("preview created host state")
	}
	text := h.Output.(*bytes.Buffer).String()
	if strings.Contains(text, "private fixture key") || strings.Contains(text, "private SQL fixture") {
		t.Fatal("backup leaked private data")
	}
}

type backupSSHRunner struct {
	base Runner
	ssh  func(Command) ([]byte, error)
}

func (r backupSSHRunner) Run(c Command) ([]byte, error) {
	if c.Name == "ssh" || c.Name == "sshpass" {
		return r.ssh(c)
	}
	return r.base.Run(c)
}

func TestAppBackupFailedTransferRetainsArchiveAndStopsRun(t *testing.T) {
	for _, mode := range []string{"connection", "receipt"} {
		t.Run(mode, func(t *testing.T) {
			h, runner, output, cleanup := fullFixture(t, false)
			defer cleanup()
			addSecondBackupApp(t, h)
			runner.base.calls = nil
			h.Runner = backupSSHRunner{base: runner, ssh: func(c Command) ([]byte, error) {
				if mode == "connection" {
					return nil, errors.New("fixture SSH failure")
				}
				return []byte("ABR_BACKUP_OK wrong checksum\n"), nil
			}}
			err := h.BackupApps(nil, BackupOptions{All: true, OutputDir: filepath.Dir(output), Remote: "backup@fixture", RemoteDir: "/srv/backups/abr"})
			if err == nil || !strings.Contains(err.Error(), "local backup retained") {
				t.Fatal("failed transfer reported success", err)
			}
			files, _ := filepath.Glob(filepath.Join(filepath.Dir(output), "*.tar.gz"))
			if len(files) != 1 {
				t.Fatal("failed transfer deleted archive or proceeded to next app")
			}
			readFullArchive(t, files[0])
			for _, c := range runner.base.calls {
				if c.Dir == filepath.Join(h.AppsDir, "second") {
					t.Fatal("continued after failed transfer")
				}
			}
		})
	}
}

func TestAppBackupUploadsArchivesLeftByFailedTransfers(t *testing.T) {
	h, runner, output, cleanup := fullFixture(t, false)
	defer cleanup()
	directory := filepath.Dir(output)
	fail := true
	var received []string
	h.Runner = backupSSHRunner{base: runner, ssh: func(c Command) ([]byte, error) {
		if fail {
			return nil, errors.New("fixture SSH failure")
		}
		data, err := io.ReadAll(c.Stdin)
		if err != nil {
			return nil, err
		}
		name := filepath.Base(c.Stdin.(*os.File).Name())
		received = append(received, name)
		hash := sha256.Sum256(data)
		return []byte("ABR_BACKUP_OK " + hex.EncodeToString(hash[:]) + " " + name + " 0\n"), nil
	}}
	o := BackupOptions{All: true, OutputDir: directory, Remote: "backup@fixture", RemoteDir: "/srv/backups/abr"}
	if err := h.BackupApps(nil, o); err == nil || !strings.Contains(err.Error(), "local backup retained") {
		t.Fatal("failed transfer reported success", err)
	}
	retained, _ := filepath.Glob(filepath.Join(directory, "app-*.tar.gz"))
	// Another app's archive and unrelated files are never uploaded or removed.
	other := filepath.Join(directory, "other-20200101000000.tar.gz")
	if err := os.WriteFile(other, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	fail = false
	if err := h.BackupApps(nil, o); err != nil {
		t.Fatal(err)
	}
	if len(retained) != 1 || len(received) != 2 || received[0] != filepath.Base(retained[0]) || received[1] <= received[0] {
		t.Fatalf("retained archive not uploaded first: %v %v", retained, received)
	}
	if files, _ := filepath.Glob(filepath.Join(directory, "app-*.tar.gz")); len(files) != 0 {
		t.Fatal("local archives remain after verified transfer", files)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("another app's archive was touched")
	}
	if !strings.Contains(h.Output.(*bytes.Buffer).String(), "Transferred earlier local backup") {
		t.Fatal("upload of retained archive not reported")
	}
}

func TestBackupDestinationPasswordPrivateAndSSHDescriptor(t *testing.T) {
	h, runner, output, cleanup := fullFixture(t, false)
	defer cleanup()
	d := backup.Destination{Host: "192.0.2.10", User: "backup", Directory: "/srv/backups/abr", Port: 2222, Auth: "password", Password: "fixture SSH secret"}
	if err := h.ConfigureBackup(d, ""); err != nil {
		t.Fatal(err)
	}
	saved, err := h.loadBackupDestination()
	if err != nil || saved != d {
		t.Fatal("lost private destination settings", err)
	}
	info, err := os.Stat(h.backupDestinationPath())
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("destination not private", err)
	}
	called := false
	h.Runner = backupSSHRunner{base: runner, ssh: func(c Command) ([]byte, error) {
		called = true
		if c.Name != "sshpass" || !slices.Contains(c.Args, "2222") || len(c.ExtraFiles) != 1 || !c.Private {
			t.Fatal("password not passed through private descriptor")
		}
		if strings.Contains(strings.Join(c.Args, " "), d.Password) || strings.Contains(strings.Join(c.Env, " "), d.Password) {
			t.Fatal("password in process arguments/environment")
		}
		data, err := io.ReadAll(c.ExtraFiles[0])
		if err != nil || string(data) != d.Password+"\n" {
			t.Fatal("password descriptor invalid", err)
		}
		return []byte("ABR_DESTINATION_OK\n"), nil
	}}
	if err := h.TestBackupDestination(); err != nil {
		t.Fatal(err)
	}
	if !called || strings.Contains(h.Output.(*bytes.Buffer).String(), d.Password) {
		t.Fatal("connection untested or secret logged")
	}
	files, _ := filepath.Glob(filepath.Join(h.Manager.StateDir, ".ssh-password-*"))
	if len(files) != 0 {
		t.Fatal("temporary password retained")
	}
	// --local keeps the archive here even though a backup server is saved.
	called = false
	local := filepath.Dir(output)
	if err := (BackupOptions{Local: true, Transfer: true}).Validate([]string{"app"}); err == nil {
		t.Fatal("--local combined with --transfer")
	}
	if err := h.BackupApps([]string{"app"}, BackupOptions{Local: true, OutputDir: local}); err != nil {
		t.Fatal(err)
	}
	if archives, _ := filepath.Glob(filepath.Join(local, "app-*.tar.gz")); called || len(archives) != 1 {
		t.Fatal("local backup transferred or not kept", called, archives)
	}
}

func TestAppBackupPreviewNoWritesOrCommands(t *testing.T) {
	h, runner, output, cleanup := fullFixture(t, false)
	defer cleanup()
	runner.base.calls = nil
	h.DryRun = true
	if err := h.BackupApps(nil, BackupOptions{All: true, OutputDir: filepath.Dir(output), Remote: "backup@fixture", RemoteDir: "/srv/backups/abr"}); err != nil {
		t.Fatal(err)
	}
	if len(runner.base.calls) != 0 {
		t.Fatal("preview executed host commands")
	}
	if _, err := os.Stat(filepath.Dir(output)); !os.IsNotExist(err) {
		t.Fatal("preview created output directory")
	}
	if err := h.BackupApps([]string{"missing"}, BackupOptions{OutputDir: filepath.Dir(output)}); err == nil {
		t.Fatal("unknown app accepted")
	}
	if err := h.BackupApps([]string{"app", "app"}, BackupOptions{OutputDir: filepath.Dir(output)}); err == nil {
		t.Fatal("duplicate app accepted")
	}
}

func TestAppBackupRejectsManagedOutputAndIncompleteCapture(t *testing.T) {
	h, runner, output, cleanup := fullFixture(t, false)
	defer cleanup()
	if err := h.BackupApps(nil, BackupOptions{All: true, OutputDir: filepath.Join(h.Manager.StateDir, "backups")}); err == nil {
		t.Fatal("managed output accepted")
	}
	runner.failDump = true
	if err := h.BackupApps(nil, BackupOptions{All: true, OutputDir: filepath.Dir(output)}); err == nil {
		t.Fatal("failed capture reported success")
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(output), "*.tar.gz"))
	if len(files) != 0 {
		t.Fatal("incomplete archive published")
	}
}

func TestRestoreUsesNewestSharedFilesFromAppBackups(t *testing.T) {
	h, _, output, cleanup := fullFixture(t, false)
	defer cleanup()
	addSecondBackupApp(t, h)
	// Groups name other apps, so app backups leave them to the target server.
	if err := h.Manager.CreateGroup("shop", []string{"second", "app"}, true); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Dir(output)
	if err := h.BackupApps([]string{"app"}, BackupOptions{OutputDir: directory}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.TemplatesDir, "php-cli.ini.tmpl"), []byte("; edited shared setting\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.BackupApps([]string{"second"}, BackupOptions{OutputDir: directory}); err != nil {
		t.Fatal(err)
	}
	older, _ := filepath.Glob(filepath.Join(directory, "app-*.tar.gz"))
	newer, _ := filepath.Glob(filepath.Join(directory, "second-*.tar.gz"))
	if len(older) != 1 || len(newer) != 1 {
		t.Fatal("app archives missing")
	}
	fresh := freshFullHost(t)
	fresh.DryRun = true
	if err := fresh.RestoreArchives([]string{older[0], newer[0]}, RestoreOptions{}); err != nil {
		t.Fatal("app backups from different times cannot be restored together", err)
	}
	// Scheduled backups are taken at different times: the newest shared files win in either order.
	for _, order := range [][]string{{older[0], newer[0]}, {newer[0], older[0]}} {
		parent, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		stage := filepath.Join(parent, "restore")
		if err := os.Mkdir(stage, 0700); err != nil {
			t.Fatal(err)
		}
		var m backup.Manifest
		for _, file := range order {
			if err := fresh.extractRestoreArchive(file, stage, &m); err != nil {
				t.Fatal(err)
			}
		}
		if data, err := os.ReadFile(filepath.Join(stage, "templates/php-cli.ini.tmpl")); err != nil || string(data) != "; edited shared setting\n" {
			t.Fatal("older shared file won", string(data), err)
		}
		if err := fresh.validateFullBackup(m, stage); err != nil || len(m.Apps) != 2 {
			t.Fatal("merged backup invalid", err)
		}
	}
}

func TestAppBackupWritesWithoutHostLockAndRefusesReplacedUploads(t *testing.T) {
	h, _, output, cleanup := fullFixture(t, false)
	defer cleanup()
	directory := filepath.Dir(output)
	c, err := config.Load(h.Manager.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	uploads := filepath.Join(h.path(c.Apps[0].Directory), "storage/app")
	if _, err := os.Stat(filepath.Join(uploads, "private/private.txt")); err != nil {
		t.Fatal("fixture uploads missing", err)
	}
	writes := 0
	h.backupWritten = func() {
		writes++
		// Other abr commands can take the host lock while the archive is packed.
		if err := storage.WithLockWait(filepath.Join(h.Manager.StateDir, "host.lock"), 100*time.Millisecond, func() error { return nil }); err != nil {
			t.Fatal("host lock held while writing the archive:", err)
		}
	}
	if err := h.BackupApps([]string{c.Apps[0].Name}, BackupOptions{OutputDir: directory}); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(directory, c.Apps[0].Name+"-*.tar.gz"))
	if writes != 1 || len(files) != 1 {
		t.Fatal("archive not published", writes, files)
	}
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}

	// A restore or purge meanwhile replaces the uploads that were being read.
	h.backupWritten = func() {
		if err := os.Rename(uploads, uploads+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(uploads, 0750); err != nil {
			t.Fatal(err)
		}
	}
	err = h.BackupApps([]string{c.Apps[0].Name}, BackupOptions{OutputDir: directory})
	if err == nil || !strings.Contains(err.Error(), "uploads were replaced during the backup; archive not published") {
		t.Fatal("replaced uploads not refused:", err)
	}
	if files, _ := filepath.Glob(filepath.Join(directory, "*")); len(files) != 0 {
		t.Fatal("partial archive left behind", files)
	}
	if stages, _ := filepath.Glob(filepath.Join(h.path(h.Manager.StateDir), ".app-backup*")); len(stages) != 0 {
		t.Fatal("staging data retained", stages)
	}
}
