package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// A work notice is a nudge that only says there is work (`gc session nudge
// --work`, the work-nudge orders). A session whose nudges are queued gets one
// for one piece of news: the queue holds at most one per session, the
// controller's own work nudge waits while it does, and a work nudge that
// reaches the session first withdraws it.

// sessionNudgeWorkNotice is `gc session nudge --work`'s report of a notice it
// left in the queue.
type sessionNudgeWorkNotice struct {
	// ID is the notice that now waits for the session.
	ID string `json:"id"`
	// Added is false when a notice was already waiting, so this command's
	// message was not queued.
	Added bool `json:"added"`
	// ExpiresAt is when the notice is given up if it is still undelivered.
	ExpiresAt string `json:"expires_at"`
}

// queuedWorkNoticeError refuses to enqueue a work notice beside live, the one
// already waiting for the same session.
type queuedWorkNoticeError struct{ live queuedNudge }

func (e *queuedWorkNoticeError) Error() string {
	return fmt.Sprintf("work notice %s is already queued for session %s", e.live.ID, e.live.SessionID)
}

// queuesAsWorkNotice reports whether a nudge queued to target because of
// undelivered is queued as a work notice. A claude session's nudges are queued
// only around a turn or a prompt and stay ordinary nudges.
func queuesAsWorkNotice(target nudgeTarget, undelivered worker.NudgeUndeliveredReason) bool {
	if !target.workNotice || target.sessionID == "" {
		return false
	}
	switch undelivered {
	case worker.NudgeUndeliveredProviderUnsupported:
		return true
	case worker.NudgeUndeliveredPendingInteraction:
		return target.providerFamily() != "claude"
	}
	return false
}

// waitingWorkNotice returns the work notice that waits in state for the session.
func waitingWorkNotice(state nudgeQueueState, sessionID, continuationEpoch string, now time.Time) (queuedNudge, bool) {
	waiting := append(append([]queuedNudge(nil), state.Pending...), state.InFlight...)
	return nudgequeue.LiveWorkNotice(waiting, sessionID, continuationEpoch, now)
}

// enqueueWorkNotice queues item as a work notice, unless one already waits for
// its session.
func enqueueWorkNotice(cityPath string, item queuedNudge, ref *nudgequeue.WorkRef) (sessionNudgeWorkNotice, error) {
	item.Work = ref
	item.Reference = &nudgeReference{Kind: nudgequeue.ReferenceKindWorkNotice}
	item.ExpiresAt = item.CreatedAt.Add(nudgequeue.WorkNoticeTTL)
	report := func(notice queuedNudge, added bool) sessionNudgeWorkNotice {
		return sessionNudgeWorkNotice{ID: notice.ID, Added: added, ExpiresAt: notice.ExpiresAt.UTC().Format(time.RFC3339)}
	}
	// Look before enqueue saves a shadow bead it would only roll back. The
	// check under the queue lock decides.
	if state, err := openNudgeQueue(cityPath, beads.NudgesStore{}).Queue.Snapshot(); err == nil {
		if live, ok := waitingWorkNotice(state, item.SessionID, item.ContinuationEpoch, item.CreatedAt); ok {
			return report(live, false), nil
		}
	}
	if err := enqueueQueuedNudge(cityPath, item); err != nil {
		var held *queuedWorkNoticeError
		if !errors.As(err, &held) {
			return sessionNudgeWorkNotice{}, err
		}
		return report(held.live, false), nil
	}
	return report(item, true), nil
}

// queuedWorkNotices reports whether a work notice waits for a session. It reads
// the city's queue on first use, once, without the queue lock. A queue it
// cannot read holds nothing: no delivery can read it either, and holding on it
// would silence the session for as long as it stays unreadable.
func queuedWorkNotices(cityPath string, now time.Time, stdout io.Writer) func(sessionID, continuationEpoch string) bool {
	var state nudgeQueueState
	read := false
	return func(sessionID, continuationEpoch string) bool {
		if !read {
			read = true
			snapshot, err := openNudgeQueue(cityPath, beads.NudgesStore{}).Queue.Snapshot()
			if err != nil {
				fmt.Fprintf(stdout, "unnamed-demand nudge: reading the nudge queue: %v; not holding for queued notices\n", err) //nolint:errcheck // best-effort
			} else {
				state = snapshot
			}
		}
		_, ok := waitingWorkNotice(state, sessionID, strings.TrimSpace(continuationEpoch), now)
		return ok
	}
}

