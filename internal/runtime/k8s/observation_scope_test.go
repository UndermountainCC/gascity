package k8s

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	execerr "k8s.io/client-go/util/exec"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/worker"
)

// scopeSession is the in-pod state an observation fixture's fake answers
// from, for both the capture script and the direct per-read commands.
type scopeSession struct {
	hasSession bool
	attached   string
	activity   int64
	env        map[string]string // tmux environment; "" values are "-KEY"
	procs      map[string]bool   // pgrep -f pattern → a process matches
	// execErr, when set, fails every exec as a transport error.
	execErr error
}

var scriptPgrepPattern = regexp.MustCompile(`pgrep -f '([^']*)'`)

// newScopeFixture returns a raw provider over a fake with one running pod for
// name, its agent container carrying GC_SESSION_ID in the spec, and the fake's
// execs answering from state.
func newScopeFixture(t *testing.T, name string, state *scopeSession) (*Provider, *fakeK8sOps) {
	t.Helper()
	fake := newFakeK8sOps()
	fake.pods["gc-pod"] = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "gc-pod",
			Labels: map[string]string{"app": "gc-agent", "gc-session": SanitizeLabel(name)},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: AgentContainer,
			Env:  []corev1.EnvVar{{Name: "GC_SESSION_ID", Value: "sess-1"}},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	fake.execFunc = func(_ string, cmd []string) (string, error) {
		return answerScopeExec(fake, state, cmd)
	}
	return newProviderWithOps(fake), fake
}

// errExit1 is a command that ran in the pod and exited 1.
var errExit1 error = execerr.CodeExitError{Err: errors.New("command terminated with exit code 1"), Code: 1}

func answerScopeExec(fake *fakeK8sOps, state *scopeSession, cmd []string) (string, error) {
	if state.execErr != nil {
		return "", state.execErr
	}
	joined := strings.Join(cmd, " ")
	switch {
	case joined == "sh -s":
		return renderScopeScript(state, fake.calls[len(fake.calls)-1].stdin), nil
	case strings.HasPrefix(joined, "tmux has-session"):
		if !state.hasSession {
			return "", errExit1
		}
		return "", nil
	case !state.hasSession && strings.HasPrefix(joined, "tmux "):
		return "", errExit1
	case strings.HasPrefix(joined, "tmux display-message"):
		return state.attached + "\n", nil
	case strings.HasPrefix(joined, "tmux list-windows"):
		return fmt.Sprintf("%d\n", state.activity), nil
	case strings.HasPrefix(joined, "tmux show-environment"):
		key := cmd[len(cmd)-1]
		value, ok := state.env[key]
		if !ok {
			return "", errExit1
		}
		if value == "" {
			return "-" + key + "\n", nil
		}
		return key + "=" + value + "\n", nil
	case cmd[0] == "pgrep":
		if state.procs[cmd[len(cmd)-1]] {
			return "", nil
		}
		return "", errExit1
	}
	return "", nil
}

// renderScopeScript answers the capture script the way sh would run it in a
// pod with state's tmux session and processes.
func renderScopeScript(state *scopeSession, script string) string {
	var b strings.Builder
	mark := func(label string, code int) { fmt.Fprintf(&b, "\n%s%s %d\n", observeMarker, label, code) }
	if !state.hasSession {
		mark("has-session", 1)
		mark("attached", 1)
		mark("activity", 1)
		mark("env", 1)
	} else {
		mark("has-session", 0)
		b.WriteString(state.attached + "\n")
		mark("attached", 0)
		fmt.Fprintf(&b, "%d\n", state.activity)
		mark("activity", 0)
		for key, value := range state.env {
			if value == "" {
				b.WriteString("-" + key + "\n")
			} else {
				b.WriteString(key + "=" + value + "\n")
			}
		}
		mark("env", 0)
	}
	for _, m := range scriptPgrepPattern.FindAllStringSubmatch(script, -1) {
		code := 1
		if state.procs[m[1]] {
			code = 0
		}
		mark("pgrep", code)
	}
	fmt.Fprintf(&b, "%send 0\n", observeMarker)
	return b.String()
}

func awakeSession() *scopeSession {
	return &scopeSession{
		hasSession: true,
		attached:   "0",
		activity:   1_700_000_000,
		env:        map[string]string{"GC_PROVIDER": "claude", "GC_DRAIN_ACK": "", "suspended": "false"},
		procs:      map[string]bool{"claude": true},
	}
}

