package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	execerr "k8s.io/client-go/util/exec"

	"github.com/gastownhall/gascity/internal/runtime"
)

// hasSessionAlive marks the in-box tmux session as present so IsRunning is true.
func hasSessionAlive(fake *fakeK8sOps, pod string) { //nolint:unparam // pod varies in future tests
	fake.setExecResult(pod, []string{"tmux", "has-session", "-t", tmuxSession}, "", nil)
}

// TestSeamsK8sExecAndOpen proves Place.Exec delegates to execInPod (preserving
// the (output, code, err) contract) and Runtime.Open reflects pod+tmux liveness.
func TestSeamsK8sExecAndOpen(t *testing.T) {
	fake := newFakeK8sOps()
	p := newProviderWithOps(fake)
	addRunningPod(fake, "s", "s")
	hasSessionAlive(fake, "s")
	rt, _ := p.Seams()
	ctx := context.Background()

	place, ok, err := rt.Open(ctx, "s")
	if err != nil || !ok {
		t.Fatalf("Open(live) = %v, %v; want true, nil", ok, err)
	}

	// Real exec over execInPod: stdout + code 0.
	fake.setExecResult("s", []string{"echo", "hi"}, "hi\n", nil)
	res, err := place.Exec(ctx, runtime.ExecRequest{Argv: []string{"echo", "hi"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(res.Output) != "hi\n" || res.Code != 0 {
		t.Fatalf("Exec = %q, code %d; want hi, 0", res.Output, res.Code)
	}

	// A non-zero in-pod exit is the command's own result (code, nil err), with
	// the code extracted from the util/exec.ExitError.
	fake.setExecResult("s", []string{"false"}, "", execerr.CodeExitError{Err: fmt.Errorf("exit 7"), Code: 7})
	res, err = place.Exec(ctx, runtime.ExecRequest{Argv: []string{"false"}})
	if err != nil {
		t.Fatalf("Exec(false) err: %v; want nil (command's own exit)", err)
	}
	if res.Code != 7 {
		t.Fatalf("Exec(false) code = %d; want 7", res.Code)
	}

	// Open on an absent session is (nil,false,nil).
	if pl, ok, err := rt.Open(ctx, "ghost"); pl != nil || ok || err != nil {
		t.Fatalf("Open(absent) = %v, %v, %v; want nil, false, nil", pl, ok, err)
	}
}

// TestSeamsK8sCapabilitiesAndTransport proves the capability split (k8s reports
// activity only) and the transport identity.
func TestSeamsK8sCapabilitiesAndTransport(t *testing.T) {
	rt, tp := newProviderWithOps(newFakeK8sOps()).Seams()

	if caps := rt.Capabilities(); !caps.ReportActivity {
		t.Fatalf("PlaceCapabilities = %+v; want ReportActivity true", caps)
	}
	if tp.Capabilities().ReportAttachment {
		t.Fatal("TransportCapabilities.ReportAttachment should be false for k8s")
	}
	if tp.Name() != "tmux" {
		t.Fatalf("Name = %q; want tmux", tp.Name())
	}
}

// TestSeamsK8sMetaStore proves the MetaStore seam round-trips through the tmux
// session environment (set-environment / show-environment over execInPod).
func TestSeamsK8sMetaStore(t *testing.T) {
	fake := newFakeK8sOps()
	p := newProviderWithOps(fake)
	addRunningPod(fake, "s", "s")
	rt, _ := p.Seams()

	ms, ok := rt.(runtime.MetaStore)
	if !ok {
		t.Fatal("k8s Runtime should implement runtime.MetaStore")
	}
	fake.setExecResult("s", []string{"tmux", "set-environment", "-t", tmuxSession, "k", "v"}, "", nil)
	if err := ms.SetMeta("s", "k", "v"); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	fake.setExecResult("s", []string{"tmux", "show-environment", "-t", tmuxSession, "k"}, "k=v", nil)
	if got, err := ms.GetMeta("s", "k"); err != nil || got != "v" {
		t.Fatalf("GetMeta = %q, %v; want v, nil", got, err)
	}
	// An explicitly-unset key (tmux prints "-KEY") parses to empty.
	fake.setExecResult("s", []string{"tmux", "show-environment", "-t", tmuxSession, "missing"}, "-missing", nil)
	if got, err := ms.GetMeta("s", "missing"); err != nil || got != "" {
		t.Fatalf("GetMeta(unset) = %q, %v; want empty, nil", got, err)
	}
	fake.setExecResult("s", []string{"tmux", "set-environment", "-t", tmuxSession, "-u", "k"}, "", nil)
	if err := ms.RemoveMeta("s", "k"); err != nil {
		t.Fatalf("RemoveMeta: %v", err)
	}
}

// TestSeamsK8sObserve proves Attachment.Observe folds the liveness reads:
// ProcessAlive via pgrep in the pod, Attached false (k8s can't observe it).
func TestSeamsK8sObserve(t *testing.T) {
	fake := newFakeK8sOps()
	p := newProviderWithOps(fake)
	addRunningPod(fake, "s", "s")
	hasSessionAlive(fake, "s")
	rt, tp := p.Seams()
	ctx := context.Background()

	place, ok, err := rt.Open(ctx, "s")
	if err != nil || !ok {
		t.Fatalf("Open: %v, %v", ok, err)
	}
	att, err := tp.Launch(ctx, place, runtime.LaunchSpec{Config: runtime.Config{ProcessNames: []string{"claude"}}})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}

	fake.setExecResult("s", []string{"pgrep", "-f", "claude"}, "1234\n", nil)
	attachedCmd := []string{"tmux", "display-message", "-t", tmuxSession, "-p", "#{session_attached}"}
	fake.setExecResult("s", attachedCmd, "0\n", nil)

	obs, err := att.Observe(ctx, []string{"claude"})
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !obs.ProcessAlive {
		t.Fatal("Observe ProcessAlive = false; want true (pgrep found the process)")
	}
	if obs.Attached {
		t.Fatal("Observe Attached = true; want false (#{session_attached}=0)")
	}

	// And the positive case proves the parse, not just the empty default.
	fake.setExecResult("s", attachedCmd, "1\n", nil)
	if obs, err := att.Observe(ctx, nil); err != nil || !obs.Attached {
		t.Fatalf("Observe after attach = %+v, %v; want Attached true", obs, err)
	}
}

// TestSeamsK8sTransportOpen proves Transport.Open (reconnect) returns a live
// Attachment for a running pod and (nil,false,nil) for a dead one.
func TestSeamsK8sTransportOpen(t *testing.T) {
	fake := newFakeK8sOps()
	p := newProviderWithOps(fake)
	addRunningPod(fake, "s", "s")
	hasSessionAlive(fake, "s")
	rt, tp := p.Seams()
	ctx := context.Background()

	place, _, _ := rt.Open(ctx, "s")
	if att, ok, err := tp.Open(ctx, place, "s"); att == nil || !ok || err != nil {
		t.Fatalf("Transport.Open(live) = %v, %v, %v; want attachment, true, nil", att, ok, err)
	}

	dead := &k8sPlace{p: newProviderWithOps(newFakeK8sOps()), name: "ghost"}
	if att, ok, err := tp.Open(ctx, dead, "ghost"); att != nil || ok || err != nil {
		t.Fatalf("Transport.Open(dead) = %v, %v, %v; want nil, false, nil", att, ok, err)
	}
}

// TestSeamsK8sStageAndTeardown proves Place.Stage delegates to CopyTo
// (best-effort no-op when the pod is absent) and Place.Teardown deletes the pod.
func TestSeamsK8sStageAndTeardown(t *testing.T) {
	fake := newFakeK8sOps()
	p := newProviderWithOps(fake)
	addRunningPod(fake, "s", "s")
	ctx := context.Background()

	// Stage on an absent session no-ops (CopyTo returns nil when no pod).
	ghost := &k8sPlace{p: p, name: "ghost"}
	if err := ghost.Stage(ctx, []runtime.CopyEntry{{Src: "/nope", RelDst: "x"}}); err != nil {
		t.Fatalf("Stage(no pod) = %v; want nil (best-effort)", err)
	}

	// Teardown deletes the pod.
	place := &k8sPlace{p: p, name: "s"}
	if err := place.Teardown(ctx); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if _, exists := fake.pods["s"]; exists {
		t.Fatal("pod still present after Teardown")
	}
	// Prove the mechanism, not just the effect: Teardown went through deletePod.
	deleted := false
	for _, c := range fake.calls {
		if c.method == "deletePod" && c.pod == "s" {
			deleted = true
		}
	}
	if !deleted {
		t.Fatal("Teardown should call deletePod for the session pod")
	}
}

// TestSeamsK8sStopDeletesNonRunningPod is the SEAM-1 carrier guard: Stop through
// the full seam path (adapter + k8s Runtime.Teardown) must delete a pod that
// EXISTS by label but is not Running (Pending/Failed/CrashLoopBackOff). The
// pre-fix gated Stop no-opped here because Open reports not-running, leaking the
// pod + its PVC.
func TestSeamsK8sStopDeletesNonRunningPod(t *testing.T) {
	fake := newFakeK8sOps()
	p := newProviderWithOps(fake)
	addFailedPod(fake, "s", "s") // exists by label, but not Running
	if p.IsRunning("s") {
		t.Fatal("precondition: IsRunning must be false for a Failed pod")
	}

	// Drive Stop through the seams exactly as production does (NewSeamBacked).
	seam := runtime.NewProviderFromSeams(p.Seams())
	if err := seam.Stop("s"); err != nil {
		t.Fatalf("seam Stop: %v", err)
	}

	if _, exists := fake.pods["s"]; exists {
		t.Fatal("non-running pod still present after seam Stop (SEAM-1 leak)")
	}
	deleted := false
	for _, c := range fake.calls {
		if c.method == "deletePod" && c.pod == "s" {
			deleted = true
		}
	}
	if !deleted {
		t.Fatal("seam Stop should call deletePod for the non-running pod")
	}
}

// TestSeamsK8sStopSurfacesTransportFailure is the M3 carrier guard for the
// un-weld lifecycle (Runtime.Teardown → Stop): a transport failure during
// teardown must surface as an error so the seam adapter keeps tracking the
// session, instead of reporting SUCCESS while the pod + its PVC keep running
// untracked (the same rationale ssh.Stop already uses). A genuine Kubernetes
// NotFound stays idempotent (nil) — the session is really gone.
func TestSeamsK8sStopSurfacesTransportFailure(t *testing.T) {
	podGR := schema.GroupResource{Group: "", Resource: "pods"}

	t.Run("listPods transport failure surfaces (unknown state, not gone)", func(t *testing.T) {
		fake := newFakeK8sOps()
		p := newProviderWithOps(fake)
		fake.listErr = errors.New("etcdserver: request timed out")

		seam := runtime.NewProviderFromSeams(p.Seams())
		err := seam.Stop("s")
		if err == nil {
			t.Fatal("seam Stop must surface a pod-list transport failure (unknown state), not swallow it")
		}
		if !errors.Is(err, fake.listErr) {
			t.Fatalf("seam Stop error = %v; want it to wrap the list transport error", err)
		}
	})

	t.Run("deletePod transport failure surfaces and is joined", func(t *testing.T) {
		fake := newFakeK8sOps()
		p := newProviderWithOps(fake)
		addFailedPod(fake, "s", "s") // exists by label, so Stop reaches deletePod
		fake.deleteErr = errors.New("connection refused")

		seam := runtime.NewProviderFromSeams(p.Seams())
		err := seam.Stop("s")
		if err == nil {
			t.Fatal("seam Stop must surface a pod-delete transport failure, not discard it")
		}
		if !errors.Is(err, fake.deleteErr) {
			t.Fatalf("seam Stop error = %v; want it to join the delete transport error", err)
		}
		// The pod is still present because the delete failed — proving the
		// surfaced error matches reality (the pod was NOT torn down).
		if _, exists := fake.pods["s"]; !exists {
			t.Fatal("precondition: a failed deletePod must leave the pod present")
		}
	})

	t.Run("NotFound on delete stays idempotent (nil)", func(t *testing.T) {
		fake := newFakeK8sOps()
		p := newProviderWithOps(fake)
		addFailedPod(fake, "s", "s") // listed by label, then delete races a gone pod
		fake.deleteErr = apierrors.NewNotFound(podGR, "s")

		seam := runtime.NewProviderFromSeams(p.Seams())
		if err := seam.Stop("s"); err != nil {
			t.Fatalf("seam Stop on a genuine NotFound = %v; want nil (idempotent: session gone)", err)
		}
	})
}

// Kills: a listing attestation lost behind the seam-backed provider. Per
// CAPABILITIES A.0 a seam-backed provider has only the optional interfaces its
// cut-over forwards, and production constructs k8s through NewSeamBacked.
func TestCutoverForwardsListingAttestation(t *testing.T) {
	raw := newProviderWithOps(newFakeK8sOps())
	if !runtime.ListRunningAttested(raw) {
		t.Fatal("raw k8s provider does not attest its listing")
	}
	var sp runtime.Provider = &seamBackedProvider{Provider: runtime.NewProviderFromSeams(raw.Seams()), raw: raw}
	if !runtime.ListRunningAttested(sp) {
		t.Fatal("seam-backed k8s provider does not forward its listing attestation")
	}

	// The attestation promises complete-or-err, so a failed pod list must
	// surface as an error on both the raw and the seam-backed listing.
	fake := newFakeK8sOps()
	fake.listErr = errors.New("apiserver unavailable")
	raw = newProviderWithOps(fake)
	sp = &seamBackedProvider{Provider: runtime.NewProviderFromSeams(raw.Seams()), raw: raw}
	for label, lister := range map[string]runtime.Provider{"raw": raw, "seam-backed": sp} {
		names, err := lister.ListRunning("")
		if !errors.Is(err, fake.listErr) {
			t.Errorf("%s ListRunning on a failed pod list = (%q, %v), want the list error", label, names, err)
		}
	}
}

func TestCutoverForwardsErrorBearingLiveness(t *testing.T) {
	t.Run("transient first tmux exec retries to live", func(t *testing.T) {
		fake := newFakeK8sOps()
		raw := newProviderWithOps(fake)
		addRunningPod(fake, "worker", "worker")
		var probes int
		fake.execFunc = func(_ string, cmd []string) (string, error) {
			if len(cmd) == 4 && cmd[0] == "tmux" && cmd[1] == "has-session" {
				probes++
				if probes == 1 {
					return "", errors.New("transient exec transport failure")
				}
			}
			return "", nil
		}
		sp := &seamBackedProvider{Provider: runtime.NewProviderFromSeams(raw.Seams()), raw: raw}

		got, err := runtime.ObserveLivenessWithError(sp, "worker", nil)
		if err != nil || !got.Running || !got.Alive {
			t.Fatalf("seam liveness = (%+v, %v), want live after retry", got, err)
		}
		if probes != 2 {
			t.Fatalf("tmux probes = %d, want 2", probes)
		}
	})

	t.Run("transient pgrep stays unknown through the seam", func(t *testing.T) {
		fake := newFakeK8sOps()
		raw := newProviderWithOps(fake)
		addRunningPod(fake, "worker", "worker")
		fake.execFunc = func(_ string, cmd []string) (string, error) {
			if len(cmd) == 4 && cmd[0] == "tmux" && cmd[1] == "has-session" {
				return "", nil
			}
			if len(cmd) == 3 && cmd[0] == "pgrep" {
				return "", errors.New("transient pgrep transport failure")
			}
			return "", nil
		}
		sp := &seamBackedProvider{Provider: runtime.NewProviderFromSeams(raw.Seams()), raw: raw}

		got, err := runtime.ObserveLivenessWithError(sp, "worker", []string{"codex"})
		if !errors.Is(err, runtime.ErrRuntimeUnavailable) {
			t.Fatalf("seam liveness error = %v, want ErrRuntimeUnavailable", err)
		}
		if got.Alive {
			t.Fatalf("seam liveness = %+v, want the failed process probe preserved", got)
		}
		for _, call := range fake.calls {
			if call.method == "deletePod" {
				t.Fatal("liveness observation deleted the pod after a transient pgrep failure")
			}
		}
	})
}

// blockingExecOps is a fakeK8sOps whose in-pod execs block, the way a pod
// exec through an unreachable API server does, until their context ends: only
// a bound the provider puts on the exec can end the wait. Pod listing and
// deletion stay the fake's own and answer at once.
type blockingExecOps struct {
	*fakeK8sOps
	execs atomic.Int32
}

func (o *blockingExecOps) execInPod(ctx context.Context, _, _ string, _ []string, _ io.Reader) (string, error) {
	o.execs.Add(1)
	<-ctx.Done()
	return "", ctx.Err()
}

// blockedSeamBacked returns the production seam-backed provider over a
// running pod "worker" whose every exec blocks until its context ends.
func blockedSeamBacked() (*seamBackedProvider, *blockingExecOps) {
	ops := &blockingExecOps{fakeK8sOps: newFakeK8sOps()}
	raw := newProviderWithOps(ops)
	addRunningPod(ops.fakeK8sOps, "worker", "worker")
	return &seamBackedProvider{Provider: runtime.NewProviderFromSeams(raw.Seams()), raw: raw}, ops
}

// countCalls counts the fake's recorded calls of method.
func countCalls(fake *fakeK8sOps, method string) int {
	n := 0
	for _, call := range fake.calls {
		if call.method == method {
			n++
		}
	}
	return n
}

// Kills: the seam adapter's attach() IsRunning probes put unbounded execs in
// front of the raw Interrupt's 5s bound (rev 10: op=interrupt timed out at
// 22s). The seam-backed Interrupt is the raw one: one bounded send-keys.
func TestCutoverInterruptReturnsWithinInterruptTimeoutWhenExecBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sp, ops := blockedSeamBacked()
		started := time.Now()
		err := sp.Interrupt("worker")
		elapsed := time.Since(started)
		synctest.Wait()

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Interrupt with a blocked exec = %v, want it to wrap context.DeadlineExceeded", err)
		}
		if elapsed != interruptTimeout {
			t.Errorf("Interrupt returned after %s, want %s", elapsed, interruptTimeout)
		}
		if got := ops.execs.Load(); got != 1 {
			t.Errorf("Interrupt made %d execs, want 1 (the send-keys)", got)
		}
		if got := countCalls(ops.fakeK8sOps, "listPods"); got != 1 {
			t.Errorf("Interrupt listed pods %d times, want 1", got)
		}
	})
}

