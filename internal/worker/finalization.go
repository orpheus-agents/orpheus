package worker

import (
	"context"
	"errors"
	"path"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/harness"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

// Limit each stop attempt. Allow a retry during each of TERM, KILL and
// result collection plus a poll before each transition.
const (
	finalHookConnect = 2 * time.Second
	finalHookAttempt = 4 * time.Second
)

// A running script can still publish its result during TERM and KILL.
// Bound the entire stop sequence even when the first guest read always fails.
func (e *Executor) finalizationEnd(h store.HookExecution) time.Time {
	end := *h.DeadlineAt
	if h.Status == "running" {
		end = end.Add(e.Store.Settings.CancelGrace + hookKillResultWait + 3*(finalHookConnect+finalHookAttempt+time.Second))
	}
	return end
}

// Wake at the execution deadline and leave room for a fresh observation
// after a stalled RPC during the stop sequence.
func (e *Executor) finalHookBudget(h store.HookExecution, now time.Time) time.Duration {
	if now.Before(*h.DeadlineAt) {
		return h.DeadlineAt.Sub(now)
	}
	left := e.finalizationEnd(h).Sub(now)
	return min(left, finalHookConnect+finalHookAttempt)
}

func (e *Executor) finalizeRun(ctx context.Context, record store.SessionRecord, run store.RunRecord) error {
	h, err := e.Store.Hook(ctx, run.ID, "after_run")
	if err != nil {
		return err
	}
	if h == nil || run.AgentStatus == nil {
		return harness.ErrUncertain
	}
	if h.Status == "pending" || h.Status == "running" {
		if h.DeadlineAt == nil {
			// Workers predating the preparation deadline left pending hooks without a clock.
			return e.Store.ChangeHook(ctx, e.ID, run.ID, h.Name, func(current *store.HookExecution, r *store.RunRecord) error {
				if r.Status == session.Finalizing && current.DeadlineAt == nil && (current.Status == "pending" || current.Status == "running") {
					start := e.now()
					if current.StartedAt != nil {
						start = *current.StartedAt
					}
					current.DeadlineAt = new(start.Add(time.Duration(record.Configuration.Public.Hooks.TimeoutSeconds) * time.Second))
				}
				return nil
			})
		}
		now := e.now()
		stopping := h.Status == "running" && !now.Before(*h.DeadlineAt)
		remaining := e.finalHookBudget(*h, now)
		if stopping && h.CancelAttemptedAt == nil {
			// Claim the first recovery observation before guest I/O. If the
			// worker was down for the entire stop window, collect a published
			// result once. Restarts cannot extend an exhausted window.
			claim, err := e.operation(ctx, "after_run_recovery", &run.ID, nil, nil)
			if err != nil {
				return err
			}
			if claim.Status == "pending" {
				if err := e.opStatus(ctx, claim.ID, "confirmed", nil); err != nil {
					return err
				}
				if remaining <= 0 {
					e.recoverFinalResult(ctx, record, run, *h)
				}
			}
		}
		if remaining <= 0 {
			return e.finishFinalization(ctx, run.ID)
		}
		guest, cancel := context.WithTimeout(ctx, remaining)
		defer cancel()
		done, err := e.advanceFinalHook(guest, record, run, stopping)
		// Tick's generic absence check has no finalization deadline.
		if errors.Is(err, harness.ErrNotFound) && record.SandboxID != nil {
			_, infoErr := e.Platform.Info(guest, *record.SandboxID)
			if errors.Is(infoErr, harness.ErrNotFound) {
				return harness.FailureCause("sandbox_lost", "Sandbox is no longer available.", err)
			}
			err = harness.ErrUncertain
		}
		if ctx.Err() == nil && !e.now().Before(e.finalizationEnd(*h)) {
			return e.finishFinalization(ctx, run.ID)
		}
		if err != nil || !done {
			return err
		}
	}
	return e.finishFinalization(ctx, run.ID)
}

func (e *Executor) recoverFinalResult(ctx context.Context, record store.SessionRecord, run store.RunRecord, h store.HookExecution) {
	if record.Workspace == nil || record.SandboxID == nil {
		return
	}
	guest, cancel := context.WithTimeout(ctx, finalHookConnect+finalHookAttempt)
	defer cancel()
	if err := e.ensureSandbox(guest, &record, &run); err != nil {
		return
	}
	raw, found, err := e.sandboxFile(guest, path.Join(hookDir(record, h.ID), "result.json"))
	if err == nil && found {
		// finishFinalization re-reads the committed result even if cleanup failed.
		_ = e.finishHookFromFile(guest, record, run, h, h.Name, raw)
	}
}

func (e *Executor) advanceFinalHook(ctx context.Context, record store.SessionRecord, run store.RunRecord, stopping bool) (bool, error) {
	connect := ctx
	if stopping {
		var cancel context.CancelFunc
		connect, cancel = context.WithTimeout(ctx, finalHookConnect)
		defer cancel()
	}
	if err := e.ensureSandbox(connect, &record, &run); err != nil {
		return false, err
	}
	if stopping {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, finalHookAttempt)
		defer cancel()
	}
	if err := e.preparePaths(ctx, &record); err != nil {
		return false, err
	}
	done, _, err := e.runHook(ctx, record, run, "after_run")
	return done, err
}

// Re-read the hook under the session lock. A durable result wins even if
// guest cleanup timed out. No guest connection is needed to finish it.
func (e *Executor) finishFinalization(ctx context.Context, rid uuid.UUID) error {
	return e.Store.Mutate(ctx, e.ID, false, func(tx pgx.Tx, r *store.SessionRecord) error {
		run, err := store.GetRun(ctx, tx, e.ID, rid)
		if err != nil || run.Status != session.Finalizing || run.AgentStatus == nil {
			return err
		}
		h, err := db.New(tx).GetHookExecution(ctx, db.GetHookExecutionParams{RunID: rid, Name: "after_run"})
		if err != nil {
			return err
		}
		// A timed-out Start reserves a running attempt before the RPC.
		// Without a confirmed script start or a result, a late process
		// could still start in a sandbox returned to the session.
		unconfirmed := h.StartedAttempt == nil && h.Error != nil && h.Error.Code == "hook_timeout" && h.OutputCompleteness == "unavailable"
		expired := h.Status == "pending" || h.Status == "running"
		if expired {
			if h.DeadlineAt == nil || e.now().Before(e.finalizationEnd(h)) {
				return nil
			}
			h.Status, h.OutputCompleteness = "failed", "unavailable"
			h.FinishedAt = new(e.now())
			h.StopReason = new("timeout")
			h.Error = hookProblem(h.Name, "hook_timeout", "Hook exceeded its deadline.")
			if err := store.SaveHook(ctx, tx, h); err != nil {
				return err
			}
		}
		if (expired || unconfirmed) && r.SandboxID != nil {
			if err := e.queueSandboxDeletion(ctx, tx, r, rid); err != nil {
				return err
			}
		}
		status, problem := *run.AgentStatus, run.AgentError
		if status == session.Completed && h.Error != nil {
			status, problem = session.Failed, h.Error
		}
		return store.Finish(ctx, tx, r, &run, status, problem, run.StopMethod)
	})
}
