#!/usr/bin/env bash
# work_nudge.sh — which beads a work nudge may announce, which sessions it may
# wake, the list of pairs still waiting to be sent, and the lock over it.
# Sourced after order_outcome.sh and state_lib.sh by the orders that nudge for
# work and by retry-work-nudges, which sends what they left waiting. Notices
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
# A route to a pool is announced to its members one at a time, the longest
# unnudged idle one first, as long as gc holds no more of them answering a work
# notice than there are free beads routed to the pool (--pool-max-told), plus
# one spare in the pair's first round. A member nudged within the cooldown, or
# woken by this run, or held by gc, is told later; a busy one is not waited
# for. The pair keeps who was told, by session id, and the bead each had
# claimed then, and stays on the list: retry-work-nudges tells a told member
# again, after the others, only once it has claimed something else
# (--unless-claim), or once the bead it still held open when it was told is
# closed. The orders that read events tell only members not yet told.
#
# A pool seat need not be told of a pair when a work notice from any sender
# reached it since the pair's bead was first seen claimable (open) and it has claimed
# nothing since: gc then holds the send (--told-since), and the pair counts
# that notice as its own. A seat that held a bead at that notice could not take
# the work and is told again once the bead is closed. The pair
# is recorded as sent when a run leaves no member to tell later. It leaves the list when its
# bead is claimed, finished or routed elsewhere, or with the retention. What
# was told, and since when the bead is open, is forgotten when a run sees the
# bead held or blocked, so it is announced again.
#
# A route or assignee that is one session is told once, so it has no later
# telling: only a notice that found it free of a claimed bead counts for it.
# gc ignores --told-since for a session outside a pool, which may work without
# ever claiming: the pair then gives it its own notice.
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
# another event. It leaves the list when it is sent (a pool route: see above), its bead is closed or
# claimed or routed elsewhere, it is older than the pending retention, or the
# list holds more than GC_WORK_NUDGE_PENDING_MAX. At most
# GC_WORK_NUDGE_STATUS_CHECKS waiting beads are read per run to find the
# finished ones, least recently read first.
#
# Each pair keeps the time of its next check (due), which only the retry order
# obeys: the end of the cooldown it waits on, else WORK_NUDGE_RECHECK. An order
# that reads events retests every pair, and only brings a next check forward.
#
# The orders that send from the waiting lists hold one lock while they do
# (work_lock), so two of them cannot send one pair, and none writes a list
# without it.
#
# A run that reads events keeps an unfinished file until its pairs are saved
# (unfinished_begin). The order's next run takes over the file of a run that is
# gone, and retry-work-nudges starts that run when no event does.

WORK_NUDGE_HOLD_LABELS="${GC_WORK_NUDGE_HOLD_LABELS:-hold:mayor,hold:external,awaiting-owner}"
WORK_NUDGE_IDLE_AFTER="${GC_WORK_NUDGE_IDLE_AFTER:-90s}"
WORK_NUDGE_COOLDOWN="${GC_WORK_NUDGE_COOLDOWN:-3m}"
WORK_NUDGE_PENDING_MAX="${GC_WORK_NUDGE_PENDING_MAX:-100}"
WORK_NUDGE_STATUS_CHECKS="${GC_WORK_NUDGE_STATUS_CHECKS:-10}"
# Seconds an order that reads events waits for the lock, and the age past which
# a lock is abandoned: longer than any of these orders may run.
WORK_NUDGE_LOCK_WAIT="${GC_WORK_NUDGE_LOCK_WAIT:-240}"
WORK_NUDGE_LOCK_STALE=360
WORK_NUDGE_LOCK=""
WORK_NUDGE_LOCK_OWNER=""
# Seconds until the next check of a pair that waits on no known time, and of
# one gc held for no visible reason.
WORK_NUDGE_RECHECK=300
WORK_NUDGE_RETRY=60
# Set by retry-work-nudges, which alone tells a pool member again.
WORK_NUDGE_REOFFER=""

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
# idle|cooling|busy|unknown, name, template, alias, session_name, id ("-" when unset),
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
# checked, due, warned, notices, unknown, refused, open, told, announced}.
PENDING='{}'
PENDING_FILE=""
# The pool pair being sent: the members told, as "id<TAB>holding<TAB>claim"
# lines (holding is 1 when the claimed bead was not closed), whether this run
# told a member, and the "member:claim" holds gc answered in this run.
PAIR_TOLD=""
PAIR_SENT=""
HELD_CLAIMS=" "
SENT_CLAIM=""
# The epoch second the pair's bead was first seen claimable (0: not asked), the
# delivery time and claim of the notice gc held a send for (--told-since), and
# whether that notice stood in for the pair's send to its one session.
PAIR_OPEN=0
TOLD_AT=""
TOLD_CLAIM=""
PAIR_HEARD=""
# The pair being sent: whether a member or target is left to tell later, and
# whether one was woken by this run.
PAIR_HELD=""
PAIR_WOKEN=""

