-- +goose Up
ALTER TABLE session_events ADD CONSTRAINT session_events_type_with_compaction
    CHECK (type IN ('run.updated', 'message.updated', 'tool_call.updated', 'sandbox.updated', 'compaction.updated')) NOT VALID;

-- +goose Down
ALTER TABLE session_events VALIDATE CONSTRAINT session_events_type_check;
ALTER TABLE session_events DROP CONSTRAINT session_events_type_with_compaction;
