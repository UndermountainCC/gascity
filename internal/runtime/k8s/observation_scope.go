package k8s

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	execerr "k8s.io/client-go/util/exec"

	"github.com/gastownhall/gascity/internal/runtime"
)

// This file implements [runtime.ObservationScopeProvider] for the k8s
// provider. Every observation read of a remote session costs a pod list and a
// pod exec through the API server, about 3 s over a WAN link, and one
// reconcile tick reads the same awake session a dozen times (liveness,
// attachment, activity, several metadata keys), serially. While the controller
// holds a scope open for its tick, the first read of a session takes one
// capture, a pod list plus ONE exec of a small script, and the session's other
// reads in that scope answer from it.
//
// Only a positive capture is served: a Running, non-terminating pod whose
// agent container is not known to be down and whose tmux session answered
// has-session. Anything else (no running pod, a dead tmux session, a failed
// list or exec, an unparseable answer) marks the session so its reads go
// straight to the direct per-read paths, which keep their own error and
// absence semantics; a scope never answers "stopped" or "could not tell".
//
// The scope serves, for a session with a positive capture: IsRunning,
// ObserveLivenessWithError, IsAttachedWithError, GetLastActivity and GetMeta.
// Every method that changes a session (Start, Stop, Relaunch, Interrupt,
// Nudge, SendKeys, SetMeta, RemoveMeta, ClearScrollback) drops its capture.
// The poke ledger's activity reads stay direct.

// observationScopeMaxAge bounds how long an open scope serves one capture, so
// a scope left open (a tick that never ends) cannot serve a session's state
// forever. It is above the time a reconcile tick may take (60 s).
const observationScopeMaxAge = 60 * time.Second

// observeMarker prefixes the lines that close each section of the capture
// script's output.
const observeMarker = "@@gc-observe "

// observationScope is the k8s provider's scope state. The zero value is a
// closed scope.
type observationScope struct {
	mu    sync.Mutex
	depth int
	// epoch advances whenever the last scope closes, so a capture that was in
	// flight across the close is not stored.
	epoch uint64
	// forgets counts ForgetObservation calls per name within the open
	// scope, so a capture taken before a change is not stored after it.
	forgets map[string]uint64
	byName  map[string]*podObservation
	// processNames remembers the agent process names liveness reads asked for
	// per session, so the next capture runs their pgrep in the same exec.
	processNames map[string][]string
}

// podObservation is one capture of a session. usable is false when the
// capture found no positive answer; such an entry only routes the session's
// reads in this scope to the direct paths, without another capture.
type podObservation struct {
	at       time.Time
	usable   bool
	pod      *corev1.Pod
	attached observedSection
	activity observedSection
	envCode  int
	env      map[string]string
	envUnset map[string]bool
	// pgrep holds pgrep -f's exit code per process name.
	pgrep map[string]int
}

// observedSection is one command's standard output and exit code.
type observedSection struct {
	out  string
	code int
}

// OpenObservationScope implements [runtime.ObservationScopeProvider].
func (p *Provider) OpenObservationScope() (closeScope func()) {
	s := &p.scope
	s.mu.Lock()
	s.depth++
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.depth--
			if s.depth == 0 {
				s.epoch++
				s.byName = nil
				s.forgets = nil
			}
		})
	}
}

// ForgetObservation implements [runtime.ObservationScopeProvider].
func (p *Provider) ForgetObservation(name string) {
	s := &p.scope
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.depth == 0 {
		return
	}
	delete(s.byName, name)
	if s.forgets == nil {
		s.forgets = make(map[string]uint64)
	}
	s.forgets[name]++
}

// forgetSession drops name's capture and its remembered process names: the
// session is gone.
func (p *Provider) forgetSession(name string) {
	p.ForgetObservation(name)
	s := &p.scope
	s.mu.Lock()
	delete(s.processNames, name)
	s.mu.Unlock()
}

// rememberProcessNames records the process names a liveness read of name
// asked for, so the session's next capture includes their pgrep.
func (p *Provider) rememberProcessNames(name string, processNames []string) {
	names := nonEmptyNames(processNames)
	if len(names) == 0 {
		return
	}
	s := &p.scope
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.processNames == nil {
		s.processNames = make(map[string][]string)
	}
	s.processNames[name] = names
}

// scopedObservation returns name's positive capture in the open scope, taking
// one when the scope holds none, and false when no scope is open or the
// session has no positive capture (its reads then go direct).
func (p *Provider) scopedObservation(name string) (*podObservation, bool) {
	s := &p.scope
	s.mu.Lock()
	if s.depth == 0 {
		s.mu.Unlock()
		return nil, false
	}
	if obs, ok := s.byName[name]; ok && p.clock().Sub(obs.at) < observationScopeMaxAge {
		s.mu.Unlock()
		return obs, obs.usable
	}
	epoch, forgets := s.epoch, s.forgets[name]
	processNames := append([]string(nil), s.processNames[name]...)
	s.mu.Unlock()

	obs := p.captureObservation(name, processNames)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.depth > 0 && s.epoch == epoch && s.forgets[name] == forgets {
		if s.byName == nil {
			s.byName = make(map[string]*podObservation)
		}
		s.byName[name] = obs
	}
	return obs, obs.usable
}

