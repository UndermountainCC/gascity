#!/usr/bin/env bash
# retry-work-nudges - send what nudge-on-route and cascade-nudge-on-blocker-close
# left on their waiting lists, without waiting for another event.
#
# Runs on a cooldown. A pair waits when its target was busy or just nudged, when
# gc held the notice, or when a pool has more members to tell (work_nudge.sh).
# The event orders retest it only when they next run, which may be never.
#
# With no pair due (work_nudge.sh) it exits after reading the two files: no gc
# call and no write. An order holding the lock is already sending, so this run
# skips.
#
# Env: the event orders' GC_WORK_NUDGE_* and *_PENDING_RETENTION settings.
# A per-order override of an event order is not seen here.

set -euo pipefail

CITY="${GC_CITY:-.}"
PACK_STATE_DIR="${GC_PACK_STATE_DIR:-${GC_CITY_RUNTIME_DIR:-$CITY/.gc/runtime}/packs/core}"
ROUTE_PENDING="$PACK_STATE_DIR/nudge-on-route-pending.json"
CASCADE_PENDING="$PACK_STATE_DIR/cascade-nudge-on-blocker-close-pending.json"

due=""
for file in "$ROUTE_PENDING" "$CASCADE_PENDING"; do
    content="$(cat "$file" 2>/dev/null)" || content=""
    case "$content" in
        ""|"{}") ;;
        *)
            # Anything but "no pair is due" is left to the checks below.
            [ "$(printf '%s' "$content" |
                jq -r '[.[] | select((.due? // 0) <= now)] | length' 2>/dev/null)" = "0" ] || due=1
            ;;
    esac
done
[ -n "$due" ] || exit 0

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
. "$SCRIPT_DIR/_bd_trace.sh" "retry-work-nudges"
. "$SCRIPT_DIR/order_outcome.sh"
. "$SCRIPT_DIR/state_lib.sh"
. "$SCRIPT_DIR/work_nudge.sh"

if ! command -v jq >/dev/null 2>&1; then
    echo "retry-work-nudges: jq not found" >&2
    exit 1
fi

work_lock "$PACK_STATE_DIR/work-nudge.lock" 0 || exit 0
WORK_NUDGE_REOFFER=1

# retry STATE_FILE PENDING_FILE RETENTION sends one order's waiting pairs.
retry() {
    local before
    load_state "$1"
    # A damaged record cannot say what was sent: the list's own order heals it.
    [ -z "$STATE_DAMAGED" ] || return 0
    load_pending "$2"
    [ "$PENDING" != "{}" ] || return 0
    if ! read_claimable; then
        echo "retry-work-nudges: $CLAIMABLE_ERROR; unsent pairs wait" >&2
        order_outcome_scope_skipped "gc ready" "$CLAIMABLE_ERROR; unsent pairs wait"
        return 0
    fi
    before="$STATE"
    pending_process "$1" "$(duration_to_seconds "$3")"
    [ "$STATE" = "$before" ] || save_state "$1"
    save_pending
}

retry "$PACK_STATE_DIR/nudge-on-route-state.json" "$ROUTE_PENDING" \
    "${GC_NUDGE_ON_ROUTE_PENDING_RETENTION:-24h}"
retry "$PACK_STATE_DIR/cascade-nudge-on-blocker-close-state.json" "$CASCADE_PENDING" \
    "${GC_CASCADE_NUDGE_PENDING_RETENTION:-24h}"

order_outcome_write
echo "retry-work-nudges: nudged $NUDGED"
