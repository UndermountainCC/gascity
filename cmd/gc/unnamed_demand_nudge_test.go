package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

// unnamedDemandCity is a warm pool whose template has a custom scale_check
// (which prints the contents of a file, so a test can change the count or break
// the check) and a custom work_query, so its demand names no bead.
type unnamedDemandCity struct {
	t         *testing.T
	cityPath  string
	countFile string
	cfg       *config.City
	store     beads.Store
	sp        *runtime.Fake
	log       bytes.Buffer // controller stdout
}

func newUnnamedDemandCity(t *testing.T, count, minActive, maxActive int) *unnamedDemandCity {
	t.Helper()
	cityPath := t.TempDir()
	c := &unnamedDemandCity{
		t:         t,
		cityPath:  cityPath,
		countFile: filepath.Join(cityPath, "demand"),
		store:     beads.NewMemStore(),
		sp:        runtime.NewFake(),
	}
	c.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "worker",
			StartCommand:      "true",
			ScaleCheck:        "cat '" + c.countFile + "'",
			WorkQuery:         "printf '[]'",
			MinActiveSessions: intPtr(minActive),
			MaxActiveSessions: intPtr(maxActive),
		}},
	}
	c.setCount(count)
	return c
}

func (c *unnamedDemandCity) setCount(n int) {
	c.t.Helper()
	if err := os.WriteFile(c.countFile, []byte(strconv.Itoa(n)+"\n"), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *unnamedDemandCity) breakScaleCheck() {
	c.t.Helper()
	if err := os.Remove(c.countFile); err != nil {
		c.t.Fatal(err)
	}
}

// addSeat adds an awake, running, trigger-less pool seat. extra overrides the
// bead's metadata.
func (c *unnamedDemandCity) addSeat(slot int, extra map[string]string) beads.Bead {
	c.t.Helper()
	name := "worker-bd-" + strconv.Itoa(slot)
	meta := map[string]string{
		"session_name":         name,
		"template":             "worker",
		"agent_name":           "worker-" + strconv.Itoa(slot),
		"pool_slot":            strconv.Itoa(slot),
		poolManagedMetadataKey: boolMetadata(true),
		"state":                "awake",
		"generation":           "1",
		"instance_token":       "token-" + strconv.Itoa(slot),
	}
	for k, v := range extra {
		meta[k] = v
	}
	seat, err := c.store.Create(beads.Bead{
		Title:    "worker",
		Type:     sessionBeadType,
		Status:   "open",
		Labels:   []string{sessionBeadLabel, "agent:worker"},
		Metadata: meta,
	})
	if err != nil {
		c.t.Fatalf("Create seat: %v", err)
	}
	if meta["state"] == "awake" {
		if err := c.sp.Start(context.Background(), name, runtime.Config{}); err != nil {
			c.t.Fatalf("Start seat: %v", err)
		}
	}
	return seat
}

// claim gives seat an in-progress bead.
func (c *unnamedDemandCity) claim(seat beads.Bead) {
	c.t.Helper()
	work, err := c.store.Create(beads.Bead{
		Title:    "claimed work waiting on an outside resource",
		Type:     "task",
		Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"},
	})
	if err != nil {
		c.t.Fatalf("Create work: %v", err)
	}
	status, assignee := "in_progress", seat.Metadata["session_name"]
	if err := c.store.Update(work.ID, beads.UpdateOpts{Status: &status, Assignee: &assignee}); err != nil {
		c.t.Fatalf("claim work: %v", err)
	}
}

// tick runs one controller tick from the store, as a freshly started controller
// would: nothing but the beads carries over from the tick before.
func (c *unnamedDemandCity) tick() {
	c.t.Helper()
	cr := &CityRuntime{
		cityPath:            c.cityPath,
		cityName:            "test-city",
		cfg:                 c.cfg,
		sp:                  c.sp,
		standaloneCityStore: c.store,
		sessionDrains:       newDrainTracker(),
		rec:                 events.Discard,
		stdout:              &c.log,
		stderr:              io.Discard,
	}
	snapshot := cr.loadSessionBeadSnapshot()
	result := buildDesiredStateWithSessionBeads(
		"test-city", c.cityPath, time.Now().UTC(), c.cfg, c.sp,
		c.store, nil, snapshot, nil, io.Discard,
	)
	cr.beadReconcileTick(context.Background(), newSeatWork(cr.workLegs()), result, cr.loadSessionBeadSnapshot(), nil, false)
}

// elapse moves the backstop's persisted pacing for seat, and the delivery stamps
// its nudge left, into the past by d.
func (c *unnamedDemandCity) elapse(d time.Duration, seats ...beads.Bead) {
	c.t.Helper()
	for _, seat := range seats {
		for _, key := range []string{"unnamed_demand_nudge_at", "last_nudge_delivered_at", "last_work_nudge_delivered_at", "work_nudge_reserved_at"} {
			at := c.seat(seat).Metadata[key]
			if at == "" {
				continue
			}
			old := parseRFC3339OrZero(at).Add(-d).UTC().Format(time.RFC3339)
			if err := c.store.SetMetadata(seat.ID, key, old); err != nil {
				c.t.Fatal(err)
			}
		}
	}
}

// settle observes the seats and lets the claim grace pass.
func (c *unnamedDemandCity) settle(seats ...beads.Bead) {
	c.t.Helper()
	c.tick()
	c.elapse(2*idleClaimNudgeGrace, seats...)
}

func (c *unnamedDemandCity) seat(seat beads.Bead) beads.Bead {
	c.t.Helper()
	got, err := c.store.Get(seat.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	return got
}

// nudgesTo is the nudges delivered to seat.
func (c *unnamedDemandCity) nudgesTo(seat beads.Bead) []runtime.Call {
	var calls []runtime.Call
	for _, call := range c.sp.SnapshotCalls() {
		if call.Method == "Nudge" && call.Name == seat.Metadata["session_name"] {
			calls = append(calls, call)
		}
	}
	return calls
}

func (c *unnamedDemandCity) nudgeCount() int {
	n := 0
	for _, call := range c.sp.SnapshotCalls() {
		if call.Method == "Nudge" {
			n++
		}
	}
	return n
}

// openSessions is the number of open session beads.
func (c *unnamedDemandCity) openSessions() int {
	c.t.Helper()
	open, err := loadSessionBeads(c.store)
	if err != nil {
		c.t.Fatal(err)
	}
	return len(open)
}

func (c *unnamedDemandCity) wantNudges(want int) {
	c.t.Helper()
	if got := c.nudgeCount(); got != want {
		c.t.Fatalf("nudges = %d, want %d", got, want)
	}
}

func (c *unnamedDemandCity) wantOpenSessions(want int) {
	c.t.Helper()
	if got := c.openSessions(); got != want {
		c.t.Fatalf("open session beads = %d, want %d", got, want)
	}
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandNudgesAnIdleSeatOnce(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	seat := c.addSeat(1, nil)

	c.tick() // first observation starts the grace
	c.wantNudges(0)
	c.elapse(2*idleClaimNudgeGrace, seat)
	c.tick()
	c.tick() // inside the backoff

	c.wantNudges(1)
	if got := c.nudgesTo(seat)[0].Message; got != defaultPoolClaimNudge {
		t.Fatalf("nudge = %q, want the claim line %q", got, defaultPoolClaimNudge)
	}
	got := c.seat(seat)
	if trigger := got.Metadata[beadmeta.TriggerBeadIDMetadataKey]; trigger != "" {
		t.Fatalf("trigger bead = %q, want none named", trigger)
	}
	if count := got.Metadata["unnamed_demand_nudge_count"]; count != "1" {
		t.Fatalf("persisted attempts = %q, want 1", count)
	}
	c.wantOpenSessions(1)
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandZeroCountSendsNothingAndResets(t *testing.T) {
	c := newUnnamedDemandCity(t, 0, 1, 5)
	seat := c.addSeat(1, nil)

	c.settle(seat)
	c.tick()
	c.wantNudges(0)

	c.setCount(1)
	c.settle(seat)
	c.tick()
	c.wantNudges(1)

	c.setCount(0)
	c.tick()
	if got := c.seat(seat).Metadata["unnamed_demand_nudge_count"]; got != "" {
		t.Fatalf("attempts after the count returned to 0 = %q, want cleared", got)
	}
	c.wantNudges(1)
	c.wantOpenSessions(1)
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandFailedScaleCheckHolds(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	seat := c.addSeat(1, nil)
	c.settle(seat)
	before := c.seat(seat).Metadata["unnamed_demand_nudge_at"]

	c.breakScaleCheck()
	c.tick()

	c.wantNudges(0)
	if got := c.seat(seat).Metadata["unnamed_demand_nudge_at"]; got != before {
		t.Fatalf("pacing marker = %q after a failed check, want it kept at %q", got, before)
	}
	c.wantOpenSessions(1)
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandAttemptsStopAtMax(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	seat := c.addSeat(1, nil)
	c.settle(seat)

	for range idleClaimNudgeMaxAttempts + 3 {
		c.tick()
		c.elapse(2*idleClaimNudgeBackoff, seat)
	}

	c.wantNudges(idleClaimNudgeMaxAttempts)
	if got := c.seat(seat); got.Status == "closed" || got.Metadata["state"] == "draining" {
		t.Fatalf("spent attempts must leave the seat alone: status=%q state=%q", got.Status, got.Metadata["state"])
	}
	c.wantOpenSessions(1)
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandClaimBetweenTicksResetsAttempts(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	seat := c.addSeat(1, nil)
	c.settle(seat)
	for range idleClaimNudgeMaxAttempts + 1 {
		c.tick()
		c.elapse(2*idleClaimNudgeBackoff, seat)
	}
	c.wantNudges(idleClaimNudgeMaxAttempts)

	// The seat claimed and finished a bead between two ticks: only the claim
	// stamp is left to show it.
	if err := c.store.SetMetadata(seat.ID, beadmeta.CurrentClaimBeadIDMetadataKey, "w-done"); err != nil {
		t.Fatal(err)
	}
	c.settle(seat)
	c.tick()

	c.wantNudges(idleClaimNudgeMaxAttempts + 1)
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandOneNudgePerCountedBead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
	}{
		{name: "count 1, two idle seats", count: 1},
		{name: "count 2, two idle seats", count: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, tc.count, 2, 5)
			one, two := c.addSeat(1, nil), c.addSeat(2, nil)
			c.settle(one, two)

			c.tick()
			c.wantNudges(tc.count)
			c.tick() // the other seat is still due; the nudged one is being waited on
			c.wantNudges(tc.count)
			c.wantOpenSessions(2)
		})
	}
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandWaitsAfterAnotherDelivery(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	seat := c.addSeat(1, nil)
	c.settle(seat)
	stamp := func(ago time.Duration) {
		t.Helper()
		at := time.Now().Add(-ago).UTC().Format(time.RFC3339)
		if err := c.store.SetMetadata(seat.ID, "last_nudge_delivered_at", at); err != nil {
			t.Fatal(err)
		}
	}

	stamp(idleClaimNudgeGrace / 3)
	c.tick()
	c.wantNudges(0)

	stamp(2 * idleClaimNudgeGrace)
	c.tick()
	c.wantNudges(1)

	// A retry waits out the backoff after another delivery too.
	c.elapse(2*idleClaimNudgeBackoff, seat)
	stamp((idleClaimNudgeGrace + idleClaimNudgeBackoff) / 2) // past the grace, inside the backoff
	c.tick()
	c.wantNudges(1)
	stamp(2 * idleClaimNudgeBackoff)
	c.tick()
	c.wantNudges(2)
}

// A seat holding in-progress work is busy however quiet its terminal is. The
// counted demand still grows the pool, and nothing is nudged for it while the
// new seat is being started.
func TestCityRuntimeBeadReconcileTick_UnnamedDemandBusySeatIsNeverNudged(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxActive    int
		wantSessions int
	}{
		{name: "pool below max grows by one", maxActive: 5, wantSessions: 2},
		{name: "pool at max stays", maxActive: 1, wantSessions: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, 1, 0, tc.maxActive)
			seat := c.addSeat(1, nil)
			c.claim(seat)

			c.settle(seat)
			c.tick()
			c.elapse(2*idleClaimNudgeBackoff, seat)
			c.tick()

			c.wantNudges(0)
			c.wantOpenSessions(tc.wantSessions)
		})
	}
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandStartingSeatCountsAgainstTheCount(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 2, 5)
	idle := c.addSeat(1, nil)
	c.addSeat(2, map[string]string{
		"state":                "start-pending",
		"pending_create_claim": boolMetadata(true),
	})

	c.settle(idle)
	c.tick()

	c.wantNudges(0)
	c.wantOpenSessions(2)
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandJustStartedSeatCountsAgainstTheCount(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 2, 5)
	idle := c.addSeat(1, nil)
	started := c.addSeat(2, map[string]string{"creation_complete_at": time.Now().UTC().Format(time.RFC3339)})

	c.settle(idle)
	c.tick()
	c.wantNudges(0)

	old := time.Now().Add(-2 * idleClaimNudgeGrace).UTC().Format(time.RFC3339)
	if err := c.store.SetMetadata(started.ID, "creation_complete_at", old); err != nil {
		t.Fatal(err)
	}
	c.tick()
	c.wantNudges(1)
}

// A tick's reconcile can start a pending seat before the backstop runs, so the
// still-pending seat is checked against the backstop alone.
func TestNudgeUnnamedPoolDemandCountsAPendingSeatAgainstTheCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
		want    int
	}{
		{name: "no other seat", want: 1},
		{name: "a start-pending seat", pending: true, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, 1, 0, 5)
			c.addSeat(1, map[string]string{
				"unnamed_demand_nudge_count": "0",
				"unnamed_demand_nudge_at":    time.Now().Add(-2 * idleClaimNudgeGrace).UTC().Format(time.RFC3339),
				"unnamed_demand_nudge_token": "token-1",
			})
			if tc.pending {
				c.addSeat(2, map[string]string{"state": "start-pending", "pending_create_claim": boolMetadata(true)})
			}
			sessions, err := loadSessionBeads(c.store)
			if err != nil {
				t.Fatal(err)
			}

			nudgeUnnamedPoolDemand(c.sp, c.cfg, beads.SessionStore{Store: c.store}, sessions, unnamedDemand{
				counts:    map[string]int{"worker": 1},
				holdsWork: func(beads.Bead) (bool, error) { return false, nil },
			}, time.Now(), io.Discard)

			c.wantNudges(tc.want)
		})
	}
}

