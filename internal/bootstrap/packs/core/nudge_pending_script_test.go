//go:build unix

package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/orders"
)

const (
	cascadePendingFile = "cascade-nudge-on-blocker-close-pending.json"
	routePendingFile   = "nudge-on-route-pending.json"
)

// workNudge arranges one announcement, of bead ga-dep, for one work-nudge
// order. quiet is what the order reads on a later run when nothing new has
// happened to the bead.
type workNudge struct {
	script, stateFile, pendingFile, key string
	arrange                             func(f *orderFake, target string)
	quiet                               func(f *orderFake)
}

var workNudges = map[string]workNudge{
	"cascade": {
		cascadeNudgeScriptPath, cascadeStateFile, cascadePendingFile, "ga-blk|ga-dep",
		func(f *orderFake, target string) {
			f.answer("up", `[{"id":"ga-dep","status":"open","assignee":"","metadata":{"gc.routed_to":"`+target+`"}}]`)
			f.answer("events", closeEvents("ga-blk"))
		},
		func(f *orderFake) { f.answer("events", "") },
	},
	"cascade to an assignee": {
		cascadeNudgeScriptPath, cascadeStateFile, cascadePendingFile, "ga-blk|ga-dep",
		func(f *orderFake, target string) {
			f.answer("up", `[{"id":"ga-dep","status":"open","assignee":"`+target+`"}]`)
			f.answer("events", closeEvents("ga-blk"))
		},
		func(f *orderFake) { f.answer("events", "") },
	},
	"route": {
		nudgeOnRouteScriptPath, routeStateFile, routePendingFile, "",
		func(f *orderFake, target string) { f.answer("events", routeEvent(1, "ga-dep", target)) },
		func(f *orderFake) { f.answer("events", "") },
	},
}

func (w workNudge) pairKey(target string) string {
	if w.key != "" {
		return w.key
	}
	return "ga-dep|" + target
}

func forEachWorkNudge(t *testing.T, test func(t *testing.T, f *orderFake, w workNudge)) {
	t.Helper()
	for name, w := range workNudges {
		t.Run(name, func(t *testing.T) { test(t, newOrderFake(t), w) })
	}
}

// session is one row of `gc session list --json`. A zero activeAgo or
// nudgedAgo omits that time, as gc does for a time it does not know.
func session(name, template string, activeAgo, nudgedAgo time.Duration) string {
	row := map[string]string{"name": name, "template": template, "last_active": ""}
	if activeAgo != 0 {
		row["last_active"] = time.Now().Add(-activeAgo).UTC().Format(time.RFC3339)
	}
	if nudgedAgo != 0 {
		row["last_nudge_delivered_at"] = time.Now().Add(-nudgedAgo).UTC().Format(time.RFC3339)
	}
	data, err := json.Marshal(row)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func sessions(rows ...string) string { return `{"sessions":[` + strings.Join(rows, ",") + `]}` }

func beadShow(status string) string { return `[{"id":"ga-dep","status":"` + status + `"}]` }

func (f *orderFake) wantPending(name, key string, want bool) {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.stateDir, name))
	if os.IsNotExist(err) && !want {
		return
	}
	if err != nil {
		f.t.Fatalf("read pending: %v", err)
	}
	var pending map[string]any
	if err := json.Unmarshal(data, &pending); err != nil {
		f.t.Fatalf("%s is not a JSON object: %v\n%q", name, err, data)
	}
	if _, got := pending[key]; got != want {
		f.t.Fatalf("%s holds %q = %v, want %v: %s", name, key, got, want, data)
	}
}

// A hold or a defer_until that ends emits no event for the bead. The pair
// waits and is sent by a later run.
func TestWorkNudgesSendWhenAPauseEndsWithNoNewEvent(t *testing.T) {
	for name, paused := range pausedReadyAnswers("ga-dep") {
		t.Run(name, func(t *testing.T) {
			forEachWorkNudge(t, func(_ *testing.T, f *orderFake, w workNudge) {
				w.arrange(f, "worker-1")
				f.answer("ready", paused)
				f.answer("show-ga-dep", beadShow("open"))
				f.run(w.script)
				f.wantNudges(0)
				f.wantPending(w.pendingFile, w.pairKey("worker-1"), true)

				w.quiet(f)
				f.run(w.script)
				f.wantNudges(0)

				f.answer("ready", readyList("ga-dep"))
				f.run(w.script)
				f.wantNudges(1)
				f.wantRecorded(w.stateFile, w.pairKey("worker-1"), true)
				f.wantPending(w.pendingFile, w.pairKey("worker-1"), false)
				f.run(w.script)
				f.wantNudges(1)
			})
		})
	}
}