// remoteCalls counts the fake's pod lists and pod execs from index from on.
func remoteCalls(fake *fakeK8sOps, from int) (lists, execs int) {
	for _, call := range fake.calls[from:] {
		switch call.method {
		case "listPods":
			lists++
		case "execInPod":
			execs++
		}
	}
	return lists, execs
}

// awakeTickReads drives the reads one reconcile tick makes of an awake remote
// session: the forward pass's liveness, drain and restart metadata and
// activity; the awake bridge's handle construction, RuntimeHandle
// observation (with no store, as compute_awake_bridge passes) and pending
// probe; and the nudge and sync passes' presence checks.
func awakeTickReads(t *testing.T, sp runtime.Provider, name string, processNames []string) {
	t.Helper()
	if _, err := runtime.ObserveLivenessWithError(sp, name, processNames); err != nil {
		t.Fatalf("ObserveLivenessWithError: %v", err)
	}
	for _, key := range []string{"GC_DRAIN_ACK", "GC_RESTART_REQUESTED"} {
		if _, err := sp.GetMeta(name, key); err != nil {
			t.Fatalf("GetMeta %s: %v", key, err)
		}
	}
	if _, err := sp.GetLastActivity(name); err != nil {
		t.Fatalf("GetLastActivity: %v", err)
	}
	if _, err := sp.GetMeta(name, "GC_PROVIDER"); err != nil {
		t.Fatalf("GetMeta GC_PROVIDER: %v", err)
	}
	handle, err := worker.NewRuntimeHandle(worker.RuntimeHandleConfig{Provider: sp, SessionName: name, ProcessNames: processNames})
	if err != nil {
		t.Fatalf("NewRuntimeHandle: %v", err)
	}
	if _, err := handle.LiveObservation(context.Background()); err != nil {
		t.Fatalf("LiveObservation: %v", err)
	}
	if _, _, err := handle.PendingStatus(context.Background()); err != nil {
		t.Fatalf("PendingStatus: %v", err)
	}
	if _, err := sp.GetMeta(name, "GC_PROVIDER"); err != nil {
		t.Fatalf("GetMeta GC_PROVIDER: %v", err)
	}
	if !sp.IsRunning(name) {
		t.Fatal("IsRunning (nudge pass) = false, want true")
	}
	if !sp.IsRunning(name) {
		t.Fatal("IsRunning (sync pass) = false, want true")
	}
}

// Measures the remote calls one tick makes per awake remote session, through
// the seam-backed provider production builds, before (no scope) and after (a
// scope open, as CityRuntime.tick opens one): one pod list and one exec.
func TestObservationScopeAwakeTickProbeCount(t *testing.T) {
	const name = "rig/worker-1"
	processNames := []string{"claude"}
	raw, fake := newScopeFixture(t, name, awakeSession())
	var sp runtime.Provider = &seamBackedProvider{Provider: runtime.NewProviderFromSeams(raw.Seams()), raw: raw}

	from := len(fake.calls)
	awakeTickReads(t, sp, name, processNames)
	beforeLists, beforeExecs := remoteCalls(fake, from)
	t.Logf("per awake session per tick, no scope: %d pod lists, %d execs", beforeLists, beforeExecs)
	if beforeLists < 8 || beforeExecs < 8 {
		t.Fatalf("unscoped tick made %d lists, %d execs; the fixture no longer drives the per-tick reads", beforeLists, beforeExecs)
	}

	closeScope := runtime.OpenObservationScope(sp)
	from = len(fake.calls)
	awakeTickReads(t, sp, name, processNames)
	afterLists, afterExecs := remoteCalls(fake, from)
	closeScope()
	t.Logf("per awake session per tick, scope open: %d pod lists, %d execs", afterLists, afterExecs)
	if afterLists != 1 || afterExecs != 1 {
		t.Fatalf("scoped tick made %d lists, %d execs, want 1 list and 1 exec", afterLists, afterExecs)
	}

	// The next tick captures afresh.
	closeScope = runtime.OpenObservationScope(sp)
	from = len(fake.calls)
	awakeTickReads(t, sp, name, processNames)
	lists, execs := remoteCalls(fake, from)
	closeScope()
	if lists != 1 || execs != 1 {
		t.Fatalf("second scoped tick made %d lists, %d execs, want 1 and 1", lists, execs)
	}
}

