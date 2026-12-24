package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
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
	store     *beads.MemStore
	sp        *runtime.Fake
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
		stdout:              io.Discard,
		stderr:              io.Discard,
	}
	snapshot := cr.loadSessionBeadSnapshot()
	result := buildDesiredStateWithSessionBeads(
		"test-city", c.cityPath, time.Now().UTC(), c.cfg, c.sp,
		c.store, nil, snapshot, nil, io.Discard,
	)
	cr.beadReconcileTick(context.Background(), newSeatWork(cr.workLegs()), result, cr.loadSessionBeadSnapshot(), nil, false)
}

// elapse moves the backstop's persisted pacing for seat into the past by d.
func (c *unnamedDemandCity) elapse(d time.Duration, seats ...beads.Bead) {
	c.t.Helper()
	for _, seat := range seats {
		at := c.seat(seat).Metadata["unnamed_demand_nudge_at"]
		if at == "" {
			continue
		}
		old := parseRFC3339OrZero(at).Add(-d).UTC().Format(time.RFC3339)
		if err := c.store.SetMetadata(seat.ID, "unnamed_demand_nudge_at", old); err != nil {
			c.t.Fatal(err)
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
