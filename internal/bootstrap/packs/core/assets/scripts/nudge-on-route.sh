#!/usr/bin/env bash
# nudge-on-route — wake the target session the moment a bead is routed to it.
#
# `gc sling` does not nudge warm-idle workers (issue #1129, closed by
# design: cities that reuse warm workers were told to "introduce orders
# that trigger on new beads being created and manually nudge the workers
# in the warm set"). Without that nudge, a bead whose metadata.gc.routed_to
# is newly set or changed sits unclaimed against any worker that is not
# currently in an active turn cycle.
#
# This order is exactly that workaround, shipped. It subscribes to
# bead.updated events; whenever a bead carries a gc.routed_to target it nudges
# that target, or the idle members of the pool it names, once the bead is
# claimable and the session idle. Until then the pair waits in
# nudge-on-route-pending.json (see work_nudge.sh).
# Idempotent: a given (bead, routed_to) pair is nudged at most once. Dedup
# state lives in $GC_PACK_STATE_DIR/nudge-on-route-state.json, so it is both
# city- and pack-scoped — multi-city installs never cross-pollinate. A state
# file that exists but holds no JSON object has lost that record; with no seq
# mark to cut history either, the run that finds it records the routings it
# sees without nudging them.
#
# Two event sources, one window. Routing is often stamped in the CREATE
# payload (`gc order run`, formula pours, poured step beads), so the only
# lifecycle event such a bead ever emits before it is claimed is
# bead.created (#4382); bead.updated alone misses every one of them. And
# the controller fires this order on its own dispatch cadence — under
# max_dispatches_per_tick that can be many minutes apart — while a fixed
# wall-clock lookback only sees the last couple of minutes, so events
# between two runs were dropped. Each run therefore processes every
# bead.created/bead.updated event with seq > the high-water seq recorded by
# the previous run (bounded by WINDOW), and records the new high-water mark.
#
# Runs as an exec order (no LLM, no agent, no wisp).
set -euo pipefail

__SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/_bd_trace.sh" "nudge-on-route"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/order_outcome.sh"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/state_lib.sh"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/work_nudge.sh"

# jq is a hard dependency: without it the event stream cannot be decoded
# and every nudge would be silently skipped. Fail loud at startup.
if ! command -v jq >/dev/null 2>&1; then
    echo "nudge-on-route: jq is required but not found in PATH" >&2
    exit 1
fi

CITY="${GC_CITY:-.}"
# Upper bound on how far back one run reads. The real cut is the persisted
# high-water seq; this only bounds the read (and is the lookback on the very
# first run, when no seq has been recorded yet).
WINDOW="${GC_NUDGE_ON_ROUTE_WINDOW:-${GC_NUDGE_ON_ROUTE_LOOKBACK:-1h}}"
# Dedup entries older than this are pruned so the state file stays bounded.
# Must comfortably exceed WINDOW so an active routing — which keeps
# re-emitting bead.updated as the reconciler refreshes it — is never
# pruned and re-nudged. Accepts a simple Ns / Nm / Nh duration.
RETENTION="${GC_NUDGE_ON_ROUTE_RETENTION:-2h}"
# How long an unsent pair waits before it is dropped.
PENDING_RETENTION="${GC_NUDGE_ON_ROUTE_PENDING_RETENTION:-24h}"
NUDGE_MESSAGE="${GC_NUDGE_ON_ROUTE_MESSAGE:-check for assigned work}"

PACK_STATE_DIR="${GC_PACK_STATE_DIR:-${GC_CITY_RUNTIME_DIR:-$CITY/.gc/runtime}/packs/core}"
STATE_FILE="$PACK_STATE_DIR/nudge-on-route-state.json"
PENDING_PATH="$PACK_STATE_DIR/nudge-on-route-pending.json"
# Highest event seq processed by the previous run (a bare integer).
SEQ_FILE="$PACK_STATE_DIR/nudge-on-route-seq"
mkdir -p "$PACK_STATE_DIR"

