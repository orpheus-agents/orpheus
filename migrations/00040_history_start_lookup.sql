-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS operations_history_start;
CREATE INDEX CONCURRENTLY operations_history_start ON operations(run_id) INCLUDE (message_id) WHERE kind = 'start';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS operations_history_start;
