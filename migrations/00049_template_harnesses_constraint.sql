-- +goose Up
ALTER TABLE templates ADD CONSTRAINT templates_harnesses_check CHECK (
    harnesses IS NOT NULL AND harnesses IN (
        ARRAY['codex'], ARRAY['opencode'],
        ARRAY['codex', 'opencode'], ARRAY['opencode', 'codex']
    )
) NOT VALID;

-- +goose Down
ALTER TABLE templates DROP CONSTRAINT templates_harnesses_check;
