#!/usr/bin/env bash
# A synthetic vet appointment for trying the app without real recordings, the
# macOS twin of make-demo-audio.ps1 (the dialog is read from there, so the two
# never drift apart). The Milena voice reads both parts; the owner's lines are
# pitch-shifted so diarization hears two people. Good for checking the
# pipeline, the UI and the card against scripts/demo-appointment.expected.json,
# not for judging recognition quality on real speech.
#
#   scripts/make-demo-audio.sh [out.m4a] [minutes]
#
# minutes = 0 (default) writes the dialog once, about 5 minutes; otherwise the
# dialog is looped up to that length. Needs `say` (macOS) and ffmpeg.
set -euo pipefail

out="${1:-demo-appointment.m4a}"
minutes="${2:-0}"
here="$(cd "$(dirname "$0")" && pwd)"
voice="${VOICE:-Milena}"

command -v say >/dev/null || { echo "say not found (macOS only)" >&2; exit 1; }
command -v ffmpeg >/dev/null || { echo "ffmpeg not found: brew install ffmpeg" >&2; exit 1; }

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

i=0
: >"$tmp/list.txt"
# Lines look like:    "A|text",   in make-demo-audio.ps1.
grep -E '^\s*"[AB]\|' "$here/make-demo-audio.ps1" | sed -E 's/^\s*"//; s/",?\s*$//' |
	while IFS='|' read -r speaker text; do
		say -v "$voice" -o "$tmp/raw$i.aiff" -- "$text"
		if [[ "$speaker" == "B" ]]; then
			filter="aresample=22050,asetrate=22050*0.78,aresample=16000,atempo=1.1,apad=pad_dur=0.7"
		else
			filter="aresample=16000,apad=pad_dur=0.5"
		fi
		# -nostdin: otherwise ffmpeg swallows the rest of the dialog from the pipe.
		ffmpeg -nostdin -hide_banner -loglevel error -y -i "$tmp/raw$i.aiff" -af "$filter" -ac 1 -ar 16000 -c:a pcm_s16le "$tmp/clip$i.wav"
		echo "file '$tmp/clip$i.wav'" >>"$tmp/list.txt"
		i=$((i + 1))
	done

ffmpeg -hide_banner -loglevel error -y -f concat -safe 0 -i "$tmp/list.txt" -c:a pcm_s16le "$tmp/once.wav"

loop=()
limit=()
if [[ "$minutes" != "0" ]]; then
	loop=(-stream_loop -1)
	limit=(-t "$(awk "BEGIN{print int($minutes*60)}")")
fi
ffmpeg -hide_banner -loglevel error -y "${loop[@]}" -i "$tmp/once.wav" "${limit[@]}" -ac 1 -ar 16000 "$out"
echo "demo appointment written to $out"
