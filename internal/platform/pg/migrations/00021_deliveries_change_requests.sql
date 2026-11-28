-- +goose Up
ALTER TABLE deliveries.messages
    DROP CONSTRAINT IF EXISTS messages_kind_check;
ALTER TABLE deliveries.messages
    ADD CONSTRAINT messages_kind_check
    CHECK (kind IN ('notification', 'approval_request', 'approval_answer', 'change_request', 'change_request_withdraw'));

-- +goose Down
ALTER TABLE deliveries.messages
    DROP CONSTRAINT IF EXISTS messages_kind_check;
ALTER TABLE deliveries.messages
    ADD CONSTRAINT messages_kind_check
    CHECK (kind IN ('notification', 'approval_request', 'approval_answer'));
