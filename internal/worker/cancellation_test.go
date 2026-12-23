//go:build integration

package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/internal/credentials"
	"github.com/orpheus-agents/orpheus/internal/harness"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store"
)

type disconnectedSandbox struct {
	*hookRemote
}

func (b disconnectedSandbox) Connect(ctx context.Context, _ string, _ time.Duration) (harness.Sandbox, error) {
	b.resumes++
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("unbounded reconnect")
	}
	return nil, harness.ErrUncertain
}

func TestCancellationWithoutSandboxAccess(t *testing.T) {
	for _, tc := range []struct {
		reason   string
		reusable bool
	}{
		{"run_timeout", true},
		{"user_request", false},
		{"token_limit", true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx := t.Context()
			s, box, a, e := setupHooksSession(t, tc.reusable, true, false)
			tickUntil(t, e, func() bool { return box.starts == 1 })
			switch tc.reason {
			case "run_timeout":
				if _, err := s.Pool.Exec(ctx, "UPDATE runs SET deadline_at=now()-interval '1 second' WHERE id=$1", a.RunID); err != nil {
					t.Fatal(err)
				}
			case "user_request":
				if _, err := s.Cancel(ctx, a.SessionID, a.RunID); err != nil {
					t.Fatal(err)
				}
			case "token_limit":
				box.usage = []harness.UsageReport{capReport("turn-1")}
				tick(t, e)
			}
			e.Disconnect()
			e.Platform = disconnectedSandbox{box}
			if err := e.Tick(ctx); !errors.Is(err, harness.ErrUncertain) {
				t.Fatal(err)
			}
			_, run, err := s.Read(ctx, a.SessionID)
			if err != nil || run == nil || run.Status != session.Cancelling || run.CancelAttemptedAt == nil || run.StopReason == nil || *run.StopReason != tc.reason {
				t.Fatal(run, err)
			}

			// A new worker must honor the original clock without renewing the lease.
			e = executor(a.SessionID, s, box.remote)
			e.Platform = disconnectedSandbox{box}
			defer e.Disconnect()
			now := run.CancelAttemptedAt.Add(2*time.Minute - time.Second)
			e.clock = func() time.Time { return now }
			if err := e.Tick(ctx); !errors.Is(err, harness.ErrUncertain) {
				t.Fatal(err)
			}
			now = now.Add(time.Second)
			resumes := box.resumes
			tick(t, e)
			view, err := s.Run(ctx, a.SessionID, a.RunID)
			if err != nil || view.Status != session.Cancelled || view.StopReason == nil || *view.StopReason != tc.reason || view.StopMethod == nil || *view.StopMethod != "forced" || view.Hooks[2].Status != "skipped" {
				t.Fatal(view, err)
			}
			record, active, err := s.Read(ctx, a.SessionID)
			if err != nil || active != nil || record.SandboxState != "deleting" || !record.SlotReserved {
				t.Fatal(record.SandboxState, active, err)
			}
			if tc.reusable {
				_, err = s.Accept(ctx, store.Admission{SessionID: a.SessionID, Key: uuid.New(), Messages: []session.TextMessage{{Text: "next"}}})
				if err == nil || err.Error() != "session_unavailable" {
					t.Fatal(err)
				}
			}

			// Simulate a lost Delete acknowledgement, then restart before retry.
			box.lostDelete = true
			tick(t, e)
			record, _, err = s.Read(ctx, a.SessionID)
			if err != nil || !record.SlotReserved || record.SandboxState != "deleting" || record.SandboxError == nil || record.SandboxError.Code != "sandbox_delete_failed" {
				t.Fatal(record.SandboxState, record.SandboxError, err)
			}
			again := executor(a.SessionID, s, box.remote)
			defer again.Disconnect()
			tick(t, again)
			record, _, err = s.Read(ctx, a.SessionID)
			if err != nil || record.SlotReserved || record.SandboxState != "deleted" || box.resumes != resumes || box.deletes != 2 || box.pauses != 0 {
				t.Fatal(record.SandboxState, box.resumes, box.deletes, box.pauses, err)
			}
		})
	}
}

