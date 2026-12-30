//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/readywork"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// What proves that a work notice arrived, and what a queued notice does when
// its bead is paused before delivery. Both run on the joint harness: real gc
// commands, queue and pack scripts, with delivery driven by the test.

// fixtureBead stores b under its own ID, once: the bead a fixture `ready`
// answer lists, so that delivery finds it too.
func (j *jointNudgeCity) fixtureBead(b beads.Bead) {
	j.t.Helper()
	store, err := beads.OpenFileStore(fsys.OSFS{}, filepath.Join(j.cityPath, ".gc", "beads.json"))
	if err != nil {
		j.t.Fatal(err)
	}
	if _, err := store.Get(b.ID); err == nil {
		return
	}
	store.HonorExplicitIDs = true
	if b.Title == "" {
		b.Title = b.ID
	}
	if _, err := store.Create(b); err != nil {
		j.t.Fatal(err)
	}
}

// otherDelivery delivers something that is not a work notice to seat, as a
// mail notification does.
func (j *jointNudgeCity) otherDelivery(seat beads.Bead) {
	j.t.Helper()
	before := j.typed(seat)
	var stdout, stderr bytes.Buffer
	args := []string{"--city", j.cityPath, "session", "nudge", "--delivery", "immediate", seat.Metadata["session_name"], "you have mail"}
	clearBuiltinImportWarningCache()
	if code := run(args, &stdout, &stderr); code != 0 {
		j.t.Fatalf("gc %q = %d\n%s", args, code, stderr.String())
	}
	if j.typed(seat) != before+1 || j.marker(seat) == "" {
		j.t.Fatalf("the message was not delivered and stamped: %s", stdout.String())
	}
}

