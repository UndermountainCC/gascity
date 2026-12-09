package worker

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/hybrid"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// noInteractionLeg hides every optional capability of the wrapped provider,
// InteractionProvider among them, the way a hybrid's k8s remote leg has no
// structured interactions. Its probes still land on the wrapped fake.
type noInteractionLeg struct{ runtime.Provider }

// probeMethods are the runtime calls that cost a pod list plus an exec on a
// remote (k8s) backend.
var probeMethods = map[string]bool{
	"IsRunning":           true,
	"IsAttached":          true,
	"IsAttachedWithError": true,
	"GetLastActivity":     true,
	"ProcessAlive":        true,
	"Pending":             true,
}

// probeCounts counts the probe calls a fake recorded from index from on.
func probeCounts(f *runtime.Fake, from int) map[string]int {
	counts := map[string]int{}
	for _, call := range f.SnapshotCalls()[from:] {
		if probeMethods[call.Method] {
			counts[call.Method]++
		}
	}
	return counts
}

// hybridProbeFixture is a bead-backed session handle on a hybrid provider
// whose local leg is a fake with structured interactions and whose remote
// leg is a fake without them. The session runs on the remote leg when remote.
type hybridProbeFixture struct {
	handle   *SessionHandle
	manager  *sessionpkg.Manager
	store    *beads.MemStore
	local    *runtime.Fake
	remote   *runtime.Fake
	serving  *runtime.Fake
	id, name string
}

func newHybridProbeFixture(t *testing.T, remote bool, processNames []string) *hybridProbeFixture {
	t.Helper()
	ctx := context.Background()
	store := beads.NewMemStore()
	local := runtime.NewFake()
	remoteFake := runtime.NewFake()
	remoteNames := map[string]bool{}
	sp := hybrid.New(local, noInteractionLeg{remoteFake}, func(name string) bool { return remoteNames[name] })
	manager := sessionpkg.NewManagerWithOptions(beadstest.Sessions(store), sp, sessionpkg.WithCityPath(t.TempDir()))
	handle, err := NewSessionHandle(SessionHandleConfig{
		Manager: manager,
		Session: SessionSpec{
			Profile:  ProfileCodexTmuxCLI,
			Template: "probe",
			Title:    "Probe",
			Command:  "codex",
			WorkDir:  t.TempDir(),
			Provider: "codex",
			Hints:    runtime.Config{ProcessNames: processNames},
		},
	})
	if err != nil {
		t.Fatalf("NewSessionHandle: %v", err)
	}
	if err := handle.Start(ctx, handleActor(t, handle, sessionpkg.ActorAgent)); err != nil {
		t.Fatalf("Start: %v", err)
	}
	info, err := manager.Get(handle.sessionID)
	if err != nil {
		t.Fatalf("manager.Get(%q): %v", handle.sessionID, err)
	}
	fx := &hybridProbeFixture{
		handle: handle, manager: manager, store: store,
		local: local, remote: remoteFake, serving: local,
		id: handle.sessionID, name: info.SessionName,
	}
	if remote {
		// Move the runtime to the remote leg: the route is a pure function of
		// the name, so only the fakes' state has to follow it.
		if err := local.Stop(fx.name); err != nil {
			t.Fatalf("local Stop: %v", err)
		}
		remoteNames[fx.name] = true
		if err := remoteFake.Start(ctx, fx.name, runtime.Config{}); err != nil {
			t.Fatalf("remote Start: %v", err)
		}
		fx.serving = remoteFake
	}
	fx.serving.SetAttached(fx.name, true)
	fx.serving.SetActivity(fx.name, time.Date(2026, time.December, 9, 9, 0, 0, 0, time.UTC))
	return fx
}