// Kills: the seam Stop's Open/Open IsRunning probes, two execs before the pod
// delete (rev 10: op=stop timed out at 30s; the pod went only when the
// abandoned stop goroutine got there). Stop is one list and the deletes.
func TestCutoverStopDeletesThePodWithoutAnyExec(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sp, ops := blockedSeamBacked()
		started := time.Now()
		err := sp.Stop("worker")
		elapsed := time.Since(started)

		if err != nil {
			t.Fatalf("Stop = %v, want nil", err)
		}
		if elapsed != 0 {
			t.Errorf("Stop returned after %s, want at once (no exec in its path)", elapsed)
		}
		if got := ops.execs.Load(); got != 0 {
			t.Errorf("Stop made %d execs, want 0", got)
		}
		if got := countCalls(ops.fakeK8sOps, "listPods"); got != 1 {
			t.Errorf("Stop listed pods %d times, want 1", got)
		}
		if got := deletedPods(ops.fakeK8sOps); len(got) != 1 || got[0] != "worker" {
			t.Errorf("Stop deleted pods %q, want [worker]", got)
		}
	})
}

// Kills: unbounded attachment and activity reads on the seam-backed leg
// (rev 10: ObserveRuntimeForInfo took ~28s against its 10s bound, and the
// start op ended commit_unavailable). Each read now gives up at
// livenessObservationTimeout and says it could not tell.
func TestCutoverObservationReadsReturnWithinLivenessTimeoutWhenExecBlocks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		read  func(*seamBackedProvider) error
		execs int32
	}{
		{name: "IsAttachedWithError", execs: 1, read: func(sp *seamBackedProvider) error {
			attached, err := runtime.IsAttachedWithError(sp, "worker")
			if attached {
				t.Error("IsAttachedWithError with a blocked exec reported attached")
			}
			if err != nil && !runtime.AttachProbeHolds(attached, err) {
				t.Errorf("IsAttachedWithError error %v does not hold a destructive action", err)
			}
			return err
		}},
		{name: "GetLastActivity", execs: 1, read: func(sp *seamBackedProvider) error {
			at, err := sp.GetLastActivity("worker")
			if !at.IsZero() {
				t.Errorf("GetLastActivity with a blocked exec = %v, want zero", at)
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sp, ops := blockedSeamBacked()
				started := time.Now()
				err := tc.read(sp)
				elapsed := time.Since(started)

				if !errors.Is(err, runtime.ErrRuntimeUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("error = %v, want ErrRuntimeUnavailable wrapping context.DeadlineExceeded", err)
				}
				if elapsed != livenessObservationTimeout {
					t.Errorf("returned after %s, want %s", elapsed, livenessObservationTimeout)
				}
				if got := ops.execs.Load(); got != tc.execs {
					t.Errorf("made %d execs, want %d", got, tc.execs)
				}
			})
		})
	}
}