type stalledProcesses struct{ *remote }

func (b stalledProcesses) Processes(ctx context.Context) ([]harness.Process, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("unbounded process listing")
	}
	return nil, harness.ErrUncertain
}

func TestCancellationWhenProcessListingFails(t *testing.T) {
	s, box, a, e := setup(t)
	ctx := t.Context()
	tick(t, e)
	if _, err := s.Cancel(ctx, a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	s.Settings.CancelGrace = 3 * time.Minute
	tick(t, e)
	_, run, err := s.Read(ctx, a.SessionID)
	if err != nil || run == nil || run.CancelAttemptedAt == nil {
		t.Fatal(run, err)
	}
	now := run.CancelAttemptedAt.Add(s.Settings.CancelGrace)
	e.clock = func() time.Time { return now }
	e.sandbox = stalledProcesses{box}
	if err := e.Tick(ctx); !errors.Is(err, harness.ErrUncertain) {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	tick(t, e)
	tick(t, e)
	view, err := s.Session(ctx, a.SessionID)
	if err != nil || view.Status != session.Cancelled || view.Sandbox.State != "deleted" || box.cancels != 1 || box.deletes != 1 || box.resumes != 0 {
		t.Fatal(view, box.cancels, box.deletes, box.resumes, err)
	}
}

type cancellationDriver struct {
	*fakeDriver
	t          *testing.T
	onSnapshot func()
}

func (d cancellationDriver) checkDeadline(ctx context.Context) {
	d.t.Helper()
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 2*time.Minute {
		d.t.Fatal("missing cancellation deadline", deadline)
	}
}

func (d cancellationDriver) Snapshot(ctx context.Context, thread string, path *string, offset int64) (harness.Snapshot, error) {
	if d.onSnapshot != nil {
		d.onSnapshot()
	} else {
		d.checkDeadline(ctx)
	}
	return d.fakeDriver.Snapshot(ctx, thread, path, offset)
}

func (d cancellationDriver) Interrupt(ctx context.Context, thread, turn string) error {
	d.checkDeadline(ctx)
	return d.fakeDriver.Interrupt(ctx, thread, turn)
}

func TestCancellationDuringAgentIO(t *testing.T) {
	for _, phase := range []string{"before_reconnect", "during_reconnect", "during_snapshot", "dispatch"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			s, box, a, e := setup(t)
			driver := &cancellationDriver{fakeDriver: &fakeDriver{r: box}, t: t}
			e.NewDriver = func(harness.Sandbox, store.SessionRecord, uuid.UUID, session.Credentials) harness.Driver {
				return driver
			}
			tick(t, e)
			_, run, err := s.Read(ctx, a.SessionID)
			if err != nil || run == nil || run.DeadlineAt == nil {
				t.Fatal(err)
			}
			if _, err := s.Accept(ctx, store.Admission{SessionID: a.SessionID, RunID: a.RunID, Key: uuid.New(), Messages: []session.TextMessage{{Text: "late steer"}}}); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			e.clock = func() time.Time { return now }
			expire := func() { now = *run.DeadlineAt }
			switch phase {
			case "before_reconnect":
				expire()
			case "during_reconnect":
				e.Disconnect()
				e.Platform = &provisionRemote{remote: box, afterConnect: expire}
			case "during_snapshot":
				driver.onSnapshot = expire
			case "dispatch":
				s.Settings.WorkerPoll = time.Minute
				driver.onSnapshot = func() {
					e.clock = func() time.Time {
						before := now
						expire()
						return before
					}
				}
			}
			tick(t, e)
			v, err := s.Run(ctx, a.SessionID, a.RunID)
			if err != nil || v.Status != session.Cancelling || v.StopReason == nil || *v.StopReason != "run_timeout" || box.steers != 0 || box.cancels != 1 {
				t.Fatal(v, box.steers, box.cancels, err)
			}
		})
	}
}

