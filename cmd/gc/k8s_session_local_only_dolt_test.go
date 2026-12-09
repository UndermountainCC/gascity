package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime/runtimetest"
)

// writeProxiedK8SCity builds a bd-contract city whose HQ store is a bd-owned
// proxied-server scope: no host and no port reach the session.
func writeProxiedK8SCity(t *testing.T) string {
	t.Helper()
	cityPath, _ := proxiedEnvTestCity(t)
	if err := contract.WriteProjectIdentity(fsys.OSFS{}, cityPath, "hq-project"); err != nil {
		t.Fatal(err)
	}
	writeScopeBeadsMetadata(t, cityPath, `{"database":"dolt","backend":"dolt","dolt_mode":"proxied-server","dolt_database":"hq","project_id":"hq-project"}`)
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "config.yaml"), []byte("issue_prefix: hq\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return cityPath
}

// TestResolveTemplateMarksProxiedStoreLocalOnlyForPods pins the controller
// half of an endpointless Dolt store. A session that starts in a pod on a bd-owned proxied store gets no
// Dolt host or port, because bd's proxy listens only on the controller host.
// It must still carry its store identity and GC_DOLT_LOCAL_ONLY=1 for both the
// selected store and the City init identity, so the k8s adapter projects the
// configured pod endpoint instead of starting a pod with no Dolt target. A
// session that runs on the controller host, a tmux session or a hybrid session
// on its local leg, gets no marker and no pod store identity.
func TestResolveTemplateMarksProxiedStoreLocalOnlyForPods(t *testing.T) {
	t.Setenv("GC_BEADS_SCOPE_ROOT", "")
	t.Setenv("GC_SESSION", "")
	t.Setenv("GC_HYBRID_REMOTE_MATCH", "")
	cityPath := writeProxiedK8SCity(t)
	cfg := &config.City{
		Workspace: config.Workspace{Provider: "test"},
		Providers: map[string]config.ProviderSpec{"test": {Command: "echo", PromptMode: "none"}},
	}
	resolveIn := func(t *testing.T, cityPath, sessionProvider, remoteMatch string) (map[string]string, error) {
		t.Helper()
		agent := &config.Agent{Name: "probe", Scope: "city", Provider: "test"}
		cityCfg := *cfg
		if sessionProvider == "hybrid" {
			cityCfg.Session = config.SessionConfig{Provider: "hybrid", RemoteMatch: remoteMatch}
		}
		tp, err := resolveTemplate(&agentBuildParams{
			city: &cityCfg, cityName: "city", cityPath: cityPath, workspace: &cfg.Workspace,
			providers: cfg.Providers, lookPath: func(string) (string, error) { return "/bin/echo", nil },
			fs: fsys.OSFS{}, beaconTime: time.Unix(0, 0),
			beadNames: make(map[string]string), stderr: io.Discard, sessionProvider: sessionProvider,
		}, agent, agent.QualifiedName(), nil)
		return tp.Env, err
	}
	resolve := func(t *testing.T, sessionProvider, remoteMatch string) map[string]string {
		t.Helper()
		env, err := resolveIn(t, cityPath, sessionProvider, remoteMatch)
		if err != nil {
			t.Fatalf("resolveTemplate(%s, remote_match %q): %v", sessionProvider, remoteMatch, err)
		}
		return env
	}

	// The hybrid case routes the probe to its k8s leg through remote_match.
	for _, sessionProvider := range []string{"k8s", "hybrid"} {
		t.Run(sessionProvider, func(t *testing.T) {
			env := resolve(t, sessionProvider, "probe")
			for key, want := range runtimetest.LocalOnlyDoltEnv() {
				if got := env[key]; got != want {
					t.Errorf("%s = %q, want %q: a local-only session env must match runtimetest.LocalOnlyDoltEnv, the shape the k8s adapter is tested against", key, got, want)
				}
			}
			for key, want := range map[string]string{
				"GC_BEADS_PROJECT_ID":          "hq-project",
				"GC_BEADS_PREFIX":              "hq",
				"GC_DOLT_DATABASE":             "hq",
				"GC_STORE_ROOT":                cityPath,
				"GC_K8S_CITY_BEADS_PROJECT_ID": "hq-project",
				"GC_K8S_CITY_BEADS_PREFIX":     "hq",
				"GC_K8S_CITY_DOLT_DATABASE":    "hq",
				"GC_K8S_CITY_DOLT_HOST":        "",
				"GC_K8S_CITY_DOLT_PORT":        "",
				"GC_K8S_CITY_DOLT_LOCAL_ONLY":  "1",
			} {
				if got := env[key]; got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
		})
	}

	t.Run("local session unchanged", func(t *testing.T) {
		env := resolve(t, "tmux", "")
		for key := range env {
			if key == "GC_DOLT_LOCAL_ONLY" || strings.HasPrefix(key, "GC_K8S_CITY_") {
				t.Errorf("local session env carries pod-only key %s=%q", key, env[key])
			}
		}
		for _, key := range []string{"GC_BEADS_PROJECT_ID", "GC_DOLT_DATABASE", "GC_DOLT_HOST", "GC_DOLT_PORT"} {
			if got := env[key]; got != "" {
				t.Errorf("%s = %q in a local session, want unset as before", key, got)
			}
		}
	})

	t.Run("hybrid local leg unchanged", func(t *testing.T) {
		// A hybrid session on its local leg gets the env its local provider
		// would give it: no pod store identity at all.
		env := resolve(t, "hybrid", "elsewhere")
		for key := range env {
			if key == "GC_DOLT_LOCAL_ONLY" || strings.HasPrefix(key, "GC_K8S_CITY_") {
				t.Errorf("hybrid local-leg session env carries pod-only key %s=%q", key, env[key])
			}
		}
		for _, key := range []string{"GC_BEADS_PROJECT_ID", "GC_DOLT_DATABASE", "GC_DOLT_HOST", "GC_DOLT_PORT"} {
			if got := env[key]; got != "" {
				t.Errorf("%s = %q in a hybrid local-leg session, want unset as before", key, got)
			}
		}
	})

	t.Run("missing store identity fails only the pod session", func(t *testing.T) {
		noIdentity, _ := proxiedEnvTestCity(t)
		writeScopeBeadsMetadata(t, noIdentity, `{"database":"dolt","backend":"dolt","dolt_mode":"proxied-server","dolt_database":"hq"}`)
		if _, err := resolveIn(t, noIdentity, "k8s", ""); err == nil {
			t.Error("k8s session on a proxied store with no project identity resolved, want a fail-closed identity error")
		}
		if _, err := resolveIn(t, noIdentity, "hybrid", "elsewhere"); err != nil {
			t.Errorf("hybrid local-leg session on the same store: %v, want it to start as before", err)
		}
	})
}

// TestK8SSessionStoreIdentityLocalOnlyNeedsADoltStore: GC_DOLT_LOCAL_ONLY marks
// a Dolt store whose projection has no endpoint (a direct-local store carries
// only credentials), never a scope without Dolt, and never a store that has an
// endpoint or the managed-local marker.
func TestK8SSessionStoreIdentityLocalOnlyNeedsADoltStore(t *testing.T) {
	t.Setenv("GC_BEADS_SCOPE_ROOT", "")
	cityPath := writeProxiedK8SCity(t)
	directLocal := map[string]string{"GC_DOLT_HOST": "", "GC_DOLT_PORT": "", "GC_DOLT_USER": "probe", "BEADS_DOLT_SERVER_USER": "probe"}
	got, err := k8sSessionStoreIdentityEnv(cityPath, cityPath, nil, directLocal)
	if err != nil {
		t.Fatalf("endpoint-less Dolt store identity: %v", err)
	}
	if got["GC_DOLT_LOCAL_ONLY"] != "1" || got["GC_BEADS_PROJECT_ID"] != "hq-project" || got["GC_DOLT_DATABASE"] != "hq" {
		t.Fatalf("endpoint-less Dolt store identity = %#v, want marker and HQ identity", got)
	}

	got, err = k8sSessionStoreIdentityEnv(cityPath, cityPath, nil, map[string]string{"GC_DOLT_MANAGED_LOCAL": "1"})
	if err != nil {
		t.Fatalf("managed-local identity: %v", err)
	}
	if _, marked := got["GC_DOLT_LOCAL_ONLY"]; marked {
		t.Fatalf("managed-local identity carries GC_DOLT_LOCAL_ONLY: %#v", got)
	}

	t.Run("scope without Dolt", func(t *testing.T) {
		for name, metadata := range map[string]string{
			"no metadata": "",
			"doltlite":    `{"database":"dolt","backend":"doltlite"}`,
		} {
			t.Run(name, func(t *testing.T) {
				scope := t.TempDir()
				if metadata != "" {
					writeScopeBeadsMetadata(t, scope, metadata)
				}
				got, err := k8sSessionStoreIdentityEnv(cityPath, scope, nil, map[string]string{"GC_DOLT_HOST": "", "GC_DOLT_PORT": ""})
				if err != nil {
					t.Fatalf("identity: %v", err)
				}
				if _, marked := got["GC_DOLT_LOCAL_ONLY"]; marked || got["GC_DOLT_DATABASE"] != "" {
					t.Fatalf("identity = %#v, want no marker and no hosted identity", got)
				}
			})
		}
	})
}
