-- name: ListServices :many
SELECT * FROM services
WHERE (COALESCE(cardinality(sqlc.arg(codes)::text[]), 0) = 0 OR code = ANY(sqlc.arg(codes)::text[]))
  AND (sqlc.arg(search)::text = '' OR strpos(translate(code, sqlc.arg(variants)::text, sqlc.arg(replacements)::text), sqlc.arg(search)) > 0
       OR strpos(translate(name, sqlc.arg(variants)::text, sqlc.arg(replacements)::text), sqlc.arg(search)) > 0 OR strpos(translate(description, sqlc.arg(variants)::text, sqlc.arg(replacements)::text), sqlc.arg(search)) > 0)
  AND ((NOT sqlc.arg(backward)::boolean AND code > sqlc.arg(anchor)::text)
       OR (sqlc.arg(backward)::boolean AND code < sqlc.arg(anchor)::text)
       OR (sqlc.arg(inclusive)::boolean AND code = sqlc.arg(anchor)::text))
ORDER BY CASE WHEN sqlc.arg(backward)::boolean THEN code END DESC, code
LIMIT sqlc.arg(page_limit);

-- name: ServicePageBoundary :one
SELECT EXISTS (
    SELECT 1 FROM services
    WHERE (COALESCE(cardinality(sqlc.arg(codes)::text[]), 0) = 0 OR code = ANY(sqlc.arg(codes)::text[]))
      AND (sqlc.arg(search)::text = '' OR strpos(translate(code, sqlc.arg(variants)::text, sqlc.arg(replacements)::text), sqlc.arg(search)) > 0
           OR strpos(translate(name, sqlc.arg(variants)::text, sqlc.arg(replacements)::text), sqlc.arg(search)) > 0 OR strpos(translate(description, sqlc.arg(variants)::text, sqlc.arg(replacements)::text), sqlc.arg(search)) > 0)
      AND ((NOT sqlc.arg(backward)::boolean AND code > sqlc.arg(anchor)::text)
           OR (sqlc.arg(backward)::boolean AND code < sqlc.arg(anchor)::text)
           OR (sqlc.arg(inclusive)::boolean AND code = sqlc.arg(anchor)::text))
) AS available;

-- name: GetService :one
SELECT * FROM services WHERE id = $1;

-- name: LockService :one
SELECT * FROM services WHERE id = $1 FOR UPDATE;

-- name: InsertService :one
INSERT INTO services (id, code, name, description, endpoint, delivery, broker, environment, credentials, secret_id)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING *;

-- name: UpdateService :one
UPDATE services SET name=$2, description=$3, endpoint=$4, delivery=$5, broker=$6,
    environment=$7, credentials=$8, secret_id=$9, updated_at=clock_timestamp()
WHERE id=$1 RETURNING *;

-- name: DeleteService :execrows
DELETE FROM services WHERE id=$1;

-- name: SelectServices :many
SELECT code, id FROM services WHERE code = ANY($1::text[]) ORDER BY code FOR KEY SHARE;

-- name: EnvironmentServices :many
SELECT sqlc.embed(s), k.nonce, k.ciphertext
FROM services s LEFT JOIN secrets k ON s.delivery='direct' AND k.id=s.secret_id
WHERE s.code = ANY($1::text[]);

-- name: ServiceCodes :many
SELECT id, code FROM services WHERE id=ANY($1::uuid[]);

-- name: SessionServices :many
SELECT * FROM session_services WHERE session_id=ANY($1::uuid[]) ORDER BY session_id, service_code;

-- name: RunServices :many
SELECT * FROM run_services WHERE run_id=ANY($1::uuid[]) ORDER BY run_id, service_code;

-- name: AddSessionServices :exec
INSERT INTO session_services(session_id,service_code,service_id)
SELECT $1, code, id
FROM (SELECT unnest(sqlc.arg(codes)::text[]) AS code, unnest(sqlc.arg(ids)::uuid[]) AS id) AS a;

-- name: AddRunServices :exec
INSERT INTO run_services(run_id,service_code,service_id)
SELECT $1, code, id
FROM (SELECT unnest(sqlc.arg(codes)::text[]) AS code, unnest(sqlc.arg(ids)::uuid[]) AS id) AS a;