// The tick's assigned-work snapshot can be behind the store, so delivery reads
// the seat's work live.
func TestNudgeUnnamedPoolDemandReadsTheSeatsWorkLive(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	seat := c.addSeat(1, nil)
	c.settle(seat)
	c.claim(seat)

	cr := &CityRuntime{cityPath: c.cityPath, cfg: c.cfg, standaloneCityStore: c.store}
	sessions, err := loadSessionBeads(c.store)
	if err != nil {
		t.Fatal(err)
	}
	nudgeUnnamedPoolDemand(c.sp, c.cfg, beads.SessionStore{Store: c.store}, sessions, unnamedDemand{
		counts:    map[string]int{"worker": 1},
		holdsWork: unnamedDemandSeatWork(cr.workLegs()),
	}, time.Now(), io.Discard)

	c.wantNudges(0)
	if got := c.seat(seat).Metadata["unnamed_demand_nudge_at"]; got != "" {
		t.Fatalf("marker = %q on a seat that holds work, want cleared", got)
	}
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandLeavesGeneratedQueryPoolsAlone(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	c.cfg.Agents[0].WorkQuery = ""
	seat := c.addSeat(1, nil)

	c.settle(seat)
	c.tick()

	c.wantNudges(0)
	if got := c.seat(seat).Metadata["unnamed_demand_nudge_at"]; got != "" {
		t.Fatalf("marker = %q on a pool with the generated work query, want none", got)
	}
}

func TestUnnamedDemandCountsForReportsOnlyAnsweredCustomPools(t *testing.T) {
	custom := config.Agent{Name: "worker", ScaleCheck: "echo 2", WorkQuery: "printf '[]'"}
	cfg := &config.City{Agents: []config.Agent{
		custom,
		{Name: "generated-query", ScaleCheck: "echo 2"},
		{Name: "generated-check", WorkQuery: "printf '[]'"},
	}}
	pools := []poolEvalWork{{agentIdx: 0}, {agentIdx: 1}, {agentIdx: 2}}
	counts := map[string]int{"worker": 2, "generated-query": 2, "generated-check": 2}

	for _, tc := range []struct {
		name     string
		counts   map[string]int
		partials map[string]bool
		want     map[string]int
	}{
		{"answered", counts, nil, map[string]int{"worker": 2}},
		{"answered with nothing", nil, nil, map[string]int{"worker": 0}},
		{"partial is unknown, not zero", counts, map[string]bool{"worker": true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := unnamedDemandCountsFor(cfg, pools, tc.counts, tc.partials); !maps.Equal(got, tc.want) {
				t.Fatalf("counts = %v, want %v", got, tc.want)
			}
		})
	}
}

// dueSeat adds a seat whose grace has already passed.
func (c *unnamedDemandCity) dueSeat(slot int, extra map[string]string) {
	c.t.Helper()
	meta := map[string]string{
		"unnamed_demand_nudge_count": "0",
		"unnamed_demand_nudge_at":    time.Now().Add(-2 * idleClaimNudgeGrace).UTC().Format(time.RFC3339),
		"unnamed_demand_nudge_token": "token-" + strconv.Itoa(slot),
	}
	maps.Copy(meta, extra)
	c.addSeat(slot, meta)
}

// backstop runs the unnamed-demand backstop alone over the open seats.
func (c *unnamedDemandCity) backstop(demand unnamedDemand) {
	c.t.Helper()
	sessions, err := loadSessionBeads(c.store)
	if err != nil {
		c.t.Fatal(err)
	}
	nudgeUnnamedPoolDemand(c.sp, c.cfg, beads.SessionStore{Store: c.store}, sessions, demand, time.Now(), &c.log)
}

func holdsNoWork(beads.Bead) (bool, error) { return false, nil }

func TestCityRuntimeBeadReconcileTick_UnnamedDemandDialogSeatLeavesTheCount(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 2, 5)
	blocked, idle := c.addSeat(1, nil), c.addSeat(2, nil)
	c.sp.SetPendingInteraction(blocked.Metadata["session_name"], &runtime.PendingInteraction{RequestID: "r1"})
	c.settle(blocked, idle)

	c.tick()

	if got := len(c.nudgesTo(blocked)); got != 0 {
		t.Fatalf("nudges to the seat with an open dialog = %d, want 0", got)
	}
	if got := len(c.nudgesTo(idle)); got != 1 {
		t.Fatalf("nudges to the idle seat = %d, want 1", got)
	}
}

