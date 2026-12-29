#!/data/data/com.termux/files/usr/bin/bash
# lastmile probe agent for Android phones running Termux + Termux:API.
#
# It reads new SMS from the phone's inbox, stores each one as an encrypted
# file in a local buffer, and sends the buffer to the lastmile server. A
# file is deleted only after the server confirms it, so nothing is lost
# while the phone is offline, and resending is safe because every event has
# a fixed ID. It also sends a heartbeat with battery, signal and clock, and
# sends the self-test SMS the server asks for (our phones texting each
# other, which tells network faults apart from client faults).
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

readonly VERSION="0.1.1"
readonly CONFIG_DIR="${LASTMILE_CONFIG_DIR:-$HOME/.config/lastmile}"
readonly STATE_DIR="${LASTMILE_STATE_DIR:-$HOME/.local/state/lastmile}"
readonly BUFFER_DIR="$STATE_DIR/buffer"
readonly LOG_FILE="$STATE_DIR/probe.log"
readonly LOCK_DIR="$STATE_DIR/lock"
readonly KEY_FILE="$CONFIG_DIR/buffer.key"
readonly HEADER_FILE="$STATE_DIR/auth.header"
readonly LAST_ID_FILE="$STATE_DIR/last_sms_id"
readonly SENT_LOG="$STATE_DIR/selftests_sent"
# 50 events of at most 2000 characters always fit the server's 1 MiB limit.
readonly MAX_BATCH=50
readonly MAX_BODY=2000
# Events the server keeps refusing (for example after a wrong phone clock)
# are deleted after this many days.
readonly MAX_BUFFER_DAYS=7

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
	LASTMILE_MAX_SELFTESTS_PER_HOUR="${LASTMILE_MAX_SELFTESTS_PER_HOUR:-20}"
	LASTMILE_SELFTEST_ALLOWLIST="${LASTMILE_SELFTEST_ALLOWLIST:-}"
	case "$LASTMILE_MAX_SELFTESTS_PER_HOUR" in
	'' | *[!0-9]*) die "LASTMILE_MAX_SELFTESTS_PER_HOUR must be a number" ;;
	esac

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
	for t in curl jq openssl sha256sum termux-sms-list termux-sms-send termux-battery-status termux-telephony-cellinfo; do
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
	# After a reboot the PID may belong to another process, so check that it
	# really is this script before giving up.
	if [ -n "$pid" ] && grep -qa lastmile-probe "/proc/$pid/cmdline" 2>/dev/null; then
		die "already running (pid $pid)"
	fi
	rm -rf "$LOCK_DIR"
	mkdir "$LOCK_DIR" || die "cannot take lock"
	echo $$ >"$LOCK_DIR/pid"
	trap 'rm -rf "$LOCK_DIR"' EXIT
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

# Returns non-zero if the event could not be saved; the caller must then
# stop, so the message is read again next time instead of being lost.
buffer_put() { # buffer_put EVENT_ID JSON
	local tmp="$BUFFER_DIR/.$1.tmp"
	if ! printf '%s' "$2" | openssl enc -aes-256-cbc -pbkdf2 -iter 10000 -salt \
		-pass file:"$KEY_FILE" -out "$tmp"; then
		rm -f "$tmp"
		return 1
	fi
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
		local pair pairs
		IFS=',' read -r -a pairs <<<"$LASTMILE_SLOT_MAP"
		for pair in "${pairs[@]}"; do
			if [ "${pair%%:*}" = "$raw" ]; then
				case "${pair##*:}" in
				[0-3]) echo "${pair##*:}" ;;
				esac
				return 0
			fi
		done
		return 0
	fi
	case "$raw" in
	[0-3]) echo "$raw" ;;
	esac
}

# The last SMS id handled, or nothing if unknown (first run, or a damaged
# state file, which is then treated as a first run).
last_id() {
	local v
	v=$(cat "$LAST_ID_FILE" 2>/dev/null || true)
	case "$v" in
	'' | *[!0-9]*) return 0 ;;
	esac
	echo "$v"
}

save_last_id() {
	case "$1" in
	'' | *[!0-9]*) return 1 ;;
	esac
	printf '%s\n' "$1" >"$LAST_ID_FILE.tmp" && mv -f "$LAST_ID_FILE.tmp" "$LAST_ID_FILE"
}