# work_lock DIR WAIT takes the lock over the waiting lists: a directory, since
# macOS has no flock, holding its owner's pid, start and a random number. A
# lock whose owner is gone, or older than WORK_NUDGE_LOCK_STALE, is broken. It
# fails when another run still holds it after WAIT seconds. The lock is
# released when the script exits.
work_lock() {
    local dir="$1" deadline
    deadline=$(( $(date +%s) + $2 ))
    WORK_NUDGE_LOCK_OWNER="$$ $(date +%s) $RANDOM"
    while :; do
        if mkdir "$dir" 2>/dev/null; then
            printf '%s\n' "$WORK_NUDGE_LOCK_OWNER" >"$dir/owner"
            WORK_NUDGE_LOCK="$dir"
            trap work_unlock EXIT
            return 0
        fi
        ! work_lock_break "$dir" || continue
        [ "$(date +%s)" -lt "$deadline" ] || return 1
        sleep 1
    done
}

work_unlock() {
    [ -n "$WORK_NUDGE_LOCK" ] || return 0
    [ "$(cat "$WORK_NUDGE_LOCK/owner" 2>/dev/null)" != "$WORK_NUDGE_LOCK_OWNER" ] || rm -rf "$WORK_NUDGE_LOCK"
    WORK_NUDGE_LOCK=""
}

# owner_gone FILE succeeds when the run named by FILE's first line, "<pid>
# <start>", is gone or older than WORK_NUDGE_LOCK_STALE. It fails with 2 when
# FILE names no run.
owner_gone() {
    local pid="" since=""
    read -r pid since _ 2>/dev/null <"$1" || return 2
    case "$pid$since" in ''|*[!0-9]*) return 2 ;; esac
    kill -0 "$pid" 2>/dev/null || return 0
    [ $(( $(date +%s) - since )) -gt "$WORK_NUDGE_LOCK_STALE" ]
}

# work_lock_stale DIR succeeds when the lock DIR is abandoned.
work_lock_stale() {
    local rc=0
    owner_gone "$1/owner" || rc=$?
    [ "$rc" -eq 2 ] || return "$rc"
    # No owner written: only the directory's own age says.
    [ -n "$(find "$1" -maxdepth 0 -mmin +$(( WORK_NUDGE_LOCK_STALE / 60 )) 2>/dev/null)" ]
}

# unfinished_begin PREFIX SECONDS takes over the files PREFIX.* of runs that are
# gone and writes this run's own: "<pid> <start>", then the closed bead ids this
# run has read. A file older than SECONDS is dropped. A run that
# retry-work-nudges started (GC_WORK_NUDGE_RECOVER) writes none: it has no event
# of its own.
unfinished_begin() {
    local file content since
    MARK="" LEFT="" LEFT_IDS="" MARK_SINCE="$(date +%s)"
    FIRST="$MARK_SINCE"
    for file in "$1".*; do
        owner_gone "$file" && content="$(cat "$file" 2>/dev/null)" || continue
        read -r _ since <<<"$content"
        if [ $(( MARK_SINCE - since )) -gt "$2" ]; then
            echo "work_nudge: gave up the unfinished run in $file" >&2
            rm -f "$file"
            continue
        fi
        [ "$since" -ge "$FIRST" ] || FIRST="$since"
        LEFT+="$file"$'\n'
        LEFT_IDS+="$(sed 1d <<<"$content")"$'\n'
    done
    [ -z "${GC_WORK_NUDGE_RECOVER:-}" ] || return 0
    MARK="$1.$$.$RANDOM"
    unfinished_write
}

