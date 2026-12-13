ALTER TABLE tasks ADD COLUMN parent_task_id INTEGER REFERENCES tasks(id);
ALTER TABLE tasks ADD COLUMN allow_subtasks INTEGER NOT NULL DEFAULT 0 CHECK (allow_subtasks IN (0,1));
CREATE INDEX tasks_parent_state ON tasks(parent_task_id,state);
