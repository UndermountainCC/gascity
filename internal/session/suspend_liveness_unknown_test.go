package session

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// unobservableStopRecorder is a remote runtime during an API outage: IsRunning
// answers false, the error-bearing observation fails, and Stop fails.
type unobservableStopRecorder struct {
	nonRunningStopRecorder
	down bool
}

func (p *unobservableStopRecorder) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	if !p.down {
		return runtime.ObserveLiveness(p.Fake, name, processNames), nil
	}
	return runtime.Liveness{}, fmt.Errorf("observing k8s session %q: listing pods: %w", name, runtime.ErrRuntimeUnavailable)
}

// TestSuspendReportsStopFailureWhenLivenessUnknown: a failed stop is excused
// only for a runtime confirmed not live. When the provider cannot observe the
// runtime (k8s API outage), the pod may still be running, so the suspend must
// report the failure, not claim the session stopped.
func TestSuspendReportsStopFailureWhenLivenessUnknown(t *testing.T) {
	store := beads.NewMemStore()
	stopErr := errors.New("k8s API unreachable")
	sp := &unobservableStopRecorder{nonRunningStopRecorder: nonRunningStopRecorder{Fake: runtime.NewFake(), stopErr: stopErr}}
	mgr := newTestManager(t, store, sp)

	info, err := mgr.CreateSession(context.Background(), CreateOptions{Template: "helper", Title: "", Command: "claude", WorkDir: "/tmp", Provider: "claude", Env: nil, Resume: ProviderResume{}, Hints: runtime.Config{}, ExtraMeta: map[string]string{"session_origin": "manual"}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	sp.down = true
	err = mgr.Suspend(context.Background(), testActor(mgr, ActorOperator), info.ID, false)
	if !errors.Is(err, stopErr) {
		t.Fatalf("Suspend error = %v, want it to report %v", err, stopErr)
	}
	got, err := mgr.Get(info.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State == StateSuspended {
		t.Fatalf("State = %q after a stop that may have left the runtime running", got.State)
	}
}
