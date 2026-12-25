package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/worker"
)

// Only a --work nudge that a non-claude session has to queue is a work notice:
// claude's nudges are queued only around a turn or a prompt and stay as they
// were.
func TestQueuesAsWorkNotice(t *testing.T) {
	cases := map[string]struct {
		family      string
		work        bool
		sessionID   string
		undelivered worker.NudgeUndeliveredReason
		want        bool
	}{
		"queued provider":           {"codex", true, "s1", worker.NudgeUndeliveredProviderUnsupported, true},
		"queued provider at prompt": {"codex", true, "s1", worker.NudgeUndeliveredPendingInteraction, true},
		"not a work nudge":          {"codex", false, "s1", worker.NudgeUndeliveredProviderUnsupported, false},
		"no session to fence":       {"codex", true, "", worker.NudgeUndeliveredProviderUnsupported, false},
		"claude busy":               {"claude", true, "s1", worker.NudgeUndeliveredNoIdleBoundary, false},
		"claude at prompt":          {"claude", true, "s1", worker.NudgeUndeliveredPendingInteraction, false},
		"claude dead pane":          {"claude", true, "s1", worker.NudgeUndeliveredAgentDead, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			target := nudgeTarget{
				workNotice: tc.work,
				sessionID:  tc.sessionID,
				resolved:   &config.ResolvedProvider{BuiltinAncestor: tc.family},
			}
			if got := queuesAsWorkNotice(target, tc.undelivered); got != tc.want {
				t.Fatalf("queuesAsWorkNotice = %v, want %v", got, tc.want)
			}
		})
	}
}
