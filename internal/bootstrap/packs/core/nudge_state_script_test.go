//go:build unix

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/orders"
)

// damagedStates are state-file contents that are not one JSON object. jq 1.6
// exits 0 from `jq -e` on empty input, so an exit-code check reads the blank
// ones as valid state in which every key is already present.
var damagedStates = map[string]string{
	"newline":       "\n",
	"empty":         "",
	"blank lines":   "  \n\n",
	"array":         "[]\n",
	"not JSON":      "not json\n",
	"two objects":   "{}\n{}\n",
	"trailing junk": "{} x\n",
}

const (
	cascadeStateFile = "cascade-nudge-on-blocker-close-state.json"
	routeStateFile   = "nudge-on-route-state.json"
	routeSeqFile     = "nudge-on-route-seq"
	notifyStateFile  = "notify-on-human-gate-creation-state.json"
	renudgeStateFile = "renudge-stale-human-gates-state.json"
)

// orderFake is a fake gc whose answers are files, so a test can change them
// between two runs of a script over one state dir.
//
// Its session nudge reads three files per member: claim-<member>, the bead that
// seat has claimed, hold-<member>, why gc holds the notice, and told-<member>,
// the work_notice gc answers to --told-since. As gc does, it
// holds a notice sent --unless-claim the bead the seat still has claimed. Each
// nudge it delivers is appended to delivered. With old-gc present it rejects
// the flags an earlier gc does not know.
type orderFake struct {
	t        *testing.T
	dir      string
	stateDir string
	binDir   string
	logPath  string
}

func newOrderFake(t *testing.T) *orderFake {
	t.Helper()
	requireJQ(t)
	version, err := exec.Command("jq", "--version").Output()
	if err != nil {
		t.Fatalf("jq --version: %v", err)
	}
	t.Logf("jq: %s", strings.TrimSpace(string(version)))
	dir := t.TempDir()
	f := &orderFake{t: t, dir: dir, stateDir: filepath.Join(dir, "state")}
	if err := os.MkdirAll(f.stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	f.binDir, f.logPath = fakeGCBin(t, `D='`+dir+`'
answer() { if [ -f "$D/$1" ]; then cat "$D/$1"; else printf '%s\n' "$2"; fi; }
send() {
    [ -e "$D/kill-second-send" ] || return 0
    echo x >> "$D/sends"
    [ "$(wc -l < "$D/sends")" -ne 2 ] || kill -9 "$PPID"
}
nudge() {
    member="$3"
    if [ -f "$D/during-$member" ]; then
        mv "$D/during-$member" "$D/ran-$member"
        bash "$D/ran-$member" >>"$D/during.log" 2>&1
    fi
    if [ -e "$D/old-gc" ]; then
        case "$*" in *--pool-max-told*|*--unless-claim*|*--told-since*) echo 'unknown flag' >&2; exit 1 ;; esac
    fi
    if [ -f "$D/told-$member" ]; then
        case "$*" in *--told-since*)
            printf '{"schema_version":"1","ok":false,"error":{"code":"work_notice_held","message":"held","exit_code":1},"work_notice":%s}\n' "$(cat "$D/told-$member")"
            exit 1 ;;
        esac
    fi
    claim=""
    [ ! -f "$D/claim-$member" ] || claim="$(cat "$D/claim-$member")"
    held=""
    [ ! -f "$D/hold-$member" ] || held="$(cat "$D/hold-$member")"
    prev=""
    for arg in "$@"; do
        [ "$prev" != "--unless-claim" ] || [ "$arg" != "$claim" ] || held=told
        prev="$arg"
    done
    if [ -n "$held" ]; then
        printf '{"schema_version":"1","ok":false,"error":{"code":"work_notice_held","message":"held","exit_code":1},"work_notice":{"held":"%s"}}\n' "$held"
        exit 1
    fi
    echo "$member" >> "$D/delivered"
    if [ -n "$claim" ]; then
        printf '{"schema_version":"1","ok":true,"work_claim":"%s"}\n' "$claim"
    else
        answer notice ''
    fi
}
case "$1" in
events)
    [ ! -e "$D/events.fail" ] || exit 1
    answer events ''
    # events-90m holds closes 90 minutes old, which only a --since that reaches
    # them reads.
    for since; do :; done
    case "$since" in
    *s) [ ! -f "$D/events-90m" ] || [ "${since%s}" -lt 5400 ] || cat "$D/events-90m" ;;
    esac ;;
rig) answer rigs '{"rigs":[]}' ;;
ready)
    [ ! -e "$D/ready.fail" ] || exit 1
    case "$*" in
    *gc.gate_type*) answer formula-gates '[]' ;;
    *in_progress*) answer claims '[]' ;;
    *) answer ready '[]' ;;
    esac ;;
session)
    case "$2" in
    list) [ ! -e "$D/sessions.fail" ] || exit 1; answer sessions '{"sessions":[]}' ;;
    nudge) send; nudge "$@" ;;
    esac ;;
nudge) answer notice-status '{}' ;;
mail) send ;;
bd)
    case "$2" in
    dep)
        case "$*" in
        *direction=down*) answer down '[]' ;;
        *)
            [ ! -e "$D/kill-at-$4" ] || kill -9 "$(cut -d' ' -f1 "$GC_PACK_STATE_DIR/work-nudge.lock/owner")"
            if [ -f "$D/up-$4" ]; then cat "$D/up-$4"; else answer up '[]'; fi ;;
        esac ;;
    show) [ -f "$D/show-$3" ] || exit 1; cat "$D/show-$3" ;;
    gate) answer gates '[]' ;;
    esac ;;
esac
exit 0
`)
	return f
}

func (f *orderFake) answer(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644); err != nil {
		f.t.Fatalf("write fake answer %s: %v", name, err)
	}
}