// The scoped reads answer what the direct reads answer for the same pod.
func TestObservationScopeAnswersMatchDirectReads(t *testing.T) {
	const name = "worker"
	state := awakeSession()
	state.attached = "2"
	state.env["GC_INSTANCE_TOKEN"] = "tok-7"
	state.env["GC_RUNTIME_EPOCH"] = ""
	p, _ := newScopeFixture(t, name, state)
	p.now = func() time.Time { return time.Unix(1_700_000_100, 0) }

	type answers struct {
		running      bool
		liveness     runtime.Liveness
		livenessErr  error
		deadProc     runtime.Liveness
		attached     bool
		attachedErr  error
		activity     time.Time
		metas        map[string]string
		identityErrs map[string]bool
	}
	keys := []string{"GC_PROVIDER", "GC_DRAIN_ACK", "GC_ABSENT", "suspended", "GC_SESSION_ID", "GC_INSTANCE_TOKEN", "GC_RUNTIME_EPOCH"}
	read := func() answers {
		var a answers
		a.running = p.IsRunning(name)
		a.liveness, a.livenessErr = p.ObserveLivenessWithError(name, []string{"claude"})
		a.deadProc, _ = p.ObserveLivenessWithError(name, []string{"gone-proc"})
		a.attached, a.attachedErr = p.IsAttachedWithError(name)
		a.activity, _ = p.GetLastActivity(name)
		a.metas = map[string]string{}
		a.identityErrs = map[string]bool{}
		for _, key := range keys {
			v, err := p.GetMeta(name, key)
			a.metas[key] = v
			a.identityErrs[key] = err != nil
		}
		return a
	}
	direct := read()
	closeScope := p.OpenObservationScope()
	scoped := read()
	closeScope()
	if fmt.Sprint(direct) != fmt.Sprint(scoped) {
		t.Fatalf("scoped reads differ from direct reads:\n direct %+v\n scoped %+v", direct, scoped)
	}
	if !scoped.attached || scoped.metas["GC_SESSION_ID"] != "sess-1" || scoped.metas["GC_INSTANCE_TOKEN"] != "tok-7" || !scoped.deadProc.Running || scoped.deadProc.Alive {
		t.Fatalf("unexpected answers %+v", scoped)
	}
}

// A session that is not positively up is never answered from the scope: a
// dead tmux session, no running pod, a failed list or exec all read through
// the direct paths and keep their absence and error semantics.
func TestObservationScopeNeverServesNegativeOrFailedReads(t *testing.T) {
	const name = "worker"
	t.Run("tmux session gone", func(t *testing.T) {
		state := awakeSession()
		state.hasSession = false
		p, _ := newScopeFixture(t, name, state)
		defer p.OpenObservationScope()()
		if p.IsRunning(name) {
			t.Fatal("IsRunning = true for a pod without its tmux session")
		}
		live, err := p.ObserveLivenessWithError(name, []string{"claude"})
		if err != nil || live.Running {
			t.Fatalf("ObserveLivenessWithError = %+v, %v; want stopped, nil", live, err)
		}
		if _, err := p.IsAttachedWithError(name); !errors.Is(err, runtime.ErrSessionNotFound) {
			t.Fatalf("IsAttachedWithError err = %v, want ErrSessionNotFound", err)
		}
	})
	t.Run("pod list fails", func(t *testing.T) {
		p, fake := newScopeFixture(t, name, awakeSession())
		fake.listErr = errors.New("apiserver unavailable")
		defer p.OpenObservationScope()()
		if _, err := p.ObserveLivenessWithError(name, nil); !errors.Is(err, runtime.ErrRuntimeUnavailable) {
			t.Fatalf("ObserveLivenessWithError err = %v, want ErrRuntimeUnavailable", err)
		}
		if _, err := p.GetMeta(name, "GC_SESSION_ID"); !errors.Is(err, runtime.ErrRuntimeUnavailable) {
			t.Fatalf("GetMeta identity err = %v, want ErrRuntimeUnavailable", err)
		}
		if p.IsRunning(name) {
			t.Fatal("IsRunning = true on a failed pod list")
		}
	})
	t.Run("exec transport fails", func(t *testing.T) {
		state := awakeSession()
		state.execErr = errors.New("connection reset")
		p, fake := newScopeFixture(t, name, state)
		defer p.OpenObservationScope()()
		from := len(fake.calls)
		if _, err := p.ObserveLivenessWithError(name, []string{"claude"}); !errors.Is(err, runtime.ErrRuntimeUnavailable) {
			t.Fatalf("ObserveLivenessWithError err = %v, want ErrRuntimeUnavailable", err)
		}
		if _, err := p.IsAttachedWithError(name); !errors.Is(err, runtime.ErrRuntimeUnavailable) {
			t.Fatalf("IsAttachedWithError err = %v, want ErrRuntimeUnavailable", err)
		}
		if _, err := p.GetLastActivity(name); !errors.Is(err, runtime.ErrRuntimeUnavailable) {
			t.Fatalf("GetLastActivity err = %v, want ErrRuntimeUnavailable", err)
		}
		// The failed capture is taken once; the reads after it go direct.
		captures := 0
		for _, call := range fake.calls[from:] {
			if call.method == "execInPod" && strings.Join(call.cmd, " ") == "sh -s" {
				captures++
			}
		}
		if captures != 1 {
			t.Fatalf("failed captures = %d, want 1", captures)
		}
	})
	t.Run("pgrep transport fails for an uncovered name", func(t *testing.T) {
		state := awakeSession()
		p, fake := newScopeFixture(t, name, state)
		defer p.OpenObservationScope()()
		if !p.IsRunning(name) {
			t.Fatal("IsRunning = false")
		}
		fake.execFunc = func(_ string, cmd []string) (string, error) {
			if cmd[0] == "pgrep" {
				return "", errors.New("connection reset")
			}
			return answerScopeExec(fake, state, cmd)
		}
		live, err := p.ObserveLivenessWithError(name, []string{"other"})
		if !errors.Is(err, runtime.ErrRuntimeUnavailable) || !live.Running || live.Alive {
			t.Fatalf("ObserveLivenessWithError = %+v, %v; want running, not alive, ErrRuntimeUnavailable", live, err)
		}
	})
}

