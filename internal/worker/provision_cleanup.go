package worker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/harness"
	"github.com/orpheus-agents/orpheus/internal/store"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

// Never discard a newer observation, even if the operation ID is unchanged.
func sameCheck(current, attempt store.Operation) bool {
	return current.Status == attempt.Status && current.NextCheckAt != nil && attempt.NextCheckAt != nil &&
		current.NextCheckAt.Equal(*attempt.NextCheckAt) && current.CheckAttempts == attempt.CheckAttempts
}

func (e *Executor) closeEmptyCreate(ctx context.Context, attempt store.Operation, started time.Time) error {
	err := e.Store.Mutate(ctx, e.ID, true, func(tx pgx.Tx, r *store.SessionRecord) error {
		q := db.New(tx)
		ops, err := q.OpenSandboxCreates(ctx, e.ID)
		if err != nil {
			return err
		}
		if len(ops) != 1 || ops[0].ID != attempt.ID || !sameCheck(ops[0], attempt) {
			return errProvisionWait
		}
		o := ops[0]
		if o.AbandonedAt == nil || (o.Status != "uncertain" && o.Status != "sending") ||
			started.Before(createDeadline(o)) || r.SandboxID != nil || r.LaunchID != nil || r.ProcessID != nil ||
			(r.SandboxError != nil && r.SandboxError.Code == "sandbox_provision_conflict") {
			return errProvisionWait
		}
		result, err := decodeResult(o)
		if err != nil {
			return err
		}
		if result.SandboxID != "" || result.Adopted || result.Conflict {
			return errProvisionWait
		}
		owners, err := q.SandboxCreateOwner(ctx, o.ID)
		if err != nil {
			return err
		}
		if len(owners) != 1 || !owners[0].Status.Terminal() || owners[0].ExecutionStartedAt != nil ||
			(owners[0].Error != nil && owners[0].Error.Code == "sandbox_provision_conflict") {
			return errProvisionWait
		}
		active, err := store.ActiveRun(ctx, tx, e.ID)
		if err != nil {
			return err
		}
		work, err := q.ProvisionHasWork(ctx, e.ID)
		if err != nil {
			return err
		}
		if active != nil || work == nil || *work {
			return errProvisionWait
		}
		o.Status, o.NextCheckAt, o.DeadlineAt = "failed", nil, new(createDeadline(o))
		if err := store.SaveOperation(ctx, tx, &o); err != nil {
			return err
		}
		r.SlotReserved = false
		return store.UpdateSandbox(ctx, tx, r, func(r *store.SessionRecord) {
			r.SandboxState = "unavailable"
			r.SandboxLastKnownState = new("unavailable")
			r.SandboxError = nil
		})
	})
	if err == nil {
		slog.WarnContext(ctx, "Released abandoned sandbox creation after empty lookup", "session_id", e.ID, "operation_id", attempt.ID, "age", e.now().Sub(attempt.CreatedAt), "checks", attempt.CheckAttempts)
	}
	return err
}

