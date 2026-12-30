package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// newWorkNoticeCity is a pool of three running claude seats for the limit's
// tests. Every nudge store opened from here is the city's own, so no test
// starts a bead backend.
func newWorkNoticeCity(t *testing.T) (*unnamedDemandCity, []beads.Bead) {
	t.Helper()
	clearGCEnv(t)
	t.Setenv("GC_BEADS", "file")
	c := newUnnamedDemandCity(t, 1, 3, 3)
	c.cfg.Ops.Authoritative = config.OpsKinds()
	prevOpen, prevPoller := openNudgeWorkStore, startNudgePoller
	openNudgeWorkStore = func(string, string) (beads.Store, error) { return c.store, nil }
	startNudgePoller = func(_, _, _ string) error { return nil }
	t.Cleanup(func() { openNudgeWorkStore, startNudgePoller = prevOpen, prevPoller })
	claude := map[string]string{"provider_kind": "claude"}
	return c, []beads.Bead{c.addSeat(1, claude), c.addSeat(2, claude), c.addSeat(3, claude)}
}

func wantReserve(t *testing.T, limit *workNoticeLimit, front *sessionpkg.Store, req workNoticeRequest, at time.Time, want workNoticeHold) {
	t.Helper()
	if _, held := limit.reserve(front, req, at); held != want {
		t.Fatalf("reserve(%s) held %q, want %q", req.sessionID, held, want)
	}
}

// A sender that reserves a seat and dies before typing delays the seat's next
// notice by the backoff and loses none: a reservation proves no delivery.
func TestWorkNoticeReservationLapsesAndProvesNoDelivery(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	front := sessionFrontDoor(c.store)
	limit := newWorkNoticeLimit(c.cityPath, c.cfg, 0, io.Discard)
	now := time.Now().UTC().Truncate(time.Second)
	req := workNoticeRequest{sessionID: seats[0].ID}

	wantReserve(t, limit, front, req, now, "")
	wantReserve(t, limit, front, req, now.Add(time.Second), workNoticeHeldSeat)

	queued := queuedNudge{SessionID: seats[0].ID, CreatedAt: now.Add(time.Second)}
	reason, blocked, err := blockedQueuedWorkNoticeReason(front, queued)
	if err != nil || blocked {
		t.Fatalf("queued notice behind a reservation: blocked %t (%q), err %v; want it delivered", blocked, reason, err)
	}

	wantReserve(t, limit, front, req, now.Add(idleClaimNudgeBackoff+time.Second), "")
}

