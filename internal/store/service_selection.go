package store

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/secret"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

func admissionServices(ctx context.Context, tx pgx.Tx, a Admission) (config.ServiceIDs, error) {
	codes := a.Services
	if a.Create != nil {
		codes = slices.Concat(a.Create.Configuration.Sandbox.Services, codes)
	}
	if len(codes) == 0 {
		return nil, nil
	}
	rows, err := db.New(tx).SelectServices(ctx, codes)
	if err != nil {
		return nil, err
	}
	ids := make(config.ServiceIDs, len(rows))
	for _, r := range rows {
		ids[r.Code] = r.ID
	}
	return ids, nil
}

func selectedIDs(codes []string, ids map[string]uuid.UUID) []uuid.UUID {
	out := make([]uuid.UUID, len(codes))
	for i, k := range codes {
		out[i] = ids[k]
	}
	return out
}

func sessionSelections(ctx context.Context, q db.DBTX, ids []uuid.UUID) (map[uuid.UUID][]session.ServiceRef, error) {
	rows, err := db.New(q).SessionServices(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]session.ServiceRef, len(ids))
	for _, row := range rows {
		out[row.SessionID] = append(out[row.SessionID], session.ServiceRef{Code: row.ServiceCode, ID: row.ServiceID})
	}
	return out, nil
}
func runSelections(ctx context.Context, q db.DBTX, ids []uuid.UUID) (map[uuid.UUID][]session.ServiceRef, error) {
	rows, err := db.New(q).RunServices(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]session.ServiceRef, len(ids))
	for _, row := range rows {
		out[row.RunID] = append(out[row.RunID], session.ServiceRef{Code: row.ServiceCode, ID: row.ServiceID})
	}
	return out, nil
}

func (s *Store) ResolveEnvironment(ctx context.Context, runID uuid.UUID, base, extra config.EnvironmentInput) (map[string]string, error) {
	var env map[string]string
	err := s.Snapshot(ctx, func(tx pgx.Tx) error {
		var err error
		env, err = s.processEnvironment(ctx, db.New(tx), runID, base, extra)
		return err
	})
	return env, err
}

func (s *Store) processEnvironment(ctx context.Context, q *db.Queries, runID uuid.UUID, base, extra config.EnvironmentInput) (map[string]string, error) {
	sessionRows, err := q.SessionServices(ctx, []uuid.UUID{base.SessionID})
	if err != nil {
		return nil, err
	}
	for _, r := range sessionRows {
		base.Services = append(base.Services, r.ServiceCode)
	}
	if runID != uuid.Nil {
		runRows, err := q.RunServices(ctx, []uuid.UUID{runID})
		if err != nil {
			return nil, err
		}
		for _, r := range runRows {
			extra.Services = append(extra.Services, r.ServiceCode)
		}
	}
	codes := slices.Concat(base.Services, extra.Services)
	var services map[string]config.EnvironmentService
	if len(codes) > 0 {
		rows, err := q.EnvironmentServices(ctx, codes)
		if err != nil {
			return nil, err
		}
		services = make(map[string]config.EnvironmentService, len(rows))
		for _, r := range rows {
			settings, err := ServiceSettings(r.Service)
			if err != nil {
				return nil, ErrEnvironmentUnavailable
			}
			service := config.EnvironmentService{Service: settings}
			if settings.Delivery == "direct" {
				service.DirectValues = sync.OnceValues(func() (map[string]string, error) {
					return s.Cipher.DecryptService(r.Service.ID, &secret.Value{Nonce: r.Nonce, Ciphertext: r.Ciphertext})
				})
			}
			services[settings.Code] = service
		}
	}
	env, err := s.Deployment.ResolveEnvironment(base, extra, services, s.Settings.HarnessEnvAllowlist)
	if err != nil {
		return nil, errors.Join(ErrEnvironmentUnavailable, err)
	}
	return env, nil
}