// The boolean probes cannot say "could not tell", so a blocked exec reads as
// false, but never later than livenessObservationTimeout.
func TestBooleanProbesReturnWithinLivenessTimeoutWhenExecBlocks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe func(*seamBackedProvider) bool
	}{
		{name: "seam-backed IsRunning", probe: func(sp *seamBackedProvider) bool { return sp.IsRunning("worker") }},
		{name: "seam-backed IsAttached", probe: func(sp *seamBackedProvider) bool { return sp.IsAttached("worker") }},
		{name: "raw ProcessAlive", probe: func(sp *seamBackedProvider) bool {
			return sp.raw.ProcessAlive("worker", []string{"claude"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sp, _ := blockedSeamBacked()
				started := time.Now()
				got := tc.probe(sp)
				elapsed := time.Since(started)

				if got {
					t.Error("probe with a blocked exec = true, want false")
				}
				if elapsed != livenessObservationTimeout {
					t.Errorf("probe returned after %s, want %s", elapsed, livenessObservationTimeout)
				}
			})
		})
	}
}

// Kills: a regression to the seam path's extra probes. Through the
// seam-backed provider each call is one pod list plus at most one exec.
func TestCutoverCallsGoStraightToTheRawProvider(t *testing.T) {
	attachedCmd := []string{"tmux", "display-message", "-t", tmuxSession, "-p", "#{session_attached}"}
	activityCmd := []string{"tmux", "list-windows", "-t", tmuxSession, "-F", "#{window_activity}"}
	for _, tc := range []struct {
		name         string
		call         func(*seamBackedProvider)
		lists, execs int
	}{
		{name: "IsRunning", lists: 1, execs: 1, call: func(sp *seamBackedProvider) { sp.IsRunning("worker") }},
		{name: "IsAttached", lists: 1, execs: 1, call: func(sp *seamBackedProvider) { sp.IsAttached("worker") }},
		{name: "IsAttachedWithError", lists: 1, execs: 1, call: func(sp *seamBackedProvider) {
			_, _ = sp.IsAttachedWithError("worker")
		}},
		{name: "GetLastActivity", lists: 1, execs: 1, call: func(sp *seamBackedProvider) {
			_, _ = sp.GetLastActivity("worker")
		}},
		{name: "Interrupt", lists: 1, execs: 1, call: func(sp *seamBackedProvider) { _ = sp.Interrupt("worker") }},
		{name: "Stop", lists: 1, execs: 0, call: func(sp *seamBackedProvider) { _ = sp.Stop("worker") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeK8sOps()
			raw := newProviderWithOps(fake)
			addRunningPod(fake, "worker", "worker")
			hasSessionAlive(fake, "worker")
			fake.setExecResult("worker", attachedCmd, "1\n", nil)
			fake.setExecResult("worker", activityCmd, "1709300000\n", nil)
			sp := &seamBackedProvider{Provider: runtime.NewProviderFromSeams(raw.Seams()), raw: raw}

			tc.call(sp)

			if got := countCalls(fake, "listPods"); got != tc.lists {
				t.Errorf("pod lists = %d, want %d", got, tc.lists)
			}
			if got := countCalls(fake, "execInPod"); got != tc.execs {
				t.Errorf("execs = %d, want %d", got, tc.execs)
			}
		})
	}
}

