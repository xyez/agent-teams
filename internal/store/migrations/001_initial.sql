CREATE TABLE workspaces (
    id INTEGER PRIMARY KEY, key TEXT NOT NULL UNIQUE, root_path TEXT NOT NULL,
    config_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL
);

CREATE TABLE roles (
    id INTEGER PRIMARY KEY, workspace_id INTEGER NOT NULL REFERENCES workspaces(id),
    name TEXT NOT NULL, cli TEXT NOT NULL, duties TEXT NOT NULL DEFAULT '',
    subscriptions_json TEXT NOT NULL DEFAULT '{}', policy_json TEXT NOT NULL DEFAULT '{}',
    current_generation INTEGER NOT NULL DEFAULT 0 CHECK (current_generation >= 0),
    UNIQUE (workspace_id, name), UNIQUE (workspace_id, id)
);

CREATE TABLE instances (
    id INTEGER PRIMARY KEY, workspace_id INTEGER NOT NULL, role_id INTEGER NOT NULL,
    generation INTEGER NOT NULL CHECK (generation > 0), tmux_pane TEXT, cli_session_id TEXT,
    adapter TEXT NOT NULL, status TEXT NOT NULL CHECK (status IN
      ('starting','idle','busy','waiting','draining','offline','unknown')),
    capabilities_json TEXT NOT NULL DEFAULT '{}', context_value REAL, context_sample_at TEXT,
    last_event_seq INTEGER, process_json TEXT NOT NULL DEFAULT '{}',
    started_at TEXT NOT NULL, ended_at TEXT,
    UNIQUE (role_id, generation), UNIQUE (workspace_id, role_id, generation),
    UNIQUE (workspace_id, id, role_id, generation),
    FOREIGN KEY (workspace_id, role_id) REFERENCES roles(workspace_id, id)
);

CREATE TABLE instance_handoffs (
    workspace_id INTEGER NOT NULL, role_id INTEGER NOT NULL, from_generation INTEGER NOT NULL,
    to_generation INTEGER NOT NULL CHECK (to_generation = from_generation + 1),
    payload_json TEXT NOT NULL, created_at TEXT NOT NULL,
    PRIMARY KEY (role_id, to_generation),
    FOREIGN KEY (workspace_id, role_id, from_generation) REFERENCES instances(workspace_id, role_id, generation),
    FOREIGN KEY (workspace_id, role_id, to_generation) REFERENCES instances(workspace_id, role_id, generation)
);

CREATE TABLE tasks (
    id INTEGER PRIMARY KEY, workspace_id INTEGER NOT NULL, owner_role_id INTEGER NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('open','claimed','blocked','delivered','closed','cancelled')),
    blocked_by INTEGER, contract_version INTEGER NOT NULL DEFAULT 1 CHECK (contract_version > 0),
    handoff_json TEXT NOT NULL DEFAULT '{}', claim_generation INTEGER, claimed_at TEXT,
    deadline_at TEXT, delivery_ref TEXT, block_reason TEXT, updated_at TEXT NOT NULL,
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, owner_role_id) REFERENCES roles(workspace_id, id),
    FOREIGN KEY (workspace_id, owner_role_id, claim_generation) REFERENCES instances(workspace_id, role_id, generation),
    FOREIGN KEY (workspace_id, blocked_by) REFERENCES tasks(workspace_id, id)
);
CREATE INDEX tasks_owner_state ON tasks(owner_role_id, state, id);

CREATE TABLE task_dependencies (
    workspace_id INTEGER NOT NULL, task_id INTEGER NOT NULL, prerequisite_id INTEGER NOT NULL,
    CHECK (task_id <> prerequisite_id), PRIMARY KEY (task_id, prerequisite_id),
    FOREIGN KEY (workspace_id, task_id) REFERENCES tasks(workspace_id, id),
    FOREIGN KEY (workspace_id, prerequisite_id) REFERENCES tasks(workspace_id, id)
);
CREATE INDEX task_dependencies_prerequisite ON task_dependencies(prerequisite_id, task_id);

