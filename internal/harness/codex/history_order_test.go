package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus/internal/harness"
)

func TestMissingItemTimingPreservesLiveRestartAndRecoveryOrder(t *testing.T) {
	path, err := filepath.Abs("testdata/missing-item-timing.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var history offlineHistory
	if err := readNative(t.Context(), &testBox{}, "offline", path, 0, 1024, &history); err != nil {
		t.Fatal(err)
	}
	history.Path = &path
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	assertOrder := func(snapshot harness.Snapshot) {
		t.Helper()
		var ids []string
		for _, item := range snapshot.Turns[0].Items {
			ids = append(ids, item.NativeID)
		}
		if want := []string{"user", "search", "open", "command", "answer"}; !reflect.DeepEqual(ids, want) {
			t.Fatalf("history order = %v, want %v", ids, want)
		}
	}
	for _, offset := range []int64{0, info.Size()} {
		driver, _, _ := fixtureDriver(t, &history.Thread)
		snapshot, err := driver.Snapshot(t.Context(), "thread", &path, offset)
		if err != nil {
			t.Fatal(err)
		}
		assertOrder(snapshot)
	}
	recovered, err := recoverHistory(t.Context(), &testBox{}, nil, &path, nil, 1024)
	if err != nil {
		t.Fatal(err)
	}
	assertOrder(recovered)
}

func TestLateCompletionKeepsFirstJournalTimeAcrossBatches(t *testing.T) {
	raw, err := os.ReadFile("testdata/missing-item-timing.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	// A search start can be committed before its completion, without explicit timing.
	lines := strings.SplitAfter(string(raw), "\n")
	lines[2] = strings.Replace(lines[2], "item_completed", "item_started", 1)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	first := strings.Join(lines[:3], "")
	if err := os.WriteFile(path, []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	var history offlineHistory
	if err := readNative(t.Context(), &testBox{}, "offline", path, 0, 1024, &history); err != nil {
		t.Fatal(err)
	}
	history.Path = &path
	driver, _, _ := fixtureDriver(t, &history.Thread)
	snapshot, err := driver.Snapshot(t.Context(), "thread", &path, 0)
	if err != nil {
		t.Fatal(err)
	}
	completion := `{"timestamp":"2026-10-12T13:30:00.000Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"turn","item":{"id":"search","type":"WebSearch"}}}` + "\n"
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")+completion), 0600); err != nil {
		t.Fatal(err)
	}
	if err := readNative(t.Context(), &testBox{}, "offline", path, 0, 1024, &history); err != nil {
		t.Fatal(err)
	}
	history.Path = &path
	driver.readAt = time.Time{}
	snapshot, err = driver.Snapshot(t.Context(), "thread", &path, snapshot.Offset)
	if err != nil {
		t.Fatal(err)
	}
	if driver.orders["search"][0] != 1791811669635 || snapshot.Turns[0].Items[1].NativeID != "search" {
		t.Fatalf("late completion moved search: %+v, order=%v", snapshot.Turns[0].Items, driver.orders["search"])
	}
}

func TestLegacyCompactionsKeepTheirRPCSlots(t *testing.T) {
	turn := NativeTurn{ID: "turn", Status: "completed", Items: []NativeItem{
		{ID: "input", Type: "userMessage"}, {ID: "progress", Type: "agentMessage"},
		{ID: "item-3", Type: "contextCompaction"}, {ID: "tool", Type: "commandExecution"},
		{ID: "item-5", Type: "contextCompaction"}, {ID: "answer", Type: "agentMessage"},
	}}
	driver := New(nil, 0, 1024, nil)
	driver.thread = &Thread{Turns: []NativeTurn{turn}}
	driver.orders["tool"] = itemOrder{20, 200}
	for _, marker := range []journalItem{
		{TurnID: "turn", ID: "compacted-00000000000000001000", StartedAtMS: 30},
		{TurnID: "turn", ID: "compacted-00000000000000000099", StartedAtMS: 10},
	} {
		driver.rememberCompaction(marker)
	}
	driver.mergeRecovered()
	items := driver.normalize().Turns[0].Items
	want := []string{"input", "progress", "compacted-00000000000000000099", "tool", "compacted-00000000000000001000", "answer"}
	if len(items) != len(want) {
		t.Fatal(items)
	}
	for i, item := range items {
		if item.NativeID != want[i] || item.Index != i {
			t.Fatalf("item %d: %+v", i, item)
		}
	}
}

func TestCompactionAndMessagesAtSameMillisecond(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	raw := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}
{"type":"event_msg","timestamp":"2026-12-10T12:00:00Z","payload":{"type":"item_completed","turn_id":"turn","item":{"type":"AgentMessage","id":"z-before","content":[{"text":"before"}]}}}
{"type":"compacted","timestamp":"2026-12-10T12:00:00Z","payload":{"message":"private"}}
{"type":"event_msg","timestamp":"2026-12-10T12:00:00Z","payload":{"type":"item_completed","turn_id":"turn","item":{"type":"AgentMessage","id":"a-after","content":[{"text":"after"}]}}}
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var history offlineHistory
	if err := readNative(t.Context(), &testBox{}, "offline", path, 0, 1024, &history); err != nil {
		t.Fatal(err)
	}
	items := history.Turns[0].Items
	if len(items) != 3 || items[0].ID != "z-before" || items[1].Type != "compaction" || items[2].ID != "a-after" {
		t.Fatal(items)
	}
	history.Path = &path
	for _, offset := range []int64{0, int64(len(raw))} {
		driver, _, _ := fixtureDriver(t, &history.Thread)
		snap, err := driver.Snapshot(t.Context(), "thread", &path, offset)
		if err != nil {
			t.Fatal(err)
		}
		got := snap.Turns[0].Items
		if len(got) != 3 || got[0].NativeID != items[0].ID || got[1].NativeID != items[1].ID || got[2].NativeID != items[2].ID {
			t.Fatal(got)
		}
	}
}

func TestLegacySnapshotWithCompactionAfterCachedThreadRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	prefix := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}` + "\n"
	if err := os.WriteFile(path, []byte(prefix), 0600); err != nil {
		t.Fatal(err)
	}
	thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "turn", Status: "inProgress", Items: []NativeItem{
		{ID: "input", Type: "userMessage"}, {ID: "progress", Type: "agentMessage", Phase: "commentary"},
	}}}}
	d, _, reads := fixtureDriver(t, &thread)
	first, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(prefix+`{"type":"compacted","timestamp":"2026-12-10T12:00:00Z","payload":{}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.rpc.receive(t.Context(), []byte(`{"method":"item/completed","params":{"turnId":"turn","item":{"id":"progress","type":"agentMessage","phase":"commentary"}}}`))
	live, err := d.Snapshot(t.Context(), thread.ID, &path, first.Offset)
	if err != nil {
		t.Fatal(err)
	}
	items := live.Turns[0].Items
	if *reads != 2 || len(items) != 3 || items[0].NativeID != "input" || items[1].NativeID != "progress" || items[2].Type != "compaction" || items[2].Index != 2 {
		t.Fatalf("cached RPC prefix and newer journal: %+v (reads %d)", items, *reads)
	}
	thread.Turns[0].Items = append(thread.Turns[0].Items, NativeItem{ID: "rpc-slot", Type: "contextCompaction"}, NativeItem{ID: "answer", Type: "agentMessage"})
	thread.Turns[0].Status = "completed"
	d.readAt = time.Time{}
	refresh, err := d.Snapshot(t.Context(), thread.ID, &path, live.Offset)
	if err != nil {
		t.Fatal(err)
	}
	refreshed := refresh.Turns[0].Items
	if len(refreshed) != 4 || refreshed[2].NativeID != items[2].NativeID || refreshed[2].Index != 2 || refreshed[3].NativeID != "answer" {
		t.Fatalf("refreshed RPC slot: %+v", refreshed)
	}
}

