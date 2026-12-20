-- +goose Up
LOCK TABLE sessions, runs, session_events IN SHARE ROW EXCLUSIVE MODE;

INSERT INTO session_services (session_id, service_code)
SELECT id, code FROM sessions CROSS JOIN LATERAL jsonb_array_elements_text(configuration #> '{public,sandbox,services}') AS item(code);

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT FROM sessions o WHERE
        ARRAY(SELECT code FROM jsonb_array_elements_text(configuration #> '{public,sandbox,services}') AS item(code) ORDER BY code COLLATE "C")
        IS DISTINCT FROM
        ARRAY(SELECT service_code FROM session_services WHERE session_id = o.id ORDER BY service_code)
    ) THEN
        RAISE EXCEPTION 'Inconsistent session service selection';
    END IF;
END $$;
-- +goose StatementEnd

INSERT INTO run_services (run_id, service_code)
SELECT id, code FROM runs CROSS JOIN LATERAL jsonb_array_elements_text(services_legacy) AS item(code);

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT FROM runs o WHERE
        ARRAY(SELECT code FROM jsonb_array_elements_text(services_legacy) AS item(code) ORDER BY code COLLATE "C")
        IS DISTINCT FROM
        ARRAY(SELECT service_code FROM run_services WHERE run_id = o.id ORDER BY service_code)
    ) THEN
        RAISE EXCEPTION 'Inconsistent run service selection';
    END IF;
END $$;
-- +goose StatementEnd

UPDATE sessions SET configuration = configuration #- '{public,sandbox,services}'
WHERE configuration #> '{public,sandbox,services}' IS NOT NULL;

UPDATE session_events SET data = jsonb_set(data, '{services}', (
    SELECT jsonb_agg(jsonb_build_object('code', code, 'id', NULL) ORDER BY ord)
    FROM jsonb_array_elements_text(data->'services') WITH ORDINALITY AS item(code, ord)))
WHERE type = 'run.updated' AND jsonb_array_length(data->'services') > 0;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM services) THEN
        RAISE EXCEPTION 'Cannot roll back a populated service catalog';
    END IF;
END $$;
-- +goose StatementEnd
LOCK TABLE sessions, runs, session_events IN SHARE ROW EXCLUSIVE MODE;

UPDATE sessions s SET configuration = jsonb_set(configuration, '{public,sandbox,services}',
    to_jsonb(ARRAY(SELECT service_code FROM session_services WHERE session_id = s.id ORDER BY service_code)))
WHERE configuration #> '{public,sandbox}' IS NOT NULL;
UPDATE runs r SET services_legacy = src.codes
FROM (SELECT run_id, jsonb_agg(service_code ORDER BY service_code) AS codes FROM run_services GROUP BY run_id) src
WHERE r.id = src.run_id;
UPDATE session_events SET data = jsonb_set(data, '{services}', (
    SELECT jsonb_agg(ref->>'code' ORDER BY ord)
    FROM jsonb_array_elements(data->'services') WITH ORDINALITY AS item(ref, ord)))
WHERE type = 'run.updated' AND jsonb_array_length(data->'services') > 0;
DELETE FROM run_services;
DELETE FROM session_services;
