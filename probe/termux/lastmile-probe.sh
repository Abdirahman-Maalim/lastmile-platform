#!/data/data/com.termux/files/usr/bin/bash
# lastmile probe agent for Android phones running Termux + Termux:API.
#
# It reads new SMS from the phone's inbox, stores each one as an encrypted
# file in a local buffer, and sends the buffer to the lastmile server. A
# file is deleted only after the server confirms it, so nothing is lost
# while the phone is offline, and resending is safe because every event has
# a fixed ID. It also sends a heartbeat with battery, signal and clock.
#
# Usage:
#   lastmile-probe.sh run      run forever (started at boot by Termux:Boot)
#   lastmile-probe.sh doctor   print what this phone reports, for setup checks
#   lastmile-probe.sh once     one read, send and heartbeat cycle, then exit
#
# Settings live in ~/.config/lastmile/config.env (see config.env.example).
# Message bodies and the token are never written to the log.

set -euo pipefail
umask 077

readonly VERSION="0.1.0"
readonly CONFIG_DIR="${LASTMILE_CONFIG_DIR:-$HOME/.config/lastmile}"
readonly STATE_DIR="${LASTMILE_STATE_DIR:-$HOME/.local/state/lastmile}"
readonly BUFFER_DIR="$STATE_DIR/buffer"
readonly LOG_FILE="$STATE_DIR/probe.log"
readonly LOCK_DIR="$STATE_DIR/lock"
readonly KEY_FILE="$CONFIG_DIR/buffer.key"
readonly HEADER_FILE="$STATE_DIR/auth.header"
readonly LAST_ID_FILE="$STATE_DIR/last_sms_id"
readonly MAX_BATCH=100

log() {
	local size
	size=$(stat -c %s "$LOG_FILE" 2>/dev/null || echo 0)
	if [ "$size" -gt 1048576 ]; then
		mv -f "$LOG_FILE" "$LOG_FILE.1"
	fi
	printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >>"$LOG_FILE"
}

die() {
	echo "error: $*" >&2
	log "error: $*"
	exit 1
}

load_config() {
	local cfg="$CONFIG_DIR/config.env"
	[ -f "$cfg" ] || die "missing $cfg (copy config.env.example and fill it in)"
	if [ "$(stat -c %a "$cfg")" != "600" ]; then
		die "$cfg must be readable only by you: run chmod 600 $cfg"
	fi
	# shellcheck source=/dev/null
	. "$cfg"
	: "${LASTMILE_SERVER:?set LASTMILE_SERVER in config.env}"
	: "${LASTMILE_TOKEN:?set LASTMILE_TOKEN in config.env}"
	: "${LASTMILE_DEVICE:?set LASTMILE_DEVICE in config.env}"
	LASTMILE_POLL_SECONDS="${LASTMILE_POLL_SECONDS:-5}"
	LASTMILE_HEARTBEAT_SECONDS="${LASTMILE_HEARTBEAT_SECONDS:-30}"
	LASTMILE_SLOT_FIELD="${LASTMILE_SLOT_FIELD:-}"
	LASTMILE_SLOT_MAP="${LASTMILE_SLOT_MAP:-}"
	LASTMILE_ALLOW_HTTP="${LASTMILE_ALLOW_HTTP:-0}"

	case "$LASTMILE_SERVER" in
	https://*) ;;
	http://*) [ "$LASTMILE_ALLOW_HTTP" = "1" ] || die "LASTMILE_SERVER must use https" ;;
	*) die "LASTMILE_SERVER must be a URL" ;;
	esac
	case "$LASTMILE_TOKEN" in
	lmp_*) ;;
	*) die "LASTMILE_TOKEN does not look like a probe token" ;;
	esac

	mkdir -p "$BUFFER_DIR"
	chmod 700 "$STATE_DIR" "$BUFFER_DIR"
	if [ ! -s "$KEY_FILE" ]; then
		openssl rand -hex 32 >"$KEY_FILE"
		chmod 600 "$KEY_FILE"
		log "created buffer key"
	fi
	# The token goes to curl through a file, never on the command line.
	printf 'Authorization: Bearer %s\n' "$LASTMILE_TOKEN" >"$HEADER_FILE"
	chmod 600 "$HEADER_FILE"
}

require_tools() {
	local missing=()
	for t in curl jq openssl sha256sum termux-sms-list termux-battery-status termux-telephony-cellinfo; do
		command -v "$t" >/dev/null 2>&1 || missing+=("$t")
	done
	if [ "${#missing[@]}" -gt 0 ]; then
		die "missing tools: ${missing[*]} (see probe/termux/README.md)"
	fi
}

# Only one copy may run at a time.
take_lock() {
	if mkdir "$LOCK_DIR" 2>/dev/null; then
		echo $$ >"$LOCK_DIR/pid"
		trap 'rm -rf "$LOCK_DIR"' EXIT
		return
	fi
	local pid
	pid=$(cat "$LOCK_DIR/pid" 2>/dev/null || true)
	if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
		die "already running (pid $pid)"
	fi
	rm -rf "$LOCK_DIR"
	take_lock
}

