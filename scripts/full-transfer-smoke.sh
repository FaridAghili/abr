#!/usr/bin/env bash
# Sourced by host-smoke.sh only on its disposable host. No external Git traffic.
if [[ ${GITHUB_ACTIONS:-false} != true && ${ABR_HOST_TEST:-0} != 1 ]]; then
 echo "Refusing full transfer test outside a disposable Ubuntu host." >&2; exit 1
fi
set -euo pipefail
fixture_redis() {
  sudo env "REDISCLI_AUTH=$(sudo sed -n 's/.*"password": *"\([a-f0-9]*\)".*/\1/p' /var/lib/abr-ci/redis-admin.json)" redis-cli "$@"
}
full_backup_fixture=/var/backups/abr-ci-full.tar.gz
full_git_fixture=/srv/abr-full-git
sudo install -d -m 755 "$full_git_fixture"
full_apps=(fixture-php fixture-octane fixture-ssr fixture-spa)
for full_app in "${full_apps[@]}"; do
  full_directory=/srv/apps/$full_app
  if sudo runuser -u "abr-$full_app" -- /usr/bin/git -C "$full_directory" remote get-url origin >/dev/null 2>&1; then
    sudo runuser -u "abr-$full_app" -- /usr/bin/git -C "$full_directory" remote set-url origin "git@github.com:fixture/$full_app.git"
  else
    sudo runuser -u "abr-$full_app" -- /usr/bin/git -C "$full_directory" remote add origin "git@github.com:fixture/$full_app.git"
  fi
  sudo runuser -u "abr-$full_app" -- /usr/bin/git -C "$full_directory" bundle create "$full_directory/.git/full-fixture.bundle" --all
  sudo /usr/bin/git clone --bare "$full_directory/.git/full-fixture.bundle" "$full_git_fixture/$full_app.git"
  sudo rm "$full_directory/.git/full-fixture.bundle"
  sudo chown -hR _apt "$full_git_fixture/$full_app.git"
  sudo chmod -R a+rX "$full_git_fixture/$full_app.git"
done
# Clone calls still execute Git as _apt with no_new_privs, using local fixtures.
test ! -e /usr/local/bin/git
cat > "$abr_binary_directory/full-git-shim" <<'SH'
#!/bin/sh
# Keep metadata commands on the saved SSH URL; rewrite only repository traffic.
git_command=
skip_value=0
for git_argument do
  if [ "$skip_value" = 1 ]; then skip_value=0; continue; fi
  case "$git_argument" in
    -c|-C|--git-dir|--work-tree) skip_value=1 ;;
    -*) ;;
    *) git_command=$git_argument; break ;;
  esac
done
case "$git_command" in
  clone|fetch|pull|push)
    exec /usr/bin/git -c url.file:///srv/abr-full-git/.insteadOf=git@github.com:fixture/ "$@"
    ;;
  *) exec /usr/bin/git "$@" ;;
esac
SH
sudo install -m 755 "$abr_binary_directory/full-git-shim" /usr/local/bin/git
fixture_git_shim=1

