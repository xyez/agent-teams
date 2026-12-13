ALTER TABLE instances ADD COLUMN launch_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE tasks ADD COLUMN policy_snapshot_json TEXT NOT NULL DEFAULT 'null';
ALTER TABLE tasks ADD COLUMN reviewer_role_id INTEGER REFERENCES roles(id);
ALTER TABLE tasks ADD COLUMN review_version INTEGER;

CREATE TABLE document_sync (
    workspace_id INTEGER NOT NULL REFERENCES workspaces(id),
    document_id TEXT NOT NULL,
    source_path TEXT NOT NULL,
    revision TEXT NOT NULL,
    version INTEGER NOT NULL CHECK (version > 0),
    state TEXT NOT NULL CHECK (state IN ('pending','synced','failed')),
    error TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (workspace_id, document_id)
);
