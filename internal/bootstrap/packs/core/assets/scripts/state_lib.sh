#!/usr/bin/env bash
# state_lib.sh — the JSON-object state file behind an order's dedup, and the
# type check for a command's JSON answer.
#
# jq 1.6 exits 0 from `jq -e` on empty input, so an exit-code check accepts an
# empty answer as the expected type, and reads a blank state file as state that
# already has every key. These helpers compare what jq prints instead.

# json_is TYPE: stdin holds exactly one JSON value, of TYPE ("object",
# "array"). Empty input, a second value and unparseable text all fail.
json_is() {
    [ "$(jq -rs --arg type "$1" 'length == 1 and (.[0] | type) == $type' 2>/dev/null)" = "true" ]
}

# load_state FILE sets STATE to the object FILE holds, else {}. STATE_DAMAGED
# is non-empty when FILE exists but does not hold one JSON object, so whatever
# it recorded is lost. A missing file is a first run, not damage.
load_state() {
    local content
    STATE='{}'
    STATE_DAMAGED=""
    [ -e "$1" ] || return 0
    content="$(cat "$1" 2>/dev/null)" || content=""
    if printf '%s' "$content" | json_is object; then
        STATE="$content"
    else
        STATE_DAMAGED=1
    fi
}

# state_edit [jq args...] FILTER applies FILTER to STATE. STATE is kept as it
# was when the filter fails or yields something other than an object, so a bad
# edit cannot blank the file.
state_edit() {
    local next
    if next="$(printf '%s' "$STATE" | jq "$@")" && printf '%s' "$next" | json_is object; then
        STATE="$next"
    else
        echo "state_lib: a state edit failed; keeping the previous state" >&2
    fi
}

# state_has KEY succeeds when STATE records KEY.
state_has() {
    [ "$(printf '%s' "$STATE" | jq -r --arg k "$1" 'has($k)' 2>/dev/null)" = "true" ]
}

# state_mark KEY TIMESTAMP records KEY.
state_mark() {
    state_edit --arg k "$1" --arg now "$2" '.[$k] = $now'
}

# state_prune SECONDS drops entries older than SECONDS, and entries whose value
# is not a timestamp.
state_prune() {
    state_edit --argjson keep "$1" \
        'with_entries(select((now - (.value | fromdateiso8601? // 0)) <= $keep))'
}

# save_json FILE CONTENT writes CONTENT through a temp file and a rename.
save_json() {
    local tmp
    tmp="$(mktemp "$(dirname "$1")/.$(basename "$1" .json).XXXXXX")"
    printf '%s\n' "$2" > "$tmp"
    mv -f "$tmp" "$1"
}

# save_state FILE writes STATE.
save_state() {
    save_json "$1" "$STATE"
}
