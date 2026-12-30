#!/usr/bin/env bash
# cascade-nudge-on-blocker-close — notify dependents when a blocker closes.
#
# When a blocker bead closes (linked via `gc bd dep <dependent> --blocks
# <blocker>`), the owner of each dependent has no event-driven signal that
# work can resume: they poll, get nudged by hand, or miss the unblock.
#
# This order subscribes to bead.closed events. For each closed bead it
# resolves the dependents linked by a `blocks` dependency and nudges every
# dependent that no blocker still holds once this one has closed (see
# still_held): at the assignee when one holds the bead, else at its
# gc.routed_to target (the graph.v2 claim shape leaves the assignee empty until
# a session claims the step). A routed target may be a pool base. The nudge
# goes out once the dependent is claimable and the session idle; until then the
# pair waits in cascade-nudge-on-blocker-close-pending.json (see
# work_nudge.sh). Idempotent: a given (blocker, dependent) pair is nudged at
# most once. Dedup state lives in
# $GC_PACK_STATE_DIR/cascade-nudge-on-blocker-close-state.json, so it is
# both city- and pack-scoped — multi-city installs never cross-pollinate. A
# state file that exists but holds no JSON object has lost that record: the
# run that finds it records the pairs it sees without nudging them.
#
# Event contract note: the close transition emits `bead.closed`, not
# `bead.updated` (a closed bead only emits bead.updated on a later
# metadata edit), so subscribing to bead.closed fires on the transition
# this order cares about. Delivery is at least once: one close can reach
# the bus twice (from the closing process and from the controller's
# cache), and the blocker list and the per-pair dedup absorb the repeat.
#
# Cross-rig blocker chains within a city are supported via a prefix->rig
# lookup so `gc bd dep list` and `gc session nudge` are scoped to the rig that
# owns each bead. The dep lookup routes through `gc bd` (not bare `bd`) so the
# wrapper runs bd in the owning rig's directory; `--rig` is a gc flag, not a
# bd flag. Cross-city cascade is out of scope.
#
# Runs as an exec order (no LLM, no agent, no wisp).
set -euo pipefail

__SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/_bd_trace.sh" "cascade-nudge-on-blocker-close"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/order_outcome.sh"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/state_lib.sh"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/work_nudge.sh"

# jq is a hard dependency: it decodes the event stream and the dependency
# records. Without it every cascade would be silently skipped. Fail loud.
if ! command -v jq >/dev/null 2>&1; then
    echo "cascade-nudge-on-blocker-close: jq is required but not found in PATH" >&2
    exit 1
fi

CITY="${GC_CITY:-.}"
# Event lookback window. Must exceed the controller's event-trigger eval
# cadence so no close event is missed between runs.
LOOKBACK="${GC_CASCADE_NUDGE_LOOKBACK:-5m}"
# Dedup entries older than this are pruned so the state file stays bounded.
# Must exceed LOOKBACK. Accepts a simple Ns / Nm / Nh duration.
RETENTION="${GC_CASCADE_NUDGE_RETENTION:-1h}"
# How long an unsent pair waits before it is dropped.
PENDING_RETENTION="${GC_CASCADE_NUDGE_PENDING_RETENTION:-24h}"

PACK_STATE_DIR="${GC_PACK_STATE_DIR:-${GC_CITY_RUNTIME_DIR:-$CITY/.gc/runtime}/packs/core}"
STATE_FILE="$PACK_STATE_DIR/cascade-nudge-on-blocker-close-state.json"
PENDING_PATH="$PACK_STATE_DIR/cascade-nudge-on-blocker-close-pending.json"
mkdir -p "$PACK_STATE_DIR"

load_rigs

