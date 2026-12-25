-- +goose Up
UPDATE templates SET harnesses = CASE
    WHEN template_name ILIKE '%codex%' AND template_name NOT ILIKE '%opencode%' THEN ARRAY['codex']
    WHEN template_name ILIKE '%opencode%' AND template_name NOT ILIKE '%codex%' THEN ARRAY['opencode']
    ELSE ARRAY['codex', 'opencode']
END
WHERE harnesses IS NULL;

-- +goose Down
-- Keep operator edits until the column is dropped.
SELECT 1;