// noticeSecond rewrites the second the pending file of a says its notices were
// queued in to the second of the seat's stamp under key.
func (j *jointNudgeCity) noticeSecond(a jointAnnouncement, seat beads.Bead, key string) {
	j.t.Helper()
	stamp, err := time.Parse(time.RFC3339, j.seat(seat).Metadata[key])
	if err != nil {
		j.t.Fatalf("seat stamp %s: %v", key, err)
	}
	paths, err := filepath.Glob(filepath.Join(j.cityPath, ".gc", "runtime", "packs", "*", a.pending))
	if err != nil || len(paths) != 1 {
		j.t.Fatalf("pending files %q: %v", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		j.t.Fatal(err)
	}
	var pending map[string]map[string]any
	if err := json.Unmarshal(data, &pending); err != nil {
		j.t.Fatal(err)
	}
	notices, _ := pending[a.pair]["notices"].(map[string]any)
	if len(notices) != 1 {
		j.t.Fatalf("pair %s holds %d notices, want 1: %s", a.pair, len(notices), data)
	}
	for _, raw := range notices {
		raw.(map[string]any)["at"] = float64(stamp.Unix())
	}
	if data, err = json.Marshal(pending); err != nil {
		j.t.Fatal(err)
	}
	if err := os.WriteFile(paths[0], data, 0o644); err != nil {
		j.t.Fatal(err)
	}
}

const pastCooldown = 3*time.Minute + 5*time.Second

// Another delivery after the notice was queued is not the notice: one that then
// fails or expires is announced again, once. This holds when the other delivery
// falls in the second the notice was queued in.
func TestJointNudge_OtherDeliveryDoesNotProveTheNotice(t *testing.T) {
	deaths := map[string]func(*jointNudgeCity, beads.Bead){"expired": expireQueued, "failed for good": failQueued}
	for death, die := range deaths {
		for _, when := range []string{"later", "same second"} {
			for _, name := range []string{"route", "cascade assigned"} {
				t.Run(death+", message "+when+", "+name, func(t *testing.T) {
					j := newQueuedJointNudgeCity(t)
					seat := j.seatWithActivity(time.Hour)
					a := jointAnnouncements(t)[name]
					j.fire(seat, a.announce(j, seat))
					j.wantQueued(1)
					if when == "later" {
						j.elapse(2*time.Second, seat)
						j.otherDelivery(seat)
					} else {
						j.otherDelivery(seat)
						j.noticeSecond(a, seat, sessionpkg.MetadataLastNudgeDeliveredAt)
					}
					j.fire(seat, a.otherBead(t)) // the notice is still queued
					j.wantScriptNudges(1, seat)
					j.wantPending(a.pending, a.pair, true)

					die(j, seat)
					j.elapse(pastCooldown, seat)
					j.fire(seat, a.otherBead(t))
					j.wantScriptNudges(2, seat)
					j.wantQueued(1)
					j.deliverQueued(seat)
					if n := j.typed(seat); n != 2 {
						t.Fatalf("typed %d times, want the message and the second notice", n)
					}
					j.elapse(pastCooldown, seat)
					j.fire(seat, a.otherBead(t))
					j.wantScriptNudges(2, seat)
					j.wantPending(a.pending, a.pair, false)
				})
			}
		}
	}
}

// The controller's work nudge announces a queued pair when it comes after the
// notice was queued, and not when it came before, whether or not the two share
// a second.
func TestJointNudge_ControllerNudgeInTheNoticesSecond(t *testing.T) {
	for _, order := range []string{"before the notice", "after the notice"} {
		t.Run(order, func(t *testing.T) {
			j := newQueuedJointNudgeCity(t)
			seat := j.seatWithActivity(time.Hour)
			j.settle(seat)
			a := jointAnnouncements(t)["route"]
			if order == "before the notice" {
				stale := j.sessionList()
				j.tick()
				// The order's times are whole seconds: in the same one, it takes
				// the controller's delivery for its own notice's.
				j.elapse(2*time.Second, seat)
				j.fireListed(stale, a.announce(j, seat))
			} else {
				j.fire(seat, a.announce(j, seat))
				// The queued notice holds the seat for the backoff.
				j.elapse(pastCooldown, seat)
				restore := j.hideQueue()
				j.tick()
				restore()
			}
			j.wantQueued(1)
			j.noticeSecond(a, seat, sessionpkg.MetadataLastWorkNudgeDeliveredAt)
			j.deliverQueued(seat)
			if n := j.typed(seat); n != 1 {
				t.Fatalf("typed %d times, want the queued notice withdrawn", n)
			}
			j.wantQueued(0)

			j.elapse(pastCooldown, seat)
			j.fire(seat, a.otherBead(t))
			if order == "after the notice" {
				j.wantScriptNudges(1, seat)
				j.wantPending(a.pending, a.pair, false)
				return
			}
			j.wantScriptNudges(2, seat)
			j.wantQueued(1)
			j.deliverQueued(seat)
			j.elapse(pastCooldown, seat)
			j.fire(seat, a.otherBead(t))
			j.wantScriptNudges(2, seat)
			j.wantPending(a.pending, a.pair, false)
			if n := j.typed(seat); n != 2 {
				t.Fatalf("typed %d times, want the pair announced once more", n)
			}
		})
	}
}

// A notice delivered normally after another delivery is not sent again.
func TestJointNudge_DeliveredNoticeAfterAnotherDeliveryIsNotRepeated(t *testing.T) {
	for _, name := range []string{"route", "cascade assigned"} {
		t.Run(name, func(t *testing.T) {
			j := newQueuedJointNudgeCity(t)
			seat := j.seatWithActivity(time.Hour)
			a := jointAnnouncements(t)[name]
			j.fire(seat, a.announce(j, seat))
			j.wantQueued(1)
			j.otherDelivery(seat)
			j.deliverQueued(seat)
			if n := j.typed(seat); n != 2 {
				t.Fatalf("typed %d times, want the message and the notice", n)
			}
			j.elapse(pastCooldown, seat)
			j.fire(seat, a.otherBead(t))
			j.wantScriptNudges(1, seat)
			j.wantPending(a.pending, a.pair, false)
		})
	}
}

// routedWork is an open bead routed to the worker pool.
func routedWork(title string) beads.Bead {
	return beads.Bead{Title: title, Type: "task", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}}
}

// readyNow answers the scripts' `gc ready` with what the real command prints.
func (j *jointNudgeCity) readyNow() {
	j.t.Helper()
	j.answer("ready", j.realReady())
}

