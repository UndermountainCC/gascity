//go:build unix

package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	retryWorkNudgesScriptPath = "assets/scripts/retry-work-nudges.sh"
	poolPair                  = "ga-dep|gascity/pool"
	workNudgeLock             = "work-nudge.lock"
)

// retry runs retry-work-nudges as it would once every waiting pair is due.
func (f *orderFake) retry(extraEnv ...string) string {
	f.t.Helper()
	for _, name := range []string{routePendingFile, cascadePendingFile} {
		path := filepath.Join(f.stateDir, name)
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		var pending map[string]map[string]any
		if err == nil {
			err = json.Unmarshal(data, &pending)
		}
		if err != nil {
			f.t.Fatalf("read %s: %v", name, err)
		}
		for _, pair := range pending {
			pair["due"] = 0
		}
		if data, err = json.Marshal(pending); err == nil {
			err = os.WriteFile(path, data, 0o644)
		}
		if err != nil {
			f.t.Fatalf("write %s: %v", name, err)
		}
	}
	return f.run(retryWorkNudgesScriptPath, extraEnv...)
}

// pendingDue is the next check of the waiting pair key.
func (f *orderFake) pendingDue(name, key string) time.Time {
	f.t.Helper()
	pair, ok := f.state(name)[key].(map[string]any)
	if !ok {
		f.t.Fatalf("%s holds no pair %q: %v", name, key, f.state(name))
	}
	due, ok := pair["due"].(float64)
	if !ok {
		f.t.Fatalf("pair %q has no next check: %v", key, pair)
	}
	return time.Unix(int64(due), 0)
}

// wantDelivered fails unless the members gc delivered a nudge to, in any
// order within one run, are exactly want.
func (f *orderFake) wantDelivered(want ...string) {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "delivered"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatalf("read delivered: %v", err)
	}
	got := strings.Fields(string(data))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		f.t.Fatalf("delivered to %v, want %v; gc calls:\n%s", got, want, strings.Join(gcLog(f.t, f.logPath), "\n"))
	}
}

func (f *orderFake) lastNudge() string {
	f.t.Helper()
	calls := f.calls("gc session nudge ")
	if len(calls) == 0 {
		f.t.Fatal("no nudge was sent")
	}
	return calls[len(calls)-1]
}

// seat is one row of the pool gascity/pool, idle for an hour, whose last nudge
// was delivered nudged ago.
func seat(name, id string, nudged time.Duration) string {
	return strings.TrimSuffix(session(name, "gascity/pool", time.Hour, nudged), "}") + `,"id":"` + id + `"}`
}

