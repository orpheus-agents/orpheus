-- +goose Up
CREATE TABLE broker_requests (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id uuid NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    service_id uuid NOT NULL,
    started_at timestamptz NOT NULL,
    duration_ms integer NOT NULL,
    http_status smallint,
    outcome text NOT NULL,
    phase text NOT NULL,
    method text NOT NULL,
    request_target text
);
CREATE INDEX broker_requests_run ON broker_requests(run_id, id DESC);

-- +goose Down
DROP TABLE broker_requests;
