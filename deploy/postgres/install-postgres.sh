#!/usr/bin/env bash
set -euo pipefail

# Installs and configures PostgreSQL for Aura on the VPS. Idempotent: run it as
# root as often as you like (deploy/install.sh calls it).
#
#   sudo bash deploy/postgres/install-postgres.sh
#
# What it does:
#   1. PGDG repository and postgresql-${PG_MAJOR} + pgBackRest. The package is pinned by
#      name, so unattended-upgrades brings only minor releases (security fixes);
#      a new major version is never installed by itself.
#   2. Config from aura.conf (memory sizes computed from this machine), pg_hba.conf,
#      pg_ident.conf. PostgreSQL listens on localhost and the unix socket only.
#   3. Database "aura", the roles of roles.sql, the migrator's password.
#   4. pgBackRest: repo1 on local disk, repo2 in S3 (encrypted), WAL archiving,
#      systemd timers for backups, an hourly backup check with Telegram alerts.
#
# Optional input (environment, or /etc/aura/backup.env):
#   BACKUP_S3_ENDPOINT (default s3.twcstorage.ru), BACKUP_S3_REGION (ru-1),
#   BACKUP_S3_BUCKET (aura-pg-backups), BACKUP_S3_PATH (/aura), BACKUP_S3_KEY, BACKUP_S3_SECRET
# BACKUP_S3_PATH lets the backups share a bucket with other data under their own
# prefix; a separate bucket with its own keys is still the safer setup.
# Without the keys only repo1 is set up, and the script says so. Run it again
# once /etc/aura/backup.env exists to add repo2.