// A session that dies while the scope is open is seen as soon as its reads
// stop being served: the positive capture is dropped by every mutating call
// and by the fresh-read fallback runtime.ObserveLivenessSince.
func TestObservationScopeInvalidation(t *testing.T) {
	const name = "worker"
	mutations := map[string]func(sp runtime.Provider){
		"SetMeta":    func(sp runtime.Provider) { _ = sp.SetMeta(name, "K", "v") },
		"RemoveMeta": func(sp runtime.Provider) { _ = sp.RemoveMeta(name, "K") },
		"Nudge":      func(sp runtime.Provider) { _ = sp.Nudge(name, runtime.TextContent("hi")) },
		"SendKeys":   func(sp runtime.Provider) { _ = sp.SendKeys(name, "Enter") },
		"Interrupt":  func(sp runtime.Provider) { _ = sp.Interrupt(name) },
		"Stop":       func(sp runtime.Provider) { _ = sp.Stop(name) },
		"Clear":      func(sp runtime.Provider) { _ = sp.ClearScrollback(name) },
		"ObserveLivenessSince": func(sp runtime.Provider) {
			_, _ = runtime.ObserveLivenessSince(sp, name, nil, time.Now())
		},
	}
	stacks := map[string]func(p *Provider) runtime.Provider{
		"raw": func(p *Provider) runtime.Provider { return p },
		"seam-backed": func(p *Provider) runtime.Provider {
			return &seamBackedProvider{Provider: runtime.NewProviderFromSeams(p.Seams()), raw: p}
		},
	}
	for stackLabel, stack := range stacks {
		for label, mutate := range mutations {
			t.Run(stackLabel+"/"+label, func(t *testing.T) {
				state := awakeSession()
				p, _ := newScopeFixture(t, name, state)
				sp := stack(p)
				defer runtime.OpenObservationScope(sp)()
				if !sp.IsRunning(name) {
					t.Fatal("IsRunning = false before the change")
				}
				state.hasSession = false
				if !sp.IsRunning(name) {
					t.Fatal("IsRunning before the change should still answer from the capture")
				}
				mutate(sp)
				if sp.IsRunning(name) {
					t.Fatalf("IsRunning after %s = true, want the dead session seen", label)
				}
			})
		}
	}
}

