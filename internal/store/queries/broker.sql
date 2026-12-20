-- name: RecordBrokerRequest :one
INSERT INTO broker_requests (run_id, service_id, started_at, duration_ms, http_status, outcome, phase, method, request_target)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id;

-- name: ListBrokerRequests :many
SELECT * FROM broker_requests
WHERE run_id = $1 AND (sqlc.narg(service_id)::uuid IS NULL OR service_id = sqlc.narg(service_id))
  AND (sqlc.arg(cursor_id)::bigint = 0 OR id < sqlc.arg(cursor_id))
  AND (NOT sqlc.arg(errors_only)::boolean OR outcome <> 'upstream' OR http_status >= 400)
ORDER BY id DESC LIMIT sqlc.arg(page_size);

-- name: ListBrokerRequestsAsc :many
SELECT * FROM broker_requests
WHERE run_id = $1 AND (sqlc.narg(service_id)::uuid IS NULL OR service_id = sqlc.narg(service_id))
  AND id > sqlc.arg(cursor_id)::bigint
  AND (NOT sqlc.arg(errors_only)::boolean OR outcome <> 'upstream' OR http_status >= 400)
ORDER BY id ASC LIMIT sqlc.arg(page_size);

-- name: BrokerAccess :one
-- One snapshot for settings, secrets, selection, phase and deadline. Hook phase names may outlive
-- the hook. Only a running hook can activate the extra run-level services.
SELECT r.id AS run_id, to_jsonb(d)::jsonb AS settings, k.nonce, k.ciphertext, CASE
    WHEN h.id IS NOT NULL THEN h.name
    WHEN r.execution_started_at IS NOT NULL THEN 'agent'
    ELSE 'preparation' END::text AS phase,
  COALESCE(CASE
    WHEN s.sandbox_state <> 'ready' THEN NULL
    WHEN h.id IS NOT NULL THEN
      CASE WHEN h.deadline_at > now() AND h.stop_reason IS NULL AND (r.cancel_requested_at IS NULL OR h.name = 'after_run')
        AND (EXISTS (SELECT FROM session_services WHERE session_id = s.id AND service_code = COALESCE(d.code, sqlc.arg(code)::text))
          OR (h.name IN ('before_run','after_run') AND EXISTS (SELECT FROM run_services WHERE run_id = r.id AND service_code = COALESCE(d.code, sqlc.arg(code)::text))))
      THEN h.deadline_at END
    WHEN r.status IN ('starting','running') AND r.cancel_requested_at IS NULL AND r.agent_status IS NULL
      AND EXISTS (SELECT FROM session_services WHERE session_id = s.id AND service_code = COALESCE(d.code, sqlc.arg(code)::text))
    THEN CASE WHEN r.execution_started_at IS NOT NULL THEN CASE WHEN r.deadline_at > now() THEN r.deadline_at END
      WHEN r.status = 'starting' THEN (
        SELECT o.attempted_at + interval '5 minutes' FROM operations o
        WHERE o.session_id = s.id AND o.run_id = r.id AND o.kind = 'launch'
          AND o.status IN ('sending','uncertain','confirmed') AND o.attempted_at > now() - interval '5 minutes'
        ORDER BY o.created_at DESC LIMIT 1
      ) END
  END, 'epoch'::timestamptz)::timestamptz AS access_until
FROM sessions s JOIN runs r ON r.session_id = s.id
LEFT JOIN hook_executions h ON h.run_id = r.id AND h.name = r.phase AND h.status = 'running'
LEFT JOIN services d ON d.id = sqlc.arg(service_id)
LEFT JOIN secrets k ON d.delivery = 'broker' AND k.id = d.secret_id
-- A file token is usable only while no database service owns that code.
WHERE (d.delivery = 'broker' OR (d.id IS NULL AND NOT EXISTS (
    SELECT FROM services f WHERE f.code = sqlc.arg(code)::text
  )))
  AND s.id = sqlc.arg(session_id) AND r.status IN ('accepted','starting','running','cancelling','finalizing');