// poolReady is gc ready listing the beads as free and routed to the pool.
func poolReady(extra string, ids ...string) string {
	rows := make([]string, len(ids))
	for i, id := range ids {
		rows[i] = `{"id":"` + id + `","status":"open",` + extra + `"metadata":{"gc.routed_to":"gascity/pool"}}`
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// announceToPool has nudge-on-route see ga-dep routed to the pool, once. No
// later run sees an event for it.
func announceToPool(f *orderFake, seats ...string) {
	f.t.Helper()
	f.answer("events", routeEvent(1, "ga-dep", "gascity/pool"))
	f.answer("ready", poolReady("", "ga-dep"))
	f.answer("sessions", sessions(seats...))
	f.run(nudgeOnRouteScriptPath)
	f.answer("events", "")
}

// A seat told of work while it holds another bead cannot take it. It is told
// again once that bead is closed, and not before a cooldown from its last
// notice.
func TestRetryWorkNudgesTellsASeatAgainAfterItClosesTheBeadItHeld(t *testing.T) {
	f := newOrderFake(t)
	f.answer("claim-pool-1", "ga-u")
	f.answer("show-ga-u", `[{"id":"ga-u","status":"in_progress"}]`)
	announceToPool(f, seat("pool-1", "ses-1", time.Hour))
	f.wantDelivered("pool-1")
	f.wantRecorded(routeStateFile, poolPair, true)
	f.wantPending(routePendingFile, poolPair, true)

	for run := 0; run < 3; run++ {
		f.retry()
	}
	f.wantDelivered("pool-1")
	if got := f.lastNudge(); !strings.Contains(got, "--unless-claim ga-u ") {
		t.Fatalf("while the seat holds the bead gc decides: %q", got)
	}

	f.answer("show-ga-u", `[{"id":"ga-u","status":"closed"}]`)
	f.answer("sessions", sessions(seat("pool-1", "ses-1", time.Minute)))
	f.retry()
	f.wantDelivered("pool-1")

	f.answer("sessions", sessions(seat("pool-1", "ses-1", 4*time.Minute)))
	f.retry()
	f.wantDelivered("pool-1", "pool-1")
	if got := f.lastNudge(); strings.Contains(got, "--unless-claim") {
		t.Fatalf("a released seat is sent the notice unconditionally: %q", got)
	}

	// It was free of the bead when told this time.
	f.retry()
	f.wantDelivered("pool-1", "pool-1")
}

// A seat that was told, claimed other work and closed it is told again, though
// no event and no reminder says so.
func TestRetryWorkNudgesTellsASeatAgainAfterItWorkedSomethingElse(t *testing.T) {
	f := newOrderFake(t)
	announceToPool(f, seat("pool-1", "ses-1", time.Hour))
	f.retry()
	f.wantDelivered("pool-1")
	if got := f.lastNudge(); !strings.Contains(got, "--unless-claim  --work") {
		t.Fatalf("a seat that had claimed nothing is repeated only once it claims: %q", got)
	}

	f.answer("claim-pool-1", "ga-u")
	f.answer("show-ga-u", `[{"id":"ga-u","status":"closed"}]`)
	f.retry()
	f.wantDelivered("pool-1", "pool-1")
	f.retry()
	f.wantDelivered("pool-1", "pool-1")
}

// A restarted or recycled seat keeps its name and knows nothing.
func TestRetryWorkNudgesTellsARecycledSeat(t *testing.T) {
	f := newOrderFake(t)
	announceToPool(f, seat("pool-1", "ses-1", time.Hour))
	f.answer("sessions", sessions(seat("pool-1", "ses-2", time.Hour)))
	f.retry()
	f.wantDelivered("pool-1", "pool-1")
	if got := f.lastNudge(); strings.Contains(got, "--unless-claim") {
		t.Fatalf("a new session was told nothing: %q", got)
	}
}

// A hold put on the bead and lifted again is announced anew.
func TestRetryWorkNudgesAnnouncesAReleasedBeadAgain(t *testing.T) {
	f := newOrderFake(t)
	announceToPool(f, seat("pool-1", "ses-1", time.Hour))
	f.answer("ready", poolReady(`"labels":["hold:external"],`, "ga-dep"))
	f.retry()
	f.wantDelivered("pool-1")
	f.wantPending(routePendingFile, poolPair, true)

	f.answer("ready", poolReady("", "ga-dep"))
	before := len(gcLog(t, f.logPath))
	f.run(retryWorkNudgesScriptPath)
	if got := gcLog(t, f.logPath); len(got) != before {
		t.Fatalf("a held pair is not looked at before it is due:\n%s", strings.Join(got[before:], "\n"))
	}

	f.retry()
	f.wantDelivered("pool-1", "pool-1")
}

// A member other nudges keep cooling is waited for. It delays neither the
// other members nor another pair.
func TestRetryWorkNudgesAMemberThatNeverCoolsBlocksNothing(t *testing.T) {
	f := newOrderFake(t)
	f.answer("events", routeEvent(1, "ga-dep", "gascity/pool")+routeEvent(2, "ga-other", "worker-1"))
	f.answer("ready", `[{"id":"ga-dep","metadata":{"gc.routed_to":"gascity/pool"}},{"id":"ga-other","metadata":{"gc.routed_to":"worker-1"}}]`)
	rows := func() string {
		return sessions(
			seat("pool-mailed", "ses-1", time.Minute),
			seat("pool-2", "ses-2", time.Hour),
			seat("pool-3", "ses-3", time.Hour),
			session("worker-1", "worker-1", time.Hour, time.Hour),
		)
	}
	f.answer("sessions", rows())
	f.run(nudgeOnRouteScriptPath)
	f.answer("events", "")
	f.wantDelivered("pool-2", "pool-3", "worker-1")

	for run := 0; run < 3; run++ {
		f.answer("sessions", rows())
		f.retry()
	}
	f.wantDelivered("pool-2", "pool-3", "worker-1")
	f.notRecorded(routeStateFile, poolPair)
	if wait := time.Until(f.pendingDue(routePendingFile, poolPair)); wait < 90*time.Second || wait > 2*time.Minute+time.Second {
		t.Fatalf("next check in %v, want when the cooling member cools, about 2m", wait)
	}
}

// A member gc holds for the pool's limit is left to tell later.
func TestRetryWorkNudgesTellsAHeldMemberLater(t *testing.T) {
	f := newOrderFake(t)
	f.answer("hold-pool-2", "pool")
	announceToPool(f, seat("pool-1", "ses-1", time.Hour), seat("pool-2", "ses-2", time.Hour))
	f.wantDelivered("pool-1")
	f.notRecorded(routeStateFile, poolPair)

	if err := os.Remove(filepath.Join(f.dir, "hold-pool-2")); err != nil {
		t.Fatalf("release pool-2: %v", err)
	}
	f.retry()
	f.wantDelivered("pool-1", "pool-2")
	f.wantRecorded(routeStateFile, poolPair, true)
}

// A gc that does not know the pool flags rejects the notice: the pair waits for
// one that does.
func TestRetryWorkNudgesKeepThePairOnAnOlderGC(t *testing.T) {
	f := newOrderFake(t)
	f.answer("old-gc", "")
	announceToPool(f, seat("pool-1", "ses-1", time.Hour))
	f.retry()
	f.wantDelivered()
	f.notRecorded(routeStateFile, poolPair)
	f.wantPending(routePendingFile, poolPair, true)

	if err := os.Remove(filepath.Join(f.dir, "old-gc")); err != nil {
		t.Fatalf("upgrade gc: %v", err)
	}
	f.retry()
	f.wantDelivered("pool-1")
}

// Each work-nudge order's waiting pair is sent once the cooldown it waits on
// is over, with no further event, and is not looked at before then.
func TestRetryWorkNudgesSendsAWaitingPairWithNoFurtherEvent(t *testing.T) {
	forEachWorkNudge(t, func(t *testing.T, f *orderFake, w workNudge) {
		key := w.pairKey("worker-1")
		w.arrange(f, "worker-1")
		f.answer("ready", readyList("ga-dep"))
		f.answer("sessions", sessions(session("worker-1", "worker-1", time.Hour, time.Minute)))
		f.run(w.script)
		w.quiet(f)
		f.wantNudges(0)
		if wait := time.Until(f.pendingDue(w.pendingFile, key)); wait < 90*time.Second || wait > 2*time.Minute+time.Second {
			t.Fatalf("next check in %v, want the end of the cooldown, about 2m", wait)
		}

		f.answer("sessions", sessions(session("worker-1", "worker-1", time.Hour, time.Hour)))
		before := len(gcLog(t, f.logPath))
		f.run(retryWorkNudgesScriptPath)
		if got := gcLog(t, f.logPath); len(got) != before {
			t.Fatalf("a pair not yet due costs no gc call:\n%s", strings.Join(got[before:], "\n"))
		}

		f.retry()
		f.wantDelivered("worker-1")
		f.wantRecorded(w.stateFile, key, true)
		f.retry()
		f.wantDelivered("worker-1")
	})
}

// With nothing waiting, a run makes no gc call and writes nothing.
func TestRetryWorkNudgesDoesNothingWithNothingWaiting(t *testing.T) {
	later := fmt.Sprintf(`{"ga-a|worker-1":{"bead":"ga-a","kind":"route","target":"worker-1","message":"m","since":%d,"due":%d}}`,
		time.Now().Unix(), time.Now().Add(time.Hour).Unix())
	for name, seeded := range map[string]map[string]string{
		"no lists":    {},
		"empty lists": {routePendingFile: "{}", cascadePendingFile: "{}"},
		"nothing due": {routePendingFile: later},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			for file, content := range seeded {
				f.seed(file, content)
			}
			f.run(retryWorkNudgesScriptPath)
			if got := f.calls("gc "); len(got) != 0 {
				t.Fatalf("gc calls = %v, want none", got)
			}
			entries, err := os.ReadDir(f.stateDir)
			if err != nil {
				t.Fatalf("read state dir: %v", err)
			}
			if len(entries) != len(seeded) {
				t.Fatalf("state dir holds %v, want only what was there", entries)
			}
			for file, content := range seeded {
				got, err := os.ReadFile(filepath.Join(f.stateDir, file))
				if err != nil || string(got) != content {
					t.Fatalf("%s = %q (%v), want it untouched", file, got, err)
				}
			}
		})
	}
}