// The reasons a claimed work notice is withdrawn under. The work-nudge scripts
// read them back (gc nudge status --notice).
const (
	// workAlreadyAnnounced: a work nudge announced the notice's work.
	workAlreadyAnnounced = "work-already-announced"
	// workAnnouncedBefore: a work nudge reached the session too recently for
	// another, but before the notice's work was waiting.
	workAnnouncedBefore = "work-announced-before-notice"
	// workNotClaimable: the notice's bead is not ready, or is held.
	workNotClaimable = "work-not-claimable"
	// workClaimedElsewhere: the notice's bead is assigned to another seat.
	workClaimedElsewhere = "work-claimed-elsewhere"
)

// recordSeenWorkNudge notes on ref the session's last delivered work nudge. A
// session it cannot read has none.
func recordSeenWorkNudge(sessFront *session.Store, sessionID string, ref *nudgequeue.WorkRef) {
	if ref == nil || !sessFront.Backed() || sessionID == "" {
		return
	}
	if _, persisted, err := sessFront.GetPersistedResponse(sessionID); err == nil {
		ref.SeenWorkNudgeAt = persisted.Metadata[session.MetadataLastWorkNudgeDeliveredAt]
	}
}

// blockedQueuedWorkNoticeReason withdraws a claimed work notice when a work
// nudge reached its session no more than a cooldown before the notice was
// queued, or since. The reason says whether that nudge came while the notice's
// work was waiting. A session it cannot read is delivered to.
func blockedQueuedWorkNoticeReason(sessFront *session.Store, item queuedNudge) (string, bool, error) {
	if !sessFront.Backed() || item.SessionID == "" {
		return "", false, nil
	}
	_, persisted, err := sessFront.GetPersistedResponse(item.SessionID)
	if err != nil {
		return "", false, nil //nolint:nilerr // delivering twice beats losing the notice
	}
	delivered := parseRFC3339OrZero(persisted.Metadata[session.MetadataLastWorkNudgeDeliveredAt])
	if delivered.IsZero() || delivered.Before(item.CreatedAt.Add(-idleClaimNudgeBackoff)) {
		return "", false, nil
	}
	if !announcedNoticeWork(item.Work, persisted.Metadata[session.MetadataLastWorkNudgeDeliveredAt], delivered) {
		return workAnnouncedBefore, true, nil
	}
	return workAlreadyAnnounced, true, nil
}

// announcedNoticeWork reports whether the work nudge stamped raw, at delivered,
// came after ref's work was waiting. Stamps are whole seconds, so one of the
// second the work started waiting counts only when it was recorded after the
// notice was queued. A notice that names no work counts every nudge.
func announcedNoticeWork(ref *nudgequeue.WorkRef, raw string, delivered time.Time) bool {
	if ref == nil || ref.Since == 0 || delivered.Unix() > ref.Since {
		return true
	}
	return delivered.Unix() == ref.Since && raw != ref.SeenWorkNudgeAt
}

// stampLastWorkNudgeDeliveredAt records that a work nudge reached the session
// at t. Best-effort, like stampLastNudgeDeliveredAt.
func stampLastWorkNudgeDeliveredAt(sessFront *session.Store, sessionID string, t time.Time) {
	if sessFront == nil || sessionID == "" {
		return
	}
	_ = sessFront.SetMarker(sessionID, session.MetadataLastWorkNudgeDeliveredAt, t.UTC().Format(time.RFC3339))
}

// stampDeliveredWorkNotices records a work nudge's delivery when items, just
// delivered to the session, hold a work notice.
func stampDeliveredWorkNotices(sessFront *session.Store, sessionID string, items []queuedNudge, t time.Time) {
	for _, item := range items {
		if nudgequeue.IsWorkNotice(item) {
			stampLastWorkNudgeDeliveredAt(sessFront, sessionID, t)
			return
		}
	}
}
