#!/usr/bin/env bash
# Sourced by the Aura backup scripts: aura_alert "text" writes to the journal and
# sends the text to the Telegram chats in /etc/aura/alerts.env:
#   TELEGRAM_BOT_TOKEN=123:abc
#   TELEGRAM_CHAT_IDS=111,222        (the same bot and chats as the landing page)

aura_alert() {
	local text="$1"
	logger -t aura-alert -p user.err -- "${text}"
	local env_file=/etc/aura/alerts.env
	[[ -r "${env_file}" ]] || return 0
	local TELEGRAM_BOT_TOKEN="" TELEGRAM_CHAT_IDS=""
	# shellcheck disable=SC1090
	. "${env_file}"
	if [[ -z "${TELEGRAM_BOT_TOKEN}" || -z "${TELEGRAM_CHAT_IDS}" ]]; then
		return 0
	fi
	local chat
	for chat in ${TELEGRAM_CHAT_IDS//,/ }; do
		# The URL carries the token: read it from stdin so it never shows up in `ps`.
		printf 'url = "https://api.telegram.org/bot%s/sendMessage"\n' "${TELEGRAM_BOT_TOKEN}" |
			curl -fsS --max-time 15 -K - \
				--data-urlencode "chat_id=${chat}" \
				--data-urlencode "text=[aura $(hostname)] ${text}" >/dev/null ||
			logger -t aura-alert -p user.warning -- "could not deliver the alert to chat ${chat}"
	done
}
