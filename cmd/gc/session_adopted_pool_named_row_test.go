package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// The shape of a k8s rehearsal probe (rh12 phase B2r): a city-scoped singleton
// agent backing an on_demand named session, woken by routed work. The routed
// bead is pool demand, so the pool mints the session under its bead-ID-scoped
// PoolSessionName; the singleton collapse aliases it to the identity, the
// named pass adopts it, and sync stamps it configured-named. The legacy
// reconfigured sweep then read session_name != spec.SessionName as a
// reconfiguration and tried to close the running session every tick ("session
// work guard: declining to close"), held off only by the runtime liveness
// probe; when that probe failed, the live session was closed and reaped.
func adoptedProbeCity() *config.City {
	return &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{
			{Name: "k8sprobe", Scope: "city", StartCommand: "true", MaxActiveSessions: intPtr(1)},
		},
		NamedSessions: []config.NamedSession{
			{Template: "k8sprobe", Mode: "on_demand"},
		},
	}
}

func adoptedProbeRoutedWork(t *testing.T, store beads.Store) beads.Bead {
	t.Helper()
	w, err := store.Create(beads.Bead{Title: "close me", Type: "task", Metadata: map[string]string{"gc.routed_to": "k8sprobe"}})
	if err != nil {
		t.Fatalf("seeding routed work: %v", err)
	}
	return w
}

func adoptedProbeOnlyOpenRow(t *testing.T, store beads.Store, when string) beads.Bead {
	t.Helper()
	rows := requalifyOpenRows(t, store)
	if len(rows) != 1 {
		names := make([]string, 0, len(rows))
		for _, b := range rows {
			names = append(names, b.ID+"="+b.Metadata["session_name"])
		}
		t.Fatalf("%s: %d open session rows %v, want exactly 1", when, len(rows), names)
	}
	return rows[0]
}

func TestRoutedWakeOfOnDemandSingletonKeepsAdoptedPoolRow(t *testing.T) {
	store := beads.NewMemStore()
	cfg := adoptedProbeCity()
	work := adoptedProbeRoutedWork(t, store)
	sp := runtime.NewFake()
	cityPath := t.TempDir()
	clk := &clock.Fake{Time: namedEffectNow}
	dt := newDrainTracker()
	var stderr bytes.Buffer
	tick := func() {
		t.Helper()
		requalifyDaemonTick(t, cityPath, cfg, store, nil, transportFake{sp}, dt, clk, &stderr)
		clk.Advance(time.Minute)
	}

	// The routed wake mints a pool row and adopts it as the named session.
	for i := 0; i < 4; i++ {
		tick()
	}
	row := adoptedProbeOnlyOpenRow(t, store, "after adoption")
	sessionName := row.Metadata["session_name"]
	if sessionName != PoolSessionName("k8sprobe", row.ID) {
		t.Fatalf("test premise broken: session_name=%q, want the pool name %q", sessionName, PoolSessionName("k8sprobe", row.ID))
	}
	if row.Metadata[namedSessionMetadataKey] != "true" || row.Metadata[namedSessionIdentityMetadata] != "k8sprobe" || row.Metadata["alias"] != "k8sprobe" {
		t.Fatalf("test premise broken: row was not adopted as the named session: named=%q identity=%q alias=%q\nstderr:\n%s",
			row.Metadata[namedSessionMetadataKey], row.Metadata[namedSessionIdentityMetadata], row.Metadata["alias"], stderr.String())
	}
	if !sp.IsRunning(sessionName) {
		t.Fatalf("test premise broken: %q is not running", sessionName)
	}

	// While it runs, the adopted row is not a reconfiguration.
	stderr.Reset()
	for i := 0; i < 3; i++ {
		tick()
	}
	if s := stderr.String(); strings.Contains(s, "declining to close") {
		t.Errorf("the running adopted row was treated as reconfigured:\n%s", s)
	}

	// The probe finishes its work and its runtime stops: the row is kept, not
	// closed as reconfigured.
	closed := "closed"
	if err := store.Update(work.ID, beads.UpdateOpts{Status: &closed}); err != nil {
		t.Fatalf("closing the work: %v", err)
	}
	if err := sp.Stop(sessionName); err != nil {
		t.Fatalf("stopping the runtime: %v", err)
	}
	for i := 0; i < 3; i++ {
		tick()
	}
	got, err := store.Get(row.ID)
	if err != nil {
		t.Fatalf("reading the row: %v", err)
	}
	if got.Status == "closed" {
		t.Fatalf("the stopped adopted row was closed (close_reason=%q)\nstderr:\n%s", got.Metadata["close_reason"], stderr.String())
	}
	adoptedProbeOnlyOpenRow(t, store, "after the stop")
	if sp.IsRunning(sessionName) {
		t.Fatalf("test premise broken: %q restarted with no demand, so the routed wake below would prove nothing", sessionName)
	}

	// The next routed work wakes the same row; no second instance is minted.
	adoptedProbeRoutedWork(t, store)
	for i := 0; i < 3; i++ {
		tick()
	}
	again := adoptedProbeOnlyOpenRow(t, store, "after the second routed wake")
	if again.ID != row.ID {
		t.Fatalf("the second routed wake used row %s, want the adopted row %s", again.ID, row.ID)
	}
	if !sp.IsRunning(sessionName) {
		t.Errorf("the second routed wake did not restart %q\nstderr:\n%s", sessionName, stderr.String())
	}
}

