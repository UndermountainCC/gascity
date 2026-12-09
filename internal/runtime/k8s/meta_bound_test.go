package k8s

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// blockingListOps is a fakeK8sOps whose pod listings block, the way a list
// through an unreachable API server does, until their context ends.
type blockingListOps struct{ *fakeK8sOps }

func (o *blockingListOps) listPods(ctx context.Context, _, _ string) ([]corev1.Pod, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Kills: GetMeta, SetMeta, RemoveMeta and Peek ran their pod exec under
// context.Background(), so one exec through a stalled API server held the
// reconcile tick that asked (drain-ack and restart-request reads run every
// tick) for good. Each now returns its best-effort answer at the observation
// bound.
func TestMetaOpsReturnAtObservationBoundWhenExecBlocks(t *testing.T) {
	for _, op := range []struct {
		name string
		call func(p *Provider) error
	}{
		{name: "GetMeta", call: func(p *Provider) error {
			val, err := p.GetMeta("worker", "GC_DRAIN_ACK")
			if val != "" {
				return errors.New("GetMeta returned a value from a blocked exec")
			}
			return err
		}},
		{name: "SetMeta", call: func(p *Provider) error { return p.SetMeta("worker", "GC_DRAIN_ACK", "1") }},
		{name: "RemoveMeta", call: func(p *Provider) error { return p.RemoveMeta("worker", "GC_DRAIN_ACK") }},
		{name: "Peek", call: func(p *Provider) error {
			out, err := p.Peek("worker", 20)
			if out != "" {
				return errors.New("Peek returned output from a blocked exec")
			}
			return err
		}},
	} {
		t.Run(op.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ops := &blockingExecOps{fakeK8sOps: newFakeK8sOps()}
				p := newProviderWithOps(ops)
				addRunningPod(ops.fakeK8sOps, "worker", "worker")

				started := time.Now()
				err := op.call(p)
				elapsed := time.Since(started)
				synctest.Wait()

				if err != nil {
					t.Errorf("%s with a blocked exec = %v, want its best-effort nil", op.name, err)
				}
				if elapsed != livenessObservationTimeout {
					t.Errorf("%s returned after %s, want the observation bound %s", op.name, elapsed, livenessObservationTimeout)
				}
				if got := ops.execs.Load(); got != 1 {
					t.Errorf("%s made %d execs, want 1", op.name, got)
				}
			})
		})
	}
}

// Kills: ListRunning listed pods under context.Background(), so a list
// through a stalled API server never returned.
func TestListRunningReturnsAtObservationBoundWhenListBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newProviderWithOps(&blockingListOps{fakeK8sOps: newFakeK8sOps()})

		started := time.Now()
		names, err := p.ListRunning("")
		elapsed := time.Since(started)
		synctest.Wait()

		if !errors.Is(err, context.DeadlineExceeded) || names != nil {
			t.Errorf("ListRunning with a blocked list = (%v, %v), want (nil, context.DeadlineExceeded)", names, err)
		}
		if elapsed != livenessObservationTimeout {
			t.Errorf("ListRunning returned after %s, want the observation bound %s", elapsed, livenessObservationTimeout)
		}
	})
}

// The bound leaves answering ops unchanged: a pod that answers at once still
// gets its value read and written.
func TestMetaOpsAnswerWithinBound(t *testing.T) {
	ops := newFakeK8sOps()
	p := newProviderWithOps(ops)
	addRunningPod(ops, "worker", "worker")
	ops.execOutput[execKey("worker", []string{"tmux", "show-environment", "-t", tmuxSession, "GC_DRAIN_ACK"})] = "GC_DRAIN_ACK=1\n"

	if got, err := p.GetMeta("worker", "GC_DRAIN_ACK"); err != nil || got != "1" {
		t.Fatalf("GetMeta = (%q, %v), want (\"1\", nil)", got, err)
	}
	if err := p.SetMeta("worker", "GC_RESTART_REQUESTED", "1"); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if err := p.RemoveMeta("worker", "GC_RESTART_REQUESTED"); err != nil {
		t.Fatalf("RemoveMeta: %v", err)
	}
	if got := countCalls(ops, "execInPod"); got != 3 {
		t.Fatalf("execs = %d, want 3 (show, set, unset)", got)
	}
}
