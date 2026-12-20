-- +goose Up
ALTER TABLE runs DROP COLUMN services_legacy;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM services) THEN
        RAISE EXCEPTION 'Cannot roll back a populated service catalog';
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE runs ADD COLUMN services_legacy jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(services_legacy) = 'array');
