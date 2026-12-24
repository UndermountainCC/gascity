//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/orders"
	"github.com/gastownhall/gascity/internal/runtime"
)

// Joint checks of the two paths that nudge an idle seat: the controller's
// unnamed-demand nudge and the core pack's nudge-on-route and
// cascade-nudge-on-blocker-close orders. The two share one marker, the session
// bead's last_nudge_delivered_at, so these tests carry it across the real seam:
// the Go code writes it, the real `gc session list --json` prints it, and the
// real pack scripts, fired by the real order dispatcher, parse it. A script's
// own `gc session nudge` is recorded by a stub gc and then replayed with its
// exact arguments through the real command.
//
// The scripts' gc is a stub: it answers `events` from the recorded events and
// `session list` from bytes the real command printed just before the run, and
// records nudges instead of sending them. Its `ready` and `bd` answers are
// fixtures unless a test says otherwise. The runtime is a runtime.Fake.

const (
	jointRouteOrder   = "nudge-on-route"
	jointCascadeOrder = "cascade-nudge-on-blocker-close"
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
"session nudge") printf '%s\t%s\n' "$3" "$4" >> "$D/nudges" ;;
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
	now        time.Time // dispatcher clock
	fired      int       // order script runs
	replayed   int       // script nudges replayed through gc session nudge
}

// newJointNudgeCity builds a file-store city with one pool agent "worker" on a
// fake runtime, shared by the controller tick, the gc commands and the API
// server, plus a dispatcher holding the core pack's two work-nudge orders.
func newJointNudgeCity(t *testing.T, route, provider string) *jointNudgeCity {
	t.Helper()
	packDir, err := filepath.Abs("../../internal/bootstrap/packs/core")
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
		if o.Name == jointRouteOrder || o.Name == jointCascadeOrder {
			nudgeOrders = append(nudgeOrders, o)
		}
	}
	if len(nudgeOrders) != 2 {
		t.Fatalf("found %d work-nudge orders in the core pack, want 2", len(nudgeOrders))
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

func (j *jointNudgeCity) dispatch() {
	j.t.Helper()
	j.now = j.now.Add(10 * time.Second)
	j.dispatcher.dispatch(context.Background(), j.cityPath, j.now)
	j.dispatcher.drain(context.Background())
}

func jointBeadEvent(t *testing.T, typ string, b beads.Bead) events.Event {
	t.Helper()
	payload, err := json.Marshal(map[string]beads.Bead{"bead": b})
	if err != nil {
		t.Fatal(err)
	}
	return events.Event{Type: typ, Actor: "test", Subject: b.ID, Payload: payload}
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
	nudges := j.scriptNudges()
	for _, n := range nudges[j.replayed:] {
		var stderr bytes.Buffer
		clearBuiltinImportWarningCache()
		if code := run([]string{"--city", j.cityPath, "session", "nudge", n[0], n[1]}, &out, &stderr); code != 0 {
			j.t.Fatalf("gc session nudge = %d\n%s", code, stderr.String())
		}
	}
	j.replayed = len(nudges)
	return out.String()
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
	if _, got := pending[key]; got != want {
		j.t.Fatalf("%s (%q) holds %q = %v, want %v: %v", file, paths, key, got, want, pending)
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
// controller tick does not nudge that seat inside its window.
func TestJointNudge_OrderDeliveryHoldsController(t *testing.T) {
	forEachJointPath(t, func(t *testing.T, j *jointNudgeCity, a jointAnnouncement) {
		seat := j.seatWithActivity(time.Hour)
		j.settle(seat) // past the controller's own grace

		j.fire(seat, a.announce(j, seat))
		j.wantScriptNudges(1, seat)
		if out := j.replay(); !strings.HasPrefix(out, "Nudged ") {
			t.Fatalf("gc session nudge printed %q, want a live delivery", out)
		}
		if n := j.typed(seat); n != 1 {
			t.Fatalf("order: typed %d, want one delivered nudge", n)
		}
		j.wantListed(j.sessionList(), seat)

		j.tick()
		j.elapse(idleClaimNudgeGrace-30*time.Second, seat)
		j.tick()
		if n := j.typed(seat); n != 1 {
			t.Fatalf("controller nudged inside its %s window: typed %d, want 1", idleClaimNudgeGrace, n)
		}
		if j.marker(seat) == "" {
			t.Fatal("the delivered nudge left no marker")
		}
		j.elapse(40*time.Second, seat)
		j.tick()
		if n := j.typed(seat); n != 2 {
			t.Fatalf("controller past its window: typed %d, want 2", n)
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

// A seat whose provider gc session nudge cannot type into at a safe boundary
// gets the order's nudge queued, with exit 0 and no marker. The order records
// the pair as sent, and the controller, seeing no marker, nudges the seat too.
// This pins current behavior; it is not one of the five points, which all
// speak of a delivered nudge.
func TestJointNudge_QueuedOrderNudgeLeavesNoMarker(t *testing.T) {
	j := newJointNudgeCity(t, "local", "codex")
	seat := j.seatWithActivity(time.Hour)
	j.settle(seat)
	a := jointAnnouncements(t)["route"]

	j.fire(seat, a.announce(j, seat))
	j.wantScriptNudges(1, seat)
	if out := j.replay(); !strings.HasPrefix(out, "Queued nudge for ") {
		t.Fatalf("gc session nudge printed %q, want it queued", out)
	}
	j.wantPending(a.pending, a.pair, false)
	if j.typed(seat) != 0 || j.marker(seat) != "" {
		t.Fatalf("typed %d, marker %q, want nothing delivered or stamped", j.typed(seat), j.marker(seat))
	}
	j.tick()
	if n := j.typed(seat); n != 1 {
		t.Fatalf("controller typed %d times while the order's nudge was queued, want 1", n)
	}
}
