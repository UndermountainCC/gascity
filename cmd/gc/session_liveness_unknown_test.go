package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/hybrid"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// apiOutageProvider is a remote runtime whose control plane is unreachable
// while down is set: like the k8s provider during an API outage, IsRunning
// answers false and the error-bearing observation answers an error wrapping
// runtime.ErrRuntimeUnavailable, whatever the session's real state.
type apiOutageProvider struct {
	*runtime.Fake
	down bool
}

func (p *apiOutageProvider) IsRunning(name string) bool {
	if p.down {
		return false
	}
	return p.Fake.IsRunning(name)
}

func (p *apiOutageProvider) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	if p.down {
		return runtime.Liveness{}, fmt.Errorf("observing k8s session %q: listing pods: %w: dial tcp: connection refused", name, runtime.ErrRuntimeUnavailable)
	}
	return runtime.ObserveLiveness(p.Fake, name, processNames), nil
}

// newOutageHybrid returns a hybrid provider routing every name to a remote
// backend that is in an API outage, and that remote backend.
func newOutageHybrid(t *testing.T, startRemote ...string) (*hybrid.Provider, *apiOutageProvider) {
	t.Helper()
	remote := &apiOutageProvider{Fake: runtime.NewFake()}
	for _, name := range startRemote {
		if err := remote.Start(t.Context(), name, runtime.Config{}); err != nil {
			t.Fatalf("Start(%s): %v", name, err)
		}
	}
	remote.down = true
	return hybrid.New(runtime.NewFake(), remote, func(string) bool { return true }), remote
}

func createRemoteSessionBead(t *testing.T, store beads.Store, name string) beads.Bead {
	t.Helper()
	clearLivenessDeferrals(t, name)
	b, err := store.Create(beads.Bead{
		Title:  name,
		Type:   sessionBeadType,
		Status: "open",
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name": name,
			"template":     "worker",
			"state":        "active",
		},
	})
	if err != nil {
		t.Fatalf("create session bead: %v", err)
	}
	return b
}

// clearLivenessDeferrals starts and ends the test with no logged deferral
// for name, so a repeated in-process run logs (and asserts) afresh.
func clearLivenessDeferrals(t *testing.T, name string) {
	t.Helper()
	livenessDeferrals.clear(name)
	t.Cleanup(func() { livenessDeferrals.clear(name) })
}

func assertBeadStatus(t *testing.T, store beads.Store, id, want string) {
	t.Helper()
	got, err := store.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	if got.Status != want {
		t.Fatalf("bead %s status = %q, want %q", id, got.Status, want)
	}
}

// TestCloseSeatIfRuntimeStopped_RemoteAPIOutageDefersClose is the rev 12 B2r
// outage: a running remote session whose liveness cannot be observed must not
// have its bead closed ("reconfigured"), and must not be stopped. One log
// line covers the whole outage.
func TestCloseSeatIfRuntimeStopped_RemoteAPIOutageDefersClose(t *testing.T) {
	testCity := t.TempDir()
	store := beads.NewMemStore()
	sp, remote := newOutageHybrid(t, "rh-wisp-outage")
	b := createRemoteSessionBead(t, store, "rh-wisp-outage")
	now := time.Date(2026, 12, 9, 9, 6, 23, 0, time.UTC)

	var stderr bytes.Buffer
	for pass := 0; pass < 3; pass++ {
		if closeSeatIfRuntimeStopped(store, testSeatWork(testCity, nil, store, nil), sp, sessionInfoFromBead(b), closeWhy{reason: "reconfigured", gate: closeGated}, now, &stderr) {
			t.Fatalf("pass %d: closed the bead of a remote session whose liveness is unknown; stderr=%q", pass, stderr.String())
		}
	}
	assertBeadStatus(t, store, b.ID, "open")
	if calls := remote.CountCalls("Stop", "rh-wisp-outage"); calls != 0 {
		t.Fatalf("Stop calls = %d, want 0", calls)
	}
	if got := strings.Count(stderr.String(), "liveness unknown"); got != 1 {
		t.Fatalf("deferral log lines = %d, want 1 across passes; stderr=%q", got, stderr.String())
	}

	// The API answers again and the session is still running: still kept.
	remote.down = false
	if closeSeatIfRuntimeStopped(store, testSeatWork(testCity, nil, store, nil), sp, sessionInfoFromBead(b), closeWhy{reason: "reconfigured", gate: closeGated}, now, &stderr) {
		t.Fatal("closed the bead of a running remote session after the API recovered")
	}
	assertBeadStatus(t, store, b.ID, "open")
}

