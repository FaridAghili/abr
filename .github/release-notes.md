Abr 2.0.0 adds a web panel: manage your apps and the server from a browser,
on a phone too, alongside the CLI and the terminal menu. It is for fresh
Ubuntu 26.04 LTS AMD64 servers.

## Web panel

```sh
sudo abr panel enable --domain panel.example.com
```

Point the domain's DNS at the server first. You can also enable it with
`abr setup --panel-domain` or in the menu's **Server & credentials → Web panel**.

- **Its own HTTPS domain through Caddy.** The panel listens only on a local
  socket. One administrator signs in with a password and an authenticator app
  (TOTP), chosen through a one-hour setup link. Fail2ban bans addresses that
  keep failing to sign in. Removing an app, restoring, importing SQL and server
  setup also ask for an authenticator code.
- **Apps at a glance.** Each app's state, live CPU and memory, and 7 days of
  usage charts. Also its deployments, releases, Laravel errors grouped by
  cause, and service, Laravel and deployment logs, with live follow.
- **Everything the menu does.** Add apps from GitHub, then edit `.env` and app
  settings. Deploy, roll back, restart, enable or disable apps. Run an Artisan
  command, import SQL, and manage groups. Set up and update the server, back up
  and restore, and run diagnostics.
- **Jobs with live output.** Every change runs as an `abr` command that keeps
  running when you close the page; its output streams live and stays in the job
  list. Every action is recorded in an audit log.
- **Telegram alerts** for failed deployments and services, new Laravel errors,
  failed backups, low disk space and sign-ins from new addresses, through an
  optional proxy such as `socks5h://127.0.0.1:1080` where Telegram is blocked.
- **Push to deploy**, off by default, per app: a GitHub webhook, a check for
  new commits every few minutes, or both. Each commit deploys once.
- **Search and filters.** Find apps by name, domain, state or type, and jobs by
  status or app. Deployments, groups, usage, backup archives and the audit log
  can be searched too.
- **Made for phones.** No page scrolls sideways. Tables become compact lists,
  and navigation moves to a bottom tab bar.
- **Nothing looks stuck.** Pages that run slow checks, such as diagnostics,
  disk usage, backups, logs and errors, appear at once. Each slow section then
  says what is running and for how long, and offers to try again if it fails.
  Running jobs count up and say when a long step has printed nothing for a
  while.

`abr panel status` shows the panel's address and service. `abr panel reset`
prints a new setup link, for example after losing the authenticator.
`abr panel disable` removes the panel and keeps its data; `--purge --yes` also
deletes it.

## Also in this release

- **Apps deploy at the same time.** Two apps build at once where memory and
  CPUs allow, at low priority so serving apps come first, and only going live
  happens one app at a time. Deployments queue instead of failing while another
  runs, so no push is lost.
- **Faster deployments.** Node packages install once per deployment instead of
  twice, and unchanged assets keep their compressed files.
- **Composer downloads survive bad connections.** Interrupted downloads are
  retried, keeping the packages that already arrived. An optional proxy, set
  with `abr composer proxy socks5h://127.0.0.1:1080` or in the panel's
  **Server → Credentials**, is used only when a direct download fails.
- **Steadier servers with many apps.** Each app's scheduler starts at its own
  second in the first half of the minute, instead of all at once. Memory limits
  keep one app's queue worker, scheduled tasks, Octane, Nuxt or SSR server from
  exhausting the server, and PHP-FPM's workers are limited across all apps.
- **Background scheduled tasks finish.** `runInBackground()` tasks keep running
  after the scheduler ends.
- **Stronger separation between PHP apps.** An app can no longer read another
  app's files through the shared OPcache.
- `abr stats` shows CPU used outside its table and CPU taken by the VPS provider.
- Failed package downloads say why and from which host, and suggest saving
  credentials only when the host refused access.
- Built with Go 1.27.5, which includes standard library security fixes.

## Downloads

Download `abr-linux-amd64` for standalone installation. The
`abr_2.0.0_linux_amd64.tar.gz` bundle contains the same executable as `abr`,
editable templates, the generic example config and README. `SHA256SUMS` covers
both downloads. The executable embeds its default templates, the example config
and the web panel.

Follow the README's fresh-VPS setup instructions. Release publishing requires
formatting, vet, race tests, dependency verification, a reachable-vulnerability
scan, a CGO-free Linux AMD64 build and disposable Ubuntu host tests to pass.