func TestObservationScopeSetMetaReadsBack(t *testing.T) {
	const name = "worker"
	state := awakeSession()
	p, fake := newScopeFixture(t, name, state)
	fake.execFunc = func(_ string, cmd []string) (string, error) {
		if len(cmd) >= 5 && cmd[0] == "tmux" && cmd[1] == "set-environment" {
			state.env[cmd[len(cmd)-2]] = cmd[len(cmd)-1]
			return "", nil
		}
		return answerScopeExec(fake, state, cmd)
	}
	defer p.OpenObservationScope()()
	if v, _ := p.GetMeta(name, "GC_DRAIN_ACK"); v != "" {
		t.Fatalf("GetMeta before SetMeta = %q, want empty", v)
	}
	if err := p.SetMeta(name, "GC_DRAIN_ACK", "1"); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if v, _ := p.GetMeta(name, "GC_DRAIN_ACK"); v != "1" {
		t.Fatalf("GetMeta after SetMeta = %q, want 1", v)
	}
}

func TestObservationScopeLifetime(t *testing.T) {
	const name = "worker"
	t.Run("closed scope reads direct", func(t *testing.T) {
		p, fake := newScopeFixture(t, name, awakeSession())
		p.OpenObservationScope()()
		from := len(fake.calls)
		p.IsRunning(name)
		p.IsRunning(name)
		if lists, execs := remoteCalls(fake, from); lists != 2 || execs != 2 {
			t.Fatalf("after close: %d lists, %d execs, want 2 and 2 (direct reads)", lists, execs)
		}
	})
	t.Run("nested scopes share one capture until the outer closes", func(t *testing.T) {
		state := awakeSession()
		p, fake := newScopeFixture(t, name, state)
		closeOuter := p.OpenObservationScope()
		closeInner := p.OpenObservationScope()
		from := len(fake.calls)
		p.IsRunning(name)
		closeInner()
		closeInner() // idempotent
		p.IsRunning(name)
		if lists, execs := remoteCalls(fake, from); lists != 1 || execs != 1 {
			t.Fatalf("nested: %d lists, %d execs, want 1 and 1", lists, execs)
		}
		closeOuter()
		state.hasSession = false
		if p.IsRunning(name) {
			t.Fatal("IsRunning after the outer close answered from the closed scope")
		}
	})
	t.Run("a capture is served at most observationScopeMaxAge", func(t *testing.T) {
		state := awakeSession()
		p, _ := newScopeFixture(t, name, state)
		now := time.Unix(1_700_000_000, 0)
		p.now = func() time.Time { return now }
		defer p.OpenObservationScope()()
		p.IsRunning(name)
		state.hasSession = false
		now = now.Add(observationScopeMaxAge - time.Second)
		if !p.IsRunning(name) {
			t.Fatal("capture within max age not served")
		}
		now = now.Add(2 * time.Second)
		if p.IsRunning(name) {
			t.Fatal("capture past max age still served")
		}
	})
	t.Run("a capture in flight across a forget is not stored", func(t *testing.T) {
		state := awakeSession()
		p, fake := newScopeFixture(t, name, state)
		defer p.OpenObservationScope()()
		fake.execFunc = func(_ string, cmd []string) (string, error) {
			if strings.Join(cmd, " ") == "sh -s" {
				p.ForgetObservation(name) // a SetMeta landing mid-capture
			}
			return answerScopeExec(fake, state, cmd)
		}
		p.IsRunning(name)
		from := len(fake.calls)
		p.IsRunning(name)
		if lists, _ := remoteCalls(fake, from); lists != 1 {
			t.Fatalf("the capture taken across a forget was served (%d lists, want a fresh capture)", lists)
		}
	})
}

// An identity key that neither the pod spec nor the tmux environment holds
// reads through the direct path, which reports it as the direct read does.
func TestObservationScopeIdentityFallback(t *testing.T) {
	const name = "worker"
	state := awakeSession()
	p, fake := newScopeFixture(t, name, state)
	defer p.OpenObservationScope()()
	p.IsRunning(name)
	from := len(fake.calls)
	got, err := p.GetMeta(name, "GC_INSTANCE_TOKEN")
	directLists, _ := remoteCalls(fake, from)
	if directLists != 1 {
		t.Fatalf("absent identity key made %d lists, want the direct read", directLists)
	}
	if got != "" || !errors.Is(err, runtime.ErrRuntimeUnavailable) {
		t.Fatalf("GetMeta absent identity = %q, %v; want the direct read's unavailable error", got, err)
	}
}