// IsAttachedWithError follows the runtime contract: attached or not, the
// session is gone (ErrSessionNotFound), or the probe could not answer
// (ErrRuntimeUnavailable). IsAttached is its boolean fold.
func TestIsAttachedWithErrorClassifiesAnswers(t *testing.T) {
	attachedCmd := []string{"tmux", "display-message", "-t", tmuxSession, "-p", "#{session_attached}"}
	for _, tc := range []struct {
		name      string
		noPod     bool
		listErr   error
		out       string
		execErr   error
		attached  bool
		is        error
		wantBool  bool
		wantNoErr bool
	}{
		{name: "one client", out: "1\n", attached: true, wantBool: true, wantNoErr: true},
		{name: "two clients", out: "2\n", attached: true, wantBool: true, wantNoErr: true},
		{name: "no client", out: "0\n", wantNoErr: true},
		{name: "no running pod", noPod: true, is: runtime.ErrSessionNotFound},
		{name: "tmux has no session", execErr: execerr.CodeExitError{Err: errors.New("can't find session: main"), Code: 1}, is: runtime.ErrSessionNotFound},
		{name: "empty answer", out: "\n", is: runtime.ErrSessionNotFound},
		{name: "pod list fails", listErr: errors.New("apiserver unavailable"), is: runtime.ErrRuntimeUnavailable},
		{name: "exec transport fails", execErr: errors.New("stream error: connection reset"), is: runtime.ErrRuntimeUnavailable},
		{name: "unparseable answer", out: "yes\n", is: runtime.ErrRuntimeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeK8sOps()
			p := newProviderWithOps(fake)
			if !tc.noPod {
				addRunningPod(fake, "worker", "worker")
			}
			fake.listErr = tc.listErr
			fake.setExecResult("worker", attachedCmd, tc.out, tc.execErr)

			attached, err := p.IsAttachedWithError("worker")
			if attached != tc.attached {
				t.Errorf("attached = %v, want %v", attached, tc.attached)
			}
			if tc.wantNoErr && err != nil {
				t.Errorf("err = %v, want nil", err)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("err = %v, want it to wrap %v", err, tc.is)
			}
			if got := p.IsAttached("worker"); got != tc.wantBool {
				t.Errorf("IsAttached = %v, want %v", got, tc.wantBool)
			}
		})
	}
}

