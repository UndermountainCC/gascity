package main

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/materialize"
	"github.com/gastownhall/gascity/internal/runtime"
)

// hybridMaterializationCity is one city on disk with a shared skill
// (skills/plan) and a shared MCP server (mcp/notes.toml), a rig at
// repos/frontend, and agents covering both delivery stages at both scopes:
// workdir == scope root (stage 1, the supervisor's scope-root writes) and
// workdir != scope root (stage 2, a PreStart into the session workdir).
// The probe agent is the only one remote_match routes to the remote leg.
type hybridMaterializationCity struct {
	cityPath string
	rigPath  string
	shared   materialize.CityCatalog
	withMCP  bool
}

func newHybridMaterializationCity(t *testing.T, withMCP bool) hybridMaterializationCity {
	t.Helper()
	cityPath := t.TempDir()
	rigPath := filepath.Join(cityPath, "repos", "frontend")
	for _, dir := range []string{filepath.Join(cityPath, ".gc"), rigPath} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeSkillSource(t, filepath.Join(cityPath, "skills", "plan"))
	if withMCP {
		writeMCPSource(t, filepath.Join(cityPath, "mcp", "notes.toml"), `
name = "notes"
command = "uvx"
args = ["notes-mcp"]
`)
	}
	shared, err := materialize.LoadCityCatalog(filepath.Join(cityPath, "skills"))
	if err != nil {
		t.Fatal(err)
	}
	if len(shared.Entries) != 1 || shared.Entries[0].Name != "plan" {
		t.Fatalf("unexpected shared catalog: %+v", shared)
	}
	return hybridMaterializationCity{cityPath: cityPath, rigPath: rigPath, shared: shared, withMCP: withMCP}
}

func (c hybridMaterializationCity) agents() []config.Agent {
	return []config.Agent{
		{Name: "mayor", Scope: "city", Provider: "gemini"},
		{Name: "city-worker", Scope: "city", Provider: "gemini", WorkDir: ".gc/worktrees/city-worker"},
		{Name: "worker", Dir: "frontend", Scope: "rig", Provider: "gemini"},
		{Name: "polecat", Dir: "frontend", Scope: "rig", Provider: "gemini", WorkDir: ".gc/worktrees/frontend/polecat"},
		{Name: "probe", Scope: "city", Provider: "gemini"},
	}
}

// config returns the city under the session provider named provider, with
// the shared MCP directory when the city has one. Every
// variant carries the same [session] remote_match and [session.hybrid]
// legs, so herdr and hybrid differ only in the provider selection.
func (c hybridMaterializationCity) config(provider string) *config.City {
	cfg := &config.City{
		Workspace:     config.Workspace{Provider: "gemini"},
		Providers:     map[string]config.ProviderSpec{"gemini": {Command: "echo", PromptMode: "none"}},
		PackSkillsDir: filepath.Join(c.cityPath, "skills"),
		Rigs:          []config.Rig{{Name: "frontend", Path: c.rigPath, Prefix: "fe"}},
		Agents:        c.agents(),
		Session: config.SessionConfig{
			Provider:    provider,
			RemoteMatch: "probe",
			Hybrid:      config.HybridSessionConfig{Local: "herdr", Remote: "k8s"},
		},
	}
	if c.withMCP {
		cfg.PackMCPDir = filepath.Join(c.cityPath, "mcp")
	}
	return cfg
}

func (c hybridMaterializationCity) resolve(t *testing.T, provider string, agent config.Agent) (TemplateParams, error) {
	t.Helper()
	cfg := c.config(provider)
	shared := c.shared
	p := &agentBuildParams{
		city: cfg, cityName: "city", cityPath: c.cityPath, workspace: &cfg.Workspace,
		providers: cfg.Providers, lookPath: stubLookPath, fs: fsys.OSFS{}, rigs: cfg.Rigs,
		beaconTime: time.Unix(0, 0), beadNames: make(map[string]string), stderr: io.Discard,
		skillCatalog: &shared, sessionProvider: provider,
	}
	return resolveTemplate(p, &agent, agent.QualifiedName(), nil)
}