// Nothing is sent to a session that is busy, was just nudged, or whose
// activity gc does not know. The pair waits until the session is idle.
func TestWorkNudgesWaitForTheTargetToBeIdle(t *testing.T) {
	notIdle := map[string][2]time.Duration{
		"busy":             {time.Second, time.Hour},
		"just nudged":      {time.Hour, time.Minute},
		"local fallback":   {time.Nanosecond, 0},
		"unknown activity": {0, time.Hour},
	}
	for name, ago := range notIdle {
		for shape, names := range map[string]struct{ target, session, template string }{
			"single session": {"worker-1", "worker-1", "worker-1"},
			"named session":  {"worker-1", "worker-1", "gascity/other"},
			"pool":           {"gascity/pool", "pool-1", "gascity/pool"},
		} {
			t.Run(name+" "+shape, func(t *testing.T) {
				forEachWorkNudge(t, func(_ *testing.T, f *orderFake, w workNudge) {
					w.arrange(f, names.target)
					f.answer("ready", readyList("ga-dep"))
					f.answer("sessions", sessions(session(names.session, names.template, ago[0], ago[1])))
					f.run(w.script)
					f.wantNudges(0)
					f.notRecorded(w.stateFile, w.pairKey(names.target))
					f.wantPending(w.pendingFile, w.pairKey(names.target), true)

					w.quiet(f)
					f.answer("sessions", sessions(session(names.session, names.template, time.Hour, time.Hour)))
					f.run(w.script)
					f.wantNudges(1)
					f.wantRecorded(w.stateFile, w.pairKey(names.target), true)
				})
			})
		}
	}
}

func TestWorkNudgesTreatAnUnreadableLastActiveAsUnknown(t *testing.T) {
	forEachWorkNudge(t, func(_ *testing.T, f *orderFake, w workNudge) {
		w.arrange(f, "worker-1")
		f.answer("ready", readyList("ga-dep"))
		f.answer("sessions", `{"sessions":[{"name":"worker-1","template":"worker-1","last_active":"a while ago"}]}`)
		f.run(w.script)
		f.wantNudges(0)
		f.wantPending(w.pendingFile, w.pairKey("worker-1"), true)
	})
}

// A failed session list proves nobody idle: nothing is sent, the pair waits,
// and the run says so.
func TestWorkNudgesKeepPairsWhenTheSessionListFails(t *testing.T) {
	forEachWorkNudge(t, func(t *testing.T, f *orderFake, w workNudge) {
		w.arrange(f, "worker-1")
		f.answer("ready", readyList("ga-dep"))
		f.answer("sessions.fail", "")
		outcome := emptyOutcomeFile(t)
		f.run(w.script, orders.ExecOutcomeFileEnv+"="+outcome)
		f.wantNudges(0)
		f.wantPending(w.pendingFile, w.pairKey("worker-1"), true)
		if _, declared := readOutcome(t, outcome); !declared {
			t.Fatal("a failed session list must be declared, not reported as a clean run")
		}

		if err := os.Remove(filepath.Join(f.dir, "sessions.fail")); err != nil {
			t.Fatalf("restore sessions: %v", err)
		}
		w.quiet(f)
		f.run(w.script)
		f.wantNudges(1)
	})
}

// A waiting pair is dropped once its bead is closed or claimed.
func TestWorkNudgesDropFinishedBeads(t *testing.T) {
	for _, status := range []string{"closed", "in_progress"} {
		t.Run(status, func(t *testing.T) {
			forEachWorkNudge(t, func(_ *testing.T, f *orderFake, w workNudge) {
				w.arrange(f, "worker-1")
				f.answer("ready", `[]`)
				f.answer("show-ga-dep", beadShow(status))
				f.run(w.script)
				f.wantPending(w.pendingFile, w.pairKey("worker-1"), false)
				f.notRecorded(w.stateFile, w.pairKey("worker-1"))

				w.quiet(f)
				f.answer("ready", readyList("ga-dep"))
				f.run(w.script)
				f.wantNudges(0)
			})
		})
	}
}

