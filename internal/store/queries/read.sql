-- name: ListSessions :many
SELECT s.* FROM sessions s
JOIN runs latest ON latest.session_id = s.id
WHERE (sqlc.narg(namespace)::text IS NULL OR s.namespace = sqlc.narg(namespace)::text) AND (sqlc.narg(external_key)::text IS NULL OR s.external_key = sqlc.narg(external_key)::text)
AND (sqlc.narg(namespace_contains)::text IS NULL OR strpos(lower(s.namespace), lower(sqlc.narg(namespace_contains)::text)) > 0)
AND (sqlc.narg(profile)::text IS NULL OR s.configuration #>> '{public,agent,profile}' = sqlc.narg(profile)::text)
AND (sqlc.narg(model)::text IS NULL OR s.configuration #>> '{public,agent,model}' = sqlc.narg(model)::text)
AND (sqlc.narg(model_contains)::text IS NULL OR strpos(lower(s.configuration #>> '{public,agent,model}'), lower(sqlc.narg(model_contains)::text)) > 0)
AND (sqlc.narg(status)::text IS NULL OR latest.status = sqlc.narg(status)::text)
AND NOT EXISTS (SELECT 1 FROM runs newer WHERE newer.session_id = latest.session_id AND newer.number > latest.number)
AND (sqlc.arg(activity)::text = 'all' OR (latest.status IN ('accepted','starting','running','cancelling','finalizing')) = (sqlc.arg(activity)::text = 'active'))
AND (sqlc.narg(last_run_created_from)::timestamptz IS NULL OR latest.created_at >= sqlc.narg(last_run_created_from)::timestamptz)
AND (sqlc.narg(last_run_created_to)::timestamptz IS NULL OR latest.created_at < sqlc.narg(last_run_created_to)::timestamptz)
AND (s.created_at, s.id) > (CASE WHEN sqlc.arg(first_page)::boolean THEN '-infinity'::timestamptz ELSE sqlc.arg(after_created_at)::timestamptz END, sqlc.arg(after_id)::uuid)
ORDER BY s.created_at ASC, s.id ASC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListSessionsDesc :many
SELECT s.* FROM sessions s
JOIN runs latest ON latest.session_id = s.id
WHERE (sqlc.narg(namespace)::text IS NULL OR s.namespace = sqlc.narg(namespace)::text) AND (sqlc.narg(external_key)::text IS NULL OR s.external_key = sqlc.narg(external_key)::text)
AND (sqlc.narg(namespace_contains)::text IS NULL OR strpos(lower(s.namespace), lower(sqlc.narg(namespace_contains)::text)) > 0)
AND (sqlc.narg(profile)::text IS NULL OR s.configuration #>> '{public,agent,profile}' = sqlc.narg(profile)::text)
AND (sqlc.narg(model)::text IS NULL OR s.configuration #>> '{public,agent,model}' = sqlc.narg(model)::text)
AND (sqlc.narg(model_contains)::text IS NULL OR strpos(lower(s.configuration #>> '{public,agent,model}'), lower(sqlc.narg(model_contains)::text)) > 0)
AND (sqlc.narg(status)::text IS NULL OR latest.status = sqlc.narg(status)::text)
AND NOT EXISTS (SELECT 1 FROM runs newer WHERE newer.session_id = latest.session_id AND newer.number > latest.number)
AND (sqlc.arg(activity)::text = 'all' OR (latest.status IN ('accepted','starting','running','cancelling','finalizing')) = (sqlc.arg(activity)::text = 'active'))
AND (sqlc.narg(last_run_created_from)::timestamptz IS NULL OR latest.created_at >= sqlc.narg(last_run_created_from)::timestamptz)
AND (sqlc.narg(last_run_created_to)::timestamptz IS NULL OR latest.created_at < sqlc.narg(last_run_created_to)::timestamptz)
AND (s.created_at, s.id) < (CASE WHEN sqlc.arg(first_page)::boolean THEN 'infinity'::timestamptz ELSE sqlc.arg(after_created_at)::timestamptz END, sqlc.arg(after_id)::uuid)
ORDER BY s.created_at DESC, s.id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListSessionsByLatest :many
SELECT s.* FROM runs latest JOIN sessions s ON s.id = latest.session_id
WHERE NOT EXISTS (SELECT 1 FROM runs newer WHERE newer.session_id = latest.session_id AND newer.number > latest.number)
AND (sqlc.narg(namespace)::text IS NULL OR s.namespace = sqlc.narg(namespace)::text) AND (sqlc.narg(external_key)::text IS NULL OR s.external_key = sqlc.narg(external_key)::text)
AND (sqlc.narg(namespace_contains)::text IS NULL OR strpos(lower(s.namespace), lower(sqlc.narg(namespace_contains)::text)) > 0)
AND (sqlc.narg(profile)::text IS NULL OR s.configuration #>> '{public,agent,profile}' = sqlc.narg(profile)::text)
AND (sqlc.narg(model)::text IS NULL OR s.configuration #>> '{public,agent,model}' = sqlc.narg(model)::text)
AND (sqlc.narg(model_contains)::text IS NULL OR strpos(lower(s.configuration #>> '{public,agent,model}'), lower(sqlc.narg(model_contains)::text)) > 0)
AND (sqlc.narg(status)::text IS NULL OR latest.status = sqlc.narg(status)::text)
AND (sqlc.arg(activity)::text = 'all' OR (latest.status IN ('accepted','starting','running','cancelling','finalizing')) = (sqlc.arg(activity)::text = 'active'))
AND (sqlc.narg(last_run_created_from)::timestamptz IS NULL OR latest.created_at >= sqlc.narg(last_run_created_from)::timestamptz)
AND (sqlc.narg(last_run_created_to)::timestamptz IS NULL OR latest.created_at < sqlc.narg(last_run_created_to)::timestamptz)
AND (latest.created_at, s.id) > (CASE WHEN sqlc.arg(first_page)::boolean THEN '-infinity'::timestamptz ELSE sqlc.arg(after_created_at)::timestamptz END, sqlc.arg(after_id)::uuid)
ORDER BY latest.created_at ASC, s.id ASC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListSessionsByLatestDesc :many
SELECT s.* FROM runs latest JOIN sessions s ON s.id = latest.session_id
WHERE NOT EXISTS (SELECT 1 FROM runs newer WHERE newer.session_id = latest.session_id AND newer.number > latest.number)
AND (sqlc.narg(namespace)::text IS NULL OR s.namespace = sqlc.narg(namespace)::text) AND (sqlc.narg(external_key)::text IS NULL OR s.external_key = sqlc.narg(external_key)::text)
AND (sqlc.narg(namespace_contains)::text IS NULL OR strpos(lower(s.namespace), lower(sqlc.narg(namespace_contains)::text)) > 0)
AND (sqlc.narg(profile)::text IS NULL OR s.configuration #>> '{public,agent,profile}' = sqlc.narg(profile)::text)
AND (sqlc.narg(model)::text IS NULL OR s.configuration #>> '{public,agent,model}' = sqlc.narg(model)::text)
AND (sqlc.narg(model_contains)::text IS NULL OR strpos(lower(s.configuration #>> '{public,agent,model}'), lower(sqlc.narg(model_contains)::text)) > 0)
AND (sqlc.narg(status)::text IS NULL OR latest.status = sqlc.narg(status)::text)
AND (sqlc.arg(activity)::text = 'all' OR (latest.status IN ('accepted','starting','running','cancelling','finalizing')) = (sqlc.arg(activity)::text = 'active'))
AND (sqlc.narg(last_run_created_from)::timestamptz IS NULL OR latest.created_at >= sqlc.narg(last_run_created_from)::timestamptz)
AND (sqlc.narg(last_run_created_to)::timestamptz IS NULL OR latest.created_at < sqlc.narg(last_run_created_to)::timestamptz)
AND (latest.created_at, s.id) < (CASE WHEN sqlc.arg(first_page)::boolean THEN 'infinity'::timestamptz ELSE sqlc.arg(after_created_at)::timestamptz END, sqlc.arg(after_id)::uuid)
ORDER BY latest.created_at DESC, s.id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListRuns :many
SELECT r.* FROM runs r WHERE r.session_id = sqlc.arg(session_id)
AND (sqlc.narg(input_fingerprint)::text IS NULL OR r.input_fingerprint = sqlc.narg(input_fingerprint)::text) AND (sqlc.narg(status)::text IS NULL OR r.status = sqlc.narg(status)::text)
AND (sqlc.arg(first_page)::boolean OR (r.number) > (sqlc.arg(after_number)::int))
ORDER BY r.number ASC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListRunsDesc :many
SELECT r.* FROM runs r WHERE r.session_id = sqlc.arg(session_id)
AND (sqlc.narg(input_fingerprint)::text IS NULL OR r.input_fingerprint = sqlc.narg(input_fingerprint)::text) AND (sqlc.narg(status)::text IS NULL OR r.status = sqlc.narg(status)::text)
AND (sqlc.arg(first_page)::boolean OR (r.number) < (sqlc.arg(after_number)::int))
ORDER BY r.number DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListAllRuns :many
SELECT r.* FROM runs r JOIN sessions s ON s.id=r.session_id
WHERE (sqlc.narg(namespace)::text IS NULL OR s.namespace = sqlc.narg(namespace)::text) AND (sqlc.narg(external_key)::text IS NULL OR s.external_key = sqlc.narg(external_key)::text)
AND (sqlc.narg(input_fingerprint)::text IS NULL OR r.input_fingerprint = sqlc.narg(input_fingerprint)::text) AND (sqlc.narg(status)::text IS NULL OR r.status = sqlc.narg(status)::text)
AND (r.created_at, r.id) > (CASE WHEN sqlc.arg(first_page)::boolean THEN '-infinity'::timestamptz ELSE sqlc.arg(after_created_at)::timestamptz END, sqlc.arg(after_id)::uuid)
ORDER BY r.created_at ASC, r.id ASC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListAllRunsDesc :many
SELECT r.* FROM runs r JOIN sessions s ON s.id=r.session_id
WHERE (sqlc.narg(namespace)::text IS NULL OR s.namespace = sqlc.narg(namespace)::text) AND (sqlc.narg(external_key)::text IS NULL OR s.external_key = sqlc.narg(external_key)::text)
AND (sqlc.narg(input_fingerprint)::text IS NULL OR r.input_fingerprint = sqlc.narg(input_fingerprint)::text) AND (sqlc.narg(status)::text IS NULL OR r.status = sqlc.narg(status)::text)
AND (r.created_at, r.id) < (CASE WHEN sqlc.arg(first_page)::boolean THEN 'infinity'::timestamptz ELSE sqlc.arg(after_created_at)::timestamptz END, sqlc.arg(after_id)::uuid)
ORDER BY r.created_at DESC, r.id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListEvents :many
WITH page AS (
    SELECT e.sequence, e.session_id, e.type, e.created_at, e.data FROM session_events e
    WHERE e.session_id = sqlc.arg(session_id) AND e.sequence > sqlc.arg(sequence) ORDER BY e.sequence LIMIT sqlc.arg(page_limit)::int
)
SELECT p.sequence::text AS sequence, p.session_id, p.type, p.created_at, p.data, k.sort_position::bigint[] AS sort_position
FROM page p
LEFT JOIN LATERAL (
    SELECT sort_position FROM history_event_order
    WHERE session_id = p.session_id AND sequence = p.sequence
    LIMIT 1
) k ON true
ORDER BY p.sequence;

-- name: History :many
WITH objects AS (
    SELECT DISTINCT ON (type, data->>'id') type, data, sequence FROM session_events
    WHERE session_id = sqlc.arg(session_id) AND sequence <= sqlc.arg(watermark)::bigint
      AND type IN ('message.updated','tool_call.updated','compaction.updated')
      AND (sqlc.narg(run_id)::uuid IS NULL OR (data->>'run_id')::uuid = sqlc.narg(run_id)::uuid)
    ORDER BY type, data->>'id', sequence DESC
)
SELECT o.type, o.data, k.sort_position::bigint[] AS sort_position
FROM objects o JOIN history_event_order k ON k.session_id = sqlc.arg(session_id) AND k.sequence = o.sequence
WHERE sqlc.arg(first_page)::boolean OR k.sort_position > sqlc.arg(after_position)::bigint[]
ORDER BY k.sort_position LIMIT sqlc.arg(page_limit)::int;

-- name: HistoryByExternalKey :many
WITH objects AS (
    SELECT e.type, e.data, e.sequence FROM messages m
    CROSS JOIN LATERAL (
        SELECT type, data, sequence FROM session_events
        WHERE session_id = sqlc.arg(session_id) AND type = 'message.updated'
          AND data->>'id' = m.id::text AND sequence <= sqlc.arg(watermark)::bigint
        ORDER BY sequence DESC LIMIT 1
    ) e
    WHERE m.session_id = sqlc.arg(session_id) AND m.role = 'user'
      AND m.external_key = sqlc.arg(message_external_key)::text
      AND (sqlc.narg(run_id)::uuid IS NULL OR m.run_id = sqlc.narg(run_id)::uuid)
)
SELECT o.type, o.data, k.sort_position::bigint[] AS sort_position
FROM objects o JOIN history_event_order k ON k.session_id = sqlc.arg(session_id) AND k.sequence = o.sequence
WHERE sqlc.arg(first_page)::boolean OR k.sort_position > sqlc.arg(after_position)::bigint[]
ORDER BY k.sort_position LIMIT sqlc.arg(page_limit)::int;

-- name: HarnessEnvironmentForRuns :many
SELECT r.id, (o.parameters->'env_names')::jsonb AS harness_env_names
FROM runs r LEFT JOIN operations o ON o.id = r.harness_launch_id AND o.session_id = r.session_id
    AND o.kind = 'launch' AND o.status = 'confirmed'
WHERE r.id = ANY(sqlc.arg(run_ids)::uuid[]);