func hasMaterializeSkillsPreStart(tp TemplateParams) bool {
	for _, entry := range tp.Hints.PreStart {
		if strings.Contains(entry, "internal materialize-skills") {
			return true
		}
	}
	return false
}

func hasProjectMCPPreStart(tp TemplateParams) bool {
	for _, entry := range tp.Hints.PreStart {
		if strings.Contains(entry, "internal project-mcp") {
			return true
		}
	}
	return false
}

// TestResolveTemplateHybridLocalSessionMaterializesLikeItsLocalLeg pins that
// a hybrid session routed to its local leg (herdr) builds exactly as it does
// under provider = "herdr": same prompt (with the assigned-skills appendix),
// PreStart, environment, fingerprint extras and fingerprints. A session
// routed to the remote leg keeps the hybrid build: no skills, no stage-2
// PreStart, and effective MCP still refuses to resolve.
func TestResolveTemplateHybridLocalSessionMaterializesLikeItsLocalLeg(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("GC_HOME", t.TempDir())
	t.Setenv("GC_BEADS_SCOPE_ROOT", "")
	t.Setenv("GC_SESSION", "")
	t.Setenv("GC_HYBRID_REMOTE_MATCH", "")
	city := newHybridMaterializationCity(t, true)

	for _, agent := range city.agents() {
		if agent.Name == "probe" {
			continue
		}
		agent := agent
		stage2 := agent.WorkDir != ""
		t.Run(agent.QualifiedName(), func(t *testing.T) {
			herdr, err := city.resolve(t, "herdr", agent)
			if err != nil {
				t.Fatalf("resolveTemplate under herdr: %v", err)
			}
			// The fixture must exercise what it claims to: herdr delivers
			// both the skill and the MCP server, at the expected stage.
			if herdr.FPExtra["skills:plan"] == "" || herdr.FPExtra["mcp:gemini"] == "" {
				t.Fatalf("herdr FPExtra = %+v, want skills:plan and mcp:gemini", herdr.FPExtra)
			}
			if got := hasMaterializeSkillsPreStart(herdr); got != stage2 {
				t.Fatalf("herdr materialize-skills PreStart = %v, want %v: %v", got, stage2, herdr.Hints.PreStart)
			}
			if got := hasProjectMCPPreStart(herdr); got != stage2 {
				t.Fatalf("herdr project-mcp PreStart = %v, want %v: %v", got, stage2, herdr.Hints.PreStart)
			}

			hybrid, err := city.resolve(t, "hybrid", agent)
			if err != nil {
				t.Fatalf("resolveTemplate under hybrid (local-routed): %v", err)
			}
			if hybrid.Prompt != herdr.Prompt {
				t.Errorf("prompt differs:\nhybrid: %q\nherdr:  %q", hybrid.Prompt, herdr.Prompt)
			}
			if !reflect.DeepEqual(hybrid.Hints.PreStart, herdr.Hints.PreStart) {
				t.Errorf("PreStart differs:\nhybrid: %v\nherdr:  %v", hybrid.Hints.PreStart, herdr.Hints.PreStart)
			}
			if !reflect.DeepEqual(hybrid.FPExtra, herdr.FPExtra) {
				t.Errorf("FPExtra differs:\nhybrid: %+v\nherdr:  %+v", hybrid.FPExtra, herdr.FPExtra)
			}
			if !reflect.DeepEqual(hybrid.Env, herdr.Env) {
				t.Errorf("env differs:\nhybrid: %+v\nherdr:  %+v", hybrid.Env, herdr.Env)
			}
			hybridCfg, herdrCfg := templateParamsToConfig(hybrid), templateParamsToConfig(herdr)
			if got, want := runtime.CoreFingerprint(hybridCfg), runtime.CoreFingerprint(herdrCfg); got != want {
				t.Errorf("core fingerprint: hybrid %s, herdr %s", got, want)
			}
			if got, want := runtime.ConfigFingerprint(hybridCfg), runtime.ConfigFingerprint(herdrCfg); got != want {
				t.Errorf("config fingerprint: hybrid %s, herdr %s", got, want)
			}
		})
	}

	probe := city.agents()[4]
	t.Run("remote-routed probe keeps the hybrid build", func(t *testing.T) {
		_, err := city.resolve(t, "hybrid", probe)
		if err == nil || !strings.Contains(err.Error(), "effective MCP cannot be delivered") {
			t.Fatalf("resolveTemplate(probe, hybrid, MCP) error = %v, want effective MCP cannot be delivered", err)
		}
		tp, err := newHybridMaterializationCity(t, false).resolve(t, "hybrid", probe)
		if err != nil {
			t.Fatalf("resolveTemplate(probe, hybrid, no MCP): %v", err)
		}
		if _, ok := tp.FPExtra["skills:plan"]; ok {
			t.Errorf("remote-routed probe has skills fingerprint entry: %+v", tp.FPExtra)
		}
		if hasMaterializeSkillsPreStart(tp) || hasProjectMCPPreStart(tp) {
			t.Errorf("remote-routed probe has a stage-2 PreStart: %v", tp.Hints.PreStart)
		}
		if strings.Contains(tp.Prompt, "plan") {
			t.Errorf("remote-routed probe prompt carries the assigned-skills appendix: %q", tp.Prompt)
		}
	})

	t.Run("GC_HYBRID_REMOTE_MATCH reroutes", func(t *testing.T) {
		t.Setenv("GC_HYBRID_REMOTE_MATCH", "mayor")
		mayor := city.agents()[0]
		if _, err := city.resolve(t, "hybrid", mayor); err == nil || !strings.Contains(err.Error(), "effective MCP cannot be delivered") {
			t.Fatalf("resolveTemplate(mayor rerouted remote) error = %v, want effective MCP cannot be delivered", err)
		}
		herdr, err := city.resolve(t, "herdr", probe)
		if err != nil {
			t.Fatalf("resolveTemplate(probe, herdr): %v", err)
		}
		hybrid, err := city.resolve(t, "hybrid", probe)
		if err != nil {
			t.Fatalf("resolveTemplate(probe rerouted local, hybrid): %v", err)
		}
		if hybrid.Prompt != herdr.Prompt || !reflect.DeepEqual(hybrid.FPExtra, herdr.FPExtra) || !reflect.DeepEqual(hybrid.Hints.PreStart, herdr.Hints.PreStart) {
			t.Fatalf("probe rerouted local differs from herdr:\nhybrid FPExtra %+v\nherdr  FPExtra %+v", hybrid.FPExtra, herdr.FPExtra)
		}
	})
}

