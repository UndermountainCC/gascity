package doctor

import (
	"context"
	"fmt"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// execFailingProvider is a remote runtime whose pod lists as running but whose
// process probe fails (a k8s pod-exec error): ProcessAlive answers false and
// the error-bearing observation reports the failure.
type execFailingProvider struct {
	*runtime.Fake
}

func (p *execFailingProvider) ProcessAlive(string, []string) bool { return false }

func (p *execFailingProvider) ObserveLivenessWithError(name string, _ []string) (runtime.Liveness, error) {
	return runtime.Liveness{}, fmt.Errorf("observing k8s session %q: pgrep: %w", name, runtime.ErrRuntimeUnavailable)
}

// TestZombieSessionsCheck_FixSkipsUnobservableSession: a failed process probe
// is not a dead agent process, so Fix must not stop the session.
func TestZombieSessionsCheck_FixSkipsUnobservableSession(t *testing.T) {
	sp := &execFailingProvider{Fake: runtime.NewFake()}
	if err := sp.Start(context.Background(), "worker", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.City{
		Agents: []config.Agent{{Name: "worker", ProcessNames: []string{"claude"}}},
	}
	if err := NewZombieSessionsCheck(cfg, "test", "", sp).Fix(&CheckContext{CityPath: t.TempDir()}); err != nil {
		t.Fatalf("Fix() error: %v", err)
	}
	if n := sp.CountCalls("Stop", "worker"); n != 0 {
		t.Fatalf("Stop(%q) called %d times, want 0 for a session whose liveness is unknown", "worker", n)
	}
	if !sp.IsRunning("worker") {
		t.Fatal("session stopped by Fix during an observation failure")
	}
}
