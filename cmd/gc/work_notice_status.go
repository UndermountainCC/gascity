package main

import (
	"fmt"
	"io"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/storebinding"
)

// The states gc nudge status --notice reports for one nudge.
const (
	// nudgeNoticeQueued: it waits, or is being delivered.
	nudgeNoticeQueued     = "queued"
	nudgeNoticeDelivered  = "delivered"
	nudgeNoticeFailed     = "failed"
	nudgeNoticeExpired    = "expired"
	nudgeNoticeSuperseded = "superseded"
	// nudgeNoticeUnknown: neither the queue nor a shadow bead says.
	nudgeNoticeUnknown = "unknown"
)

// nudgeNoticeStatus is what became of one nudge, asked for by ID.
type nudgeNoticeStatus struct {
	ID    string `json:"id"`
	State string `json:"state"`
	// Reason is why a failed or superseded nudge ended.
	Reason string `json:"reason,omitempty"`
}

// cmdNudgeNoticeStatus reports what became of each nudge in ids. It needs no
// session: the answer is about the nudge.
func cmdNudgeNoticeStatus(ids []string, jsonOutput bool, stdout, stderr io.Writer) int {
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc nudge status: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	notices, err := nudgeNoticeStatuses(cityPath, ids, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "gc nudge status: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	if !jsonOutput {
		for _, notice := range notices {
			fmt.Fprintf(stdout, "%s  state=%s  reason=%s\n", notice.ID, notice.State, notice.Reason) //nolint:errcheck // best-effort stdout
		}
		return 0
	}
	if err := writeCLIJSONLine(stdout, nudgeStatusJSON{
		SchemaVersion: "1",
		Command:       "nudge status",
		CityPath:      cityPath,
		Pending:       []queuedNudge{},
		InFlight:      []queuedNudge{},
		Dead:          []queuedNudge{},
		Notices:       notices,
	}); err != nil {
		fmt.Fprintf(stderr, "gc nudge status: writing JSON: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
}

// nudgeNoticeStatuses answers from the queue, which is the authority, and for
// an item that left it from the item's shadow bead. A queue that cannot be read
// fails; a shadow that cannot be read makes that nudge unknown.
func nudgeNoticeStatuses(cityPath string, ids []string, now time.Time) ([]nudgeNoticeStatus, error) {
	state, err := openNudgeQueue(cityPath, beads.NudgesStore{}).Queue.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("reading the nudge queue: %w", err)
	}
	known := make(map[string]nudgeNoticeStatus)
	for _, items := range [][]queuedNudge{state.Retired, state.Dead} {
		for _, item := range items {
			ended, reason := terminalStateForDeadQueuedNudge(item), item.LastError
			if item.Shadow != nil {
				ended, reason = item.Shadow.State, item.Shadow.Reason
			}
			known[item.ID] = endedNudgeNotice(item.ID, ended, reason)
		}
	}
	for _, item := range state.InFlight {
		known[item.ID] = nudgeNoticeStatus{ID: item.ID, State: nudgeNoticeQueued}
	}
	for _, item := range state.Pending {
		if !item.ExpiresAt.IsZero() && !item.ExpiresAt.After(now) {
			// No claim has dead-lettered it yet, and none will deliver it.
			known[item.ID] = nudgeNoticeStatus{ID: item.ID, State: nudgeNoticeExpired}
			continue
		}
		known[item.ID] = nudgeNoticeStatus{ID: item.ID, State: nudgeNoticeQueued}
	}

	var shadows storebinding.NudgeShadows
	out := make([]nudgeNoticeStatus, 0, len(ids))
	for _, id := range ids {
		status, ok := known[id]
		if !ok {
			if shadows == nil {
				store, err := openNudgeBeadStoreErr(cityPath)
				if err != nil {
					return nil, err
				}
				shadows = nudgeShadows(store)
			}
			shadow, found, err := shadows.FindIncludingTerminal(id)
			status = nudgeNoticeStatus{ID: id, State: nudgeNoticeUnknown}
			if err == nil && found {
				status = endedNudgeNotice(id, shadow.State, shadow.TerminalReason)
			}
		}
		out = append(out, status)
	}
	return out, nil
}

// endedNudgeNotice maps the terminal state code of a nudge that left the queue.
func endedNudgeNotice(id, code, reason string) nudgeNoticeStatus {
	status := nudgeNoticeStatus{ID: id, State: nudgeNoticeUnknown, Reason: reason}
	switch nudgequeue.ClassifyTerminalState(code) {
	case nudgequeue.OutcomeDelivered:
		status.State = nudgeNoticeDelivered
	case nudgequeue.OutcomeSuperseded:
		status.State = nudgeNoticeSuperseded
	case nudgequeue.OutcomeFailed:
		status.State = nudgeNoticeFailed
		if code == nudgeNoticeExpired {
			status.State = nudgeNoticeExpired
		}
	}
	return status
}
