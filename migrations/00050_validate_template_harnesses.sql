-- +goose Up
-- Validate after the ADD CONSTRAINT transaction releases its exclusive lock.
ALTER TABLE templates VALIDATE CONSTRAINT templates_harnesses_check;

-- +goose Down
-- The preceding migration drops the check on rollback.
SELECT 1;
