-- Personas are gone; SOUL is the only chat identity text.

-- +goose Up
DELETE FROM apply_status WHERE kind = 'personas';
DELETE FROM resources WHERE kind = 'personas';

-- +goose Down
SELECT 1;
