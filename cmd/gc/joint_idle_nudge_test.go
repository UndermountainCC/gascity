//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/orders"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/worker"
)

// Joint checks of the two paths that nudge an idle seat: the controller's
// unnamed-demand nudge and the core pack's nudge-on-route and
// cascade-nudge-on-blocker-close orders. The two share one marker, the session
// bead's last_nudge_delivered_at, so these tests carry it across the real seam:
// the Go code writes it, the real `gc session list --json` prints it, and the
// real pack scripts, fired by the real order dispatcher, parse it. A script's
// own `gc session nudge` is recorded by a stub gc and then replayed with its
// exact arguments through the real command. A city made with
// newQueuedJointNudgeCity runs that command while the script waits instead,
// so the script reads its real answer.
//
// The scripts' gc is a stub: it answers `events` from the recorded events and
// `session list` from bytes the real command printed just before the run, and
// records nudges instead of sending them. Its `ready` and `bd` answers are
// fixtures unless a test says otherwise. The runtime is a runtime.Fake.

const (
	jointRouteOrder   = "nudge-on-route"
	jointCascadeOrder = "cascade-nudge-on-blocker-close"
	jointRetryOrder   = "retry-work-nudges"
	jointBead         = "ga-dep"
	jointBlocker      = "ga-blk"
)

// jointSessionEnv is the session identity no test here may inherit.
var jointSessionEnv = []string{"GC_CITY", "GC_CITY_PATH", "GC_SESSION_ID", "GC_AGENT", "GC_PACK_STATE_DIR"}

const jointStubGC = `#!/bin/sh
D='@ANSWERS@'
printf '%s\n' "$*" >> "$D/calls"
answer() { if [ -f "$D/$1" ]; then cat "$D/$1"; else printf '%s\n' "$2"; fi; }
case "$1 $2" in
"events --type") answer closed-events '' ;;
"events --since") answer events '' ;;
"rig list") echo '{"rigs":[]}' ;;
"ready --limit") answer ready '[]' ;;
"session list")
    [ "$*" = "session list --json --state active" ] || { echo "unstubbed: $*" >> "$D/unstubbed"; exit 99; }
    cat "$D/sessions" ;;
"session nudge" | "nudge status")
    [ "$2" = "status" ] || {
        printf '%s\t%s\n' "$3" "$4" >> "$D/nudges"
        { printf '%s\036' "$@"; printf '\035'; } >> "$D/argv"
    }
    if [ -f "$D/live" ]; then
        printf '%s\n' "$@" > "$D/request.tmp" && mv -f "$D/request.tmp" "$D/request"
        while [ ! -f "$D/reply" ]; do sleep 0.02; done
        cat "$D/reply"
        rc=$(cat "$D/reply.rc")
        rm -f "$D/reply" "$D/reply.rc"
        exit "$rc"
    fi ;;
"bd dep") case "$*" in *direction=down*) echo '[]' ;; *) answer "up-$4" '[]' ;; esac ;;
"bd show") answer "show-$3" '[{"id":"'"$3"'","status":"open"}]' ;;
*) echo "unstubbed: $*" >> "$D/unstubbed"; exit 99 ;;
esac
exit 0
`

type jointNudgeCity struct {
	*unnamedDemandCity
	route      string // how `gc session list` is served: "local" or "api"
	answers    string // directory the stub gc answers from
	eventLog   *events.Fake
	dispatcher orderDispatcher
	retryOrder orders.Order
	routeOrder orders.Order
	runOrder   func(ctx context.Context, command, dir string, env []string) ([]byte, error)
	now        time.Time // dispatcher clock
	fired      int       // order script runs
	replayed   int       // script nudges replayed through gc session nudge
	live       bool      // the stub's nudge commands run the real ones
	baseDir    string    // absolute path of the base commit's order scripts
}

