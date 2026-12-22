package host

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"abr/internal/config"
	"abr/internal/services"
)

func (h Host) installComposer() error {
	h.say("Install latest stable Composer with official SHA256 verification")
	if h.DryRun {
		return nil
	}
	metadata, err := fetch("https://getcomposer.org/versions", 1<<20)
	if err != nil {
		return err
	}
	var versions struct {
		Stable []struct {
			Version string `json:"version"`
			Path    string `json:"path"`
			MinPHP  int    `json:"min-php"`
		} `json:"stable"`
	}
	if err := json.Unmarshal(metadata, &versions); err != nil {
		return err
	}
	if len(versions.Stable) == 0 {
		return fmt.Errorf("Composer has no stable release")
	}
	v := versions.Stable[0]
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(v.Version) || v.Path != "/download/"+v.Version+"/composer.phar" || v.MinPHP > 80500 {
		return fmt.Errorf("unsupported Composer release metadata")
	}
	url := "https://getcomposer.org" + v.Path
	digest, err := fetch(url+".sha256sum", 1024)
	if err != nil {
		return err
	}
	phar, err := fetch(url, 16<<20)
	if err != nil {
		return err
	}
	if err := verifySHA256(phar, string(digest)); err != nil {
		return fmt.Errorf("Composer: %w", err)
	}
	if err := h.write("/usr/local/bin/composer", phar, 0755); err != nil {
		return err
	}
	_, err = h.unprivileged("_apt", "/nonexistent", "/", nil, false, "/usr/local/bin/composer", "--no-plugins", "--no-scripts", "--version", "--no-ansi")
	return err
}

func verifySHA256(data []byte, digest string) error {
	fields := strings.Fields(digest)
	sum := sha256.Sum256(data)
	if len(fields) == 0 || fields[0] != hex.EncodeToString(sum[:]) {
		return fmt.Errorf("SHA256 missing or mismatched")
	}
	return nil
}

func (h Host) installNPM(images bool) error {
	if err := h.verifyNode(); err != nil {
		return err
	}
	return h.installNodeTools(images)
}

func (h Host) verifyNode() error {
	out, err := h.run("Verify Node "+NodeMajor, Command{Name: "/usr/bin/node", Args: []string{"-p", "process.versions.node"}, Private: true})
	if err != nil {
		return err
	}
	if !h.DryRun && !strings.HasPrefix(strings.TrimSpace(string(out)), NodeMajor+".") {
		return fmt.Errorf("Node %s is required", NodeMajor)
	}
	return nil
}

// redisMaxMemory leaves most RAM to MySQL, PHP and Node: 20% of the server's
// memory, and never less than 256 MiB.
func redisMaxMemory(memory uint64) uint64 {
	return max(memory/5, 256<<20)
}

// mysqlBufferPool sizes InnoDB's buffer pool at 25% of the server's memory,
// never less than 256 MiB, in whole 128 MiB chunks as InnoDB allocates them.
// A fixed small pool makes every app's queries read from disk on a large host.
func mysqlBufferPool(memory uint64) uint64 {
	const chunk = 128 << 20
	return max(memory/4/chunk*chunk, 256<<20)
}

// fpmMaxProcesses bounds the PHP-FPM workers of all apps together: one per
// 320 MiB of RAM, so busy workers leave room for the databases and app services.
func fpmMaxProcesses(memory uint64) int {
	return int(max(memory/(320<<20), 8))
}

const redisServiceDropIn = "/etc/systemd/system/redis-server.service.d/abr-supervised.conf"

// secureRedisDirectory adopts /etc/redis before root writes into it. The Redis
// packages hand it back to redis:redis 2770 on every upgrade, so each write
// adopts it again rather than trusting what setup left. It first checks that
// /etc cannot be replaced and the directory itself is not a symlink, and never
// recurses into its contents.
func (h Host) secureRedisDirectory() error {
	if !h.DryRun {
		dir := h.path("/etc/redis")
		if err := h.trustedDirectory(filepath.Dir(dir)); err != nil {
			return err
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("Redis configuration directory must be a directory without symlinks: %s", dir)
		}
	}
	if err := h.command("chown", "--no-dereference", "root:redis", "/etc/redis"); err != nil {
		return err
	}
	return h.command("chmod", "0750", "/etc/redis")
}

