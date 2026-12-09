-- Contract answers kept per verified sender and request_id, as the contract rules
-- require. contract_request_ids (keyed on request_id alone) is no longer written;
-- its last rows age out with the 7-day purge.
CREATE TABLE contract_answers (
    sender TEXT NOT NULL,
    request_id TEXT NOT NULL,
    operation TEXT NOT NULL,
    result JSONB,
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (sender, request_id)
);
CREATE INDEX contract_answers_created_idx ON contract_answers (created_at);
