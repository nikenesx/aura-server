#!/usr/bin/env bash
# Restore drill: restores the latest backup into a throwaway cluster on port 5499
# under /tmp, counts the rows of every table, compares the goose version with the
# live database, and removes the cluster. It never touches the live cluster.
#
# Run it by hand as root once a month and before every release that changes the
# schema. A backup nobody has restored is only a hope.
#
#   sudo bash deploy/postgres/restore-drill.sh            # from repo2 (S3), or repo1 without S3
#   sudo REPO=1 bash deploy/postgres/restore-drill.sh     # from the local disk
set -euo pipefail

STANZA=aura
PORT=5499
PG_MAJOR="${PG_MAJOR:-18}"
PG_BIN="/usr/lib/postgresql/${PG_MAJOR}/bin"
CONF=/etc/pgbackrest/pgbackrest.conf
APP_DIR="${APP_DIR:-/opt/aura-server}"

if [[ "${EUID}" -ne 0 ]]; then
	echo "Run as root." >&2
	exit 1
fi
if [[ -z "${REPO:-}" ]]; then
	if grep -q '^repo2-type' "${CONF}"; then REPO=2; else REPO=1; fi
fi

WORK="$(mktemp -d /tmp/aura-restore-drill.XXXXXX)"
chown postgres:postgres "${WORK}"
chmod 700 "${WORK}"
DATA="${WORK}/data"

cleanup() {
	if [[ -f "${DATA}/postmaster.pid" ]]; then
		runuser -u postgres -- "${PG_BIN}/pg_ctl" -D "${DATA}" -m immediate -w stop >/dev/null 2>&1 || true
	fi
	# Only ever remove the directory this run made.
	if [[ "${WORK}" == /tmp/aura-restore-drill.* && -d "${WORK}" ]]; then
		rm -rf -- "${WORK}"
	fi
}
trap cleanup EXIT

psql_live() { runuser -u postgres -- psql -X -At -d aura -c "$1"; }
psql_drill() { runuser -u postgres -- psql -X -At -h "${WORK}" -p "${PORT}" -U postgres -d aura -c "$1"; }

echo "==> Restoring the latest backup from repo${REPO} into ${DATA}"
mkdir -p "${DATA}"
chown postgres:postgres "${DATA}"
chmod 700 "${DATA}"
# --type=immediate stops at the end of the backup: the point is that the backup restores at all.
runuser -u postgres -- pgbackrest --stanza="${STANZA}" --repo="${REPO}" --pg1-path="${DATA}" \
	--type=immediate --target-action=promote restore

# The restored cluster has no config of its own (Debian keeps it in /etc): give it a minimal one.
cat >"${WORK}/postgresql.conf" <<CONF
port = ${PORT}
listen_addresses = ''
unix_socket_directories = '${WORK}'
hba_file = '${WORK}/pg_hba.conf'
ident_file = '${WORK}/pg_ident.conf'
data_directory = '${DATA}'
archive_mode = off
shared_preload_libraries = 'pg_stat_statements'
CONF
echo "local all postgres trust" >"${WORK}/pg_hba.conf"
: >"${WORK}/pg_ident.conf"
chown postgres:postgres "${WORK}"/*.conf

echo "==> Starting the throwaway cluster on port ${PORT}"
runuser -u postgres -- "${PG_BIN}/pg_ctl" -D "${DATA}" -o "-c config_file=${WORK}/postgresql.conf" \
	-l "${WORK}/postgres.log" -w -t 300 start

# Wait until recovery has finished and the database accepts writes.
for _ in $(seq 1 60); do
	if [[ "$(psql_drill 'SELECT pg_is_in_recovery()' 2>/dev/null || echo t)" == "f" ]]; then break; fi
	sleep 2
done

echo "==> Row counts"
tables="$(psql_drill "SELECT table_name FROM information_schema.tables WHERE table_schema = 'aura' AND table_type = 'BASE TABLE' ORDER BY 1")"
if [[ -z "${tables}" ]]; then
	echo "FAIL: the restored database has no tables in schema aura" >&2
	exit 1
fi
while read -r t; do
	printf '  %-24s %s\n' "${t}" "$(psql_drill "SELECT count(*) FROM aura.${t}")"
done <<<"${tables}"

restored="$(psql_drill 'SELECT COALESCE(max(version_id), 0) FROM aura.goose_db_version WHERE is_applied')"
live="$(psql_live 'SELECT COALESCE(max(version_id), 0) FROM aura.goose_db_version WHERE is_applied')"
latest=0
if compgen -G "${APP_DIR}/internal/store/migrations/*.sql" >/dev/null; then
	latest="$(ls "${APP_DIR}"/internal/store/migrations/*.sql | sed -E 's|.*/0*([0-9]+)_.*|\1|' | sort -n | tail -1)"
fi
echo "==> Schema version: backup ${restored}, live ${live}, newest migration in ${APP_DIR}: ${latest}"
if ((restored > live)); then
	echo "FAIL: the backup is newer than the live database" >&2
	exit 1
fi
if ((restored < live)); then
	echo "WARN: the backup predates the live schema (a migration ran after it). Take a fresh backup and run the drill again."
fi

echo "==> Restore drill PASSED (repo${REPO})"