type missingThenStalled struct {
	*hookRemote
	lookups int
}

func (b *missingThenStalled) Info(ctx context.Context, _ string) (string, error) {
	b.lookups++
	if b.lookups == 1 {
		return "", harness.ErrNotFound
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestCancellationExpiresDuringIO(t *testing.T) {
	for _, phase := range []string{"lookup", "credentials", "poll"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			s, box, a, e := setupHooks(t, true, false)
			tickUntil(t, e, func() bool { return box.starts == 1 })
			e.Disconnect()
			if _, err := s.Cancel(ctx, a.SessionID, a.RunID); err != nil {
				t.Fatal(err)
			}
			s.Settings.CancelGrace = 2 * time.Minute
			s.Settings.WorkerPoll = time.Minute
			// Leave less than one poll for a retry or the fallback lookup.
			// Account initialization runs during grace, so advance its clock in the factory.
			stalled := &missingThenStalled{hookRemote: box}
			switch phase {
			case "lookup":
				e.Platform = stalled
			case "poll":
				e.Platform = disconnectedSandbox{box}
			case "credentials":
				cleanupAccount(t, s, a, new("/home/template/.codex"))
				e.NewAccount = func(context.Context, harness.Sandbox, string, session.Credentials) (credentials.Sync, error) {
					e.clock = func() time.Time { return time.Now().Add(4 * time.Minute) }
					return nil, errors.New("account setup expired")
				}
			}
			if phase != "credentials" {
				if _, err := s.Pool.Exec(ctx, "UPDATE runs SET cancel_attempted_at=now()-interval '179.5 seconds' WHERE id=$1", a.RunID); err != nil {
					t.Fatal(err)
				}
			}
			watchdog, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if phase == "poll" {
				e.Run(watchdog)
				if box.resumes < 1 || box.deletes != 1 || watchdog.Err() != nil {
					t.Fatal(box.resumes, box.deletes)
				}
			} else if err := e.Tick(watchdog); err != nil {
				t.Fatal(err)
			}
			if phase == "lookup" && stalled.lookups != 2 {
				t.Fatal(stalled.lookups)
			}
			view, err := s.Run(ctx, a.SessionID, a.RunID)
			if err != nil || view.Status != session.Cancelled || view.StopMethod == nil || *view.StopMethod != "forced" || view.Hooks[2].Status != "skipped" {
				t.Fatal(view, err)
			}
		})
	}
}

type stalledSnapshot struct {
	*fakeDriver
	advance func(time.Duration)
}

func (d stalledSnapshot) Snapshot(ctx context.Context, _ string, _ *string, _ int64) (harness.Snapshot, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return harness.Snapshot{}, errors.New("unbounded snapshot")
	}
	d.advance(time.Until(deadline))
	return harness.Snapshot{}, context.DeadlineExceeded
}

func TestGraceLeavesTimeForProcessKill(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	e.clock = func() time.Time { return now }
	s.Settings.CancelGrace = 3 * time.Second
	e.driver = stalledSnapshot{&fakeDriver{r: box}, func(d time.Duration) {
		if d > s.Settings.CancelGrace {
			t.Fatal("snapshot consumed kill budget", d)
		}
		now = now.Add(d + time.Second)
	}}
	e.Platform = &provisionRemote{remote: box, connectError: harness.ErrUncertain}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e.Run(ctx)
	view, err := s.Session(t.Context(), a.SessionID)
	if err != nil || view.Status != session.Cancelled || view.Sandbox.State != "paused" || len(box.killed) != 1 || box.deletes != 0 || box.cancels != 1 {
		t.Fatal(view, box.killed, box.deletes, err)
	}
}