func TestWorkNoticeLimitHoldsPoolAndLock(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	front := sessionFrontDoor(c.store)
	limit := newWorkNoticeLimit(c.cityPath, c.cfg, 0, io.Discard)
	now := time.Now().UTC().Truncate(time.Second)
	a, b, third := seats[0].ID, seats[1].ID, seats[2].ID

	if err := front.RecordWorkNudge(a, now); err != nil {
		t.Fatal(err)
	}
	wantReserve(t, limit, front, workNoticeRequest{sessionID: a}, now, workNoticeHeldSeat)
	wantReserve(t, limit, front, workNoticeRequest{sessionID: a, queuesOnly: true}, now, "")
	wantReserve(t, limit, front, workNoticeRequest{sessionID: b, poolMax: atMostTold(1)}, now, workNoticeHeldPool)
	wantReserve(t, limit, front, workNoticeRequest{sessionID: b, poolMax: atMostTold(2)}, now, "")
	// The delivered notice and the reservation both count.
	wantReserve(t, limit, front, workNoticeRequest{sessionID: third, poolMax: atMostTold(2)}, now, workNoticeHeldPool)

	// A seat that claimed since its notice is no longer answering it.
	if err := c.store.SetMetadata(a, beadmeta.CurrentClaimBeadIDMetadataKey, "work-1"); err != nil {
		t.Fatal(err)
	}
	wantReserve(t, limit, front, workNoticeRequest{sessionID: third, poolMax: atMostTold(2)}, now, "")

	unlock, err := lockWorkNotices(c.cityPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	wantReserve(t, limit, front, workNoticeRequest{sessionID: third}, now.Add(time.Hour), workNoticeHeldLock)
}

// --unless-claim holds a notice from a seat whose claimed bead is still the
// one named, after the backoff too, and from no seat that claimed since.
func TestSessionNudgeUnlessClaimHoldsASeatThatClaimedNothingSince(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	front := sessionFrontDoor(c.store)
	send := func(unless string) (int, string) {
		t.Helper()
		target := workNoticeTarget(c, seats[0])
		target.workNotice = true
		target.unlessClaim = &unless
		var stdout, stderr bytes.Buffer
		code := deliverSessionNudgeKeyed(target, c.store, c.sp, "work is waiting", nudgeDeliveryWaitIdle, "", true, &stdout, &stderr)
		return code, stdout.String()
	}

	if code, out := send(""); code != 1 || !strings.Contains(out, `"held":"told"`) {
		t.Fatalf("no claim since: exit %d, %s", code, out)
	}
	if _, err := front.SetCurrentClaim(seats[0].ID, "gc-other"); err != nil {
		t.Fatal(err)
	}
	if code, out := send("gc-other"); code != 1 || !strings.Contains(out, `"held":"told"`) {
		t.Fatalf("same claim: exit %d, %s", code, out)
	}
	if code, out := send(""); code != 0 || !strings.Contains(out, `"work_claim":"gc-other"`) {
		t.Fatalf("claimed since: exit %d, %s", code, out)
	}
}

func TestSessionNudgeWorkHeldExitsNonZeroAndTypesNothing(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	if err := sessionFrontDoor(c.store).RecordWorkNudge(seats[0].ID, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	target := workNoticeTarget(c, seats[0])
	target.workNotice = true

	var stdout, stderr bytes.Buffer
	code := deliverSessionNudgeKeyed(target, c.store, c.sp, "work is waiting", nudgeDeliveryWaitIdle, "", true, &stdout, &stderr)

	if code != 1 {
		t.Fatalf("exit = %d, want 1; stderr %q", code, stderr.String())
	}
	var got sessionNudgeHeldJSON
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
	if got.OK || got.Error.Code != sessionNudgeHeldErrorCode || got.Error.ExitCode != 1 || got.WorkNotice.Held != workNoticeHeldSeat {
		t.Fatalf("payload = %+v, want a held failure for the seat", got)
	}
	if !strings.Contains(stderr.String(), "held") {
		t.Fatalf("stderr = %q, want the hold", stderr.String())
	}
	wantNothingTyped(t, c)
}

// A sling to a seat that was just sent a work notice types nothing and drops
// nothing: the notice is queued for when the backoff has passed, and a second
// sling joins it.
func TestDeliverSlingNudgeDefersForARecentlyToldSeat(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	told := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	if err := sessionFrontDoor(c.store).RecordWorkNudge(seats[0].ID, told); err != nil {
		t.Fatal(err)
	}
	target := workNoticeTarget(c, seats[0])

	var stdout, stderr bytes.Buffer
	deliverSlingNudge(target, c.sp, c.store, nil, c.cityPath, "work-1", &stdout, &stderr)
	deliverSlingNudge(target, c.sp, c.store, nil, c.cityPath, "work-2", &stdout, &stderr)

	wantNothingTyped(t, c)
	wantDeferredSlingNotices(t, c, seats[0], told.Add(idleClaimNudgeBackoff+time.Second), 2)
	if !strings.Contains(stderr.String(), "deferred") {
		t.Fatalf("stderr = %q, want the deferral", stderr.String())
	}
}

// A rig's store holds no session row; the sling reads the seat from the city's.
func TestDeliverSlingNudgeReadsARigTargetsSeatFromTheCityStore(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	writeSlingTestCity(t, c.cityPath, "[workspace]\nname = \"test-city\"\n")
	told := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	if err := sessionFrontDoor(c.store).RecordWorkNudge(seats[0].ID, told); err != nil {
		t.Fatal(err)
	}
	target := workNoticeTarget(c, seats[0])
	target.sessionID = ""

	var stdout, stderr bytes.Buffer
	deliverSlingNudge(target, c.sp, beads.NewMemStore(), nil, c.cityPath, "work-1", &stdout, &stderr)

	wantNothingTyped(t, c)
	wantDeferredSlingNotices(t, c, seats[0], told.Add(idleClaimNudgeBackoff+time.Second), 1)
}

func TestDeliverSlingNudgeStampsTheWorkNotice(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	c.sp.WaitForIdleErrors[seats[0].Metadata["session_name"]] = nil

	var stdout, stderr bytes.Buffer
	deliverSlingNudge(workNoticeTarget(c, seats[0]), c.sp, c.store, nil, c.cityPath, "work-1", &stdout, &stderr)

	got := c.seat(seats[0]).Metadata
	if got[sessionpkg.MetadataLastWorkNudgeDeliveredAt] == "" || got[sessionpkg.MetadataWorkNudgeReservedAt] != "" {
		t.Fatalf("work stamp %q, reservation %q; want stamped and released; stdout %q stderr %q",
			got[sessionpkg.MetadataLastWorkNudgeDeliveredAt], got[sessionpkg.MetadataWorkNudgeReservedAt], stdout.String(), stderr.String())
	}
}

func workNoticeTarget(c *unnamedDemandCity, seat beads.Bead) nudgeTarget {
	return nudgeTarget{
		cityPath:    c.cityPath,
		cfg:         c.cfg,
		agent:       c.cfg.Agents[0],
		resolved:    &config.ResolvedProvider{Name: "claude"},
		sessionID:   seat.ID,
		sessionName: seat.Metadata["session_name"],
	}
}

func wantNothingTyped(t *testing.T, c *unnamedDemandCity) {
	t.Helper()
	for _, call := range c.sp.SnapshotCalls() {
		if call.Method == "Nudge" || call.Method == "NudgeNow" {
			t.Fatalf("typed %s into %s: %q", call.Method, call.Name, call.Message)
		}
	}
}

// wantDeferredSlingNotices asserts want queued sling notices for seat, all due
// at due, and the seat reserved until then.
func wantDeferredSlingNotices(t *testing.T, c *unnamedDemandCity, seat beads.Bead, due time.Time, want int) {
	t.Helper()
	state, err := openNudgeQueue(c.cityPath, beads.NudgesStore{}).Queue.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Pending) != want {
		t.Fatalf("queued = %d, want %d: %+v", len(state.Pending), want, state.Pending)
	}
	for _, item := range state.Pending {
		if item.Source != "sling" || !item.TellsOfWork || !item.DeliverAfter.Equal(due) {
			t.Fatalf("queued item = %+v, want a sling work notice due %s", item, due)
		}
	}
	if got := c.seat(seat).Metadata[sessionpkg.MetadataWorkNudgeReservedAt]; got != due.UTC().Format(time.RFC3339) {
		t.Fatalf("reservation = %q, want %s", got, due.UTC().Format(time.RFC3339))
	}
}

// Of a pool, a sling types into a member that was not just sent a work notice.
func TestDoSlingNudgePicksASeatWithNoRecentWorkNotice(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	// A sling types into an idle seat only when it can tell the seat runs claude.
	c.cfg.Agents[0].StartCommand, c.cfg.Agents[0].Provider = "", "claude"
	c.cfg.Providers = builtinProviderAliasesForTest("claude")
	if err := sessionFrontDoor(c.store).RecordWorkNudge(seats[0].ID, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, seat := range seats {
		c.sp.WaitForIdleErrors[seat.Metadata["session_name"]] = nil
	}

	var stdout, stderr bytes.Buffer
	doSlingNudge(&c.cfg.Agents[0], "test-city", c.cityPath, c.cfg, c.sp, c.store, "work-1", &stdout, &stderr)

	var typed []string
	for _, call := range c.sp.SnapshotCalls() {
		if call.Method == "Nudge" || call.Method == "NudgeNow" {
			typed = append(typed, call.Name)
		}
	}
	if want := []string{seats[1].Metadata["session_name"]}; !slices.Equal(typed, want) {
		t.Fatalf("typed into %v, want %v; stdout %q stderr %q", typed, want, stdout.String(), stderr.String())
	}
}

// A task whose first sender reserved the seat and died is announced again, by
// the controller, once the reservation has lapsed.
func TestWorkNoticeLostAfterReservingIsAnnouncedByTheController(t *testing.T) {
	clearGCEnv(t)
	c := newUnnamedDemandCity(t, 1, 0, 5)
	seat := c.addSeat(1, nil)
	c.settle(seat)
	limit := newWorkNoticeLimit(c.cityPath, c.cfg, 0, io.Discard)
	wantReserve(t, limit, sessionFrontDoor(c.store), workNoticeRequest{sessionID: seat.ID}, time.Now(), "")

	c.tick()
	c.wantNudges(0)

	c.elapse(idleClaimNudgeBackoff+time.Second, seat)
	c.tick()
	c.tick()
	c.wantNudges(1)
}

// The warm-bind reminder asks the limit too.
func TestWarmBindSlotTypesNothingWhenTheGateHolds(t *testing.T) {
	c, seats := newWorkNoticeCity(t)
	name := seats[0].Metadata["session_name"]
	held := func() (func(), bool) { return func() {}, false }

	if nudgeWarmBindSlot(context.Background(), c.sp, name, "work-1", "claim it", held) {
		t.Fatal("nudgeWarmBindSlot delivered through a holding gate")
	}
	wantNothingTyped(t, c)
}
