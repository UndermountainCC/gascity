#!/usr/bin/env bash
# work_nudge.sh — which beads a work nudge may announce, and which sessions it
# may wake. Sourced after state_lib.sh by the orders that nudge for work.
# Notices about human gates do not use it: a gate asks for the decision that
# would lift a hold.
#
# A bead is claimable when gc's ready query lists it (so it is not deferred,
# waiting on a future defer_until, or held by an open blocker), it carries no
# hold label, and its hold.until metadata (a UTC timestamp) is not in the
# future.
#
# A routed target's session is woken only when it is idle: its last activity is
# at least GC_WORK_NUDGE_IDLE_AFTER old and no nudge was delivered to it within
# GC_WORK_NUDGE_COOLDOWN. A session that reports neither time is idle.

WORK_NUDGE_HOLD_LABELS="${GC_WORK_NUDGE_HOLD_LABELS:-hold:mayor,hold:external,awaiting-owner}"
WORK_NUDGE_IDLE_AFTER="${GC_WORK_NUDGE_IDLE_AFTER:-90s}"
WORK_NUDGE_COOLDOWN="${GC_WORK_NUDGE_COOLDOWN:-3m}"

# Ids of the claimable beads, one per line, once read_claimable has succeeded.
CLAIMABLE=""
CLAIMABLE_READ=""
# Why the claimable beads could not be read; empty while they have not failed.
CLAIMABLE_ERROR=""
# Sessions already woken by this run.
WOKEN=" "

# Convert a simple Go-style duration (Ns/Nm/Nh) to whole seconds.
duration_to_seconds() {
    case "$1" in
        *h) echo $(( ${1%h} * 3600 )) ;;
        *m) echo $(( ${1%m} * 60 )) ;;
        *s) echo "${1%s}" ;;
        *)  echo "$1" ;;
    esac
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
        ! CLAIMABLE="$(printf '%s' "$listing" | jq -r --arg holds "$WORK_NUDGE_HOLD_LABELS" '
            ($holds | split(",")) as $holds
            | (now | todateiso8601) as $now
            | .[]
            | select(((.labels // []) | any(.[]; . as $l | any($holds[]; . == $l)) | not)
                     and (((.metadata // {})["hold.until"] // "" | tostring) <= $now))
            | .id')"; then
        CLAIMABLE=""
        CLAIMABLE_ERROR="gc ready answered without a readable JSON array"
        return 1
    fi
    CLAIMABLE_READ=1
}

# is_claimable ID, after read_claimable.
is_claimable() {
    # A here-string, not a pipe: grep -q exits at the first match, and under
    # pipefail the writer's SIGPIPE would turn that match into a miss.
    grep -Fxq -- "$1" <<<"$CLAIMABLE"
}

# nudge_routed_target TARGET MESSAGE wakes the sessions a gc.routed_to target
# names. A multi-session pool routes to the pool BASE
# (NormalizePoolRouteTarget collapses slot -> base), which is the members'
# `template`, not a session name, and `gc session nudge` cannot target it. So
# the active members are listed by template and each idle one is nudged. A
# target with no members (a single-session agent, or an explicit slot name) is
# nudged directly. Succeeds when a nudge was delivered; fails, so the caller
# records nothing, when none was, including when no member is idle. No --rig:
# gc.routed_to is city-qualified and may name a rig other than the bead's.
nudge_routed_target() {
    local target="$1"
    local message="$2"
    local listing members idle member sent=1
    listing="$(gc session list --json --state active --template "$target" 2>/dev/null)" || return 1
    printf '%s' "$listing" | json_is object || return 1
    members="$(printf '%s' "$listing" | jq -r \
        --argjson quiet "$(duration_to_seconds "$WORK_NUDGE_IDLE_AFTER")" \
        --argjson cooldown "$(duration_to_seconds "$WORK_NUDGE_COOLDOWN")" '
        def older_than($s):
            (. // "") as $t
            | $t == "" or (now - ($t | sub("\\.[0-9]+"; "") | fromdateiso8601? // 0)) >= $s;
        (.sessions // [])[]
        | [(if (.last_active | older_than($quiet))
               and (.last_nudge_delivered_at | older_than($cooldown))
            then "idle" else "busy" end),
           (.name // .id)]
        | @tsv' 2>/dev/null)" || return 1
    if [ -z "$members" ]; then
        gc session nudge "$target" "$message" >/dev/null 2>&1
        return
    fi
    while IFS="$(printf '\t')" read -r idle member; do
        [ "$idle" = "idle" ] && [ -n "$member" ] || continue
        case "$WOKEN" in *" $member "*) continue ;; esac
        if gc session nudge "$member" "$message" >/dev/null 2>&1; then
            WOKEN="$WOKEN$member "
            sent=0
        fi
    done <<MEMBERS
$members
MEMBERS
    return "$sent"
}
