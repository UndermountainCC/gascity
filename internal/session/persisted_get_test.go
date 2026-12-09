package session

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/hybrid"
)

// runtimeProbeCalls counts the fake's probe calls (the ones a remote backend
// pays a pod list plus an exec for) recorded from index from on.
func runtimeProbeCalls(f *runtime.Fake, from int) map[string]int {
	counts := map[string]int{}
	for _, call := range f.SnapshotCalls()[from:] {
		switch call.Method {
		case "IsRunning", "IsAttached", "IsAttachedWithError", "GetLastActivity", "ProcessAlive", "Pending":
			counts[call.Method]++
		}
	}
	return counts
}

// TestGetPersistedIsGetWithoutRuntimeOverlay pins GetPersisted as Get minus the
// live overlay: it makes no runtime probe, and EnrichInfo of its answer is
// Get's answer. It also pins Get itself at one probe set: transport detection
// for a bead without transport metadata used to probe IsRunning and ignore the
// answer, once in the bead load and again in the overlay.
func TestGetPersistedIsGetWithoutRuntimeOverlay(t *testing.T) {
	fake := runtime.NewFake()
	if err := fake.Start(context.Background(), "s-running", runtime.Config{}); err != nil {
		t.Fatalf("start fake session: %v", err)
	}
	fake.SetAttached("s-running", true)
	fake.SetActivity("s-running", time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC))
	store := beads.NewMemStore()
	m := newTestManager(t, store, fake)

	for _, tc := range []struct {
		name      string
		status    string
		meta      map[string]string
		getProbes map[string]int
	}{
		{
			name: "running active", meta: map[string]string{"session_name": "s-running", "state": "active", "provider": "claude"},
			getProbes: map[string]int{"IsRunning": 1, "IsAttached": 1, "GetLastActivity": 1},
		},
		{
			name: "stale active", meta: map[string]string{"session_name": "s-gone", "state": "active", "provider": "claude"},
			getProbes: map[string]int{"IsRunning": 1},
		},
		{
			name: "asleep", meta: map[string]string{"session_name": "s-running", "state": "asleep", "provider": "claude"},
			getProbes: map[string]int{},
		},
		{
			name: "suspended", meta: map[string]string{"session_name": "s-running", "state": "suspended", "provider": "claude"},
			getProbes: map[string]int{},
		},
		{
			name: "closed", status: "closed", meta: map[string]string{"session_name": "s-running", "state": "active", "provider": "claude"},
			getProbes: map[string]int{},
		},
		{
			name: "tmux transport metadata", meta: map[string]string{"session_name": "s-running", "state": "active", "provider": "claude", "transport": "tmux"},
			getProbes: map[string]int{"IsRunning": 1, "IsAttached": 1, "GetLastActivity": 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created, err := store.Create(beads.Bead{Type: BeadType, Labels: []string{LabelSession}, Metadata: tc.meta})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if tc.status == "closed" {
				if err := store.Close(created.ID); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}
			stored, err := store.Get(created.ID)
			if err != nil {
				t.Fatalf("store.Get: %v", err)
			}

			from := len(fake.SnapshotCalls())
			persisted, err := m.GetPersisted(created.ID)
			if err != nil {
				t.Fatalf("GetPersisted: %v", err)
			}
			if got := runtimeProbeCalls(fake, from); len(got) != 0 {
				t.Errorf("GetPersisted probed the runtime: %v", got)
			}
			if want := infoFromPersistedBead(stored); !reflect.DeepEqual(persisted, want) {
				t.Errorf("GetPersisted = %+v, want the persisted projection %+v", persisted, want)
			}

			from = len(fake.SnapshotCalls())
			got, err := m.Get(created.ID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if probes := runtimeProbeCalls(fake, from); !reflect.DeepEqual(probes, tc.getProbes) {
				t.Errorf("Get probes = %v, want one overlay probe set %v", probes, tc.getProbes)
			}
			if enriched := m.EnrichInfo(persisted); !reflect.DeepEqual(enriched, got) {
				t.Errorf("EnrichInfo(GetPersisted) = %+v, want Get = %+v", enriched, got)
			}
		})
	}

	if _, err := m.GetPersisted("missing"); err == nil {
		t.Error("GetPersisted(missing) = nil error, want the load error Get returns")
	}
}

// interactionlessProvider hides every optional capability of the wrapped
// provider, InteractionProvider among them.
type interactionlessProvider struct{ runtime.Provider }

// TestInteractionUnsupportedFollowsRoutedBackend pins that the support check
// answers per serving backend with no runtime call, and that every
// "unsupported" it gives is one PendingByName gives too.
func TestInteractionUnsupportedFollowsRoutedBackend(t *testing.T) {
	local, remote := runtime.NewFake(), runtime.NewFake()
	hyb := hybrid.New(local, interactionlessProvider{remote}, func(name string) bool { return name == "remote-worker" })
	allHidden := hybrid.New(interactionlessProvider{runtime.NewFake()}, interactionlessProvider{runtime.NewFake()}, func(string) bool { return false })

	for _, tc := range []struct {
		name string
		sp   runtime.Provider
		sess string
		want bool
	}{
		{name: "interactive provider", sp: runtime.NewFake(), sess: "worker", want: false},
		{name: "provider without interactions", sp: interactionlessProvider{runtime.NewFake()}, sess: "worker", want: true},
		{name: "hybrid local leg with interactions", sp: hyb, sess: "local-worker", want: false},
		{name: "hybrid remote leg without interactions", sp: hyb, sess: "remote-worker", want: true},
		{name: "hybrid whose legs have none", sp: allHidden, sess: "worker", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t, beads.NewMemStore(), tc.sp)
			localFrom, remoteFrom := len(local.SnapshotCalls()), len(remote.SnapshotCalls())
			if got := m.InteractionUnsupported(tc.sess); got != tc.want {
				t.Fatalf("InteractionUnsupported(%q) = %v, want %v", tc.sess, got, tc.want)
			}
			if got := len(local.SnapshotCalls()) - localFrom + len(remote.SnapshotCalls()) - remoteFrom; got != 0 {
				t.Errorf("InteractionUnsupported made %d runtime calls, want none", got)
			}
			if tc.want {
				if _, supported, err := m.PendingByName(tc.sess); supported || err != nil {
					t.Errorf("PendingByName(%q) = supported %v, err %v; want unsupported like the check", tc.sess, supported, err)
				}
			}
		})
	}
}