// Some providers report a block only when asked to deliver.
func TestCityRuntimeBeadReconcileTick_UnnamedDemandRefusedDeliveryLeavesTheCount(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		attempts string // the refused seat's, after the tick
		wantIdle int    // nudges to the other seat
	}{
		{"agent blocked", runtime.ErrAgentBlocked, "0", 1},
		{"busy", runtime.ErrSessionBusy, "0", 1},
		{"pending interaction", runtime.ErrPendingInteraction, "0", 1},
		{"session not found", runtime.ErrSessionNotFound, "0", 1},
		{"an error that may have delivered", errors.New("timed out"), "1", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, 1, 2, 5)
			refused, idle := c.addSeat(1, nil), c.addSeat(2, nil)
			c.sp.NudgeErrors = map[string]error{refused.Metadata["session_name"]: tc.err}
			c.settle(refused, idle)

			c.tick()

			if got := len(c.nudgesTo(refused)); got != 1 {
				t.Fatalf("delivery tries on the first seat = %d, want 1", got)
			}
			if got := len(c.nudgesTo(idle)); got != tc.wantIdle {
				t.Fatalf("nudges to the second seat = %d, want %d", got, tc.wantIdle)
			}
			got := c.seat(refused).Metadata
			if got["unnamed_demand_nudge_count"] != tc.attempts {
				t.Fatalf("attempts kept = %q, want %q", got["unnamed_demand_nudge_count"], tc.attempts)
			}
			if got["last_nudge_delivered_at"] != "" {
				t.Fatalf("delivery stamp = %q on a failed delivery, want none", got["last_nudge_delivered_at"])
			}
			if tc.wantIdle > 0 && c.seat(idle).Metadata["last_nudge_delivered_at"] == "" {
				t.Fatal("no delivery stamp on the nudged seat")
			}
		})
	}
}