// A configured named row whose session_name is neither the spec's nor its own
// pool name is still a reconfiguration: stopped and without work, it closes.
func TestReconfiguredSweepStillClosesForeignNamedRuntimeName(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cfg         func() *config.City
		sessionName func(id string) string
	}{
		{
			name:        "another template's pool name",
			cfg:         adoptedProbeCity,
			sessionName: func(id string) string { return PoolSessionName("otherprobe", id) },
		},
		{
			name: "pool name of a template that is no longer a singleton",
			cfg: func() *config.City {
				cfg := adoptedProbeCity()
				cfg.Agents[0].MaxActiveSessions = intPtr(2)
				return cfg
			},
			sessionName: func(id string) string { return PoolSessionName("k8sprobe", id) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := beads.NewMemStore()
			cfg := tc.cfg()
			b, err := store.Create(beads.Bead{
				Title:  "k8sprobe",
				Type:   sessionBeadType,
				Labels: []string{sessionBeadLabel},
				Metadata: map[string]string{
					"alias":                      "k8sprobe",
					"template":                   "k8sprobe",
					"agent_name":                 "k8sprobe",
					"state":                      "asleep",
					"session_origin":             "named",
					namedSessionMetadataKey:      "true",
					namedSessionIdentityMetadata: "k8sprobe",
					namedSessionModeMetadata:     "on_demand",
				},
			})
			if err != nil {
				t.Fatalf("seeding the row: %v", err)
			}
			if err := store.SetMetadataBatch(b.ID, map[string]string{"session_name": tc.sessionName(b.ID)}); err != nil {
				t.Fatalf("naming the row: %v", err)
			}
			spec, ok := findNamedSessionSpec(cfg, "test-city", "k8sprobe")
			if !ok {
				t.Fatal("named spec not found")
			}
			k88Sync(t, store, cfg, runtime.NewFake(), map[string]TemplateParams{
				spec.SessionName: {
					SessionName:             spec.SessionName,
					TemplateName:            "k8sprobe",
					InstanceName:            "k8sprobe",
					Alias:                   "k8sprobe",
					Command:                 "true",
					ConfiguredNamedIdentity: "k8sprobe",
					ConfiguredNamedMode:     "on_demand",
				},
			})
			got, err := store.Get(b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "closed" || got.Metadata["close_reason"] != session.CanonicalCloseReason("reconfigured") {
				t.Fatalf("status=%q close_reason=%q, want closed/reconfigured", got.Status, got.Metadata["close_reason"])
			}
		})
	}
}