// TestHybridMaterializesTheSameFilesAsItsLocalLeg runs the stage-1 skill and
// MCP passes, and the stage-2 skill command for each stage-2 agent, in two
// identical cities, one under herdr and one under hybrid with herdr as its
// local leg, and compares every file written outside gc's .gc/ state.
func TestHybridMaterializesTheSameFilesAsItsLocalLeg(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("GC_HOME", t.TempDir())
	t.Setenv("GC_HYBRID_REMOTE_MATCH", "")

	materializeAll := func(t *testing.T, provider string) map[string]string {
		t.Helper()
		city := newHybridMaterializationCity(t, true)
		cfg := city.config(provider)
		var stderr bytes.Buffer
		if err := runStage1SkillMaterialization(city.cityPath, cfg, &stderr); err != nil {
			t.Fatalf("stage-1 skills under %s: %v", provider, err)
		}
		if err := runStage1MCPProjection(city.cityPath, cfg, stubLookPath, &stderr); err != nil {
			t.Fatalf("stage-1 MCP under %s: %v\n%s", provider, err, stderr.String())
		}
		for _, agent := range city.agents() {
			if agent.WorkDir == "" {
				continue
			}
			workDir := filepath.Join(city.cityPath, agent.WorkDir)
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			agent := agent
			if err := materializeSkillsIntoWorkdir(cfg, &agent, city.cityPath, workDir, nil, io.Discard, &stderr); err != nil {
				t.Fatalf("stage-2 skills for %s under %s: %v\n%s", agent.QualifiedName(), provider, err, stderr.String())
			}
		}
		return snapshotMaterializedFiles(t, city.cityPath)
	}

	herdr := materializeAll(t, "herdr")
	for _, want := range []string{".gemini/skills/plan", "repos/frontend/.gemini/skills/plan", ".gemini/settings.json"} {
		if _, ok := herdr[want]; !ok {
			t.Fatalf("herdr city lacks %s; fixture does not exercise stage 1: %v", want, sortedStringKeys(herdr))
		}
	}
	hybrid := materializeAll(t, "hybrid")
	if !reflect.DeepEqual(hybrid, herdr) {
		for _, key := range sortedStringKeys(mergeEnv(herdr, hybrid)) {
			if herdr[key] != hybrid[key] {
				t.Errorf("%s: hybrid %q, herdr %q", key, hybrid[key], herdr[key])
			}
		}
		t.Fatal("hybrid city materialized different files than herdr")
	}
}

