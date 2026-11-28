-- +goose Up
ALTER TABLE deliveries.messages
    ADD COLUMN recipient_id text NOT NULL DEFAULT '',
    ADD COLUMN recipient text NOT NULL DEFAULT '';

ALTER TABLE deliveries.messages
    DROP CONSTRAINT IF EXISTS messages_org_id_channel_key_key;

ALTER TABLE deliveries.messages
    ADD CONSTRAINT messages_org_id_channel_recipient_key_key
    UNIQUE (org_id, channel, recipient, key);

ALTER TABLE approvals.requests
    ADD COLUMN approver_id text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE approvals.requests
    DROP COLUMN IF EXISTS approver_id;

ALTER TABLE deliveries.messages
    DROP CONSTRAINT IF EXISTS messages_org_id_channel_recipient_key_key;

ALTER TABLE deliveries.messages
    ADD CONSTRAINT messages_org_id_channel_key_key
    UNIQUE (org_id, channel, key);

ALTER TABLE deliveries.messages
    DROP COLUMN IF EXISTS recipient,
    DROP COLUMN IF EXISTS recipient_id;
