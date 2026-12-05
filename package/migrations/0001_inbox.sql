-- Provider-owned inbox, opaque artifact locations and short-lived side-effect receipts.
CREATE TABLE webhook_inbox (
    id UUID PRIMARY KEY,
    delivery_key TEXT NOT NULL,
    received_at TIMESTAMPTZ NOT NULL,
    event_name TEXT NOT NULL,
    zoom_object_id TEXT NOT NULL DEFAULT '',
    signature_ok BOOLEAN NOT NULL,
    status TEXT NOT NULL,
    status_detail TEXT NOT NULL DEFAULT '',
    payload JSONB NOT NULL,
    backfilled BOOLEAN NOT NULL DEFAULT FALSE,
    retry_count INTEGER NOT NULL DEFAULT 0,
    delivered_count INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    processed_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX webhook_inbox_verified_delivery_idx ON webhook_inbox (delivery_key) WHERE signature_ok;
CREATE INDEX webhook_inbox_status_idx ON webhook_inbox (status, next_attempt_at);
CREATE TABLE contract_request_ids (
    request_id TEXT PRIMARY KEY,
    operation TEXT NOT NULL,
    result JSONB,
    created_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE artifact_locations (
    ref TEXT PRIMARY KEY,
    download_url TEXT NOT NULL
);
CREATE TABLE pending_transcripts (
    ref TEXT PRIMARY KEY,
    event_data JSONB NOT NULL,
    next_check_at TIMESTAMPTZ NOT NULL,
    retry_count INTEGER NOT NULL DEFAULT 0
);