func (f *orderFake) seed(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.stateDir, name), []byte(content), 0o644); err != nil {
		f.t.Fatalf("seed %s: %v", name, err)
	}
}

func (f *orderFake) run(script string, extraEnv ...string) string {
	f.t.Helper()
	out, err := f.tryRun(script, extraEnv...)
	if err != nil {
		f.t.Fatalf("%s failed: %v\n%s", script, err, out)
	}
	return out
}

func (f *orderFake) tryRun(script string, extraEnv ...string) (string, error) {
	f.t.Helper()
	skip := map[string]struct{}{
		"GC_WORK_NUDGE_IDLE_AFTER":            {},
		"GC_WORK_NUDGE_COOLDOWN":              {},
		"GC_WORK_NUDGE_PENDING_MAX":           {},
		"GC_WORK_NUDGE_STATUS_CHECKS":         {},
		"GC_WORK_NUDGE_LOCK_WAIT":             {},
		"GC_CASCADE_NUDGE_PENDING_RETENTION":  {},
		"GC_NUDGE_ON_ROUTE_PENDING_RETENTION": {},
		"SPAWN_STORM_THRESHOLD":               {},
		"GC_ESCALATION_TARGET":                {},
	}
	for _, keys := range []map[string]struct{}{cascadeNudgeEnvKeys, nudgeOnRouteEnvKeys, humanGateEnvKeys} {
		for k := range keys {
			skip[k] = struct{}{}
		}
	}
	env := append([]string{"GC_PACK_STATE_DIR=" + f.stateDir}, extraEnv...)
	return runPackScript(f.t, script, f.binDir, skip, env)
}

func (f *orderFake) calls(prefix string) []string {
	f.t.Helper()
	return callsWithPrefix(gcLog(f.t, f.logPath), prefix)
}

func (f *orderFake) wantNudges(want int) {
	f.t.Helper()
	if got := f.calls("gc session nudge "); len(got) != want {
		f.t.Fatalf("nudges = %d, want %d; gc calls:\n%s", len(got), want, strings.Join(gcLog(f.t, f.logPath), "\n"))
	}
}

func (f *orderFake) wantMails(want int) {
	f.t.Helper()
	if got := f.calls("gc mail send "); len(got) != want {
		f.t.Fatalf("mails = %d, want %d; gc calls:\n%s", len(got), want, strings.Join(gcLog(f.t, f.logPath), "\n"))
	}
}

// state reads a state file, failing unless it holds exactly one JSON object.
func (f *orderFake) state(name string) map[string]any {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.stateDir, name))
	if err != nil {
		f.t.Fatalf("read state: %v", err)
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil || state == nil {
		f.t.Fatalf("%s is not a JSON object: %v\n%q", name, err, data)
	}
	return state
}

func (f *orderFake) wantRecorded(name, key string, want bool) {
	f.t.Helper()
	if _, got := f.state(name)[key]; got != want {
		f.t.Fatalf("%s records %q = %v, want %v: %v", name, key, got, want, f.state(name))
	}
}