# unfinished_write [IDS] writes this run's file.
unfinished_write() {
    [ -z "$MARK" ] ||
        save_json "$MARK" "$(printf '%s %s\n%s' "$$" "$MARK_SINCE" "${1:-}")"
}

# read_window DURATION [MAX] prints the event window to read: DURATION, or one
# that reaches as far back before the oldest run taken over, up to MAX seconds.
read_window() {
    local seconds
    [ "$FIRST" -lt "$MARK_SINCE" ] || { echo "$1"; return 0; }
    seconds=$(( MARK_SINCE - FIRST + $(duration_to_seconds "$1") ))
    [ -z "${2:-}" ] || [ "$seconds" -le "$2" ] || seconds="$2"
    echo "${seconds}s"
}

# unfinished_done removes this run's file and those it took over.
unfinished_done() {
    local file
    while IFS= read -r file; do
        [ -z "$file" ] || rm -f "$file"
    done <<<"$LEFT$MARK"
}

# work_lock_break DIR removes the abandoned lock DIR, and fails when it is not
# abandoned or another run is breaking it.
work_lock_break() {
    local dir="$1" owner
    work_lock_stale "$dir" || return 1
    owner="$(cat "$dir/owner" 2>/dev/null)" || owner=""
    if ! mkdir "$dir/breaking" 2>/dev/null; then
        [ -z "$(find "$dir/breaking" -maxdepth 0 -mmin +$(( WORK_NUDGE_LOCK_STALE / 60 )) 2>/dev/null)" ] ||
            rmdir "$dir/breaking" 2>/dev/null || true
        return 1
    fi
    # Only the holder judged abandoned is removed, not one that took the lock
    # since.
    if [ "$(cat "$dir/owner" 2>/dev/null || true)" != "$owner" ]; then
        rmdir "$dir/breaking" 2>/dev/null || true
        return 1
    fi
    mv "$dir" "$dir.stale.$$" 2>/dev/null || return 1
    rm -rf "$dir.stale.$$"
}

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
                elif (now - $nudged) < $cooldown then "cooling"
                elif (now - $active) >= $quiet then "idle"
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

