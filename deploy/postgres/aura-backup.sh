#!/usr/bin/env bash
# Takes a pgBackRest backup into every configured repository.
#   aura-backup.sh full|diff|incr
# Run by the systemd timers; update.sh runs `aura-backup.sh incr` before a migration.
set -uo pipefail

TYPE="${1:?usage: aura-backup.sh full|diff|incr}"
STANZA=aura
CONF=/etc/pgbackrest/pgbackrest.conf
# shellcheck disable=SC1091
. /usr/local/lib/aura/alert.sh

repos=(1)
if grep -q '^repo2-type' "${CONF}"; then
	repos+=(2)
fi

failed=()
for repo in "${repos[@]}"; do
	echo "==> ${TYPE} backup into repo${repo}"
	if ! runuser -u postgres -- pgbackrest --stanza="${STANZA}" --repo="${repo}" --type="${TYPE}" backup; then
		failed+=("repo${repo}")
	fi
done

if ((${#failed[@]} > 0)); then
	aura_alert "pgBackRest ${TYPE} backup FAILED for: ${failed[*]}. See /var/log/pgbackrest/ and journalctl -u aura-backup-${TYPE}."
	exit 1
fi
