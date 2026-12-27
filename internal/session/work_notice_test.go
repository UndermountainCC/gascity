package session

import (
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// The three readings of a session's work-notice stamps: recent (no second
// notice yet), answering (the session counts toward its pool's demand) and
// unanswered (a delivered notice it has claimed nothing since).
func TestWorkNoticePredicates(t *testing.T) {
	const within = 3 * time.Minute
	now := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	claim := beadmeta.CurrentClaimBeadIDMetadataKey

	for _, tc := range []struct {
		name                          string
		metadata                      map[string]string
		recent, answering, unanswered bool
	}{
		{name: "never told"},
		{
			name:     "told",
			metadata: map[string]string{MetadataLastWorkNudgeDeliveredAt: at(-time.Minute)},
			recent:   true, answering: true, unanswered: true,
		},
		{
			name:     "told the backoff ago",
			metadata: map[string]string{MetadataLastWorkNudgeDeliveredAt: at(-within)},
		},
		{
			name:     "told, then claimed",
			metadata: map[string]string{MetadataLastWorkNudgeDeliveredAt: at(-time.Minute), claim: "w-1"},
			recent:   true,
		},
		{
			name: "told while holding a claim",
			metadata: map[string]string{
				MetadataLastWorkNudgeDeliveredAt: at(-time.Minute),
				MetadataLastWorkNudgeClaim:       "w-1",
				claim:                            "w-1",
			},
			recent: true, answering: true, unanswered: true,
		},
		{
			name:     "reserved",
			metadata: map[string]string{MetadataWorkNudgeReservedAt: at(-time.Minute)},
			recent:   true, answering: true,
		},
		{
			name:     "reserved for a later delivery",
			metadata: map[string]string{MetadataWorkNudgeReservedAt: at(within)},
			recent:   true, answering: true,
		},
		{
			name:     "reservation lapsed",
			metadata: map[string]string{MetadataWorkNudgeReservedAt: at(-within)},
		},
		{
			name:     "unreadable stamps",
			metadata: map[string]string{MetadataLastWorkNudgeDeliveredAt: "soon", MetadataWorkNudgeReservedAt: "later"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := WorkNoticeRecent(tc.metadata, now, within); got != tc.recent {
				t.Errorf("WorkNoticeRecent = %t, want %t", got, tc.recent)
			}
			if got := WorkNoticeAnswering(tc.metadata, now, within); got != tc.answering {
				t.Errorf("WorkNoticeAnswering = %t, want %t", got, tc.answering)
			}
			if got := WorkNoticeUnanswered(tc.metadata, now, within); got != tc.unanswered {
				t.Errorf("WorkNoticeUnanswered = %t, want %t", got, tc.unanswered)
			}
		})
	}
}

func TestStoreRecordWorkNudgeKeepsTheClaimAndClearsTheReservation(t *testing.T) {
	mem := beads.NewMemStore()
	created, err := mem.Create(beads.Bead{
		Title:    "worker",
		Type:     BeadType,
		Labels:   []string{LabelSession},
		Metadata: map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "w-1"},
	})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	front := NewStore(beads.SessionStore{Store: mem})
	now := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	metadata := func() map[string]string {
		t.Helper()
		b, err := mem.Get(created.ID)
		if err != nil {
			t.Fatalf("Get session: %v", err)
		}
		return b.Metadata
	}

	if err := front.ReserveWorkNudge(created.ID, now); err != nil {
		t.Fatal(err)
	}
	if got := metadata(); got[MetadataWorkNudgeReservedAt] != now.Format(time.RFC3339) || got[MetadataLastWorkNudgeDeliveredAt] != "" {
		t.Fatalf("after reserving: %v, want a reservation and no delivery", got)
	}
	if err := front.ReleaseWorkNudge(created.ID); err != nil {
		t.Fatal(err)
	}
	if got := metadata()[MetadataWorkNudgeReservedAt]; got != "" {
		t.Fatalf("reservation after release = %q, want none", got)
	}
	if err := front.ReserveWorkNudge(created.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := front.RecordWorkNudge(created.ID, now); err != nil {
		t.Fatal(err)
	}
	got := metadata()
	if got[MetadataLastWorkNudgeDeliveredAt] != now.Format(time.RFC3339) ||
		got[MetadataLastWorkNudgeClaim] != "w-1" || got[MetadataWorkNudgeReservedAt] != "" {
		t.Fatalf("after delivery: %v, want the stamp, the claim and no reservation", got)
	}
}

func TestWorkNoticeSince(t *testing.T) {
	since := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return since.Add(d).Format(time.RFC3339) }
	claim := beadmeta.CurrentClaimBeadIDMetadataKey

	for _, tc := range []struct {
		name     string
		metadata map[string]string
		claim    string
		ok       bool
	}{
		{name: "never told"},
		{name: "told before", metadata: map[string]string{MetadataLastWorkNudgeDeliveredAt: at(-time.Second)}},
		{name: "told in that second", metadata: map[string]string{MetadataLastWorkNudgeDeliveredAt: at(0)}, ok: true},
		{
			name: "told long after, holding the same claim",
			metadata: map[string]string{
				MetadataLastWorkNudgeDeliveredAt: at(time.Hour),
				MetadataLastWorkNudgeClaim:       "w-1",
				claim:                            "w-1",
			},
			claim: "w-1", ok: true,
		},
		{name: "told, then claimed", metadata: map[string]string{MetadataLastWorkNudgeDeliveredAt: at(time.Minute), claim: "w-1"}},
		{name: "reserved only", metadata: map[string]string{MetadataWorkNudgeReservedAt: at(time.Minute)}},
		{name: "told before the session woke", metadata: map[string]string{
			MetadataLastWorkNudgeDeliveredAt: at(time.Minute),
			"last_woke_at":                   at(2 * time.Minute),
		}},
		{name: "told in the second the session woke", metadata: map[string]string{
			MetadataLastWorkNudgeDeliveredAt: at(time.Minute),
			"last_woke_at":                   at(time.Minute),
		}, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deliveredAt, held, ok := WorkNoticeSince(tc.metadata, since)
			want := ""
			if tc.ok {
				want = tc.metadata[MetadataLastWorkNudgeDeliveredAt]
			}
			if ok != tc.ok || deliveredAt != want || held != tc.claim {
				t.Fatalf("WorkNoticeSince = %q, %q, %v; want %q, %q, %v", deliveredAt, held, ok, want, tc.claim, tc.ok)
			}
		})
	}
}
