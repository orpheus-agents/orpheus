//go:build integration

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/orpheus-agents/orpheus/internal/harness"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store"
)

type offlineGuest struct {
	*hookRemote
	probes int
}

func (b *offlineGuest) Connect(ctx context.Context, id string, d time.Duration) (harness.Sandbox, error) {
	_, err := b.hookRemote.Connect(ctx, id, d)
	return b, err
}
func (b *offlineGuest) Run(ctx context.Context, _ string) ([]byte, error) { return nil, b.timeout(ctx) }
func (b *offlineGuest) Read(ctx context.Context, _ string) (io.ReadCloser, error) {
	return nil, b.timeout(ctx)
}
func (b *offlineGuest) timeout(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("unbounded guest I/O")
	}
	b.probes++
	return context.DeadlineExceeded
}

func TestFinalizationDeadline(t *testing.T) {
	for _, outcome := range []session.Status{session.Failed, session.Cancelled, session.Completed} {
		t.Run(string(outcome), func(t *testing.T) {
			ctx := t.Context()
			s, box, a, e := setupHooks(t, true, false)
			tickUntil(t, e, func() bool { return box.starts == 1 })
			box.autoResult = false
			if outcome == session.Failed {
				if err := e.failure(ctx, &harness.ExecutionError{Code: "credentials_unavailable", Message: "fixture"}); err != nil {
					t.Fatal(err)
				}
			} else {
				if outcome == session.Cancelled {
					if _, err := s.Cancel(ctx, a.SessionID, a.RunID); err != nil {
						t.Fatal(err)
					}
				}
				complete(box.remote)
				box.turns[0].Status = outcome
				tickUntil(t, e, func() bool { return len(box.invoked) == 3 })
			}
			h, err := s.Hook(ctx, a.RunID, "after_run")
			if err != nil || h == nil || h.DeadlineAt == nil || (h.StartedAt == nil) != (outcome == session.Failed) {
				t.Fatal(h, err)
			}
			end := e.finalizationEnd(*h)
			now := end.Add(-time.Second)
			offline := &offlineGuest{hookRemote: box}
			restart := func() {
				e.Disconnect()
				e = executor(a.SessionID, s, box.remote)
				e.Platform = offline
				e.clock = func() time.Time { return now }
				t.Cleanup(e.Disconnect)
			}
			for range 2 {
				restart()
				if err := e.Tick(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			}
			restart()
			now = end
			tick(t, e)
			rec, active, err := s.Read(ctx, a.SessionID)
			if err != nil || active != nil || !rec.SlotReserved || rec.SandboxState != "deleting" || offline.probes != 2 || box.resumes != 2 {
				t.Fatal("expired finalization reconnected or released prematurely", err)
			}
			run, err := s.Run(ctx, a.SessionID, a.RunID)
			if err != nil || run.AgentStatus == nil || *run.AgentStatus != outcome || run.Hooks[2].Status != "failed" || run.Hooks[2].Error.Code != "hook_timeout" {
				t.Fatal(run, err)
			}
			switch outcome {
			case session.Failed:
				if run.Status != session.Failed || run.Error.Code != "credentials_unavailable" || run.Hooks[2].StartedAt != nil || len(box.invoked) != 2 {
					t.Fatal(run)
				}
			case session.Cancelled:
				if run.Status != session.Cancelled || run.StopReason == nil || *run.StopReason != "user_request" || run.StopMethod == nil || run.Error != nil {
					t.Fatal(run)
				}
			case session.Completed:
				if run.Status != session.Failed || run.Error.Code != "hook_timeout" || run.FinalMessage == nil || run.FinalMessage.Text != "DONE" {
					t.Fatal(run)
				}
			}
			box.lostDelete = true
			restart()
			tick(t, e)
			rec, _, err = s.Read(ctx, a.SessionID)
			if err != nil || !rec.SlotReserved || box.deletes != 1 {
				t.Fatal("lost delete released slot", err)
			}
			restart()
			tick(t, e)
			rec, _, err = s.Read(ctx, a.SessionID)
			if err != nil || rec.SlotReserved || box.deletes != 2 || box.resumes != 2 || box.pauses != 0 {
				t.Fatal("deletion did not settle", err)
			}
		})
	}
}

func TestFinalizationLegacyDeadlineAndDurableResult(t *testing.T) {
	ctx := t.Context()
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	if err := e.failure(ctx, &harness.ExecutionError{Code: "harness_failed", Message: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeHook(ctx, a.SessionID, a.RunID, "after_run", func(h *store.HookExecution, _ *store.RunRecord) error { h.DeadlineAt = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	e.clock = func() time.Time { return now }
	tick(t, e)
	h, err := s.Hook(ctx, a.RunID, "after_run")
	if err != nil || h.StartedAt != nil || h.DeadlineAt == nil || !h.DeadlineAt.Equal(now.Add(300*time.Second)) {
		t.Fatal(h, err)
	}
	tick(t, e)
	started, err := s.Hook(ctx, a.RunID, "after_run")
	if err != nil || started.Status != "running" || !started.DeadlineAt.Equal(*h.DeadlineAt) {
		t.Fatal(started, err)
	}
	if err := s.ChangeHook(ctx, a.SessionID, a.RunID, "after_run", func(h *store.HookExecution, _ *store.RunRecord) error {
		h.Status = "completed"
		h.FinishedAt = &now
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.Disconnect()
	now = now.Add(time.Hour)
	tick(t, e)
	r, err := s.Run(ctx, a.SessionID, a.RunID)
	if err != nil || r.Status != session.Failed || r.Hooks[2].Status != "completed" || box.resumes != 0 || box.deletes != 0 {
		t.Fatal(r, err)
	}
}

type missingSandbox struct {
	*hookRemote
	checks int
}

func (b *missingSandbox) Info(ctx context.Context, _ string) (string, error) {
	b.checks++
	if b.checks == 1 {
		return "", harness.ErrNotFound
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestFinalizationBoundsAbsenceCheck(t *testing.T) {
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := e.failure(ctx, &harness.ExecutionError{Code: "harness_failed"}); err != nil {
		t.Fatal(err)
	}
	e.Disconnect()
	missing := &missingSandbox{hookRemote: box}
	e.Platform = missing
	if err := s.ChangeHook(ctx, a.SessionID, a.RunID, "after_run", func(h *store.HookExecution, _ *store.RunRecord) error {
		h.DeadlineAt = new(time.Now().Add(300 * time.Millisecond))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	rec, active, err := s.Read(ctx, a.SessionID)
	if err != nil || active != nil || rec.SandboxState != "deleting" || missing.checks != 2 {
		t.Fatal("absence check escaped hook budget", err)
	}
}

func TestFinalizationMinimalTimeoutInExecutor(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "failure", true: "upgrade"}[legacy], func(t *testing.T) {
			s, box, a, e := setupHooks(t, true, false)
			tickUntil(t, e, func() bool { return box.starts == 1 })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, err := s.Pool.Exec(ctx, `UPDATE sessions SET configuration=jsonb_set(configuration,'{public,hooks,timeout_seconds}','1')`); err != nil {
				t.Fatal(err)
			}
			if legacy {
				if err := e.failure(ctx, &harness.ExecutionError{Code: "harness_failed"}); err != nil {
					t.Fatal(err)
				}
				if err := s.ChangeHook(ctx, a.SessionID, a.RunID, "after_run", func(h *store.HookExecution, _ *store.RunRecord) error { h.DeadlineAt = nil; return nil }); err != nil {
					t.Fatal(err)
				}
			} else {
				box.snapshotError = harness.Failure("harness_failed", "fixture")
			}
			e.Run(ctx)
			run, err := s.Run(ctx, a.SessionID, a.RunID)
			if err != nil || run.Status != session.Failed || run.Hooks[2].Status != "completed" || box.deletes != 0 || box.pauses != 1 || len(box.invoked) != 3 {
				t.Fatal("healthy finalization missed the first poll", err)
			}
			if run.Hooks[2].DeadlineAt.Sub(*run.Hooks[2].StartedAt) > time.Second {
				t.Fatal("fixture did not exercise the minimum timeout")
			}
		})
	}
}

type stalledRead struct{ *hookRemote }

func (b *stalledRead) Read(ctx context.Context, _ string) (io.ReadCloser, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestFinalizationStallLeavesTimeToStop(t *testing.T) {
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	box.autoResult = false
	complete(box.remote)
	tickUntil(t, e, func() bool { return len(box.invoked) == 3 })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	h, err := s.Hook(ctx, a.RunID, "after_run")
	if err != nil {
		t.Fatal(err)
	}
	dir := path.Join("/home/template/.orpheus/hooks", h.ID.String())
	box.files[path.Join(dir, "started.json")], _ = json.Marshal(hookStarted{Attempt: 1, OperationID: h.ID.String(), WrapperPID: 200, HookPID: new(201)})
	box.processes = append(box.processes, harness.Process{PID: 200, Env: map[string]string{"ORPHEUS_HOOK_OPERATION_ID": h.ID.String()}})
	if err := s.ChangeHook(ctx, a.SessionID, a.RunID, h.Name, func(h *store.HookExecution, _ *store.RunRecord) error {
		h.DeadlineAt = new(time.Now().Add(250 * time.Millisecond))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.sandbox = &stalledRead{box}
	if err := e.Tick(ctx); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatal("read consumed the stop window", err)
	}
	e.Disconnect()
	tick(t, e)
	if len(box.signals) != 1 || !strings.Contains(box.signals[0], "-TERM 201") {
		t.Fatal(box.signals)
	}
	box.completeHook(h.ID.String(), h.Name)
	tick(t, e)
	run, err := s.Run(ctx, a.SessionID, a.RunID)
	if err != nil || run.Status != session.Failed || run.Error.Code != "hook_timeout" || box.deletes != 0 || run.Hooks[2].OutputCompleteness != "complete" {
		t.Fatal(run, err)
	}
}

type stalledStart struct{ *hookRemote }

func (b *stalledStart) Start(ctx context.Context, _ string, _ map[string]string, _ string) (harness.Stream, int, error) {
	<-ctx.Done()
	return nil, 0, ctx.Err()
}

func TestFinalizationUnconfirmedLaunchIsDeleted(t *testing.T) {
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := e.failure(ctx, &harness.ExecutionError{Code: "harness_failed"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeHook(ctx, a.SessionID, a.RunID, "after_run", func(h *store.HookExecution, _ *store.RunRecord) error {
		h.DeadlineAt = new(time.Now().Add(350 * time.Millisecond))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.sandbox = &stalledStart{box}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.Disconnect()
	s.Settings.CancelGrace = 0
	tick(t, e)
	if err := s.ChangeHook(ctx, a.SessionID, a.RunID, "after_run", func(h *store.HookExecution, _ *store.RunRecord) error {
		if h.StartAttempts != 1 || h.KillAttemptedAt == nil {
			t.Fatal("missing launch or stop attempt")
		}
		h.KillAttemptedAt = new(time.Now().Add(-hookKillResultWait))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	tick(t, e)
	run, err := s.Run(ctx, a.SessionID, a.RunID)
	if err != nil || run.Hooks[2].Error.Code != "hook_timeout" || box.deletes != 1 || box.pauses != 0 || len(box.invoked) != 2 {
		t.Fatal(run, err)
	}
}

func TestFinalizationRetriesStalledStop(t *testing.T) {
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	box.autoResult = false
	complete(box.remote)
	tickUntil(t, e, func() bool { return len(box.invoked) == 3 })
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	s.Settings.CancelGrace = 300 * time.Millisecond
	s.Settings.WorkerPoll = 50 * time.Millisecond
	h, err := s.Hook(ctx, a.RunID, "after_run")
	if err != nil {
		t.Fatal(err)
	}
	dir := path.Join("/home/template/.orpheus/hooks", h.ID.String())
	box.files[path.Join(dir, "started.json")], _ = json.Marshal(hookStarted{Attempt: 1, OperationID: h.ID.String(), WrapperPID: 200, HookPID: new(201)})
	box.processes = append(box.processes, harness.Process{PID: 200, Env: map[string]string{"ORPHEUS_HOOK_OPERATION_ID": h.ID.String()}})
	if err := s.ChangeHook(ctx, a.SessionID, a.RunID, h.Name, func(h *store.HookExecution, _ *store.RunRecord) error {
		h.DeadlineAt = new(time.Now().Add(-time.Millisecond))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.sandbox = &stalledRead{box}
	e.Run(ctx)
	run, err := s.Run(ctx, a.SessionID, a.RunID)
	if err != nil || run.Status != session.Failed || run.Error.Code != "hook_timeout" || len(box.signals) != 2 || !strings.Contains(box.signals[0], "-TERM") || !strings.Contains(box.signals[1], "-KILL") || box.pauses != 1 || box.deletes != 0 {
		t.Fatal(box.signals, err)
	}
}

func TestFinalizationCollectsPublishedResultAfterDowntime(t *testing.T) {
	ctx := t.Context()
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	complete(box.remote)
	tickUntil(t, e, func() bool { return len(box.invoked) == 3 })
	e.Disconnect()
	h, err := s.Hook(ctx, a.RunID, "after_run")
	if err != nil || h.Status != "running" {
		t.Fatal(h, err)
	}
	replacement := executor(a.SessionID, s, box.remote)
	replacement.Platform = box
	replacement.clock = func() time.Time { return e.finalizationEnd(*h).Add(time.Hour) }
	t.Cleanup(replacement.Disconnect)
	tick(t, replacement)
	tick(t, replacement)
	run, err := s.Run(ctx, a.SessionID, a.RunID)
	if err != nil || run.Status != session.Completed || run.Hooks[2].OutputCompleteness != "complete" || len(box.invoked) != 3 || box.deletes != 0 || box.pauses != 1 {
		t.Fatal("lost published result after downtime", run, err)
	}
}

type slowStopGuest struct {
	*hookRemote
	terms int
}

func (b *slowStopGuest) Connect(ctx context.Context, id string, d time.Duration) (harness.Sandbox, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(1400 * time.Millisecond):
	}
	_, err := b.hookRemote.Connect(ctx, id, d)
	return b, err
}
func (b *slowStopGuest) Read(ctx context.Context, name string) (io.ReadCloser, error) {
	if strings.HasSuffix(name, "/started.json") {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(800 * time.Millisecond):
		}
	}
	return b.hookRemote.Read(ctx, name)
}
func (b *slowStopGuest) Run(ctx context.Context, cmd string) ([]byte, error) {
	if strings.HasPrefix(cmd, "kill -TERM") {
		b.terms++
		if b.terms == 1 {
			return nil, context.DeadlineExceeded
		}
	}
	return b.hookRemote.Run(ctx, cmd)
}

func TestFinalizationRetriesTermAfterSlowReconnect(t *testing.T) {
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	box.autoResult = false
	complete(box.remote)
	tickUntil(t, e, func() bool { return len(box.invoked) == 3 })
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	s.Settings.CancelGrace = time.Second
	if err := s.ChangeHook(ctx, a.SessionID, a.RunID, "after_run", func(h *store.HookExecution, _ *store.RunRecord) error {
		dir := path.Join("/home/template/.orpheus/hooks", h.ID.String())
		box.files[path.Join(dir, "started.json")], _ = json.Marshal(hookStarted{Attempt: 1, OperationID: h.ID.String(), WrapperPID: 200, HookPID: new(201)})
		box.processes = append(box.processes, harness.Process{PID: 200, Env: map[string]string{"ORPHEUS_HOOK_OPERATION_ID": h.ID.String()}})
		h.DeadlineAt = new(time.Now().Add(-time.Millisecond))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b := &slowStopGuest{hookRemote: box}
	e.Platform = b
	e.sandbox = b
	if err := e.Tick(ctx); !errors.Is(err, context.DeadlineExceeded) || b.terms != 1 {
		t.Fatal(b.terms, err)
	}
	e.Disconnect()
	tick(t, e)
	if b.terms != 2 || len(box.signals) != 1 || !strings.Contains(box.signals[0], "-TERM") {
		t.Fatal(b.terms, box.signals)
	}
	time.Sleep(time.Second)
	tick(t, e)
	if len(box.signals) != 2 || !strings.Contains(box.signals[1], "-KILL") {
		t.Fatal(box.signals)
	}
}