CREATE TABLE messages (
    id INTEGER PRIMARY KEY, workspace_id INTEGER NOT NULL,
    sender_role_id INTEGER, recipient_role_id INTEGER NOT NULL, task_id INTEGER,
    payload_json TEXT NOT NULL, state TEXT NOT NULL CHECK (state IN ('queued','notified','pulled','acted')),
    idempotency_key TEXT NOT NULL, notified_generation INTEGER, notified_at TEXT,
    pulled_at TEXT, acted_at TEXT, last_error TEXT, retry_at TEXT,
    UNIQUE (workspace_id, idempotency_key),
    FOREIGN KEY (workspace_id, recipient_role_id) REFERENCES roles(workspace_id, id),
    FOREIGN KEY (workspace_id, sender_role_id) REFERENCES roles(workspace_id, id),
    FOREIGN KEY (workspace_id, task_id) REFERENCES tasks(workspace_id, id),
    FOREIGN KEY (workspace_id, recipient_role_id, notified_generation)
      REFERENCES instances(workspace_id, role_id, generation)
);
CREATE INDEX messages_inbox ON messages(recipient_role_id, state, id);

CREATE TABLE message_activations (
    message_id INTEGER NOT NULL REFERENCES messages(id), generation INTEGER NOT NULL,
    attempt INTEGER NOT NULL CHECK (attempt > 0), last_error TEXT, retry_at TEXT,
    PRIMARY KEY (message_id, generation, attempt)
);

CREATE TABLE pending_prompts (
    id INTEGER PRIMARY KEY, workspace_id INTEGER NOT NULL,
    instance_id INTEGER NOT NULL, role_id INTEGER NOT NULL, generation INTEGER NOT NULL,
    native_scope TEXT NOT NULL, native_id TEXT NOT NULL, kind TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('open','responding','resolved','stale')),
    display_json TEXT NOT NULL, answer_json TEXT, answer_origin TEXT,
    requested_at TEXT NOT NULL, resolved_at TEXT, expires_at TEXT,
    local_ref TEXT, external_ref TEXT,
    UNIQUE (instance_id, native_scope, native_id),
    FOREIGN KEY (workspace_id, instance_id, role_id, generation)
      REFERENCES instances(workspace_id, id, role_id, generation)
);
CREATE INDEX pending_prompts_unresolved ON pending_prompts(workspace_id, state, id);

CREATE TABLE events (
    seq INTEGER PRIMARY KEY AUTOINCREMENT, workspace_id INTEGER NOT NULL REFERENCES workspaces(id),
    role_id INTEGER, instance_id INTEGER, generation INTEGER, type TEXT NOT NULL,
    entity_id INTEGER NOT NULL, source TEXT NOT NULL, dedupe_key TEXT,
    happened_at TEXT NOT NULL, recorded_at TEXT NOT NULL, data_json TEXT NOT NULL,
    UNIQUE (workspace_id, dedupe_key),
    FOREIGN KEY (workspace_id, role_id) REFERENCES roles(workspace_id, id),
    FOREIGN KEY (workspace_id, instance_id, role_id, generation)
      REFERENCES instances(workspace_id, id, role_id, generation)
);
CREATE INDEX events_workspace_seq ON events(workspace_id, seq);

CREATE TABLE subscription_cursors (
    workspace_id INTEGER NOT NULL REFERENCES workspaces(id), consumer TEXT NOT NULL,
    last_seq INTEGER NOT NULL CHECK (last_seq >= 0), PRIMARY KEY (workspace_id, consumer)
);

CREATE TABLE feishu_bindings (
    workspace_id INTEGER PRIMARY KEY REFERENCES workspaces(id), chat_id TEXT NOT NULL UNIQUE,
    overview_message_id TEXT, last_seq INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE feishu_role_topics (
    workspace_id INTEGER NOT NULL REFERENCES feishu_bindings(workspace_id), role_id INTEGER NOT NULL,
    topic_id TEXT NOT NULL, card_message_id TEXT, last_seq INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (workspace_id, role_id), UNIQUE (workspace_id, topic_id),
    FOREIGN KEY (workspace_id, role_id) REFERENCES roles(workspace_id, id)
);