func (h Host) configureRedis() (result error) {
	const include = "include /etc/redis/abr.conf"
	path := "/etc/redis/redis.conf"
	if err := h.secureRedisDirectory(); err != nil {
		return err
	}
	if !h.DryRun {
		// Check after adopting the directory so redis cannot replace the file
		// between this check and the read. A symlink could expose root secrets
		// when the old contents are saved with the service-readable group.
		info, err := os.Lstat(h.path(path))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Redis configuration must be a regular file without symlinks: %s", path)
		}
	}
	old, err := h.read(path)
	if err != nil && !h.DryRun {
		return err
	}
	// Redis must build its AOF from the live dataset before an AOF-enabled restart.
	// Merely changing appendonly in the file can discard an existing RDB dataset.
	policy, err := os.ReadFile(filepath.Join(h.TemplatesDir, "redis-hardening.conf.tmpl"))
	if err != nil && !h.DryRun {
		return err
	}
	// Install before the first start: a redis.conf kept from Ubuntu's package
	// daemonizes, which the packages.redis.io unit treats as a failed start.
	if err := h.setupConfig("redis.service.conf.tmpl", redisServiceDropIn, func() error {
		return h.command("systemctl", "daemon-reload")
	}); err != nil {
		return errors.Join(err, h.command("systemctl", "daemon-reload"))
	}
	// Record the server password first: a nopass default user accepts any
	// password, so the commands below work before and after it applies.
	if !h.DryRun {
		if _, err := h.ensureRedisAdmin(); err != nil {
			return err
		}
	}
	if h.DryRun || hasDirective(policy, "appendonly yes") {
		if err := h.command("systemctl", "enable", "--now", "redis-server"); err != nil {
			return err
		}
		if err := h.prepareRedisAOF(); err != nil {
			return err
		}
	}
	// Redis refuses to start without its ACL file, so it exists before the
	// configuration that names it. Registered apps get their accounts now.
	if err := h.prepareRedisAccounts(); err != nil {
		return err
	}
	// Restore the packaged file only while the new configuration is unproven.
	// Once Redis runs with it, a failure to update an app must not restart
	// Redis again or drop the authentication other apps already use.
	configured := false
	defer func() {
		if result != nil && !h.DryRun && !configured {
			result = errors.Join(result, h.write(path, old, 0640), h.command("chown", "root:redis", path), h.command("systemctl", "restart", "redis-server"))
		}
	}()
	values := map[string]string{}
	if !h.DryRun {
		memory, err := h.totalMemory()
		if err != nil {
			return err
		}
		values["MaxMemory"] = fmt.Sprintf("%dmb", redisMaxMemory(memory)>>20)
	}
	if err := h.setupTemplate("redis-hardening.conf.tmpl", "/etc/redis/abr.conf", values, func() error {
		if !hasDirective(old, include) {
			if err := h.write(path, append(append([]byte(nil), old...), []byte("\n# Abr local Redis configuration\n"+include+"\n")...), 0640); err != nil {
				return err
			}
			// The packaged config belongs to redis; atomic replacement creates a
			// root-owned file, so restore its service-readable group explicitly.
			if err := h.command("chown", "root:redis", path); err != nil {
				return err
			}
		}
		if err := h.command("systemctl", "enable", "--now", "redis-server"); err != nil {
			return err
		}
		if err := h.command("systemctl", "restart", "redis-server"); err != nil {
			return err
		}
		out, err := h.redis("Verify local protected Redis", "CONFIG", "GET", "bind", "protected-mode")
		if err != nil {
			return err
		}
		if !h.DryRun && (!strings.Contains(string(out), "127.0.0.1 -::1") || !strings.Contains(string(out), "yes")) {
			return fmt.Errorf("Redis loopback/protected-mode settings could not be verified")
		}
		return nil
	}); err != nil {
		return err
	}
	configured = true
	if h.DryRun {
		h.say("Would give every registered Laravel app its own Redis user and restart the running ones with it")
		return nil
	}
	if err := h.applyRedisAccess(); err != nil {
		return fmt.Errorf("apply Redis accounts: %w", err)
	}
	h.say("Redis requires authentication: apps use their own users; the server password is in %s", h.redisAdminPath())
	return nil
}

