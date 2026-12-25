package nudgequeue

import (
	"testing"
	"time"
)

func TestLiveWorkNotice(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	notice := func(edit func(*Item)) Item {
		item := Item{
			ID: "n", Source: "session", SessionID: "s1", ContinuationEpoch: "2",
			Reference: &Reference{Kind: ReferenceKindWorkNotice}, ExpiresAt: now.Add(time.Minute),
		}
		if edit != nil {
			edit(&item)
		}
		return item
	}
	cases := map[string]struct {
		item Item
		want bool
	}{
		"waiting":               {notice(nil), true},
		"no epoch on the item":  {notice(func(i *Item) { i.ContinuationEpoch = "" }), true},
		"earlier incarnation":   {notice(func(i *Item) { i.ContinuationEpoch = "1" }), false},
		"another session":       {notice(func(i *Item) { i.SessionID = "s2" }), false},
		"expired":               {notice(func(i *Item) { i.ExpiresAt = now }), false},
		"not a notice":          {notice(func(i *Item) { i.Reference = nil }), false},
		"another kind of nudge": {notice(func(i *Item) { i.Reference = &Reference{Kind: "mail", ID: "m"} }), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, got := LiveWorkNotice([]Item{tc.item}, "s1", "2", now); got != tc.want {
				t.Fatalf("LiveWorkNotice = %v, want %v", got, tc.want)
			}
		})
	}
}
