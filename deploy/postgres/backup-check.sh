#!/usr/bin/env bash
# Hourly check of the Aura backups (aura-backup-check.timer). Alerts to Telegram when
#   * `pgbackrest check` fails (archiving or the repositories are broken),
#   * the newest backup of a repository is older than MAX_AGE_HOURS (26 by default),
#   * the asynchronous archive-push left *.error files in the spool.
# The same problem is reported again after 6 hours at most; recovery is reported once.
set -uo pipefail

STANZA=aura
CONF=/etc/pgbackrest/pgbackrest.conf
MAX_AGE_HOURS="${MAX_AGE_HOURS:-26}"
SPOOL=/var/spool/pgbackrest/archive/${STANZA}/out
STATE_DIR=/var/lib/aura
STATE="${STATE_DIR}/backup-check.state"
# shellcheck disable=SC1091
. /usr/local/lib/aura/alert.sh

mkdir -p "${STATE_DIR}"
problems=()

if ! check_out="$(runuser -u postgres -- pgbackrest --stanza="${STANZA}" check 2>&1)"; then
	problems+=("pgbackrest check failed: $(tail -n 3 <<<"${check_out}" | tr '\n' ' ')")
fi

if info="$(runuser -u postgres -- pgbackrest --stanza="${STANZA}" info --output=json 2>&1)"; then
	repo_count=1
	grep -q '^repo2-type' "${CONF}" && repo_count=2
	now="$(date +%s)"
	for ((repo = 1; repo <= repo_count; repo++)); do
		# Newest backup stop time of this repository (the info lists backups oldest first).
		stop="$(jq -r --argjson r "${repo}" \
			'[.[0].backup[]? | select(.database["repo-key"] == $r) | .timestamp.stop] | max // empty' <<<"${info}")"
		if [[ -z "${stop}" ]]; then
			problems+=("repo${repo} has no backup at all")
		elif ((now - stop > MAX_AGE_HOURS * 3600)); then
			problems+=("the newest backup in repo${repo} is $(((now - stop) / 3600)) h old (limit ${MAX_AGE_HOURS} h)")
		fi
	done
else
	problems+=("pgbackrest info failed: $(tail -n 2 <<<"${info}" | tr '\n' ' ')")
fi

shopt -s nullglob
errors=("${SPOOL}"/*.error)
if ((${#errors[@]} > 0)); then
	problems+=("archive-push is failing (${#errors[@]} error file(s) in ${SPOOL}): $(head -c 300 "${errors[0]}" | tr '\n' ' ')")
fi

now="$(date +%s)"
if ((${#problems[@]} == 0)); then
	if [[ -f "${STATE}" ]]; then
		aura_alert "backups are healthy again"
		rm -f "${STATE}"
	fi
	echo "backups ok"
	exit 0
fi

message="BACKUP PROBLEM: $(printf '%s; ' "${problems[@]}")"
echo "${message}" >&2
last_hash="" last_at=0
[[ -f "${STATE}" ]] && read -r last_hash last_at <"${STATE}"
hash="$(sha256sum <<<"${message}" | cut -d' ' -f1)"
if [[ "${hash}" != "${last_hash}" ]] || ((now - last_at > 6 * 3600)); then
	aura_alert "${message}"
	echo "${hash} ${now}" >"${STATE}"
fi
exit 1