// prepareRedisAccounts records an account for every registered Laravel app
// and writes the ACL file the next Redis start loads.
func (h Host) prepareRedisAccounts() error {
	if h.DryRun {
		h.say("Would write %s with the administrator and one user per Laravel app", redisACLPath)
		return nil
	}
	c, err := config.Load(h.Manager.ConfigPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, a := range c.Apps {
		if a.Type != "laravel" {
			continue
		}
		if _, err := h.readRedisAccess(a.Name); os.IsNotExist(err) {
			access := redisAccess{App: a.Name, User: redisUser(a.Name)}
			if access.Password, err = redisSecret(); err != nil {
				return err
			}
			data, _ := json.MarshalIndent(access, "", "  ")
			if err := h.write(h.redisAccessPath(a.Name), append(data, '\n'), 0600); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return h.writeRedisACL()
}

// heicSample is a 16x16 red HEIC photo encoded by Apple's HEVC encoder.
const heicSample = "AAAAJGZ0eXBoZWljAAAAAG1pZjFNaVBybWlhZk1pSEJoZWljAAABhm1ldGEAAAAAAAAAIWhkbHIAAAAAAAAAAHBpY3QAAAAAAAAAAAAAAAAAAAAAJGRpbmYAAAAcZHJlZgAAAAAAAAABAAAADHVybCAAAAABAAAADnBpdG0AAAAAAAEAAAAjaWluZgAAAAAAAQAAABVpbmZlAgAAAAABAABodmMxAAAAAOZpcHJwAAAAxWlwY28AAAATY29scm5jbHgAAgACAAaAAAAADGNsbGkAywBAAAAAFGlzcGUAAAAAAAAAEAAAABAAAAAJaXJvdAAAAAAQcGl4aQAAAAADCAgIAAAAcWh2Y0MBA3AAAACwAAAAAAAe8AD8/fj4AAALA6AAAQAXQAEMAf//A3AAAAMAsAAAAwAAAwAecCShAAEAI0IBAQNwAAADALAAAAMAAAMAHqAUIEHAkwziHuRZVNwICBgCogABAAlEAcBnLIQFMkAAAAAZaXBtYQAAAAAAAAABAAEGgQIDBYaEAAAAHmlsb2MAAAAARAAAAQABAAAAAQAAAboAAAA6AAAAAW1kYXQAAAAAAAAASgAAADYoAa+i7vcKH//jm7/7VbC9tZCmr/aw7LuU5/oMEswobnRvMonmkXuJE9/IGa0OM3VVIEVC3uA="

// Test actual SVG and HEIC conversions, rather than merely listing a codec:
// ImageMagick lists HEIC even when libheif has no HEVC decoder plugin.
// Keep ImageMagick's packaged limits and disabled unsafe coders intact.
func (h Host) verifyPHP() error {
	code := `if (PHP_MAJOR_VERSION !== 8 || PHP_MINOR_VERSION !== 5) { fwrite(STDERR, "PHP 8.5 required\n"); exit(1); }
foreach (["bcmath","curl","gd","imagick","intl","mbstring","pdo_mysql","redis","xml","zip","pcntl","excimer"] as $ext) {
    if (!extension_loaded($ext)) { fwrite(STDERR, "Missing extension: $ext\n"); exit(1); }
}
$image = new Imagick();
$image->readImageBlob('<svg xmlns="http://www.w3.org/2000/svg" width="8" height="8"><rect width="8" height="8" fill="red"/></svg>');
$image->setImageFormat("png");
if (!str_starts_with($image->getImageBlob(), "\x89PNG\r\n\x1a\n")) { exit(1); }
$photo = new Imagick();
$photo->readImageBlob(base64_decode("` + heicSample + `"));
$photo->setImageFormat("jpeg");
if ($photo->getImageWidth() !== 16 || !str_starts_with($photo->getImageBlob(), "\xff\xd8")) { fwrite(STDERR, "Imagick cannot decode HEIC\n"); exit(1); }
echo "PHP 8.5 extensions and Imagick SVG and HEIC conversion verified\n";`
	_, err := h.unprivileged("_apt", "/nonexistent", "/", nil, false, "/usr/bin/php"+services.PHPVersion, "-r", code)
	return err
}

func (h Host) configurePHP() error {
	base := "/etc/php/" + services.PHPVersion
	if err := h.setupConfig("php-cli.ini.tmpl", filepath.Join(base, "cli/conf.d/99-abr.ini"), h.verifyPHP); err != nil {
		return err
	}
	reloadFPM := func() error {
		if err := h.command("/usr/sbin/php-fpm"+services.PHPVersion, "--test"); err != nil {
			return err
		}
		return h.command("systemctl", "reload", "php"+services.PHPVersion+"-fpm")
	}
	if err := h.setupConfig("php-fpm.ini.tmpl", filepath.Join(base, "fpm/conf.d/99-abr.ini"), reloadFPM); err != nil {
		return err
	}
	// FPM's [global] options are read from its included pool files too; app
	// pools are named abr-NAME.conf, so this name never collides with one.
	values := map[string]int{}
	if !h.DryRun {
		memory, err := h.totalMemory()
		if err != nil {
			return err
		}
		values["MaxProcesses"] = fpmMaxProcesses(memory)
	}
	if err := h.setupTemplate("php-fpm-global.conf.tmpl", filepath.Join(base, "fpm/pool.d/00-abr-global.conf"), values, reloadFPM); err != nil {
		return err
	}
	// A reload keeps the original master process's privilege settings. Restart
	// after applying the drop-in so every pool worker inherits no_new_privs.
	err := h.setupConfig("php-fpm.service.conf.tmpl", "/etc/systemd/system/php"+services.PHPVersion+"-fpm.service.d/abr-security.conf", func() error {
		if err := h.command("systemctl", "daemon-reload"); err != nil {
			return err
		}
		return h.command("systemctl", "restart", "php"+services.PHPVersion+"-fpm")
	})
	if err != nil && !h.DryRun {
		return errors.Join(err, h.command("systemctl", "daemon-reload"), h.command("systemctl", "restart", "php"+services.PHPVersion+"-fpm"))
	}
	return err
}

func requireSetupTemplates(source fs.FS) error {
	for _, name := range []string{"hostname.cfg.tmpl", "caddy-default.caddy.tmpl", "caddy-site.caddy.tmpl", "caddy-maintenance.caddy.tmpl", "caddy-admin.service.conf.tmpl", "nuxt.service.tmpl", "octane.service.tmpl", "php-fpm-pool.conf.tmpl", "queue-worker.service.tmpl", "scheduler.service.tmpl", "scheduler.timer.tmpl", "nightwatch.service.tmpl", "inertia-ssr.service.tmpl", "reverb.service.tmpl", "php-cli.ini.tmpl", "php-fpm.ini.tmpl", "php-fpm-global.conf.tmpl", "php-fpm.service.conf.tmpl", "ssh-hardening.conf.tmpl", "mysql-hardening.cnf.tmpl", "redis-hardening.conf.tmpl", "redis.service.conf.tmpl", "automatic-updates.conf.tmpl", "backup.service.tmpl", "backup.timer.tmpl", "swapfile.swap.tmpl", "swap-sysctl.conf.tmpl", "zshrc.tmpl", "panel.service.tmpl", "panel.caddy.tmpl", "panel-fail2ban-jail.conf.tmpl", "panel-fail2ban-filter.conf.tmpl"} {
		if info, err := fs.Stat(source, name); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("missing embedded template %s", name)
		}
	}
	return nil
}

// Ignore commented imports and normalize spacing when recognizing directives.
func hasDirective(data []byte, directive string) bool {
	for _, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		if strings.Join(strings.Fields(line), " ") == directive {
			return true
		}
	}
	return false
}

func (h Host) configureCaddyImport() error {
	const path = "/etc/caddy/Caddyfile"
	const directive = "import /etc/caddy/abr.d/abr-*.caddy"
	old, err := h.read(path)
	if err != nil && !h.DryRun {
		return err
	}
	// Replace the known packaged welcome page, preserving custom Caddy configurations.
	lines := []string{}
	for _, line := range strings.Split(string(old), "\n") {
		line, _, _ = strings.Cut(line, "#")
		if strings.Join(strings.Fields(line), " ") != directive {
			lines = append(lines, line)
		}
	}
	packaged := strings.Join(strings.Fields(strings.Join(lines, " ")), " ") == ":80 { root * /usr/share/caddy file_server }"
	changed := packaged || !hasDirective(old, directive)
	if changed {
		base := old
		if packaged {
			base, err = os.ReadFile(filepath.Join(h.TemplatesDir, "caddy-default.caddy.tmpl"))
			if err != nil {
				return err
			}
		}
		data := append(append([]byte(nil), base...), []byte("\n# Abr application configuration\n"+directive+"\n")...)
		if err := h.write(path, data, 0644); err != nil {
			return err
		}
	}
	if err := h.formatCaddy(path); err != nil {
		if !h.DryRun {
			return errors.Join(err, h.write(path, old, 0644))
		}
		return err
	}
	if err := h.command("caddy", "validate", "--config", path, "--adapter", "caddyfile"); err != nil {
		if !h.DryRun {
			return errors.Join(err, h.write(path, old, 0644))
		}
		return err
	}
	return nil
}

func (h Host) formatCaddy(path string) error {
	if !h.DryRun {
		if err := h.trustedFile(h.path(path)); err != nil {
			return err
		}
	}
	return h.command("caddy", "fmt", "--overwrite", path)
}

// App users must not be able to reconfigure every site through the default
// unauthenticated loopback API. The packaged service can use a private socket.
func (h Host) configureCaddyAdmin() error {
	const address = "unix//var/lib/caddy/abr-admin.sock"
	out, err := h.run("Check Caddy administration endpoint", Command{Name: "caddy", Args: []string{"adapt", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"}, Env: []string{"CADDY_ADMIN=" + address}, Private: true})
	if err != nil {
		return err
	}
	if !h.DryRun {
		var settings struct {
			Admin *struct {
				Listen   string
				Disabled bool
			}
		}
		if err := json.Unmarshal(out, &settings); err != nil {
			return err
		}
		if settings.Admin != nil && (settings.Admin.Disabled || (settings.Admin.Listen != "" && settings.Admin.Listen != address)) {
			return fmt.Errorf("Caddyfile overrides the private admin socket; remove its admin option before setup")
		}
	}
	err = h.setupConfig("caddy-admin.service.conf.tmpl", "/etc/systemd/system/caddy.service.d/abr-admin.conf", func() error {
		if err := h.command("systemctl", "daemon-reload"); err != nil {
			return err
		}
		return h.command("systemctl", "restart", "caddy")
	})
	if err != nil && !h.DryRun {
		return errors.Join(err, h.command("systemctl", "daemon-reload"), h.command("systemctl", "restart", "caddy"))
	}
	return err
}

// Do not stop Redis if a conversion/rewrite fails or has not finished.
func (h Host) prepareRedisAOF() error {
	out, err := h.redis("Enable Redis AOF on the live dataset before restart", "--raw", "CONFIG", "SET", "appendonly", "yes")
	if err != nil {
		return err
	}
	if h.DryRun {
		return nil
	}
	if strings.TrimSpace(string(out)) != "OK" {
		return fmt.Errorf("Redis refused live AOF activation; no restart attempted")
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		out, err := h.redis("Wait for durable Redis AOF conversion", "--raw", "INFO", "persistence")
		if err != nil {
			return err
		}
		values := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
			if ok {
				values[key] = value
			}
		}
		if values["aof_enabled"] != "1" || values["aof_last_bgrewrite_status"] != "ok" || values["aof_last_write_status"] != "ok" {
			return fmt.Errorf("Redis AOF persistence is not healthy; no restart attempted")
		}
		if values["aof_rewrite_in_progress"] == "0" && values["aof_rewrite_scheduled"] == "0" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Redis AOF conversion is still running; retry setup after it finishes; no restart attempted")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
