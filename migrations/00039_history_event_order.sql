-- +goose Up
-- +goose StatementBegin
CREATE FUNCTION history_event_order(event_type text, event_data jsonb)
RETURNS TABLE (sort_position bigint[])
LANGUAGE sql STABLE PARALLEL SAFE AS $$
SELECT ARRAY[
           r.number::bigint,
           CASE WHEN input_message.role = 'user' AND event_data->'position' = 'null'::jsonb
                     AND input_message.delivery_number <= start_message.delivery_number THEN 0
                WHEN event_data->'position' = 'null'::jsonb THEN 1 ELSE 0 END::bigint,
           COALESCE((event_data->'position'->>'item_index')::bigint, 0),
           (event_data->>'registered_sequence')::bigint
       ] AS sort_position
FROM runs r
LEFT JOIN messages input_message ON event_type = 'message.updated' AND input_message.id = (event_data->>'id')::uuid
LEFT JOIN LATERAL (
    -- The worker journals the start before publishing its batch's delivery
    -- updates. A pending version keeps its key even when replayed after start.
    -- A retry can only reuse or extend the original delivery prefix.
    SELECT min(m.delivery_number) AS delivery_number
    FROM operations o JOIN messages m ON m.id = o.message_id
    WHERE input_message.role = 'user' AND event_data->'position' = 'null'::jsonb
      AND event_data->>'delivery_status' <> 'pending'
      AND o.run_id = r.id AND o.kind = 'start'
) start_message ON true
WHERE r.id = (event_data->>'run_id')::uuid
  AND event_type IN ('message.updated','tool_call.updated','compaction.updated');
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION history_event_order(text, jsonb);
