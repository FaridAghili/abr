package host

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"abr"
	"abr/internal/config"
	"abr/internal/services"
)

const DefaultRoadRunnerVersion = "latest"

// NodeMajor is the shared Node.js LTS line installed from NodeSource.
const NodeMajor = "26"

type aptRepository struct{ name, keyURL, origin, source, packages string }

var (
	nodeRepository  = aptRepository{"node", "https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key", "deb.nodesource.com", "Types: deb\nURIs: https://deb.nodesource.com/node_" + NodeMajor + ".x\nSuites: nodistro\nComponents: main\nArchitectures: amd64\n", "nodejs"}
	redisRepository = aptRepository{"redis", "https://packages.redis.io/keys/deb", "packages.redis.io", "Types: deb\nURIs: https://packages.redis.io/deb\nSuites: resolute\nComponents: main\nArchitectures: amd64\n", "redis redis-server redis-tools redis-sentinel"}
)

type SetupOptions struct {
	Hostname                      string
	RoadRunnerVersion             string
	SSHPort                       int // Zero discovers ports from the effective sshd configuration.
	AdminUser                     string
	NoFirewall, NoRedis, NoImages bool
	// PanelDomain enables the web panel at this domain; empty leaves it as it is.
	PanelDomain string `json:",omitempty"`
}