// snapshotMaterializedFiles maps every path under root, outside any .gc/
// (gc's own state, keyed by the city's path) and the skill and MCP
// sources, to its kind and content (file bytes or link target), with root
// replaced by $CITY so two cities compare equal.
func snapshotMaterializedFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if rel == "." {
			return nil
		}
		top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
		if d.Name() == ".gc" || top == "skills" || top == "mcp" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = "link:" + strings.ReplaceAll(target, root, "$CITY")
		case d.IsDir():
			out[filepath.ToSlash(rel)] = "dir"
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = "file:" + strings.ReplaceAll(string(data), root, "$CITY")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sortedStringKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestSessionMaterializationRuntimeRoutesHybridToItsLeg(t *testing.T) {
	t.Setenv("GC_HYBRID_REMOTE_MATCH", "")
	cfg := &config.City{Session: config.SessionConfig{
		Provider: "hybrid", RemoteMatch: "probe",
		Hybrid: config.HybridSessionConfig{Local: "herdr", Remote: "k8s"},
	}}
	if rt := sessionMaterializationRuntime(cfg, "city", "/city", "hybrid", "city--mayor"); rt.name != "herdr" {
		t.Errorf("local-routed hybrid session view = %q, want herdr", rt.name)
	}
	if rt := sessionMaterializationRuntime(cfg, "city", "/city", "hybrid", "city--probe"); rt.name != "hybrid" {
		t.Errorf("remote-routed hybrid session view = %q, want hybrid", rt.name)
	}
	if rt := sessionMaterializationRuntime(cfg, "city", "/city", "tmux", "city--probe"); rt.name != "tmux" {
		t.Errorf("non-hybrid view = %q, want tmux", rt.name)
	}
	if rt := cityMaterializationRuntime(cfg, "/city"); rt.name != "herdr" {
		t.Errorf("hybrid city view = %q, want its local leg herdr", rt.name)
	}
	localK8s := &config.City{Session: config.SessionConfig{
		Provider: "hybrid", Hybrid: config.HybridSessionConfig{Local: "k8s", Remote: "tmux"},
	}}
	rt := sessionMaterializationRuntime(localK8s, "city", "/city", "hybrid", "city--mayor")
	agent := &config.Agent{Name: "mayor", Scope: "city"}
	if canStage1Materialize(rt, agent) || isStage2EligibleSession(rt, agent) {
		t.Errorf("hybrid session routed to a k8s local leg is materialization-eligible: %+v", rt)
	}
	defaultLocal := &config.City{Session: config.SessionConfig{Provider: "hybrid"}}
	if rt := cityMaterializationRuntime(defaultLocal, "/city"); rt.name != "tmux" {
		t.Errorf("hybrid city with default legs view = %q, want tmux", rt.name)
	}
}