// A claimed bead's heartbeats carry gc.routed_to. They neither join the
// waiting list nor cost a bead read.
func TestNudgeOnRouteIgnoresClaimedBeadEvents(t *testing.T) {
	f := newOrderFake(t)
	f.answer("events", `{"seq":1,"type":"bead.updated","payload":{"bead":{"id":"ga-dep","status":"in_progress","metadata":{"gc.routed_to":"worker-1"}}}}`+"\n")
	f.run(nudgeOnRouteScriptPath)
	f.wantNudges(0)
	f.wantPending(routePendingFile, "ga-dep|worker-1", false)
	if got := f.calls("gc bd show "); len(got) != 0 {
		t.Fatalf("bead reads = %v, want none", got)
	}
}

// A bead routed elsewhere while its pair waited no longer wakes the old target.
func TestNudgeOnRouteDropsASupersededRoute(t *testing.T) {
	f := newOrderFake(t)
	f.answer("events", routeEvent(1, "ga-dep", "worker-1"))
	f.answer("ready", `[]`)
	f.run(nudgeOnRouteScriptPath)
	f.answer("events", "")
	f.answer("ready", `[{"id":"ga-dep","metadata":{"gc.routed_to":"worker-2"}}]`)
	f.run(nudgeOnRouteScriptPath)
	f.wantNudges(0)
	f.wantPending(routePendingFile, "ga-dep|worker-1", false)
}

func pendingEntry(bead string, age time.Duration) string {
	return fmt.Sprintf(`{"bead":%q,"kind":"route","target":"worker-1","message":"m","since":%d,"checked":0,"warned":false}`, bead, time.Now().Add(-age).Unix())
}

// The waiting list is bounded by age and by size, and says what it gave up.
func TestWorkNudgesBoundTheWaitingList(t *testing.T) {
	t.Run("retention", func(t *testing.T) {
		f := newOrderFake(t)
		f.seed(routePendingFile, `{"ga-old|worker-1":`+pendingEntry("ga-old", 25*time.Hour)+`,"ga-new|worker-1":`+pendingEntry("ga-new", time.Hour)+`}`)
		outcome := emptyOutcomeFile(t)
		out := f.run(nudgeOnRouteScriptPath, orders.ExecOutcomeFileEnv+"="+outcome)
		f.wantPending(routePendingFile, "ga-old|worker-1", false)
		f.wantPending(routePendingFile, "ga-new|worker-1", true)
		if _, declared := readOutcome(t, outcome); !declared || !strings.Contains(out, "ga-old|worker-1") {
			t.Fatalf("a dropped pair must be logged and declared (declared=%v):\n%s", declared, out)
		}
	})
	t.Run("size", func(t *testing.T) {
		f := newOrderFake(t)
		f.seed(routePendingFile, `{"ga-a|worker-1":`+pendingEntry("ga-a", 3*time.Hour)+`,"ga-b|worker-1":`+pendingEntry("ga-b", 2*time.Hour)+`,"ga-c|worker-1":`+pendingEntry("ga-c", time.Hour)+`}`)
		outcome := emptyOutcomeFile(t)
		out := f.run(nudgeOnRouteScriptPath, "GC_WORK_NUDGE_PENDING_MAX=2", orders.ExecOutcomeFileEnv+"="+outcome)
		f.wantPending(routePendingFile, "ga-a|worker-1", false)
		f.wantPending(routePendingFile, "ga-b|worker-1", true)
		f.wantPending(routePendingFile, "ga-c|worker-1", true)
		if _, declared := readOutcome(t, outcome); !declared || !strings.Contains(out, "ga-a|worker-1") {
			t.Fatalf("a dropped pair must be logged and declared (declared=%v):\n%s", declared, out)
		}
	})
	t.Run("bead reads per run", func(t *testing.T) {
		f := newOrderFake(t)
		f.seed(routePendingFile, `{"ga-a|worker-1":`+pendingEntry("ga-a", 3*time.Hour)+`,"ga-b|worker-1":`+pendingEntry("ga-b", 2*time.Hour)+`,"ga-c|worker-1":`+pendingEntry("ga-c", time.Hour)+`}`)
		for run := 0; run < 3; run++ {
			f.run(nudgeOnRouteScriptPath, "GC_WORK_NUDGE_STATUS_CHECKS=1")
		}
		got := f.calls("gc bd show ")
		if len(got) != 3 || strings.TrimSpace(strings.Join(got, ",")) != "gc bd show ga-a --json,gc bd show ga-b --json,gc bd show ga-c --json" {
			t.Fatalf("bead reads = %v, want one per run, each pair in turn", got)
		}
	})
	t.Run("damaged waiting list", func(t *testing.T) {
		f := newOrderFake(t)
		f.seed(routePendingFile, "\n")
		f.answer("events", routeEvent(1, "ga-dep", "worker-1"))
		f.answer("ready", `[]`)
		f.run(nudgeOnRouteScriptPath)
		f.wantPending(routePendingFile, "ga-dep|worker-1", true)
	})
}