// legacyLiveObservation is the observation the handle made before it read the
// persisted Info: the enriched manager.Get, then the runtime probes.
func legacyLiveObservation(fx *hybridProbeFixture, processNames []string) (LiveObservation, error) {
	info, err := fx.manager.Get(fx.id)
	if err != nil {
		return LiveObservation{}, err
	}
	runtimeObs, err := fx.manager.ObserveRuntimeForInfo(info, processNames)
	if err != nil {
		return LiveObservation{}, err
	}
	obs := LiveObservation{
		Running:          runtimeObs.Running,
		Alive:            runtimeObs.Alive,
		Suspended:        info.State == sessionpkg.StateSuspended,
		Attached:         runtimeObs.Attached,
		AttachedErr:      runtimeObs.AttachedErr,
		RuntimeSessionID: info.ID,
		SessionID:        info.ID,
		SessionName:      runtimeObs.SessionName,
	}
	if !runtimeObs.LastActive.IsZero() {
		last := runtimeObs.LastActive
		obs.LastActivity = &last
	}
	return obs, nil
}

// probeScenario puts a fixture's session into one persisted/runtime state.
type probeScenario struct {
	name  string
	setup func(t *testing.T, fx *hybridProbeFixture)
	// running is whether the serving runtime is up after setup.
	running bool
}

func probeScenarios() []probeScenario {
	setState := func(state string) func(*testing.T, *hybridProbeFixture) {
		return func(t *testing.T, fx *hybridProbeFixture) {
			t.Helper()
			if err := fx.store.SetMetadata(fx.id, "state", state); err != nil {
				t.Fatalf("SetMetadata(state=%s): %v", state, err)
			}
		}
	}
	stopRuntime := func(t *testing.T, fx *hybridProbeFixture) {
		t.Helper()
		if err := fx.serving.Stop(fx.name); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	}
	return []probeScenario{
		{name: "active running attached", setup: func(*testing.T, *hybridProbeFixture) {}, running: true},
		{name: "stale active runtime gone", setup: stopRuntime},
		{name: "suspended", setup: func(t *testing.T, fx *hybridProbeFixture) {
			stopRuntime(t, fx)
			setState(string(sessionpkg.StateSuspended))(t, fx)
		}},
		{name: "asleep", setup: func(t *testing.T, fx *hybridProbeFixture) {
			stopRuntime(t, fx)
			setState(string(sessionpkg.StateAsleep))(t, fx)
		}},
		{name: "suspended bead with live runtime", setup: setState(string(sessionpkg.StateSuspended)), running: true},
		{name: "closed", setup: func(t *testing.T, fx *hybridProbeFixture) {
			stopRuntime(t, fx)
			if err := fx.store.Close(fx.id); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}},
	}
}

// TestSessionHandleLiveObservationProbesOnce pins that one live observation
// runs one probe set on the backend serving the session, local or remote, and
// reports exactly what the enriched-Get observation reported. The enriched Get
// ran IsRunning, IsAttached and GetLastActivity once more before the runtime
// probes, each a pod list plus an exec on k8s.
func TestSessionHandleLiveObservationProbesOnce(t *testing.T) {
	for _, leg := range []struct {
		name   string
		remote bool
	}{{"local", false}, {"remote", true}} {
		for _, processNames := range [][]string{nil, {"codex"}} {
			for _, sc := range probeScenarios() {
				name := leg.name + "/" + sc.name
				if len(processNames) > 0 {
					name += "/process names"
				}
				t.Run(name, func(t *testing.T) {
					fx := newHybridProbeFixture(t, leg.remote, processNames)
					sc.setup(t, fx)

					want, wantErr := legacyLiveObservation(fx, processNames)
					localFrom, remoteFrom := len(fx.local.SnapshotCalls()), len(fx.remote.SnapshotCalls())
					got, err := fx.handle.LiveObservation(context.Background())
					if (err != nil) != (wantErr != nil) {
						t.Fatalf("LiveObservation error = %v, want %v", err, wantErr)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("LiveObservation = %#v, want the enriched-Get observation %#v", got, want)
					}

					served, other := probeCounts(fx.serving, remoteFrom), probeCounts(fx.local, localFrom)
					if !leg.remote {
						served, other = probeCounts(fx.local, localFrom), probeCounts(fx.remote, remoteFrom)
					}
					if len(other) != 0 {
						t.Errorf("the backend not serving the session was probed: %v", other)
					}
					wantProbes := map[string]int{"IsRunning": 1}
					if len(processNames) > 0 {
						wantProbes["ProcessAlive"] = 1
					}
					if sc.running {
						wantProbes["GetLastActivity"] = 1
						if leg.remote {
							wantProbes["IsAttached"] = 1 // the hidden leg has no error-bearing probe
						} else {
							wantProbes["IsAttachedWithError"] = 1
						}
					}
					if !reflect.DeepEqual(served, wantProbes) {
						t.Errorf("probes on the serving backend = %v, want one probe set %v", served, wantProbes)
					}
				})
			}
		}
	}
}