if [[ "${EUID}" -ne 0 ]]; then
	echo "Run this script as root." >&2
	exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Newest PostgreSQL major with a .1 release (postgresql.org/support/versioning, checked 2026-12-05:
# 19 has only 19.0, 18 is at 18.7). Raise it deliberately, with a restore drill, never by accident.
PG_MAJOR="${PG_MAJOR:-18}"
APP_USER="${APP_USER:-aura}"
DB_NAME=aura
CLUSTER_CONF="/etc/postgresql/${PG_MAJOR}/main"
ETC_AURA=/etc/aura

if [[ ! -f /etc/os-release ]] || ! grep -qiE 'debian|ubuntu' /etc/os-release; then
	echo "This installer targets Debian/Ubuntu." >&2
	exit 1
fi
if ! id -u "${APP_USER}" >/dev/null 2>&1; then
	echo "The OS user ${APP_USER} must exist first (deploy/install.sh creates it): pg_ident maps it to aura_app." >&2
	exit 1
fi

export DEBIAN_FRONTEND=noninteractive
install -d -m 755 "${ETC_AURA}"
# shellcheck disable=SC1091
[[ -r "${ETC_AURA}/backup.env" ]] && . "${ETC_AURA}/backup.env"

# ---------------------------------------------------------------- 1. packages
echo "==> PGDG repository"
apt-get update -y
apt-get install -y --no-install-recommends ca-certificates curl gnupg lsb-release postgresql-common
if [[ ! -f /etc/apt/sources.list.d/pgdg.sources && ! -f /etc/apt/sources.list.d/pgdg.list ]]; then
	# Adds apt.postgresql.org with its signing key in /usr/share/postgresql-common/pgdg/.
	/usr/share/postgresql-common/pgdg/apt.postgresql.org.sh -y
fi

echo "==> postgresql-${PG_MAJOR}, pgBackRest"
apt-get update -y
apt-get install -y --no-install-recommends \
	"postgresql-${PG_MAJOR}" postgresql-contrib pgbackrest unattended-upgrades jq openssl ufw

echo "==> Minor updates through unattended-upgrades"
cat >/etc/apt/apt.conf.d/52aura-postgres-upgrades <<'EOF'
// Take PostgreSQL's minor releases (security fixes) from PGDG together with the distribution's.
// postgresql-<major> is installed by name, so no new major version ever arrives this way.
Unattended-Upgrade::Origins-Pattern:: "origin=apt.postgresql.org,codename=${distro_codename}-pgdg";
Unattended-Upgrade::Automatic-Reboot "false";
EOF
cat >/etc/apt/apt.conf.d/20auto-upgrades <<'EOF'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
EOF

# ---------------------------------------------------------------- 2. configuration
echo "==> PostgreSQL configuration"
mem_kb="$(awk '/^MemTotal:/ {print $2}' /proc/meminfo)"
mem_mb=$((mem_kb / 1024))
shared_mb=$((mem_mb / 5))
cache_mb=$((mem_mb / 2))
((shared_mb < 128)) && shared_mb=128
((cache_mb < 256)) && cache_mb=256
echo "    RAM ${mem_mb} MB: shared_buffers ${shared_mb}MB, effective_cache_size ${cache_mb}MB"

if ! grep -Eq "^\s*include_dir\s*=\s*'conf.d'" "${CLUSTER_CONF}/postgresql.conf"; then
	echo "include_dir = 'conf.d'" >>"${CLUSTER_CONF}/postgresql.conf"
fi
install -d -o postgres -g postgres -m 755 "${CLUSTER_CONF}/conf.d"
sed -e "s/@SHARED_BUFFERS@/${shared_mb}MB/" \
	-e "s/@EFFECTIVE_CACHE_SIZE@/${cache_mb}MB/" \
	"${SCRIPT_DIR}/aura.conf" >"${CLUSTER_CONF}/conf.d/aura.conf"
chown postgres:postgres "${CLUSTER_CONF}/conf.d/aura.conf"
chmod 644 "${CLUSTER_CONF}/conf.d/aura.conf"

for f in pg_hba.conf pg_ident.conf; do
	[[ -f "${CLUSTER_CONF}/${f}.orig" ]] || cp -p "${CLUSTER_CONF}/${f}" "${CLUSTER_CONF}/${f}.orig"
	install -o postgres -g postgres -m 640 "${SCRIPT_DIR}/${f}" "${CLUSTER_CONF}/${f}"
done

# ---------------------------------------------------------------- 3. pgBackRest config (before archive_mode takes effect)
echo "==> pgBackRest configuration"
install -d -o postgres -g postgres -m 750 /var/lib/pgbackrest /var/spool/pgbackrest /var/log/pgbackrest /var/lib/aura
install -d -o postgres -g postgres -m 755 /etc/pgbackrest
PGBR_CONF=/etc/pgbackrest/pgbackrest.conf
if [[ -f "${PGBR_CONF}" ]] && grep -q '^\[aura\]' "${PGBR_CONF}"; then
	echo "    ${PGBR_CONF} exists, leaving it (delete it to regenerate)"
else
	repo2=""
	cipher_pass=""
	if [[ -n "${BACKUP_S3_KEY:-}" && -n "${BACKUP_S3_SECRET:-}" ]]; then
		cipher_pass="$(openssl rand -base64 48 | tr -d '\n')"
		repo2="$(sed -e "s|@S3_ENDPOINT@|${BACKUP_S3_ENDPOINT:-s3.twcstorage.ru}|" \
			-e "s|@S3_REGION@|${BACKUP_S3_REGION:-ru-1}|" \
			-e "s|@S3_BUCKET@|${BACKUP_S3_BUCKET:-aura-pg-backups}|" \
			-e "s|@S3_KEY@|${BACKUP_S3_KEY}|" \
			-e "s|@S3_SECRET@|${BACKUP_S3_SECRET}|" \
			-e "s|@S3_PATH@|${BACKUP_S3_PATH:-/aura}|" \
			-e "s|@CIPHER_PASS@|${cipher_pass}|" \
			"${SCRIPT_DIR}/repo2.conf.in")"
	else
		echo "    WARNING: no BACKUP_S3_KEY/BACKUP_S3_SECRET: only the local repo1 is configured." >&2
		echo "             Backups on the same disk do not survive losing the VPS. Create the bucket" >&2
		echo "             aura-pg-backups with its own keys, put them in ${ETC_AURA}/backup.env and run this script again." >&2
	fi
	umask 077
	awk -v repo2="${repo2}" -v major="${PG_MAJOR}" '
		{ gsub(/@PG_MAJOR@/, major) }
		/^@REPO2@$/ { if (repo2 != "") print repo2; next }
		{ print }
	' "${SCRIPT_DIR}/pgbackrest.conf" >"${PGBR_CONF}"
	umask 022
	chown postgres:postgres "${PGBR_CONF}"
	chmod 600 "${PGBR_CONF}"
	if [[ -n "${cipher_pass}" ]]; then
		echo
		echo "    ################################################################"
		echo "    # repo2 ENCRYPTION KEY. Save it in your password manager NOW.   #"
		echo "    # Without it the backups in S3 cannot be restored.             #"
		echo "    #                                                              #"
		echo "    #   ${cipher_pass}"
		echo "    #                                                              #"
		echo "    # It is also in ${PGBR_CONF} (mode 600).              #"
		echo "    ################################################################"
		echo
	fi
fi

# ---------------------------------------------------------------- 4. start
echo "==> Restarting the cluster"
systemctl enable "postgresql@${PG_MAJOR}-main" >/dev/null 2>&1 || systemctl enable postgresql >/dev/null
systemctl restart "postgresql@${PG_MAJOR}-main"
for _ in $(seq 1 30); do
	pg_isready -q -h /var/run/postgresql && break
	sleep 1
done
pg_isready -h /var/run/postgresql

psql_admin() { runuser -u postgres -- psql -X -v ON_ERROR_STOP=1 -q "$@"; }

# ---------------------------------------------------------------- 5. database and roles
echo "==> Database ${DB_NAME} and roles"
if [[ "$(psql_admin -At -c "SELECT 1 FROM pg_database WHERE datname = '${DB_NAME}'")" != "1" ]]; then
	psql_admin -c "CREATE DATABASE ${DB_NAME}"
fi
psql_admin -d "${DB_NAME}" -f "${SCRIPT_DIR}/roles.sql"
psql_admin -d "${DB_NAME}" -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements"

# aura_app logs in by peer authentication (OS user aura): it has no password at all.
psql_admin -c "ALTER ROLE aura_app PASSWORD NULL"

# The password goes through stdin, not the command line, so it never shows up in `ps`.
# (The alphabet of new_password needs no escaping inside psql's quotes.)
set_password() {
	psql_admin <<SQL
\set pw '$2'
ALTER ROLE $1 PASSWORD :'pw';
SQL
}

new_password() { openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n'; }

if [[ ! -f "${ETC_AURA}/migrate.env" ]]; then
	pw="$(new_password)"
	psql_admin -v "pw=${pw}" -c "SET log_statement = 'none'" >/dev/null 2>&1 || true
	printf 'ALTER ROLE aura_migrator PASSWORD :'"'"'pw'"'"';\n' | psql_admin -v "pw=${pw}"
	umask 077
	# Quoted: the value holds "&", and update.sh sources this file.
	printf "DATABASE_MIGRATE_URL='postgres:///%s?host=/var/run/postgresql&user=aura_migrator&password=%s'\n" "${DB_NAME}" "${pw}" >"${ETC_AURA}/migrate.env"
	umask 022
	chown root:root "${ETC_AURA}/migrate.env"
	chmod 600 "${ETC_AURA}/migrate.env"
	echo "    migrator password written to ${ETC_AURA}/migrate.env"
fi
if [[ ! -f "${ETC_AURA}/readonly.env" ]]; then
	pw="$(new_password)"
	printf 'ALTER ROLE aura_readonly PASSWORD :'"'"'pw'"'"';\n' | psql_admin -v "pw=${pw}"
	umask 077
	printf 'AURA_READONLY_PASSWORD=%s\n' "${pw}" >"${ETC_AURA}/readonly.env"
	umask 022
	chmod 600 "${ETC_AURA}/readonly.env"
	echo "    read-only (debugging) password written to ${ETC_AURA}/readonly.env"
fi
if [[ ! -f "${ETC_AURA}/alerts.env" ]]; then
	umask 077
	cat >"${ETC_AURA}/alerts.env" <<'EOF'
# Backup alerts go to Telegram, through the same bot as the landing page's leads.
TELEGRAM_BOT_TOKEN=
TELEGRAM_CHAT_IDS=
EOF
	umask 022
	chmod 600 "${ETC_AURA}/alerts.env"
	echo "    fill in ${ETC_AURA}/alerts.env to get backup alerts"
fi

# ---------------------------------------------------------------- 6. backups
echo "==> pgBackRest stanza"
install -d -m 755 /usr/local/lib/aura
install -m 644 "${SCRIPT_DIR}/alert.sh" /usr/local/lib/aura/alert.sh
install -m 755 "${SCRIPT_DIR}/aura-backup.sh" /usr/local/sbin/aura-backup.sh
install -m 755 "${SCRIPT_DIR}/backup-check.sh" /usr/local/sbin/aura-backup-check.sh
for unit in "${SCRIPT_DIR}"/systemd/*; do
	install -m 644 "${unit}" "/etc/systemd/system/$(basename "${unit}")"
done
systemctl daemon-reload

runuser -u postgres -- pgbackrest --stanza=aura stanza-create
runuser -u postgres -- pgbackrest --stanza=aura check
# A full backup is needed in every repository that has none yet, e.g. when repo2
# is added to a cluster that already backs up into repo1.
want_repos=1
grep -q '^repo2-type' "${PGBR_CONF}" && want_repos=2
have_repos="$(runuser -u postgres -- pgbackrest --stanza=aura info --output=json |
	jq '[.[0].backup[].database["repo-key"]] | unique | length')"
if ((have_repos < want_repos)); then
	echo "==> First full backup"
	/usr/local/sbin/aura-backup.sh full
fi
systemctl enable --now aura-backup-full.timer aura-backup-diff.timer aura-backup-check.timer

# ---------------------------------------------------------------- 7. verify
echo "==> Checks"
status=0
listening="$(ss -Hltn 'sport = :5432' | awk '{print $4}')"
echo "    listening on port 5432: ${listening//$'\n'/ }"
if grep -Ev '^(127\.0\.0\.1|\[::1\]):5432$' <<<"${listening}" | grep -q .; then
	echo "    ERROR: PostgreSQL listens on a public address" >&2
	status=1
fi
if ufw status 2>/dev/null | grep -qE '(^|[^0-9])5432'; then
	echo "    ERROR: ufw has a rule for port 5432" >&2
	status=1
fi
checksums="$(psql_admin -At -c 'SHOW data_checksums')"
echo "    data_checksums: ${checksums}"
if [[ "${checksums}" != "on" ]]; then
	echo "    ERROR: data checksums are off (PostgreSQL 18 enables them for new clusters)" >&2
	status=1
fi
echo "    $(psql_admin -At -c 'SELECT version()')"
((status == 0)) || exit 1

echo
echo "PostgreSQL is ready. The schema is created by cmd/migrate (deploy/update.sh runs it)."
echo "First account:  aura-admin clinic create --name \"...\"  then  aura-admin user create ..."
