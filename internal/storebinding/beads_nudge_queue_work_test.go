package storebinding

import (
	"reflect"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// The work a queued notice announces survives the queue bead codec.
func TestBeadsNudgeQueueKeepsTheWorkANoticeAnnounces(t *testing.T) {
	work := &nudgequeue.WorkRef{BeadID: "ga-1", HoldLabels: []string{"hold:external"}, Since: 1, SeenWorkNudgeAt: "2026-01-01T00:00:00Z"}
	item := nudgequeue.Item{ID: "n", Agent: "a", Source: "session", Work: work}
	entry, err := decodeNudgeQueueBead(beads.Bead{ID: "q", Metadata: encodeNudgeItem(item, nudgeQueueStateLive, nil)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(entry.item.Work, work) {
		t.Fatalf("decoded work = %+v, want %+v", entry.item.Work, work)
	}
}