read_new_sms() {
	local list last count=0
	if ! list=$(termux-sms-list -l 200 -t inbox 2>/dev/null); then
		log "termux-sms-list failed (is the SMS permission granted?)"
		return 1
	fi
	if [ "$(jq -r 'type' <<<"$list" 2>/dev/null)" != "array" ]; then
		log "termux-sms-list did not return a list (is the SMS permission granted?)"
		return 1
	fi
	last=$(last_id)
	# First run: start from the newest message already on the phone, so old
	# (possibly personal) messages are never uploaded.
	if [ -z "$last" ]; then
		last=$(jq -r '[.[]._id | numbers] | max // 0' <<<"$list")
		save_last_id "$last" || return 1
		log "first run: starting after sms id $last"
		return 0
	fi

	local newest="$last" msg id received at slot event_id event
	while IFS= read -r msg; do
		id=$(jq -r '._id' <<<"$msg")
		received=$(jq -r '.received // empty' <<<"$msg")
		# Phone-local time to RFC 3339 with offset. A message without a
		# usable time is skipped (it can never be matched).
		if ! at=$(date -d "$received" +%Y-%m-%dT%H:%M:%S%:z 2>/dev/null); then
			log "skipping sms $id: unreadable time"
			newest="$id"
			continue
		fi
		slot=$(slot_of "$msg")
		event_id="sms-$(jq -r --arg d "$LASTMILE_DEVICE" '"\($d)|\(._id)|\(.received)|\(.number // .sender // "")"' <<<"$msg" | sha256sum | cut -c1-32)"
		# The event is built from the message inside jq, so the sender and
		# body (which anyone can choose by sending an SMS) never pass through
		# the shell.
		if ! event=$(jq -c --arg id "$event_id" --arg at "$at" --arg slot "$slot" --argjson max "$MAX_BODY" '
			{event_id: $id, type: "sms_received",
			 sender: ((.number // .sender // "") | tostring),
			 body: ((.body // "") | tostring | .[0:$max]),
			 received_at: $at}
			+ (if $slot == "" then {} else {slot: ($slot | tonumber)} end)' <<<"$msg"); then
			log "could not build event for sms $id; will retry"
			break
		fi
		if ! buffer_put "$event_id" "$event"; then
			log "could not save sms $id to the buffer; will retry"
			break
		fi
		count=$((count + 1))
		newest="$id"
	done < <(jq -c --argjson last "$last" '[.[] | select((._id | type) == "number" and ._id > $last)] | sort_by(._id)[]' <<<"$list")

	# Advance only past messages that are safely in the buffer.
	if [ "$newest" != "$last" ]; then
		save_last_id "$newest" || return 1
		log "buffered $count new sms"
	fi
}

# Sending ----------------------------------------------------------------

flush_buffer() {
	local files=() f batch resp
	find "$BUFFER_DIR" -maxdepth 1 -type f -mtime "+$MAX_BUFFER_DAYS" -delete
	# Newest first: events the server refuses for now stay in the buffer, and
	# must never keep new messages from being sent.
	while IFS= read -r f; do
		files+=("$f")
	done < <(find "$BUFFER_DIR" -maxdepth 1 -name '*.enc' -type f -printf '%T@ %p\n' | sort -rn | head -n "$MAX_BATCH" | cut -d' ' -f2-)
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
	# Delete what the server accepted and what it rejected for good. Events
	# rejected as retryable (for example a wrong phone clock) stay buffered.
	local id n=0
	while IFS= read -r id; do
		[[ "$id" =~ ^[A-Za-z0-9._-]{8,128}$ ]] || continue
		rm -f "$BUFFER_DIR/$id.enc"
		n=$((n + 1))
	done < <(jq -r '(.accepted // [])[], ((.rejected // [])[] | select(.retryable != true) | .event_id)' <<<"$resp" 2>/dev/null)
	local rejected
	rejected=$(jq -r '(.rejected // []) | length' <<<"$resp" 2>/dev/null || echo "?")
	log "sent: $n removed from buffer, $rejected rejected"
	if [ "$rejected" != "0" ]; then
		log "rejected reasons: $(jq -c '[.rejected[] | {reason, retryable}] | unique' <<<"$resp" 2>/dev/null)"
	fi
}

# Self-tests --------------------------------------------------------------

# selftest_allowed TO: the phone's own limits on sending, so even a
# compromised server cannot make it spend airtime freely or text strangers.
# At most LASTMILE_MAX_SELFTESTS_PER_HOUR sends per hour, and, if
# LASTMILE_SELFTEST_ALLOWLIST is set, only to those numbers (our own SIMs).
selftest_allowed() {
	local to="$1" now cutoff recent n
	if [ -n "$LASTMILE_SELFTEST_ALLOWLIST" ]; then
		case ",$LASTMILE_SELFTEST_ALLOWLIST," in
		*",$to,"*) ;;
		*) return 1 ;;
		esac
	fi
	now=$(date +%s)
	cutoff=$((now - 3600))
	recent=""
	if [ -f "$SENT_LOG" ]; then
		recent=$(awk -v c="$cutoff" '$1 >= c' "$SENT_LOG")
	fi
	n=0
	[ -n "$recent" ] && n=$(wc -l <<<"$recent")
	[ "$n" -lt "$LASTMILE_MAX_SELFTESTS_PER_HOUR" ] || return 1
	{ [ -n "$recent" ] && printf '%s\n' "$recent"; echo "$now"; } >"$SENT_LOG.tmp" && mv -f "$SENT_LOG.tmp" "$SENT_LOG"
}

# Fetches self-test tasks, sends each SMS from the requested SIM slot, and
# buffers the result for the server. Every field is checked before use: the
# number must be a Kenyan mobile, the slot 0-3 and the text a short
# lastmile check message.
do_tasks() {
	local resp task run_id to slot body ok err sent_at event
	if ! resp=$(api GET /v1/probe/tasks 2>&1); then
		log "fetching tasks failed: $(head -c 200 <<<"$resp")"
		return 1
	fi
	while IFS= read -r task; do
		run_id=$(jq -r '.run_id // ""' <<<"$task")
		to=$(jq -r '.to // ""' <<<"$task")
		slot=$(jq -r '.slot // ""' <<<"$task")
		body=$(jq -r '.body // ""' <<<"$task")
		if ! [[ "$run_id" =~ ^[0-9a-f-]{36}$ && "$to" =~ ^\+254[17][0-9]{8}$ && "$slot" =~ ^[0-3]$ && "$body" =~ ^lastmile\ check\ LM[0-9a-f]{8}$ ]]; then
			log "ignoring a malformed task"
			continue
		fi
		sent_at=$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)
		ok=true
		err=""
		if ! selftest_allowed "$to"; then
			ok=false
			err="refused by the phone's own limits"
		elif ! termux-sms-send -n "$to" -s "$slot" "$body" </dev/null >/dev/null 2>&1; then
			ok=false
			err="termux-sms-send failed"
		fi
		event=$(jq -nc --arg id "sent-$run_id" --arg run "$run_id" --arg at "$sent_at" --argjson ok "$ok" --arg err "$err" \
			'{event_id: $id, type: "sms_sent", run_id: $run, sent_at: $at, ok: $ok} + (if $err == "" then {} else {error: $err} end)')
		if ! buffer_put "sent-$run_id" "$event"; then
			log "could not save the result of self-test $run_id"
		fi
		log "self-test $run_id sent from slot $slot: ok=$ok"
	done < <(jq -c '(.tasks // [])[]' <<<"$resp" 2>/dev/null)
}

heartbeat() {
	local battery cell pct charging signal hb resp
	battery=$(termux-battery-status 2>/dev/null || echo '{}')
	cell=$(termux-telephony-cellinfo 2>/dev/null || echo '[]')
	pct=$(jq -r '.percentage // empty' <<<"$battery")
	charging=$(jq -r 'if .status == "CHARGING" or .status == "FULL" then "true" elif .status then "false" else empty end' <<<"$battery")
	signal=$(jq -r '[.[]? | select(.registered == true) | .dbm | select(type == "number" and . >= -200 and . <= 0)] | first // empty' <<<"$cell")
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
	take_lock
	heartbeat || true
	do_tasks || true
	read_new_sms || true
	flush_buffer || true
}

cmd_run() {
	take_lock
	command -v termux-wake-lock >/dev/null 2>&1 && termux-wake-lock
	log "starting probe $VERSION as $LASTMILE_DEVICE"
	local last_hb=0 now
	while true; do
		# Heartbeat first, so the server knows the phone's clock before it
		# receives events.
		now=$(date +%s)
		if [ $((now - last_hb)) -ge "$LASTMILE_HEARTBEAT_SECONDS" ]; then
			heartbeat || log "heartbeat error"
			last_hb=$now
		fi
		do_tasks || log "tasks failed; will retry"
		read_new_sms || log "read failed; will retry"
		flush_buffer || log "flush failed; will retry"
		sleep "$LASTMILE_POLL_SECONDS"
	done
}

main() {
	mkdir -p "$STATE_DIR"
	load_config
	case "${1:-}" in
	run)
		require_tools
		cmd_run
		;;
	once)
		require_tools
		cmd_once
		;;
	doctor) cmd_doctor ;;
	*)
		echo "usage: $0 run|once|doctor" >&2
		exit 2
		;;
	esac
}

main "$@"
