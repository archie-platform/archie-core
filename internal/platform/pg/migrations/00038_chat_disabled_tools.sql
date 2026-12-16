-- +goose Up
-- Tools an administrator switched off for chat. A disabled tool is left out of
-- what chat offers the model and refused if the model calls it anyway.
--
-- The chat baseline declared a disabled_tools table keyed by installation and
-- action that nothing ever wrote to; the kill switch names a tool the way the
-- model sees it, so the table is replaced.
DROP TABLE chat.disabled_tools;
CREATE TABLE chat.disabled_tools (
    org_id      text NOT NULL,
    tool        text NOT NULL,
    disabled_by text NOT NULL DEFAULT '',
    disabled_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, tool)
);

-- +goose Down
DROP TABLE IF EXISTS chat.disabled_tools;
