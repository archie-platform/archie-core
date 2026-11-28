-- The schedules resource was removed in 0065; its apply status outlived it.

-- +goose Up
DELETE FROM apply_status WHERE kind = 'schedules';

-- +goose Down
SELECT 1;