// workPauses is each way work stops being claimable, applied to a stored bead;
// each returns how it becomes claimable again.
func workPauses() map[string]func(*jointNudgeCity, beads.Bead) func() {
	labeled := func(label string) func(*jointNudgeCity, beads.Bead) func() {
		return func(j *jointNudgeCity, b beads.Bead) func() {
			j.update(b.ID, beads.UpdateOpts{Labels: []string{label}})
			return func() { j.update(b.ID, beads.UpdateOpts{RemoveLabels: []string{label}}) }
		}
	}
	status := func(to, assignee string) *beads.UpdateOpts {
		return &beads.UpdateOpts{Status: &to, Assignee: &assignee}
	}
	return map[string]func(*jointNudgeCity, beads.Bead) func(){
		"hold:mayor":     labeled("hold:mayor"),
		"hold:external":  labeled("hold:external"),
		"awaiting-owner": labeled("awaiting-owner"),
		"hold.until future": func(j *jointNudgeCity, b beads.Bead) func() {
			j.update(b.ID, beads.UpdateOpts{Metadata: map[string]string{"hold.until": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}})
			return func() {
				j.update(b.ID, beads.UpdateOpts{Metadata: map[string]string{"hold.until": "2026-01-01T00:00:00Z"}})
			}
		},
		"deferred": func(j *jointNudgeCity, b beads.Bead) func() {
			j.update(b.ID, *status("deferred", ""))
			return func() { j.update(b.ID, *status("open", "")) }
		},
		"blocked": func(j *jointNudgeCity, b beads.Bead) func() {
			blocker := j.create(beads.Bead{Title: "blocker", Type: "task"})
			if err := j.store.DepAdd(b.ID, blocker.ID, "blocks"); err != nil {
				j.t.Fatal(err)
			}
			return func() {
				if err := j.store.Close(blocker.ID); err != nil {
					j.t.Fatal(err)
				}
			}
		},
		"claimed by another seat": func(j *jointNudgeCity, b beads.Bead) func() {
			j.update(b.ID, *status("in_progress", "another-seat"))
			return func() { j.update(b.ID, *status("open", "")) }
		},
		"assigned to another seat": func(j *jointNudgeCity, b beads.Bead) func() {
			j.update(b.ID, *status("open", "another-seat"))
			return func() { j.update(b.ID, *status("open", "")) }
		},
	}
}

// A notice queued for a bead that is paused or claimed before delivery wakes
// nobody. Work that waited behind it is announced by the next firing, and the
// paused bead once when it is claimable again.
func TestJointNudge_WorkPausedWhileItsNoticeIsQueued(t *testing.T) {
	for name, pause := range workPauses() {
		t.Run(name, func(t *testing.T) {
			j := newQueuedJointNudgeCity(t)
			seat := j.seatWithActivity(time.Hour)
			pending := jointRouteOrder + "-pending.json"
			a := j.create(routedWork("A"))
			j.readyNow()
			j.fire(seat, jointBeadEvent(t, events.BeadUpdated, a))
			j.wantScriptNudges(1, seat)
			j.wantQueued(1)

			resume := pause(j, a)
			b := j.create(routedWork("B"))
			j.readyNow()
			j.fire(seat, jointBeadEvent(t, events.BeadUpdated, b))
			j.wantQueued(1) // B waits behind A's notice

			j.deliverQueued(seat)
			if n := j.typed(seat); n != 0 {
				t.Fatalf("typed %d times for work that is %s, want 0", n, name)
			}
			j.wantQueued(0)

			other := jointAnnouncements(t)["route"].otherBead(t)
			j.fire(seat, other)
			j.wantQueued(1)
			j.deliverQueued(seat)
			if n := j.typed(seat); n != 1 {
				t.Fatalf("typed %d times, want B announced", n)
			}
			j.fire(seat, other)
			j.wantPending(pending, b.ID+"|worker", false)

			resume()
			j.readyNow()
			j.elapse(pastCooldown, seat)
			j.fire(seat, jointBeadEvent(t, events.BeadUpdated, a))
			j.wantQueued(1)
			j.deliverQueued(seat)
			if n := j.typed(seat); n != 2 {
				t.Fatalf("typed %d times, want A announced once it resumed", n)
			}
			j.elapse(pastCooldown, seat)
			j.fire(seat, other)
			j.wantQueued(0)
			j.wantPending(pending, a.ID+"|worker", false)
			if n := j.typed(seat); n != 2 {
				t.Fatalf("typed %d times, want no further notice", n)
			}
		})
	}
}

