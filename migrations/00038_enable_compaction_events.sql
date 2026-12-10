-- +goose Up
-- Validate under SHARE UPDATE EXCLUSIVE while the old check still protects
-- existing writers. Acquire ACCESS EXCLUSIVE only for the final catalog change.
ALTER TABLE session_events VALIDATE CONSTRAINT session_events_type_with_compaction;
ALTER TABLE session_events DROP CONSTRAINT session_events_type_check;

-- +goose Down
ALTER TABLE session_events ADD CONSTRAINT session_events_type_check
    CHECK (type IN ('run.updated', 'message.updated', 'tool_call.updated', 'sandbox.updated')) NOT VALID;
-- The new check fences writers. Refuse to invalidate any persisted history.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM session_events WHERE type = 'compaction.updated') THEN
        RAISE EXCEPTION 'Cannot downgrade with recorded compactions' USING ERRCODE = 'check_violation';
    END IF;
END $$;
-- +goose StatementEnd
