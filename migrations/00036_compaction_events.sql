-- +goose Up
ALTER TABLE session_events DROP CONSTRAINT session_events_type_check,
    ADD CONSTRAINT session_events_type_check CHECK (type IN ('run.updated', 'message.updated', 'tool_call.updated', 'sandbox.updated', 'compaction.updated'));
CREATE INDEX events_compaction_id ON session_events(session_id, (data->>'id'), sequence DESC) WHERE type = 'compaction.updated';

-- +goose Down
-- Refuse downgrade when it would invalidate persisted history.
ALTER TABLE session_events DROP CONSTRAINT session_events_type_check,
    ADD CONSTRAINT session_events_type_check CHECK (type IN ('run.updated', 'message.updated', 'tool_call.updated', 'sandbox.updated'));
DROP INDEX events_compaction_id;