// While a routed bead is assigned to a seat, the rest of the pool is not told
// of it; the pool is told once it is released.
func TestJointNudge_AssignedPoolWorkIsNotAnnouncedToTheOtherSeats(t *testing.T) {
	j := newJointNudgeCity(t, "local", "claude")
	j.live = true
	j.answer("live", "")
	seat := j.seatWithActivity(0) // busy: the pair waits
	pending := jointRouteOrder + "-pending.json"
	a := j.create(routedWork("A"))
	j.readyNow()
	j.fire(seat, jointBeadEvent(t, events.BeadUpdated, a))
	j.wantPending(pending, a.ID+"|worker", true)

	held, released := "another-seat", ""
	j.update(a.ID, beads.UpdateOpts{Assignee: &held})
	j.readyNow()
	j.active(seat, time.Hour)
	j.elapse(5*time.Minute+5*time.Second, seat)
	j.retry()
	if n := j.typed(seat); n != 0 {
		t.Fatalf("typed %d times for work assigned to another seat, want 0", n)
	}

	j.update(a.ID, beads.UpdateOpts{Assignee: &released})
	j.readyNow()
	j.elapse(5*time.Minute+5*time.Second, seat)
	j.retry()
	if n := j.typed(seat); n != 1 {
		t.Fatalf("typed %d times, want the released work announced once", n)
	}
}

// Work that arrives seconds after the seat asked and got nothing, while it
// still reads as active, reaches it once: no notice then, exactly one when it
// is idle and past the grace, whichever path goes first.
func TestJointNudge_WorkArrivingJustAfterTheSeatAsked(t *testing.T) {
	for _, arrival := range []string{"new bead", "blocker closed"} {
		for _, first := range []string{"controller first", "order first"} {
			t.Run(arrival+", "+first, func(t *testing.T) {
				j := newQueuedJointNudgeCity(t)
				seat := j.seatWithActivity(5 * time.Second)
				j.setCount(0)
				var work, blocker beads.Bead
				if arrival == "blocker closed" {
					blocker = j.create(beads.Bead{Title: "blocker", Type: "task"})
					work = j.create(routedWork("step"))
					if err := j.store.DepAdd(work.ID, blocker.ID, "blocks"); err != nil {
						t.Fatal(err)
					}
				}
				j.readyNow()
				j.tick() // the seat asked and there was nothing

				var ev events.Event
				if arrival == "new bead" {
					work = j.create(routedWork("step"))
					ev = jointBeadEvent(t, events.BeadUpdated, work)
				} else {
					if err := j.store.Close(blocker.ID); err != nil {
						t.Fatal(err)
					}
					rows, err := json.Marshal([]beads.Bead{work})
					if err != nil {
						t.Fatal(err)
					}
					j.answer("up-"+blocker.ID, string(rows))
					ev = jointBeadEvent(t, events.BeadClosed, beads.Bead{ID: blocker.ID, Status: "closed"})
				}
				j.setCount(1)
				j.readyNow()
				j.fire(seat, ev)
				j.tick()
				j.wantQueued(0)
				j.wantScriptNudges(0, seat)
				if n := j.typed(seat); n != 0 {
					t.Fatalf("typed %d times while the seat was active, want 0", n)
				}

				other := beads.Bead{ID: "ga-other", Status: "closed"}
				otherEvent := jointBeadEvent(t, ev.Type, other)
				j.active(seat, time.Hour)
				j.elapse(2*idleClaimNudgeGrace, seat)
				if first == "controller first" {
					j.tick()
					j.fire(seat, otherEvent)
					j.wantQueued(0)
				} else {
					j.fire(seat, otherEvent)
					j.wantQueued(1)
					j.tick()
					j.deliverQueued(seat)
					j.tick()
				}
				if n := j.typed(seat); n != 1 {
					t.Fatalf("typed %d times once idle and past the grace, want 1", n)
				}

				// The seat claims the step, and nothing further arrives.
				claimed, claimant := "in_progress", seat.Metadata["session_name"]
				j.update(work.ID, beads.UpdateOpts{Status: &claimed, Assignee: &claimant})
				j.readyNow()
				j.setCount(0)
				j.answer("show-"+work.ID, `[{"id":"`+work.ID+`","status":"in_progress"}]`)
				j.elapse(pastCooldown, seat)
				j.tick()
				j.fire(seat, otherEvent)
				j.wantQueued(0)
				if n := j.typed(seat); n != 1 {
					t.Fatalf("typed %d times after the seat claimed, want 1", n)
				}
			})
		}
	}
}

