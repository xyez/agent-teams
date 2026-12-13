// Package hub implements the durable business contracts shared by the future front ends.
package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"agent-teams/internal/store"
)

var (
	// ErrConflict maps to HTTP 409 when served by the hub API.
	ErrConflict = errors.New("state conflict")
	ErrNotFound = errors.New("entity not found")
	ErrInvalid  = errors.New("invalid request")
)

type Hub struct {
	store            *store.Store
	feishuCreateMu   sync.Mutex
	feishuCreate     FeishuGroupCreator
	roleLifecycle    RoleLifecycle
	discussionMu     sync.Mutex
	discussionWrites sync.WaitGroup
	discussionSeen   map[discussionKey]bool
	discussionDelay  time.Duration
	discussions      map[int64]*discussionBatch
	discussionTimer  *time.Timer
}

func New(s *store.Store, creator ...FeishuGroupCreator) *Hub {
	h := &Hub{
		store:           s,
		discussionDelay: time.Minute,
		discussions:     make(map[int64]*discussionBatch),
		discussionSeen:  make(map[discussionKey]bool),
	}
	if len(creator) > 0 {
		h.feishuCreate = creator[0]
	}
	return h
}

type Actor struct {
	WorkspaceID int64 `json:"workspace_id"`
	RoleID      int64 `json:"role_id"`
	Generation  int64 `json:"generation"`
}

type Event struct {
	Seq        int64
	RoleID     sql.NullInt64
	InstanceID sql.NullInt64
	Generation sql.NullInt64
	Type       string
	EntityID   int64
	Source     string
	HappenedAt string
	RecordedAt string
	Data       json.RawMessage
}

func currentTime() string { return timestamp(time.Now()) }

func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

func canonicalJSON(input json.RawMessage) (string, error) {
	if len(input) == 0 {
		return "{}", nil
	}
	if !json.Valid(input) {
		return "", fmt.Errorf("%w: invalid JSON", ErrInvalid)
	}
	var object any
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	if err := decoder.Decode(&object); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	raw, err := json.Marshal(object)
	return string(raw), err
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func roleGeneration(ctx context.Context, tx storeReader, workspaceID, roleID int64) (int64, error) {
	var gen int64
	err := tx.QueryRowContext(ctx, "SELECT current_generation FROM roles WHERE workspace_id=? AND id=? AND deleted_at IS NULL",
		workspaceID, roleID).Scan(&gen)
	return gen, notFound(err)
}

func fence(ctx context.Context, tx storeReader, actor Actor) error {
	generation, err := roleGeneration(ctx, tx, actor.WorkspaceID, actor.RoleID)
	if err != nil {
		return err
	}
	if generation == 0 || actor.Generation != generation {
		return fmt.Errorf("%w: instance generation %d is not current (current %d)", ErrConflict, actor.Generation, generation)
	}
	return nil
}

func event(ctx context.Context, tx *sql.Tx, actor Actor, source, kind string, id int64, key, at string, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO events(workspace_id,role_id,instance_id,generation,type,entity_id,source,dedupe_key,happened_at,recorded_at,data_json)
	VALUES(?,NULLIF(?,0),(SELECT id FROM instances WHERE workspace_id=? AND role_id=? AND generation=?),
	       NULLIF(?,0),?,?,?,NULLIF(?,''),?,?,?)`,
		actor.WorkspaceID, actor.RoleID, actor.WorkspaceID, actor.RoleID, actor.Generation,
		actor.Generation, kind, id, source, key, at, at, string(payload))
	if err != nil {
		return err
	}
	if source == "subscription" {
		return nil // Generated message notifications are delivery plumbing.
	}
	seq, err := result.LastInsertId()
	if err != nil {
		return err
	}
	return routeSubscriptions(ctx, tx, actor, seq, kind, id, at, payload)
}

func (h *Hub) CreateWorkspace(ctx context.Context, key, root string, config json.RawMessage) (int64, error) {
	if key == "" || root == "" {
		return 0, fmt.Errorf("%w: workspace key and root required", ErrInvalid)
	}
	body, err := canonicalJSON(config)
	if err != nil {
		return 0, err
	}
	var id int64
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		at := currentTime()
		if err := tx.QueryRowContext(ctx, "INSERT INTO workspaces(key,root_path,config_json,created_at) VALUES(?,?,?,?) RETURNING id",
			key, root, body, at).Scan(&id); err != nil {
			return err
		}
		return event(ctx, tx, Actor{WorkspaceID: id}, "operator", "workspace.created", id, "", at, nil)
	})
	return id, err
}

func (h *Hub) CreateRole(ctx context.Context, workspaceID int64, name, cli, duties string) (int64, error) {
	return h.PutRole(ctx, Role{WorkspaceID: workspaceID, Name: name, CLI: cli, Duties: duties})
}

func (h *Hub) Events(ctx context.Context, workspaceID, after int64, limit int) ([]Event, error) {
	if limit < 1 {
		return nil, fmt.Errorf("%w: limit must be positive", ErrInvalid)
	}
	rows, err := h.store.Reader().QueryContext(ctx, `SELECT seq,role_id,instance_id,generation,type,entity_id,source,happened_at,recorded_at,data_json
	FROM events WHERE workspace_id=? AND seq>? ORDER BY seq LIMIT ?`, workspaceID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		var e Event
		var payload string
		if err := rows.Scan(&e.Seq, &e.RoleID, &e.InstanceID, &e.Generation, &e.Type, &e.EntityID,
			&e.Source, &e.HappenedAt, &e.RecordedAt, &payload); err != nil {
			return nil, err
		}
		e.Data = json.RawMessage(payload)
		events = append(events, e)
	}
	return events, rows.Err()
}
