-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS sessions_profile;
CREATE INDEX CONCURRENTLY sessions_profile ON sessions ((configuration #>> '{public,agent,profile}'));

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sessions_profile;