func TestNudgeUnnamedPoolDemandHoldsAfterAClaimNudge(t *testing.T) {
	for _, tc := range []struct {
		name string
		ago  time.Duration
		want int
	}{
		{"inside the window", idleClaimNudgeGrace / 3, 0},
		{"past it", 2 * idleClaimNudgeGrace, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, 1, 0, 5)
			c.dueSeat(1, map[string]string{idleClaimNudgeAtKey: time.Now().Add(-tc.ago).UTC().Format(time.RFC3339)})

			c.backstop(unnamedDemand{counts: map[string]int{"worker": 1}, holdsWork: holdsNoWork})

			c.wantNudges(tc.want)
		})
	}
}

func TestNudgeUnnamedPoolDemandReadsNoWorkOnceTheCountIsSpent(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	for slot := 1; slot <= 3; slot++ {
		c.dueSeat(slot, nil)
	}
	reads := 0
	demand := unnamedDemand{
		counts:    map[string]int{"worker": 1},
		holdsWork: func(beads.Bead) (bool, error) { reads++; return false, nil },
	}

	c.backstop(demand)
	if reads != 1 {
		t.Fatalf("live work reads = %d, want 1", reads)
	}
	c.backstop(demand) // the nudged seat still has the whole count
	if reads != 1 {
		t.Fatalf("live work reads once the count is spent = %d, want 1", reads)
	}
	c.wantNudges(1)
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandRearmsSlowlyOnceSpent(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 0, 5)
	seat := c.addSeat(1, nil)
	name := seat.Metadata["session_name"]
	c.settle(seat)
	for range idleClaimNudgeMaxAttempts + 1 { // the last tick finds the run spent
		c.tick()
		c.elapse(2*idleClaimNudgeBackoff, seat)
	}
	c.wantNudges(idleClaimNudgeMaxAttempts)
	sinceLast := 4 * idleClaimNudgeBackoff // elapsed after the last nudge and after that tick
	spentLines := func() int { return strings.Count(c.log.String(), "has not claimed after") }

	// Every tick is a fresh controller, so the re-arm is read from the store.
	c.elapse(unnamedDemandNudgeRearm-time.Minute-sinceLast, seat)
	c.tick()
	c.wantNudges(idleClaimNudgeMaxAttempts)

	// A refused re-arm is not the window's nudge.
	c.elapse(2*time.Minute, seat)
	c.sp.NudgeErrors = map[string]error{name: runtime.ErrSessionBusy}
	c.tick()
	c.sp.NudgeErrors = nil
	c.wantNudges(idleClaimNudgeMaxAttempts + 1) // the refused try
	c.tick()
	c.wantNudges(idleClaimNudgeMaxAttempts + 2)

	c.tick()
	c.elapse(2*idleClaimNudgeBackoff, seat)
	c.tick()
	c.wantNudges(idleClaimNudgeMaxAttempts + 2)

	c.elapse(unnamedDemandNudgeRearm, seat)
	c.tick()
	c.tick()
	c.wantNudges(idleClaimNudgeMaxAttempts + 3)
	if got := spentLines(); got != 1 {
		t.Fatalf("spent attempts logged %d times, want once:\n%s", got, c.log.String())
	}

	c.setCount(0)
	c.tick()
	if got := c.seat(seat).Metadata["unnamed_demand_nudge_exhausted"]; got != "" {
		t.Fatalf("exhausted mark after the count returned to 0 = %q, want cleared", got)
	}
}