# send_nudge MEMBER [rig args...] TARGET MESSAGE [flags...] sends one work
# nudge. It succeeds when the nudge was delivered; 2 means gc queued a work
# notice, or holds one already, which NOTICES records; 3 means gc held it
# because MEMBER has claimed nothing since it was told (--unless-claim); 4
# means gc held it because a notice reached MEMBER since the pair's bead was
# open (--told-since), which TOLD_AT and TOLD_CLAIM describe.
# SENT_CLAIM is the bead the notified session had claimed.
send_nudge() {
    local member="$1"
    shift
    local out notice at
    local rc=0
    at="$(date -u +%s)"
    TOLD_AT=""
    TOLD_CLAIM=""
    # exec: gc is the script's own child, as when its output is not read.
    out="$(exec gc session nudge "$@" --work --bead "$PAIR_BEAD" --since "$PAIR_SINCE" \
        --hold-labels "$WORK_NUDGE_HOLD_LABELS" --json 2>/dev/null)" || rc=$?
    if [ "$rc" -ne 0 ]; then
        [ "$(printf '%s' "$out" | jq -r '.work_notice.held? // empty' 2>/dev/null)" = "told" ] || return 1
        TOLD_AT="$(printf '%s' "$out" | jq -r '.work_notice.delivered_at? // empty' 2>/dev/null)" || TOLD_AT=""
        [ -n "$TOLD_AT" ] || return 3
        TOLD_CLAIM="$(printf '%s' "$out" | jq -r '.work_notice.claim? // empty' 2>/dev/null)" || TOLD_CLAIM=""
        return 4
    fi
    SENT_CLAIM="$(printf '%s' "$out" | jq -r '.work_claim? // empty' 2>/dev/null)" || SENT_CLAIM=""
    notice="$(printf '%s' "$out" | jq -c "$WORK_NUDGE_JQ_LIB"'
        (.work_claim // "") as $claim
        | .work_notice? // empty | {id, added, expires: ((.expires_at | utc_epoch) // 0), claim: $claim}' 2>/dev/null)" || notice=""
    [ -n "$notice" ] || return 0
    NOTICES="$(printf '%s' "$NOTICES" | jq -c --arg m "$member" --argjson at "$at" --argjson n "$notice" '
        if $n.added then .[$m] = {id: $n.id, at: $at, expires: $n.expires, claim: $n.claim}
        elif .[$m] != null and .[$m].id != $n.id then del(.[$m])
        else . end')"
    return 2
}

# heard_holding prints, of the notice send_nudge answered 4 for, whether the
# session held a bead when it arrived: false when it had claimed none or the
# claimed bead was closed before it, true when that bead is still open. It
# fails when the notice does not count: the bead was closed in the same second
# or later, so the session may have taken the notice for the old bead's, or
# gc does not say.
heard_holding() {
    local holding
    if [ -z "$TOLD_CLAIM" ]; then
        echo false
        return 0
    fi
    # A subshell: set_rig_args sets the caller's rig.
    holding="$(
        set_rig_args "$TOLD_CLAIM"
        [ -z "$RIG_SUSPENDED" ] || exit 0
        gc bd show "$TOLD_CLAIM" ${RIG_ARG1:+"$RIG_ARG1" "$RIG_ARG2"} --json 2>/dev/null \
            | jq -r --arg told "$TOLD_AT" "$WORK_NUDGE_JQ_LIB"'
                (if type == "array" then .[0] else . end)
                | if .status == "closed" then
                    (.closed_at | utc_epoch) as $closed
                    | ($told | utc_epoch) as $at
                    | if $closed != null and $at != null and $closed < $at then "false" else empty end
                  elif (.status // "") != "" then "true"
                  else empty end' 2>/dev/null
    )" || holding=""
    [ -n "$holding" ] && echo "$holding"
}

# settle_notices UNKNOWN asks gc what became of the NOTICES of a pair that has
# lost UNKNOWN of them without an outcome, and sets SETTLED:
#   sent     a notice announced the pair;
#   unknown  one of NOTICES has no outcome yet and could still be delivered;
#   send     otherwise: NOTICES keeps those still queued.
# It sets SETTLED_UNKNOWN to the pair's new loss count, SETTLED_DELIVERED to
# "member<TAB>session<TAB>holding<TAB>claim" lines for the members a notice
# announced the pair to, SETTLED_WAITS to 1 while a notice
# has no outcome, and adds to PAIR_REFUSED, printed as SETTLED_REFUSED, the
# members whose notice was withdrawn because another seat holds the bead.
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
            ({keep: {}, delivered: [], waits: false, lost: false, elsewhere: []};
             ($by[$e.value.id] // {state: "unknown"}) as $s
             | if $s.state == "delivered" or $s.reason == "work-already-announced" then
                   .delivered += [[$e.key, ($e.value.session // $e.key), (if $e.value.holding then "true" else "false" end), ($e.value.claim // "")]]
               elif $s.state == "queued" then .keep[$e.key] = $e.value
               elif $s.state == "unknown" then
                   if $e.value.expires > now then .keep[$e.key] = $e.value | .waits = true
                   else .lost = true end
               elif $s.reason == "work-claimed-elsewhere" then .elsewhere += [$e.key]
               else . end)
        | .unknown = $unknown + (if .lost then 1 else 0 end)
        | .settled = (if .delivered != [] or .unknown >= $max then "sent" elif .waits then "unknown" else "send" end)')"
    SETTLED="$(printf '%s' "$result" | jq -r '.settled')"
    SETTLED_UNKNOWN="$(printf '%s' "$result" | jq -r '.unknown')"
    SETTLED_REFUSED="$(printf '%s' "$result" | jq -r '.elsewhere[]')"
    SETTLED_DELIVERED="$(printf '%s' "$result" | jq -r '.delivered[] | @tsv')"
    SETTLED_WAITS="$(printf '%s' "$result" | jq -r 'if .waits then 1 else 0 end')"
    NOTICES="$(printf '%s' "$result" | jq -c '.keep')"
}

# is_refused MEMBER: the member was told the pair's bead is another seat's.
is_refused() {
    case "$PAIR_REFUSED" in
        *" $1 "*) return 0 ;;
    esac
    return 1
}

# nudge_work_target route|assignee TARGET MESSAGE [rig args...] wakes the one
# session TARGET names, and succeeds when a nudge was delivered. It is nudged
# when idle, or when it has no active row (a nudge is what wakes an asleep
# seat). Rig args apply to an assignee only: gc.routed_to is city-qualified and
# may name a rig other than the bead's. A route to a pool base with active
# members goes to nudge_pool instead.
nudge_work_target() {
    local kind="$1" target="$2" message="$3"
    shift 3
    local rows="" state member rc
    local since=()
    read_sessions || return 1
    if [ "$kind" = "route" ]; then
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
            [ "$state" != "cooling" ] || PAIR_HELD=1
            [ "$state" = "idle" ] || return 1
            if was_woken "$member"; then
                PAIR_HELD=1
                PAIR_WOKEN=1
                return 1
            fi
        done <<<"$rows"
    fi
    # One attempt per target per run, delivered or not.
    WOKEN="$WOKEN$target "
    # A target with no active session is woken whatever reached it before.
    [ -z "$rows" ] || [ "$PAIR_OPEN" = "0" ] || since=(--told-since "$PAIR_OPEN")
    rc=0
    send_nudge "$target" "$@" "$target" "$message" ${since[@]+"${since[@]}"} || rc=$?
    if [ "$rc" -eq 4 ]; then
        if [ "$(heard_holding)" = "false" ]; then
            PAIR_HEARD=1
            return 0
        fi
        rc=0
        send_nudge "$target" "$@" "$target" "$message" || rc=$?
    fi
    if [ "$rc" -ne 0 ] && [ "$rc" -ne 2 ]; then
        [ -z "$rows" ] || PAIR_HELD=1
        return 1
    fi
    if [ -n "$rows" ]; then
        while IFS=$'\t' read -r state member; do
            WOKEN="$WOKEN$member "
        done <<<"$rows"
    fi
    return "$((rc == 0 ? 0 : 1))"
}

# told_entry ID prints "holding<TAB>claim" as recorded when the pool pair told
# the session ID, and fails when it has not: a restarted or recycled seat is a
# new session id, which was told nothing.
told_entry() {
    awk -F'\t' -v id="$1" '$1 == id { print $2 "\t" $3; found = 1; exit } END { exit !found }' <<<"$PAIR_TOLD"
}

# read_told KEY sets PAIR_TOLD to the sessions the pair KEY has told.
read_told() {
    PAIR_TOLD="$(printf '%s' "$PENDING" | jq -r --arg k "$1" \
        '.[$k].told // {} | to_entries[]
        | [.key, (if .value.holding then "1" else "0" end), (.value.claim // "")] | @tsv')"
}

# claim_closed ID succeeds when the bead ID, which a member had claimed, is
# closed. A read that fails, or a bead in a suspended rig, proves nothing.
claim_closed() {
    local status
    # A subshell: set_rig_args sets the caller's rig.
    status="$(
        set_rig_args "$1"
        [ -z "$RIG_SUSPENDED" ] || exit 0
        gc bd show "$1" ${RIG_ARG1:+"$RIG_ARG1" "$RIG_ARG2"} --json 2>/dev/null \
            | jq -r 'if type == "array" then .[0] else . end | .status // ""' 2>/dev/null
    )" || status=""
    [ "$status" = "closed" ]
}

# pool_told KEY ID MEMBER HOLDING CLAIM records that the session ID knows of the
# pair's work, and saves at once, so a run the order timeout kills does not tell
# it again.
pool_told() {
    pending_edit --arg k "$1" --arg id "$2" --arg m "$3" --argjson h "$4" --arg c "$5" \
        '.[$k].told[$id] = {name: $m, claim: $c, holding: $h}'
    save_pending
    read_told "$1"
}

# nudge_pool KEY TARGET MESSAGE, after read_sessions and read_claimable, tells
# the idle members of the pool TARGET of the pair KEY: first those it has not
# told, then, under WORK_NUDGE_REOFFER, those it has, which gc holds unless
# they claimed something since or the bead they held then is closed. Each group
# goes longest unnudged first. A member gc says has heard since the pair's bead
# was open (--told-since) is recorded as told without a send.
# It sets PAIR_SENT when a notice was delivered and PAIR_HELD when a member not
# yet told is to be told later.
nudge_pool() {
    local key="$1" target="$2" message="$3"
    local candidates pass state member id claim known free max rc
    local again entry holding released
    local since=()
    [ "$PAIR_OPEN" = "0" ] || since=(--told-since "$PAIR_OPEN")
    free="$(awk -F'\t' -v t="$target" '$2 == "free" && $3 == t && $4 == "-" { n++ } END { print n + 0 }' <<<"$READY_ROWS")"
    [ "$free" -gt 0 ] || free=1
    max="$free"
    [ -n "$PAIR_TOLD" ] || max=$((free + 1))
    candidates="$(awk -F'\t' -v t="$target" '$3 == t { print $7 "\t" $2 "\t" $1 "\t" ($6 == "-" ? $2 : $6) }' <<<"$SESSIONS" |
        LC_ALL=C sort -t "$(printf '\t')" -k1,1n -k2,2)"
    for pass in new ${WORK_NUDGE_REOFFER:+told}; do
        while IFS=$'\t' read -r _ member state id; do
            [ -n "$member" ] || continue
            known=new
            ! entry="$(told_entry "$id")" || known=told
            [ "$known" = "$pass" ] || continue
            holding="${entry%%$'\t'*}"
            claim="${entry#*$'\t'}"
            ! is_refused "$member" || continue
            if [ "$state" = "cooling" ] && [ "$known" = "new" ]; then
                PAIR_HELD=1
                continue
            fi
            [ "$state" = "idle" ] || continue
            if was_woken "$member"; then
                if [ "$known" = "new" ]; then
                    PAIR_HELD=1
                    PAIR_WOKEN=1
                fi
                continue
            fi
            again=()
            released=""
            if [ "$known" = "told" ]; then
                if [ "$holding" = "1" ] && claim_closed "$claim"; then
                    # It could not take the work while it held that bead.
                    released=1
                else
                    case "$HELD_CLAIMS" in
                        *" $member:$claim "*) continue ;;
                    esac
                    again=(--unless-claim "$claim")
                fi
            fi
            rc=0
            send_nudge "$member" "$member" "$message" --pool-max-told "$max" ${again[@]+"${again[@]}"} \
                ${since[@]+"${since[@]}"} || rc=$?
            if [ "$rc" -eq 4 ]; then
                if holding="$(heard_holding)"; then
                    pool_told "$key" "$id" "$member" "$holding" "$TOLD_CLAIM"
                    continue
                fi
                rc=0
                send_nudge "$member" "$member" "$message" --pool-max-told "$max" ${again[@]+"${again[@]}"} || rc=$?
            fi
            case "$rc" in
                0|2)
                    WOKEN="$WOKEN$member "
                    PAIR_WOKEN=1
                    holding=false
                    [ -z "$SENT_CLAIM" ] || claim_closed "$SENT_CLAIM" || holding=true
                    if [ "$rc" -eq 0 ]; then
                        PAIR_SENT=1
                        pool_told "$key" "$id" "$member" "$holding" "$SENT_CLAIM"
                    else
                        # What it held when told, for when the notice lands.
                        NOTICES="$(printf '%s' "$NOTICES" | jq -c --arg m "$member" --arg id "$id" --argjson h "$holding" '
                            if .[$m] != null then .[$m] += {session: $id, holding: $h} else . end')"
                    fi
                    ;;
                3) HELD_CLAIMS="$HELD_CLAIMS$member:$claim " ;;
                *)
                    if [ "$known" = "new" ] || [ -n "$released" ]; then
                        PAIR_HELD=1
                    fi
                    ;;
            esac
        done <<<"$candidates"
    done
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

