CREATE TABLE discussions (
    id INTEGER PRIMARY KEY,
    workspace_id INTEGER NOT NULL REFERENCES workspaces(id),
    host_role_id INTEGER NOT NULL,
    topic TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open','closed')),
    max_rounds INTEGER NOT NULL CHECK (max_rounds BETWEEN 1 AND 5),
    context_refs_json TEXT NOT NULL DEFAULT '[]',
    resolution TEXT NOT NULL DEFAULT '',
    artifact_ref TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    closed_at TEXT NOT NULL DEFAULT '',
    UNIQUE (workspace_id,id),
    FOREIGN KEY (workspace_id,host_role_id) REFERENCES roles(workspace_id,id)
);
CREATE TABLE discussion_participants (
    workspace_id INTEGER NOT NULL,
    discussion_id INTEGER NOT NULL,
    role_id INTEGER NOT NULL,
    PRIMARY KEY (discussion_id,role_id),
    FOREIGN KEY (workspace_id,discussion_id) REFERENCES discussions(workspace_id,id),
    FOREIGN KEY (workspace_id,role_id) REFERENCES roles(workspace_id,id)
);
CREATE TABLE discussion_posts (
    id INTEGER PRIMARY KEY,
    workspace_id INTEGER NOT NULL,
    discussion_id INTEGER NOT NULL,
    role_id INTEGER NOT NULL,
    round INTEGER NOT NULL CHECK (round>=0),
    body TEXT NOT NULL,
    created_at TEXT NOT NULL,
    FOREIGN KEY (workspace_id,discussion_id) REFERENCES discussions(workspace_id,id),
    FOREIGN KEY (workspace_id,role_id) REFERENCES roles(workspace_id,id)
);
CREATE INDEX discussion_posts_thread ON discussion_posts(discussion_id,id);
CREATE UNIQUE INDEX discussion_posts_participant_round ON discussion_posts(discussion_id,role_id,round) WHERE round>0;
