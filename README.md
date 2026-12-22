![Abr logo](assets/abr-logo.png)

# Abr

Deploy Laravel and Nuxt apps on a fresh **Ubuntu 26.04 LTS AMD64** VPS.
Abr manages Caddy HTTPS, shared runtimes, app users, services, databases and ports.
Use the guided terminal menu or scriptable CLI. Version **2.0.0**.

## Install and set up

On your VPS:

```sh
curl -fsSL https://raw.githubusercontent.com/FaridAghili/abr/main/scripts/install.sh | bash
```

The installer verifies the release checksum and installs `/usr/local/bin/abr`.
You can also download the binary or template bundle from [Releases](https://github.com/FaridAghili/abr/releases).

Before setup, point your app's DNS at the VPS and allow your SSH port,
TCP 80/443 and UDP 443 through the provider firewall.
**Test SSH key login in a second terminal and keep it open: setup disables password login.**
Update Ubuntu and reboot first if `/var/run/reboot-required` exists.

```sh
abr setup --hostname my-vps --dry-run
sudo abr setup --hostname my-vps
sudo abr
```

Setup installs PHP 8.5 and MySQL 8.4 LTS from Ubuntu, the latest stable Caddy,
Node 26 LTS from NodeSource, Redis from packages.redis.io, RoadRunner, Composer and
image tools. It also configures UFW, Fail2ban, security updates, Zsh with Oh My
Zsh for root and the SSH administrator, swap when the server has none, and
removes snapd when nothing uses it.
Use `--admin-user USER` if your SSH account differs from the sudo user.

## Deploy your first app

In `sudo abr`, choose **Server & credentials → GitHub key** and add the public
key to your GitHub account. Then choose **Add application → Clone application**. Abr asks for a
name and domain, detects the framework, and guides you through settings,
`.env` and deployment. Projects live at `/srv/apps/NAME`.

Or use the CLI:

```sh
sudo abr git setup
# Add the printed public key to GitHub before cloning.
sudo abr clone git@github.com:OWNER/PROJECT.git api
sudo abr register --name api --type laravel --domain api.example.com
sudo abr env api
sudoedit /srv/apps/api/.env
sudo abr deploy api --no-pull
```

Use `--type nuxt` for Nuxt. Laravel defaults to PHP-FPM with up to 8 on-demand
workers; `--web-workers N` sets PHP-FPM's limit or the Octane process count.
Octane, queues and scheduled jobs are optional. Queue workers restart after an
hour, or after a job leaves them above 128 MB, to contain memory leaks. Set app
secrets before deploying.

Schedulers start at a fixed second in the first half of each minute, a different
one per app, so apps do not all boot Laravel at once; tasks can run up to 29
seconds after the minute. Sub-minute tasks such as `everyTenSeconds()` start then
too and end with the minute. Long tasks should use `runInBackground()`: they keep
running when the scheduler ends, even while the app is deployed or disabled.
A memory limit restarts or ends only the app's own service: 512 MB per queue
worker and for scheduled tasks, 768 MB for Nuxt and Inertia SSR, and 512 MB plus
256 MB per worker for Octane. PHP-FPM runs at most one worker per 320 MB of the
server's RAM (at least 8) for all apps together; more requests wait.

For WebSockets, a Laravel app can run Laravel Reverb at its own domain:
`--reverb-domain ws.example.com` when registering, `abr edit api --reverb-domain ws.example.com`
later, or **Reverb · WebSockets** in the menu. Point that domain's DNS at the VPS.
Reverb runs as the app's own service on a reserved local port. Caddy serves its
WebSocket path `/app`, its API `/apps` and its `/up` health check at that domain
and answers 404 for everything else. `abr env` and every deployment set
`BROADCAST_CONNECTION=reverb`, `REVERB_HOST` (the Reverb domain), `REVERB_PORT=443`
and `REVERB_SCHEME=https` in `.env`, and generate `REVERB_APP_ID`, `REVERB_APP_KEY`
and `REVERB_APP_SECRET` only when they are empty. The app sends broadcasts to
Reverb through that public domain. A separate frontend, such as a Nuxt app,
connects with Laravel Echo to `wss://ws.example.com` using the public app key
`abr env` prints; list its origin in `allowed_origins` in `config/reverb.php`.
Open connections survive other apps' deployments; deploying the app itself
restarts Reverb, and clients reconnect. Each Reverb server holds about 1,000
connections at once, the limit of PHP's built-in event loop. `--reverb-domain ''`
stops Reverb and leaves its `.env` values; change `BROADCAST_CONNECTION` yourself.
Each Laravel app gets its own pair of Redis databases, from 10 upwards: `abr env`
and every deployment set `REDIS_DB` (sessions, queues and locks),
`REDIS_CACHE_DB` and `REDIS_PREFIX` in its `.env`, so `cache:clear` empties only
that app's cache. Databases 0–9 stay unassigned for tools that use the defaults.
Redis may use 20% of the server's RAM (at least 256 MB) and never evicts keys;
MySQL's InnoDB buffer pool gets 25% (at least 256 MB). Both are set by `abr setup`.
Redis requires authentication: each Laravel app connects as its own Redis user
(`REDIS_USERNAME`, `REDIS_PASSWORD` in `.env`, written by `abr env` and every
deployment) that can only use keys with its prefix, so apps cannot read each
other's sessions, cache or queues. `config/database.php` must pass
`REDIS_USERNAME` to the Redis client, as Laravel's default configuration does.
**Server & credentials → Redis password** in the menu, or `abr database --redis-admin --show`,
shows the TablePlus connection (user blank, password shown) over SSH. The
server password is in `/var/lib/abr/redis-admin.json`; for `redis-cli`, run
`export REDISCLI_AUTH=$(sudo sed -n 's/.*"password": *"\([a-f0-9]*\)".*/\1/p' /var/lib/abr/redis-admin.json)`.
Removing an app keeps its Redis databases reserved; `--purge` empties them.
While an app is stopped or after `abr disable`, its domains answer 503 with a
maintenance page and keep their certificates.

Each deployment builds a new release in `/srv/apps/NAME/releases/ID` while the
current one keeps serving, then switches the `current` link to it. `.env` and
Laravel's `storage/` stay at `/srv/apps/NAME` and every release shares them;
the Git repository stays in `/srv/apps/NAME/.git`, with no files checked out
beside it. Composer and Node packages are copied from the serving release, so
unchanged dependencies install quickly. Visitors see the maintenance page only
while pending Laravel migrations run; without pending migrations a deployment
answers every request. Services restart on the new release, and Caddy holds
requests for up to 30 seconds while an Octane or Nuxt server starts.

After the switch, abr checks that the app's services stay up and that it
answers: at the health check URL when one is set (it must answer 2xx), or else
at `/up` (or `/` when `/up` does not exist) for Laravel and `/` for Nuxt, where
any answer below 500 passes. When a migration fails or the new release fails
that check, the previous release serves again and the deployment fails with
**Rolled back**; migrations that already ran stay applied. A check that also
failed before the deployment only prints a warning. An app's first deployment
skips the check, since its domain may not have a certificate yet and there is
no release to return to. The newest 3 releases are
kept. `sudo abr rollback api` serves the previous release again (`--release ID`
picks one from `sudo abr releases api`, or **Roll back** in the app's menu); it
does not change the database. A deployment refuses uncommitted edits in the
serving release, since the new release is built from Git. PHP-FPM does not
re-check PHP files for changes, since a release never changes once it serves:
`abr artisan` and the menu's Artisan shell refresh cached configuration, routes
and views when they end, and after editing a release's PHP by hand,
`sudo abr restart api web` reloads it. Each release compiles its own Blade
views, so a rollback renders its own views.

The first deployment of an app turns its checkout at `/srv/apps/NAME` into its
first release, so apps set up before releases need nothing else:
`sudo abr deploy --all --no-pull` converts every app without pulling new code.
It refuses when the checkout has uncommitted changes or files that are not in
Git and that the build does not produce again, such as uploads in `public/`:
move files the app writes into `storage/`, commit the others or delete them,
and the app keeps serving meanwhile. A connection to GitHub that stalls is
ended after about a minute, and a failed fetch is retried twice before the
deployment gives up; the app keeps serving meanwhile. Interrupted Composer
downloads are retried the same way, keeping the packages already downloaded.
Where a package host is slow or blocked, such as Laravel Nova's storage,
`sudo abr composer proxy socks5h://127.0.0.1:1080` retries failed downloads
through a proxy; packages that download directly never use it, and
`sudo abr composer proxy off` removes it. The web panel has the same setting under
**Server → Credentials**. Laravel builds the frontend before Composer by
default (`--build-order composer-first` reverses it); while `vendor` is missing,
Composer packages are installed without scripts before the frontend build.
`npm ci` is skipped while `package.json`, `package-lock.json`, `.npmrc` and Node
are unchanged since the last successful install; the package's own install
scripts and the build still run. A deployment shows one line per main step with
its time; every command, its output and all step times are in the deployment
log, whose path is shown when a deployment fails; `abr logs api --type history`
lists recent deployments with their result, commit and duration. The newest 50
deployments' logs and records are kept per app.
Health checks for an app's own domains are sent to this server.

Different apps deploy at the same time, from the CLI, the panel or pushes. Two
build at once, or one on a server with less than 4 GB of memory or a single
CPU; others wait for a free build slot. Builds run at low CPU priority, so
serving apps come first. Going live, including any pending migrations, happens
one app at a time. A second deployment of the same app waits for the first, and
other changes to an app, such as editing its settings or `.env`, are refused
while it deploys. `sudo abr deploy --all` deploys apps together and starts each
line with the app's name; named apps and groups deploy in the order given.
`abr setup`, `abr update`, full backups and restores wait for running
deployments, and new ones wait for them. Compressed assets that did not change
are copied from the previous release instead of compressed again.

`abr errors api` reads `storage/logs` and groups repeated entries into one row
per distinct error, newest first, with its count, last time and the app code
it came from; IDs, numbers and query values do not split a group. Errors that
began after the last successful deployment are marked NEW. `abr errors api ID`
shows one with its full message, cause and stack trace, with framework frames
collapsed. In the menu, **Read logs → Laravel errors** lists them to search
and open. It reads the newest 64 MB of logs per app.

## Web panel

The web panel shows what the menu does in a browser, on a phone too: apps and
their state, live CPU and memory with 7 days of charts, deployments, releases,
grouped Laravel errors and logs. It adds apps, edits `.env` and settings,
deploys, rolls back, runs one Artisan command, backs up and restores, sets up
and updates the server. Every action runs as an `abr` command with live output
that keeps running when you close the page, and goes into an audit log.

```sh
sudo abr panel enable --domain panel.example.com
```

Point the domain's DNS here first. Caddy serves it over HTTPS; the panel itself
listens only on a local socket. Open the printed link within an hour to choose a
username, a password of at least 12 characters and an authenticator app.
Removing an app, restoring, importing SQL and setup also ask for an
authenticator code. Fail2ban bans addresses that keep failing to sign in.
`sudo abr panel reset` prints a new setup link, for example after losing the
authenticator; `sudo abr panel disable` removes the panel and keeps its data,
`--purge --yes` also deletes it. You can also enable it with
`abr setup --panel-domain`, or in **Server & credentials → Web panel**.

In **Settings**, a Telegram bot sends alerts for failed deployments and
services, new Laravel errors, failed backups, low disk space and sign-ins from
new addresses. Service failures and errors that start during `abr update`, or
within 15 minutes after it, are not alerted, since package upgrades restart
PHP, MySQL and Redis; a service still failed after that is. Where Telegram is blocked, enter a proxy such as
`socks5h://127.0.0.1:1080`. Each app's **Push to deploy** tab can deploy new
commits of its branch: through a GitHub webhook, by checking GitHub every few
minutes, or both. Both are off until you turn them on, and each commit deploys
once, so a failed or rolled-back deployment is not retried.

To work on the panel's pages, run a preview on your own computer; it needs no
server and changes nothing. It signs you in and shows made-up apps in every
state, with delays like a real server's and jobs that print invented output:

```sh
go run ./cmd/panel-preview                     # http://127.0.0.1:8080
go run ./cmd/panel-preview -listen 0.0.0.0:8080  # also open it on a phone on this network
scripts/panel-css.sh --watch                   # in a second terminal
```

The preview reads templates and CSS from `internal/panel/web` on every request,
so refreshing the browser shows changes; restart it after changing Go code.
`-latency 0` answers at once, and `-latency 3` slows commands down to check the
loading states.

## Everyday commands

| Task | Command |
| --- | --- |
| Open the menu | `sudo abr` |
| Deploy latest code | `sudo abr deploy api` |
| Deploy every app | `sudo abr deploy --all` |
| Serve the previous release again | `sudo abr rollback api` (`sudo abr releases api` lists them) |
| Check services | `sudo abr status api` |
| Read logs | `sudo abr logs api` |
| Follow logs | `sudo abr logs api --follow` |
| See Laravel errors, grouped | `sudo abr errors api` (`--since 24h`, `--since deploy`, `--level warning`, `--grep TEXT`) |
| Show one error's stack trace | `sudo abr errors api ID` |
| Check configuration and ports | `sudo abr doctor` |
| Check disk usage | `sudo abr disk` |
| See CPU and memory per app | `sudo abr stats` (live in **Resource monitor**) |
| Update server tools | `sudo abr update` |
| Back up apps | `sudo abr backup --all` |
| Back up here, not to the backup server | `sudo abr backup api --local` |
| Schedule backups, keep newest 7 | `sudo abr backup schedule api portal --schedule daily --keep 7` |
| Check backup schedules | `sudo abr backup status` |
| Restore app backups or a server | `sudo abr restore /var/backups/abr/restore --yes` |
| Restore an app under a new name | `sudo abr restore /var/backups/abr/api-20261010020000.tar.gz --name api-old --yes` |
| Remove an app, keeping its data | `sudo abr remove api` |
| Group related apps in deploy order | `sudo abr group create site api frontend` |
| Deploy a group, stopping at a failure | `sudo abr deploy --group site` (`--no-pull` redeploys the current code) |

Backups use the saved remote destination when configured; otherwise they stay
local in `/var/backups/abr/apps`. `--local` (or **This server** in the menu)
keeps one run here even when a backup server is configured. **Backup
schedules** in the menu sets one schedule for a group of apps at a time, such
as weekly for most sites and every 4h for busy shops. After a verified transfer no archive stays on the production server: an
archive kept by a failed transfer is uploaded and removed on the next
successful run. Schedules are `6h` (every 1-23 hours), `daily` or `weekly`; an hourly
timer backs up each app when due. Other abr commands wait only while a
backup dumps the database and saves the code, not while it packs uploads or
transfers, and say which backup they are waiting for. Older archives beyond `--keep` are deleted
where the backups are kept: on the backup server, which needs only SSH access
and a private directory, or on this server without one. Archives contain secrets and are **not encrypted**. Keep a protected
off-server copy and test restores. Restoring a directory uses the newest backup
of each app in it. On a set-up server, app backups are added as new apps; on a
fresh server, the saved server settings are provisioned first. Backups carry the
backup destination, its SSH key and trusted host key, and each app's last backup
time, so a fresh server keeps backing up on schedule to the same backup server.
Apps are restored, built and started one at a time, Laravel apps first, so a
frontend build that calls their API finds it running. If that build calls the
API by its public domain before DNS points here, add the domain to this
server's `/etc/hosts` during the restore. A failed app is stopped while the
others keep running, and the restore ends with each failure's retry command,
such as `abr deploy NAME --no-pull`. When an app with
the same name already exists, `--name` restores one app backup under a new
name: its project, user, MySQL database and account, services and ports follow
the new name, `DB_DATABASE`/`DB_USERNAME` in its `.env` are updated, and its
domains are kept. Permanent
removal requires `--purge --yes`.

**Groups** in the menu name related apps, such as an API and the frontends
that call it, and deploy them one at a time in the order you set, pulling the
latest commits or redeploying the current code. If one app fails, the rest are
skipped and listed, and a summary shows each app's result. Groups can also
restart or check all of their apps. Deleting a group or removing an app from it
keeps the app; removing an app also takes it out of its groups.

In menus, type to filter, Enter to continue, Shift+Tab to revisit a field,
and Esc to go back. Advanced settings are optional.

## More help

- `abr help` lists commands; `abr COMMAND --help` lists flags.
- [Example config](config.example.toml) and the bundled [templates](templates/),
  which abr installs and refreshes from its executable on every host command.