# pending_due KEY EPOCH: the retry order leaves the pair KEY alone until EPOCH.
# An order that reads events does not put off a check already set: it does not
# tell members again, which may be what that check is for.
pending_due() {
    pending_edit --arg k "$1" --argjson at "$2" --arg reoffer "$WORK_NUDGE_REOFFER" \
        'if has($k) then .[$k] |= (.due = (if $reoffer == "" and .due != null and .due < $at then .due else $at end)) else . end'
}

# cooling_ends template|identity TARGET prints the epoch second the first of the
# target's cooling sessions stops cooling, or nothing when none is cooling.
cooling_ends() {
    awk -F'\t' -v mode="$1" -v t="$2" -v cooldown="$(duration_to_seconds "$WORK_NUDGE_COOLDOWN")" '
        $1 == "cooling" && ((mode == "template" && $3 == t) ||
            (mode == "identity" && ($2 == t || $4 == t || $5 == t || $6 == t))) {
            end = int($7) + cooldown
            if (!first || end < first) first = end
        }
        END { if (first) print first }' <<<"$SESSIONS"
}

# next_check KIND TARGET POOL prints when the retry order is to look again at
# the pair just tried: when the cooldown it waits on ends, else a recheck away.
next_check() {
    local now ends woken mode=identity
    now="$(date +%s)"
    if [ -z "$PAIR_HELD" ]; then
        # A queued notice is asked about after a cooldown.
        if [ "$NOTICES" = "{}" ]; then
            echo $((now + WORK_NUDGE_RECHECK))
        else
            echo $((now + $(duration_to_seconds "$WORK_NUDGE_COOLDOWN")))
        fi
        return 0
    fi
    [ -z "$3" ] || mode=template
    ends="$(cooling_ends "$mode" "$2")"
    [ -n "$ends" ] || [ "$1" != "assignee" ] || ends="$(cooling_ends template "$2")"
    if [ -n "$PAIR_WOKEN" ]; then
        woken=$((now + $(duration_to_seconds "$WORK_NUDGE_COOLDOWN")))
        if [ -z "$ends" ] || [ "$woken" -lt "$ends" ]; then
            ends="$woken"
        fi
    fi
    echo "${ends:-$((now + WORK_NUDGE_RETRY))}"
}

