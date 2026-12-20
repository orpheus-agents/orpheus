package store

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/secret"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

// Include all file services granting an implicit env_from permission. Shadowed
// sources stop granting it even when the caller did not select the service.
func requested(p config.Deployment, base, extra config.EnvironmentInput) []string {
	codes := slices.Concat(base.Services, extra.Services)
	if len(base.EnvFrom)+len(extra.EnvFrom) > 0 {
		for code, sources := range p.FileSources {
			if p.Services[code].Broker != nil {
				continue
			}
			for _, name := range sources {
				if slices.Contains(base.EnvFrom, name) || slices.Contains(extra.EnvFrom, name) {
					codes = append(codes, code)
					break
				}
			}
		}
	}
	return codes
}

// Build a request-local deployment. Never merge credentials across sources.
func effective(p config.Deployment, rows []db.Service) (config.Deployment, error) {
	p.Services = maps.Clone(p.Services)
	p.FileSources = maps.Clone(p.FileSources)
	if p.Services == nil {
		p.Services = make(map[string]config.Service)
	}
	for _, row := range rows {
		v, err := ServiceSettings(row)
		if err != nil {
			return config.Deployment{}, err
		}
		p.Services[row.Code] = v
		delete(p.FileSources, row.Code)
	}
	return p, nil
}

func (s *Store) admissionServices(ctx context.Context, tx pgx.Tx, a Admission) (config.Deployment, map[string]uuid.UUID, error) {
	var base config.EnvironmentInput
	if a.Create != nil {
		in := a.Create.Configuration.Sandbox
		base.Services, base.EnvFrom = in.Services, in.EnvFrom
	}
	codes := requested(s.Deployment, base, config.EnvironmentInput{Services: a.Services, EnvFrom: a.EnvFrom})
	if len(codes) == 0 {
		return s.Deployment, nil, nil
	}
	rows, err := db.New(tx).SelectServices(ctx, codes)
	if err != nil {
		return config.Deployment{}, nil, err
	}
	ids := make(map[string]uuid.UUID, len(rows))
	for _, r := range rows {
		ids[r.Code] = r.ID
	}
	p, err := effective(s.Deployment, rows)
	return p, ids, err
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
	codes := requested(s.Deployment, base, extra)
	p := s.Deployment
	if len(codes) > 0 {
		rows, err := q.EnvironmentServices(ctx, codes)
		if err != nil {
			return nil, err
		}
		definitions := make([]db.Service, 0, len(rows))
		load := make(map[string]func() (map[string]string, error))
		for _, r := range rows {
			definitions = append(definitions, r.Service)
			if r.Service.Delivery == "direct" {
				load[r.Service.Code] = sync.OnceValues(func() (map[string]string, error) {
					return s.Cipher.DecryptService(r.Service.ID, &secret.Value{Nonce: r.Nonce, Ciphertext: r.Ciphertext})
				})
			}
		}
		p, err = effective(p, definitions)
		if err != nil {
			return nil, ErrEnvironmentUnavailable
		}
		p.DirectValues = func(code string) (map[string]string, error) {
			if f := load[code]; f != nil {
				return f()
			}
			return nil, ErrEnvironmentUnavailable
		}
	}
	env, err := p.ResolveEnvironment(base, extra, s.Settings.HarnessEnvAllowlist)
	if err != nil {
		return nil, errors.Join(ErrEnvironmentUnavailable, err)
	}
	return env, nil
}
