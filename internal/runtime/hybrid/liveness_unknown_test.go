package hybrid

import (
	"errors"
	"fmt"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

// outageBackend answers like the k8s provider during an API outage: IsRunning
// collapses the failure to false; the error-bearing observation keeps it.
type outageBackend struct {
	*runtime.Fake
}

func (b *outageBackend) IsRunning(string) bool { return false }

func (b *outageBackend) ObserveLivenessWithError(name string, _ []string) (runtime.Liveness, error) {
	return runtime.Liveness{}, fmt.Errorf("observing k8s session %q: listing pods: %w", name, runtime.ErrRuntimeUnavailable)
}

// TestObserveLivenessWithErrorKeepsRemoteOutage pins the read destructive
// guards rely on: through the hybrid composite, a remote backend's failed
// observation stays an error wrapping runtime.ErrRuntimeUnavailable, even
// though the bool IsRunning reads false.
func TestObserveLivenessWithErrorKeepsRemoteOutage(t *testing.T) {
	p := New(runtime.NewFake(), &outageBackend{Fake: runtime.NewFake()}, isRemote)
	const name = "remote-agent-1"
	if p.IsRunning(name) {
		t.Fatal("IsRunning = true, want the collapsed false of an outage")
	}
	_, err := runtime.ObserveLivenessWithError(p, name, nil)
	if !errors.Is(err, runtime.ErrRuntimeUnavailable) {
		t.Fatalf("ObserveLivenessWithError error = %v, want it to wrap ErrRuntimeUnavailable", err)
	}
}