// A notice whose bead cannot be read at delivery stays queued, uncharged, for a
// later pass, and gc nudge status says what became of it at each step.
func TestJointNudge_UnreadableBeadKeepsTheNoticeQueued(t *testing.T) {
	j := newQueuedJointNudgeCity(t)
	seat := j.seatWithActivity(time.Hour)
	j.fire(seat, jointAnnouncements(t)["route"].announce(j, seat))
	j.wantQueued(1)
	id := j.queued()[0].ID
	wantStatus := func(now time.Time, want ...string) {
		t.Helper()
		got, err := nudgeNoticeStatuses(j.cityPath, []string{id, "no-such-nudge"}, now)
		if err != nil {
			t.Fatal(err)
		}
		if got[0].State != want[0] || got[1].State != nudgeNoticeUnknown {
			t.Fatalf("notice statuses = %+v, want %s and unknown", got, want[0])
		}
	}
	wantStatus(time.Now(), nudgeNoticeQueued)
	wantStatus(time.Now().Add(nudgequeue.WorkNoticeTTL+time.Minute), nudgeNoticeExpired)

	read := workNoticeReadyRows
	t.Cleanup(func() { workNoticeReadyRows = read })
	workNoticeReadyRows = func(string) ([]readywork.ReadyBead, error) { return nil, errors.New("store down") }
	j.deliverQueued(seat)
	if n := j.typed(seat); n != 0 {
		t.Fatalf("typed %d times for a bead that was not read, want 0", n)
	}
	j.wantQueued(1)
	if item := j.queued()[0]; item.Attempts != 0 || time.Until(item.DeliverAfter) < workNoticeRetryAfter/2 {
		t.Fatalf("held back notice = %+v, want uncharged and delayed", item)
	}

	workNoticeReadyRows = read
	if err := nudgequeue.WithState(j.cityPath, func(state *nudgequeue.State) error {
		state.Pending[0].DeliverAfter = time.Now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	j.deliverQueued(seat)
	if n := j.typed(seat); n != 1 {
		t.Fatalf("typed %d times, want the notice once its bead was read", n)
	}
	wantStatus(time.Now(), nudgeNoticeDelivered)
}

// A work nudge counts for a notice's work when it came after the work was
// waiting; within that second, only when recorded after the notice was queued.
func TestAnnouncedNoticeWork(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	raw := at.Format(time.RFC3339)
	ref := func(since time.Time, seen string) *nudgequeue.WorkRef {
		return &nudgequeue.WorkRef{BeadID: "b", Since: since.Unix(), SeenWorkNudgeAt: seen}
	}
	for name, tc := range map[string]struct {
		ref  *nudgequeue.WorkRef
		want bool
	}{
		"no work named":                {nil, true},
		"after the work waited":        {ref(at.Add(-time.Second), raw), true},
		"before the work waited":       {ref(at.Add(time.Second), ""), false},
		"same second, seen at enqueue": {ref(at, raw), false},
		"same second, recorded since":  {ref(at, ""), true},
	} {
		if got := announcedNoticeWork(tc.ref, raw, at); got != tc.want {
			t.Errorf("%s: announced = %v, want %v", name, got, tc.want)
		}
	}
}

// A hook's output is lost when the process overruns, and the mail claimed with
// a work notice with it: the ready read gets only part of the hook's time.
func TestWorkNoticeReadStaysInsideTheHookDeadline(t *testing.T) {
	release := make(chan struct{})
	previous := workNoticeReadyRows
	workNoticeReadyRows = func(string) ([]readywork.ReadyBead, error) {
		<-release
		return nil, nil
	}
	t.Cleanup(func() {
		close(release)
		workNoticeReadyRows = previous
	})

	// Already too little time left to start a read.
	t.Setenv(hookDeadlineEnv, hookDeadlineEnvValue(time.Now()))
	if _, err := boundedWorkNoticeReadyRows("city"); err == nil {
		t.Fatal("read with no hook time left succeeded")
	}

	// The margin is at most hookDeadlineArchiveMarginMax, so this leaves about
	// a second for the read.
	t.Setenv(hookDeadlineEnv, hookDeadlineEnvValue(time.Now().Add(hookDeadlineArchiveMarginMax+time.Second)))
	start := time.Now()
	if _, err := boundedWorkNoticeReadyRows("city"); err == nil {
		t.Fatal("a read that never answers succeeded")
	}
	if took := time.Since(start); took > workNoticeHookReadMax {
		t.Fatalf("read waited %s", took)
	}
}

// A ready read that outlasts its share of a hook's time holds the notice like a
// read that fails.
func TestJointNudge_TimedOutReadyReadKeepsTheNoticeQueued(t *testing.T) {
	j := newQueuedJointNudgeCity(t)
	seat := j.seatWithActivity(time.Hour)
	_, id := j.queuedWorkNotice(seat)

	release := make(chan struct{})
	previous := workNoticeReadyRows
	workNoticeReadyRows = func(string) ([]readywork.ReadyBead, error) {
		<-release
		return nil, nil
	}
	t.Cleanup(func() {
		close(release)
		workNoticeReadyRows = previous
	})
	// The margin is at most hookDeadlineArchiveMarginMax, so this leaves about
	// a second for the read.
	t.Setenv(hookDeadlineEnv, hookDeadlineEnvValue(time.Now().Add(hookDeadlineArchiveMarginMax+time.Second)))
	j.deliverQueued(seat)

	if n := j.typed(seat); n != 0 {
		t.Fatalf("typed %d times for a read that never answered, want 0", n)
	}
	j.wantQueued(1)
	if item := j.queued()[0]; item.Attempts != 0 || time.Until(item.DeliverAfter) < workNoticeRetryAfter/2 {
		t.Fatalf("held back notice = %+v, want uncharged and delayed", item)
	}
	j.wantNoticeState(id, nudgeNoticeQueued)
}

// readyFrom sets where `gc ready`, and so delivery, gets its rows: "in-process",
// "controller", or "failing controller". It returns the count of ready reads
// the controller was asked for.
func (j *jointNudgeCity) readyFrom(source string) *atomic.Int32 {
	j.t.Helper()
	asked := &atomic.Int32{}
	client, reason := (*api.Client)(nil), "controller-down"
	if source != "in-process" {
		var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusInternalServerError)
		})
		if source == "controller" {
			cfg, err := loadCityConfigForEditFS(fsys.OSFS{}, filepath.Join(j.cityPath, "city.toml"))
			if err != nil {
				j.t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			j.t.Cleanup(cancel)
			cs := newControllerState(ctx, cfg, j.sp, events.NewFake(), charCityName, j.cityPath)
			handler = api.NewSupervisorMux(&singleCityStateResolver{state: cs}, nil, false, "test", "", time.Now()).WithAnyHostAllowed().Handler()
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/work/ready") {
				asked.Add(1)
			}
			handler.ServeHTTP(w, r)
		}))
		j.t.Cleanup(srv.Close)
		client, reason = api.NewCityScopedClient(srv.URL, charCityName), ""
	}
	previous := readyAPIClient
	readyAPIClient = func(string) (*api.Client, string) { return client, reason }
	j.t.Cleanup(func() { readyAPIClient = previous })
	return asked
}