# Pull recent events. Best-effort: a read failure (API down) must not crash
# the controller's order loop. One unfiltered read: `gc events --type` takes
# a single exact type and both bead.created and bead.updated are needed.
# The unfinished file stays until this run's pairs are saved: the seq mark has
# not moved, so the run that takes it over reads the same events.
unfinished_begin "$PACK_STATE_DIR/nudge-on-route-unfinished" "$(duration_to_seconds "$PENDING_RETENTION")"
EVENTS="$(gc events --since "$(read_window "$WINDOW")" 2>/dev/null)" || exit 0

# Another order may be sending from a waiting list: wait for it. Past the wait
# nothing is written, and this run's unfinished file has it done later.
work_lock "$PACK_STATE_DIR/work-nudge.lock" "$WORK_NUDGE_LOCK_WAIT" || {
    echo "nudge-on-route: the work nudge lock is still held; leaving this run unfinished" >&2
    exit 0
}

# Load dedup state (object mapping "<bead>|<routed_to>" -> ISO timestamp).
load_state "$STATE_FILE"
load_pending "$PENDING_PATH"
if [ -z "$EVENTS" ] && [ "$PENDING" = "{}" ]; then
    # Nothing in the window, so there is no history to record.
    [ -z "$STATE_DAMAGED" ] || save_state "$STATE_FILE"
    unfinished_done
    exit 0
fi

LAST_SEQ="$(cat "$SEQ_FILE" 2>/dev/null || true)"
case "$LAST_SEQ" in ''|*[!0-9]*) LAST_SEQ=0 ;; esac

# Newest event seq this run read (the next high-water mark).
HEAD_SEQ="$(printf '%s\n' "$EVENTS" | jq -r '.seq // 0' 2>/dev/null | sort -n | tail -1)" || HEAD_SEQ=""
case "$HEAD_SEQ" in ''|*[!0-9]*) HEAD_SEQ=0 ;; esac
# Event log reset/rebuilt below our mark: start over rather than wedge.
if [ "$LAST_SEQ" -gt 0 ] && [ "$HEAD_SEQ" -gt 0 ] && [ "$HEAD_SEQ" -lt "$LAST_SEQ" ]; then
    echo "nudge-on-route: event seq went backwards ($HEAD_SEQ < $LAST_SEQ); resetting mark" >&2
    LAST_SEQ=0
fi

# Warn when the read did not reach back to the previous mark (the walk was
# bounded by WINDOW or truncated): routings in that gap are not seen.
MIN_SEQ="$(printf '%s\n' "$EVENTS" | jq -r '.seq // empty' 2>/dev/null | sort -n | head -1)" || MIN_SEQ=""
case "$MIN_SEQ" in ''|*[!0-9]*) MIN_SEQ=0 ;; esac
if [ "$LAST_SEQ" -gt 0 ] && [ "$MIN_SEQ" -gt $((LAST_SEQ + 1)) ]; then
    echo "nudge-on-route: events $((LAST_SEQ + 1))..$((MIN_SEQ - 1)) were not read (outside WINDOW or truncated walk); routings in that range are skipped" >&2
fi