func (e *Executor) settleProvision(ctx context.Context, o store.Operation) error {
	adopted := false
	if o.RunID == nil && o.AbandonedAt == nil {
		err := e.Store.Mutate(ctx, e.ID, false, func(tx pgx.Tx, record *store.SessionRecord) error {
			current, err := db.New(tx).GetSessionOperation(ctx, db.GetSessionOperationParams{ID: o.ID, SessionID: e.ID})
			if err != nil {
				return err
			}
			adopted, err = adoptLegacyCreate(ctx, tx, record, &current)
			return err
		})
		if err != nil || adopted {
			return err
		}
	}
	owners, err := db.New(e.Store.Pool).SandboxCreateOwner(ctx, o.ID)
	if err != nil {
		return err
	}
	work, err := db.New(e.Store.Pool).ProvisionHasWork(ctx, e.ID)
	if err != nil {
		return err
	}
	if len(owners) != 1 || (work != nil && *work) {
		return e.state(ctx, "unavailable", provisionProblem("sandbox_provision_conflict", "Sandbox creation ownership is ambiguous; reconciliation requires investigation."))
	}
	if o.AbandonedAt == nil {
		if !owners[0].Status.Terminal() {
			return errProvisionWait
		}
		return e.abandonProvision(ctx, owners[0].ID, o.ID, nil)
	}
	result, err := decodeResult(o)
	if err != nil {
		return err
	}
	if result.Conflict {
		return e.state(ctx, "unavailable", provisionProblem("sandbox_provision_conflict", "Multiple sandboxes match the creation operation."))
	}
	if result.SandboxID == "" {
		result, err = e.findProvision(ctx, o)
		if failure, ok := errors.AsType[*harness.ExecutionError](err); ok {
			return e.state(ctx, "unavailable", provisionProblem(failure.Code, failure.Message))
		}
		if err != nil {
			return err
		}
	}
	if result.SandboxID == "" {
		return errProvisionWait
	}
	if err := e.Store.Mutate(ctx, e.ID, false, func(tx pgx.Tx, record *store.SessionRecord) error {
		return store.UpdateSandbox(ctx, tx, record, func(r *store.SessionRecord) {
			r.SandboxID = new(result.SandboxID)
			r.SandboxState = "unavailable"
			r.SandboxError = provisionProblem("sandbox_cleanup_pending", "Abandoned sandbox deletion is pending.")
		})
	}); err != nil {
		return err
	}
	params := struct {
		SandboxID         string    `json:"sandbox_id"`
		CreateOperationID uuid.UUID `json:"create_operation_id"`
	}{result.SandboxID, o.ID}
	deletion, err := e.operation(ctx, "sandbox_delete", &owners[0].ID, nil, params)
	if err != nil {
		return err
	}
	// A different deletion for this run cannot prove this Create was cleaned up.
	var previous struct {
		SandboxID         string    `json:"sandbox_id"`
		CreateOperationID uuid.UUID `json:"create_operation_id"`
	}
	if err := json.Unmarshal(deletion.Parameters, &previous); err != nil || previous.SandboxID != params.SandboxID || previous.CreateOperationID != params.CreateOperationID {
		return e.state(ctx, "unavailable", provisionProblem("sandbox_provision_conflict", "Sandbox deletion does not match the abandoned creation."))
	}
	if deletion.Status != "confirmed" {
		due, err := e.reserveCheck(ctx, &deletion)
		if err != nil {
			return err
		}
		if !due {
			return errProvisionWait
		}
		if err := e.opStatus(ctx, deletion.ID, "sending", nil); err != nil {
			return err
		}
		e.Disconnect()
		callCtx, cancel := e.provisionContext(ctx, deletion)
		callErr := e.Platform.Delete(callCtx, result.SandboxID)
		cancel()
		if callErr != nil && !errors.Is(callErr, harness.ErrNotFound) {
			if err := e.saveProvisionResult(ctx, deletion, "uncertain", nil, callErr); err != nil {
				return err
			}
			return errProvisionWait
		}
	}
	return e.Store.Mutate(ctx, e.ID, true, func(tx pgx.Tx, record *store.SessionRecord) error {
		current, err := db.New(tx).GetSessionOperation(ctx, db.GetSessionOperationParams{ID: deletion.ID, SessionID: e.ID})
		if err != nil {
			return err
		}
		current.Status, current.NextCheckAt = "confirmed", nil
		if err := store.SaveOperation(ctx, tx, &current); err != nil {
			return err
		}
		outstanding, err := openCreate(ctx, tx, e.ID)
		if err != nil {
			return err
		}
		active, err := store.ActiveRun(ctx, tx, e.ID)
		if err != nil {
			return err
		}
		if outstanding == nil && active == nil {
			record.SlotReserved = false
			return store.UpdateSandbox(ctx, tx, record, func(r *store.SessionRecord) { r.SandboxError = nil })
		}
		return nil
	})
}
