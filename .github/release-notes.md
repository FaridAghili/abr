Abr 1.0.0 is the initial release for fresh Ubuntu 26.04 LTS AMD64 servers.

- Scriptable Go CLI and guided interactive menu for Laravel and Nuxt apps.
- Native PHP 8.5, shared RoadRunner/Octane, Node 26 LTS, Caddy HTTPS, MySQL and upstream Redis.
- Dedicated app users, managed services and ports, deployment preflight checks,
  database backup/import, and removal that preserves app data unless purged.
- VPS setup with key-only SSH, UFW, Fail2ban, automatic security updates, swap and unused snapd removal.
- Zsh with Oh My Zsh, autosuggestions and syntax highlighting for root and the SSH administrator.
- Continuous VPS setup through GitHub keys, optional Composer credentials and
  the TablePlus MySQL login.
- Clone-to-deploy workflow with framework detection, optional advanced settings,
  automatic `.env` database values and an app-user editor.
- A separate pair of Redis databases for each Laravel app, set in its `.env` on
  every deployment, so `cache:clear` in one app leaves other apps alone.
- Server updates for apt packages, Caddy, Composer, shared global npm tools and Oh My Zsh.
- Online app backups with saved source, managed SQL, secrets and uploads,
  sequential SSH transfer and SHA256 verification, or kept on the server itself.
- Backup schedules and retention set for groups of apps in one step.
- Commands blocked by another abr process name it; deploys wait for a running
  backup instead of failing, and backups pack uploads without blocking them.
- App groups that deploy related apps one by one in a set order, from the latest
  commits or the current code, stopping at a failure with a summary per app.
- Guided SSH host fingerprint confirmation and clear backup destination errors.
- Full-server and per-app archive restore onto a fresh Ubuntu server, including the
  backup destination and schedule, and app restore under a new name beside an
  existing app with the same name.
- Restores start each app as soon as it is built, Laravel APIs first, and keep
  going past a failed app with a retry command for it.
- Laravel errors grouped by cause, newest first, with counts, the app code
  location and errors new since the last deployment, each viewable in full.
- Release-folder deploys: each deployment builds beside the serving code and
  switches atomically, pausing only while pending migrations run, rolls back on
  a failed migration or health check, and keeps 3 releases for `abr rollback`.
- Deploys keep other apps' PHP requests running: PHP-FPM reloads let requests
  finish and are skipped when an app's pool is unchanged.
- Colored tables for backup and service status, checks, ports, apps, disk and
  resource reports in the menu and terminal; piped output stays plain for scripts.

Download `abr-linux-amd64` for standalone installation. The
`abr_1.0.0_linux_amd64.tar.gz` bundle contains the same executable as `abr`, editable
templates, the generic example config and README. `SHA256SUMS` covers both
downloads. The executable embeds its default templates and example config.

Follow the README's fresh-VPS setup instructions. Release publishing requires
formatting, vet, race tests, dependency verification, a reachable-vulnerability
scan, a CGO-free Linux AMD64 build and disposable Ubuntu host tests to pass.
