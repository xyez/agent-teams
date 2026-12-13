ALTER TABLE instances ADD COLUMN context_sample_json TEXT;
ALTER TABLE pending_prompts ADD COLUMN manual_only INTEGER NOT NULL DEFAULT 0 CHECK (manual_only IN (0,1));

CREATE TABLE native_callbacks (
    instance_id INTEGER NOT NULL REFERENCES instances(id),
    event_key TEXT NOT NULL, request_hash TEXT NOT NULL, result_json TEXT NOT NULL,
    recorded_at TEXT NOT NULL, PRIMARY KEY(instance_id,event_key)
);

CREATE TABLE stop_continuations (
    instance_id INTEGER NOT NULL REFERENCES instances(id),
    batch_last_id INTEGER NOT NULL REFERENCES messages(id), requested_at TEXT NOT NULL,
    PRIMARY KEY(instance_id,batch_last_id)
);
