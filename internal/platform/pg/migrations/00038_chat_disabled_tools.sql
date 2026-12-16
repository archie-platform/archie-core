-- +goose Up
-- Tools an administrator switched off for chat. A disabled tool is left out of
-- what chat offers the model and refused if the model calls it anyway.
CREATE TABLE chat.disabled_tools (
    org_id      text NOT NULL,
    tool        text NOT NULL,
    disabled_by text NOT NULL DEFAULT '',
    disabled_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, tool)
);

-- +goose Down
DROP TABLE IF EXISTS chat.disabled_tools;