func TestLegacySnapshotsDoNotDuplicateCompactionNotificationSlots(t *testing.T) {
	prefix := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}` + "\n"
	marker := `{"type":"compacted","timestamp":"2026-12-10T12:00:00Z","payload":{}}` + "\n"
	for _, hasSlot := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		if err := os.WriteFile(path, []byte(prefix+marker), 0600); err != nil {
			t.Fatal(err)
		}
		thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "turn", Status: "inProgress", Items: []NativeItem{{ID: "input", Type: "userMessage"}}}}}
		if hasSlot {
			thread.Turns[0].Items = append(thread.Turns[0].Items, NativeItem{ID: "synthetic-slot", Type: "contextCompaction"})
		}
		d, _, reads := fixtureDriver(t, &thread)
		d.rpc.receive(t.Context(), []byte(`{"method":"item/completed","params":{"turnId":"turn","item":{"id":"live-slot","type":"contextCompaction"}}}`))
		first, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
		if err != nil {
			t.Fatal(err)
		}
		items := first.Turns[0].Items
		if len(items) != 2 || items[0].NativeID != "input" || items[1].Type != "compaction" {
			t.Fatal(items)
		}
		d.rpc.receive(t.Context(), []byte(`{"method":"item/completed","params":{"turnId":"turn","item":{"id":"progress","type":"agentMessage","phase":"commentary"}}}`))
		if err := os.WriteFile(path, []byte(prefix+marker+marker), 0600); err != nil {
			t.Fatal(err)
		}
		second, err := d.Snapshot(t.Context(), thread.ID, &path, first.Offset)
		if err != nil {
			t.Fatal(err)
		}
		next := second.Turns[0].Items
		if *reads != 3 || len(next) != 4 || next[1].NativeID != items[1].NativeID || next[2].NativeID != "progress" || next[3].Type != "compaction" || next[3].NativeID == next[1].NativeID {
			t.Fatalf("slot %t, reads %d: %+v", hasSlot, *reads, next)
		}
		thread.Turns[0].Items = []NativeItem{
			{ID: "input", Type: "userMessage"}, {ID: "slot-1", Type: "contextCompaction"},
			{ID: "progress", Type: "agentMessage", Phase: "commentary"}, {ID: "slot-2", Type: "contextCompaction"},
		}
		d.readAt = time.Time{}
		refreshed, err := d.Snapshot(t.Context(), thread.ID, &path, second.Offset)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(identities(second), identities(refreshed)) {
			t.Fatalf("slot %t: refreshed positions differ: %v vs %v", hasSlot, identities(refreshed), identities(second))
		}
	}
}

func TestSnapshotWithCompactionAndLaterMessageInOneDrain(t *testing.T) {
	prefix := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}` + "\n"
	suffix := `{"type":"compacted","timestamp":"2026-12-10T12:00:00Z","payload":{}}
{"type":"event_msg","timestamp":"2026-12-10T12:00:00Z","payload":{"type":"item_completed","turn_id":"turn","item":{"type":"AgentMessage","id":"after","content":[{"text":"after"}]}}}
`
	for _, hasSlot := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		if err := os.WriteFile(path, []byte(prefix), 0600); err != nil {
			t.Fatal(err)
		}
		thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "turn", Status: "inProgress", Items: []NativeItem{{ID: "input", Type: "userMessage"}}}}}
		d, _, reads := fixtureDriver(t, &thread)
		first, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
		if err != nil {
			t.Fatal(err)
		}
		if hasSlot {
			thread.Turns[0].Items = append(thread.Turns[0].Items, NativeItem{ID: "synthetic-slot", Type: "contextCompaction"}, NativeItem{ID: "after", Type: "agentMessage"})
		}
		if err := os.WriteFile(path, []byte(prefix+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		d.rpc.receive(t.Context(), []byte(`{"method":"item/completed","params":{"turnId":"turn","item":{"id":"live-slot","type":"contextCompaction"}}}`))
		d.rpc.receive(t.Context(), []byte(`{"method":"item/completed","params":{"turnId":"turn","item":{"id":"after","type":"agentMessage","text":"after"}}}`))
		snapshot, err := d.Snapshot(t.Context(), thread.ID, &path, first.Offset)
		if err != nil {
			t.Fatal(err)
		}
		items := snapshot.Turns[0].Items
		if *reads != 2 || len(items) != 3 || items[0].NativeID != "input" || items[1].Type != "compaction" || items[2].NativeID != "after" {
			t.Fatalf("slot %t, reads %d: %+v", hasSlot, *reads, items)
		}
	}
}