# still_held reports what still holds dependent $1 once $2, the blocker whose
# close is being handled, has closed. A `blocks` blocker holds by gc's
# readiness rule (beads.DependencySatisfied over beads.ReadinessWorkOutcome):
# while it is not closed, and, once closed, while it closed blocked
# (gc.work_outcome=blocked) unless it is a formula step (gc.step_ref set)
# whose gc.outcome is pass. A pinned blocker holds whichever read serves it:
# the bd passthrough reports it "pinned", and the in-process class-binding
# read folds it to "open". bd's own readiness counts it satisfied, so a
# dependent only a pinned blocker holds goes unnudged; a seat parked on that
# dependent still wakes, because the park reads the store's ready query (gc
# itself never pins a bead, and a pinned bead never closes). It prints "self"
# when $2's own blocked close holds the dependent, whether or not another
# blocker does too; "other" when only another blocker holds it; and nothing
# when no blocker is known to. Only a close that may have unblocked the
# dependent is worth a nudge: while a blocker holds it, its assignee or routed
# target has nothing to do, and a nudge to an asleep seat parked on it would
# wake that seat for nothing (it wakes on its own once the dependent is
# ready). A row this read cannot judge holds nothing: an external row (a
# blocker outside the dependent's store, whose status this read does not
# have), a row with no status, and $2 read before its close. A read that
# fails, or that cannot be parsed, proves nothing either: it holds nothing, and
# the claimable and idle tests (work_nudge.sh) still decide when the nudge goes
# out. Uses the dependent's rig args.
still_held() {
    _down="$(gc bd dep list "$1" ${RIG_ARG1:+"$RIG_ARG1" "$RIG_ARG2"} \
            --direction=down --type=blocks --json 2>/dev/null)" || return 0
    printf '%s' "$_down" | jq -r --arg b "$2" '
        def closed_blocked:
            (.metadata // {}) as $m
            | .status == "closed"
              and $m["gc.work_outcome"] == "blocked"
              and (($m["gc.step_ref"] // "") == "" or $m["gc.outcome"] != "pass");
        def holds:
            if .external == true or (.status // "") == "" then false
            else .status != "closed" or closed_blocked end;
        if any(.[]; .id == $b and closed_blocked) then "self"
        elif any(.[]; .id != $b and holds) then "other"
        else empty end' 2>/dev/null || true
}

# Pull recent bead.closed events. Best-effort: a read failure must not
# crash the controller's order loop. The unfinished file has it read again.
unfinished_begin "$PACK_STATE_DIR/cascade-nudge-on-blocker-close-unfinished" \
    "$(duration_to_seconds "$PENDING_RETENTION")"
# No wider than RETENTION: the record of an older close is pruned, so reading it
# again would announce it again.
EVENTS="$(gc events --type bead.closed \
    --since "$(read_window "$LOOKBACK" "$(duration_to_seconds "$RETENTION")")" 2>/dev/null)" || exit 0

BLOCKERS="$(printf '%s\n' "$EVENTS" \
    | jq -r '.payload.bead.id // empty' 2>/dev/null)" || BLOCKERS=""
# Written before the wait for the lock, which the order timeout can end.
unfinished_write "$BLOCKERS"
# The closes of the runs taken over are read from their files: they may have
# left the lookback.
BLOCKERS="$(printf '%s\n%s' "$BLOCKERS" "$LEFT_IDS" | sort -u)"

# Another order may be sending from a waiting list: wait for it. Past the wait
# nothing is written, and this run's unfinished file has it done later.
work_lock "$PACK_STATE_DIR/work-nudge.lock" "$WORK_NUDGE_LOCK_WAIT" || {
    echo "cascade-nudge-on-blocker-close: the work nudge lock is still held; leaving this run unfinished" >&2
    exit 0
}

# Load dedup state (object mapping "<blocker>|<dependent>" -> ISO timestamp).
load_state "$STATE_FILE"
load_pending "$PENDING_PATH"
if [ -z "$BLOCKERS" ] && [ "$PENDING" = "{}" ]; then
    # No close in the lookback, so there is no history to record: write the
    # empty object and act on the next close.
    [ -z "$STATE_DAMAGED" ] || save_state "$STATE_FILE"
    unfinished_done
    exit 0
fi

NOW="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
while IFS= read -r blocker; do
    [ -n "$blocker" ] || continue

    set_rig_args "$blocker"
    [ -z "$RIG_SUSPENDED" ] || continue
    DEPS="$(gc bd dep list "$blocker" ${RIG_ARG1:+"$RIG_ARG1" "$RIG_ARG2"} \
            --direction=up --type=blocks --json 2>/dev/null)" || continue
    if [ -z "$DEPS" ] || [ "$DEPS" = "[]" ]; then continue; fi

    # Dependents that are still open/deferred and have somewhere to send the
    # wake-up: an assigned dependent is nudged at its assignee; an unassigned
    # one is nudged at its gc.routed_to target (the graph.v2 claim shape
    # keeps the assignee empty until a session claims). The kind column
    # dispatches the two deliveries and keeps every field non-empty, so the
    # tab-separated read cannot collapse a column; a malformed row (metadata
    # a string, gc.routed_to a number) is dropped alone, not the blocker's
    # whole row set.
    ROWS="$(printf '%s' "$DEPS" \
        | jq -r '.[]
                 | select(.status == "open" or .status == "deferred")
                 | ((.assignee | strings) // "") as $assignee
                 | ((.metadata | objects | .["gc.routed_to"] | strings) // "") as $route
                 | if $assignee != "" then [.id, "assignee", $assignee]
                   elif $route != "" then [.id, "route", $route]
                   else empty end
                 | @tsv' 2>/dev/null)" || ROWS=""
    [ -n "$ROWS" ] || continue

    while IFS="$(printf '\t')" read -r dep_id dep_kind target; do
        if [ -z "$dep_id" ] || [ -z "$dep_kind" ] || [ -z "$target" ]; then continue; fi
        key="$blocker|$dep_id"
        if state_has "$key"; then
            state_mark "$key" "$NOW"
            continue
        fi
        ! pending_has "$key" || continue
        set_rig_args "$dep_id"
        [ -z "$RIG_SUSPENDED" ] || continue
        # A dependent this blocker's own blocked close holds is not
        # recorded, whether or not another blocker holds it too: this
        # blocker's later close that passes is this same pair, and must
        # still nudge. A dependent only another blocker holds has its pair
        # recorded as handled, so the lookback's later runs do not read its
        # blockers again: the close of its last blocker is its own
        # (blocker, dependent) pair, and nudges.
        case "$(still_held "$dep_id" "$blocker")" in
            other)
                state_mark "$key" "$NOW"
                continue
                ;;
            # Left unrecorded, so each later run in the lookback reads its
            # blockers again: one dep list per such dependent per run.
            self) continue ;;
        esac
        read_claimable || true
        if [ -n "$STATE_DAMAGED" ] && is_claimable "$dep_id"; then
            state_mark "$key" "$NOW"
            continue
        fi
        if [ "$dep_kind" = "assignee" ]; then
            msg="blocker $blocker closed — your dependent $dep_id may be unblocked"
        else
            msg="blocker $blocker closed — routed dependent $dep_id may be ready to claim"
        fi
        pending_add "$key" "$dep_id" "$dep_kind" "$target" "$msg"
        # Saved at once: no later run reads this close once it leaves the
        # lookback, so a run the order timeout kills must leave the pair behind.
        save_pending
    done <<EOF
$ROWS
EOF
done <<EOF
$BLOCKERS
EOF
# Every pair of these closes is saved.
unfinished_done

[ "$PENDING" = "{}" ] || read_claimable || true
if [ -n "$CLAIMABLE_ERROR" ]; then
    echo "cascade-nudge-on-blocker-close: $CLAIMABLE_ERROR; unsent pairs wait for a later run" >&2
    order_outcome_set skipped "$CLAIMABLE_ERROR"
    # A damaged file stays damaged until a run can record what it sees.
    if [ -n "$STATE_DAMAGED" ]; then
        order_outcome_write
        exit 0
    fi
else
    pending_process "$STATE_FILE" "$(duration_to_seconds "$PENDING_RETENTION")"
fi

# Prune entries older than RETENTION so the state file stays bounded.
state_prune "$(duration_to_seconds "$RETENTION")"
save_state "$STATE_FILE"
save_pending
order_outcome_write

if [ "$NUDGED" -gt 0 ]; then
    echo "cascade-nudge-on-blocker-close: nudged $NUDGED dependent(s)"
fi