func TestNudgeUnnamedPoolDemandSkipsTriggeredAndDrainingSeats(t *testing.T) {
	for _, tc := range []struct {
		name     string
		extra    map[string]string
		draining bool
		want     int
	}{
		{name: "idle seat", want: 1},
		{name: "seat with a trigger", extra: map[string]string{beadmeta.TriggerBeadIDMetadataKey: "w-1"}},
		{name: "drain in progress", draining: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, 1, 0, 5)
			c.dueSeat(1, tc.extra)

			c.backstop(unnamedDemand{
				counts:    map[string]int{"worker": 1},
				holdsWork: holdsNoWork,
				draining:  func(string) bool { return tc.draining },
			})

			c.wantNudges(tc.want)
		})
	}
}

func TestCityRuntimeBeadReconcileTick_UnnamedDemandSuspendedNudgesNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		suspend func(*config.City)
		want    int
	}{
		{"nothing suspended", func(*config.City) {}, 1},
		{"suspended agent", func(cfg *config.City) { cfg.Agents[0].Suspended = true }, 0},
		{"suspended rig", func(cfg *config.City) { cfg.Rigs[0].Suspended = true }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, 1, 0, 5)
			c.cfg.Rigs = []config.Rig{{Name: "rig-a", Path: t.TempDir()}}
			c.cfg.Agents[0].Dir = "rig-a"
			seat := c.addSeat(1, map[string]string{"template": "rig-a/worker", "agent_name": "rig-a/worker-1"})
			c.settle(seat)

			tc.suspend(c.cfg)
			c.tick()

			c.wantNudges(tc.want)
		})
	}
}