// notRecorded passes when the state file is absent or lacks key.
func (f *orderFake) notRecorded(name, key string) {
	f.t.Helper()
	if _, err := os.Stat(filepath.Join(f.stateDir, name)); os.IsNotExist(err) {
		return
	}
	f.wantRecorded(name, key, false)
}

func closeEvents(blockers ...string) string {
	var b strings.Builder
	for i, id := range blockers {
		fmt.Fprintf(&b, `{"seq":%d,"type":"bead.closed","subject":%q,"payload":{"bead":{"id":%q,"status":"closed"}}}`+"\n", i+1, id, id)
	}
	return b.String()
}

func routeEvent(seq int, id, to string) string {
	return fmt.Sprintf(`{"seq":%d,"type":"bead.updated","subject":%q,"payload":{"bead":{"id":%q,"status":"open","metadata":{"gc.routed_to":%q}}}}`+"\n", seq, id, id, to)
}

const routedDependent = `[{"id":"ga-dep","status":"open","assignee":"","metadata":{"gc.routed_to":"gascity/pool"}}]`

func readyList(ids ...string) string {
	rows := make([]string, len(ids))
	for i, id := range ids {
		rows[i] = `{"id":"` + id + `","status":"open"}`
	}
	return "[" + strings.Join(rows, ",") + "]"
}

func sessionRow(name string, activeAgo, nudgedAgo time.Duration) string {
	stamp := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339) }
	return fmt.Sprintf(`{"name":%q,"template":"gascity/pool","last_active":%q,"last_nudge_delivered_at":%q}`, name, stamp(activeAgo), stamp(nudgedAgo))
}

func humanGate(extra string) string {
	return `[{"id":"ga-gate","status":"open","issue_type":"gate","await_type":"human","created_at":"2026-01-01T00:00:00Z"` + extra + `}]`
}

// TestCascadeNudgeHealsDamagedState: a damaged state file is rewritten as an
// object, the pairs already in the lookback are recorded without a nudge, and
// the order acts from then on.
func TestCascadeNudgeHealsDamagedState(t *testing.T) {
	for name, content := range damagedStates {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			f.seed(cascadeStateFile, content)
			f.answer("up", `[{"id":"ga-dep","status":"open","assignee":"worker-1"}]`)
			f.answer("ready", readyList("ga-dep"))
			f.answer("events", closeEvents("ga-blk"))
			f.run(cascadeNudgeScriptPath)
			f.wantNudges(0)
			f.wantRecorded(cascadeStateFile, "ga-blk|ga-dep", true)

			f.answer("events", closeEvents("ga-blk", "ga-blk2"))
			f.run(cascadeNudgeScriptPath)
			f.wantNudges(1)
			f.run(cascadeNudgeScriptPath)
			f.wantNudges(1)
			f.wantRecorded(cascadeStateFile, "ga-blk2|ga-dep", true)
		})
	}
}

// TestNudgeOnRouteHealsDamagedState: with no seq mark to cut history, the
// routings already in the window are recorded without a nudge.
func TestNudgeOnRouteHealsDamagedState(t *testing.T) {
	for name, content := range damagedStates {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			f.seed(routeStateFile, content)
			f.answer("ready", readyList("ga-a", "ga-b"))
			f.answer("events", routeEvent(1, "ga-a", "gascity/builder"))
			f.run(nudgeOnRouteScriptPath)
			f.wantNudges(0)
			f.wantRecorded(routeStateFile, "ga-a|gascity/builder", true)

			f.answer("events", routeEvent(1, "ga-a", "gascity/builder")+routeEvent(2, "ga-b", "gascity/builder"))
			f.run(nudgeOnRouteScriptPath)
			f.wantNudges(1)
			f.answer("events", routeEvent(3, "ga-b", "gascity/builder"))
			f.run(nudgeOnRouteScriptPath)
			f.wantNudges(1)
		})
	}
}

// A seq mark already excludes history, so a damaged dedup state beside it
// behaves as {} and the new routing is nudged.
func TestNudgeOnRouteDamagedStateWithSeqMarkNudgesNewRoutings(t *testing.T) {
	f := newOrderFake(t)
	f.seed(routeStateFile, "\n")
	f.seed(routeSeqFile, "5\n")
	f.answer("ready", readyList("ga-new"))
	f.answer("events", routeEvent(6, "ga-new", "gascity/builder"))
	f.run(nudgeOnRouteScriptPath)
	f.wantNudges(1)
	f.wantRecorded(routeStateFile, "ga-new|gascity/builder", true)
}

