-- Work the module does once after an upgrade, by name. A migration may only change
-- the schema, so a one-time change to rows is done by the worker, which records it
-- here in the same transaction and never does it again.
CREATE TABLE one_time_work (
    name TEXT PRIMARY KEY,
    done_at TIMESTAMPTZ NOT NULL
);
