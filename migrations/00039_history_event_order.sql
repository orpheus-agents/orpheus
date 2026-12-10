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
    SELECT m.delivery_number
    FROM operations o JOIN messages m ON m.id = o.message_id
    WHERE o.session_id = e.session_id AND o.run_id = r.id AND o.kind = 'start'
      AND o.created_at <= e.created_at
    ORDER BY o.created_at LIMIT 1
) start_message ON input_message.role = 'user' AND e.data->'position' = 'null'::jsonb
WHERE e.type IN ('message.updated','tool_call.updated','compaction.updated');

-- +goose Down
DROP VIEW history_event_order;
