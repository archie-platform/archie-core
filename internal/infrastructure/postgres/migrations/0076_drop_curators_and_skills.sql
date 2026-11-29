-- Curators, skills and the plugin settings that held only skills_dir are gone.

-- +goose Up
DELETE FROM apply_status WHERE kind IN ('curators', 'skills', 'plugin-settings');
DELETE FROM resource_history WHERE kind IN ('curators', 'skills', 'plugin-settings');
DELETE FROM resources WHERE kind IN ('curators', 'skills', 'plugin-settings');

-- +goose Down
SELECT 1;
