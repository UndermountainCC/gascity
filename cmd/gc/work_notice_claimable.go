package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/itchyny/gojq"

	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/readywork"
	"github.com/gastownhall/gascity/internal/session"
)

// A work notice that names its bead is delivered only while that bead can be
// claimed: gc ready lists it, the pack's work_hold finds it free, and no other
// seat holds it. These are the tests the sender applied before it asked for the
// notice, so delivery never announces work the sender would not.

// workNoticeRetryAfter is how long a work notice whose bead could not be read
// waits before it is claimed again. Its TTL bounds the retries: an expired
// notice is announced again by the sender.
const workNoticeRetryAfter = 30 * time.Second

// workNoticeReadyRows reads the ready beads delivery judges work notices
// against: every row `gc ready` lists for the city.
var workNoticeReadyRows = func(cityPath string) ([]readywork.ReadyBead, error) {
	return readCityReadyRows(cityPath, readyFlags{}, io.Discard)
}

// workNoticeHookReadMax bounds the ready read inside a hook. A hook that
// overruns loses its output, and the items claimed with the notice then wait
// out their lease.
const workNoticeHookReadMax = 5 * time.Second

// boundedWorkNoticeReadyRows is workNoticeReadyRows, inside a hook given at
// most workNoticeHookReadMax of the time the hook has left. A read that runs
// over is abandoned and reported as failed.
func boundedWorkNoticeReadyRows(cityPath string) ([]readywork.ReadyBead, error) {
	read := workNoticeReadyRows
	end, inHook := hookWorkEnd()
	if !inHook {
		return read(cityPath)
	}
	limit := min(workNoticeHookReadMax, time.Until(end))
	if limit <= 0 {
		return nil, errors.New("no hook time left for the ready read")
	}
	type answer struct {
		rows []readywork.ReadyBead
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		rows, err := read(cityPath)
		done <- answer{rows, err}
	}()
	select {
	case got := <-done:
		return got.rows, got.err
	case <-time.After(limit):
		return nil, fmt.Errorf("ready read did not finish in %s of the hook's time", limit)
	}
}

// workHoldCode is the pack's work_hold, compiled once.
var workHoldCode = sync.OnceValues(func() (*gojq.Code, error) {
	query, err := gojq.Parse(core.WorkHoldJQ + "\nwork_hold($holds)")
	if err != nil {
		return nil, fmt.Errorf("parsing work_hold.jq: %w", err)
	}
	return gojq.Compile(query, gojq.WithVariables([]string{"$holds"}))
})

// workHold is the pack's verdict on row: "free", "held" or "badhold".
func workHold(row readywork.ReadyBead, holdLabels []string) (string, error) {
	code, err := workHoldCode()
	if err != nil {
		return "", err
	}
	// The script reads the rows gc ready prints; so does this.
	raw, err := json.Marshal(row)
	if err != nil {
		return "", err
	}
	var input any
	if err := json.Unmarshal(raw, &input); err != nil {
		return "", err
	}
	holds := make([]any, 0, len(holdLabels))
	for _, label := range holdLabels {
		holds = append(holds, label)
	}
	out, ok := code.Run(input, holds).Next()
	if !ok {
		return "", fmt.Errorf("work_hold answered nothing for %s", row.ID)
	}
	if err, failed := out.(error); failed {
		return "", fmt.Errorf("work_hold on %s: %w", row.ID, err)
	}
	verdict, _ := out.(string)
	return verdict, nil
}

// workNoticeSeat is every name the notice's session may hold work under. An
// error means the session bead was not read, so the list may be short.
func workNoticeSeat(target nudgeTarget, sessFront *session.Store, item queuedNudge) ([]string, error) {
	seat := append(target.queueKeys(), item.Agent)
	if !sessFront.Backed() || item.SessionID == "" {
		return seat, nil
	}
	info, _, err := sessFront.GetPersistedResponse(item.SessionID)
	if err != nil {
		return seat, err
	}
	seat = append(seat, info.Template)
	return append(seat, session.AssigneeIdentities(info)...), nil
}

// holdBackWorkNotices takes out of items, just claimed for target, the work
// notices whose bead must not be announced now: those it returns under the
// reason to withdraw them, and those whose bead it cannot read, which it sends
// back to the queue for a later pass. The rest is to be delivered.
func holdBackWorkNotices(target nudgeTarget, sessFront *session.Store, items []queuedNudge, warn io.Writer) ([]queuedNudge, map[string][]queuedNudge) {
	if !slices.ContainsFunc(items, func(item queuedNudge) bool { return nudgequeue.IsWorkNotice(item) && item.Work != nil }) {
		return items, nil
	}
	rows, readErr := boundedWorkNoticeReadyRows(target.cityPath)
	kept := make([]queuedNudge, 0, len(items))
	withdrawn := make(map[string][]queuedNudge)
	var unread []string
	for _, item := range items {
		if !nudgequeue.IsWorkNotice(item) || item.Work == nil {
			kept = append(kept, item)
			continue
		}
		reason, err := "", readErr
		if err == nil {
			reason, err = unclaimableWorkReason(target, sessFront, item, rows)
		}
		switch {
		case err != nil:
			if warn != nil {
				fmt.Fprintf(warn, "gc nudge: work notice %s waits: reading its bead %s: %v\n", item.ID, item.Work.BeadID, err) //nolint:errcheck // best-effort
			}
			unread = append(unread, item.ID)
		case reason != "":
			withdrawn[reason] = append(withdrawn[reason], item)
		default:
			kept = append(kept, item)
		}
	}
	if len(unread) > 0 {
		// A new delivery key, so the rest of the batch goes on without it.
		err := repinQueuedNudgeClaims(target.cityPath, unread, newQueuedNudgeBatchID())
		if err == nil {
			err = releaseQueuedNudgeClaimsUntil(target.cityPath, unread, time.Now().Add(workNoticeRetryAfter))
		}
		if err != nil && warn != nil {
			// The claim lease returns them.
			fmt.Fprintf(warn, "gc nudge: returning unread work notices: %v\n", err) //nolint:errcheck // best-effort
		}
	}
	return kept, withdrawn
}

// unclaimableWorkReason is why item's bead must not be announced, or "" when it
// may, judged against rows, the city's ready beads.
func unclaimableWorkReason(target nudgeTarget, sessFront *session.Store, item queuedNudge, rows []readywork.ReadyBead) (string, error) {
	i := slices.IndexFunc(rows, func(row readywork.ReadyBead) bool { return row.ID == item.Work.BeadID })
	if i < 0 {
		return workNotClaimable, nil
	}
	verdict, err := workHold(rows[i], item.Work.HoldLabels)
	if err != nil {
		return "", err
	}
	if verdict != "free" {
		return workNotClaimable, nil
	}
	assignee := strings.TrimSpace(rows[i].Assignee)
	if assignee == "" {
		return "", nil
	}
	seat, err := workNoticeSeat(target, sessFront, item)
	if slices.Contains(seat, assignee) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return workClaimedElsewhere, nil
}

// mergeBlockedQueuedNudges adds more's reasons and items to blocked.
func mergeBlockedQueuedNudges(blocked, more map[string][]queuedNudge) map[string][]queuedNudge {
	if len(blocked) == 0 {
		return more
	}
	for reason, items := range more {
		blocked[reason] = append(blocked[reason], items...)
	}
	return blocked
}
