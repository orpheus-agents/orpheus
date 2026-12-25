-- +goose Up
ALTER TABLE templates ADD CONSTRAINT templates_harnesses_check CHECK (
    harnesses IS NOT NULL AND harnesses IN (
        ARRAY['codex'], ARRAY['opencode'],
        ARRAY['codex', 'opencode'], ARRAY['opencode', 'codex']
    )
) NOT VALID;
ALTER TABLE templates VALIDATE CONSTRAINT templates_harnesses_check;
ALTER TABLE templates ALTER COLUMN harnesses SET NOT NULL;

-- +goose Down
ALTER TABLE templates ALTER COLUMN harnesses DROP NOT NULL,
    DROP CONSTRAINT templates_harnesses_check;
