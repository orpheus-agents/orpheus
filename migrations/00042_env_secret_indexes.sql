-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS sessions_env_secret;
CREATE INDEX CONCURRENTLY sessions_env_secret ON sessions(env_secret_id) WHERE env_secret_id IS NOT NULL;
DROP INDEX CONCURRENTLY IF EXISTS runs_env_secret;
CREATE INDEX CONCURRENTLY runs_env_secret ON runs(env_secret_id) WHERE env_secret_id IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS runs_env_secret;
DROP INDEX CONCURRENTLY IF EXISTS sessions_env_secret;