func TestParseObservation(t *testing.T) {
	good := renderScopeScript(awakeSession(), observationScript([]string{"claude", "absent"}))
	if obs, ok := parseObservation(good, []string{"claude", "absent"}); !ok || obs.pgrep["claude"] != 0 || obs.pgrep["absent"] != 1 {
		t.Fatalf("parseObservation(good) = %+v, %v", obs, ok)
	}
	for label, out := range map[string]string{
		"no end marker":        strings.TrimSuffix(good, observeMarker+"end 0\n"),
		"missing pgrep":        renderScopeScript(awakeSession(), observationScript([]string{"claude"})),
		"has-session non-zero": renderScopeScript(&scopeSession{procs: map[string]bool{}}, observationScript([]string{"claude", "absent"})),
		"bad code":             strings.Replace(good, observeMarker+"attached 0", observeMarker+"attached x", 1),
		"empty":                "",
	} {
		if _, ok := parseObservation(out, []string{"claude", "absent"}); ok {
			t.Errorf("parseObservation(%s) accepted", label)
		}
	}
	// A command whose output lacks a trailing newline still ends its section.
	noNL := strings.Replace(good, "0\n\n"+observeMarker+"attached", "0\n"+observeMarker+"attached", 1)
	if obs, ok := parseObservation(noNL, []string{"claude", "absent"}); !ok || strings.TrimSpace(obs.attached.out) != "0" {
		t.Fatalf("parseObservation(noNL) = %+v, %v", obs, ok)
	}
}

// Runs the capture script through a real sh with a stub tmux and the host's
// pgrep: the script's sections parse, a running process is found, and a
// pattern for an absent process does not match the capture's own shell.
func TestObservationScriptUnderSh(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not found")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found")
	}
	dir := t.TempDir()
	tmuxStub := `#!/bin/sh
case "$1" in
has-session) exit 0 ;;
display-message) echo 1 ;;
list-windows) printf '1700000000\n1700000050\n' ;;
show-environment) printf 'GC_PROVIDER=claude\n-GC_DRAIN_ACK\n' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(tmuxStub), 0o755); err != nil {
		t.Fatal(err)
	}
	unique := fmt.Sprintf("gcobs%d", time.Now().UnixNano())
	data, err := os.ReadFile(sleepPath)
	if err != nil {
		t.Fatal(err)
	}
	procPath := filepath.Join(dir, unique)
	if err := os.WriteFile(procPath, data, 0o755); err != nil {
		t.Fatal(err)
	}
	proc := exec.Command(procPath, "30")
	if err := proc.Start(); err != nil {
		t.Fatalf("starting %s: %v", procPath, err)
	}
	t.Cleanup(func() { _ = proc.Process.Kill(); _ = proc.Wait() })

	names := []string{unique + "-absent", unique, "it's quoted"}
	cmd := exec.Command(sh, "-s")
	cmd.Stdin = strings.NewReader(observationScript(names))
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("running the capture script: %v\n%s", err, out)
	}
	obs, ok := parseObservation(string(out), names)
	if !ok {
		t.Fatalf("parseObservation rejected sh's output:\n%s", out)
	}
	if obs.pgrep[unique] != 0 {
		t.Errorf("pgrep %s = %d, want 0 (running)", unique, obs.pgrep[unique])
	}
	if obs.pgrep[unique+"-absent"] == 0 {
		t.Errorf("pgrep for an absent process matched (self-match through the capture's shell?)")
	}
	if obs.pgrep["it's quoted"] == 0 {
		t.Errorf("pgrep for a quoted absent name matched")
	}
	if attached, err := scopedAttached("worker", obs); err != nil || !attached {
		t.Errorf("scopedAttached = %v, %v; want true", attached, err)
	}
	if got := scopedActivity(obs); !got.Equal(time.Unix(1_700_000_050, 0)) {
		t.Errorf("scopedActivity = %v, want the newest window", got)
	}
	if v, _ := scopedMeta(obs, "GC_PROVIDER"); v != "claude" {
		t.Errorf("GC_PROVIDER = %q", v)
	}
	if v, ok := scopedMeta(obs, "GC_DRAIN_ACK"); v != "" || !ok {
		t.Errorf("GC_DRAIN_ACK = %q, %v; want unset", v, ok)
	}
}