# pending_mark_open, after read_claimable, notes on each waiting pair whose
# bead is claimable the second it was first seen so (open). A bead that is not
# loses that, and with a route what was told of it, so it is announced again
# once it is. A routed bead someone is assigned loses the time too: a notice
# sent meanwhile says nothing of it.
pending_mark_open() {
    local bead claimable="" assigned
    assigned="$(awk -F'\t' '$4 != "-" { print $1 }' <<<"$READY_ROWS")"
    while IFS= read -r bead; do
        [ -n "$bead" ] || continue
        ! is_claimable "$bead" || claimable="$claimable$bead"$'\n'
    done <<<"$(printf '%s' "$PENDING" | jq -r '.[].bead')"
    pending_edit --arg ids "$claimable" --arg held "$assigned" '($ids | split("\n")) as $claimable
        | ($held | split("\n")) as $held
        | with_entries((.value.bead as $b | $claimable | index($b)) as $at
            | (.value.bead as $b | $held | index($b)) as $has
            | if .value.kind == "route" and $has != null then .value |= del(.open)
              elif $at != null then .value.open //= (now | floor)
              elif .value.kind == "route" then .value |= del(.told, .open)
              else .value |= del(.open) end)'
}

# pending_record STATE_FILE KEY records a pair as sent and takes it off the
# list, saving both.
pending_record() {
    state_mark "$2" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    save_state "$1"
    pending_drop "$2"
    save_pending
}

