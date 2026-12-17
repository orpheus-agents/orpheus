package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/orpheus-agents/orpheus/internal/diagnostic"

	"github.com/orpheus-agents/orpheus/internal/harness"
	"github.com/orpheus-agents/orpheus/internal/session"
)

func historyFixture(t *testing.T) (Thread, string, int64) {
	t.Helper()
	raw, err := os.ReadFile("../../../tests/fixtures/codex-native-history.json")
	if err != nil {
		t.Fatal(err)
	}
	var pair struct {
		Thread  Thread            `json:"thread"`
		Records []json.RawMessage `json:"records"`
	}
	if err := json.Unmarshal(raw, &pair); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	for _, record := range pair.Records {
		if err := json.Compact(&data, record); err != nil {
			t.Fatal(err)
		}
		data.WriteByte('\n')
	}
	path := filepath.Join(t.TempDir(), "history.jsonl")
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	pair.Thread.Path = &path
	return pair.Thread, path, int64(data.Len())
}

// Captured from Codex 0.154 after thread/inject_items on a fresh thread.
func TestInjectedRolloutItemsHaveNoNativeTurn(t *testing.T) {
	path, err := filepath.Abs("testdata/injected-rollout.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for line := range bytes.SplitSeq(bytes.TrimSpace(raw), []byte{'\n'}) {
		var record struct {
			Type    string `json:"type"`
			Payload struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Type != "response_item" || record.Payload.Role != "user" || len(record.Payload.Content) != 1 {
			t.Fatalf("unexpected injected record: %s", line)
		}
		texts = append(texts, record.Payload.Content[0].Text)
	}
	if !slices.Equal(texts, []string{"FIRST injected", "SECOND injected"}) {
		t.Fatalf("injected texts: %q", texts)
	}
	snapshot, err := recoverHistory(t.Context(), &testBox{}, nil, &path, nil, 524288)
	if err != nil || len(snapshot.Turns) != 0 {
		t.Fatalf("injected items incorrectly became native turn items: %+v %v", snapshot, err)
	}
}
func fixtureDriver(t *testing.T, thread *Thread) (*Driver, *testBox, *int) {
	t.Helper()
	reads := 0
	rpc, box := newRPC(t, func(req map[string]json.RawMessage) any {
		reads++
		return map[string]any{"id": req["id"], "result": map[string]any{"thread": thread}}
	})
	d := New(box, time.Second, 524288, new(diagnostic.Redactor))
	d.rpc = rpc
	return d, box, &reads
}
func identities(s harness.Snapshot) []string {
	out := []string{}
	for _, turn := range s.Turns {
		out = append(out, turn.NativeID+":"+string(turn.Status))
		for _, item := range turn.Items {
			raw, _ := json.Marshal([]any{item.NativeID, item.Index, item.Status, item.Input})
			out = append(out, string(raw))
		}
	}
	return out
}
func TestPersistentNativeOmissionsRecover(t *testing.T) {
	for _, omission := range []string{"turn", "commandExecution", "agentMessage"} {
		t.Run(omission, func(t *testing.T) {
			thread, path, size := historyFixture(t)
			expected, err := recoverHistory(t.Context(), &testBox{}, nil, &path, nil, 524288)
			if err != nil {
				t.Fatal(err)
			}
			if omission == "turn" {
				thread.Turns = nil
			} else {
				thread.Turns[0].Items = slices.DeleteFunc(thread.Turns[0].Items, func(item NativeItem) bool { return item.Type == omission })
			}
			d, box, _ := fixtureDriver(t, &thread)
			offline := 0
			box.run = func(ctx context.Context, command string) ([]byte, error) {
				if strings.Contains(command, "\noffline()\n") {
					offline++
				}
				return exec.CommandContext(ctx, "sh", "-c", command).Output()
			}
			for range 2 {
				snapshot, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
				if err != nil {
					t.Fatal(err)
				}
				if snapshot.Offset != 0 {
					t.Fatal("advanced over omitted item")
				}
				for _, turn := range snapshot.Turns {
					if turn.Status.Terminal() {
						t.Fatal("premature terminal result")
					}
				}
				d.Committed()
			}
			recovered, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
			if err != nil {
				t.Fatal(err)
			}
			if recovered.Offset != size || !reflect.DeepEqual(recovered.Turns, expected.Turns) {
				t.Fatalf("recovery differs: %#v", recovered)
			}
			d.Committed()
			d.readAt = time.Time{}
			later, err := d.Snapshot(t.Context(), thread.ID, &path, size)
			if err != nil {
				t.Fatal(err)
			}
			if offline != 1 || later.Offset != size || !slices.Equal(identities(later), identities(expected)) {
				t.Fatalf("repeated recovery or lost identities: %d %#v", offline, later)
			}
		})
	}
}
func TestSnapshotReplayAndReconnectIndex(t *testing.T) {
	thread, path, size := historyFixture(t)
	d, box, _ := fixtureDriver(t, &thread)
	first, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if first.Offset != size || len(d.outputs) == 0 {
		t.Fatal("journal not captured")
	}
	// Failed database commit: retain outputs and replay from the persisted offset.
	d.readAt = time.Time{}
	retry, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, retry) {
		t.Fatal("failed commit changed replay")
	}
	d.Committed()
	if len(d.outputs) != 0 {
		t.Fatal("committed results retained")
	}
	restarted, _, _ := fixtureDriver(t, &thread)
	modes := []string{}
	box.run = func(ctx context.Context, command string) ([]byte, error) {
		for _, mode := range []string{"journal", "index", "offline"} {
			if strings.Contains(command, "\n"+mode+"()\n") {
				modes = append(modes, mode)
			}
		}
		return exec.CommandContext(ctx, "sh", "-c", command).Output()
	}
	restarted.rpc.sandbox = box
	restored, err := restarted.Snapshot(t.Context(), thread.ID, &path, size)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(identities(first), identities(restored)) || len(restarted.outputs) != 0 || !slices.Equal(modes, []string{"index", "journal"}) {
		t.Fatalf("restart replayed output or changed order: %v", modes)
	}
	restarted.Committed()
	restarted.readAt = time.Time{}
	if _, err := restarted.Snapshot(t.Context(), thread.ID, &path, size); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(modes, []string{"index", "journal", "journal"}) {
		t.Fatal(modes)
	}
}
func TestEmptyInterruptionAtStartup(t *testing.T) {
	for _, next := range []string{"inProgress", "completed", "interrupted"} {
		t.Run(next, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				thread := Thread{ID: "thread", Turns: []NativeTurn{
					{ID: "old", Status: "interrupted"},
					{ID: "new", Status: "interrupted"},
				}}
				d, _, reads := fixtureDriver(t, &thread)
				check := func(want session.Status) harness.Turn {
					t.Helper()
					s, err := d.Snapshot(t.Context(), thread.ID, nil, 0)
					if err != nil || len(s.Turns) != 2 || s.Turns[0].Status != session.Cancelled || s.Turns[1].Status != want {
						t.Fatalf("want old cancelled and new %s, got %+v, %v", want, s.Turns, err)
					}
					d.Committed()
					return s.Turns[1]
				}
				check(session.Running)
				d.rpc.receive(t.Context(), []byte(`{"method":"turn/started","params":{"turn":{"id":"new","status":"inProgress"}}}`))
				d.rpc.receive(t.Context(), []byte(`{"method":"item/started","params":{"turnId":"new","item":{"id":"msg","type":"userMessage","content":[{"type":"text","text":"hello"}]}}}`))
				check(session.Running)
				if *reads != 1 {
					t.Fatal("reread too early")
				}
				time.Sleep(500 * time.Millisecond)
				d.readAt = time.Time{}
				if got := check(session.Running); len(got.Items) != 1 || got.Items[0].Text != "hello" {
					t.Fatalf("cached user message lost: %+v", got)
				}
				thread.Turns[1].Status = next
				time.Sleep(500 * time.Millisecond)
				if !d.HasUpdates() {
					t.Fatal("no scheduled confirmation read")
				}
				check(map[string]session.Status{"inProgress": session.Running, "completed": session.Completed, "interrupted": session.Cancelled}[next])
				if *reads != 3 || d.HasUpdates() {
					t.Fatal("expected one confirmation read")
				}
			})
		})
	}
}

func TestInterruptionStartBetweenReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		thread := Thread{ID: "thread", Turns: []NativeTurn{{ID: "turn", Status: "interrupted"}}}
		d, _, reads := fixtureDriver(t, &thread)
		check := func(want session.Status, count int) {
			t.Helper()
			s, err := d.Snapshot(t.Context(), thread.ID, nil, 0)
			if err != nil || len(s.Turns) != 1 || s.Turns[0].Status != want || *reads != count {
				t.Fatalf("want %s after %d reads, got %+v after %d, %v", want, count, s.Turns, *reads, err)
			}
			d.Committed()
		}
		check(session.Running, 1)
		time.Sleep(990 * time.Millisecond)
		d.rpc.receive(t.Context(), []byte(`{"method":"turn/started","params":{"turn":{"id":"turn","status":"inProgress"}}}`))
		check(session.Running, 1)
		time.Sleep(10 * time.Millisecond)
		check(session.Running, 1)
		time.Sleep(990 * time.Millisecond)
		check(session.Cancelled, 2)
	})
}

func TestInterruptionConfirmationTiming(t *testing.T) {
	for _, scenario := range []string{"slow early read", "start before read", "start during read", "completion during read", "item/started", "item/completed", "usage", "notification gap", "stream"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				thread := Thread{ID: "thread", Turns: []NativeTurn{{ID: "turn", Status: "interrupted"}}}
				d, box, _ := fixtureDriver(t, &thread)
				check := func(want session.Status) {
					t.Helper()
					s, err := d.Snapshot(t.Context(), thread.ID, nil, 0)
					if err != nil || len(s.Turns) != 1 || s.Turns[0].Status != want {
						t.Fatalf("want %s, got %+v, %v", want, s.Turns, err)
					}
					d.Committed()
				}
				check(session.Running)
				start := []byte(`{"method":"turn/started","params":{"turn":{"id":"turn","status":"inProgress"}}}`)
				write := box.stream.write
				box.stream.write = func(raw []byte) {
					switch scenario {
					case "slow early read":
						time.Sleep(600 * time.Millisecond)
					case "start during read":
						d.rpc.receive(t.Context(), start)
					case "stream":
						for range 1500 {
							d.rpc.receive(t.Context(), []byte(`{"method":"item/agentMessage/delta","params":{"turnId":"turn","delta":"x"}}`))
						}
						if notify, dirty := d.rpc.updates(); notify || dirty {
							t.Fatal("stream filled the notification queue")
						}
					case "completion during read":
						d.rpc.receive(t.Context(), []byte(`{"method":"turn/completed","params":{"turn":{"id":"turn","status":"completed"}}}`))
					case "item/started", "item/completed":
						d.rpc.receive(t.Context(), []byte(`{"method":"`+scenario+`","params":{"turnId":"turn","item":{"id":"tool","type":"commandExecution","command":"pwd"}}}`))
					case "usage":
						d.rpc.receive(t.Context(), []byte(`{"method":"thread/tokenUsage/updated","params":{"threadId":"thread","turnId":"turn","tokenUsage":{"total":{"inputTokens":2,"outputTokens":1,"totalTokens":3}}}}`))
					}
					write(raw)
				}
				if scenario == "slow early read" {
					d.rpc.timeout = time.Second
					time.Sleep(500 * time.Millisecond)
					d.readAt = time.Time{}
				} else {
					time.Sleep(time.Second)
				}
				if scenario == "notification gap" {
					d.rpc.markDirty()
				}
				if scenario == "start before read" || scenario == "notification gap" {
					d.rpc.receive(t.Context(), start)
				}
				if scenario == "completion during read" {
					check(session.Completed)
					return
				}
				check(session.Running)
				box.stream.write = write
				if scenario != "slow early read" {
					time.Sleep(time.Second)
				}
				if !d.HasUpdates() {
					t.Fatal("confirmation read lost")
				}
				thread.Turns[0].Status = "completed"
				check(session.Completed)
			})
		})
	}
}

