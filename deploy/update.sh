#!/usr/bin/env bash
set -euo pipefail

# Runs on the VPS after sources have been synced. Builds the binaries, applies
# the database migrations and restarts systemd. Invoked by scripts/deploy.sh; can
# also be run by hand:
#   sudo bash /opt/aura-server/deploy/update.sh
#
# A failed backup or migration stops the deploy before the restart: the old
# version keeps running against the old schema. SKIP_PRE_BACKUP=1 skips the
# backup that precedes a migration (only for a database that holds nothing yet).

APP_DIR="${APP_DIR:-/opt/aura-server}"
APP_USER="${APP_USER:-aura}"
SERVICE="${DEPLOY_SERVICE:-aura-server}"

export PATH="/usr/local/go/bin:/usr/local/bin:${PATH}"

if ! command -v go >/dev/null 2>&1; then
	echo "Go is not installed. Run deploy/install.sh first." >&2
	exit 1
fi

cd "${APP_DIR}"
mkdir -p bin

echo "==> go build"
# REVISION is written by scripts/deploy.sh: "<commit> <time>", shown on /admin.
revision="$(tr ' ' '_' <REVISION 2>/dev/null || echo unknown)"
CGO_ENABLED=0 go build -trimpath \
	-ldflags "-X github.com/nikenesx/aura-server/internal/version.Revision=${revision}" -o bin/api ./cmd/api
CGO_ENABLED=0 go build -trimpath -o bin/migrate ./cmd/migrate
CGO_ENABLED=0 go build -trimpath -o bin/aura-admin ./cmd/aura-admin
if id -u "${APP_USER}" >/dev/null 2>&1; then
	chown "root:${APP_USER}" bin/api bin/migrate bin/aura-admin
fi
chmod 755 bin/api bin/migrate bin/aura-admin

# `aura-admin ...` on the server: reads the API's .env and runs as the aura user (peer authentication).
cat >/usr/local/bin/aura-admin <<WRAPPER
#!/usr/bin/env bash
set -a
. "${APP_DIR}/.env"
set +a
exec runuser -u "${APP_USER}" -- "${APP_DIR}/bin/aura-admin" "\$@"
WRAPPER
chmod 755 /usr/local/bin/aura-admin

if [[ ! -r /etc/aura/migrate.env ]]; then
	echo "/etc/aura/migrate.env is missing. Run deploy/install.sh first." >&2
	exit 1
fi
echo "==> Database migrations"
set -a
# shellcheck disable=SC1091
. /etc/aura/migrate.env
set +a
status_out="$(bin/migrate status)" # a failure here stops the deploy instead of passing for "up to date"
if grep -q '^pending' <<<"${status_out}"; then
	if [[ "${SKIP_PRE_BACKUP:-0}" != "1" ]]; then
		echo "    pending migrations: taking an incremental backup first"
		/usr/local/sbin/aura-backup.sh incr
	fi
	bin/migrate up
else
	echo "    schema is up to date"
fi
if [[ -f .env ]]; then
	chmod 640 .env
	if id -u "${APP_USER}" >/dev/null 2>&1; then
		chown "root:${APP_USER}" .env
	fi
fi

if ! systemctl cat "${SERVICE}" >/dev/null 2>&1; then
	echo "systemd unit ${SERVICE} is missing. Run deploy/install.sh first." >&2
	exit 1
fi

echo "==> systemctl restart ${SERVICE}"
systemctl restart "${SERVICE}"
systemctl --no-pager --full status "${SERVICE}" | sed -n '1,18p'

echo "==> Health check on 127.0.0.1:8080"
ok=0
for _ in 1 2 3 4 5 6 7 8; do
	if curl -fsS http://127.0.0.1:8080/health; then
		echo
		ok=1
		break
	fi
	sleep 1
done
if [[ "${ok}" -ne 1 ]]; then
	echo "Service did not become healthy on 127.0.0.1:8080" >&2
	journalctl -u "${SERVICE}" -n 40 --no-pager >&2
	exit 1
fi
