//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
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
				j.fireListed(stale, a.announce(j, seat))
			} else {
				j.fire(seat, a.announce(j, seat))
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
