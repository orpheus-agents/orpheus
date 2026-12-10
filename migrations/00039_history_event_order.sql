-- +goose Up
-- Project the same versioned event ordering for snapshot pages and event replay.
CREATE VIEW history_event_order AS
SELECT e.session_id, e.sequence,
       ARRAY[
           r.number::bigint,
           CASE WHEN input_message.role = 'user' AND e.data->'position' = 'null'::jsonb
                     AND input_message.delivery_number <= start_message.delivery_number THEN 0
                WHEN e.data->'position' = 'null'::jsonb THEN 1 ELSE 0 END::bigint,
           COALESCE((e.data->'position'->>'item_index')::bigint, 0),
           (e.data->>'registered_sequence')::bigint
       ] AS sort_position
FROM session_events e
JOIN runs r ON r.session_id = e.session_id AND r.id = (e.data->>'run_id')::uuid
LEFT JOIN messages input_message ON e.type = 'message.updated' AND input_message.id = (e.data->>'id')::uuid
LEFT JOIN LATERAL (
    -- The worker journals the start before publishing its batch's delivery
    -- updates. A pending version keeps its key even when replayed after start.
    -- A retry can only reuse or extend the original delivery prefix.
    SELECT min(m.delivery_number) AS delivery_number
    FROM operations o JOIN messages m ON m.id = o.message_id
    WHERE input_message.role = 'user' AND e.data->'position' = 'null'::jsonb
      AND e.data->>'delivery_status' <> 'pending'
      AND o.run_id = r.id AND o.kind = 'start'
) start_message ON true
WHERE e.type IN ('message.updated','tool_call.updated','compaction.updated');

-- +goose Down
DROP VIEW history_event_order;