// captureObservation takes one capture of name: a pod list and, for a running
// pod, one exec of the observation script.
func (p *Provider) captureObservation(name string, processNames []string) *podObservation {
	ctx, cancel := observationContext()
	defer cancel()
	obs := p.captureObservationIn(ctx, name, processNames)
	obs.at = p.clock()
	return obs
}

func (p *Provider) captureObservationIn(ctx context.Context, name string, processNames []string) *podObservation {
	pods, err := p.ops.listPods(ctx, "gc-session="+SanitizeLabel(name), "")
	if err != nil {
		return &podObservation{}
	}
	pod := firstRunningPod(pods)
	if pod == nil {
		return &podObservation{}
	}
	if running, known := agentContainerRunning(pod); known && !running {
		return &podObservation{}
	}
	out, err := p.ops.execInPod(ctx, pod.Name, AgentContainer, observationScriptArgv,
		strings.NewReader(observationScript(processNames)))
	if err != nil {
		return &podObservation{}
	}
	obs, ok := parseObservation(out, processNames)
	if !ok {
		return &podObservation{}
	}
	obs.pod = pod.DeepCopy()
	return obs
}

// observationScriptArgv runs the capture script, which is sent on standard
// input: the shell's command line then carries no process name, so a pgrep -f
// pattern cannot match the capture's own shell.
var observationScriptArgv = []string{"sh", "-s"}

// observationScript is the capture script for the in-pod tmux session and
// process names. Each command's output is followed by a marker line carrying
// its exit code; the last line marks a complete run.
func observationScript(processNames []string) string {
	var b strings.Builder
	section := func(label, cmd string) {
		fmt.Fprintf(&b, "%s </dev/null; rc=$?; echo; echo \"%s%s $rc\"\n", cmd, observeMarker, label)
	}
	target := shellQuote(tmuxSession)
	section("has-session", "tmux has-session -t "+target+" >/dev/null 2>&1")
	section("attached", "tmux display-message -t "+target+" -p '#{session_attached}' 2>/dev/null")
	section("activity", "tmux list-windows -t "+target+" -F '#{window_activity}' 2>/dev/null")
	section("env", "tmux show-environment -t "+target+" 2>/dev/null")
	for _, processName := range processNames {
		section("pgrep", "pgrep -f "+shellQuote(processName)+" >/dev/null 2>&1")
	}
	fmt.Fprintf(&b, "echo \"%send 0\"\n", observeMarker)
	return b.String()
}

// shellQuote quotes s as one POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// parseObservation reads the capture script's output. It answers false
// unless every section and the end marker arrived and tmux has-session
// exited 0: only then is the capture positive.
func parseObservation(out string, processNames []string) (*podObservation, bool) {
	type section struct {
		label string
		out   string
		code  int
	}
	var (
		sections []section
		body     []string
		ended    bool
	)
	for _, line := range strings.Split(out, "\n") {
		idx := strings.Index(line, observeMarker)
		if idx < 0 {
			body = append(body, line)
			continue
		}
		if idx > 0 {
			body = append(body, line[:idx])
		}
		fields := strings.Fields(strings.TrimPrefix(line[idx:], observeMarker))
		if len(fields) != 2 {
			return nil, false
		}
		code, err := strconv.Atoi(fields[1])
		if err != nil {
			return nil, false
		}
		if fields[0] == "end" {
			ended = true
			break
		}
		// The script prints a newline before each marker, so a command whose
		// output lacks a trailing newline still ends its own line.
		if n := len(body); n > 0 && body[n-1] == "" {
			body = body[:n-1]
		}
		sections = append(sections, section{label: fields[0], out: strings.Join(body, "\n"), code: code})
		body = nil
	}
	want := append([]string{"has-session", "attached", "activity", "env"}, repeat("pgrep", len(processNames))...)
	if !ended || len(sections) != len(want) {
		return nil, false
	}
	for i, s := range sections {
		if s.label != want[i] {
			return nil, false
		}
	}
	if sections[0].code != 0 {
		return nil, false
	}
	obs := &podObservation{
		usable:   true,
		attached: observedSection{out: sections[1].out, code: sections[1].code},
		activity: observedSection{out: sections[2].out, code: sections[2].code},
		envCode:  sections[3].code,
		env:      make(map[string]string),
		envUnset: make(map[string]bool),
		pgrep:    make(map[string]int, len(processNames)),
	}
	if obs.envCode == 0 {
		for _, line := range strings.Split(sections[3].out, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "-") {
				obs.envUnset[strings.TrimPrefix(line, "-")] = true
				continue
			}
			if key, value, ok := strings.Cut(line, "="); ok {
				obs.env[key] = value
			}
		}
	}
	for i, processName := range processNames {
		obs.pgrep[processName] = sections[4+i].code
	}
	return obs, true
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// nonEmptyNames returns the non-blank names, in order.
func nonEmptyNames(names []string) []string {
	var out []string
	for _, name := range names {
		if strings.TrimSpace(name) != "" {
			out = append(out, name)
		}
	}
	return out
}