// workNotice stamps seat as another sender's delivered work notice does, age
// ago.
func (c *unnamedDemandCity) workNotice(seat beads.Bead, age time.Duration) {
	c.t.Helper()
	at := time.Now().Add(-age).UTC().Format(time.RFC3339)
	for _, key := range []string{"last_nudge_delivered_at", "last_work_nudge_delivered_at"} {
		if err := c.store.SetMetadata(seat.ID, key, at); err != nil {
			c.t.Fatal(err)
		}
	}
}

// A work notice another sender delivered answers the pool's demand for the
// backoff, so no other seat is nudged for the same task.
func TestUnnamedDemand_ASeatToldByAnotherSenderAnswersTheCount(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 2, 2)
	told, other := c.addSeat(1, nil), c.addSeat(2, nil)
	c.settle(told, other)
	c.workNotice(told, 0)
	c.tick()
	c.wantNudges(0)

	// Two tasks and one seat told: the other seat takes the second.
	c.setCount(2)
	c.tick()
	c.wantNudges(1)
	if n := len(c.nudgesTo(other)); n != 1 {
		t.Fatalf("the seat not yet told got %d nudges, want 1", n)
	}
}

// Another sender's work notice is one of the run's three attempts.
func TestUnnamedDemand_AnotherSendersWorkNoticeIsAnAttempt(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 1, 1)
	seat := c.addSeat(1, nil)
	c.settle(seat)
	c.workNotice(seat, 0)
	c.tick()
	c.wantNudges(0)
	for _, want := range []int{1, 2, 2} {
		c.elapse(idleClaimNudgeBackoff, seat)
		c.tick()
		c.wantNudges(want)
	}
}

