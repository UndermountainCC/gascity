package runtime

import (
	"slices"
	"testing"
	"time"
)

// scopeRecorder is a runtime that keeps observation scopes and records what
// it was asked.
type scopeRecorder struct {
	*Fake
	label  string
	events *[]string
}

func (s *scopeRecorder) OpenObservationScope() func() {
	*s.events = append(*s.events, "open "+s.label)
	return func() { *s.events = append(*s.events, "close "+s.label) }
}

func (s *scopeRecorder) ForgetObservation(name string) {
	*s.events = append(*s.events, "forget "+s.label+" "+name)
}

// scopeComposite routes names with a "remote/" prefix to its second backend.
type scopeComposite struct {
	*Fake
	backends []Backend
}

func (c *scopeComposite) Backends() []Backend { return c.backends }

func (c *scopeComposite) RouteFor(name string) Route {
	b := c.backends[0]
	if len(name) > 7 && name[:7] == "remote/" {
		b = c.backends[1]
	}
	return Route{Backend: b, Known: true}
}

func TestOpenObservationScopeWalksComposites(t *testing.T) {
	var events []string
	inner := &scopeComposite{Fake: NewFake(), backends: []Backend{
		{Label: "plain", Provider: NewFake()},
		{Label: "remote", Provider: &scopeRecorder{Fake: NewFake(), label: "b", events: &events}},
	}}
	outer := &scopeComposite{Fake: NewFake(), backends: []Backend{
		{Label: "a", Provider: &scopeRecorder{Fake: NewFake(), label: "a", events: &events}},
		{Label: "inner", Provider: inner},
	}}
	closeScope := OpenObservationScope(outer)
	if want := []string{"open a", "open b"}; !slices.Equal(events, want) {
		t.Fatalf("after open: %v, want %v", events, want)
	}
	closeScope()
	if want := []string{"open a", "open b", "close b", "close a"}; !slices.Equal(events, want) {
		t.Fatalf("after close: %v, want %v", events, want)
	}

	events = nil
	ForgetObservation(outer, "local")
	ForgetObservation(outer, "remote/x") // outer → inner → b
	ForgetObservation(inner, "local")    // inner's plain backend keeps no scope
	if want := []string{"forget a local", "forget b remote/x"}; !slices.Equal(events, want) {
		t.Fatalf("forget: %v, want %v", events, want)
	}
}

func TestOpenObservationScopeWithoutScopedRuntime(_ *testing.T) {
	OpenObservationScope(nil)()
	OpenObservationScope(NewFake())()
	ForgetObservation(nil, "x")
	ForgetObservation(NewFake(), "x")
}

// ObserveLivenessSince's fallback drops the scope's read of the session
// before reading it.
func TestObserveLivenessSinceForgetsScopedRead(t *testing.T) {
	var events []string
	sp := &scopeRecorder{Fake: NewFake(), label: "k", events: &events}
	if _, err := ObserveLivenessSince(sp, "s", nil, time.Time{}); err != nil {
		t.Fatalf("ObserveLivenessSince: %v", err)
	}
	if want := []string{"forget k s"}; !slices.Equal(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
}