func TestCancellationSurvivesAttachmentError(t *testing.T) {
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	e.Disconnect()
	cleanupAccount(t, s, a, new("/home/template/.codex"))
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	e.NewAccount = func(context.Context, harness.Sandbox, string, session.Credentials) (credentials.Sync, error) {
		return nil, errors.New("cannot initialize account")
	}
	err := e.Tick(t.Context())
	if _, fatal := errors.AsType[*harness.ExecutionError](err); fatal || !errors.Is(err, harness.ErrUncertain) {
		t.Fatal(err)
	}
	view, err := s.Run(t.Context(), a.SessionID, a.RunID)
	if err != nil || view.Status != session.Cancelling || view.AgentStatus != nil || view.Hooks[2].Status != "pending" {
		t.Fatal(view, err)
	}
	e.clock = func() time.Time { return time.Now().Add(time.Minute) }
	tick(t, e)
	view, err = s.Run(t.Context(), a.SessionID, a.RunID)
	if err != nil || len(box.killed) != 1 || view.Status != session.Finalizing || view.AgentStatus == nil || *view.AgentStatus != session.Cancelled {
		t.Fatal(view, box.killed, err)
	}
	e.clock = func() time.Time { return time.Now().Add(3 * time.Minute) }
	tickUntil(t, e, func() bool {
		view, err = s.Run(t.Context(), a.SessionID, a.RunID)
		return err == nil && view.Status.Terminal()
	})
	tick(t, e)
	if view.Status != session.Cancelled || view.Hooks[2].Status != "completed" || box.deletes != 0 {
		t.Fatal(view, box.deletes)
	}
}

func TestCancellationWhileHistoryIsUnavailable(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{true: "before_failure_commit", false: "before_snapshot"}[late], func(t *testing.T) {
			s, box, a, e := setupHooks(t, true, false)
			tickUntil(t, e, func() bool { return box.starts == 1 })
			box.snapshotError = harness.Failure("context_lost", "Native history unavailable.")
			cancel := func() {
				if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
					t.Fatal(err)
				}
			}
			if late {
				failure, ok := errors.AsType[*harness.ExecutionError](e.Tick(t.Context()))
				if !ok {
					t.Fatal("expected snapshot error")
				}
				cancel()
				if err := e.failure(t.Context(), failure); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			if err := e.Tick(t.Context()); !errors.Is(err, harness.ErrUncertain) {
				t.Fatal(err)
			}
			v, err := s.Run(t.Context(), a.SessionID, a.RunID)
			if err != nil || v.Status != session.Cancelling || v.AgentStatus != nil {
				t.Fatal(v, err)
			}
			e.Disconnect()
			e.clock = func() time.Time { return time.Now().Add(time.Minute) }
			tickUntil(t, e, func() bool {
				v, err = s.Run(t.Context(), a.SessionID, a.RunID)
				return err == nil && v.Status.Terminal()
			})
			tick(t, e)
			record, _, err := s.Read(t.Context(), a.SessionID)
			if err != nil || v.Status != session.Cancelled || record.SandboxState != "unavailable" || box.pauses != 1 || box.deletes != 0 || len(box.killed) != 1 {
				t.Fatal(v, record.SandboxState, box.pauses, box.deletes, box.killed, err)
			}
		})
	}
}

