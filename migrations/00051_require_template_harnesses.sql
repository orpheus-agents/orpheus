-- +goose Up
-- The validated check proves non-nullability without another table scan.
ALTER TABLE templates ALTER COLUMN harnesses SET NOT NULL;

-- +goose Down
ALTER TABLE templates ALTER COLUMN harnesses DROP NOT NULL;