// TestCloseSeatIfRuntimeStopped_RemoteConfirmedStoppedCloses keeps the real
// "stopped" path: when the remote API answers and the session is gone, the
// bead closes as before.
func TestCloseSeatIfRuntimeStopped_RemoteConfirmedStoppedCloses(t *testing.T) {
	testCity := t.TempDir()
	store := beads.NewMemStore()
	sp, remote := newOutageHybrid(t) // never started: really stopped
	remote.down = false
	b := createRemoteSessionBead(t, store, "rh-wisp-gone")

	var stderr bytes.Buffer
	if !closeSeatIfRuntimeStopped(store, testSeatWork(testCity, nil, store, nil), sp, sessionInfoFromBead(b), closeWhy{reason: "reconfigured", gate: closeGated}, time.Now(), &stderr) {
		t.Fatalf("did not close the bead of a confirmed-stopped remote session; stderr=%q", stderr.String())
	}
	assertBeadStatus(t, store, b.ID, "closed")
}

// TestStopRuntimeBeforeSessionBeadMutation_RemoteAPIOutageDefers: the
// stop-then-mutate guard (duplicate or removed named sessions) must not
// report "stopped" for a runtime it cannot observe, in either form.
func TestStopRuntimeBeforeSessionBeadMutation_RemoteAPIOutageDefers(t *testing.T) {
	testCity := t.TempDir()
	store := beads.NewMemStore()
	sp, remote := newOutageHybrid(t, "rh-wisp-dup")
	b := createRemoteSessionBead(t, store, "rh-wisp-dup")

	var rawErr, infoErr bytes.Buffer
	if stopRuntimeBeforeSessionBeadMutation(testCity, store, sp, nil, b, "duplicate named session", &rawErr) {
		t.Fatalf("raw form allowed the bead mutation during an API outage; stderr=%q", rawErr.String())
	}
	if stopRuntimeBeforeSessionBeadMutationInfo(testCity, store, sp, nil, sessiontest.SeedBead(t, b), "removed named session", &infoErr) {
		t.Fatalf("Info form allowed the bead mutation during an API outage; stderr=%q", infoErr.String())
	}
	if calls := remote.CountCalls("Stop", "rh-wisp-dup"); calls != 0 {
		t.Fatalf("Stop calls = %d, want 0", calls)
	}
	if !strings.Contains(rawErr.String(), "liveness unknown") || !strings.Contains(infoErr.String(), "liveness unknown") {
		t.Fatalf("missing deferral log: raw=%q info=%q", rawErr.String(), infoErr.String())
	}

	// Confirmed stopped: the mutation may proceed, with nothing to stop.
	gone := createRemoteSessionBead(t, store, "rh-wisp-dup-gone")
	remote.down = false
	if !stopRuntimeBeforeSessionBeadMutation(testCity, store, sp, nil, gone, "duplicate named session", &rawErr) {
		t.Fatalf("refused the mutation for a confirmed-stopped runtime; stderr=%q", rawErr.String())
	}
}

// TestReapStaleSessionBeads_RemoteAPIOutageKeepsCreatingBead: a stale
// creating bead whose remote runtime cannot be observed is not reaped.
func TestReapStaleSessionBeads_RemoteAPIOutageKeepsCreatingBead(t *testing.T) {
	testCity := t.TempDir()
	store := beads.NewMemStore()
	sp, remote := newOutageHybrid(t, "rh-wisp-creating")
	clearLivenessDeferrals(t, "rh-wisp-creating")
	created, err := store.Create(beads.Bead{
		Title:  "worker",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name": "rh-wisp-creating",
			"state":        "creating",
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	now := created.CreatedAt.Add(time.Hour)

	var stderr bytes.Buffer
	if got := reapStaleSessionBeads(testCity, store, testSeatWork(testCity, nil, store, nil), sp, nil, nil, &clock.Fake{Time: now}, &stderr); got != 0 {
		t.Fatalf("reapStaleSessionBeads() = %d during an API outage, want 0; stderr=%q", got, stderr.String())
	}
	assertBeadStatus(t, store, created.ID, "open")
	if !strings.Contains(stderr.String(), "liveness unknown") {
		t.Fatalf("missing deferral log: %q", stderr.String())
	}

	// After the outage, a runtime that really is gone is reaped as before.
	remote.down = false
	if err := remote.Stop("rh-wisp-creating"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := reapStaleSessionBeads(testCity, store, testSeatWork(testCity, nil, store, nil), sp, nil, nil, &clock.Fake{Time: now}, &stderr); got != 1 {
		t.Fatalf("reapStaleSessionBeads() = %d after recovery with the runtime gone, want 1; stderr=%q", got, stderr.String())
	}
}