func (h Host) Setup(o SetupOptions) error {
	if err := config.ValidateHostname(o.Hostname); err != nil {
		return fmt.Errorf("VPS name: %w", err)
	}
	if o.RoadRunnerVersion != "latest" && !roadRunnerVersionPattern.MatchString(o.RoadRunnerVersion) {
		return fmt.Errorf("invalid RoadRunner version")
	}
	if o.SSHPort < 0 || o.SSHPort > 65535 {
		return fmt.Errorf("invalid SSH port")
	}
	return h.lockedServer(func() error {
		templates, err := abr.TemplateFS()
		if err != nil {
			return err
		}
		if !h.DryRun {
			// Check bundled defaults before making package changes.
			if err := requireSetupTemplates(templates); err != nil {
				return err
			}
		}
		admin, err := h.sshPreflight(o.AdminUser)
		if err != nil {
			return err
		}
		// A repeated setup must not stop on a key that rotated since the last run.
		if err := h.refreshAPTRepositories(); err != nil {
			return err
		}
		if err := h.command("apt-get", "-o", "APT::Update::Error-Mode=any", "update"); err != nil {
			return err
		}
		if err := h.removeSnapd(); err != nil {
			return err
		}
		packages := []string{"install", "-y", "ca-certificates", "curl", "gnupg", "git", "zsh", "unzip", "xz-utils", "brotli", "acl", "build-essential", "openssh-server", "ufw", "fail2ban", "unattended-upgrades", "mysql-server", "ncdu", "nano", "libmagickcore-7.q16-10-extra", "libheif-plugin-libde265", "librsvg2-bin"}
		for _, extension := range []string{"cli", "fpm", "bcmath", "curl", "gd", "imagick", "intl", "mbstring", "mysql", "redis", "xml", "zip", "excimer"} {
			packages = append(packages, "php"+services.PHPVersion+"-"+extension)
		}
		if !o.NoImages {
			packages = append(packages, "imagemagick-7.q16", "gifsicle", "jpegoptim", "libavif-bin", "optipng", "pngquant", "webp")
		}
		if _, err := h.run("Install shared Ubuntu packages: "+strings.Join(packages[2:], ", "), Command{Name: "apt-get", Args: append([]string{"-o", "DPkg::Lock::Timeout=120"}, packages...), Env: []string{"DEBIAN_FRONTEND=noninteractive"}}); err != nil {
			return err
		}
		if err := h.command("update-alternatives", "--set", "php", "/usr/bin/php"+services.PHPVersion); err != nil {
			return err
		}
		// Upstream repositories track newer releases than the Ubuntu archive.
		// Each pin keeps apt on the upstream package when Ubuntu ships the same name;
		// replacing Ubuntu's Redis keeps the local redis.conf that includes Abr's policy.
		repos := []aptRepository{nodeRepository}
		upstream := []string{"nodejs"}
		if !o.NoRedis {
			repos = append(repos, redisRepository)
			upstream = append(upstream, "redis-server")
		}
		if err := h.configureAPTRepositories(repos); err != nil {
			return err
		}
		if err := h.command("apt-get", "-o", "APT::Update::Error-Mode=any", "update"); err != nil {
			return err
		}
		if _, err := h.run("Install upstream packages: "+strings.Join(upstream, ", "), Command{Name: "apt-get", Args: append([]string{"-o", "DPkg::Lock::Timeout=120", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "install", "-y"}, upstream...), Env: []string{"DEBIAN_FRONTEND=noninteractive"}}); err != nil {
			return err
		}
		if err := h.installCaddy(); err != nil {
			return err
		}
		if err := h.installNPM(!o.NoImages); err != nil {
			return err
		}
		if err := h.installComposer(); err != nil {
			return err
		}
		if err := h.installRoadRunner(o.RoadRunnerVersion); err != nil {
			return err
		}
		if !h.DryRun {
			for _, dir := range []string{h.AppsDir, "/etc/caddy/abr.d", h.TemplatesDir} {
				if err := os.MkdirAll(h.path(dir), 0755); err != nil {
					return err
				}
			}
		}
		if err := h.installTemplates(templates); err != nil {
			return err
		}
		if err := h.configureSwap(); err != nil {
			return err
		}
		if err := h.setupShell(admin.name); err != nil {
			return err
		}
		if err := h.configureHostname(o.Hostname); err != nil {
			return err
		}
		if _, err := h.read(h.Manager.ConfigPath); os.IsNotExist(err) || h.DryRun {
			data, err := config.Encode(config.Default())
			if err != nil {
				return err
			}
			if err := h.write(h.Manager.ConfigPath, data, 0600); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := h.configureCaddyImport(); err != nil {
			return err
		}
		if err := h.command("systemctl", "enable", "--now", "mysql", "php"+services.PHPVersion+"-fpm", "caddy"); err != nil {
			return err
		}
		if err := h.configureCaddyAdmin(); err != nil {
			return err
		}
		if err := h.configurePHP(); err != nil {
			return err
		}
		if err := h.hardenMySQL(); err != nil {
			return err
		}
		if err := h.configureMySQLAdmin(); err != nil {
			return err
		}
		if !o.NoRedis {
			if err := h.configureRedis(); err != nil {
				return err
			}
		}
		if err := h.hardenSSH(admin); err != nil {
			return err
		}
		sshPorts, err := h.sshPorts(o.SSHPort)
		if err != nil {
			return err
		}
		if !o.NoFirewall {
			for _, port := range sshPorts {
				if err := h.command("ufw", "allow", port+"/tcp"); err != nil {
					return err
				}
			}
			for _, rule := range []string{"80/tcp", "443/tcp", "443/udp"} {
				if err := h.command("ufw", "allow", rule); err != nil {
					return err
				}
			}
			if err := h.command("ufw", "default", "deny", "incoming"); err != nil {
				return err
			}
			if err := h.command("ufw", "default", "allow", "outgoing"); err != nil {
				return err
			}
			if err := h.command("ufw", "--force", "enable"); err != nil {
				return err
			}
		}
		jail := "[sshd]\nenabled = true\nbackend = systemd\nport = " + strings.Join(sshPorts, ",") + "\n"
		if err := h.write("/etc/fail2ban/jail.d/abr-sshd.local", []byte(jail), 0644); err != nil {
			return err
		}
		if err := h.command("systemctl", "enable", "--now", "fail2ban"); err != nil {
			return err
		}
		if err := h.command("systemctl", "restart", "fail2ban"); err != nil {
			return err
		}
		if !h.DryRun {
			// systemctl returns before Fail2ban's control socket is ready.
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(h.path("/run/fail2ban/fail2ban.sock")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					return fmt.Errorf("Fail2ban control socket did not become ready")
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		if err := h.command("fail2ban-client", "status", "sshd"); err != nil {
			return err
		}
		if err := h.setupConfig("automatic-updates.conf.tmpl", "/etc/apt/apt.conf.d/99-abr-updates", func() error {
			return h.command("systemctl", "enable", "--now", "apt-daily.timer", "apt-daily-upgrade.timer")
		}); err != nil {
			return err
		}
		if err := h.command("systemctl", "reload", "caddy"); err != nil {
			return err
		}
		if err := h.ensureBackupTimer(); err != nil {
			return err
		}
		if !h.DryRun {
			data, err := json.Marshal(o)
			if err != nil {
				return err
			}
			if err := h.write(filepath.Join(h.Manager.StateDir, "setup.json"), data, 0600); err != nil {
				return err
			}
		}
		if o.PanelDomain != "" {
			if err := h.Manager.SetPanelDomain(o.PanelDomain, !h.DryRun); err != nil {
				return fmt.Errorf("web panel: %w", err)
			}
		}
		if err := h.refreshPanel(); err != nil {
			return fmt.Errorf("web panel: %w", err)
		}
		if h.DryRun {
			h.say("Setup preview complete; no commands executed or files changed")
		} else {
			h.say("VPS setup complete; shared packages and RoadRunner installed")
		}
		return nil
	})
}

// configureAPTRepositories writes each repository's source and pin with the
// signing key it publishes now. Upstreams rotate keys, so update repeats this.
func (h Host) configureAPTRepositories(repos []aptRepository) error {
	download := h.keyFetch
	if download == nil {
		download = fetch
	}
	for _, repo := range repos {
		var key []byte
		if !h.DryRun {
			armored, err := download(repo.keyURL, 1<<20)
			if err != nil {
				return fmt.Errorf("%s repository signing key: %w", repo.name, err)
			}
			key, err = h.run("Import "+repo.name+" repository signing key", Command{Name: "gpg", Args: []string{"--batch", "--dearmor"}, Input: armored, Private: true})
			if err != nil {
				return err
			}
		}
		if err := h.writeAPTRepository(repo.name, key, repo.source); err != nil {
			return err
		}
		if err := h.write("/etc/apt/preferences.d/abr-"+repo.name, []byte("Package: "+repo.packages+"\nPin: origin "+repo.origin+"\nPin-Priority: 600\n"), 0644); err != nil {
			return err
		}
	}
	return nil
}

// refreshAPTRepositories refreshes the keys of the repositories Abr already
// configured on this server.
func (h Host) refreshAPTRepositories() error {
	var repos []aptRepository
	for _, repo := range []aptRepository{nodeRepository, redisRepository} {
		if _, err := os.Lstat(h.path("/etc/apt/sources.list.d/abr-" + repo.name + ".sources")); err == nil {
			repos = append(repos, repo)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return h.configureAPTRepositories(repos)
}

func (h Host) writeAPTRepository(name string, key []byte, source string) error {
	// Administrator-managed keys belong under /etc, separate from package keys
	// in /usr/share. Keep our directory root-owned and readable by APT's _apt user.
	keyPath := "/etc/apt/keyrings/abr/" + name + ".gpg"
	if err := h.write(keyPath, key, 0644); err != nil {
		return err
	}
	return h.write("/etc/apt/sources.list.d/abr-"+name+".sources", []byte(source+"Signed-By: "+keyPath+"\n"), 0644)
}

func fetch(url string, limit int64) ([]byte, error) {
	if !strings.HasPrefix(url, "https://") {
		return nil, fmt.Errorf("downloads require HTTPS")
	}
	client := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if request.URL.Scheme != "https" || len(via) >= 10 {
			return fmt.Errorf("unsafe or excessive download redirects")
		}
		// Go can forward headers to subdomains on redirects. Never forward the
		// API credential to release assets or any other download host.
		githubDownloadAuth(request)
		return nil
	}}
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "abr/"+abr.Version)
	githubDownloadAuth(request)
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", url, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("download exceeds size limit: %s", url)
	}
	return data, nil
}

func githubDownloadAuth(request *http.Request) {
	request.Header.Del("Authorization")
	if request.URL.Scheme == "https" && request.URL.Host == "api.github.com" {
		if token := os.Getenv("GITHUB_TOKEN"); token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
	}
}

func (h Host) installRoadRunner(version string) error {
	h.say("Install shared RoadRunner %s (latest follows the Octane-compatible 3.x series) with GitHub asset SHA256 verification", version)
	if h.DryRun {
		h.say("Would install /opt/roadrunner/%s/rr and link /usr/local/bin/rr", version)
		return nil
	}
	url := "https://api.github.com/repos/roadrunner-server/roadrunner/releases/tags/v" + version
	if version == "latest" {
		url = roadRunnerReleasesURL
	}
	data, err := fetch(url, 8<<20)
	if err != nil {
		return err
	}
	release, err := resolveRoadRunnerRelease(data, version)
	if err != nil {
		return err
	}
	version = strings.TrimPrefix(release.Tag, "v")
	name := "roadrunner-" + version + "-linux-amd64.tar.gz"
	for _, asset := range release.Assets {
		if asset.Name != name {
			continue
		}
		if asset.URL != "https://github.com/roadrunner-server/roadrunner/releases/download/"+release.Tag+"/"+name {
			return fmt.Errorf("unexpected RoadRunner asset URL")
		}
		archive, err := fetch(asset.URL, 100<<20)
		if err != nil {
			return err
		}
		binary, err := verifiedRoadRunner(archive, asset.Digest)
		if err != nil {
			return err
		}
		binaryPath := "/opt/roadrunner/" + version + "/rr"
		if err := h.write(binaryPath, binary, 0755); err != nil {
			return err
		}
		if err := os.MkdirAll(h.path("/usr/local/bin"), 0755); err != nil {
			return err
		}
		link := h.path("/usr/local/bin/rr")
		if info, err := os.Lstat(link); err == nil && info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s is not a symlink; relocate the existing binary before setup", link)
		}
		tmpDir, err := os.MkdirTemp(filepath.Dir(link), ".abr-rr-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)
		tmp := filepath.Join(tmpDir, "rr")
		if err := os.Symlink(binaryPath, tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, link); err != nil {
			return err
		}
		return h.command("/usr/local/bin/rr", "--version")
	}
	return fmt.Errorf("release has no %s asset", name)
}

// Extract only the rr executable, never arbitrary paths or symlinks from an archive.
func verifiedRoadRunner(archive []byte, digest string) ([]byte, error) {
	sum := sha256.Sum256(archive)
	if digest != "sha256:"+hex.EncodeToString(sum[:]) {
		return nil, fmt.Errorf("RoadRunner SHA256 missing or mismatched")
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	r := tar.NewReader(gz)
	var binary []byte
	for {
		entry, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if filepath.Base(entry.Name) != "rr" {
			continue
		}
		if binary != nil || entry.Typeflag != tar.TypeReg || entry.Size <= 0 || entry.Size > 200<<20 {
			return nil, fmt.Errorf("invalid RoadRunner executable entry")
		}
		binary, err = io.ReadAll(io.LimitReader(r, 200<<20))
		if err != nil {
			return nil, err
		}
	}
	if len(binary) < 64 || string(binary[:4]) != "\x7fELF" || binary[4] != 2 || binary[5] != 1 || binary[18] != 62 || binary[19] != 0 {
		return nil, fmt.Errorf("RoadRunner archive has no Linux AMD64 ELF executable")
	}
	return binary, nil
}

// installTemplates makes the installed templates identical to the bundled
// ones. The executable is the only source of templates: a new release brings
// new templates to every server on its next host operation, and edits to the
// installed copies are replaced.
func (h Host) installTemplates(source fs.FS) error {
	if h.DryRun {
		h.say("Would refresh the templates in %s from this executable", h.TemplatesDir)
		return nil
	}
	entries, err := fs.ReadDir(source, ".")
	if err != nil {
		return fmt.Errorf("read embedded templates: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tmpl") {
			continue
		}
		data, err := fs.ReadFile(source, entry.Name())
		if err != nil {
			return err
		}
		target := filepath.Join(h.TemplatesDir, entry.Name())
		current, err := h.read(target)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && bytes.Equal(current, data) {
			if info, err := os.Lstat(h.path(target)); err == nil && info.Mode().Perm() == 0644 {
				continue
			}
		}
		if err := h.write(target, data, 0644); err != nil {
			return err
		}
	}
	return nil
}

// syncTemplates installs this executable's templates before they are rendered.
func (h Host) syncTemplates() error {
	templates, err := abr.TemplateFS()
	if err != nil {
		return err
	}
	return h.installTemplates(templates)
}
