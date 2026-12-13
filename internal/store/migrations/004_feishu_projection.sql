ALTER TABLE feishu_bindings ADD COLUMN overview_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE feishu_role_topics ADD COLUMN root_message_id TEXT NOT NULL DEFAULT '';
ALTER TABLE feishu_role_topics ADD COLUMN card_fingerprint TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX feishu_topic_root ON feishu_role_topics(workspace_id, root_message_id)
    WHERE root_message_id <> '';

CREATE TABLE feishu_prompt_cards (
    workspace_id INTEGER NOT NULL REFERENCES feishu_bindings(workspace_id),
    prompt_id INTEGER NOT NULL REFERENCES pending_prompts(id),
    message_id TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    PRIMARY KEY (workspace_id, prompt_id),
    UNIQUE (workspace_id, message_id)
);

CREATE TABLE feishu_receipts (
    event_id TEXT PRIMARY KEY, request_json TEXT NOT NULL,
    message_id INTEGER REFERENCES messages(id), prompt_id INTEGER REFERENCES pending_prompts(id),
    CHECK ((message_id IS NULL) <> (prompt_id IS NULL))
);
