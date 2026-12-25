package nudgequeue

import "time"

// ReferenceKindWorkNotice marks a queued nudge that only tells its session
// there is work. One per session is enough while it waits, and a work notice
// delivered around the time it was queued makes it redundant.
const ReferenceKindWorkNotice = "work-notice"

// WorkRef names the work a work notice announces, so that delivery can
// withdraw the notice once that work cannot be claimed.
type WorkRef struct {
	// BeadID is the announced work bead.
	BeadID string `json:"bead_id"`
	// HoldLabels are the labels the sender treats as holding a bead.
	HoldLabels []string `json:"hold_labels,omitempty"`
	// Since is the epoch second from which the sender had the work waiting to
	// be announced: a work nudge delivered after it announced this work.
	Since int64 `json:"since,omitempty"`
	// SeenWorkNudgeAt is the session's last delivered work nudge as recorded
	// when the notice was queued. It orders a nudge of the Since second.
	SeenWorkNudgeAt string `json:"seen_work_nudge_at,omitempty"`
}

// WorkNoticeTTL bounds how long a work notice waits. An idle session's poller
// delivers within seconds, so one still queued after this long is dead-lettered
// as expired and the work can be announced again, instead of the queue's
// ordinary deadline silencing the session for a day. It is the claim
// backstops' busy-hold limit: about their whole nudge budget.
const WorkNoticeTTL = 10 * time.Minute

// IsWorkNotice reports whether item is a work notice.
func IsWorkNotice(item Item) bool {
	return item.Reference != nil && item.Reference.Kind == ReferenceKindWorkNotice
}

// LiveWorkNotice returns the work notice among items, read from a queue at
// now, that waits for session sessionID at continuationEpoch: not expired,
// fenced to that session, and not to another incarnation of it.
func LiveWorkNotice(items []Item, sessionID, continuationEpoch string, now time.Time) (Item, bool) {
	for _, item := range items {
		if !IsWorkNotice(item) || expiredAt(item, now) || item.SessionID != sessionID {
			continue
		}
		if item.ContinuationEpoch != "" && item.ContinuationEpoch != continuationEpoch {
			continue
		}
		return item, true
	}
	return Item{}, false
}