// TestSessionHandlePendingStatusSkipsProbesWhenBackendHasNoInteractions pins
// that a session served by a backend without structured interactions (a
// hybrid's k8s leg) answers "unsupported" without probing the runtime: the
// enriched Get it used to make first cost IsRunning, IsAttached and
// GetLastActivity for an answer that was always "unsupported".
func TestSessionHandlePendingStatusSkipsProbesWhenBackendHasNoInteractions(t *testing.T) {
	for _, sc := range probeScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			fx := newHybridProbeFixture(t, true, nil)
			sc.setup(t, fx)
			if _, supported, err := fx.manager.PendingByName(fx.name); err != nil || supported {
				t.Fatalf("PendingByName(%q) = supported %v, err %v; want unsupported", fx.name, supported, err)
			}

			localFrom, remoteFrom := len(fx.local.SnapshotCalls()), len(fx.remote.SnapshotCalls())
			pending, supported, err := fx.handle.PendingStatus(context.Background())
			if pending != nil || supported || err != nil {
				t.Fatalf("PendingStatus = (%#v, %v, %v), want (nil, false, nil)", pending, supported, err)
			}
			if got := probeCounts(fx.remote, remoteFrom); len(got) != 0 {
				t.Errorf("remote probes = %v, want none", got)
			}
			if got := probeCounts(fx.local, localFrom); len(got) != 0 {
				t.Errorf("local probes = %v, want none", got)
			}
		})
	}
}

// TestSessionHandlePendingStatusOnInteractiveBackendIsUnchanged pins the
// supported path: a local session still pays the enriched Get (which catches
// a stale active bead) before the provider's Pending, and dormant sessions
// still answer without probing.
func TestSessionHandlePendingStatusOnInteractiveBackendIsUnchanged(t *testing.T) {
	request := &runtime.PendingInteraction{RequestID: "req-1", Kind: "approval", Prompt: "Allow?"}
	for _, tc := range []struct {
		scenario      string
		wantPending   bool
		wantSupported bool
		wantProbes    map[string]int
	}{
		{
			scenario: "active running attached", wantPending: true, wantSupported: true,
			wantProbes: map[string]int{"IsRunning": 1, "IsAttached": 1, "GetLastActivity": 1, "Pending": 1},
		},
		{scenario: "stale active runtime gone", wantProbes: map[string]int{"IsRunning": 1}},
		{scenario: "suspended", wantProbes: map[string]int{}},
		{scenario: "asleep", wantProbes: map[string]int{}},
		{scenario: "suspended bead with live runtime", wantProbes: map[string]int{}},
		{scenario: "closed", wantProbes: map[string]int{}},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			var sc probeScenario
			for _, s := range probeScenarios() {
				if s.name == tc.scenario {
					sc = s
				}
			}
			fx := newHybridProbeFixture(t, false, nil)
			fx.local.SetPendingInteraction(fx.name, request)
			sc.setup(t, fx)

			from := len(fx.local.SnapshotCalls())
			pending, supported, err := fx.handle.PendingStatus(context.Background())
			if err != nil {
				t.Fatalf("PendingStatus: %v", err)
			}
			if (pending != nil) != tc.wantPending || supported != tc.wantSupported {
				t.Fatalf("PendingStatus = (%#v, %v), want pending %v supported %v", pending, supported, tc.wantPending, tc.wantSupported)
			}
			if tc.wantPending && pending.RequestID != request.RequestID {
				t.Fatalf("PendingStatus request = %q, want %q", pending.RequestID, request.RequestID)
			}
			if got := probeCounts(fx.local, from); !reflect.DeepEqual(got, tc.wantProbes) {
				t.Errorf("local probes = %v, want %v", got, tc.wantProbes)
			}
		})
	}
}
