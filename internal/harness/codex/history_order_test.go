package codex

import (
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

func TestCompactionAndMessagesAtSameMillisecond(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	raw := `{"type":"session_meta","payload":{"history_mode":"paginated"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}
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

func TestCodexRewritePreservesCompactionsAcrossRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	journal := `{"type":"session_meta","payload":{"history_mode":"legacy"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}
{"type":"compacted","timestamp":"2026-12-10T12:00:00Z","payload":{}}
{"type":"compacted","timestamp":"2026-12-10T12:00:00Z","payload":{}}
`
	if err := os.WriteFile(path, []byte(journal), 0600); err != nil {
		t.Fatal(err)
	}
	legacy, err := recoverHistory(t.Context(), &testBox{}, nil, &path, nil, 1024)
	if err != nil {
		t.Fatal(err)
	}
	before := legacy.Turns[0].Items
	if len(before) != 2 || before[0].NativeID == before[1].NativeID || !before[0].PositionUnknown || !before[1].PositionUnknown {
		t.Fatal(before)
	}
	rewritten := strings.Replace(journal, "legacy", "paginated", 1)
	if err := os.WriteFile(path, []byte(rewritten), 0600); err != nil {
		t.Fatal(err)
	}
	thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "turn", Status: "completed"}}}
	driver, _, _ := fixtureDriver(t, &thread)
	live, err := driver.Snapshot(t.Context(), "thread", &path, legacy.Offset)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := recoverHistory(t.Context(), &testBox{}, nil, &path, nil, 1024)
	if err != nil {
		t.Fatal(err)
	}
	for _, snap := range []harness.Snapshot{live, replay} {
		items := snap.Turns[0].Items
		if snap.Offset != int64(len(rewritten)) || len(items) != 2 {
			t.Fatal(snap.Offset, items)
		}
		for i, item := range items {
			if item.NativeID != before[i].NativeID || item.PositionUnknown || item.Index != i {
				t.Fatalf("rewritten marker %d: %+v", i, item)
			}
		}
	}
}