# Reduce to unique "<bead_id>\t<routed_to>\t<status>" rows from events newer
# than the previous run's high-water seq, with the status of the pair's latest
# event. Only events that actually carry a non-empty gc.routed_to target are
# considered. The bead payload is read as (.payload.bead // .payload): the API
# envelope wraps the bead under .payload.bead while the `gc events` local
# fallback emits the bead fields directly under .payload (#5968) — same
# normalization as the sibling notify-on-human-gate-creation.sh.
PAIRS="$(printf '%s\n' "$EVENTS" \
    | jq -rs --argjson last "$LAST_SEQ" '
        reduce (.[]
                | select((.seq // 0) > $last
                         and (.type == "bead.created" or .type == "bead.updated"))
                | (.payload.bead // .payload)
                | select(.metadata."gc.routed_to" != null
                         and .metadata."gc.routed_to" != "")) as $b
            ({}; .[[$b.id, $b.metadata."gc.routed_to"] | @tsv] = ((($b.status | strings) // "") | if . == "" then "-" else . end))
        | to_entries[] | "\(.key)\t\(.value)"' 2>/dev/null \
    | sort)" || PAIRS=""

# Advance the high-water mark to the newest event seen, regardless of type,
# so the next run starts exactly where this one stopped. A pair that could not
# be sent does not hold it back: it waits in the pending file, which is saved
# first.
advance_seq() {
    [ "$HEAD_SEQ" -gt "$LAST_SEQ" ] || return 0
    _tmp="$(mktemp "$PACK_STATE_DIR/.nudge-on-route-seq.XXXXXX")"
    printf '%s\n' "$HEAD_SEQ" > "$_tmp"
    mv -f "$_tmp" "$SEQ_FILE"
}

# A damaged dedup file with no seq mark: nothing says which routings in the
# window were already nudged, so this run records the claimable ones instead.
SEEDING=""
if [ -n "$STATE_DAMAGED" ] && [ "$LAST_SEQ" -eq 0 ]; then
    SEEDING=1
fi
if [ -z "$PAIRS" ] && [ "$PENDING" = "{}" ]; then
    [ -z "$STATE_DAMAGED" ] || save_state "$STATE_FILE"
    advance_seq
    unfinished_done
    exit 0
fi

if ! read_claimable; then
    # Keep the seq mark and the state, so the next run reads these events again,
    # and queue the new pairs: a read that stays broken can outlast WINDOW. Not
    # while seeding, whose pairs may have been nudged already.
    if [ -z "$SEEDING" ]; then
        while IFS="$(printf '\t')" read -r bead_id routed_to status; do
            if [ -z "$bead_id" ] || [ -z "$routed_to" ]; then continue; fi
            key="$bead_id|$routed_to"
            if ! state_has "$key" && waiting_status "$status"; then
                pending_add "$key" "$bead_id" route "$routed_to" "$NUDGE_MESSAGE"
            fi
        done <<EOF
$PAIRS
EOF
        save_pending
    fi
    unfinished_done
    echo "nudge-on-route: $CLAIMABLE_ERROR; no routing was nudged (will retry next run)" >&2
    order_outcome_set skipped "$CLAIMABLE_ERROR"
    order_outcome_write
    exit 0
fi

NOW="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
while IFS="$(printf '\t')" read -r bead_id routed_to status; do
    if [ -z "$bead_id" ] || [ -z "$routed_to" ]; then continue; fi
    key="$bead_id|$routed_to"
    if state_has "$key"; then
        # Already nudged. Refresh last-seen so this still-active routing is
        # not pruned and re-nudged while it keeps re-emitting.
        state_mark "$key" "$NOW"
        continue
    fi
    if ! is_claimable "$bead_id"; then
        # A claimed bead's heartbeats carry its route; they wake nobody.
        if ! waiting_status "$status"; then
            pending_drop "$key"
            continue
        fi
    elif [ -n "$SEEDING" ] && ! pending_has "$key"; then
        state_mark "$key" "$NOW"
        continue
    fi
    pending_add "$key" "$bead_id" route "$routed_to" "$NUDGE_MESSAGE"
done <<EOF
$PAIRS
EOF
pending_process "$STATE_FILE" "$(duration_to_seconds "$PENDING_RETENTION")"

# Prune entries older than RETENTION so the state file stays bounded.
state_prune "$(duration_to_seconds "$RETENTION")"
save_state "$STATE_FILE"
save_pending
advance_seq
unfinished_done
order_outcome_write

if [ "$NUDGED" -gt 0 ]; then
    echo "nudge-on-route: nudged $NUDGED newly-routed bead(s)"
fi