api() { # api METHOD PATH [JSON-FILE]
	local proto="=https"
	[ "$LASTMILE_ALLOW_HTTP" = "1" ] && proto="=https,http"
	local args=(--silent --show-error --fail-with-body --max-time 20 --proto "$proto"
		-H @"$HEADER_FILE" -H "Content-Type: application/json" -X "$1")
	if [ $# -ge 3 ]; then
		args+=(--data-binary @"$3")
	fi
	curl "${args[@]}" "${LASTMILE_SERVER%/}$2"
}

# Encrypted buffer -------------------------------------------------------

buffer_put() { # buffer_put EVENT_ID JSON
	local tmp="$BUFFER_DIR/.$1.tmp"
	printf '%s' "$2" | openssl enc -aes-256-cbc -pbkdf2 -iter 10000 -salt \
		-pass file:"$KEY_FILE" -out "$tmp"
	mv -f "$tmp" "$BUFFER_DIR/$1.enc"
}

buffer_get() { # buffer_get FILE
	openssl enc -d -aes-256-cbc -pbkdf2 -iter 10000 -pass file:"$KEY_FILE" -in "$1"
}

# Reading SMS ------------------------------------------------------------

# Prints the SIM slot for one message (as JSON from termux-sms-list), or
# nothing when the phone does not say.
slot_of() {
	[ -n "$LASTMILE_SLOT_FIELD" ] || return 0
	local raw
	raw=$(jq -r --arg f "$LASTMILE_SLOT_FIELD" '.[$f] // empty' <<<"$1")
	[ -n "$raw" ] || return 0
	if [ -n "$LASTMILE_SLOT_MAP" ]; then
		# LASTMILE_SLOT_MAP="value:slot,value:slot", e.g. "1:0,2:1"
		local pair
		for pair in ${LASTMILE_SLOT_MAP//,/ }; do
			if [ "${pair%%:*}" = "$raw" ]; then
				echo "${pair##*:}"
				return 0
			fi
		done
		return 0
	fi
	case "$raw" in
	[0-3]) echo "$raw" ;;
	esac
}

read_new_sms() {
	local last=0 list count=0
	list=$(termux-sms-list -l 50 -t inbox) || {
		log "termux-sms-list failed"
		return 0
	}
	# First run: start from the newest message already on the phone, so old
	# (possibly personal) messages are never uploaded.
	if [ ! -f "$LAST_ID_FILE" ]; then
		jq -r '[.[]._id // 0] | max // 0' <<<"$list" >"$LAST_ID_FILE"
		log "first run: starting after sms id $(cat "$LAST_ID_FILE")"
		return 0
	fi
	last=$(cat "$LAST_ID_FILE")
	local newest="$last" msg id received sender body at slot event_id event
	while IFS= read -r msg; do
		id=$(jq -r '._id // empty' <<<"$msg")
		[ -n "$id" ] || continue
		[ "$id" -gt "$last" ] 2>/dev/null || continue
		received=$(jq -r '.received // empty' <<<"$msg")
		sender=$(jq -r '.number // .sender // empty' <<<"$msg")
		body=$(jq -r '.body // ""' <<<"$msg")
		[ -n "$received" ] && [ -n "$sender" ] || continue
		# Phone-local time to RFC 3339 with offset.
		at=$(date -d "$received" +%Y-%m-%dT%H:%M:%S%:z 2>/dev/null) || continue
		slot=$(slot_of "$msg")
		event_id="sms-$(printf '%s|%s|%s|%s' "$LASTMILE_DEVICE" "$id" "$received" "$sender" | sha256sum | cut -c1-32)"
		event=$(jq -nc --arg id "$event_id" --arg sender "$sender" --arg body "$body" \
			--arg at "$at" --arg slot "$slot" \
			'{event_id: $id, type: "sms_received", sender: $sender, body: $body, received_at: $at}
			 + (if $slot == "" then {} else {slot: ($slot | tonumber)} end)')
		buffer_put "$event_id" "$event"
		count=$((count + 1))
		[ "$id" -gt "$newest" ] && newest="$id"
	done < <(jq -c 'sort_by(._id)[]' <<<"$list")
	# Advance only after the events are safely in the buffer.
	if [ "$newest" != "$last" ]; then
		echo "$newest" >"$LAST_ID_FILE"
		log "buffered $count new sms"
	fi
}

# Sending ----------------------------------------------------------------

flush_buffer() {
	local files=() f batch resp
	while IFS= read -r f; do
		files+=("$f")
	done < <(find "$BUFFER_DIR" -maxdepth 1 -name '*.enc' -type f | sort | head -n "$MAX_BATCH")
	[ "${#files[@]}" -gt 0 ] || return 0

	batch="$STATE_DIR/batch.json"
	for f in "${files[@]}"; do
		buffer_get "$f" || {
			log "cannot decrypt $(basename "$f"); moving it aside"
			mv -f "$f" "$f.bad"
		}
		echo
	done | jq -sc '{events: [.[] | select(. != null)]}' >"$batch"

	if ! resp=$(api POST /v1/probe/events "$batch" 2>&1); then
		log "send failed, will retry: $(head -c 200 <<<"$resp")"
		rm -f "$batch"
		return 0
	fi
	rm -f "$batch"
	local id n=0
	while IFS= read -r id; do
		[[ "$id" =~ ^[A-Za-z0-9._-]{8,128}$ ]] || continue
		rm -f "$BUFFER_DIR/$id.enc"
		n=$((n + 1))
	done < <(jq -r '(.accepted // [])[], ((.rejected // [])[] | .event_id)' <<<"$resp")
	local rejected
	rejected=$(jq -r '(.rejected // []) | length' <<<"$resp")
	log "sent: $n confirmed, $rejected rejected"
	if [ "$rejected" != "0" ]; then
		log "rejected reasons: $(jq -c '[.rejected[].reason] | unique' <<<"$resp")"
	fi
}

heartbeat() {
	local battery cell pct charging signal hb resp
	battery=$(termux-battery-status 2>/dev/null || echo '{}')
	cell=$(termux-telephony-cellinfo 2>/dev/null || echo '[]')
	pct=$(jq -r '.percentage // empty' <<<"$battery")
	charging=$(jq -r 'if .status == "CHARGING" or .status == "FULL" then "true" elif .status then "false" else empty end' <<<"$battery")
	signal=$(jq -r '[.[]? | select(.registered == true) | .dbm // empty] | first // empty' <<<"$cell")
	hb="$STATE_DIR/heartbeat.json"
	jq -nc --arg t "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)" --arg v "$VERSION" \
		--arg pct "$pct" --arg charging "$charging" --arg signal "$signal" \
		'{phone_time: $t, app_version: $v}
		 + (if $pct == "" then {} else {battery_pct: ($pct | tonumber)} end)
		 + (if $charging == "" then {} else {charging: ($charging == "true")} end)
		 + (if $signal == "" then {} else {signal_dbm: ($signal | tonumber)} end)' >"$hb"
	if resp=$(api POST /v1/probe/heartbeat "$hb" 2>&1); then
		log "heartbeat ok, clock offset $(jq -r '.clock_offset_ms' <<<"$resp") ms"
	else
		log "heartbeat failed: $(head -c 200 <<<"$resp")"
	fi
	rm -f "$hb"
}

# Commands ---------------------------------------------------------------

cmd_doctor() {
	echo "== tools"
	require_tools && echo "all present"
	echo "== latest SMS: field names (values hidden)"
	termux-sms-list -l 1 -t inbox | jq -c '.[0] // {} | keys'
	echo "== slot field '$LASTMILE_SLOT_FIELD' on the last 5 SMS"
	if [ -n "$LASTMILE_SLOT_FIELD" ]; then
		termux-sms-list -l 5 -t inbox | jq -r --arg f "$LASTMILE_SLOT_FIELD" '.[] | "id \(._id): \(.[$f] // "missing")"'
	else
		echo "not set: every message is sent without a slot (fine for one SIM per phone)"
	fi
	echo "== battery"
	termux-battery-status | jq -c '{percentage, status, plugged}'
	echo "== registered cells"
	termux-telephony-cellinfo | jq -c '[.[]? | select(.registered == true) | {type, dbm}]'
	echo "== server"
	if api GET /healthz >/dev/null 2>&1; then echo "reachable"; else echo "NOT reachable"; fi
	echo "== buffer"
	find "$BUFFER_DIR" -maxdepth 1 -name '*.enc' | wc -l
}

cmd_once() {
	read_new_sms
	flush_buffer
	heartbeat
}

cmd_run() {
	take_lock
	command -v termux-wake-lock >/dev/null 2>&1 && termux-wake-lock
	log "starting probe $VERSION as $LASTMILE_DEVICE"
	local last_hb=0 now
	while true; do
		read_new_sms || log "read failed"
		flush_buffer || log "flush failed"
		now=$(date +%s)
		if [ $((now - last_hb)) -ge "$LASTMILE_HEARTBEAT_SECONDS" ]; then
			heartbeat || log "heartbeat error"
			last_hb=$now
		fi
		sleep "$LASTMILE_POLL_SECONDS"
	done
}

main() {
	mkdir -p "$STATE_DIR"
	load_config
	case "${1:-}" in
	run) require_tools && cmd_run ;;
	once) require_tools && cmd_once ;;
	doctor) cmd_doctor ;;
	*)
		echo "usage: $0 run|once|doctor" >&2
		exit 2
		;;
	esac
}

main "$@"
