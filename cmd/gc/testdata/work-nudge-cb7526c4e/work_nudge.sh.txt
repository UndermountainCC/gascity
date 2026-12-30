#!/usr/bin/env bash
# work_nudge.sh — which beads a work nudge may announce, which sessions it may
# wake, and the list of pairs still waiting to be sent. Sourced after
# order_outcome.sh and state_lib.sh by the orders that nudge for work. Notices
# about human gates do not use it: a gate asks for the decision that would lift
# a hold.
#
# A bead is claimable when gc's ready query lists it (so it is not deferred,
# waiting on a future defer_until, or held by an open blocker), it carries no
# hold label, and its hold.until metadata is absent, empty or past. hold.until
# is a UTC timestamp (2006-01-02T15:04:05Z); any other value holds the bead.
#
# A session is woken only when it is idle: gc knows its last activity, that is
# at least GC_WORK_NUDGE_IDLE_AFTER old, and no nudge was delivered to it within
# GC_WORK_NUDGE_COOLDOWN. A session that reports no activity is not idle. A
# target with no active session is nudged directly. Each session is woken at
# most once per run.
#
# A session whose nudges are queued rather than typed answers with a work
# notice (gc session nudge --work). Its pair is not sent yet: it waits in the
# pending file with the notice's id until gc says what became of that notice
# (gc nudge status --notice). Only the notice proves the pair was announced:
# delivered, or withdrawn because a work nudge came while the pair waited. A
# notice still queued is waited for. One that failed, expired or was withdrawn
# for anything else is dropped, and the pair is sent again. One gc knows nothing
# about is waited for until it would have expired, then dropped; the third such
# loss gives the pair up as sent. gc withdraws a queued notice whose bead stops
# being claimable; a member told the bead is another seat's is not asked again
# while that seat holds it.
#
# A pair that cannot be sent yet waits in the order's pending file and is
# retested by each later run of the order, whether or not the bead emits
# another event. It leaves the list when it is sent, its bead is closed or
# claimed or routed elsewhere, it is older than the pending retention, or the
# list holds more than GC_WORK_NUDGE_PENDING_MAX. At most
# GC_WORK_NUDGE_STATUS_CHECKS waiting beads are read per run to find the
# finished ones, least recently read first.

WORK_NUDGE_HOLD_LABELS="${GC_WORK_NUDGE_HOLD_LABELS:-hold:mayor,hold:external,awaiting-owner}"
WORK_NUDGE_IDLE_AFTER="${GC_WORK_NUDGE_IDLE_AFTER:-90s}"
WORK_NUDGE_COOLDOWN="${GC_WORK_NUDGE_COOLDOWN:-3m}"
WORK_NUDGE_PENDING_MAX="${GC_WORK_NUDGE_PENDING_MAX:-100}"
WORK_NUDGE_STATUS_CHECKS="${GC_WORK_NUDGE_STATUS_CHECKS:-10}"

# jq: utc_epoch and work_hold, which gc also evaluates when it delivers a
# queued work notice.
WORK_NUDGE_JQ_LIB="$(cat "$(dirname "${BASH_SOURCE[0]}")/work_hold.jq")"
# The unknown outcomes a pair survives before it counts as sent.
WORK_NUDGE_UNKNOWN_MAX=3

# One row per bead gc ready lists, once read_claimable has succeeded:
# id, free|held|badhold, gc.routed_to, assignee ("-" when unset).
READY_ROWS=""
CLAIMABLE=""
BADHOLD=""
CLAIMABLE_READ=""
# Why the claimable beads could not be read; empty while they have not failed.
CLAIMABLE_ERROR=""
# One row per active session, once read_sessions has succeeded:
# idle|busy|unknown, name, template, alias, session_name, id ("-" when unset),
# and the epoch seconds of the last nudge delivered to it (0 when none).
SESSIONS=""
SESSIONS_READ=""
SESSIONS_ERROR=""
# Sessions and targets already nudged, or tried, by this run.
WOKEN=" "
NUDGED=0
# The queued notices of the pair being sent: member -> {id, at, expires}.
NOTICES='{}'
# The pair being sent: its bead, the epoch second it started waiting, the
# bead's assignee ("-" when unset) and the members not to ask for it.
PAIR_BEAD=""
PAIR_SINCE=0
PAIR_ASSIGNEE="-"
PAIR_REFUSED=" "
RIGS_JSON=""
RIGS_READ=""
# Pairs waiting to be sent: key -> {bead, kind, target, message, since,
# checked, warned, notices, unknown, refused}.
PENDING='{}'
PENDING_FILE=""