func TestConfirmedStopSurvivesHistoryRecovery(t *testing.T) {
	for _, outcome := range []string{"retry", "expired", "conflict"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			s, box, a, e := setup(t)
			tick(t, e)
			if _, err := s.Cancel(ctx, a.SessionID, a.RunID); err != nil {
				t.Fatal(err)
			}
			tick(t, e)
			e.clock = func() time.Time { return time.Now().Add(time.Minute) }
			if outcome == "conflict" {
				box.turns[0].Items[0].InputID = a.MessageID.String()
				box.turns[0].Items[0].Text = "conflicting input"
				tick(t, e)
			} else {
				box.snapshotError = harness.ErrUncertain
				if err := e.Tick(ctx); !errors.Is(err, harness.ErrUncertain) {
					t.Fatal(err)
				}
				v, err := s.Run(ctx, a.SessionID, a.RunID)
				if err != nil || v.Status != session.Cancelling || v.StopMethod != nil {
					t.Fatal(v, err)
				}
				e.Disconnect()
				again := executor(a.SessionID, s, box)
				defer again.Disconnect()
				e = again
				if outcome == "expired" {
					e.clock = func() time.Time { return time.Now().Add(3 * time.Minute) }
				}
				box.snapshotError = nil
				tick(t, e)
			}
			tick(t, e)
			want := "unavailable"
			if outcome == "retry" {
				want = "paused"
			}
			v, err := s.Session(ctx, a.SessionID)
			if err != nil || v.Status != session.Cancelled || v.Sandbox.State != want || len(box.killed) != 1 || box.pauses != 1 || box.deletes != 0 {
				t.Fatal(v, box.killed, box.pauses, box.deletes, err)
			}
			messages, err := store.Messages(ctx, s.Pool, a.RunID)
			if err != nil || len(messages) != 1 || messages[0].Text != "task" {
				t.Fatal(messages, err)
			}
		})
	}
}

func TestNaturallyCompletedTurnDuringCancellation(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	e.Disconnect()
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	complete(box)
	box.processes = nil
	tick(t, e)
	v, err := s.Run(t.Context(), a.SessionID, a.RunID)
	if err != nil || v.Status != session.Completed || v.StopMethod != nil || len(box.killed) != 0 || box.cancels != 0 {
		t.Fatal(v, err)
	}
}

type cancelOnLookup struct {
	*remote
	onLookup func(context.Context)
}

func (b cancelOnLookup) Info(ctx context.Context, _ string) (string, error) {
	b.onLookup(ctx)
	return "", harness.ErrNotFound
}

func TestCancellationDuringMissingSandboxLookup(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	e.Disconnect()
	calls := 0
	e.Platform = cancelOnLookup{box, func(ctx context.Context) {
		calls++
		if calls == 1 {
			if _, err := s.Cancel(ctx, a.SessionID, a.RunID); err != nil {
				t.Fatal(err)
			}
			return
		}
		_, run, err := s.Read(ctx, a.SessionID)
		if _, ok := ctx.Deadline(); !ok || err != nil || run == nil || run.CancelAttemptedAt == nil {
			t.Fatal("lookup without cancellation window", run, err)
		}
	}}
	if err := e.Tick(t.Context()); err == nil || calls != 2 {
		t.Fatal(calls, err)
	}
}

func TestConfirmedKillAtRetirementDeadline(t *testing.T) {
	s, box, a, e := setupHooks(t, true, false)
	tickUntil(t, e, func() bool { return box.starts == 1 })
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	_, run, err := s.Read(t.Context(), a.SessionID)
	if err != nil || run == nil || run.CancelAttemptedAt == nil {
		t.Fatal(err)
	}
	now := run.CancelAttemptedAt.Add(119 * time.Second)
	e.clock = func() time.Time { return now }
	box.onKill = func() {
		box.onProcesses = func() {
			now = now.Add(2 * time.Second)
		}
	}
	tick(t, e)
	v, err := s.Run(t.Context(), a.SessionID, a.RunID)
	if err != nil || v.Status != session.Finalizing || v.AgentStatus == nil || *v.AgentStatus != session.Cancelled || box.deletes != 0 {
		t.Fatal(v, err)
	}
}