// GetLastActivity answers zero for an unknown clock (no pod, no tmux session,
// an unparseable answer), as before, but reports a transport failure as
// ErrRuntimeUnavailable instead of passing a zero time off as an answer.
func TestGetLastActivityReportsTransportFailure(t *testing.T) {
	activityCmd := []string{"tmux", "list-windows", "-t", tmuxSession, "-F", "#{window_activity}"}
	for _, tc := range []struct {
		name    string
		noPod   bool
		listErr error
		out     string
		execErr error
		want    time.Time
		is      error
	}{
		{name: "newest window", out: "1709200000\n1709300000\n", want: time.Unix(1709300000, 0)},
		{name: "no running pod", noPod: true},
		{name: "tmux has no session", execErr: execerr.CodeExitError{Err: errors.New("can't find session: main"), Code: 1}},
		{name: "unparseable answer", out: "soon\n"},
		{name: "pod list fails", listErr: errors.New("apiserver unavailable"), is: runtime.ErrRuntimeUnavailable},
		{name: "exec transport fails", execErr: errors.New("stream error: connection reset"), is: runtime.ErrRuntimeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeK8sOps()
			p := newProviderWithOps(fake)
			if !tc.noPod {
				addRunningPod(fake, "worker", "worker")
			}
			fake.listErr = tc.listErr
			fake.setExecResult("worker", activityCmd, tc.out, tc.execErr)

			got, err := p.GetLastActivity("worker")
			if tc.is == nil && err != nil {
				t.Fatalf("GetLastActivity = (%v, %v), want no error", got, err)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("GetLastActivity error = %v, want it to wrap %v", err, tc.is)
			}
			if !got.Equal(tc.want) {
				t.Errorf("GetLastActivity = %v, want %v", got, tc.want)
			}
		})
	}
}
