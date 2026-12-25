-- +goose Up
ALTER TABLE templates ADD COLUMN harnesses text[];

-- +goose Down
ALTER TABLE templates DROP COLUMN harnesses;