sudo runuser -u abr-fixture-php -- mkdir -p /srv/apps/fixture-php/storage/app/private
printf '%s' 'saved public upload' | sudo runuser -u abr-fixture-php -- tee /srv/apps/fixture-php/storage/app/public/full-public.txt >/dev/null
printf '%s' 'saved private upload' | sudo runuser -u abr-fixture-php -- tee /srv/apps/fixture-php/storage/app/private/full-private.txt >/dev/null
printf '%s\n' 'NUXT_FULL_BACKUP=preserved' | sudo runuser -u abr-fixture-spa -- tee /srv/apps/fixture-spa/.env >/dev/null
sudo runuser -u abr-fixture-spa -- chmod 600 /srv/apps/fixture-spa/.env
sudo cp /srv/apps/fixture-php/.env "$abr_binary_directory/full-env-before"
sudo runuser -u abr-fixture-php -- /usr/bin/git -C /srv/apps/fixture-php rev-parse HEAD > "$abr_binary_directory/full-head-before"
# Include working source and arbitrary storage, not only committed files and
# public/private uploads. A local config ignored by Git must survive too.
printf '%s\n' 'saved working source' | sudo runuser -u abr-fixture-php -- tee /srv/apps/fixture-php/current/public/full-saved.txt >/dev/null
printf '%s\n' 'full-local.ini' | sudo runuser -u abr-fixture-php -- tee -a /srv/apps/fixture-php/.git/info/exclude >/dev/null
printf '%s\n' 'saved local configuration' | sudo runuser -u abr-fixture-php -- tee /srv/apps/fixture-php/current/full-local.ini >/dev/null
sudo runuser -u abr-fixture-php -- mkdir -p /srv/apps/fixture-php/storage/app/custom
printf '%s\n' 'saved custom storage' | sudo runuser -u abr-fixture-php -- tee /srv/apps/fixture-php/storage/app/custom/data.txt >/dev/null
sudo cp /var/lib/abr-ci/databases/fixture-php.json "$abr_binary_directory/full-db-before"
sudo cp /var/lib/abr-ci/git/id_ed25519 "$abr_binary_directory/full-git-before"
abr_ci ports > "$abr_binary_directory/full-ports-before"
# A non-cache Redis DB proves session/queue state survives normal cache clearing.
fixture_redis -n 5 SET abr-full-state saved-redis-state >/dev/null
sudo mysql --protocol=socket --user=root fixture_php <<'SQL'
CREATE TABLE abr_full_backup_probe (id INT PRIMARY KEY);
INSERT INTO abr_full_backup_probe VALUES (73);
SQL
# Templates come only from the executable: a local edit must not survive restore.
printf '\n; Full backup edited template fixture\n' | sudo tee -a /etc/abr/templates/php-cli.ini.tmpl >/dev/null
# fixture-spa's build reads fixture-php's page, as a Nuxt build that prerenders
# from a Laravel API does: restores must start fixture-php before building it.
# The captured local change also makes its restored working tree dirty.
printf '%s\n' 'curl --fail --silent --insecure --resolve fixture-php.localhost:443:127.0.0.1 https://fixture-php.localhost/ | grep -Fq "Laravel fixture database=1"' | sudo runuser -u abr-fixture-spa -- tee /srv/apps/fixture-spa/current/abr-fixture-api.sh >/dev/null
sudo runuser -u abr-fixture-spa -- node -e 'const fs=require("node:fs"); const p="/srv/apps/fixture-spa/current/package.json"; const c=JSON.parse(fs.readFileSync(p)); c.scripts.prebuild+=" && sh abr-fixture-api.sh"; fs.writeFileSync(p,JSON.stringify(c)+"\n");'
# Disabled applications must remain disabled after a successful round trip.
abr_ci disable fixture-spa
source "$abr_smoke_script_directory/app-backup-smoke.sh"
# The full backup carries the backup destination, its key and host trust, and
# each app's last scheduled backup, so the restored host needs no new setup.
abr_ci backup configure --host 127.0.0.1 --user root --path /var/backups/abr-ci-app-remote
abr_ci backup test
sudo cp /var/lib/abr-ci/backup-destination.json "$abr_binary_directory/full-destination-before"
sudo cp /var/lib/abr-ci/backup-ssh/id_ed25519 "$abr_binary_directory/full-backup-key-before"
sudo cp /var/lib/abr-ci/backups/fixture-php.json "$abr_binary_directory/full-backup-record-before"
abr_ci backup --output "$full_backup_fixture"
sudo test "$(sudo stat -c '%a' "$full_backup_fixture")" = 600
fixture_https fixture-php.localhost | grep -F 'Laravel fixture database=1'
if sudo systemctl is-active --quiet abr-fixture-spa-nuxt.service; then
 echo "Backup enabled a previously disabled app" >&2; exit 1
fi
sudo tar -tzf "$full_backup_fixture" > "$abr_binary_directory/full-inventory"
if grep -E '(^|/)(vendor|node_modules|\.git|\.output)/' "$abr_binary_directory/full-inventory"; then
  echo 'Full backup included rebuildable project data' >&2; exit 1