# Convert a simple Go-style duration (Ns/Nm/Nh) to whole seconds.
duration_to_seconds() {
    case "$1" in
        *h) echo $(( ${1%h} * 3600 )) ;;
        *m) echo $(( ${1%m} * 60 )) ;;
        *s) echo "${1%s}" ;;
        *)  echo "$1" ;;
    esac
}

# load_rigs builds the prefix->rig lookup, once per run. Best-effort: a
# single-rig city resolves nothing and runs the bd/gc calls in their default
# scope.
load_rigs() {
    [ -z "$RIGS_READ" ] || return 0
    RIGS_JSON="$(gc rig list --json 2>/dev/null || true)"
    RIGS_READ=1
}

# set_rig_args ID, after load_rigs, resolves the bead's rig into
# RIG_ARG1/RIG_ARG2 ("--rig" "<name>"), or leaves them empty when the prefix is
# unknown. Callers expand them with ${RIG_ARG1:+...} so an empty result adds no
# arguments under `set -u`.
set_rig_args() {
    RIG_ARG1=""
    RIG_ARG2=""
    RIG_SUSPENDED=""
    [ -n "$RIGS_JSON" ] || return 0
    _prefix="${1%%-*}"
    [ -n "$_prefix" ] && [ "$_prefix" != "$1" ] || return 0
    # Exclude the HQ entry: `gc rig list` reports the city root as a rig with
    # an hq=true flag and its own prefix, but it is not a declared rig binding,
    # so `gc --rig <cityName>` cannot resolve it. Leaving RIG_ARG empty for HQ
    # beads falls back to default scope, which is where they live.
    _rig="$(printf '%s' "$RIGS_JSON" \
        | jq -r --arg p "$_prefix" '(.rigs // [])[] | select(.prefix == $p and (.hq != true)) | .name' 2>/dev/null \
        | head -1)"
    if [ -n "$_rig" ]; then
        RIG_ARG1="--rig"
        RIG_ARG2="$_rig"
    fi
    # A suspended rig is left cold: any bd read restarts its retired proxy.
    # RIG_SUSPENDED tells the caller to leave the bead until the rig resumes.
    if [ -n "$_rig" ] && printf '%s' "$RIGS_JSON" \
        | jq -e --arg r "$_rig" '(.rigs // [])[] | select(.name == $r and .suspended == true)' >/dev/null 2>&1; then
        RIG_SUSPENDED=1
    fi
}