# pending_was_told KEY: the pool pair KEY has told a member.
pending_was_told() {
    [ "$(printf '%s' "$PENDING" | jq -r --arg k "$1" '(.[$k].told // {}) != {}')" = "true" ]
}

# pending_announced KEY: the pool pair KEY is recorded as sent and stays listed
# only to tell members again.
pending_announced() {
    [ "$(printf '%s' "$PENDING" | jq -r --arg k "$1" '.[$k].announced == true')" = "true" ]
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
    local rows key bead kind target expired warned since unknown message saved before sent member pool
    local session holding claim
    saved="$PENDING"
    pending_mark_open
    [ "$PENDING" = "$saved" ] || save_pending
    rows="$(printf '%s' "$PENDING" | jq -r --argjson keep "$retention" '
        to_entries | sort_by(.value.since, .key)[]
        | [.key, .value.bead, .value.kind, .value.target,
           (if now - .value.since > $keep then "1" else "0" end),
           (if .value.warned then "1" else "0" end),
           (.value.since | floor), (.value.unknown // 0), (.value.open // 0), .value.message]
        | @tsv')"
    [ -n "$rows" ] || return 0
    load_rigs
    while IFS=$'\t' read -r key bead kind target expired warned since unknown PAIR_OPEN message; do
        if state_has "$key" && ! pending_announced "$key"; then
            pending_drop "$key"
            continue
        fi
        if [ "$expired" = "1" ]; then
            if pending_announced "$key"; then
                pending_drop "$key"
            elif pending_was_told "$key"; then
                pending_record "$state_file" "$key"
            else
                pending_lose "$key" "not sent within the pending retention"
            fi
            continue
        fi
        set_rig_args "$bead"
        if [ -n "$RIG_SUSPENDED" ]; then
            pending_due "$key" $(($(date +%s) + WORK_NUDGE_RECHECK))
            continue
        fi
        if ! is_claimable "$bead"; then
            pending_due "$key" $(($(date +%s) + WORK_NUDGE_RECHECK))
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
        read_told "$key"
        PAIR_SENT=""
        PAIR_HELD=""
        PAIR_WOKEN=""
        PAIR_HEARD=""
        pool=""
        if [ "$kind" = "route" ] && read_sessions &&
            { [ -n "$(session_rows template "$target")" ] || [ -n "$PAIR_TOLD" ]; }; then
            pool=1
        fi
        # A pool that was told of a bead someone now holds needs no more telling.
        if [ "$kind" = "route" ] && [ "$NOTICES" = "{}" ] && [ "$PAIR_ASSIGNEE" != "-" ] &&
            { pending_announced "$key" || pending_was_told "$key"; }; then
            if pending_announced "$key"; then
                pending_drop "$key"
                save_pending
            else
                pending_record "$state_file" "$key"
            fi
            continue
        fi
        SETTLED=send
        SETTLED_DELIVERED=""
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
            # A notice delivered to one pool member leaves the others to tell.
            if [ -n "$pool" ] && [ -n "$SETTLED_DELIVERED" ]; then
                while IFS=$'\t' read -r member session holding claim; do
                    pool_told "$key" "$session" "$member" "$holding" "$claim"
                done <<<"$SETTLED_DELIVERED"
                if [ "$SETTLED_UNKNOWN" -lt "$WORK_NUDGE_UNKNOWN_MAX" ]; then
                    SETTLED=send
                    [ "$SETTLED_WAITS" = "0" ] || SETTLED=unknown
                fi
            fi
        fi
        sent=""
        if [ -n "$pool" ] && [ "$SETTLED" != "sent" ]; then
            # The pool is told of no bead someone is assigned.
            [ "$SETTLED" != "send" ] || [ "$PAIR_ASSIGNEE" != "-" ] || nudge_pool "$key" "$target" "$message"
            if [ "$SETTLED" = "send" ] && [ -z "$PAIR_HELD" ] && [ "$NOTICES" = "{}" ] &&
                pending_was_told "$key" && ! pending_announced "$key"; then
                state_mark "$key" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
                save_state "$state_file"
                pending_edit --arg k "$key" '.[$k].announced = true'
            fi
        elif [ "$SETTLED" = "sent" ]; then
            sent=1
        elif [ "$SETTLED" = "send" ]; then
            if [ "$kind" = "assignee" ]; then
                ! nudge_work_target assignee "$target" "$message" ${RIG_ARG1:+"$RIG_ARG1" "$RIG_ARG2"} || sent=1
            else
                ! nudge_work_target route "$target" "$message" || sent=1
            fi
        fi
        [ -z "$PAIR_SENT" ] || NUDGED=$((NUDGED + 1))
        if [ -z "$sent" ]; then
            # Saved at once, so a run the order timeout kills still knows them.
            [ "$NOTICES" = "$before" ] ||
                pending_edit --arg k "$key" --argjson n "$NOTICES" '.[$k].notices = $n'
            pending_due "$key" "$(next_check "$kind" "$target" "$pool")"
            [ "$PENDING" = "$saved" ] || save_pending
            continue
        fi
        [ -n "$pool$PAIR_HEARD" ] || NUDGED=$((NUDGED + 1))
        pending_record "$state_file" "$key"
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
    # Pairs already recorded as sent go first.
    keys="$(printf '%s' "$PENDING" | jq -r --argjson max "$WORK_NUDGE_PENDING_MAX" \
        'to_entries | sort_by((if .value.announced then 0 else 1 end), .value.since, .key)
        | .[0:([length - $max, 0] | max)][] | .key')"
    [ -n "$keys" ] || return 0
    while IFS= read -r key; do
        if pending_announced "$key"; then
            pending_drop "$key"
        elif pending_was_told "$key"; then
            state_mark "$key" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
            pending_drop "$key"
        else
            pending_lose "$key" "the waiting list is full ($WORK_NUDGE_PENDING_MAX)"
        fi
    done <<<"$keys"
}