fi
# Change the remote after capture: restore must still use the saved source.
full_worktree="$abr_binary_directory/full-latest-source"
sudo /usr/bin/git -c safe.directory="$full_git_fixture/fixture-php.git" clone "$full_git_fixture/fixture-php.git" "$full_worktree"
sudo /usr/bin/git -C "$full_worktree" config user.name 'Abr backup fixture'
sudo /usr/bin/git -C "$full_worktree" config user.email 'fixture@example.invalid'
printf '%s\n' 'latest restored Git code' | sudo tee "$full_worktree/public/full-latest.txt" >/dev/null
sudo /usr/bin/git -C "$full_worktree" add public/full-latest.txt
sudo /usr/bin/git -C "$full_worktree" commit --no-gpg-sign -m 'Latest code after backup'
sudo /usr/bin/git -C "$full_worktree" -c safe.directory="$full_git_fixture/fixture-php.git" push origin main

fixture_refused 'pass --yes' restore "$full_backup_fixture"
fixture_refused 'fresh server' restore "$full_backup_fixture" --yes
# Remove only disposable fixture apps and move their application state aside.
for full_app in "${full_apps[@]}"; do abr_ci remove "$full_app" --purge --yes; done
full_node_tools_before=$(readlink /opt/abr/node-tools/current)
# Delete while the Redis password is still recorded; restore must bring it back.
fixture_redis -n 5 DEL abr-full-state | grep -Ex '[01]'
sudo cp /var/lib/abr-ci/redis-admin.json "$abr_binary_directory/full-redis-admin-before"
sudo mv /var/lib/abr-ci "$abr_binary_directory/full-old-state"
# Shared runtimes stay installed on this host. Keep their ownership record so
# restore setup can replace the recorded Node tools without adopting unknown files.
sudo install -d -m 700 /var/lib/abr-ci
sudo mv "$abr_binary_directory/full-old-state/node-tools.json" /var/lib/abr-ci/node-tools.json
sudo mv /etc/abr-ci/config.toml "$abr_binary_directory/full-old-config.toml"
sudo mysql --protocol=socket --user=root <<'SQL'
DROP USER 'root'@'127.0.0.1';
SQL
sudo systemctl stop caddy
sudo rm -rf /var/lib/caddy/.local
source "$abr_smoke_script_directory/app-restore-smoke.sh"
# Forget the backup server's identity; the full restore must trust it again.
sudo ssh-keygen -R 127.0.0.1 -f /root/.ssh/known_hosts >/dev/null
abr_ci restore "$full_backup_fixture" --dry-run | grep -F 'restore the saved backup destination'
sudo test ! -e /var/lib/abr-ci/setup.json
abr_ci restore "$full_backup_fixture" --yes --admin-user root --ssh-port 22
sudo test ! -e "$full_node_tools_before"
sudo python3 - <<'PY'
import json
from pathlib import Path
record = json.loads(Path('/var/lib/abr-ci/node-tools.json').read_text())
assert Path('/opt/abr/node-tools/current').readlink() == Path(record['Directory'])
PY
sudo cmp /srv/apps/fixture-php/.env "$abr_binary_directory/full-env-before"
sudo cmp /var/lib/abr-ci/databases/fixture-php.json "$abr_binary_directory/full-db-before"
sudo cmp /var/lib/abr-ci/git/id_ed25519 "$abr_binary_directory/full-git-before"
sudo cmp /etc/abr/templates/php-cli.ini.tmpl "$abr_smoke_script_directory/../templates/php-cli.ini.tmpl"
sudo cmp /var/lib/abr-ci/backup-destination.json "$abr_binary_directory/full-destination-before"
sudo cmp /var/lib/abr-ci/backup-ssh/id_ed25519 "$abr_binary_directory/full-backup-key-before"
sudo cmp /var/lib/abr-ci/backups/fixture-php.json "$abr_binary_directory/full-backup-record-before"
sudo cmp /var/lib/abr-ci/redis-admin.json "$abr_binary_directory/full-redis-admin-before"
abr_ci backup test
abr_ci ports > "$abr_binary_directory/full-ports-after"
cmp "$abr_binary_directory/full-ports-before" "$abr_binary_directory/full-ports-after"
sudo grep -Fx 'NUXT_FULL_BACKUP=preserved' /srv/apps/fixture-spa/.env
sudo test ! -e /srv/apps/fixture-ssr/.env
sudo grep -Fx 'saved public upload' /srv/apps/fixture-php/storage/app/public/full-public.txt
sudo grep -Fx 'saved private upload' /srv/apps/fixture-php/storage/app/private/full-private.txt
sudo grep -Fx 'saved custom storage' /srv/apps/fixture-php/storage/app/custom/data.txt
sudo grep -Fx 'saved local configuration' /srv/apps/fixture-php/current/full-local.ini
sudo runuser -u abr-fixture-php -- /usr/bin/git -C /srv/apps/fixture-php rev-parse HEAD > "$abr_binary_directory/full-head-after"
cmp "$abr_binary_directory/full-head-before" "$abr_binary_directory/full-head-after"
sudo test ! -e /srv/apps/fixture-php/current/public/full-latest.txt
sudo test "$(sudo stat -c '%U:%a' /srv/apps/fixture-php/.env)" = abr-fixture-php:600
sudo test "$(sudo stat -c '%U' /srv/apps/fixture-php/storage/app/private/full-private.txt)" = abr-fixture-php
fixture_denied nobody cat /srv/apps/fixture-php/storage/app/private/full-private.txt
sudo mysql --protocol=socket --user=root --batch --skip-column-names fixture_php <<'SQL' | grep -Fx 73
SELECT id FROM abr_full_backup_probe;
SQL
fixture_redis -n 5 GET abr-full-state | grep -Fx saved-redis-state
fixture_https fixture-php.localhost | grep -F 'Laravel fixture database=1'
curl --fail --silent --insecure --resolve fixture-php.localhost:443:127.0.0.1 https://fixture-php.localhost/full-saved.txt | grep -F 'saved working source'
fixture_https www.fixture-octane.localhost | grep -F 'Laravel fixture database=1'
fixture_https api.fixture-octane.localhost | grep -F 'Abr Nuxt fixture'
# App manifests must reference new resources, and disabled Nuxt must stay stopped.
sudo python3 - <<'PY'
import json
from pathlib import Path
manifest = json.loads(Path('/var/lib/abr-ci/apps/fixture-php.json').read_text())
assert manifest['Enabled']
assert not Path('/var/lib/abr-ci/apps/fixture-spa.json').exists()
PY
abr_ci enable fixture-spa
fixture_https portal.fixture-php.localhost >/dev/null
abr_ci doctor
# The saved-source assertions above deliberately retain uncommitted fixture
# files. Remove only those files before later tests exercise normal deployment,
# which requires a clean working tree even with --no-pull.
sudo runuser -u abr-fixture-php -- rm /srv/apps/fixture-php/current/public/full-saved.txt /srv/apps/fixture-php/current/full-local.ini
sudo runuser -u abr-fixture-spa -- rm /srv/apps/fixture-spa/current/abr-fixture-api.sh
sudo runuser -u abr-fixture-spa -- /usr/bin/git -C /srv/apps/fixture-spa/current checkout -- package.json
for full_app in fixture-php fixture-spa; do
  # Git sees the links to the shared .env and storage as changes.
  sudo runuser -u "abr-$full_app" -- /usr/bin/git -C "/srv/apps/$full_app/current" status --porcelain |
    { grep -Ev '^.. "?(storage|\.env)(/|"?$)' || true; } > "$abr_binary_directory/full-clean-after"
  if [[ -s $abr_binary_directory/full-clean-after ]]; then
    cat "$abr_binary_directory/full-clean-after" >&2
    echo "Restore fixture cleanup left a dirty $full_app working tree" >&2; exit 1
  fi
done
sudo rm /usr/local/bin/git
fixture_git_shim=0
sudo rm -rf "$full_git_fixture"
echo 'Full backup/saved-source restore round trip passed.'
