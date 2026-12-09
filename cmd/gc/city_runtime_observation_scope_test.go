package main

import (
	"bytes"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/herdrmirror"
	"github.com/gastownhall/gascity/internal/runtime/hybrid"
)

// scopeLeafCaps is every optional interface a herdr mirror leg needs from
// its k8s leaf.
type scopeLeafCaps interface {
	runtime.Provider
	runtime.SleepCapabilityProvider
	runtime.RelaunchProvider
	runtime.ListingAttestation
	runtime.SharedListing
	runtime.LivenessObserverWithError
	runtime.AttachmentObserverWithError
}

// scopeTrackingLeaf stands in for the k8s leaf: it keeps observation scopes
// and reports how many are open.
type scopeTrackingLeaf struct {
	scopeLeafCaps
	open, opened int
}

func (l *scopeTrackingLeaf) OpenObservationScope() func() {
	l.open++
	l.opened++
	return func() { l.open-- }
}

func (l *scopeTrackingLeaf) ForgetObservation(string) {}

// The controller tick holds an observation scope open over its phases, and
// it reaches the remote leaf through the production stack
// hybrid(local, herdrmirror.Leg(k8s leaf)).
func TestCityRuntimeTickOpensObservationScopeOnRemoteLeaf(t *testing.T) {
	leaf := &scopeTrackingLeaf{scopeLeafCaps: runtime.NewFakeProfile(runtime.ProfileK8s, runtime.FullFake{Fake: runtime.NewFake()}).(scopeLeafCaps)}
	leg, err := herdrmirror.Wrap(leaf, herdrmirror.New(herdrmirror.Config{HerdrSession: "gc", Namespace: "gc"}))
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}
	sp := hybrid.New(runtime.NewFake(), leg, func(string) bool { return false })

	var stderr bytes.Buffer
	cr := newReapTickRuntime(t.TempDir(), &config.City{Workspace: config.Workspace{Name: "test", Prefix: "ga"}}, beads.NewMemStore(), &stderr)
	cr.sp = sp
	openDuringBuild := -1
	cr.buildFn = func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
		openDuringBuild = leaf.open
		return DesiredStateResult{State: map[string]TemplateParams{}}
	}
	runReapTick(t, cr)
	if leaf.opened == 0 {
		t.Fatalf("tick opened no observation scope on the remote leaf (stderr: %s)", stderr.String())
	}
	if openDuringBuild < 1 {
		t.Fatalf("scopes open while the tick built desired state = %d, want 1 (-1: build never ran)", openDuringBuild)
	}
	if leaf.open != 0 {
		t.Fatalf("%d scopes still open after the tick", leaf.open)
	}
}
