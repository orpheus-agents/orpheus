-- +goose Up
CREATE TABLE services (
    id uuid PRIMARY KEY,
    code text COLLATE "C" UNIQUE NOT NULL CHECK (code ~ '^[a-z][a-z0-9_-]{0,63}$'),
    name text NOT NULL CHECK (btrim(name) <> ''),
    description text NOT NULL CHECK (btrim(description) <> ''),
    endpoint text NOT NULL,
    delivery text NOT NULL CHECK (delivery IN ('direct','broker')),
    broker jsonb,
    environment jsonb NOT NULL CHECK (jsonb_typeof(environment) = 'object' AND environment <> '{}'),
    credentials jsonb NOT NULL CHECK (jsonb_typeof(credentials) = 'object'),
    secret_id uuid UNIQUE REFERENCES secrets(id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((broker IS NULL) = (delivery = 'direct')),
    CHECK (jsonb_typeof(broker) = 'object'),
    CHECK ((secret_id IS NULL) = (credentials = '{}'))
);
CREATE TABLE session_services (
    session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    service_code text COLLATE "C" NOT NULL,
    service_id uuid REFERENCES services(id) ON DELETE SET NULL,
    PRIMARY KEY (session_id, service_code)
);
CREATE INDEX session_services_service ON session_services(service_id) WHERE service_id IS NOT NULL;
CREATE TABLE run_services (
    run_id uuid NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    service_code text COLLATE "C" NOT NULL,
    service_id uuid REFERENCES services(id) ON DELETE SET NULL,
    PRIMARY KEY (run_id, service_code)
);
CREATE INDEX run_services_service ON run_services(service_id) WHERE service_id IS NOT NULL;
ALTER TABLE runs RENAME COLUMN services TO services_legacy;

-- +goose Down
ALTER TABLE runs RENAME COLUMN services_legacy TO services;
DROP TABLE run_services, session_services, services;
