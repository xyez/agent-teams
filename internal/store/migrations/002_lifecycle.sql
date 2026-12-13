ALTER TABLE workspaces ADD COLUMN deleted_at TEXT;
ALTER TABLE roles ADD COLUMN deleted_at TEXT;

CREATE INDEX tasks_deadlines ON tasks(deadline_at) WHERE deadline_at IS NOT NULL;
CREATE INDEX prompts_deadlines ON pending_prompts(expires_at) WHERE expires_at IS NOT NULL;

-- Keep full fractional precision while making earlier UTC RFC3339 values sortable.
UPDATE tasks SET deadline_at = CASE
    WHEN length(deadline_at)=20 THEN substr(deadline_at,1,19) || '.000000000Z'
    ELSE substr(deadline_at,1,length(deadline_at)-1) || substr('000000000', 1, 30-length(deadline_at)) || 'Z'
END WHERE deadline_at IS NOT NULL AND length(deadline_at)<30;
UPDATE pending_prompts SET expires_at = CASE
    WHEN length(expires_at)=20 THEN substr(expires_at,1,19) || '.000000000Z'
    ELSE substr(expires_at,1,length(expires_at)-1) || substr('000000000', 1, 30-length(expires_at)) || 'Z'
END WHERE expires_at IS NOT NULL AND length(expires_at)<30;