// A suspended rig is left cold: its waiting pairs cost no bead read.
func TestWorkNudgesLeaveASuspendedRigsPairsWaiting(t *testing.T) {
	f := newOrderFake(t)
	f.answer("rigs", `{"rigs":[{"name":"cold","prefix":"ga","suspended":true}]}`)
	f.seed(routePendingFile, `{"ga-a|worker-1":`+pendingEntry("ga-a", time.Hour)+`}`)
	f.answer("ready", readyList("ga-a"))
	f.run(nudgeOnRouteScriptPath)
	f.wantNudges(0)
	f.wantPending(routePendingFile, "ga-a|worker-1", true)
	if got := f.calls("gc bd show "); len(got) != 0 {
		t.Fatalf("bead reads = %v, want none", got)
	}
}

// A pause that ends releases many pairs at once. Each run wakes a member at
// most once; the rest wait for a later run.
func TestWorkNudgesWakeAMemberOncePerRun(t *testing.T) {
	two := `[{"id":"ga-a","status":"open","assignee":"worker-1"},{"id":"ga-b","status":"open","assignee":"worker-1"}]`
	for name, row := range map[string]string{
		"no session row": sessions(),
		"idle session":   sessions(session("worker-1", "worker-1", time.Hour, time.Hour)),
	} {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			f.answer("up", two)
			f.answer("events", closeEvents("ga-blk"))
			f.answer("ready", readyList("ga-a", "ga-b"))
			f.answer("sessions", row)
			f.run(cascadeNudgeScriptPath)
			f.wantNudges(1)
			f.answer("events", "")
			f.run(cascadeNudgeScriptPath)
			f.wantNudges(2)
		})
	}
}

// A hold.until that is not a UTC timestamp holds the bead, and is reported
// once.
func TestWorkNudgesHoldOnAnUnreadableHoldUntil(t *testing.T) {
	for name, value := range map[string]string{
		"word":       `"tomorrow"`,
		"date only":  `"2026-01-01"`,
		"offset":     `"2026-01-01T00:00:00-03:00"`,
		"no zone":    `"2026-01-01T00:00:00"`,
		"month 13":   `"2026-13-01T00:00:00Z"`,
		"not string": `5`,
	} {
		t.Run(name, func(t *testing.T) {
			forEachWorkNudge(t, func(t *testing.T, f *orderFake, w workNudge) {
				w.arrange(f, "worker-1")
				f.answer("ready", `[{"id":"ga-dep","metadata":{"hold.until":`+value+`}}]`)
				f.answer("show-ga-dep", beadShow("open"))
				declared := 0
				logged := ""
				for run := 0; run < 3; run++ {
					outcome := emptyOutcomeFile(t)
					logged += f.run(w.script, orders.ExecOutcomeFileEnv+"="+outcome)
					if _, ok := readOutcome(t, outcome); ok {
						declared++
					}
					w.quiet(f)
				}
				f.wantNudges(0)
				f.wantPending(w.pendingFile, w.pairKey("worker-1"), true)
				if n := strings.Count(logged, "not a UTC timestamp"); n != 1 || declared != 1 {
					t.Fatalf("reported %d times, declared %d times, want once each:\n%s", n, declared, logged)
				}

				f.answer("ready", `[{"id":"ga-dep","metadata":{"hold.until":"2026-01-01T00:00:00.5+00:00"}}]`)
				f.run(w.script)
				f.wantNudges(1)
			})
		})
	}
}

// killOnSecondSend makes the fake kill the script during its second delivery.
func (f *orderFake) killOnSecondSend() { f.answer("kill-second-send", "") }

