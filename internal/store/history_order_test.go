//go:build integration

package store

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/harness"
	"github.com/orpheus-agents/orpheus/internal/session"
)

func TestHistoryAndEventOrderAcrossStartAndRecovery(t *testing.T) {
	ctx := t.Context()
	s := fixture(t)
	req := request()
	req.Create.Messages = []session.TextMessage{{Text: "first", ExternalKey: new("input")}, {Text: "second"}}
	a, err := s.Accept(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	history := func(limit int, cursor string, key *string) session.HistoryPage {
		t.Helper()
		p, err := s.History(ctx, a.SessionID, &a.RunID, limit, cursor, key)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	events := func() []session.Event {
		t.Helper()
		p, err := s.Events(ctx, a.SessionID, "0", 100)
		if err != nil {
			t.Fatal(err)
		}
		return p.Items
	}
	pending := history(10, "", nil)
	before := history(1, "", nil)
	previous := events()
	if len(pending.Items) != 2 || before.NextCursor == nil {
		t.Fatal(pending, before)
	}
	bindUsageRun(t, s, a, "turn")
	op, err := s.Operation(ctx, a.SessionID, "start", &a.RunID, &a.MessageID, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A database clock step between admission and dispatch cannot reorder
	// an already-served event or make its continuation skip the next row.
	if _, err := s.Pool.Exec(ctx, "UPDATE operations SET created_at='2000-01-01' WHERE id=$1", op.ID); err != nil {
		t.Fatal(err)
	}
	err = s.Mutate(ctx, a.SessionID, false, func(tx pgx.Tx, r *SessionRecord) error {
		for _, item := range pending.Items {
			msg, err := GetMessage(ctx, tx, item.Message.ID)
			if err != nil {
				return err
			}
			msg.DeliveryStatus = new("delivered")
			if err := PublishMessage(ctx, tx, r, &msg); err != nil {
				return err
			}
		}
		turn := harness.Turn{NativeID: "turn", Status: session.Running, Items: []harness.Item{
			{Type: "assistant", NativeID: "answer", Index: 10, Text: "done", Kind: new("answer")},
			{Type: "compaction", NativeID: "compact", Index: 4},
			{Type: "tool", NativeID: "search", Name: "webSearch", Index: 2, Status: "completed", Input: json.RawMessage(`{}`), Result: json.RawMessage(`{}`), Completeness: "complete"},
		}}
		return Reconcile(ctx, tx, r, harness.Snapshot{Turns: []harness.Turn{turn}})
	})
	if err != nil {
		t.Fatal(err)
	}
	oldPage := history(1, *before.NextCursor, nil)
	if len(oldPage.Items) != 1 || oldPage.Items[0].SortKey != pending.Items[1].SortKey {
		t.Fatalf("old page changed: %+v", oldPage)
	}
	replay := events()
	for i, old := range previous {
		if replay[i].SortKey != old.SortKey {
			t.Fatalf("replayed event %s moved", old.ID)
		}
	}
	keys := map[uuid.UUID]string{}
	for _, event := range replay {
		switch event.Type {
		case "message.updated", "tool_call.updated", "compaction.updated":
			var object struct{ ID uuid.UUID }
			if err := json.Unmarshal(event.Data, &object); err != nil {
				t.Fatal(err)
			}
			keys[object.ID] = event.SortKey
		default:
			if event.SortKey != "" {
				t.Fatalf("unrelated event %s has a key", event.Type)
			}
		}
	}
	var labels []string
	last := ""
	for _, item := range history(50, "", nil).Items {
		var id uuid.UUID
		switch item.Type {
		case "message":
			id = item.Message.ID
			labels = append(labels, item.Message.Text)
		case "tool_call":
			id = item.ToolCall.ID
			labels = append(labels, item.ToolCall.Name)
		case "compaction":
			id = item.Compaction.ID
			labels = append(labels, item.Type)
		}
		if item.SortKey <= last || keys[id] != item.SortKey {
			t.Fatalf("out of order or mismatched key %+v, previous %q, event %q", item, last, keys[id])
		}
		last = item.SortKey
	}
	if !slices.Equal(labels, []string{"first", "second", "webSearch", "compaction", "done"}) {
		t.Fatal(labels)
	}
	filtered := history(1, "", new("input"))
	if len(filtered.Items) != 1 || filtered.Items[0].SortKey != keys[pending.Items[0].Message.ID] {
		t.Fatalf("filtered order %+v", filtered)
	}
}
