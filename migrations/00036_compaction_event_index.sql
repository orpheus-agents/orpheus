-- +goose NO TRANSACTION
-- +goose Up
-- A cancelled concurrent build can leave an invalid index. This index belongs
-- to this migration and the new event type is still forbidden at this point.
DROP INDEX CONCURRENTLY IF EXISTS events_compaction_id;
CREATE INDEX CONCURRENTLY events_compaction_id ON session_events(session_id, (data->>'id'), sequence DESC) WHERE type = 'compaction.updated';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS events_compaction_id;