// A run the order timeout kills between two sends does not repeat the first.
func TestOrdersDoNotRepeatSendsAfterAKill(t *testing.T) {
	for name, tc := range map[string]struct {
		script, call  string
		first, second string
		arrange       func(*orderFake)
	}{
		"cascade": {
			cascadeNudgeScriptPath, "gc session nudge ", "worker-a ", "worker-b ",
			func(f *orderFake) {
				f.answer("up", `[{"id":"ga-a","status":"open","assignee":"worker-a"},{"id":"ga-b","status":"open","assignee":"worker-b"}]`)
				f.answer("events", closeEvents("ga-blk"))
				f.answer("ready", readyList("ga-a", "ga-b"))
			},
		},
		"route": {
			nudgeOnRouteScriptPath, "gc session nudge ", "worker-a ", "worker-b ",
			func(f *orderFake) {
				f.answer("events", routeEvent(1, "ga-a", "worker-a")+routeEvent(2, "ga-b", "worker-b"))
				f.answer("ready", readyList("ga-a", "ga-b"))
			},
		},
		"notify": {
			notifyHumanGateScriptPath, "gc mail send ", "human -s Human gate awaiting you: ga-gate1", "human -s Human gate awaiting you: ga-gate2",
			func(f *orderFake) {
				var events string
				for _, id := range []string{"ga-gate1", "ga-gate2"} {
					events += `{"seq":1,"type":"bead.created","payload":{"bead":{"id":"` + id + `","issue_type":"gate"}}}` + "\n"
					f.answer("show-"+id, `[{"id":"`+id+`","status":"open","issue_type":"gate","await_type":"human"}]`)
				}
				f.answer("events", events)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOrderFake(t)
			tc.arrange(f)
			f.killOnSecondSend()
			if out, err := f.tryRun(tc.script); err == nil {
				t.Fatalf("the run was not killed:\n%s", out)
			}
			f.run(tc.script)
			if got := f.calls(tc.call + tc.first); len(got) != 1 {
				t.Fatalf("first send ran %d times, want 1: %v", len(got), f.calls(tc.call))
			}
			if got := f.calls(tc.call + tc.second); len(got) != 2 {
				t.Fatalf("interrupted send ran %d times, want the kill and one retry: %v", len(got), f.calls(tc.call))
			}
		})
	}
}

// queuedNotice is gc's answer for a work nudge it queued as notice n1, given up
// expiresIn from now.
func queuedNotice(expiresIn time.Duration) string {
	return `{"work_notice":{"id":"n1","added":true,"expires_at":"` +
		time.Now().Add(expiresIn).UTC().Format(time.RFC3339) + `"}}`
}

func noticeStatus(state, reason string) string {
	return `{"notices":[{"id":"n1","state":"` + state + `","reason":"` + reason + `"}]}`
}

// A queued notice gc knows nothing about is waited for until it would have
// expired. Then the pair is sent again, and the third such loss gives it up.
func TestWorkNudgesBoundANoticeWithNoOutcome(t *testing.T) {
	forEachWorkNudge(t, func(_ *testing.T, f *orderFake, w workNudge) {
		w.arrange(f, "worker-1")
		f.answer("ready", readyList("ga-dep"))
		f.answer("notice", queuedNotice(time.Hour))
		f.run(w.script)
		w.quiet(f)
		f.run(w.script)
		f.wantNudges(1)

		f = newOrderFake(t)
		w.arrange(f, "worker-1")
		f.answer("ready", readyList("ga-dep"))
		f.answer("notice", queuedNotice(-time.Second))
		f.run(w.script)
		w.quiet(f)
		f.run(w.script)
		f.run(w.script)
		f.wantNudges(3)
		f.wantPending(w.pendingFile, w.pairKey("worker-1"), true)
		f.run(w.script)
		f.wantNudges(3)
		f.wantRecorded(w.stateFile, w.pairKey("worker-1"), true)
		f.wantPending(w.pendingFile, w.pairKey("worker-1"), false)
	})
}

// Only the notice's own outcome proves its pair was announced.
func TestWorkNudgesSettleAPairByItsNotice(t *testing.T) {
	for name, tc := range map[string]struct {
		status       string
		sent, resent bool
	}{
		"delivered":         {noticeStatus("delivered", ""), true, false},
		"already announced": {noticeStatus("failed", "work-already-announced"), true, false},
		"still queued":      {noticeStatus("queued", ""), false, true},
		"announced before":  {noticeStatus("failed", "work-announced-before-notice"), false, true},
		"not claimable":     {noticeStatus("failed", "work-not-claimable"), false, true},
		"failed":            {noticeStatus("failed", "boom"), false, true},
		"expired":           {noticeStatus("expired", "expired"), false, true},
		"superseded":        {noticeStatus("superseded", ""), false, true},
	} {
		t.Run(name, func(t *testing.T) {
			forEachWorkNudge(t, func(_ *testing.T, f *orderFake, w workNudge) {
				w.arrange(f, "worker-1")
				f.answer("ready", readyList("ga-dep"))
				f.answer("notice", queuedNotice(time.Hour))
				f.run(w.script)
				f.answer("notice-status", tc.status)
				w.quiet(f)
				f.run(w.script)
				want := 1
				if tc.resent {
					want = 2
				}
				f.wantNudges(want)
				f.wantRecorded(w.stateFile, w.pairKey("worker-1"), tc.sent)
				f.wantPending(w.pendingFile, w.pairKey("worker-1"), !tc.sent)
			})
		})
	}
}

