//go:build integration

package worker

import (
	"context"
	"errors"
	"io"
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