// newJointNudgeCity builds a file-store city with one pool agent "worker" on a
// fake runtime, shared by the controller tick, the gc commands and the API
// server, plus a dispatcher holding the core pack's two event work-nudge
// orders. The third, retry-work-nudges, runs only when a test calls retry.
func newJointNudgeCity(t *testing.T, route, provider string) *jointNudgeCity {
	t.Helper()
	// Both resolve before clearGCEnv leaves the package directory.
	packDir, err := filepath.Abs("../../internal/bootstrap/packs/core")
	if err != nil {
		t.Fatal(err)
	}
	baseDir, err := filepath.Abs(filepath.Join("testdata", "work-nudge-cb7526c4e"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{"/usr/bin/jq", "/usr/bin/bash"} {
		if _, err := os.Stat(bin); err != nil {
			t.Skipf("the order scripts need %s: %v", bin, err)
		}
	}
	clearGCEnv(t)
	for _, key := range jointSessionEnv {
		if v := os.Getenv(key); v != "" {
			t.Fatalf("test inherited %s=%q", key, v)
		}
	}
	t.Setenv("GC_SESSION", "fake")

	countFile := filepath.Join(t.TempDir(), "demand")
	scaleCheck := "cat '" + countFile + "'"
	h := newCharCity(t, charCityBasic+`
[session]
provider = "fake"

[[agent]]
name = "worker"
provider = "`+provider+`"
start_command = "true"
scale_check = "`+scaleCheck+`"
work_query = "printf '[]'"
min_active_sessions = 1
max_active_sessions = 5
`, nil)
	sp, ok := h.cs.SessionProvider().(*runtime.Fake)
	if !ok {
		t.Fatalf("session provider is %T, want *runtime.Fake", h.cs.SessionProvider())
	}
	origBuild, origPoller := buildSessionProviderByName, startNudgePoller
	t.Cleanup(func() { buildSessionProviderByName, startNudgePoller = origBuild, origPoller })
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	startNudgePoller = func(string, string, string) error { return nil }
	t.Setenv("GC_CITY", h.cityPath)

	cfg, err := loadCityConfig(h.cityPath, io.Discard)
	if err != nil {
		t.Fatalf("loadCityConfig: %v", err)
	}
	store, err := openCityStoreAt(h.cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	j := &jointNudgeCity{
		unnamedDemandCity: &unnamedDemandCity{t: t, cityPath: h.cityPath, countFile: countFile, cfg: cfg, store: store, sp: sp},
		route:             route,
		baseDir:           baseDir,
		answers:           t.TempDir(),
		eventLog:          events.NewFake(),
		now:               time.Now(),
	}
	j.setCount(1)

	binDir := t.TempDir()
	stub := filepath.Join(binDir, "gc")
	if err := os.WriteFile(stub, []byte(strings.ReplaceAll(jointStubGC, "@ANSWERS@", j.answers)), 0o755); err != nil {
		t.Fatal(err)
	}

	all, err := orders.Scan(fsys.OSFS{}, []string{filepath.Join(packDir, "formulas")}, nil)
	if err != nil {
		t.Fatalf("scanning core orders: %v", err)
	}
	var nudgeOrders []orders.Order
	for _, o := range all {
		switch o.Name {
		case jointRouteOrder:
			j.routeOrder = o
			nudgeOrders = append(nudgeOrders, o)
		case jointCascadeOrder:
			nudgeOrders = append(nudgeOrders, o)
		case jointRetryOrder:
			j.retryOrder = o
		}
	}
	if len(nudgeOrders) != 2 {
		t.Fatalf("found %d event work-nudge orders in the core pack, want 2", len(nudgeOrders))
	}
	// The child environment is built from nothing but what the dispatcher
	// hands the order, so the real gc and bd are out of reach.
	run := func(ctx context.Context, command, _ string, env []string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
		cmd.Dir = j.cityPath
		cmd.Env = []string{"PATH=" + binDir + ":/usr/bin:/bin", "HOME=" + j.answers, "GC_BIN=" + stub}
		var packStateDir string
		for _, entry := range env {
			key, value, _ := strings.Cut(entry, "=")
			switch key {
			case "PATH", "HOME", "GC_BIN":
				continue
			case "GC_SESSION_ID", "GC_AGENT":
				if value != "" {
					t.Errorf("order env carries %s", entry)
				}
			case "GC_CITY", "GC_CITY_PATH":
				if value != "" && value != j.cityPath {
					t.Errorf("order env %s=%q is not the test city", key, value)
				}
			case "GC_PACK_STATE_DIR":
				packStateDir = value
			}
			cmd.Env = append(cmd.Env, entry)
		}
		if !strings.HasPrefix(packStateDir, j.cityPath) {
			t.Errorf("GC_PACK_STATE_DIR = %q, want it under the test city", packStateDir)
		}
		j.fired++
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("order %s: %v\n%s", command, err, out)
		}
		return out, err
	}
	j.runOrder = run
	j.dispatcher = buildOrderDispatcherFromListExec(nudgeOrders, beads.NewMemStore(), j.eventLog, run, events.Discard)
	startEventOrdersAtTheHead(t, j.dispatcher)
	t.Cleanup(func() {
		if data, err := os.ReadFile(filepath.Join(j.answers, "unstubbed")); err == nil {
			t.Errorf("a script called gc in a way the stub does not answer:\n%s", data)
		}
	})
	return j
}

// seatWithActivity adds a running pool seat last active at ago before now.
func (j *jointNudgeCity) seatWithActivity(ago time.Duration) beads.Bead {
	j.t.Helper()
	seat := j.addSeat(1, nil)
	name := seat.Metadata["session_name"]
	// An idle boundary is available, so wait-idle delivery types at once.
	j.sp.WaitForIdleErrors[name] = nil
	j.active(seat, ago)
	return seat
}

func (j *jointNudgeCity) active(seat beads.Bead, ago time.Duration) {
	j.sp.SetActivity(seat.Metadata["session_name"], time.Now().Add(-ago))
}

func (j *jointNudgeCity) marker(seat beads.Bead) string {
	j.t.Helper()
	return j.seat(seat).Metadata["last_nudge_delivered_at"]
}

func (j *jointNudgeCity) answer(name, content string) {
	j.t.Helper()
	if err := os.WriteFile(filepath.Join(j.answers, name), []byte(content), 0o600); err != nil {
		j.t.Fatal(err)
	}
}

// sessionList is what the real `gc session list --json --state active` prints,
// on the local read or through the API server.
func (j *jointNudgeCity) sessionList() string {
	j.t.Helper()
	var stdout, stderr bytes.Buffer
	if j.route == "local" {
		out, _ := runSessionListCLI(j.t, j.cityPath, true, "--json", "--state", "active")
		return out
	}
	cfg, err := loadCityConfigForEditFS(fsys.OSFS{}, filepath.Join(j.cityPath, "city.toml"))
	if err != nil {
		j.t.Fatalf("load cfg: %v", err)
	}
	// A server built now reads the beads as they are now.
	cs := newControllerState(context.Background(), cfg, j.sp, events.NewFake(), charCityName, j.cityPath)
	srv := httptest.NewServer(api.NewSupervisorMux(&singleCityStateResolver{state: cs}, nil, false, "controller", "test", time.Now()).
		WithAnyHostAllowed().Handler())
	defer srv.Close()
	code := routeSessionList("", "active", "", api.NewCityScopedClient(srv.URL, charCityName), "", true, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"_cache_age_s"`) {
		j.t.Fatalf("API session list = %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// wantListed fails unless doc, a `gc session list --json` document, carries
// seat's template, activity and, when the bead has one, the same delivery
// marker.
func (j *jointNudgeCity) wantListed(doc string, seat beads.Bead) {
	j.t.Helper()
	var list struct {
		Sessions []struct {
			Name                 string `json:"name"`
			SessionName          string `json:"session_name"`
			Template             string `json:"template"`
			LastActive           string `json:"last_active"`
			LastNudgeDeliveredAt string `json:"last_nudge_delivered_at"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(doc), &list); err != nil {
		j.t.Fatalf("session list is not JSON: %v\n%s", err, doc)
	}
	name := seat.Metadata["session_name"]
	for _, row := range list.Sessions {
		if row.SessionName != name && row.Name != name {
			continue
		}
		if row.Template != "worker" || row.LastActive == "" {
			j.t.Fatalf("listed row template=%q last_active=%q, want worker and a time\n%s", row.Template, row.LastActive, doc)
		}
		if want := j.marker(seat); row.LastNudgeDeliveredAt != want {
			j.t.Fatalf("listed last_nudge_delivered_at = %q, bead holds %q\n%s", row.LastNudgeDeliveredAt, want, doc)
		}
		return
	}
	j.t.Fatalf("seat %s is not listed:\n%s", name, doc)
}

// fire records evs, takes a fresh session list, and runs one dispatcher pass.
// The stub's `gc events` answers hold only evs, so an earlier event is never
// served twice.
func (j *jointNudgeCity) fire(seat beads.Bead, evs ...events.Event) {
	j.t.Helper()
	var all, closed strings.Builder
	for _, ev := range evs {
		j.eventLog.Record(ev)
		recorded, err := j.eventLog.List(events.Filter{})
		if err != nil {
			j.t.Fatal(err)
		}
		line, err := json.Marshal(recorded[len(recorded)-1])
		if err != nil {
			j.t.Fatal(err)
		}
		all.Write(append(line, '\n'))
		if ev.Type == events.BeadClosed {
			closed.Write(append(line, '\n'))
		}
	}
	j.answer("events", all.String())
	j.answer("closed-events", closed.String())
	doc := j.sessionList()
	j.wantListed(doc, seat)
	j.answer("sessions", doc)
	j.dispatch()
}

// fireListed is fire for one event, on a session list taken earlier: what an
// order reads when a delivery lands after it listed the sessions.
func (j *jointNudgeCity) fireListed(doc string, ev events.Event) {
	j.t.Helper()
	j.eventLog.Record(ev)
	recorded, err := j.eventLog.List(events.Filter{})
	if err != nil {
		j.t.Fatal(err)
	}
	line, err := json.Marshal(recorded[len(recorded)-1])
	if err != nil {
		j.t.Fatal(err)
	}
	j.answer("events", string(line)+"\n")
	j.answer("closed-events", "")
	j.answer("sessions", doc)
	j.dispatch()
}

func (j *jointNudgeCity) dispatch() {
	j.t.Helper()
	j.dispatchOn(j.dispatcher)
}

// retry runs retry-work-nudges once, on a session list taken now. Its
// dispatcher is new each time, so the order's cooldown is always due. A pack
// without the order sends nothing here, so its tests fail on what was typed.
func (j *jointNudgeCity) retry() {
	j.t.Helper()
	if j.retryOrder.Name == "" {
		return
	}
	j.answer("sessions", j.sessionList())
	before := j.fired
	j.dispatchOn(buildOrderDispatcherFromListExec([]orders.Order{j.retryOrder}, beads.NewMemStore(), j.eventLog, j.runOrder, events.Discard))
	if j.fired != before+1 {
		j.t.Fatalf("%s ran %d times, want once", jointRetryOrder, j.fired-before)
	}
}

func (j *jointNudgeCity) dispatchOn(d orderDispatcher) {
	j.t.Helper()
	j.now = j.now.Add(10 * time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.dispatch(context.Background(), j.cityPath, j.now)
		d.drain(context.Background())
	}()
	for {
		select {
		case <-done:
			return
		case <-time.After(10 * time.Millisecond):
			if j.live {
				j.serveNudge()
			}
		}
	}
}

// serveNudge answers a script's waiting `gc session nudge` or `gc nudge status`
// with what the real command prints for the arguments the script used.
func (j *jointNudgeCity) serveNudge() {
	j.t.Helper()
	request := filepath.Join(j.answers, "request")
	data, err := os.ReadFile(request)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		j.t.Fatal(err)
	}
	if err := os.Remove(request); err != nil {
		j.t.Fatal(err)
	}
	args := append([]string{"--city", j.cityPath}, strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")...)
	var stdout, stderr bytes.Buffer
	clearBuiltinImportWarningCache()
	code := run(args, &stdout, &stderr)
	// A held work notice is an answer the scripts act on, not a failure.
	if code != 0 && (code != 1 || !strings.Contains(stdout.String(), `"work_notice_held"`)) {
		j.t.Errorf("gc %q = %d\n%s", args, code, stderr.String())
	}
	j.answer("reply.rc", strconv.Itoa(code))
	j.answer("reply.tmp", stdout.String())
	if err := os.Rename(filepath.Join(j.answers, "reply.tmp"), filepath.Join(j.answers, "reply")); err != nil {
		j.t.Fatal(err)
	}
}

// newQueuedJointNudgeCity is a city whose seat's nudges are queued, never
// typed by the command that asks for them.
func newQueuedJointNudgeCity(t *testing.T) *jointNudgeCity {
	t.Helper()
	j := newJointNudgeCity(t, "local", "codex")
	j.live = true
	j.answer("live", "")
	return j
}

// queued is the nudges waiting in the city's queue, claimed or not.
func (j *jointNudgeCity) queued() []queuedNudge {
	j.t.Helper()
	state, err := openNudgeQueue(j.cityPath, beads.NudgesStore{}).Queue.Snapshot()
	if err != nil {
		j.t.Fatal(err)
	}
	return append(append([]queuedNudge(nil), state.Pending...), state.InFlight...)
}

func (j *jointNudgeCity) wantQueued(want int) {
	j.t.Helper()
	if got := j.queued(); len(got) != want {
		j.t.Fatalf("queued nudges = %d, want %d: %+v", len(got), want, got)
	}
}

func (j *jointNudgeCity) target(seat beads.Bead) nudgeTarget {
	j.t.Helper()
	target, err := resolveNudgeTarget(seat.Metadata["session_name"], io.Discard)
	if err != nil {
		j.t.Fatalf("resolveNudgeTarget: %v", err)
	}
	return target
}

// deliverQueued runs one delivery pass for seat, as its poller does once the
// seat is idle: the delayed delivery of what is queued for it.
func (j *jointNudgeCity) deliverQueued(seat beads.Bead) {
	j.t.Helper()
	target := j.target(seat)
	store := openNudgeBeadStore(j.cityPath).Store
	idle := time.Now().Add(-time.Hour)
	obs := worker.LiveObservation{Running: true, Alive: true, LastActivity: &idle}
	if _, err := tryDeliverQueuedNudgesByPoller(target, store, cliSessionStore(store, target.cfg, target.cityPath), j.sp, 3*time.Second, obs); err != nil {
		j.t.Fatalf("delivering the queue: %v", err)
	}
}

func jointBeadEvent(t *testing.T, typ string, b beads.Bead) events.Event {
	t.Helper()
	payload, err := json.Marshal(map[string]beads.Bead{"bead": b})
	if err != nil {
		t.Fatal(err)
	}
	return events.Event{Type: typ, Actor: "test", Subject: b.ID, Payload: payload}
}

// storeReadyBead also stores a bead the stub's `ready` answer lists, where a
// queued notice for it is delivered by the real code, which reads the store. A
// live nudge never reads it, and a stored bead assigned to the seat would hold
// back the controller's own nudge.
func (j *jointNudgeCity) storeReadyBead(b beads.Bead) {
	j.t.Helper()
	if j.live {
		j.fixtureBead(b)
	}
}

// jointAnnouncement is one way an order learns of work for the seat.
type jointAnnouncement struct {
	order, pair, pending string
	announce             func(j *jointNudgeCity, seat beads.Bead) events.Event
	other                string // event type that fires the order
}

// scriptNudges is every `gc session nudge` the scripts have asked for.
func (j *jointNudgeCity) scriptNudges() [][2]string {
	j.t.Helper()
	data, err := os.ReadFile(filepath.Join(j.answers, "nudges"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		j.t.Fatal(err)
	}
	var out [][2]string
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		target, message, _ := strings.Cut(line, "\t")
		out = append(out, [2]string{target, message})
	}
	return out
}

func (j *jointNudgeCity) wantScriptNudges(want int, seat beads.Bead) {
	j.t.Helper()
	got := j.scriptNudges()
	if len(got) != want {
		j.t.Fatalf("script nudges = %d %q, want %d", len(got), got, want)
	}
	for _, n := range got {
		if n[0] != seat.Metadata["session_name"] {
			j.t.Fatalf("script nudged %q, want the seat %q", n[0], seat.Metadata["session_name"])
		}
	}
}

// replay sends the scripts' recorded nudges through the real `gc session nudge`
// with the arguments the script used, and returns what the command printed.
func (j *jointNudgeCity) replay() string {
	j.t.Helper()
	var out bytes.Buffer
	data, err := os.ReadFile(filepath.Join(j.answers, "argv"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		j.t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSuffix(string(data), "\x1d"), "\x1d")
	for _, call := range calls[j.replayed:] {
		args := append([]string{"--city", j.cityPath}, strings.Split(strings.TrimSuffix(call, "\x1e"), "\x1e")...)
		var stderr bytes.Buffer
		clearBuiltinImportWarningCache()
		if code := run(args, &out, &stderr); code != 0 {
			j.t.Fatalf("gc %q = %d\n%s", args, code, stderr.String())
		}
	}
	j.replayed = len(calls)
	return out.String()
}

// lastScriptArgs are the arguments of the last `gc session nudge` a script ran.
func (j *jointNudgeCity) lastScriptArgs() []string {
	j.t.Helper()
	data, err := os.ReadFile(filepath.Join(j.answers, "argv"))
	if err != nil {
		j.t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSuffix(string(data), "\x1d"), "\x1d")
	return strings.Split(strings.TrimSuffix(calls[len(calls)-1], "\x1e"), "\x1e")
}

// typed is the nudges the runtime has received for seat.
func (j *jointNudgeCity) typed(seat beads.Bead) int {
	n := 0
	for _, call := range j.sp.SnapshotCalls() {
		if (call.Method == "Nudge" || call.Method == "NudgeNow") && call.Name == seat.Metadata["session_name"] {
			n++
		}
	}
	return n
}

func (j *jointNudgeCity) wantPending(file, key string, want bool) {
	j.t.Helper()
	paths, err := filepath.Glob(filepath.Join(j.cityPath, ".gc", "runtime", "packs", "*", file))
	if err != nil {
		j.t.Fatal(err)
	}
	pending := map[string]any{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			j.t.Fatal(err)
		}
		if err := json.Unmarshal(data, &pending); err != nil {
			j.t.Fatalf("%s: %v\n%s", file, err, data)
		}
	}
	// A pool route recorded as sent stays listed, so that its members can be
	// told again: it no longer waits to be sent.
	pair, got := pending[key].(map[string]any)
	got = got && pair["announced"] != true
	if got != want {
		j.t.Fatalf("%s (%q) has %q waiting = %v, want %v: %v", file, paths, key, got, want, pending)
	}
}

func jointAnnouncements(t *testing.T) map[string]jointAnnouncement {
	t.Helper()
	cascade := func(assigned bool) func(*jointNudgeCity, beads.Bead) events.Event {
		return func(j *jointNudgeCity, seat beads.Bead) events.Event {
			dep := beads.Bead{ID: jointBead, Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
			if assigned {
				dep = beads.Bead{ID: jointBead, Status: "open", Assignee: seat.Metadata["session_name"]}
			}
			rows, err := json.Marshal([]beads.Bead{dep})
			if err != nil {
				t.Fatal(err)
			}
			j.answer("up-"+jointBlocker, string(rows))
			j.answer("ready", string(rows))
			j.storeReadyBead(dep)
			return jointBeadEvent(t, events.BeadClosed, beads.Bead{ID: jointBlocker, Status: "closed"})
		}
	}
	routed := func(j *jointNudgeCity, _ beads.Bead) events.Event {
		b := beads.Bead{ID: jointBead, Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
		rows, err := json.Marshal([]beads.Bead{b})
		if err != nil {
			t.Fatal(err)
		}
		j.answer("ready", string(rows))
		j.storeReadyBead(b)
		return jointBeadEvent(t, events.BeadUpdated, b)
	}
	return map[string]jointAnnouncement{
		"route": {
			order: jointRouteOrder, pair: jointBead + "|worker", pending: jointRouteOrder + "-pending.json",
			announce: routed, other: events.BeadUpdated,
		},
		"cascade routed": {
			order: jointCascadeOrder, pair: jointBlocker + "|" + jointBead, pending: jointCascadeOrder + "-pending.json",
			announce: cascade(false), other: events.BeadClosed,
		},
		"cascade assigned": {
			order: jointCascadeOrder, pair: jointBlocker + "|" + jointBead, pending: jointCascadeOrder + "-pending.json",
			announce: cascade(true), other: events.BeadClosed,
		},
	}
}

// otherBead is an event that fires the announcement's order but concerns a
// different bead with nothing to announce.
func (a jointAnnouncement) otherBead(t *testing.T) events.Event {
	t.Helper()
	return jointBeadEvent(t, a.other, beads.Bead{ID: "ga-other", Status: "closed"})
}

// forEachJointPath runs test for each order announcement on each route that
// serves `gc session list`.
func forEachJointPath(t *testing.T, test func(t *testing.T, j *jointNudgeCity, a jointAnnouncement)) {
	t.Helper()
	for _, route := range []string{"local", "api"} {
		for name, a := range jointAnnouncements(t) {
			t.Run(route+" list, "+name, func(t *testing.T) {
				test(t, newJointNudgeCity(t, route, "claude"), a)
			})
		}
	}
}

// Point 1: after the controller's nudge is delivered to a seat, neither order
// nudges that seat inside the cooldown; the pair waits.
func TestJointNudge_ControllerDeliveryHoldsBothOrders(t *testing.T) {
	forEachJointPath(t, func(t *testing.T, j *jointNudgeCity, a jointAnnouncement) {
		seat := j.seatWithActivity(time.Hour)
		j.settle(seat)
		j.tick()
		if n := j.typed(seat); n != 1 {
			t.Fatalf("controller: typed %d, want one delivered nudge", n)
		}

		j.fire(seat, a.announce(j, seat))
		j.wantScriptNudges(0, seat)
		j.wantPending(a.pending, a.pair, true)
		if j.marker(seat) == "" {
			t.Fatal("the delivered nudge left no marker")
		}

		// The same pair goes out once the marker is older than the cooldown,
		// so the marker alone held it.
		j.elapse(3*time.Minute+5*time.Second, seat)
		j.fire(seat, a.otherBead(t))
		j.wantScriptNudges(1, seat)
		j.wantPending(a.pending, a.pair, false)
	})
}

// Point 2: after an order's nudge is delivered by gc session nudge, the
// controller tick does not nudge that seat again until the backoff has passed.
func TestJointNudge_OrderDeliveryHoldsController(t *testing.T) {
	forEachJointPath(t, func(t *testing.T, j *jointNudgeCity, a jointAnnouncement) {
		seat := j.seatWithActivity(time.Hour)
		j.settle(seat) // past the controller's own grace

		j.fire(seat, a.announce(j, seat))
		j.wantScriptNudges(1, seat)
		j.replay()
		if n := j.typed(seat); n != 1 {
			t.Fatalf("order: typed %d, want one delivered nudge", n)
		}
		j.wantListed(j.sessionList(), seat)
		if j.marker(seat) == "" || j.seat(seat).Metadata["last_work_nudge_delivered_at"] == "" {
			t.Fatalf("the delivered work nudge left no stamps: %v", j.seat(seat).Metadata)
		}

		j.tick()
		j.elapse(idleClaimNudgeBackoff-20*time.Second, seat)
		j.tick()
		if n := j.typed(seat); n != 1 {
			t.Fatalf("controller nudged inside the %s backoff: typed %d, want 1", idleClaimNudgeBackoff, n)
		}
		j.elapse(30*time.Second, seat)
		j.tick()
		if n := j.typed(seat); n != 2 {
			t.Fatalf("controller past the backoff: typed %d, want 2", n)
		}
	})
}

// Point 3: a waiting pair is sent at the order's next real firing, caused by an
// event for a different bead, once the seat is idle.
func TestJointNudge_WaitingPairSentOnNextFiringForAnotherBead(t *testing.T) {
	forEachJointPath(t, func(t *testing.T, j *jointNudgeCity, a jointAnnouncement) {
		seat := j.seatWithActivity(5 * time.Second)
		j.fire(seat, a.announce(j, seat))
		j.wantScriptNudges(0, seat)
		j.wantPending(a.pending, a.pair, true)

		j.active(seat, time.Hour)
		fired := j.fired
		j.dispatch() // no new event: an event order does not fire
		if j.fired != fired {
			t.Fatalf("order scripts ran %d times with no new event", j.fired-fired)
		}
		j.wantScriptNudges(0, seat)

		j.fire(seat, a.otherBead(t))
		if j.fired != fired+1 {
			t.Fatalf("order scripts ran %d times for one event, want 1", j.fired-fired)
		}
		j.wantScriptNudges(1, seat)
		j.wantPending(a.pending, a.pair, false)
	})
}

// jointScaleCheck counts the routed, unpaused rows of a saved `gc ready --json`
// answer. The controller path excludes paused work only through the pool's own
// scale_check, so this stands for a pool whose scale_check does.
func jointScaleCheck(readyFile string) string {
	return `jq '[.[] | select((.metadata["gc.routed_to"] // "") == "worker")
		| select((.labels // []) | any(.[]; . == "hold:mayor" or . == "hold:external" or . == "awaiting-owner") | not)
		| select((.metadata["hold.until"] // "") as $u | $u == "" or ($u | fromdateiso8601) <= now)] | length' '` + readyFile + `'`
}

// Point 4: neither path nudges for paused work or a busy seat. Here the order's
// ready rows are what the real `gc ready` prints for the file store, and the
// controller's demand is counted from the same rows.
func TestJointNudge_PausedWorkOrBusySeatNudgesNeitherPath(t *testing.T) {
	routed := func() beads.Bead {
		return beads.Bead{Title: "routed", Type: "task", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
	}
	labeled := func(label string) func(*jointNudgeCity) (beads.Bead, func()) {
		return func(j *jointNudgeCity) (beads.Bead, func()) {
			b := routed()
			b.Labels = []string{label}
			b = j.create(b)
			return b, func() { j.update(b.ID, beads.UpdateOpts{RemoveLabels: []string{label}}) }
		}
	}
	cases := map[string]func(*jointNudgeCity) (beads.Bead, func()){
		"hold:mayor":     labeled("hold:mayor"),
		"hold:external":  labeled("hold:external"),
		"awaiting-owner": labeled("awaiting-owner"),
		"hold.until future": func(j *jointNudgeCity) (beads.Bead, func()) {
			b := routed()
			b.Metadata["hold.until"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			b = j.create(b)
			return b, func() {
				if err := j.store.SetMetadata(b.ID, "hold.until", "2026-01-01T00:00:00Z"); err != nil {
					j.t.Fatal(err)
				}
			}
		},
		"deferred": func(j *jointNudgeCity) (beads.Bead, func()) {
			b := routed()
			// The first ready read happens well inside the defer; the twin
			// waits for it to end, which emits no event.
			until := time.Now().Add(20 * time.Second)
			b.DeferUntil = &until
			return j.create(b), func() { time.Sleep(time.Until(until) + time.Second) }
		},
		"blocked": func(j *jointNudgeCity) (beads.Bead, func()) {
			blocker := j.create(beads.Bead{Title: "blocker", Type: "task"})
			b := j.create(routed())
			if err := j.store.DepAdd(b.ID, blocker.ID, "blocks"); err != nil {
				j.t.Fatal(err)
			}
			return b, func() {
				if err := j.store.Close(blocker.ID); err != nil {
					j.t.Fatal(err)
				}
			}
		},
		"busy seat": func(j *jointNudgeCity) (beads.Bead, func()) {
			return j.create(routed()), nil
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			j := newJointNudgeCity(t, "local", "claude")
			b, unpause := arrange(j)
			activity := time.Hour
			if unpause == nil {
				activity = 5 * time.Second
			}
			seat := j.seatWithActivity(activity)
			readyFile := filepath.Join(j.answers, "ready")
			j.cfg.Agents[jointWorkerIndex(t, j.cfg)].ScaleCheck = jointScaleCheck(readyFile)
			j.answer("ready", j.realReady())
			a := jointAnnouncements(t)["route"]

			j.settle(seat)
			j.tick()
			j.fire(seat, jointBeadEvent(t, events.BeadUpdated, b))
			if n := j.typed(seat); n != 0 {
				t.Fatalf("controller nudged %d times, want 0", n)
			}
			j.wantScriptNudges(0, seat)

			// The same setup nudges on both paths once the reason is gone.
			if unpause == nil {
				j.active(seat, time.Hour)
			} else {
				unpause()
			}
			j.answer("ready", j.realReady())
			j.fire(seat, a.otherBead(t))
			j.wantScriptNudges(1, seat)

			if unpause != nil {
				j.settle(seat) // demand is counted again: a fresh grace
			}
			j.tick()
			if n := j.typed(seat); n != 1 {
				t.Fatalf("controller nudged %d times after the reason went, want 1", n)
			}
		})
	}
}

func jointWorkerIndex(t *testing.T, cfg *config.City) int {
	t.Helper()
	for i, agent := range cfg.Agents {
		if agent.Name == "worker" {
			return i
		}
	}
	t.Fatal("no worker agent in the loaded config")
	return -1
}

func (j *jointNudgeCity) create(b beads.Bead) beads.Bead {
	j.t.Helper()
	got, err := j.store.Create(b)
	if err != nil {
		j.t.Fatal(err)
	}
	return got
}

func (j *jointNudgeCity) update(id string, opts beads.UpdateOpts) {
	j.t.Helper()
	if err := j.store.Update(id, opts); err != nil {
		j.t.Fatal(err)
	}
}

// realReady is what `gc ready --limit 0 --json` prints for the test city.
func (j *jointNudgeCity) realReady() string {
	j.t.Helper()
	var stdout, stderr bytes.Buffer
	j.t.Setenv("GC_NO_API", "1")
	clearBuiltinImportWarningCache()
	if code := run([]string{"--city", j.cityPath, "ready", "--limit", "0", "--json"}, &stdout, &stderr); code != 0 {
		j.t.Fatalf("gc ready = %d\n%s", code, stderr.String())
	}
	return stdout.String()
}

// A queued-delivery seat gets one work notice for one demand. An order's
// notice queued first holds the controller, through its grace and backoffs,
// until the queue delivers it; the delivery sends the order's pair.
func TestJointNudge_QueuedOrderNoticeIsDeliveredOnce(t *testing.T) {
	for name, a := range jointAnnouncements(t) {
		t.Run(name, func(t *testing.T) {
			j := newQueuedJointNudgeCity(t)
			seat := j.seatWithActivity(time.Hour)
			j.settle(seat)

			j.fire(seat, a.announce(j, seat))
			j.wantScriptNudges(1, seat)
			j.wantQueued(1)
			for range 3 {
				j.tick()
				j.elapse(idleClaimNudgeBackoff+5*time.Second, seat)
			}
			if n := j.typed(seat); n != 0 {
				t.Fatalf("controller typed %d times while the order's notice was queued, want 0", n)
			}

			j.deliverQueued(seat)
			j.tick()
			if n := j.typed(seat); n != 1 {
				t.Fatalf("typed %d times after the queue delivered, want 1", n)
			}
			if j.marker(seat) == "" {
				t.Fatal("the delivered notice left no marker")
			}
			j.fire(seat, a.otherBead(t))
			j.wantScriptNudges(1, seat)
			j.wantPending(a.pending, a.pair, false)
			j.wantQueued(0)
		})
	}
}

// expireQueued passes the queue a time past every notice's deadline.
func expireQueued(j *jointNudgeCity, seat beads.Bead) {
	j.t.Helper()
	if _, err := claimDueQueuedNudgesForTarget(j.cityPath, j.target(seat), nil, time.Now().Add(25*time.Hour)); err != nil {
		j.t.Fatal(err)
	}
	j.wantQueued(0)
}

// failQueued charges delivery failures to the queued notice until the queue
// gives it up.
func failQueued(j *jointNudgeCity, _ beads.Bead) {
	j.t.Helper()
	queued := j.queued()
	if len(queued) != 1 {
		j.t.Fatalf("queued nudges = %d, want 1", len(queued))
	}
	for i := range defaultQueuedNudgeMaxAttempts {
		at := time.Now().Add(time.Duration(i) * 20 * time.Second)
		if err := recordQueuedNudgeFailure(j.cityPath, []string{queued[0].ID}, errors.New("delivery failed"), at); err != nil {
			j.t.Fatal(err)
		}
	}
	j.wantQueued(0)
}

// A queued notice that dies undelivered did not announce the work: the order's
// next firing asks again, and the controller is free to.
func TestJointNudge_UndeliveredQueuedNoticeIsAnnouncedAgain(t *testing.T) {
	deaths := map[string]func(*jointNudgeCity, beads.Bead){"expired": expireQueued, "failed for good": failQueued}
	for death, die := range deaths {
		for _, name := range []string{"route", "cascade assigned"} {
			t.Run(death+", order again, "+name, func(t *testing.T) {
				j := newQueuedJointNudgeCity(t)
				seat := j.seatWithActivity(time.Hour)
				a := jointAnnouncements(t)[name]
				j.fire(seat, a.announce(j, seat))
				j.wantQueued(1)
				die(j, seat)

				j.fire(seat, a.otherBead(t))
				j.wantScriptNudges(2, seat)
				j.wantQueued(1)
				j.deliverQueued(seat)
				if n := j.typed(seat); n != 1 {
					t.Fatalf("typed %d times, want the second notice delivered once", n)
				}
				j.fire(seat, a.otherBead(t))
				j.wantScriptNudges(2, seat)
				j.wantPending(a.pending, a.pair, false)
			})
		}
		t.Run(death+", controller", func(t *testing.T) {
			j := newQueuedJointNudgeCity(t)
			seat := j.seatWithActivity(time.Hour)
			j.settle(seat)
			a := jointAnnouncements(t)["route"]
			j.fire(seat, a.announce(j, seat))
			j.wantQueued(1)
			die(j, seat)

			// A queued notice holds the seat for the backoff, dead or not.
			j.elapse(pastCooldown, seat)
			j.tick()
			if n := j.typed(seat); n != 1 {
				t.Fatalf("controller typed %d times after the queued notice died, want 1", n)
			}
		})
	}
}

// Two orders announce one bead, one after the other, and queue one notice for
// the seat. That notice is the second pair's too: the bead was free all along,
// so it is not sent again. A bead held and released after the delivery, and
// another bead, each get a notice of their own.
func TestJointNudge_SecondOrderWaitsBehindQueuedNotice(t *testing.T) {
	ready := func(j *jointNudgeCity, b beads.Bead) {
		j.t.Helper()
		rows, err := json.Marshal([]beads.Bead{b})
		if err != nil {
			j.t.Fatal(err)
		}
		j.answer("ready", string(rows))
	}
	routed := func(id string, labels ...string) beads.Bead {
		return beads.Bead{ID: id, Status: "open", Labels: labels, Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
	}
	setup := func(t *testing.T) (*jointNudgeCity, beads.Bead, jointAnnouncement) {
		j := newQueuedJointNudgeCity(t)
		seat := j.seatWithActivity(time.Hour)
		route, cascade := jointAnnouncements(t)["route"], jointAnnouncements(t)["cascade routed"]

		j.fire(seat, route.announce(j, seat))
		j.wantQueued(1)
		j.fire(seat, cascade.announce(j, seat))
		j.wantScriptNudges(2, seat)
		j.wantQueued(1)
		j.wantPending(cascade.pending, cascade.pair, true)

		j.deliverQueued(seat)
		if n := j.typed(seat); n != 1 {
			t.Fatalf("typed %d times, want one delivery", n)
		}
		j.fire(seat, cascade.otherBead(t)) // inside the cooldown
		j.wantPending(cascade.pending, cascade.pair, true)
		return j, seat, cascade
	}
	wantSecond := func(j *jointNudgeCity, seat beads.Bead) {
		j.t.Helper()
		j.wantQueued(1)
		j.deliverQueued(seat)
		if n := j.typed(seat); n != 2 {
			j.t.Fatalf("typed %d times, want a second notice", n)
		}
	}
	wantShared := func(j *jointNudgeCity, seat beads.Bead, cascade jointAnnouncement) {
		j.t.Helper()
		j.elapse(3*time.Minute+5*time.Second, seat)
		j.fire(seat, cascade.otherBead(t))
		j.wantQueued(0)
		j.wantPending(cascade.pending, cascade.pair, false)
		if n := j.typed(seat); n != 1 {
			j.t.Fatalf("typed %d times, want the one notice both pairs share", n)
		}
	}

	t.Run("the same bead gets no second notice, another bead its own", func(t *testing.T) {
		j, seat, cascade := setup(t)
		wantShared(j, seat, cascade)

		late := routed("ga-late")
		ready(j, late)
		j.storeReadyBead(late)
		j.fire(seat, jointBeadEvent(t, events.BeadUpdated, late))
		wantSecond(j, seat)
	})
	t.Run("the same bead held and released gets a new notice", func(t *testing.T) {
		j, seat, cascade := setup(t)

		ready(j, routed(jointBead, "hold:mayor"))
		j.fire(seat, cascade.otherBead(t))
		j.wantPending(cascade.pending, cascade.pair, true)

		ready(j, routed(jointBead))
		j.elapse(3*time.Minute+5*time.Second, seat)
		j.fire(seat, cascade.otherBead(t))
		wantSecond(j, seat)
	})
}

// hideQueue moves the queue file aside until the returned function runs: what
// a reader sees of a notice queued just after it looked.
func (j *jointNudgeCity) hideQueue() func() {
	j.t.Helper()
	path := nudgequeue.StatePath(j.cityPath)
	if err := os.Rename(path, path+".aside"); err != nil {
		j.t.Fatal(err)
	}
	return func() {
		j.t.Helper()
		if err := os.Rename(path+".aside", path); err != nil {
			j.t.Fatal(err)
		}
	}
}

// elapse also ages the notices and the next checks the pending files hold. The
// scripts stamp them with the wall clock, so moving only the delivery stamps
// would read as a delivery older than its notice.
func (j *jointNudgeCity) elapse(d time.Duration, seats ...beads.Bead) {
	j.t.Helper()
	j.unnamedDemandCity.elapse(d, seats...)
	j.editPending(func(_ string, pair map[string]any) {
		pair["since"] = pair["since"].(float64) - d.Seconds()
		for _, key := range []string{"due", "open"} {
			if at, ok := pair[key].(float64); ok {
				pair[key] = at - d.Seconds()
			}
		}
		notices, _ := pair["notices"].(map[string]any)
		for _, raw := range notices {
			notice := raw.(map[string]any)
			notice["at"] = notice["at"].(float64) - d.Seconds()
			notice["expires"] = notice["expires"].(float64) - d.Seconds()
		}
	})
}

// editPending rewrites every waiting pair the orders' pending files hold with
// edit, which gets the pair's file and key as its id.
func (j *jointNudgeCity) editPending(edit func(id string, pair map[string]any)) {
	j.t.Helper()
	paths, err := filepath.Glob(filepath.Join(j.cityPath, ".gc", "runtime", "packs", "*", "*-pending.json"))
	if err != nil {
		j.t.Fatal(err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			j.t.Fatal(err)
		}
		var pending map[string]map[string]any
		if err := json.Unmarshal(data, &pending); err != nil {
			j.t.Fatal(err)
		}
		for key, pair := range pending {
			edit(path+" "+key, pair)
		}
		if data, err = json.Marshal(pending); err != nil {
			j.t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			j.t.Fatal(err)
		}
	}
}

// A queued item that only carries someone's message is not news of work: it
// holds back neither the controller nor the order's notice, which is given up
// after ten minutes undelivered rather than after the queue's ordinary day.
func TestJointNudge_OtherQueuedItemsDoNotBlockWorkNotices(t *testing.T) {
	queueMessage := func(j *jointNudgeCity, seat beads.Bead) {
		j.t.Helper()
		var stdout, stderr bytes.Buffer
		args := []string{"--city", j.cityPath, "session", "nudge", seat.Metadata["session_name"], "a message from a person"}
		clearBuiltinImportWarningCache()
		if code := run(args, &stdout, &stderr); code != 0 {
			j.t.Fatalf("gc %q = %d\n%s", args, code, stderr.String())
		}
		j.wantQueued(1)
	}
	t.Run("controller", func(t *testing.T) {
		j := newQueuedJointNudgeCity(t)
		seat := j.seatWithActivity(time.Hour)
		j.settle(seat)
		queueMessage(j, seat)
		j.tick()
		if n := j.typed(seat); n != 1 {
			t.Fatalf("controller typed %d times beside a queued message, want 1", n)
		}
	})
	t.Run("order", func(t *testing.T) {
		j := newQueuedJointNudgeCity(t)
		seat := j.seatWithActivity(time.Hour)
		j.settle(seat)
		queueMessage(j, seat)
		j.fire(seat, jointAnnouncements(t)["route"].announce(j, seat))
		j.wantScriptNudges(1, seat)
		j.wantQueued(2)
		var lives []time.Duration
		for _, item := range j.queued() {
			if item.Message != "a message from a person" {
				lives = append(lives, item.ExpiresAt.Sub(item.CreatedAt))
			}
		}
		if len(lives) != 1 || lives[0] != 10*time.Minute {
			t.Fatalf("the order's notice lives %v, want [10m0s]", lives)
		}
	})
}

// A workflow's first step can reach a pool after its seat closed the bead that
// started it and the controller cleared that trigger. The idle seat hears of
// the step once, from whichever path acts first, and of a later step only when
// its blocker closes, however many ready beads sort before them.
func TestJointNudge_WorkflowStepReachesIdleSeat(t *testing.T) {
	arrange := func(t *testing.T) (j *jointNudgeCity, seat beads.Bead, steps []beads.Bead, ready func()) {
		t.Helper()
		j = newQueuedJointNudgeCity(t)
		readyFile := filepath.Join(j.answers, "ready")
		j.cfg.Agents[jointWorkerIndex(t, j.cfg)].ScaleCheck = jointScaleCheck(readyFile)
		ready = func() {
			t.Helper()
			j.answer("ready", j.realReady())
		}
		first := 0
		for range 120 {
			j.create(beads.Bead{Title: "other ready work", Type: "task", Priority: &first})
		}
		routed := map[string]string{beadmeta.RoutedToMetadataKey: "worker"}

		trigger := j.create(beads.Bead{Title: "the bead that started the seat", Type: "task", Metadata: routed})
		seat = j.addSeat(1, map[string]string{beadmeta.TriggerBeadIDMetadataKey: trigger.ID})
		name := seat.Metadata["session_name"]
		j.sp.WaitForIdleErrors[name] = nil
		status := "in_progress"
		j.update(trigger.ID, beads.UpdateOpts{Status: &status, Assignee: &name})
		ready()
		j.tick()
		if err := j.store.Close(trigger.ID); err != nil {
			t.Fatal(err)
		}
		j.active(seat, time.Hour)
		ready()
		j.tick()
		if got := j.seat(seat).Metadata[beadmeta.TriggerBeadIDMetadataKey]; got != "" {
			t.Fatalf("trigger = %q after its bead closed, want cleared", got)
		}
		if n := j.typed(seat); n != 0 {
			t.Fatalf("typed %d times before the workflow, want 0", n)
		}

		root := j.create(beads.Bead{Title: "workflow", Type: "task"})
		for i := range 3 {
			step := j.create(beads.Bead{Title: "step " + strconv.Itoa(i+1), Type: "task", ParentID: root.ID, Metadata: routed})
			if i > 0 {
				if err := j.store.DepAdd(step.ID, steps[i-1].ID, "blocks"); err != nil {
					t.Fatal(err)
				}
			}
			steps = append(steps, step)
		}
		ready()
		var rows []beads.Bead
		if err := json.Unmarshal([]byte(j.realReady()), &rows); err != nil {
			t.Fatal(err)
		}
		at := slices.IndexFunc(rows, func(b beads.Bead) bool { return b.ID == steps[0].ID })
		if at <= 100 {
			t.Fatalf("the first step is row %d of the ready read, want past 100", at)
		}
		for _, blocked := range steps[1:] {
			if slices.ContainsFunc(rows, func(b beads.Bead) bool { return b.ID == blocked.ID }) {
				t.Fatalf("blocked step %s reads as ready", blocked.ID)
			}
		}
		return j, seat, steps, ready
	}
	announce := func(j *jointNudgeCity, seat beads.Bead, steps []beads.Bead) {
		j.t.Helper()
		var evs []events.Event
		for _, step := range steps {
			evs = append(evs, jointBeadEvent(j.t, events.BeadUpdated, step))
		}
		j.fire(seat, evs...)
	}
	passGrace := func(j *jointNudgeCity, seat beads.Bead) {
		j.t.Helper()
		j.tick()
		j.elapse(2*idleClaimNudgeGrace, seat)
		j.tick()
	}
	wantTyped := func(j *jointNudgeCity, seat beads.Bead, want int) {
		j.t.Helper()
		if n := j.typed(seat); n != want {
			j.t.Fatalf("typed %d times, want %d", n, want)
		}
	}
	// The next step is announced once its blocker closes.
	closeFirst := func(j *jointNudgeCity, seat beads.Bead, steps []beads.Bead, ready func()) {
		j.t.Helper()
		j.elapse(idleClaimNudgeBackoff+5*time.Second, seat)
		if err := j.store.Close(steps[0].ID); err != nil {
			j.t.Fatal(err)
		}
		ready()
		next, err := json.Marshal(steps[1:2])
		if err != nil {
			j.t.Fatal(err)
		}
		j.answer("up-"+steps[0].ID, string(next))
		before := len(j.scriptNudges())
		j.fire(seat, jointBeadEvent(j.t, events.BeadClosed, beads.Bead{ID: steps[0].ID, Status: "closed"}))
		j.wantScriptNudges(before+1, seat)
		j.deliverQueued(seat)
	}

	t.Run("controller first", func(t *testing.T) {
		j, seat, steps, ready := arrange(t)
		j.tick()
		wantTyped(j, seat, 0) // inside the grace
		passGrace(j, seat)
		wantTyped(j, seat, 1)
		j.tick()
		announce(j, seat, steps)
		j.wantScriptNudges(0, seat)
		wantTyped(j, seat, 1)
		closeFirst(j, seat, steps, ready)
		wantTyped(j, seat, 2)
	})
	t.Run("order first", func(t *testing.T) {
		j, seat, steps, ready := arrange(t)
		announce(j, seat, steps)
		j.wantScriptNudges(1, seat)
		passGrace(j, seat)
		wantTyped(j, seat, 0) // the order's notice waits
		j.deliverQueued(seat)
		j.tick()
		wantTyped(j, seat, 1)
		calls, err := os.ReadFile(filepath.Join(j.answers, "calls"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(calls), "ready --limit 0 --json\n") {
			t.Fatalf("the order did not read every ready row:\n%s", calls)
		}
		closeFirst(j, seat, steps, ready)
		wantTyped(j, seat, 2)
	})
}

// When the controller delivered first, or raced the order, the order's queued
// notice does not arrive as a second one inside the cooldown. A pair queued
// before that delivery was announced by it; a pair queued after it, from a list
// read before it, is announced again after the cooldown.
func TestJointNudge_ControllerDeliveryWithdrawsQueuedNotice(t *testing.T) {
	cases := map[string]struct {
		arrange func(*jointNudgeCity, beads.Bead, jointAnnouncement)
		repeats bool
	}{
		"queued before the controller delivered": {
			arrange: func(j *jointNudgeCity, seat beads.Bead, a jointAnnouncement) {
				j.fire(seat, a.announce(j, seat))
				j.wantQueued(1)
				// The queued notice holds the seat for the backoff.
				j.elapse(pastCooldown, seat)
				restore := j.hideQueue()
				j.tick()
				restore()
			},
		},
		"order listed the sessions before the delivery": {
			arrange: func(j *jointNudgeCity, seat beads.Bead, a jointAnnouncement) {
				stale := j.sessionList()
				j.tick()
				// The order's times are whole seconds: in the same one, it takes
				// the controller's delivery for its own notice's.
				j.elapse(2*time.Second, seat)
				j.fireListed(stale, a.announce(j, seat))
				j.wantQueued(1)
			},
			repeats: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			j := newQueuedJointNudgeCity(t)
			seat := j.seatWithActivity(time.Hour)
			j.settle(seat)
			a := jointAnnouncements(t)["route"]

			tc.arrange(j, seat, a)
			if n := j.typed(seat); n != 1 {
				t.Fatalf("controller typed %d times, want 1", n)
			}
			j.deliverQueued(seat)
			if n := j.typed(seat); n != 1 {
				t.Fatalf("typed %d times, want the queued notice withdrawn", n)
			}
			j.wantQueued(0)

			j.elapse(idleClaimNudgeBackoff+5*time.Second, seat)
			j.fire(seat, a.otherBead(t))
			if tc.repeats {
				j.wantScriptNudges(2, seat)
			} else {
				j.wantScriptNudges(1, seat)
				j.wantPending(a.pending, a.pair, false)
				// Another bead is still announced.
				b := beads.Bead{ID: "ga-new", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
				rows, err := json.Marshal([]beads.Bead{b})
				if err != nil {
					t.Fatal(err)
				}
				j.answer("ready", string(rows))
				j.storeReadyBead(b)
				j.fire(seat, jointBeadEvent(t, events.BeadUpdated, b))
				j.wantScriptNudges(2, seat)
			}
			j.deliverQueued(seat)
			if n := j.typed(seat); n != 2 {
				t.Fatalf("typed %d times after the cooldown, want 2", n)
			}
		})
	}
}

// jointTick is the controller's tick on a jointClock.
const jointTick = 30 * time.Second

// jointStampKeys are the session times a jointClock holds to its own time.
var jointStampKeys = []string{"unnamed_demand_nudge_at", "last_nudge_delivered_at", "last_work_nudge_delivered_at", "work_nudge_reserved_at"}

// jointStamp is a session time as a jointClock last saw or wrote it, and the
// clock time it was written at.
type jointStamp struct {
	value string
	at    time.Duration
}

// jointClock runs a joint city whose pool holds idle seats on a simulated
// clock, which advances by moving every persisted pacing time into the past,
// and records who was told when. The controller ticks every jointTick and
// retry-work-nudges runs after it every minute. The scripts' gc commands run
// while the scripts wait, so they read gc's real answers.
type jointClock struct {
	j      *jointNudgeCity
	seats  []beads.Bead
	at     time.Duration
	seen   []int
	log    []string        // "m:ss <seat letter>"
	told   []time.Duration // the clock times of log
	stamps map[string]jointStamp
	opens  map[string]jointStamp // by pending pair
}

func newJointClock(t *testing.T, seats int) *jointClock {
	t.Helper()
	j := newJointNudgeCity(t, "local", "claude")
	j.live = true
	j.answer("live", "")
	j.cfg.Agents[jointWorkerIndex(t, j.cfg)].MinActiveSessions = intPtr(seats)
	c := &jointClock{j: j, seen: make([]int, seats), stamps: map[string]jointStamp{}, opens: map[string]jointStamp{}}
	for slot := 1; slot <= seats; slot++ {
		seat := j.addSeat(slot, nil)
		j.sp.WaitForIdleErrors[seat.Metadata["session_name"]] = nil
		j.active(seat, time.Hour)
		c.seats = append(c.seats, seat)
	}
	j.settle(c.seats...)
	c.note(-2 * idleClaimNudgeGrace)
	return c
}

// note dates at clock time at every session time, and every waiting pair's
// .open, written since the last note. A time copied from another of the seat's
// stamps, as the controller's marker copies a delivery, is as old as that one.
func (c *jointClock) note(at time.Duration) {
	c.j.t.Helper()
	before := maps.Clone(c.stamps)
	for _, seat := range c.seats {
		meta := c.j.seat(seat).Metadata
		for _, key := range jointStampKeys {
			id := seat.ID + " " + key
			switch value := meta[key]; {
			case value == "":
				delete(c.stamps, id)
			case value != c.stamps[id].value:
				written := at
				for _, other := range jointStampKeys {
					if old, ok := before[seat.ID+" "+other]; ok && old.value == value {
						written = old.at
					}
				}
				c.stamps[id] = jointStamp{value: value, at: written}
			}
		}
	}
	c.j.editPending(func(id string, pair map[string]any) {
		open, ok := pair["open"].(float64)
		if !ok {
			delete(c.opens, id)
			return
		}
		if value := strconv.FormatInt(int64(open), 10); value != c.opens[id].value {
			c.opens[id] = jointStamp{value: value, at: at}
		}
	})
}

// restate writes every dated time anew, as old as it is on the clock. The
// real time the steps take would otherwise age them too, and times of one clock
// instant would order by chance.
func (c *jointClock) restate() {
	c.j.t.Helper()
	now := time.Now()
	for _, seat := range c.seats {
		for _, key := range jointStampKeys {
			id := seat.ID + " " + key
			stamp, ok := c.stamps[id]
			if !ok {
				continue
			}
			stamp.value = now.Add(stamp.at - c.at).UTC().Format(time.RFC3339)
			if err := c.j.store.SetMetadata(seat.ID, key, stamp.value); err != nil {
				c.j.t.Fatal(err)
			}
			c.stamps[id] = stamp
		}
	}
	c.j.editPending(func(id string, pair map[string]any) {
		open, ok := c.opens[id]
		if _, held := pair["open"]; !ok || !held {
			return
		}
		second := now.Add(open.at - c.at).Unix()
		pair["open"] = second
		open.value = strconv.FormatInt(second, 10)
		c.opens[id] = open
	})
}

// step runs do at the present clock time and records who it told.
func (c *jointClock) step(do func()) {
	c.j.t.Helper()
	c.restate()
	do()
	c.note(c.at)
	for i, seat := range c.seats {
		for ; c.seen[i] < c.j.typed(seat); c.seen[i]++ {
			seconds := int(c.at / time.Second)
			c.log = append(c.log, fmt.Sprintf("%d:%02d %c", seconds/60, seconds%60, 'A'+i))
			c.told = append(c.told, c.at)
		}
	}
}

func (c *jointClock) advance(to time.Duration) {
	c.j.elapse(to-c.at, c.seats...)
	c.at = to
}

func (c *jointClock) tick() {
	c.j.t.Helper()
	c.step(c.j.tick)
}

func (c *jointClock) retry() {
	c.j.t.Helper()
	c.step(c.j.retry)
}

// run ticks the controller every jointTick after the present up to until, and
// retries the waiting pairs after each tick that falls on a minute.
func (c *jointClock) run(until time.Duration) {
	c.j.t.Helper()
	for next := (c.at/jointTick + 1) * jointTick; next <= until; next += jointTick {
		c.advance(next)
		c.tick()
		if next%time.Minute == 0 {
			c.retry()
		}
	}
}

// order routes tasks ready beads to the pool in one firing of nudge-on-route.
func (c *jointClock) order(tasks int) {
	c.j.t.Helper()
	var ready []beads.Bead
	var evs []events.Event
	for i := 0; i < tasks; i++ {
		b := beads.Bead{ID: fmt.Sprintf("ga-task%d", i), Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
		ready = append(ready, b)
		evs = append(evs, jointBeadEvent(c.j.t, events.BeadUpdated, b))
	}
	rows, err := json.Marshal(ready)
	if err != nil {
		c.j.t.Fatal(err)
	}
	c.j.answer("ready", string(rows))
	c.step(func() { c.j.fire(c.seats[0], evs...) })
}

// controllerFirst is a controller tick, then nudge-on-route firing 8s and 12s
// into the clock for tasks ready beads.
func (c *jointClock) controllerFirst(tasks int) {
	c.j.t.Helper()
	c.tick()
	c.advance(8 * time.Second)
	c.order(tasks)
	c.advance(12 * time.Second)
	c.order(tasks)
}

// orderFirst is nudge-on-route firing for tasks ready beads, a controller tick
// 8s later, and the order firing again 12s into the clock.
func (c *jointClock) orderFirst(tasks int) {
	c.j.t.Helper()
	c.order(tasks)
	c.advance(8 * time.Second)
	c.tick()
	c.advance(12 * time.Second)
	c.order(tasks)
}

func (c *jointClock) want(want ...string) {
	c.j.t.Helper()
	if !slices.Equal(c.log, want) {
		c.j.t.Fatalf("told at %q, want %q\ncontroller log:\n%s", c.log, want, c.j.log.String())
	}
}

// Three idle seats, one task nobody takes, told by the controller and then by
// nudge-on-route. No seat gets two notices within the backoff. The controller
// gives each seat its three attempts, the order's counted; a seat that heard
// since the task was free counts that notice as the pair's own; after that one
// seat per re-arm.
func TestJointNudge_OneTaskThreeSeatsControllerFirst(t *testing.T) {
	c := newJointClock(t, 3)
	c.controllerFirst(1)
	c.run(50 * time.Minute)
	c.want("0:00 A", "0:08 B", "3:30 C", "6:30 A", "9:30 B", "12:30 C", "15:30 A", "18:30 B", "21:30 C",
		"45:30 A", "48:30 B")
}

// The same, claimed 5m04s after the first notice: the claim stops everything.
func TestJointNudge_ClaimStopsEveryNotice(t *testing.T) {
	c := newJointClock(t, 3)
	c.controllerFirst(1)
	c.run(5 * time.Minute)
	c.advance(5*time.Minute + 4*time.Second)
	c.j.claim(c.seats[0])
	c.j.setCount(0)
	c.j.answer("ready", "[]")
	c.j.answer("show-ga-task0", `[{"id":"ga-task0","status":"in_progress"}]`)
	c.run(43 * time.Minute)
	c.want("0:00 A", "0:08 B", "3:30 C")
}

// The order first: it tells one seat for the task and one spare, both of which
// answer the demand for the backoff; then one seat at a time.
func TestJointNudge_OneTaskThreeSeatsOrderFirst(t *testing.T) {
	c := newJointClock(t, 3)
	c.orderFirst(1)
	c.run(50 * time.Minute)
	c.want("0:00 A", "0:00 B", "3:00 C", "6:00 A", "9:00 B", "12:00 C", "15:00 A", "18:00 B", "21:00 C",
		"45:00 A", "48:00 B")
}

// With no controller reminder the orders tell each seat once, and no more.
func TestJointNudge_NoControllerReminderTellsEachSeatOnce(t *testing.T) {
	c := newJointClock(t, 3)
	c.j.setCount(0)
	c.orderFirst(1)
	c.run(40 * time.Minute)
	c.want("0:00 A", "0:00 B", "3:00 C")
}

func TestJointNudge_OneTaskOneSeat(t *testing.T) {
	cases := map[string]struct {
		start func(*jointClock, int)
		want  []string
	}{
		"controller first": {(*jointClock).controllerFirst, []string{"0:00 A", "3:00 A", "6:00 A", "36:00 A"}},
		"order first":      {(*jointClock).orderFirst, []string{"0:00 A", "3:00 A", "6:00 A", "36:00 A"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newJointClock(t, 1)
			tc.start(c, 1)
			c.run(40 * time.Minute)
			c.want(tc.want...)
		})
	}
}

// Three tasks for three seats are all announced at once, whichever path is
// first; an unclaimed task's seats stay at least the backoff apart.
func TestJointNudge_ThreeTasksThreeSeats(t *testing.T) {
	round := func(times ...string) []string {
		var out []string
		for _, at := range times {
			out = append(out, at+" A", at+" B", at+" C")
		}
		return out
	}
	cases := map[string]struct {
		start func(*jointClock, int)
		want  []string
	}{
		"controller first": {(*jointClock).controllerFirst, round("0:00", "3:00", "6:00", "36:00")},
		"order first":      {(*jointClock).orderFirst, round("0:00", "3:00", "6:00", "36:00")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newJointClock(t, 3)
			c.j.setCount(3)
			tc.start(c, 3)
			c.run(43 * time.Minute)
			c.want(tc.want...)
		})
	}
}

// A second task counted while every seat's notice is fresh is announced by the
// controller once the backoff is over, not at the re-arm.
func TestJointNudge_NewTaskBehindFreshNoticeIsAnnouncedByTheController(t *testing.T) {
	c := newJointClock(t, 1)
	c.tick()
	c.run(7 * time.Minute)
	c.j.setCount(2)
	c.run(10 * time.Minute)
	c.want("0:00 A", "3:00 A", "6:00 A", "9:00 A")
}

// A task routed while the only seat's notice is fresh is announced once the
// backoff is over, although no further event fires nudge-on-route.
func TestJointNudge_NewTaskBehindFreshNoticeIsAnnouncedByTheRouteOrder(t *testing.T) {
	c := newJointClock(t, 1)
	c.j.setCount(0)
	c.order(1)
	c.advance(time.Minute)
	c.order(2)
	pending := jointRouteOrder + "-pending.json"
	c.run(2 * time.Minute)
	c.j.wantPending(pending, "ga-task1|worker", true)
	c.run(3 * time.Minute)
	c.j.wantPending(pending, "ga-task1|worker", false)
	if args := c.j.lastScriptArgs(); !slices.Contains(args, "ga-task1") {
		t.Fatalf("the notice at 3:00 is %q, want the one for ga-task1", args)
	}
	c.run(10 * time.Minute)
	c.want("0:00 A", "3:00 A")
}

// A bead whose blocker closes while the only seat's notice is fresh is announced
// once the backoff is over, although no further event fires the cascade order.
func TestJointNudge_NewTaskBehindFreshNoticeIsAnnouncedByTheCascadeOrder(t *testing.T) {
	for _, name := range []string{"cascade routed", "cascade assigned"} {
		t.Run(name, func(t *testing.T) {
			c := newJointClock(t, 1)
			c.j.setCount(0)
			c.order(1)
			c.advance(time.Minute)
			a := jointAnnouncements(t)[name]
			c.step(func() { c.j.fire(c.seats[0], a.announce(c.j, c.seats[0])) })
			c.j.wantPending(a.pending, a.pair, true)
			c.run(3 * time.Minute)
			c.j.wantPending(a.pending, a.pair, false)
			c.run(10 * time.Minute)
			c.want("0:00 A", "3:00 A")
		})
	}
}

// A seat keeps the claim stamp of a bead it has closed. Told while the stamp
// named an already closed bead, it is not told again for it: the retries over
// 40 minutes add nothing.
func TestJointNudge_StaleClosedClaimDoesNotRepeatTheNotice(t *testing.T) {
	c := newJointClock(t, 1)
	c.j.setCount(0)
	if err := c.j.store.SetMetadata(c.seats[0].ID, beadmeta.CurrentClaimBeadIDMetadataKey, "ga-old"); err != nil {
		t.Fatal(err)
	}
	c.j.answer("show-ga-old", `[{"id":"ga-old","status":"closed"}]`)
	c.order(1)
	c.run(40 * time.Minute)
	c.want("0:00 A")
}

// claimStamp gives seat the claim of bead id, which `gc bd show` answers with
// show.
func (j *jointNudgeCity) claimStamp(seat beads.Bead, id, show string) {
	j.t.Helper()
	if err := j.store.SetMetadata(seat.ID, beadmeta.CurrentClaimBeadIDMetadataKey, id); err != nil {
		j.t.Fatal(err)
	}
	j.answer("show-"+id, show)
}

// otherWorkNotice sends seat a work notice for other work, as a person's
// `gc session nudge --work` does.
func (j *jointNudgeCity) otherWorkNotice(seat beads.Bead) {
	j.t.Helper()
	before := j.typed(seat)
	var stdout, stderr bytes.Buffer
	args := []string{"--city", j.cityPath, "session", "nudge", "--delivery", "immediate", seat.Metadata["session_name"], "other work is waiting", "--work"}
	clearBuiltinImportWarningCache()
	if code := run(args, &stdout, &stderr); code != 0 {
		j.t.Fatalf("gc %q = %d\n%s", args, code, stderr.String())
	}
	if j.typed(seat) != before+1 {
		j.t.Fatalf("the notice was not typed: %s", stdout.String())
	}
}

// resettle lets the claim grace pass again, which a new claim stamp restarts.
func (c *jointClock) resettle() {
	c.j.t.Helper()
	c.j.settle(c.seats...)
	c.note(-2 * idleClaimNudgeGrace)
}

// ready makes rows the beads `gc ready` answers.
func (c *jointClock) ready(rows ...beads.Bead) {
	c.j.t.Helper()
	data, err := json.Marshal(rows)
	if err != nil {
		c.j.t.Fatal(err)
	}
	c.j.answer("ready", string(data))
}

// wantOneMore fails unless exactly two notices were typed: first, and one more
// from from to to on the clock.
func (c *jointClock) wantOneMore(first string, from, to time.Duration) {
	c.j.t.Helper()
	if len(c.log) != 2 || c.log[0] != first || c.told[1] < from || c.told[1] > to {
		c.j.t.Fatalf("told at %q, want %q and one more from %s to %s\ncontroller log:\n%s", c.log, first, from, to, c.j.log.String())
	}
}

// With no controller reminder, one firing for three tasks and three seats is
// three notices, not one per task and seat.
func TestJointNudge_NoControllerReminderThreeTasksAreThreeNotices(t *testing.T) {
	c := newJointClock(t, 3)
	c.j.setCount(0)
	c.order(3)
	c.run(40 * time.Minute)
	c.want("0:00 A", "0:00 B", "0:00 C")
}

// A seat told of a backlog hears of the rest once it has claimed and closed a
// task.
func TestJointNudge_NoControllerReminderBacklogIsToldAgainAfterAClaim(t *testing.T) {
	c := newJointClock(t, 1)
	c.j.setCount(0)
	c.order(3)
	c.run(10 * time.Minute)
	c.want("0:00 A")
	c.j.claimStamp(c.seats[0], "ga-task0", `[{"id":"ga-task0","status":"closed","closed_at":"2000-01-01T00:00:00Z"}]`)
	routed := map[string]string{beadmeta.RoutedToMetadataKey: "worker"}
	c.ready(beads.Bead{ID: "ga-task1", Status: "open", Metadata: routed}, beads.Bead{ID: "ga-task2", Status: "open", Metadata: routed})
	c.run(25 * time.Minute)
	c.wantOneMore("0:00 A", 10*time.Minute, 16*time.Minute)
}

// The controller tells a seat that keeps the claim stamp of a bead it closed,
// after the order saw the work and found the seat busy: the pair takes that
// notice as its own, and the retries over 40 minutes add none.
func TestJointNudge_ControllerNoticeWithAStaleClaimIsNotRepeated(t *testing.T) {
	c := newJointClock(t, 1)
	seat := c.seats[0]
	c.j.claimStamp(seat, "ga-old", `[{"id":"ga-old","status":"closed","closed_at":"2000-01-01T00:00:00Z"}]`)
	c.resettle()
	c.j.active(seat, 0)
	c.order(1)
	c.j.active(seat, time.Hour)
	c.advance(8 * time.Second)
	c.tick()
	c.j.setCount(0)
	c.run(40 * time.Minute)
	c.want("0:08 A")
}

// A seat the controller tells while it holds open work is told again, once,
// after that work closes: it could not take the new task then. A notice from
// before the order's first look at the task does not count for the order.
func TestJointNudge_NoticeToABusyHandedSeatIsRepeatedOnceAfterItsWorkCloses(t *testing.T) {
	const open = `[{"id":"ga-u","status":"in_progress"}]`
	const closed = `[{"id":"ga-u","status":"closed","closed_at":"2099-01-01T00:00:00Z"}]`
	t.Run("closed after the order has seen the task", func(t *testing.T) {
		c := newJointClock(t, 1)
		seat := c.seats[0]
		c.j.claimStamp(seat, "ga-u", open)
		c.resettle()
		c.j.active(seat, 0)
		c.order(1)
		c.j.active(seat, time.Hour)
		c.advance(8 * time.Second)
		c.tick()
		c.j.setCount(0)
		c.run(5 * time.Minute)
		c.want("0:08 A")
		c.j.answer("show-ga-u", closed)
		c.run(40 * time.Minute)
		c.wantOneMore("0:08 A", 5*time.Minute, 15*time.Minute)
	})
	t.Run("closed before the order's first look", func(t *testing.T) {
		c := newJointClock(t, 1)
		c.j.claimStamp(c.seats[0], "ga-u", open)
		c.resettle()
		c.tick()
		c.j.setCount(0)
		c.j.answer("show-ga-u", closed)
		c.advance(8 * time.Second)
		c.order(1)
		c.run(40 * time.Minute)
		c.wantOneMore("0:00 A", 3*time.Minute, 9*time.Minute)
	})
}

// A seat the controller told of other work while a task was held is told of
// that task after its release.
func TestJointNudge_HeldTaskIsToldAfterAControllerNotice(t *testing.T) {
	c := newJointClock(t, 1)
	held := beads.Bead{ID: "ga-held", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
	c.j.storeReadyBead(held)
	released := held
	held.Labels = []string{"hold:mayor"}
	c.ready(held)
	c.step(func() { c.j.fire(c.seats[0], jointBeadEvent(t, events.BeadUpdated, held)) })
	c.tick()
	c.j.setCount(0)
	c.run(5 * time.Minute)
	c.want("0:00 A")
	c.ready(released)
	c.run(20 * time.Minute)
	c.wantOneMore("0:00 A", 5*time.Minute, 11*time.Minute)
}

// A reservation without a delivery does not count as told: the seat hears once
// it lapses.
func TestJointNudge_ReservationWithoutDeliveryDoesNotCountAsTold(t *testing.T) {
	c := newJointClock(t, 1)
	c.j.setCount(0)
	seat := c.seats[0]
	c.j.active(seat, 0)
	c.order(1)
	c.j.active(seat, time.Hour)
	c.step(func() {
		if err := c.j.store.SetMetadata(seat.ID, "work_nudge_reserved_at", time.Now().UTC().Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	})
	c.run(20 * time.Minute)
	if len(c.log) != 1 || c.told[0] < 3*time.Minute || c.told[0] > 6*time.Minute {
		t.Fatalf("told at %q, want once, from 3:00 to 6:00", c.log)
	}
}

// A notice for other work, delivered after the order saw an assigned bead,
// counts for that bead only on a seat that stamps its claims, and only if the
// seat was free of work then.
func TestJointNudge_AssignedWorkAfterANoticeForOtherWork(t *testing.T) {
	cases := map[string]struct {
		extra map[string]string
		claim string
		want  int
	}{
		"pool seat":                    {want: 1},
		"pool seat holding other work": {claim: "ga-u", want: 2},
		"named session":                {extra: map[string]string{"configured_named_session": "true", "session_origin": "named"}, want: 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			j := newJointNudgeCity(t, "local", "claude")
			j.live = true
			j.answer("live", "")
			seat := j.addSeat(1, tc.extra)
			j.sp.WaitForIdleErrors[seat.Metadata["session_name"]] = nil
			if tc.claim != "" {
				j.claimStamp(seat, tc.claim, `[{"id":"ga-u","status":"in_progress"}]`)
			}
			j.active(seat, 0)
			a := jointAnnouncements(t)["cascade assigned"]
			j.fire(seat, a.announce(j, seat))
			j.wantPending(a.pending, a.pair, true)
			j.active(seat, time.Hour)
			j.otherWorkNotice(seat)

			// The seat was busy, so the retry order looks again in 5 minutes.
			j.elapse(5*time.Minute+5*time.Second, seat)
			j.retry()
			if n := j.typed(seat); n != tc.want {
				t.Fatalf("typed %d notices, want %d", n, tc.want)
			}
		})
	}
}

// A queued --work line that is not a work notice (a claude session queues
// those) is stamped as a work notice when it is delivered.
func TestJointNudge_QueuedClaudeWorkLineStampsTheWorkNotice(t *testing.T) {
	j := newJointNudgeCity(t, "local", "claude")
	seat := j.seatWithActivity(time.Hour)
	var stdout, stderr bytes.Buffer
	clearBuiltinImportWarningCache()
	args := []string{"--city", j.cityPath, "session", "nudge", seat.Metadata["session_name"], "work is waiting", "--work", "--delivery", "queue"}
	if code := run(args, &stdout, &stderr); code != 0 {
		t.Fatalf("gc %q = %d\n%s", args, code, stderr.String())
	}
	j.wantQueued(1)
	if got := j.seat(seat).Metadata["last_work_nudge_delivered_at"]; got != "" {
		t.Fatalf("a queued line is stamped %q before delivery", got)
	}
	j.deliverQueued(seat)
	if n := j.typed(seat); n != 1 {
		t.Fatalf("typed %d, want the queued line delivered", n)
	}
	if j.seat(seat).Metadata["last_work_nudge_delivered_at"] == "" {
		t.Fatalf("the delivered work line left no work stamp: %v", j.seat(seat).Metadata)
	}
}

// Work held while its seat is told about other work is still announced once the
// hold lifts, although the seat's work stamp is later than the time the held
// pair started waiting.
func TestJointNudge_HeldWorkIsAnnouncedAfterANoticeForOtherWork(t *testing.T) {
	for name, queued := range map[string]bool{"typed": false, "queued": true} {
		t.Run(name, func(t *testing.T) {
			var j *jointNudgeCity
			if queued {
				j = newQueuedJointNudgeCity(t)
			} else {
				j = newJointNudgeCity(t, "local", "claude")
			}
			seat := j.seatWithActivity(time.Hour)
			route := func(id string, labels ...string) beads.Bead {
				return beads.Bead{ID: id, Status: "open", Labels: labels, Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
			}
			ready := func(rows ...beads.Bead) {
				data, err := json.Marshal(rows)
				if err != nil {
					t.Fatal(err)
				}
				j.answer("ready", string(data))
			}
			deliver := func() {
				if queued {
					j.deliverQueued(seat)
				} else {
					j.replay()
				}
			}
			held, other := route("ga-held", "hold:mayor"), route("ga-other-work")
			j.storeReadyBead(held)
			j.storeReadyBead(other)

			ready(held)
			j.fire(seat, jointBeadEvent(t, events.BeadUpdated, held))
			j.wantScriptNudges(0, seat)
			j.wantPending(jointRouteOrder+"-pending.json", "ga-held|worker", true)

			ready(held, other)
			j.fire(seat, jointBeadEvent(t, events.BeadUpdated, other))
			j.wantScriptNudges(1, seat)
			deliver()
			if n := j.typed(seat); n != 1 {
				t.Fatalf("typed %d, want the other work announced", n)
			}

			// Five minutes on, with the held pair ten minutes old.
			j.elapse(5*time.Minute, seat)
			j.elapse(10 * time.Minute) // no seats: the waiting pairs only
			held.Labels = nil
			if queued {
				store, err := beads.OpenFileStore(fsys.OSFS{}, filepath.Join(j.cityPath, ".gc", "beads.json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Update(held.ID, beads.UpdateOpts{RemoveLabels: []string{"hold:mayor"}}); err != nil {
					t.Fatal(err)
				}
			}
			ready(held)
			j.fire(seat, jointBeadEvent(t, events.BeadUpdated, beads.Bead{ID: "ga-unrelated", Status: "open"}))
			j.wantScriptNudges(2, seat)
			deliver()
			if n := j.typed(seat); n != 2 {
				t.Fatalf("typed %d, want the freed work announced too", n)
			}
		})
	}
}

// useBaseRouteScripts makes nudge-on-route run the scripts of testdata, which
// send work notices without the pool limits and read a held one as a failed
// send: a city whose pack is older than its gc.
func (j *jointNudgeCity) useBaseRouteScripts() {
	j.t.Helper()
	dir := j.t.TempDir()
	paths, err := filepath.Glob(filepath.Join(j.baseDir, "*.txt"))
	if err != nil || len(paths) == 0 {
		j.t.Fatalf("base scripts: %q %v", paths, err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			j.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, strings.TrimSuffix(filepath.Base(path), ".txt")), data, 0o755); err != nil {
			j.t.Fatal(err)
		}
	}
	order := j.routeOrder
	order.Exec = "'" + filepath.Join(dir, "nudge-on-route.sh") + "'"
	j.dispatcher = buildOrderDispatcherFromListExec([]orders.Order{order}, beads.NewMemStore(), j.eventLog, j.runOrder, events.Discard)
	startEventOrdersAtTheHead(j.t, j.dispatcher)
}

// A script older than gc keeps the pair of a held notice and sends it at its
// next firing once the seat is past the backoff.
func TestJointNudge_BaseScriptsKeepAHeldPair(t *testing.T) {
	j := newJointNudgeCity(t, "local", "claude")
	j.live = true
	j.answer("live", "")
	seat := j.seatWithActivity(time.Hour)
	j.useBaseRouteScripts()
	a := jointAnnouncements(t)["route"]

	// Another sender has just reserved a work notice for the seat.
	if err := j.store.SetMetadata(seat.ID, "work_nudge_reserved_at", time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	j.fire(seat, a.announce(j, seat))
	j.wantScriptNudges(1, seat)
	if n := j.typed(seat); n != 0 {
		t.Fatalf("typed %d times behind another sender's reservation, want 0", n)
	}
	j.wantPending(a.pending, a.pair, true)

	j.elapse(idleClaimNudgeBackoff+5*time.Second, seat)
	j.fire(seat, a.otherBead(t))
	j.wantScriptNudges(2, seat)
	if n := j.typed(seat); n != 1 {
		t.Fatalf("typed %d times after the backoff, want 1", n)
	}
	j.wantPending(a.pending, a.pair, false)
}

// retry-work-nudges is one more clock order in the per-tick dispatch budget.
// Under the default budget the three work-nudge orders all run in one pass; with
// the budget spent the rotation moves an event order to the next pass, and no
// further.
func TestJointNudge_RetryOrderInTheDispatchBudget(t *testing.T) {
	names := []string{jointCascadeOrder, jointRouteOrder, jointRetryOrder}
	cases := map[string]struct {
		budget        int
		first, second []string
	}{
		"default budget": {budget: config.DefaultMaxOrderDispatchesPerTick, first: names},
		"budget of two, rotation at the retry order": {
			budget: 2, first: []string{jointCascadeOrder, jointRetryOrder}, second: []string{jointRouteOrder},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			j := newJointNudgeCity(t, "local", "claude")
			if j.retryOrder.Name == "" {
				t.Fatalf("no %s order in the core pack", jointRetryOrder)
			}
			var mu sync.Mutex
			var ran []string
			record := func(_ context.Context, command, _ string, _ []string) ([]byte, error) {
				mu.Lock()
				defer mu.Unlock()
				for _, name := range names {
					if strings.Contains(command, "/"+name+".sh") {
						ran = append(ran, name)
					}
				}
				return nil, nil
			}
			aa := append(slices.Clone(j.dispatcher.(*memoryOrderDispatcher).aa), j.retryOrder)
			slices.SortFunc(aa, func(a, b orders.Order) int { return slices.Index(names, a.Name) - slices.Index(names, b.Name) })
			d := buildOrderDispatcherFromListExec(aa, beads.NewMemStore(), j.eventLog, record, events.Discard)
			m := d.(*memoryOrderDispatcher)
			t.Cleanup(func() { m.dispatchCancel() })
			// Only the event orders look at the head: the retry order has not
			// run, so it is due in the first pass.
			m.aa = aa[:2]
			startEventOrdersAtTheHead(t, d)
			m.aa = aa
			m.maxDispatchesPerTick = tc.budget
			m.nextDispatchStart = len(aa) - 1 // the retry order
			j.eventLog.Record(jointBeadEvent(t, events.BeadUpdated, beads.Bead{ID: "ga-routed", Status: "open"}))
			j.eventLog.Record(jointBeadEvent(t, events.BeadClosed, beads.Bead{ID: jointBlocker, Status: "closed"}))

			for pass, want := range [][]string{tc.first, tc.second} {
				ran = nil
				j.dispatchOn(d)
				slices.Sort(ran)
				want = slices.Sorted(slices.Values(want))
				if !slices.Equal(ran, want) {
					t.Fatalf("pass %d ran %q, want %q", pass+1, ran, want)
				}
			}
		})
	}
}
