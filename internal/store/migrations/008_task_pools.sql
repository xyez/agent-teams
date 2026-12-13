ALTER TABLE tasks ADD COLUMN pool TEXT NOT NULL DEFAULT '';
CREATE INDEX tasks_pool_state ON tasks(workspace_id,pool,state);