func TestInterruptionDuringJournalRead(t *testing.T) {
	for _, scenario := range []string{"start", "completion", "retry after completion"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				thread := Thread{ID: "thread", Turns: []NativeTurn{{ID: "turn", Status: "interrupted"}}}
				d, box, _ := fixtureDriver(t, &thread)
				if s, err := d.Snapshot(t.Context(), thread.ID, nil, 0); err != nil || s.Turns[0].Status != session.Running {
					t.Fatal(s, err)
				}
				d.Committed()
				time.Sleep(time.Second)
				path := "/rollout.jsonl"
				complete := []byte(`{"method":"turn/completed","params":{"turn":{"id":"turn","status":"completed"}}}`)
				if scenario == "retry after completion" {
					write := box.stream.write
					box.stream.write = func(raw []byte) {
						d.rpc.receive(t.Context(), complete)
						write(raw)
					}
					box.run = func(context.Context, string) ([]byte, error) { return nil, os.ErrInvalid }
					if _, err := d.Snapshot(t.Context(), thread.ID, &path, 0); err == nil {
						t.Fatal("expected journal failure")
					}
					box.stream.write = write
				}
				want := session.Completed
				box.run = func(context.Context, string) ([]byte, error) {
					switch scenario {
					case "start":
						want = session.Running
						d.rpc.receive(t.Context(), []byte(`{"method":"turn/started","params":{"turn":{"id":"turn","status":"inProgress"}}}`))
					case "completion":
						d.rpc.receive(t.Context(), complete)
					}
					return []byte(`{"exhausted":true}`), nil
				}
				s, err := d.Snapshot(t.Context(), thread.ID, &path, 0)
				if err != nil || len(s.Turns) != 1 || s.Turns[0].Status != want {
					t.Fatalf("want %s, got %+v, %v", want, s.Turns, err)
				}
			})
		})
	}
}

func TestInterruptionJournalActivityBetweenReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		thread := Thread{ID: "thread", Turns: []NativeTurn{{ID: "old", Status: "completed"}, {ID: "new", Status: "interrupted"}}}
		d, box, reads := fixtureDriver(t, &thread)
		if _, err := d.Snapshot(t.Context(), thread.ID, nil, 0); err != nil {
			t.Fatal(err)
		}
		time.Sleep(990 * time.Millisecond)
		box.run = func(context.Context, string) ([]byte, error) {
			return []byte(`{"turn":{"id":"new","status":"inProgress","offset":42},"exhausted":true}`), nil
		}
		d.rpc.receive(t.Context(), []byte(`{"method":"item/completed","params":{"turnId":"old","item":{"id":"msg","type":"userMessage"}}}`))
		if _, err := d.Snapshot(t.Context(), thread.ID, new("/rollout.jsonl"), 0); err != nil || *reads != 1 {
			t.Fatal(err, *reads)
		}
		time.Sleep(10 * time.Millisecond)
		if d.HasUpdates() {
			t.Fatal("journal activity did not extend the confirmation deadline")
		}
	})
}

func TestInterruptionWithFreshRolloutStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "turn", Status: "interrupted"}}}
	d, _, _ := fixtureDriver(t, &thread)
	records := ""
	for i, record := range []string{
		"",
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}`,
		`{"type":"compacted","payload":{"message":"summary"}}`,
		`{"type":"token_usage_record","payload":{"turn_id":"turn"}}`,
		"",
	} {
		want := session.Running
		if record != "" {
			records += record + "\n"
			if err := os.WriteFile(path, []byte(records), 0600); err != nil {
				t.Fatal(err)
			}
		} else if i > 0 {
			want = session.Cancelled
		}
		d.readAt, d.confirmAt = time.Time{}, time.Time{}
		s, err := d.Snapshot(t.Context(), thread.ID, nil, 0)
		if err != nil || len(s.Turns) != 1 || s.Turns[0].Status != want {
			t.Fatalf("read %d: want %s, got %+v, %v", i, want, s.Turns, err)
		}
		d.Committed()
	}
}

func TestInterruptionStreamDuringFirstRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		thread := Thread{ID: "thread", Turns: []NativeTurn{{ID: "turn", Status: "interrupted"}}}
		d, box, reads := fixtureDriver(t, &thread)
		d.divergenceReads = 2
		d.journalIDs["missing"] = true
		box.run = func(_ context.Context, cmd string) ([]byte, error) {
			if strings.Contains(cmd, "\noffline()\n") {
				time.Sleep(1100 * time.Millisecond)
				d.rpc.receive(t.Context(), []byte(`{"method":"item/agentMessage/delta","params":{"turnId":"turn","delta":"x"}}`))
				return []byte(`{"turns":[{"id":"old","status":"completed","items":[{"type":"userMessage","id":"missing"}]}]}`), nil
			}
			return []byte(`{"exhausted":true}`), nil
		}
		for range 2 {
			s, err := d.Snapshot(t.Context(), thread.ID, new("/rollout.jsonl"), 0)
			if err != nil || len(s.Turns) == 0 || s.Turns[0].Status != session.Running || *reads != 1 {
				t.Fatal(s, err, *reads)
			}
			d.Committed()
		}
	})
}

func TestInterruptionWithQueuedCompletionSkipsOfflineScan(t *testing.T) {
	thread := Thread{ID: "thread", Turns: []NativeTurn{{ID: "turn", Status: "interrupted"}}}
	d, box, _ := fixtureDriver(t, &thread)
	if _, err := d.Snapshot(t.Context(), thread.ID, nil, 0); err != nil {
		t.Fatal(err)
	}
	d.Committed()
	d.readAt, d.confirmAt = time.Time{}, time.Time{}
	d.rpc.receive(t.Context(), []byte(`{"method":"turn/completed","params":{"turn":{"id":"turn","status":"completed"}}}`))
	box.run = func(_ context.Context, cmd string) ([]byte, error) {
		if strings.Contains(cmd, "\noffline()\n") {
			t.Fatal("unexpected offline read")
		}
		return []byte(`{"exhausted":true}`), nil
	}
	s, err := d.Snapshot(t.Context(), thread.ID, new("/rollout.jsonl"), 0)
	if err != nil || len(s.Turns) != 1 || s.Turns[0].Status != session.Completed {
		t.Fatal(s, err)
	}
}

func TestInterruptionDuringMissingItemRecovery(t *testing.T) {
	for _, scenario := range []string{"start", "completed", "failed", "incremental item", "recovered item"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			const old = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"old"}}
{"type":"event_msg","payload":{"type":"item_completed","turn_id":"old","item":{"type":"AgentMessage","id":"msg","content":[{"text":"old"}]}}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"old"}}
`
			const start = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"new"}}` + "\n"
			const item = `{"type":"event_msg","payload":{"type":"item_completed","turn_id":"new","item":{"type":"AgentMessage","id":"progress","content":[{"text":"working"}]}}}` + "\n"
			initial := old
			if strings.HasSuffix(scenario, "item") {
				initial += start
			}
			if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
				t.Fatal(err)
			}
			thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "old", Status: "completed"}, {ID: "new", Status: "interrupted"}}}
			d, box, _ := fixtureDriver(t, &thread)
			want := session.Running
			box.run = func(ctx context.Context, cmd string) ([]byte, error) {
				if strings.Contains(cmd, "\noffline()\n") {
					next := start
					switch scenario {
					case "completed":
						want = session.Completed
						next += `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"new"}}` + "\n"
					case "failed":
						want = session.Failed
						next += `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"new","error":{"message":"failed request"}}}` + "\n"
					case "incremental item", "recovered item":
						next += item
					}
					if err := os.WriteFile(path, []byte(old+next), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return exec.CommandContext(ctx, "sh", "-c", cmd).Output()
			}
			for i := range 3 {
				if i == 2 && scenario == "incremental item" {
					if err := os.WriteFile(path, []byte(initial+item), 0600); err != nil {
						t.Fatal(err)
					}
				}
				d.readAt, d.confirmAt = time.Time{}, time.Time{}
				s, err := d.Snapshot(t.Context(), thread.ID, nil, 0)
				if err != nil || len(s.Turns) != 2 {
					t.Fatal(s, err)
				}
				if i == 2 && (s.Turns[1].Status != want || (want == session.Failed && s.Turns[1].ErrorMessage != "failed request")) {
					t.Fatalf("want %s, got %+v", want, s.Turns[1])
				}
				d.Committed()
			}
		})
	}
}

func TestInterruptionAfterJournalReconnect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	thread := Thread{ID: "thread", Path: &path, Turns: []NativeTurn{{ID: "turn", Status: "interrupted"}}}
	d, box, _ := fixtureDriver(t, &thread)
	box.run = func(context.Context, string) ([]byte, error) { return []byte(`{"exhausted":true}`), nil }
	if s, err := d.Snapshot(t.Context(), thread.ID, nil, 0); err != nil || s.Turns[0].Status != session.Running {
		t.Fatal(s, err)
	}
	d.Committed()
	d.readAt, d.confirmAt = time.Time{}, time.Time{}
	box.run = func(context.Context, string) ([]byte, error) {
		d.rpc.receive(t.Context(), []byte(`{"method":"turn/completed","params":{"turn":{"id":"turn","status":"completed"}}}`))
		return nil, os.ErrInvalid
	}
	if _, err := d.Snapshot(t.Context(), thread.ID, nil, 0); err == nil {
		t.Fatal("expected journal failure")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	const rollout = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}
{"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn","item":{"type":"AgentMessage","id":"answer","content":[{"text":"done"}]}}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn"}}
`
	if err := os.WriteFile(path, []byte(rollout), 0600); err != nil {
		t.Fatal(err)
	}
	fresh, _, _ := fixtureDriver(t, &thread)
	// The RPC also omitted the answer. Wait for normal missing-item recovery.
	for range 2 {
		if s, err := fresh.Snapshot(t.Context(), thread.ID, nil, 0); err != nil || s.Turns[0].Status != session.Running {
			t.Fatal(s, err)
		}
		fresh.Committed()
	}
	s, err := fresh.Snapshot(t.Context(), thread.ID, nil, 0)
	if err != nil || len(s.Turns) != 1 || s.Turns[0].Status != session.Completed || len(s.Turns[0].Items) != 1 || s.Turns[0].Items[0].Text != "done" {
		t.Fatalf("lost committed completion on reconnect: %+v, %v", s.Turns, err)
	}
}