func TestConfirmedStopBeforeRecoveryRestart(t *testing.T) {
	ctx := t.Context()
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(ctx, a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	record, run, err := s.Read(ctx, a.SessionID)
	if err != nil || run == nil {
		t.Fatal(err)
	}
	if err := e.forceStop(ctx, ctx, record, *run); err != nil {
		t.Fatal(err)
	}
	e.Disconnect()
	again := executor(a.SessionID, s, box)
	defer again.Disconnect()
	again.clock = func() time.Time { return time.Now().Add(3 * time.Minute) }
	tick(t, again)
	tick(t, again)
	v, err := s.Session(ctx, a.SessionID)
	if err != nil || v.Status != session.Cancelled || v.Sandbox.State != "unavailable" || box.deletes != 0 || box.pauses != 1 {
		t.Fatal(v, box.deletes, box.pauses, err)
	}
}

func TestCancellationWithLeaseOutage(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	e.clock = func() time.Time { return time.Now().Add(time.Minute) }
	box.leaseError = harness.ErrUncertain
	e.timeoutRenewAt = time.Time{}
	e.Platform = &provisionRemote{remote: box, connectError: harness.ErrUncertain}
	tick(t, e)
	tick(t, e)
	if len(box.killed) != 1 || box.deletes != 0 || box.pauses != 1 {
		t.Fatal(box.killed, box.deletes, box.pauses)
	}
}

func TestNaturallyCompletedBatchedTurnDuringCancellation(t *testing.T) {
	ctx := t.Context()
	s, box, a, e := setup(t)
	tick(t, e)
	complete(box)
	tick(t, e)
	tick(t, e)
	next, err := s.Accept(ctx, store.Admission{SessionID: a.SessionID, Key: uuid.New(), Messages: []session.TextMessage{{Text: "injected"}, {Text: "start"}}})
	if err != nil {
		t.Fatal(err)
	}
	box.lostStart = true
	if err := e.Tick(ctx); !errors.Is(err, harness.ErrUncertain) {
		t.Fatal(err)
	}
	complete(box)
	box.processes = nil
	e.Disconnect()
	if _, err := s.Cancel(ctx, a.SessionID, next.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	v, err := s.Run(ctx, a.SessionID, next.RunID)
	if err != nil || v.Status != session.Completed || v.StopMethod != nil || v.FinalMessage == nil || v.FinalMessage.Text != "DONE" {
		t.Fatal(v, err)
	}
}

func TestCancellationStreamKeepsGuestAccess(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	e.Disconnect()
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	first := e.driver
	tick(t, e)
	if first == nil || e.driver != first || e.sandbox == nil || box.cancels != 1 || box.attaches != 1 {
		t.Fatal("expected one live attachment across grace reads", box.attaches, box.cancels)
	}
	e.Platform = &provisionRemote{remote: box, connectError: harness.ErrUncertain}
	e.clock = func() time.Time { return time.Now().Add(time.Minute) }
	tick(t, e)
	if len(box.killed) != 1 {
		t.Fatal(box.killed)
	}
}

func TestCancellationRetriesHistoryBeforeLongPoll(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	s.Settings.WorkerPoll = time.Minute
	e.Platform = &provisionRemote{remote: box, connectError: harness.ErrUncertain}
	_, run, err := s.Read(t.Context(), a.SessionID)
	if err != nil || run == nil || run.CancelAttemptedAt == nil {
		t.Fatal(err)
	}
	end, _ := e.retirementDeadline(run)
	start := time.Now()
	e.clock = func() time.Time { return end.Add(-800*time.Millisecond + time.Since(start)) }
	reads := 0
	e.NewDriver = func(harness.Sandbox, store.SessionRecord, uuid.UUID, session.Credentials) harness.Driver {
		reads++
		box.snapshotError = harness.ErrUncertain
		if reads == 2 {
			box.snapshotError = nil
			s.Settings.WorkerPoll = time.Millisecond
		}
		return &fakeDriver{r: box}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e.Run(ctx)
	if reads != 2 || len(box.killed) != 1 || box.pauses != 1 || box.deletes != 0 {
		t.Fatal(reads, box.killed, box.pauses, box.deletes)
	}
}

func TestCancellationCommitsSnapshotAfterGrace(t *testing.T) {
	ctx := t.Context()
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(ctx, a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	record, _, err := s.Read(ctx, a.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	complete(box)
	ioCtx, expire := context.WithCancel(ctx)
	defer expire()
	e.driver = &cancellationDriver{fakeDriver: &fakeDriver{r: box}, t: t, onSnapshot: expire}
	if err := e.refresh(ctx, ioCtx, record); err != nil {
		t.Fatal(err)
	}
	v, err := s.Run(ctx, a.SessionID, a.RunID)
	if err != nil || v.Status != session.Completed || v.FinalMessage == nil || v.FinalMessage.Text != "DONE" {
		t.Fatal(v, err)
	}
}

func TestCancellationRefreshesStaleGuest(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	e.sandbox = stalledProcesses{box}
	e.clock = func() time.Time { return time.Now().Add(time.Minute) }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e.Run(ctx)
	if box.resumes != 1 || len(box.killed) != 1 || box.pauses != 1 || box.deletes != 0 {
		t.Fatal(box.resumes, box.killed, box.pauses, box.deletes)
	}
}

func TestCancellationKeepsGuestForPauseAfterHistoryExpires(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	e.clock = func() time.Time { return time.Now().Add(time.Minute) }
	e.Platform = &provisionRemote{remote: box, connectError: harness.ErrUncertain}
	box.snapshotError = harness.ErrUncertain
	if err := e.Tick(t.Context()); !errors.Is(err, harness.ErrUncertain) {
		t.Fatal(err)
	}
	e.clock = func() time.Time { return time.Now().Add(3 * time.Minute) }
	tick(t, e)
	tick(t, e)
	record, _, err := s.Read(t.Context(), a.SessionID)
	if err != nil || record.SlotReserved || record.SandboxState != "unavailable" || box.pauses != 1 || box.deletes != 0 {
		t.Fatal(record.SlotReserved, record.SandboxState, box.pauses, box.deletes, err)
	}
}

func TestCancellationClosesConsoleSyncWithDriver(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	e.account = &credentials.ConsoleSync{}
	e.clock = func() time.Time { return time.Now().Add(time.Minute) }
	tick(t, e)
	if e.driver != nil || e.account != nil || e.sandbox == nil {
		t.Fatal("console sync outlived its driver or guest was discarded")
	}
	tick(t, e)
	if box.pauses != 1 {
		t.Fatal(box.pauses)
	}
}

type blockedGuest struct{ *remote }

func (b blockedGuest) Processes(ctx context.Context) ([]harness.Process, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCancellationRefreshesBlockedGuest(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	_, run, err := s.Read(t.Context(), a.SessionID)
	if err != nil || run == nil {
		t.Fatal(err)
	}
	end, _ := e.retirementDeadline(run)
	start := time.Now()
	e.clock = func() time.Time { return end.Add(-3*time.Second + time.Since(start)) }
	e.sandbox = blockedGuest{box}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	e.Run(ctx)
	if box.resumes != 1 || len(box.killed) != 1 || box.pauses != 1 || box.deletes != 0 {
		t.Fatal(box.resumes, box.killed, box.pauses, box.deletes)
	}
}

func TestCancellationRetriesRetirement(t *testing.T) {
	s, box, a, e := setup(t)
	tick(t, e)
	if _, err := s.Cancel(t.Context(), a.SessionID, a.RunID); err != nil {
		t.Fatal(err)
	}
	tick(t, e)
	e.clock = func() time.Time { return time.Now().Add(3 * time.Minute) }
	s.Settings.WorkerPoll = time.Minute
	if _, err := s.Pool.Exec(t.Context(), `
CREATE SEQUENCE retire_attempt;
CREATE FUNCTION reject_first_retirement() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.sandbox_state='deleting' AND nextval('retire_attempt')=1 THEN
   RAISE EXCEPTION 'fixture' USING ERRCODE='40001';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER reject_first_retirement BEFORE UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION reject_first_retirement();`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e.Run(ctx)
	if ctx.Err() != nil || box.deletes != 1 {
		t.Fatal(ctx.Err(), box.deletes)
	}
}
