-- Texts' attachments the module has let go of (sms.provider.v1 media_filed): texting
-- confirmed it saved the bytes, or sms_inbox_days ran out first. The media operation
-- answers expired for these refs instead of not_found. A row is kept for another
-- sms_inbox_days after the attachment went.
CREATE TABLE sms_media_gone (
    ref TEXT PRIMARY KEY,
    gone_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX sms_media_gone_at_idx ON sms_media_gone (gone_at);