// An event order retests every pair, and does not put off the next check of
// one.
func TestWorkNudgeEventOrdersKeepAnEarlierNextCheck(t *testing.T) {
	f := newOrderFake(t)
	due := time.Now().Add(30 * time.Second).Truncate(time.Second)
	f.seed(routePendingFile, fmt.Sprintf(`{"ga-a|worker-1":{"bead":"ga-a","kind":"route","target":"worker-1","message":"m","since":%d,"due":%d}}`,
		time.Now().Unix(), due.Unix()))
	f.answer("ready", readyList("ga-a"))
	f.answer("sessions", sessions(session("worker-1", "worker-1", time.Second, time.Hour)))
	f.run(nudgeOnRouteScriptPath)
	f.wantNudges(0)
	if got := f.pendingDue(routePendingFile, "ga-a|worker-1"); !got.Equal(due) {
		t.Fatalf("next check = %v, want %v kept", got, due)
	}
}

// One run sends from the waiting lists at a time. A lock left by a run that is
// gone, or older than any run may last, is broken.
func TestWorkNudgesHoldOneLockOverTheWaitingLists(t *testing.T) {
	now := time.Now().Unix()
	for name, tc := range map[string]struct {
		owner string
		held  bool
	}{
		"owner gone":    {owner: fmt.Sprintf("999999999 %d 1", now)},
		"owner too old": {owner: fmt.Sprintf("%d %d 1", os.Getpid(), now-3600)},
		"owner at work": {owner: fmt.Sprintf("%d %d 1", os.Getpid(), now), held: true},
	} {
		lockedFake := func(t *testing.T) (*orderFake, string) {
			t.Helper()
			f := newOrderFake(t)
			f.seed(routePendingFile, `{"ga-a|worker-1":`+pendingEntry("ga-a", time.Minute)+`}`)
			f.answer("ready", readyList("ga-a"))
			lock := filepath.Join(f.stateDir, workNudgeLock)
			if err := os.Mkdir(lock, 0o755); err != nil {
				t.Fatalf("mkdir lock: %v", err)
			}
			f.seed(filepath.Join(workNudgeLock, "owner"), tc.owner+"\n")
			return f, lock
		}
		t.Run(name+", retry", func(t *testing.T) {
			f, lock := lockedFake(t)
			f.run(retryWorkNudgesScriptPath)
			_, err := os.Stat(lock)
			if !tc.held {
				f.wantDelivered("worker-1")
				if !os.IsNotExist(err) {
					t.Fatalf("lock left behind: %v", err)
				}
				return
			}
			f.wantDelivered()
			if err != nil {
				t.Fatalf("another run's lock was removed: %v", err)
			}
		})
		t.Run(name+", event order", func(t *testing.T) {
			f, _ := lockedFake(t)
			out := f.run(nudgeOnRouteScriptPath, "GC_WORK_NUDGE_LOCK_WAIT=1")
			f.wantDelivered("worker-1")
			if waited := strings.Contains(out, "going on without it"); waited != tc.held {
				t.Fatalf("went on without the lock = %v, want %v:\n%s", waited, tc.held, out)
			}
		})
	}
}