// A ready read that fails proves no bead claimable, and loses no pair: the run
// sends nothing and declares itself skipped, and the first good run sends once,
// whether the event that named the pair is still in the order's lookback or has
// left it.
func TestWorkNudgesKeepThePairThroughAFailedReadyRead(t *testing.T) {
	for failure, breakRead := range map[string]func(*orderFake){
		"exit 1":     func(f *orderFake) { f.answer("ready.fail", "") },
		"not a list": func(f *orderFake) { f.answer("ready", `{"error":"unavailable"}`) },
	} {
		for event, age := range map[string]func(*orderFake, workNudge){
			"event in the lookback": func(*orderFake, workNudge) {},
			"event gone":            func(f *orderFake, w workNudge) { w.quiet(f) },
		} {
			t.Run(failure+", "+event, func(t *testing.T) {
				forEachWorkNudge(t, func(t *testing.T, f *orderFake, w workNudge) {
					key := w.pairKey("worker-1")
					w.arrange(f, "worker-1")
					breakRead(f)
					outcome := emptyOutcomeFile(t)
					f.run(w.script, orders.ExecOutcomeFileEnv+"="+outcome)
					f.wantNudges(0)
					f.notRecorded(w.stateFile, key)
					if got, declared := readOutcome(t, outcome); !declared || got.Outcome != orders.ExecOutcomeSkipped {
						t.Fatalf("outcome = %+v (declared %v), want skipped", got, declared)
					}

					age(f, w)
					f.run(w.script)
					f.wantNudges(0)

					if err := os.RemoveAll(filepath.Join(f.dir, "ready.fail")); err != nil {
						t.Fatalf("restore ready: %v", err)
					}
					f.answer("ready", readyList("ga-dep"))
					f.run(w.script)
					f.wantNudges(1)
					f.wantRecorded(w.stateFile, key, true)
					f.wantPending(w.pendingFile, key, false)
					f.run(w.script)
					f.wantNudges(1)
				})
			})
		}
	}
}

// Queuing the pairs of a failed read adds to the waiting list: a pair already
// waiting keeps its place.
func TestNudgeOnRouteFailedReadKeepsPairsAlreadyWaiting(t *testing.T) {
	f := newOrderFake(t)
	f.answer("events", routeEvent(1, "ga-old", "worker-1"))
	f.answer("ready", readyList())
	f.run(nudgeOnRouteScriptPath)
	f.wantPending(routePendingFile, "ga-old|worker-1", true)

	f.answer("events", routeEvent(2, "ga-dep", "worker-1"))
	f.answer("ready.fail", "")
	f.run(nudgeOnRouteScriptPath)
	f.wantNudges(0)
	f.wantPending(routePendingFile, "ga-old|worker-1", true)
	f.wantPending(routePendingFile, "ga-dep|worker-1", true)
}

// A first run on damaged state records the routings it sees without nudging, so
// a failed read there queues nothing that would be nudged later.
func TestNudgeOnRouteFailedReadQueuesNothingWhileSeeding(t *testing.T) {
	f := newOrderFake(t)
	f.seed(routeStateFile, "\n")
	f.answer("events", routeEvent(1, "ga-dep", "worker-1"))
	f.answer("ready.fail", "")
	outcome := emptyOutcomeFile(t)
	f.run(nudgeOnRouteScriptPath, orders.ExecOutcomeFileEnv+"="+outcome)
	f.wantNudges(0)
	f.wantPending(routePendingFile, "ga-dep|worker-1", false)
	if got, declared := readOutcome(t, outcome); !declared || got.Outcome != orders.ExecOutcomeSkipped {
		t.Fatalf("outcome = %+v (declared %v), want skipped", got, declared)
	}

	if err := os.RemoveAll(filepath.Join(f.dir, "ready.fail")); err != nil {
		t.Fatalf("restore ready: %v", err)
	}
	f.answer("ready", readyList("ga-dep"))
	f.run(nudgeOnRouteScriptPath)
	f.wantNudges(0)
	f.wantRecorded(routeStateFile, "ga-dep|worker-1", true)
}
