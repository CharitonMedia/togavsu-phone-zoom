-- A text whose attachment was read but which Zoom couldn't take, by verified
-- sender and request_id. A share link reads once, so a retry of the same request
-- can say why the file has to be attached again. No file or link is kept.
CREATE TABLE sms_send_outages (
    sender TEXT NOT NULL,
    request_id TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (sender, request_id)
);
CREATE INDEX sms_send_outages_created_idx ON sms_send_outages (created_at);