// A run with nothing to nudge still heals the file, so the next event is not
// mistaken for history.
func TestWorkNudgesHealDamagedStateWithNothingToDo(t *testing.T) {
	t.Run("cascade", func(t *testing.T) {
		f := newOrderFake(t)
		f.seed(cascadeStateFile, "\n")
		f.run(cascadeNudgeScriptPath)
		f.state(cascadeStateFile)
		f.answer("up", `[{"id":"ga-dep","status":"open","assignee":"worker-1"}]`)
		f.answer("ready", readyList("ga-dep"))
		f.answer("events", closeEvents("ga-blk"))
		f.run(cascadeNudgeScriptPath)
		f.wantNudges(1)
	})
	t.Run("route", func(t *testing.T) {
		f := newOrderFake(t)
		f.seed(routeStateFile, "\n")
		f.run(nudgeOnRouteScriptPath)
		f.state(routeStateFile)
		f.answer("ready", readyList("ga-a"))
		f.answer("events", routeEvent(1, "ga-a", "gascity/builder"))
		f.run(nudgeOnRouteScriptPath)
		f.wantNudges(1)
	})
}

// Human gates are never seeded as handled: an open gate still reaches the
// human, once per interval.
func TestHumanGateNoticesSurviveDamagedState(t *testing.T) {
	for name, content := range damagedStates {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			f.seed(notifyStateFile, content)
			f.seed(renudgeStateFile, content)
			f.answer("events", `{"seq":1,"type":"bead.created","payload":{"bead":{"id":"ga-gate","issue_type":"gate"}}}`+"\n")
			f.answer("show-ga-gate", humanGate(""))
			f.answer("gates", humanGate(""))

			f.run(notifyHumanGateScriptPath)
			f.run(notifyHumanGateScriptPath)
			f.wantMails(1)
			f.wantRecorded(notifyStateFile, "ga-gate", true)

			f.run(renudgeHumanGateScriptPath)
			f.run(renudgeHumanGateScriptPath)
			f.wantMails(2)
			f.wantRecorded(renudgeStateFile, "ga-gate", true)
		})
	}
}

// An entry whose timestamp cannot be parsed is pruned; it must not fail the
// prune and leave the file blank.
func TestUnparseableStateTimestampDoesNotBlankState(t *testing.T) {
	f := newOrderFake(t)
	f.seed(cascadeStateFile, `{"ga-old|ga-x":"yesterday","ga-old|ga-y":7}`)
	f.answer("up", `[{"id":"ga-dep","status":"open","assignee":"worker-1"}]`)
	f.answer("ready", readyList("ga-dep"))
	f.answer("events", closeEvents("ga-blk"))
	f.run(cascadeNudgeScriptPath)
	f.wantNudges(1)
	f.wantRecorded(cascadeStateFile, "ga-blk|ga-dep", true)
	f.wantRecorded(cascadeStateFile, "ga-old|ga-x", false)
}

// pausedReadyAnswers are what gc ready answers for a bead a work nudge must
// leave alone. Deferred status, a future defer_until and an open blocker all
// keep the bead out of the list.
func pausedReadyAnswers(id string) map[string]string {
	row := func(extra string) string { return `[{"id":"` + id + `","status":"open",` + extra + `}]` }
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return map[string]string{
		"not in gc ready":   `[]`,
		"hold:mayor":        row(`"labels":["x","hold:mayor"]`),
		"hold:external":     row(`"labels":["hold:external"]`),
		"awaiting-owner":    row(`"labels":["awaiting-owner"]`),
		"hold.until future": row(`"metadata":{"hold.until":"` + future + `"}`),
	}
}

func TestWorkNudgesSkipPausedBeadsWithoutRecordingThem(t *testing.T) {
	for name, paused := range pausedReadyAnswers("ga-dep") {
		t.Run("cascade "+name, func(t *testing.T) {
			f := newOrderFake(t)
			f.answer("up", `[{"id":"ga-dep","status":"open","assignee":"worker-1"},`+routedDependent[1:])
			f.answer("events", closeEvents("ga-blk"))
			f.answer("ready", paused)
			f.run(cascadeNudgeScriptPath)
			f.wantNudges(0)
			f.wantRecorded(cascadeStateFile, "ga-blk|ga-dep", false)

			f.answer("ready", readyList("ga-dep"))
			f.run(cascadeNudgeScriptPath)
			f.wantNudges(1)
		})
		t.Run("route "+name, func(t *testing.T) {
			f := newOrderFake(t)
			f.answer("events", routeEvent(1, "ga-dep", "gascity/builder"))
			f.answer("ready", paused)
			f.run(nudgeOnRouteScriptPath)
			f.wantNudges(0)
			f.notRecorded(routeStateFile, "ga-dep|gascity/builder")

			f.answer("events", routeEvent(2, "ga-dep", "gascity/builder"))
			f.answer("ready", readyList("ga-dep"))
			f.run(nudgeOnRouteScriptPath)
			f.wantNudges(1)
		})
	}
	t.Run("expired hold.until", func(t *testing.T) {
		f := newOrderFake(t)
		f.answer("events", routeEvent(1, "ga-dep", "gascity/builder"))
		f.answer("ready", `[{"id":"ga-dep","metadata":{"hold.until":"2026-01-01T00:00:00Z"}}]`)
		f.run(nudgeOnRouteScriptPath)
		f.wantNudges(1)
	})
}

