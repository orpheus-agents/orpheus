-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS sessions_profile;
-- Equality is sufficient, and legacy profile names can exceed the B-tree key limit.
CREATE INDEX CONCURRENTLY sessions_profile ON sessions USING hash ((configuration #>> '{public,agent,profile}'));

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS sessions_profile;