func TestConfirmedEmptyInterruption(t *testing.T) {
	for _, source := range []string{"completedAt", "turn/completed"} {
		t.Run(source, func(t *testing.T) {
			thread := Thread{ID: "thread", Turns: []NativeTurn{{ID: "turn", Status: "interrupted"}}}
			d, _, _ := fixtureDriver(t, &thread)
			if source == "completedAt" {
				if err := json.Unmarshal([]byte(`{"completedAt":1797521028}`), &thread.Turns[0]); err != nil {
					t.Fatal(err)
				}
			} else {
				d.rpc.receive(t.Context(), []byte(`{"method":"turn/completed","params":{"turn":{"id":"turn","status":"interrupted"}}}`))
			}
			for range 2 {
				s, err := d.Snapshot(t.Context(), thread.ID, nil, 0)
				if err != nil || len(s.Turns) != 1 || s.Turns[0].Status != session.Cancelled {
					t.Fatalf("expected immediate cancellation, got %+v, %v", s.Turns, err)
				}
				d.rpc.markDirty()
			}
		})
	}
}

func TestNotificationsAvoidPollingAndKeepInterruptedStart(t *testing.T) {
	thread := Thread{ID: "thread", Turns: []NativeTurn{{ID: "turn", Status: "inProgress"}}}
	d, _, reads := fixtureDriver(t, &thread)
	if _, err := d.Snapshot(t.Context(), thread.ID, nil, 0); err != nil {
		t.Fatal(err)
	}
	d.rpc.receive(t.Context(), []byte(`{"method":"item/started","params":{"turnId":"turn","item":{"id":"tool","type":"commandExecution","status":"inProgress","command":"sleep 30"}}}`))
	snapshot, err := d.Snapshot(t.Context(), thread.ID, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if *reads != 1 || len(snapshot.Turns[0].Items) != 1 {
		t.Fatal("notification triggered full read or lost item")
	}
	d.rpc.receive(t.Context(), []byte(`{"method":"turn/completed","params":{"turn":{"id":"turn","status":"interrupted"}}}`))
	snapshot, err = d.Snapshot(t.Context(), thread.ID, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if *reads != 2 || snapshot.Turns[0].Status != session.Cancelled || len(snapshot.Turns[0].Items) != 1 || snapshot.Turns[0].Items[0].Status != "unknown" {
		t.Fatalf("interrupted start lost: %#v", snapshot)
	}
}