// A delivery that was no work notice counts for nothing and holds the first
// nudge only for the claim grace.
func TestUnnamedDemand_ADeliveryThatIsNoWorkNoticeIsNoAttempt(t *testing.T) {
	c := newUnnamedDemandCity(t, 1, 1, 1)
	seat := c.addSeat(1, nil)
	c.settle(seat)
	if err := c.store.SetMetadata(seat.ID, "last_nudge_delivered_at", time.Now().Add(-2*time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	c.tick()
	c.wantNudges(1)
	if got := c.seat(seat).Metadata["unnamed_demand_nudge_count"]; got != "1" {
		t.Fatalf("attempts = %q, want 1", got)
	}
}

// A seat that claimed since its notice answers none of the count: the next
// task goes to another seat without waiting out its backoff.
func TestUnnamedDemand_ASeatThatClaimedNoLongerAnswersTheCount(t *testing.T) {
	for name, holding := range map[string]bool{"holding the work": true, "work closed": false} {
		t.Run(name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, 1, 2, 2)
			first, second := c.addSeat(1, nil), c.addSeat(2, nil)
			c.settle(first, second)
			c.tick()
			c.tick()
			c.wantNudges(1)
			if holding {
				c.claim(first)
			}
			if err := c.store.SetMetadata(first.ID, beadmeta.CurrentClaimBeadIDMetadataKey, "ga-claimed"); err != nil {
				t.Fatal(err)
			}
			c.tick()
			c.wantNudges(2)
			if n := len(c.nudgesTo(second)); n != 1 {
				t.Fatalf("second seat got %d nudges, want 1", n)
			}
		})
	}
}

// Rule 4 on the controller path: a task that arrives just after a notice is
// announced once the backoff is over, however far the old demand's run had got.
func TestJointNudge_Rule4ControllerAnnouncesNewWorkAfterTheBackoff(t *testing.T) {
	for name, attempts := range map[string]int{"after the first attempt": 1, "with the run spent": idleClaimNudgeMaxAttempts} {
		t.Run(name, func(t *testing.T) {
			c := newUnnamedDemandCity(t, 1, 1, 1)
			seat := c.addSeat(1, nil)
			c.settle(seat)
			c.tick()
			for i := 1; i < attempts; i++ {
				c.elapse(idleClaimNudgeBackoff, seat)
				c.tick()
			}
			c.wantNudges(attempts)

			c.setCount(2)
			c.tick()
			c.elapse(idleClaimNudgeBackoff-20*time.Second, seat)
			c.tick()
			c.wantNudges(attempts)
			c.elapse(20*time.Second, seat)
			c.tick()
			c.wantNudges(attempts + 1)
		})
	}
}
