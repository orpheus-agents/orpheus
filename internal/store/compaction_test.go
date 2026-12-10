//go:build integration

package store

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/harness"
	"github.com/orpheus-agents/orpheus/internal/session"
)

func TestCompletedCompactionsSurviveReplayAndPagination(t *testing.T) {
	s := fixture(t)
	req := request()
	req.Create.Messages[0].ExternalKey = new("input")
	a, err := s.Accept(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	bindUsageRun(t, s, a, "turn")
	before, err := s.History(t.Context(), a.SessionID, nil, 1, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	turn := harness.Turn{NativeID: "turn", Status: session.Running, Items: []harness.Item{
		{Type: "compaction", NativeID: "first", Index: 1},
		{Type: "compaction", NativeID: "second", Index: 2},
		{Type: "assistant", NativeID: "answer", Index: 3, Text: "done", Kind: new("answer")},
	}}
	for range 2 {
		err = s.Mutate(t.Context(), a.SessionID, false, func(tx pgx.Tx, record *SessionRecord) error {
			return Reconcile(t.Context(), tx, record, harness.Snapshot{Turns: []harness.Turn{turn}})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	events, err := s.Events(t.Context(), a.SessionID, before.EventCursor, 50)
	if err != nil {
		t.Fatal(err)
	}
	var completed []session.Compaction
	for _, event := range events.Items {
		if event.Type == "compaction.updated" {
			var c session.Compaction
			if err := json.Unmarshal(event.Data, &c); err != nil {
				t.Fatal(err)
			}
			if c.RegisteredSequence != event.ID || c.RunID != a.RunID || c.SessionID != a.SessionID || c.CreatedAt.IsZero() {
				t.Fatalf("invalid event: %+v", c)
			}
			completed = append(completed, c)
		}
	}
	if len(completed) != 2 || completed[0].ID == completed[1].ID {
		t.Fatalf("expected two distinct compactions: %+v", completed)
	}
	// Losing the native ordering on recovery cannot move a registered marker.
	turn.Items[0].PositionUnknown = true
	turn.Items[1].PositionUnknown = true
	if err := s.Mutate(t.Context(), a.SessionID, false, func(tx pgx.Tx, record *SessionRecord) error {
		return Reconcile(t.Context(), tx, record, harness.Snapshot{Turns: []harness.Turn{turn}})
	}); err != nil {
		t.Fatal(err)
	}
	cursor, seen := "", 0
	for {
		page, err := s.History(t.Context(), a.SessionID, &a.RunID, 1, cursor, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			if item.Type == "compaction" {
				if seen >= len(completed) || item.Compaction == nil || !reflect.DeepEqual(*item.Compaction, completed[seen]) || item.Compaction.Position.ItemIndex != seen+1 {
					t.Fatalf("unexpected history item: %+v", item)
				}
				seen++
			}
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if seen != len(completed) {
		t.Fatalf("read %d compactions from history", seen)
	}
	page, err := s.History(t.Context(), a.SessionID, &a.RunID, 50, "", new("input"))
	if err != nil || len(page.Items) != 1 || page.Items[0].Type != "message" {
		t.Fatalf("filtered history: %v, %v", page, err)
	}
	// A later snapshot inserts an earlier native item. The live client and a
	// fresh history read must see the same position and original identity.
	turn.Items[1].PositionUnknown = false
	turn.Items[1].Index = 4
	err = s.Mutate(t.Context(), a.SessionID, false, func(tx pgx.Tx, record *SessionRecord) error {
		return Reconcile(t.Context(), tx, record, harness.Snapshot{Turns: []harness.Turn{turn}})
	})
	if err != nil {
		t.Fatal(err)
	}
	updates, err := s.Events(t.Context(), a.SessionID, page.EventCursor, 50)
	if err != nil || len(updates.Items) != 1 || updates.Items[0].Type != "compaction.updated" {
		t.Fatalf("position update: %+v, %v", updates, err)
	}
	expected := completed[1]
	expected.Position = &session.Position{RunNumber: expected.Position.RunNumber, ItemIndex: 4}
	var revised session.Compaction
	if err := json.Unmarshal(updates.Items[0].Data, &revised); err != nil || !reflect.DeepEqual(revised, expected) {
		t.Fatalf("revised compaction: %+v, %v", revised, err)
	}
	fresh, err := s.History(t.Context(), a.SessionID, nil, 50, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(fresh.Items, func(item session.HistoryItem) bool {
		return item.Compaction != nil && reflect.DeepEqual(*item.Compaction, revised)
	}) {
		t.Fatal("fresh history omitted the new position")
	}
}

func TestCompactionWithoutPosition(t *testing.T) {
	s := fixture(t)
	a, err := s.Accept(t.Context(), request())
	if err != nil {
		t.Fatal(err)
	}
	bindUsageRun(t, s, a, "turn")
	turn := harness.Turn{NativeID: "turn", Status: session.Running, Items: []harness.Item{{Type: "compaction", NativeID: "record", PositionUnknown: true}}}
	observe := func() {
		t.Helper()
		if err := s.Mutate(t.Context(), a.SessionID, false, func(tx pgx.Tx, record *SessionRecord) error {
			return Reconcile(t.Context(), tx, record, harness.Snapshot{Turns: []harness.Turn{turn}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	observe()
	observe()
	page, err := s.History(t.Context(), a.SessionID, &a.RunID, 10, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var first *session.Compaction
	for _, item := range page.Items {
		if item.Compaction != nil {
			if first != nil {
				t.Fatal("duplicate marker")
			}
			first = item.Compaction
		}
	}
	if first == nil || first.Position != nil {
		t.Fatalf("expected unpositioned marker, got %+v", first)
	}
	turn.Items[0].PositionUnknown = false
	turn.Items[0].Index = 3
	observe()
	turn.Items[0].PositionUnknown = true
	observe()
	updates, err := s.Events(t.Context(), a.SessionID, page.EventCursor, 20)
	if err != nil || len(updates.Items) != 1 || updates.Items[0].Type != "compaction.updated" {
		t.Fatalf("position update: %+v, %v", updates, err)
	}
	var revised session.Compaction
	if err := json.Unmarshal(updates.Items[0].Data, &revised); err != nil {
		t.Fatal(err)
	}
	if revised.Position == nil || revised.Position.ItemIndex != 3 || revised.ID != first.ID || revised.RegisteredSequence != first.RegisteredSequence || !revised.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("unexpected position update: %+v", revised)
	}
}
