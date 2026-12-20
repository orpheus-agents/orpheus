package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/secret"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

type ServiceDetails struct {
	config.Service
	EnvNames  []string  `json:"env_names"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func ServiceSettings(r db.Service) (config.Service, error) {
	v := config.Service{ID: r.ID, Code: r.Code, Name: r.Name, Description: r.Description, Endpoint: r.Endpoint, Delivery: r.Delivery}
	if json.Unmarshal(r.Environment, &v.Environment) != nil || json.Unmarshal(r.Credentials, &v.Credentials) != nil || (r.Broker != nil && json.Unmarshal(r.Broker, &v.Broker) != nil) || v.Validate() != nil {
		return config.Service{}, errors.New("invalid stored service settings")
	}
	return v, nil
}

func serviceDetails(row db.Service, err error) (ServiceDetails, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return ServiceDetails{}, session.Problem(404, "service_not_found", "Service not found.")
	}
	if failure, ok := errors.AsType[*pgconn.PgError](err); ok && failure.ConstraintName == "services_code_key" {
		return ServiceDetails{}, session.Problem(409, "service_exists", "This service code is already registered.")
	}
	if err != nil {
		return ServiceDetails{}, err
	}
	v, err := ServiceSettings(row)
	if err != nil {
		return ServiceDetails{}, err
	}
	return ServiceDetails{Service: v, EnvNames: v.EnvNames(), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}, nil
}

func (s *Store) Services(ctx context.Context) ([]config.Service, error) {
	rows, err := db.New(s.Pool).ListServices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]config.Service, 0, len(rows))
	for _, r := range rows {
		v, err := ServiceSettings(r)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Store) Service(ctx context.Context, id uuid.UUID) (ServiceDetails, error) {
	return serviceDetails(db.New(s.Pool).GetService(ctx, id))
}

func (s *Store) serviceCipher(delivery string) *secret.Cipher {
	if delivery == "broker" {
		return s.BrokerCipher
	}
	return s.Cipher
}

func invalidService(field string, sub ...string) error {
	e := session.Problem(422, "validation_error", "Invalid service settings.")
	path := []any{"body", field}
	for _, name := range sub {
		path = append(path, name)
	}
	e.Problem.Details = []session.Detail{{Path: path, Code: "invalid_value"}}
	return e
}

// Input maps replace prior assignments. Secret values are patched individually.
func applyService(old config.Service, raw json.RawMessage) (config.Service, map[string]string, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return config.Service{}, nil, invalidService("service")
	}
	v := old
	if fields["credentials"] != nil {
		v.Credentials = map[string]string{}
	}
	if fields["environment"] != nil {
		v.Environment = nil
	}
	if fields["broker"] != nil {
		v.Broker = nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return config.Service{}, nil, invalidService("environment")
	}
	v.Name = strings.TrimSpace(v.Name)
	v.Description = strings.TrimSpace(v.Description)
	if err := v.Validate(); err != nil {
		return config.Service{}, nil, err
	}
	// One database record owns each of its destinations exactly once.
	// Different services can still share destinations at execution time.
	assigned := make(map[string]bool, len(v.Credentials))
	for _, field := range slices.Sorted(maps.Keys(v.Credentials)) {
		name := v.Credentials[field]
		if _, exists := v.Environment[name]; exists || assigned[name] {
			return config.Service{}, nil, invalidService("credentials", field)
		}
		assigned[name] = true
	}
	var values map[string]string
	if data, ok := fields["secrets"]; ok {
		if json.Unmarshal(data, &values) != nil || (len(fields) == 1 && len(values) == 0) {
			return config.Service{}, nil, invalidService("secrets")
		}
	}
	for k, value := range values {
		if v.Credentials[k] == "" || value == "" || strings.ContainsRune(value, 0) {
			return config.Service{}, nil, invalidService("secrets", k)
		}
	}
	for k := range v.Credentials {
		if old.Credentials[k] == "" && values[k] == "" {
			return config.Service{}, nil, invalidService("secrets", k)
		}
	}
	return v, values, nil
}

func (s *Store) writeServiceSecret(ctx context.Context, tx pgx.Tx, old, v config.Service, id *uuid.UUID, changes map[string]string) (*uuid.UUID, error) {
	if len(v.Credentials) == 0 {
		return nil, nil
	}
	// applyService requires a value for every added role. Without changes,
	// equal counts therefore imply the same roles, even when destinations moved.
	sameAuth := old.Delivery == v.Delivery && (v.Broker == nil || v.Broker.Auth == old.Broker.Auth)
	unchanged := len(changes) == 0 && old.Delivery == v.Delivery && len(old.Credentials) == len(v.Credentials)
	if unchanged && sameAuth {
		return id, nil
	}
	values := make(map[string]string, len(v.Credentials))
	if len(changes) < len(v.Credentials) {
		enc, err := environmentSecret(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		prior, err := s.serviceCipher(old.Delivery).DecryptService(v.ID, enc)
		if err != nil {
			return nil, err
		}
		for k := range v.Credentials {
			if changes[k] == "" && prior[k] == "" {
				return nil, ErrEnvironmentUnavailable
			}
			values[k] = prior[k]
		}
	}
	maps.Copy(values, changes)
	for field, value := range values {
		if !v.Broker.ValidCredential(field, value) {
			return nil, invalidService("secrets", field)
		}
	}
	if unchanged {
		return id, nil
	}
	enc, err := s.serviceCipher(v.Delivery).EncryptService(v.ID, values)
	if err != nil {
		return nil, err
	}
	if id == nil {
		return createSecret(ctx, tx, enc)
	}
	n, err := db.New(tx).UpdateSecret(ctx, db.UpdateSecretParams{ID: *id, Nonce: enc.Nonce, Ciphertext: enc.Ciphertext})
	if err == nil && n != 1 {
		err = ErrEnvironmentUnavailable
	}
	return id, err
}

func removeServiceSecret(ctx context.Context, q *db.Queries, id *uuid.UUID) error {
	if id == nil {
		return nil
	}
	n, err := q.DeleteSecret(ctx, *id)
	if err == nil && n != 1 {
		return ErrEnvironmentUnavailable
	}
	return err
}

func (s *Store) SaveService(ctx context.Context, id *uuid.UUID, raw json.RawMessage) (ServiceDetails, error) {
	var out ServiceDetails
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		old := config.Service{Credentials: map[string]string{}}
		var secretID *uuid.UUID
		if id != nil {
			row, err := q.LockService(ctx, *id)
			details, err := serviceDetails(row, err)
			if err != nil {
				return err
			}
			old, secretID = details.Service, row.SecretID
		}
		v, values, err := applyService(old, raw)
		if err != nil {
			return err
		}
		if id == nil {
			v.ID = uuid.New()
		}
		next, err := s.writeServiceSecret(ctx, tx, old, v, secretID, values)
		if err != nil {
			return err
		}
		var broker json.RawMessage
		if v.Broker != nil {
			broker, err = json.Marshal(v.Broker)
			if err != nil {
				return err
			}
		}
		env, err := json.Marshal(v.Environment)
		if err != nil {
			return err
		}
		creds, err := json.Marshal(v.Credentials)
		if err != nil {
			return err
		}
		if id == nil {
			out, err = serviceDetails(q.InsertService(ctx, db.InsertServiceParams{ID: v.ID, Code: v.Code, Name: v.Name, Description: v.Description, Endpoint: v.Endpoint, Delivery: v.Delivery, Broker: broker, Environment: env, Credentials: creds, SecretID: next}))
		} else {
			out, err = serviceDetails(q.UpdateService(ctx, db.UpdateServiceParams{ID: v.ID, Name: v.Name, Description: v.Description, Endpoint: v.Endpoint, Delivery: v.Delivery, Broker: broker, Environment: env, Credentials: creds, SecretID: next}))
		}
		if err == nil && next == nil {
			return removeServiceSecret(ctx, q, secretID)
		}
		return err
	})
	return out, err
}

func (s *Store) DeleteService(ctx context.Context, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.LockService(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return session.Problem(404, "service_not_found", "Service not found.")
		}
		if err != nil {
			return err
		}
		n, err := q.DeleteService(ctx, id)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrEnvironmentUnavailable
		}
		return removeServiceSecret(ctx, q, row.SecretID)
	})
}