// queuedWorkNotice gets the route order to queue a work notice for seat, and
// returns the notice's bead and id.
func (j *jointNudgeCity) queuedWorkNotice(seat beads.Bead) (beads.Bead, string) {
	j.t.Helper()
	work := j.create(routedWork("A"))
	j.readyNow()
	j.fire(seat, jointBeadEvent(j.t, events.BeadUpdated, work))
	j.wantQueued(1)
	return work, j.queued()[0].ID
}

func (j *jointNudgeCity) wantNoticeState(id, want string) {
	j.t.Helper()
	got, err := nudgeNoticeStatuses(j.cityPath, []string{id}, time.Now())
	if err != nil {
		j.t.Fatal(err)
	}
	if got[0].State != want {
		j.t.Fatalf("notice status = %+v, want %s", got[0], want)
	}
}

// Delivery reads every ready row, however many sort before the notice's bead:
// from the controller, in-process, and in-process when the controller's read
// fails.
func TestJointNudge_NoticeForWorkPast100ReadyRowsIsDelivered(t *testing.T) {
	for _, source := range []string{"in-process", "controller", "failing controller"} {
		t.Run(source, func(t *testing.T) {
			j := newQueuedJointNudgeCity(t)
			seat := j.seatWithActivity(time.Hour)
			first := 0
			for range 120 {
				j.create(beads.Bead{Title: "other ready work", Type: "task", Priority: &first})
			}
			work, id := j.queuedWorkNotice(seat)
			var listed []beads.Bead
			if err := json.Unmarshal([]byte(j.realReady()), &listed); err != nil {
				t.Fatal(err)
			}
			if at := slices.IndexFunc(listed, func(b beads.Bead) bool { return b.ID == work.ID }); at <= 100 {
				t.Fatalf("the notice's bead is row %d of %d in the ready read, want past 100", at, len(listed))
			}
			asked := j.readyFrom(source)
			_, answered := readyThroughController(j.cityPath, readywork.Query{}, io.Discard)
			if answered != (source == "controller") {
				t.Fatalf("controller answered = %v", answered)
			}

			before := asked.Load()
			j.deliverQueued(seat)
			if n := j.typed(seat); n != 1 {
				t.Fatalf("typed %d times, want the notice delivered", n)
			}
			j.wantQueued(0)
			j.wantNoticeState(id, nudgeNoticeDelivered)
			if source != "in-process" && asked.Load() == before {
				t.Fatal("delivery did not ask the controller")
			}
		})
	}
}