// scopedLiveness answers ObserveLivenessWithError from obs, a positive
// capture: the pod runs and its tmux session is alive. A process name the
// capture did not cover is read with its own pgrep exec, as the direct path
// reads it, and added to obs.
func (p *Provider) scopedLiveness(name string, obs *podObservation, processNames []string) (runtime.Liveness, error) {
	names := nonEmptyNames(processNames)
	if len(names) == 0 {
		return runtime.Liveness{Running: true, Alive: true}, nil
	}
	for _, processName := range names {
		code, ok := p.scopedPgrep(obs, processName)
		if !ok {
			ctx, cancel := observationContext()
			_, err := p.ops.execInPod(ctx, obs.pod.Name, AgentContainer, []string{"pgrep", "-f", processName}, nil)
			cancel()
			if err != nil {
				var exitErr execerr.ExitError
				if !errors.As(err, &exitErr) || !exitErr.Exited() {
					return runtime.Liveness{Running: true}, fmt.Errorf("observing k8s session %q process %q: %w: %w", name, processName, runtime.ErrRuntimeUnavailable, err)
				}
				code = exitErr.ExitStatus()
				if code == 0 {
					code = 1
				}
			}
			p.recordScopedPgrep(obs, processName, code)
		}
		if code == 0 {
			return runtime.Liveness{Running: true, Alive: true}, nil
		}
	}
	return runtime.Liveness{Running: true}, nil
}

func (p *Provider) scopedPgrep(obs *podObservation, processName string) (int, bool) {
	p.scope.mu.Lock()
	defer p.scope.mu.Unlock()
	code, ok := obs.pgrep[processName]
	return code, ok
}

func (p *Provider) recordScopedPgrep(obs *podObservation, processName string, code int) {
	p.scope.mu.Lock()
	defer p.scope.mu.Unlock()
	obs.pgrep[processName] = code
}

// scopedAttached answers IsAttachedWithError from obs as the direct probe
// reads its tmux display-message answer.
func scopedAttached(name string, obs *podObservation) (bool, error) {
	if obs.attached.code != 0 {
		return false, fmt.Errorf("k8s is-attached %q: %w: tmux display-message exited %d", name, runtime.ErrSessionNotFound, obs.attached.code)
	}
	return parseSessionAttached(name, obs.attached.out)
}

// parseSessionAttached reads tmux's #{session_attached} answer for name.
func parseSessionAttached(name, output string) (bool, error) {
	count := strings.TrimSpace(output)
	if count == "" {
		// tmux answers a missing target with an empty line on some versions.
		return false, fmt.Errorf("%w: k8s session %q: tmux reported no session", runtime.ErrSessionNotFound, name)
	}
	clients, err := strconv.Atoi(count)
	if err != nil {
		return false, fmt.Errorf("%w: k8s session %q: unexpected #{session_attached} %q", runtime.ErrRuntimeUnavailable, name, count)
	}
	return clients > 0, nil
}

// scopedActivity answers the raw activity read from obs as readActivity
// reads its tmux list-windows answer: an unknown clock is zero.
func scopedActivity(obs *podObservation) time.Time {
	if obs.activity.code != 0 {
		return time.Time{}
	}
	secs, err := runtime.LatestTmuxWindowActivity(obs.activity.out)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(secs, 0)
}

// scopedMeta answers GetMeta for key from obs, as the direct read answers
// from the same pod. ok is false when obs cannot answer as the direct read
// would: an identity key whose spec value cannot be read, or that neither the
// pod spec nor the tmux environment carries (the direct read reports both
// unavailable).
func scopedMeta(obs *podObservation, key string) (value string, ok bool) {
	if isPodIdentityKey(key) {
		specValue, found, specErr := podSpecIdentityValue(obs.pod, key)
		if specErr != nil {
			return "", false
		}
		if found && specValue != "" {
			return specValue, true
		}
		if obs.envCode != 0 {
			return "", false
		}
		if v, set := obs.env[key]; set {
			return v, true
		}
		return "", obs.envUnset[key]
	}
	// A key tmux does not hold, or a failed show-environment, reads empty,
	// as the direct read's failed exec does.
	return obs.env[key], true
}