# read_claimable reads the claimable beads, once per run. It fails when gc ready
# fails or does not answer a JSON array: that proves no bead claimable.
read_claimable() {
    local listing
    local rc=0
    [ -z "$CLAIMABLE_ERROR" ] || return 1
    [ -z "$CLAIMABLE_READ" ] || return 0
    listing="$(gc ready --limit 0 --json)" || rc=$?
    if [ "$rc" -ne 0 ]; then
        CLAIMABLE_ERROR="gc ready failed (exit $rc)"
        return 1
    fi
    if ! printf '%s' "$listing" | json_is array ||
        ! READY_ROWS="$(printf '%s' "$listing" | jq -r --arg holds "$WORK_NUDGE_HOLD_LABELS" "$WORK_NUDGE_JQ_LIB"'
            def field: ((strings | select(. != "")) // "-");
            ($holds | split(",")) as $holds
            | .[]
            | work_hold($holds) as $hold
            | (.metadata // {}) as $m
            | [.id, $hold, ($m["gc.routed_to"] | field), (.assignee | field)]
            | @tsv')"; then
        READY_ROWS=""
        CLAIMABLE_ERROR="gc ready answered without a readable JSON array"
        return 1
    fi
    CLAIMABLE="$(awk -F'\t' '$2 == "free" { print $1 }' <<<"$READY_ROWS")"
    BADHOLD="$(awk -F'\t' '$2 == "badhold" { print $1 }' <<<"$READY_ROWS")"
    CLAIMABLE_READ=1
}

# is_claimable ID, after read_claimable.
is_claimable() {
    # A here-string, not a pipe: grep -q exits at the first match, and under
    # pipefail the writer's SIGPIPE would turn that match into a miss.
    grep -Fxq -- "$1" <<<"$CLAIMABLE"
}

# waiting_status STATUS succeeds when a bead in STATUS may still be announced
# later: it is neither finished nor claimed. An unreported status may.
waiting_status() {
    case "$1" in
        ""|-|open|deferred|blocked) return 0 ;;
    esac
    return 1
}

# superseded BEAD KIND TARGET succeeds when the ready row names another route
# (KIND route) or assignee (KIND assignee) than TARGET.
superseded() {
    local column=3
    local current
    [ "$2" != "assignee" ] || column=4
    current="$(awk -F'\t' -v id="$1" -v c="$column" '$1 == id { print $c; exit }' <<<"$READY_ROWS")"
    [ -n "$current" ] && [ "$current" != "-" ] && [ "$current" != "$3" ]
}

# read_sessions lists the active sessions, once per run. It fails when the list
# cannot be read: that proves no session idle.
read_sessions() {
    local listing
    [ -z "$SESSIONS_ERROR" ] || return 1
    [ -z "$SESSIONS_READ" ] || return 0
    if ! listing="$(gc session list --json --state active 2>/dev/null)" ||
        ! printf '%s' "$listing" | json_is object ||
        ! SESSIONS="$(printf '%s' "$listing" | jq -r \
            --argjson quiet "$(duration_to_seconds "$WORK_NUDGE_IDLE_AFTER")" \
            --argjson cooldown "$(duration_to_seconds "$WORK_NUDGE_COOLDOWN")" "$WORK_NUDGE_JQ_LIB"'
            def field: ((strings | select(. != "")) // "-");
            (.sessions // [])[]
            | (.last_active | utc_epoch) as $active
            | .last_nudge_delivered_at as $raw
            | (if $raw == null or $raw == "" then 0 else ($raw | utc_epoch) end) as $nudged
            | [(if $active == null or $nudged == null then "unknown"
                elif (now - $active) >= $quiet and (now - $nudged) >= $cooldown then "idle"
                else "busy" end),
               ((.name // .id) | field), (.template | field), (.alias | field),
               (.session_name | field), (.id | field), ($nudged // 0)]
            | @tsv')"; then
        SESSIONS=""
        SESSIONS_ERROR="gc session list failed"
        order_outcome_scope_skipped "gc session list" "$SESSIONS_ERROR; unsent pairs wait"
        return 1
    fi
    SESSIONS_READ=1
}

# session_rows template|identity TARGET prints "state<TAB>name" for the active
# sessions of that template, or for the one TARGET names.
session_rows() {
    awk -F'\t' -v mode="$1" -v t="$2" '
        (mode == "template" && $3 == t) ||
        (mode == "identity" && ($2 == t || $4 == t || $5 == t || $6 == t)) { print $1 "\t" $2 }' <<<"$SESSIONS"
}

was_woken() {
    case "$WOKEN" in
        *" $1 "*) return 0 ;;
    esac
    return 1
}

# send_nudge MEMBER [rig args...] TARGET MESSAGE sends one work nudge. It
# succeeds when the nudge was delivered; 2 means gc queued a work notice, or
# holds one already, which NOTICES records.
send_nudge() {
    local member="$1"
    shift
    local out notice at
    at="$(date -u +%s)"
    # exec: gc is the script's own child, as when its output is not read.
    out="$(exec gc session nudge "$@" --work --bead "$PAIR_BEAD" --since "$PAIR_SINCE" \
        --hold-labels "$WORK_NUDGE_HOLD_LABELS" --json 2>/dev/null)" || return 1
    notice="$(printf '%s' "$out" | jq -c "$WORK_NUDGE_JQ_LIB"'
        .work_notice? // empty | {id, added, expires: ((.expires_at | utc_epoch) // 0)}' 2>/dev/null)" || notice=""
    [ -n "$notice" ] || return 0
    NOTICES="$(printf '%s' "$NOTICES" | jq -c --arg m "$member" --argjson at "$at" --argjson n "$notice" '
        if $n.added then .[$m] = {id: $n.id, at: $at, expires: $n.expires}
        elif .[$m] != null and .[$m].id != $n.id then del(.[$m])
        else . end')"
    return 2
}

# settle_notices UNKNOWN asks gc what became of the NOTICES of a pair that has
# lost UNKNOWN of them without an outcome, and sets SETTLED:
#   sent     a notice announced the pair;
#   unknown  one of NOTICES has no outcome yet and could still be delivered;
#   send     otherwise: NOTICES keeps those still queued.
# It sets SETTLED_UNKNOWN to the pair's new loss count and adds to
# PAIR_REFUSED, printed as SETTLED_REFUSED, the members whose notice was
# withdrawn because another seat holds the bead.
settle_notices() {
    local unknown="$1" id report result
    local args=()
    while IFS= read -r id; do
        [ -z "$id" ] || args+=(--notice "$id")
    done <<<"$(printf '%s' "$NOTICES" | jq -r '.[].id')"
    report="$(gc nudge status "${args[@]}" --json 2>/dev/null)" || report=""
    printf '%s' "$report" | json_is object || report='{}'
    result="$(jq -cn --argjson notices "$NOTICES" --argjson report "$report" \
        --argjson unknown "$unknown" --argjson max "$WORK_NUDGE_UNKNOWN_MAX" '
        (($report.notices // []) | map({key: .id, value: .}) | from_entries) as $by
        | reduce ($notices | to_entries[]) as $e
            ({keep: {}, sent: false, waits: false, lost: false, elsewhere: []};
             ($by[$e.value.id] // {state: "unknown"}) as $s
             | if $s.state == "delivered" or $s.reason == "work-already-announced" then .sent = true
               elif $s.state == "queued" then .keep[$e.key] = $e.value
               elif $s.state == "unknown" then
                   if $e.value.expires > now then .keep[$e.key] = $e.value | .waits = true
                   else .lost = true end
               elif $s.reason == "work-claimed-elsewhere" then .elsewhere += [$e.key]
               else . end)
        | .unknown = $unknown + (if .lost then 1 else 0 end)
        | .settled = (if .sent or .unknown >= $max then "sent" elif .waits then "unknown" else "send" end)')"
    SETTLED="$(printf '%s' "$result" | jq -r '.settled')"
    SETTLED_UNKNOWN="$(printf '%s' "$result" | jq -r '.unknown')"
    SETTLED_REFUSED="$(printf '%s' "$result" | jq -r '.elsewhere[]')"
    NOTICES="$(printf '%s' "$result" | jq -c '.keep')"
}

# is_refused MEMBER: the member was told the pair's bead is another seat's.
is_refused() {
    case "$PAIR_REFUSED" in
        *" $1 "*) return 0 ;;
    esac
    return 1
}

# nudge_work_target route|assignee TARGET MESSAGE [rig args...] wakes what
# TARGET names, and succeeds when a nudge was delivered. While NOTICES names a
# listed member of a pool, only those members are asked again. A multi-session pool
# routes to the pool BASE (NormalizePoolRouteTarget collapses slot -> base),
# which is the members' `template`, not a session name, and `gc session nudge`
# cannot target it: each idle member is nudged. Anything else is one session,
# nudged when it is idle or has no active row (a nudge is what wakes an asleep
# seat). Rig args apply to an assignee only: gc.routed_to is city-qualified and
# may name a rig other than the bead's.
nudge_work_target() {
    local kind="$1" target="$2" message="$3"
    shift 3
    local rows="" state member noticed rc
    local sent=1
    read_sessions || return 1
    if [ "$kind" = "route" ]; then
        rows="$(session_rows template "$target")"
        if [ -n "$rows" ]; then
            noticed="$(printf '%s' "$NOTICES" | jq -r 'keys[]')"
            grep -Fxq -f <(cut -f2 <<<"$rows") <<<"$noticed" || noticed=""
            while IFS=$'\t' read -r state member; do
                [ "$state" = "idle" ] || continue
                ! was_woken "$member" || continue
                ! is_refused "$member" || continue
                [ -z "$noticed" ] || grep -Fxq -- "$member" <<<"$noticed" || continue
                rc=0
                send_nudge "$member" "$member" "$message" || rc=$?
                [ "$rc" -eq 1 ] || WOKEN="$WOKEN$member "
                [ "$rc" -ne 0 ] || sent=0
            done <<<"$rows"
            return "$sent"
        fi
        rows="$(session_rows identity "$target")"
        set --
    else
        rows="$(session_rows identity "$target")"
        [ -n "$rows" ] || rows="$(session_rows template "$target")"
    fi
    ! was_woken "$target" || return 1
    ! is_refused "$target" || return 1
    if [ -n "$rows" ]; then
        while IFS=$'\t' read -r state member; do
            [ "$state" = "idle" ] || return 1
            ! was_woken "$member" || return 1
        done <<<"$rows"
    fi
    # One attempt per target per run, delivered or not.
    WOKEN="$WOKEN$target "
    rc=0
    send_nudge "$target" "$@" "$target" "$message" || rc=$?
    [ "$rc" -ne 1 ] || return 1
    if [ -n "$rows" ]; then
        while IFS=$'\t' read -r state member; do
            WOKEN="$WOKEN$member "
        done <<<"$rows"
    fi
    return "$((rc == 0 ? 0 : 1))"
}

# load_pending FILE sets PENDING to the waiting pairs FILE holds.
load_pending() {
    local content
    PENDING_FILE="$1"
    PENDING='{}'
    [ -e "$1" ] || return 0
    content="$(cat "$1" 2>/dev/null)" || content=""
    if printf '%s' "$content" | json_is object; then
        PENDING="$(printf '%s' "$content" | jq -c 'with_entries(select(.value
            | type == "object" and (.since | type) == "number"
              and all(.bead, .kind, .target, .message; type == "string" and . != "")))')"
    else
        echo "work_nudge: $1 holds no JSON object; the waiting list starts over" >&2
    fi
}

save_pending() {
    [ -e "$PENDING_FILE" ] || [ "$PENDING" != "{}" ] || return 0
    save_json "$PENDING_FILE" "$PENDING"
}

# pending_edit [jq args...] FILTER applies FILTER to PENDING.
pending_edit() {
    local next
    if next="$(printf '%s' "$PENDING" | jq -c "$@")" && printf '%s' "$next" | json_is object; then
        PENDING="$next"
    else
        echo "work_nudge: a waiting-list edit failed; keeping the previous list" >&2
    fi
}

pending_has() {
    [ "$(printf '%s' "$PENDING" | jq -r --arg k "$1" 'has($k)')" = "true" ]
}

# pending_add KEY BEAD route|assignee TARGET MESSAGE queues a pair. A pair
# already waiting keeps its age.
pending_add() {
    pending_edit --arg k "$1" --arg bead "$2" --arg kind "$3" --arg target "$4" --arg message "$5" \
        'if has($k) then . else .[$k] = {bead: $bead, kind: $kind, target: $target, message: $message, since: now, checked: 0, warned: false} end'
}

pending_drop() {
    pending_edit --arg k "$1" 'del(.[$k])'
}

# pending_lose KEY REASON gives up a pair that was never sent.
pending_lose() {
    echo "work_nudge: dropped $1 unsent: $2" >&2
    order_outcome_scope_skipped "$1" "dropped unsent: $2"
    pending_drop "$1"
}

# pending_process STATE_FILE RETENTION_SECONDS, after read_claimable, sends the
# waiting pairs that can now be sent, oldest first. The state is saved after
# each send, so a run the order timeout kills does not repeat it.
pending_process() {
    local state_file="$1" retention="$2"
    local rows key bead kind target expired warned since unknown message saved before sent member
    rows="$(printf '%s' "$PENDING" | jq -r --argjson keep "$retention" '
        to_entries | sort_by(.value.since, .key)[]
        | [.key, .value.bead, .value.kind, .value.target,
           (if now - .value.since > $keep then "1" else "0" end),
           (if .value.warned then "1" else "0" end),
           (.value.since | floor), (.value.unknown // 0), .value.message]
        | @tsv')"
    [ -n "$rows" ] || return 0
    load_rigs
    while IFS=$'\t' read -r key bead kind target expired warned since unknown message; do
        if state_has "$key"; then
            pending_drop "$key"
            continue
        fi
        if [ "$expired" = "1" ]; then
            pending_lose "$key" "not sent within the pending retention"
            continue
        fi
        set_rig_args "$bead"
        [ -z "$RIG_SUSPENDED" ] || continue
        if ! is_claimable "$bead"; then
            if [ "$warned" = "0" ] && grep -Fxq -- "$bead" <<<"$BADHOLD"; then
                echo "work_nudge: $key is held: hold.until of $bead is not a UTC timestamp" >&2
                order_outcome_scope_skipped "$key" "held: hold.until of $bead is not a UTC timestamp"
                pending_edit --arg k "$key" '.[$k].warned = true'
            fi
            continue
        fi
        if superseded "$bead" "$kind" "$target"; then
            echo "work_nudge: dropped $key: $bead no longer goes to $target" >&2
            pending_drop "$key"
            continue
        fi
        saved="$PENDING"
        before="$(printf '%s' "$PENDING" | jq -c --arg k "$key" '.[$k].notices // {}')"
        NOTICES="$before"
        PAIR_BEAD="$bead"
        PAIR_SINCE="$since"
        PAIR_ASSIGNEE="$(awk -F'\t' -v id="$bead" '$1 == id { print $4; exit }' <<<"$READY_ROWS")"
        # A refusal stands while the seat that holds the bead still does.
        PAIR_REFUSED=" $(printf '%s' "$PENDING" | jq -r --arg k "$key" --arg a "$PAIR_ASSIGNEE" \
            '[.[$k].refused // {} | to_entries[] | select(.value == $a) | .key] | join(" ")') "
        SETTLED=send
        if [ "$NOTICES" != "{}" ]; then
            settle_notices "$unknown"
            if [ "$SETTLED_UNKNOWN" != "$unknown" ]; then
                pending_edit --arg k "$key" --argjson n "$SETTLED_UNKNOWN" '.[$k].unknown = $n'
                if [ "$SETTLED_UNKNOWN" -ge "$WORK_NUDGE_UNKNOWN_MAX" ]; then
                    echo "work_nudge: $key counts as sent: gc lost track of $SETTLED_UNKNOWN notices for it" >&2
                    order_outcome_scope_skipped "$key" "counted as sent: $SETTLED_UNKNOWN notices with no outcome"
                fi
            fi
            while IFS= read -r member; do
                [ -n "$member" ] && [ "$PAIR_ASSIGNEE" != "-" ] || continue
                PAIR_REFUSED="$PAIR_REFUSED$member "
                pending_edit --arg k "$key" --arg m "$member" --arg a "$PAIR_ASSIGNEE" '.[$k].refused[$m] = $a'
            done <<<"$SETTLED_REFUSED"
        fi
        sent=""
        if [ "$SETTLED" = "sent" ]; then
            sent=1
        elif [ "$SETTLED" = "send" ]; then
            if [ "$kind" = "assignee" ]; then
                ! nudge_work_target assignee "$target" "$message" ${RIG_ARG1:+"$RIG_ARG1" "$RIG_ARG2"} || sent=1
            else
                ! nudge_work_target route "$target" "$message" || sent=1
            fi
        fi
        if [ -z "$sent" ]; then
            # Saved at once, so a run the order timeout kills still knows them.
            [ "$NOTICES" = "$before" ] ||
                pending_edit --arg k "$key" --argjson n "$NOTICES" '.[$k].notices = $n'
            [ "$PENDING" = "$saved" ] || save_pending
            continue
        fi
        state_mark "$key" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
        save_state "$state_file"
        pending_drop "$key"
        save_pending
        NUDGED=$((NUDGED + 1))
    done <<<"$rows"
    pending_drop_finished
    pending_cap
}

# pending_drop_finished reads the status of waiting beads that are not
# claimable, and drops those closed or claimed. A failed read keeps the pair.
pending_drop_finished() {
    local rows key bead status
    local checks=0
    rows="$(printf '%s' "$PENDING" | jq -r \
        'to_entries | sort_by((.value.checked // 0), .value.since, .key)[] | [.key, .value.bead] | @tsv')"
    [ -n "$rows" ] || return 0
    while IFS=$'\t' read -r key bead; do
        [ "$checks" -lt "$WORK_NUDGE_STATUS_CHECKS" ] || break
        ! is_claimable "$bead" || continue
        set_rig_args "$bead"
        [ -z "$RIG_SUSPENDED" ] || continue
        checks=$((checks + 1))
        status="$(gc bd show "$bead" ${RIG_ARG1:+"$RIG_ARG1" "$RIG_ARG2"} --json 2>/dev/null \
            | jq -r 'if type == "array" then .[0] else . end | .status // ""' 2>/dev/null)" || status=""
        if waiting_status "$status"; then
            pending_edit --arg k "$key" '.[$k].checked = now'
        else
            echo "work_nudge: dropped $key: $bead is $status" >&2
            pending_drop "$key"
        fi
    done <<<"$rows"
}

# pending_cap drops the oldest pairs beyond WORK_NUDGE_PENDING_MAX.
pending_cap() {
    local keys key
    keys="$(printf '%s' "$PENDING" | jq -r --argjson max "$WORK_NUDGE_PENDING_MAX" \
        'to_entries | sort_by(.value.since, .key) | .[0:([length - $max, 0] | max)][] | .key')"
    [ -n "$keys" ] || return 0
    while IFS= read -r key; do
        pending_lose "$key" "the waiting list is full ($WORK_NUDGE_PENDING_MAX)"
    done <<<"$keys"
}