// One rig's store cannot be read while the city's store answers. That fails the
// whole ready read: the notice is not withdrawn as if its bead were gone, nobody
// is woken, and it is delivered once the rig reads again.
func TestJointNudge_PartialReadyReadKeepsTheNoticeQueued(t *testing.T) {
	j := newQueuedJointNudgeCity(t)
	seat := j.seatWithActivity(time.Hour)
	_, id := j.queuedWorkNotice(seat)
	j.readyFrom("in-process")

	rig := filepath.Join(j.cityPath, "rigs", "broken")
	if err := os.MkdirAll(rig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureScopedFileStoreLayout(j.cityPath); err != nil {
		t.Fatal(err)
	}
	// `.gc` as a regular file: every path under it is ENOTDIR.
	broken := filepath.Join(rig, ".gc")
	if err := os.WriteFile(broken, []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	toml, err := os.ReadFile(filepath.Join(j.cityPath, "city.toml"))
	if err != nil {
		t.Fatal(err)
	}
	toml = append(toml, "\n[[rigs]]\nname = \"broken\"\npath = "+strconv.Quote(rig)+"\n"...)
	if err := os.WriteFile(filepath.Join(j.cityPath, "city.toml"), toml, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := workNoticeReadyRows(j.cityPath); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("delivery read with an unreadable rig = %v, want its failure", err)
	}

	j.deliverQueued(seat)
	if n := j.typed(seat); n != 0 {
		t.Fatalf("typed %d times on a partial read, want 0", n)
	}
	j.wantQueued(1)
	j.wantNoticeState(id, nudgeNoticeQueued)
	// Holding it back does not extend its life.
	later, err := nudgeNoticeStatuses(j.cityPath, []string{id}, time.Now().Add(nudgequeue.WorkNoticeTTL+time.Minute))
	if err != nil || later[0].State != nudgeNoticeExpired {
		t.Fatalf("held back notice past its TTL = %+v, %v; want expired", later, err)
	}
	if item := j.queued()[0]; item.Attempts != 0 || time.Until(item.DeliverAfter) < workNoticeRetryAfter/2 {
		t.Fatalf("held back notice = %+v, want uncharged and delayed", item)
	}

	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if err := ensurePersistedScopeLocalFileStore(rig); err != nil {
		t.Fatal(err)
	}
	if err := nudgequeue.WithState(j.cityPath, func(state *nudgequeue.State) error {
		state.Pending[0].DeliverAfter = time.Now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	j.deliverQueued(seat)
	if n := j.typed(seat); n != 1 {
		t.Fatalf("typed %d times, want the notice once every rig reads", n)
	}
	j.wantNoticeState(id, nudgeNoticeDelivered)
}