// A ready read that fails or answers nothing proves no bead is claimable: the
// run nudges no one, records nothing and keeps the seq mark for the retry.
func TestWorkNudgesWaitForAReadableReadyList(t *testing.T) {
	for name, breakRead := range map[string]func(*orderFake){
		"exit 1":       func(f *orderFake) { f.answer("ready.fail", "") },
		"empty answer": func(f *orderFake) { f.answer("ready", "") },
		"not a list":   func(f *orderFake) { f.answer("ready", `{"error":"unavailable"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			f.answer("events", routeEvent(1, "ga-dep", "gascity/builder"))
			breakRead(f)
			outcome := emptyOutcomeFile(t)
			f.run(nudgeOnRouteScriptPath, orders.ExecOutcomeFileEnv+"="+outcome)
			f.wantNudges(0)
			f.notRecorded(routeStateFile, "ga-dep|gascity/builder")
			if _, declared := readOutcome(t, outcome); !declared {
				t.Fatal("an unreadable ready list must be declared, not reported as a clean run")
			}

			if err := os.RemoveAll(filepath.Join(f.dir, "ready.fail")); err != nil {
				t.Fatalf("restore ready: %v", err)
			}
			f.answer("ready", readyList("ga-dep"))
			f.run(nudgeOnRouteScriptPath)
			f.wantNudges(1)
		})
	}
}

// An unreadable ready list proves no dependent claimable. The cascade sends
// nothing and records nothing for the pair, leaves a damaged state file as it
// found it, and still writes a healthy one back. The pair waits, and the next
// run that can read the list sends it once, damaged state file or not.
func TestCascadeNudgeWaitsForAReadableReadyList(t *testing.T) {
	const earlier = "ga-old|ga-done"
	healthy := `{"` + earlier + `":"` + time.Now().UTC().Format(time.RFC3339) + `"}`
	for name, tc := range map[string]struct {
		state   string
		damaged bool
	}{
		"damaged state": {state: "\n", damaged: true},
		"healthy state": {state: healthy},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			f.seed(cascadeStateFile, tc.state)
			f.answer("up", `[{"id":"ga-dep","status":"open","assignee":"worker-1"}]`)
			f.answer("events", closeEvents("ga-blk"))
			f.answer("ready.fail", "")
			outcome := emptyOutcomeFile(t)
			f.run(cascadeNudgeScriptPath, orders.ExecOutcomeFileEnv+"="+outcome)
			f.wantNudges(0)
			if _, declared := readOutcome(t, outcome); !declared {
				t.Fatal("an unreadable ready list must be declared, not reported as a clean run")
			}
			if tc.damaged {
				data, err := os.ReadFile(filepath.Join(f.stateDir, cascadeStateFile))
				if err != nil {
					t.Fatalf("read state: %v", err)
				}
				if string(data) != tc.state {
					t.Fatalf("damaged state = %q, want it left as %q", data, tc.state)
				}
			} else {
				f.wantRecorded(cascadeStateFile, earlier, true)
				f.wantRecorded(cascadeStateFile, "ga-blk|ga-dep", false)
			}

			if err := os.RemoveAll(filepath.Join(f.dir, "ready.fail")); err != nil {
				t.Fatalf("restore ready: %v", err)
			}
			f.answer("ready", readyList("ga-dep"))
			f.run(cascadeNudgeScriptPath)
			f.wantNudges(1)
			f.wantRecorded(cascadeStateFile, "ga-blk|ga-dep", true)

			f.run(cascadeNudgeScriptPath)
			f.wantNudges(1)
		})
	}
}

// A pool wake-up goes only to members that are quiet and have had no recent
// nudge. When none qualifies nothing is sent, not even to the pool base, and
// the pair is left unrecorded.
func TestWorkNudgesPickIdlePoolMembers(t *testing.T) {
	busy := sessionRow("pool-busy", time.Second, time.Hour)
	recent := sessionRow("pool-recent", time.Hour, time.Minute)
	idle := sessionRow("pool-idle", time.Hour, time.Hour)
	scripts := map[string]struct {
		script, stateFile, key string
		arrange                func(*orderFake)
	}{
		"cascade": {cascadeNudgeScriptPath, cascadeStateFile, "ga-blk|ga-dep", func(f *orderFake) {
			f.answer("up", routedDependent)
			f.answer("events", closeEvents("ga-blk"))
		}},
		"route": {nudgeOnRouteScriptPath, routeStateFile, "ga-dep|gascity/pool", func(f *orderFake) {
			f.answer("events", routeEvent(1, "ga-dep", "gascity/pool"))
		}},
	}
	for name, sc := range scripts {
		t.Run(name+" mixed pool", func(t *testing.T) {
			f := newOrderFake(t)
			sc.arrange(f)
			f.answer("ready", readyList("ga-dep"))
			f.answer("sessions", `{"sessions":[`+busy+`,`+idle+`]}`)
			f.run(sc.script)
			f.wantNudges(1)
			if got := f.calls("gc session nudge pool-idle "); len(got) != 1 {
				t.Fatalf("the idle member must be the one nudged: %v", f.calls("gc session nudge "))
			}
			f.wantRecorded(sc.stateFile, sc.key, true)
		})
		t.Run(name+" member nudged a moment ago", func(t *testing.T) {
			f := newOrderFake(t)
			sc.arrange(f)
			f.answer("ready", readyList("ga-dep"))
			f.answer("sessions", `{"sessions":[`+recent+`,`+idle+`]}`)
			f.run(sc.script)
			f.wantDelivered("pool-idle")
			f.notRecorded(sc.stateFile, sc.key)

			f.answer("sessions", `{"sessions":[`+sessionRow("pool-recent", time.Hour, 4*time.Minute)+`,`+idle+`]}`)
			f.run(sc.script)
			f.wantDelivered("pool-idle", "pool-recent")
			f.wantRecorded(sc.stateFile, sc.key, true)
		})
		t.Run(name+" no idle member", func(t *testing.T) {
			f := newOrderFake(t)
			sc.arrange(f)
			f.answer("ready", readyList("ga-dep"))
			f.answer("sessions", `{"sessions":[`+busy+`,`+recent+`]}`)
			f.run(sc.script)
			f.wantNudges(0)
			f.notRecorded(sc.stateFile, sc.key)
		})
	}
	t.Run("unreadable session list sends nothing", func(t *testing.T) {
		f := newOrderFake(t)
		f.answer("events", routeEvent(1, "ga-dep", "gascity/pool"))
		f.answer("ready", readyList("ga-dep"))
		f.answer("sessions", "")
		f.run(nudgeOnRouteScriptPath)
		f.wantNudges(0)
		f.notRecorded(routeStateFile, "ga-dep|gascity/pool")
	})
	t.Run("one member is nudged once per run", func(t *testing.T) {
		f := newOrderFake(t)
		f.answer("events", routeEvent(1, "ga-a", "gascity/pool")+routeEvent(2, "ga-b", "gascity/pool"))
		f.answer("ready", readyList("ga-a", "ga-b"))
		f.answer("sessions", `{"sessions":[`+idle+`]}`)
		f.run(nudgeOnRouteScriptPath)
		f.wantNudges(1)
	})
}

// The pause filter is for work nudges only: a human gate is a request for the
// decision that would lift the pause.
func TestHumanGateNoticesIgnoreHolds(t *testing.T) {
	f := newOrderFake(t)
	held := humanGate(`,"labels":["hold:mayor","awaiting-owner"],"metadata":{"hold.until":"2999-01-01T00:00:00Z"}`)
	f.answer("events", `{"seq":1,"type":"bead.created","payload":{"bead":{"id":"ga-gate","issue_type":"gate"}}}`+"\n")
	f.answer("show-ga-gate", held)
	f.answer("gates", held)
	f.run(notifyHumanGateScriptPath)
	f.run(renudgeHumanGateScriptPath)
	f.wantMails(2)
}

// An empty answer is not an empty list: jq 1.6 accepts it from `jq -e`.
func TestEmptyReadsAreNotAnsweredLists(t *testing.T) {
	t.Run("formula gate enumeration", func(t *testing.T) {
		f := newOrderFake(t)
		f.answer("formula-gates", "")
		outcome := emptyOutcomeFile(t)
		f.run(renudgeHumanGateScriptPath, orders.ExecOutcomeFileEnv+"="+outcome)
		if _, declared := readOutcome(t, outcome); !declared {
			t.Fatal("an empty gc ready answer must be declared as an unswept scope")
		}
	})
	t.Run("spawn-storm pool read", func(t *testing.T) {
		f := newOrderFake(t)
		f.answer("ready", "")
		if out, err := f.tryRun("assets/scripts/spawn-storm-detect.sh"); err == nil {
			t.Fatalf("an empty gc ready answer must fail the sweep:\n%s", out)
		}
	})
}

// A blank ledger or seen file reads as {}, so resets are counted again.
func TestSpawnStormDetectHealsBlankState(t *testing.T) {
	f := newOrderFake(t)
	f.seed("spawn-storm-counts.json", "\n")
	f.seed("spawn-storm-seen.json", "\n")
	f.answer("ready", `[{"id":"ga-a","updated_at":"2026-01-01T00:00:00Z","metadata":{"recovered":"true"}}]`)
	f.run("assets/scripts/spawn-storm-detect.sh")
	if got := f.state("spawn-storm-counts.json")["ga-a"]; got != float64(1) {
		t.Fatalf("reset count = %v, want 1", got)
	}
	f.state("spawn-storm-seen.json")
}

// The re-nudge interval holds over a blank state file: one open gate, two
// sweeps, one mail.
func TestRenudgeBlankStateMailsOncePerInterval(t *testing.T) {
	f := newOrderFake(t)
	f.seed(renudgeStateFile, "\n")
	f.answer("gates", humanGate(""))
	f.answer("show-ga-gate", humanGate(""))
	f.run(renudgeHumanGateScriptPath)
	f.run(renudgeHumanGateScriptPath)
	f.wantMails(1)
}

// runShellFunction runs one function of a pack script, for scripts whose full
// run needs a database. It returns the function's exit status.
func runShellFunction(t *testing.T, script, function, stdin, setup string, args ...string) int {
	t.Helper()
	requireJQ(t)
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatalf("read %s: %v", script, err)
	}
	start := strings.Index(string(body), "\n"+function+"() {\n")
	if start < 0 {
		t.Fatalf("%s has no function %s", script, function)
	}
	source := string(body)[start:]
	source = source[:strings.Index(source, "\n}\n")+3]
	lib, err := os.ReadFile("assets/scripts/state_lib.sh")
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read state_lib.sh: %v", err)
	}
	program := "set -u\n" + string(lib) + "\n" + setup + "\n" + source + "\n" + function + ` "$@"`
	cmd := exec.Command("bash", append([]string{"-c", program, "bash"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("run %s: %v\n%s", function, err, out)
	}
	return exit.ExitCode()
}

// An empty config answer must not read as "types.retained names op": that
// answer lets the reaper delete op rows.
func TestReaperRetainedTypesGuardRejectsEmptyAnswer(t *testing.T) {
	for _, tc := range []struct {
		stdin string
		named bool
	}{
		{"", false},
		{"\n", false},
		{`{"value":"[\"op\"]"}`, true},
		{`{"value":"agent, op"}`, true},
		{`{"value":"agent"}`, false},
	} {
		status := runShellFunction(t, "assets/scripts/reaper.sh", "retained_types_name_op", tc.stdin, "OP_ROW_TYPE=op")
		if named := status == 0; named != tc.named {
			t.Errorf("retained_types_name_op(%q) named = %v, want %v", tc.stdin, named, tc.named)
		}
	}
}

// A blank export state file is malformed, so the backup is used instead.
func TestJSONLExportRejectsBlankStateFile(t *testing.T) {
	for _, content := range []string{"", "\n", "[]\n", "{}\n{}\n"} {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write state: %v", err)
		}
		if runShellFunction(t, "assets/scripts/jsonl-export.sh", "read_state_object", "", "", path) == 0 {
			t.Errorf("read_state_object accepted %q", content)
		}
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if status := runShellFunction(t, "assets/scripts/jsonl-export.sh", "read_state_object", "", "", path); status != 0 {
		t.Errorf("read_state_object rejected an object: exit %d", status)
	}
}

// An empty federated read is a failed read, never "no claims".
func TestOrphanSweepRejectsEmptyFederatedRead(t *testing.T) {
	out := filepath.Join(t.TempDir(), "claims.json")
	setup := `FEDERATED_READ_ERROR=""; gc() { return 0; }`
	if runShellFunction(t, "assets/scripts/orphan-sweep.sh", "read_federated_claims", "", setup, out) == 0 {
		t.Fatal("read_federated_claims accepted an empty answer")
	}
}

// TestWorkNudgesTakeANoticeSinceTheWorkWasSeenAsTheirOwn: a pair takes a notice
// gc says reached a pool seat since the work was seen as its own. It sends again
// when the bead the seat held then closed only afterwards or cannot be read.
// While that bead is still open the seat is marked as holding it, and is told
// once it closes.
func TestWorkNudgesTakeANoticeSinceTheWorkWasSeenAsTheirOwn(t *testing.T) {
	const closedAfter = `[{"id":"ga-u","status":"closed","closed_at":"2026-01-02T15:00:01Z"}]`
	for name, tc := range map[string]struct {
		claim, show string
		sent        bool // a second send, without --told-since
		holding     bool // the seat is told once the bead it holds closes
	}{
		"free seat":             {},
		"bead closed before it": {claim: "ga-u", show: `[{"id":"ga-u","status":"closed","closed_at":"2026-01-02T14:59:59Z"}]`},
		"bead still open":       {claim: "ga-u", show: `[{"id":"ga-u","status":"in_progress"}]`, holding: true},
		"bead closed after it":  {claim: "ga-u", show: closedAfter, sent: true},
		"bead unreadable":       {claim: "ga-u", sent: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			f.answer("events", routeEvent(1, "ga-dep", "gascity/pool"))
			f.answer("ready", readyList("ga-dep"))
			f.answer("sessions", `{"sessions":[`+sessionRow("pool-idle", time.Hour, time.Hour)+`]}`)
			f.answer("told-pool-idle", fmt.Sprintf(`{"held":"told","delivered_at":"2026-01-02T15:00:00Z","claim":%q}`, tc.claim))
			if tc.show != "" {
				f.answer("show-ga-u", tc.show)
			}
			f.run(nudgeOnRouteScriptPath)
			calls := f.calls("gc session nudge ")
			want := 1
			if tc.sent {
				want = 2
			}
			f.wantNudges(want)
			if !strings.Contains(calls[0], "--told-since ") {
				t.Fatalf("the first send does not ask who was told: %q", calls[0])
			}
			if tc.sent {
				if strings.Contains(calls[1], "--told-since") {
					t.Fatalf("the second send asks again: %q", calls[1])
				}
				f.wantDelivered("pool-idle")
			} else {
				f.wantDelivered()
			}
			f.wantRecorded(routeStateFile, "ga-dep|gascity/pool", true)
			if !tc.holding {
				return
			}
			pair, _ := f.state(routePendingFile)["ga-dep|gascity/pool"].(map[string]any)
			told, _ := pair["told"].(map[string]any)
			member, _ := told["pool-idle"].(map[string]any)
			if member["holding"] != true {
				t.Fatalf("the seat is not marked as holding its bead: %v", pair)
			}
			f.answer("events", "")
			f.answer("show-ga-u", closedAfter)
			f.retry()
			f.wantDelivered("pool-idle")
		})
	}
}

// A target that is one session is sent again at once when gc says it was told
// while it held a bead that is still open.
func TestWorkNudgesResendToOneSessionThatHoldsAnOpenBead(t *testing.T) {
	f := newOrderFake(t)
	f.answer("events", routeEvent(1, "ga-dep", "worker-1"))
	f.answer("ready", readyList("ga-dep"))
	f.answer("sessions", sessions(session("worker-1", "worker", time.Hour, time.Hour)))
	f.answer("told-worker-1", `{"held":"told","delivered_at":"2026-01-02T15:00:00Z","claim":"ga-u"}`)
	f.answer("show-ga-u", `[{"id":"ga-u","status":"in_progress"}]`)
	f.run(nudgeOnRouteScriptPath)
	f.wantNudges(2)
	calls := f.calls("gc session nudge ")
	if !strings.Contains(calls[0], "--told-since ") || strings.Contains(calls[1], "--told-since") {
		t.Fatalf("want one send that asks who was told, then one that does not: %q", calls)
	}
	f.wantDelivered("worker-1")
	f.wantRecorded(routeStateFile, "ga-dep|worker-1", true)
}