func TestTerminalRPCRefreshIncludesCompactionCommittedDuringRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	prefix := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}` + "\n"
	marker := `{"type":"compacted","timestamp":"2026-12-10T12:00:00Z","payload":{}}` + "\n"
	if err := os.WriteFile(path, []byte(prefix+marker), 0600); err != nil {
		t.Fatal(err)
	}
	thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "turn", Status: "inProgress", Items: []NativeItem{{ID: "input", Type: "userMessage"}, {ID: "slot1", Type: "contextCompaction"}}}}}
	reads := 0
	rpc, box := newRPC(t, func(req map[string]json.RawMessage) any {
		reads++
		if reads == 2 {
			if err := os.WriteFile(path, []byte(prefix+marker+marker), 0600); err != nil {
				t.Fatal(err)
			}
			turn := &thread.Turns[0]
			turn.Items = append(turn.Items, NativeItem{ID: "slot2", Type: "contextCompaction"}, NativeItem{ID: "answer", Type: "agentMessage", Text: "done"})
			turn.Status = "completed"
		}
		return map[string]any{"id": req["id"], "result": map[string]any{"thread": thread}}
	})
	d := New(box, time.Second, 1024, nil)
	d.rpc = rpc
	snapshot, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
	if err != nil {
		t.Fatal(err)
	}
	items := snapshot.Turns[0].Items
	if !snapshot.Turns[0].Status.Terminal() || snapshot.Offset != int64(len(prefix+marker+marker)) || len(items) != 4 || items[1].Type != "compaction" || items[2].Type != "compaction" || items[1].NativeID == items[2].NativeID || items[3].Text != "done" {
		t.Fatalf("terminal history: %+v", snapshot)
	}
}

func TestSlotlessLegacyMessageOrdinalsAcrossCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	prefix := `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}
{"type":"event_msg","timestamp":"2026-12-10T12:00:00Z","payload":{"type":"user_message","message":"question"}}
{"type":"event_msg","timestamp":"2026-12-10T12:00:00Z","payload":{"type":"agent_message","message":""}}
{"type":"event_msg","timestamp":"2026-12-10T12:00:00Z","payload":{"type":"agent_message","message":"same"}}
`
	tail := `{"type":"compacted","timestamp":"2026-12-10T12:00:00Z","payload":{}}
{"type":"event_msg","timestamp":"2026-12-10T12:00:00Z","payload":{"type":"agent_message","message":"same"}}
`
	if err := os.WriteFile(path, []byte(prefix+tail), 0600); err != nil {
		t.Fatal(err)
	}
	thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "turn", Status: "completed", Items: []NativeItem{
		{ID: "item-1", Type: "userMessage"}, {ID: "item-2", Type: "agentMessage", Text: "same"}, {ID: "item-3", Type: "agentMessage", Text: "same"},
	}}}}
	for _, offset := range []int64{0, int64(len(prefix)), int64(len(prefix + tail))} {
		d, _, _ := fixtureDriver(t, &thread)
		snap, err := d.Snapshot(t.Context(), thread.ID, &path, offset)
		if err != nil {
			t.Fatal(err)
		}
		items := snap.Turns[0].Items
		if len(items) != 4 || items[0].NativeID != "item-1" || items[1].NativeID != "item-2" || items[2].Type != "compaction" || items[3].NativeID != "item-3" {
			t.Fatalf("offset %d: %+v", offset, items)
		}
		recovered, err := d.Recover(t.Context(), &thread.ID, &path, nil)
		if err != nil {
			t.Fatal(err)
		}
		offline := recovered.Turns[0].Items
		if len(offline) != 1 || offline[0].NativeID != items[2].NativeID || offline[0].Index != items[2].Index {
			t.Fatalf("journal-only recovery after offset %d: %+v", offset, offline)
		}
		replayed, err := d.Snapshot(t.Context(), thread.ID, &path, offset)
		if err != nil || !reflect.DeepEqual(identities(replayed), identities(snap)) {
			t.Fatalf("replayed offset %d: %+v, %v", offset, replayed, err)
		}
	}
}
