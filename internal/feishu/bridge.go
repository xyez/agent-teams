package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"strconv"
	"strings"
	"time"

	"agent-teams/internal/hub"
)

const (
	overviewKey     = "overview"
	promptPrefix    = "prompt:"
	projectionRetry = time.Second
)

var (
	errProjectionTransport = errors.New("Feishu card transport")
	errTopicModeRequired   = errors.New("configure a topic-mode Feishu group")
)

type projectionFailure struct {
	next  time.Time
	delay time.Duration
}

// Run consumes the Hub's committed sequence and refreshes the read model on
// each long-connection attach. Card receipts are written as each upsert succeeds.
func (b *Bridge) Run(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	connected := make(chan struct{}, 1)
	listener := make(chan error, 1)
	listenerDone := make(chan struct{})
	defer func() { stop(); <-listenerDone }()
	go func() {
		defer close(listenerDone)
		listener <- b.Transport.Listen(ctx, b.handlers(func() {
			select {
			case connected <- struct{}{}:
			default:
			}
		}))
	}()
	type projection struct {
		bridge   Bridge
		group    hub.FeishuGroup
		cursor   int64
		failures map[string]projectionFailure
	}
	states := make(map[int64]*projection)
	legacyPending := b.Config.WorkspaceID > 0 && b.Config.ChatID != ""
	refresh := true
	timer := time.NewTimer(projectionRetry)
	timer.Stop()
	defer timer.Stop()
	for ctx.Err() == nil {
		changed := b.Hub.Changed()
		if legacyPending {
			_, err := b.Hub.Workspace(ctx, b.Config.WorkspaceID)
			if err == nil {
				if err := b.Hub.BindFeishuGroup(ctx, b.Config.WorkspaceID, b.Config.ChatID); err != nil {
					return err
				}
				legacyPending = false
			} else if !errors.Is(err, hub.ErrNotFound) {
				return err
			}
		}
		groups, err := b.Hub.FeishuGroups(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		for id := range states {
			if _, ok := groups[id]; !ok {
				delete(states, id)
			}
		}
		var next time.Time
		for id, group := range groups {
			state, exists := states[id]
			if !exists {
				clone := *b
				clone.Config.WorkspaceID, clone.Config.ChatID = id, group.ChatID
				state = &projection{bridge: clone, group: group, cursor: group.Seq, failures: make(map[string]projectionFailure)}
				states[id] = state
			}
			if err := state.bridge.project(ctx, &state.group, &state.cursor, refresh || !exists, state.failures); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("Feishu project workspace %d: %w", id, err)
			}
			for _, failure := range state.failures {
				if next.IsZero() || failure.next.Before(next) {
					next = failure.next
				}
			}
		}
		refresh = false
		var retry <-chan time.Time
		if !next.IsZero() {
			timer.Reset(time.Until(next))
			retry = timer.C
		}
		select {
		case <-ctx.Done():
			return nil
		case <-connected:
			refresh = true
		case <-changed:
		case <-retry:
			refresh = true
		case err := <-listener:
			return err
		}
		timer.Stop()
	}
	return nil
}

func (b *Bridge) project(ctx context.Context, group *hub.FeishuGroup, cursor *int64, refresh bool, failures map[string]projectionFailure) error {
	ws := b.Config.WorkspaceID
	for !refresh {
		events, err := b.Hub.Events(ctx, ws, *cursor, 100)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return b.checkpoint(ctx, group, *cursor, failures)
		}
		for _, event := range events {
			if meaningful(event) {
				refresh = true
				break
			}
		}
		*cursor = events[len(events)-1].Seq
	}

	view, err := b.Hub.Dashboard(ctx, ws)
	if err != nil {
		return err
	}
	topics, err := b.Hub.FeishuTopics(ctx, ws)
	if err != nil {
		return err
	}
	cards, err := b.Hub.FeishuProjectionCards(ctx, ws)
	if err != nil {
		return err
	}

	now := time.Now()
	retrying := make(map[string]projectionFailure)
	attempt := func(key string, write func() error) error {
		previous := failures[key]
		if time.Now().Before(previous.next) {
			retrying[key] = previous
			return nil
		}
		err := write()
		if !errors.Is(err, errProjectionTransport) || errors.Is(err, errTopicModeRequired) {
			return err
		}
		if previous.delay == 0 {
			log.Printf("Feishu workspace %d: %v; waiting to retry", ws, err)
		}
		delay := min(max(projectionRetry, previous.delay*2), 30*time.Second)
		retrying[key] = projectionFailure{next: time.Now().Add(delay), delay: delay}
		return nil
	}
	upsert := func(key, root, fingerprint string, content func() Card) error {
		current := cards[key]
		if current.MessageID != "" && current.Fingerprint == fingerprint {
			return nil
		}
		return attempt("card:"+key, func() error {
			id, err := b.Transport.WriteCard(ctx, Target{
				ChatID: group.ChatID, RootID: root, MessageID: current.MessageID,
			}, fmt.Sprintf("agt:%d:card:%s", ws, key), content())
			if err != nil {
				return fmt.Errorf("%w: card %s: %w", errProjectionTransport, key, err)
			}
			return b.Hub.SaveFeishuCard(ctx, ws, key, id, fingerprint)
		})
	}
	if err := upsert(overviewKey, "", cardFingerprint(overviewCard(view, now, false)), func() Card {
		return overviewCard(view, now, true)
	}); err != nil {
		return err
	}
	for _, role := range view.Roles {
		roleID := role.Role.ID
		topic, exists := topics[roleID]
		if !exists {
			key := fmt.Sprintf("agt:%d:topic:%d", ws, roleID)
			if err := attempt(key, func() error {
				created, err := b.Transport.CreateTopic(ctx, group.ChatID, key, role.Role.Name)
				if err != nil {
					return fmt.Errorf("%w: role %d topic: %w", errProjectionTransport, roleID, err)
				}
				if err := b.Hub.BindFeishuTopic(ctx, ws, roleID, created.RootID, created.ThreadID); err != nil {
					return err
				}
				topics[roleID] = hub.FeishuTopic{RootID: created.RootID, ThreadID: created.ThreadID}
				return nil
			}); err != nil {
				return err
			}
			topic, exists = topics[roleID]
			if !exists {
				continue
			}
		}
		if err := upsert(fmt.Sprintf("role:%d", roleID), topic.RootID, cardFingerprint(roleCard(view, role, false)), func() Card {
			return roleCard(view, role, true)
		}); err != nil {
			return err
		}
	}

	pending := make(map[string]bool, len(view.Prompts))
	for _, prompt := range view.Prompts {
		key := fmt.Sprintf("%s%d", promptPrefix, prompt.ID)
		pending[key] = true
		topic, exists := topics[prompt.RoleID]
		if !exists {
			continue
		}
		card := promptCard(prompt, len(b.Config.Operators) != 0)
		if err := upsert(key, topic.RootID, cardFingerprint(card), func() Card { return card }); err != nil {
			return err
		}
	}
	for key, previous := range cards {
		id, ok := terminalPromptID(key, pending)
		if !ok {
			continue
		}
		resolved := terminalPromptCard(id, "resolved")
		stale := terminalPromptCard(id, "stale")
		resolvedID, staleID := cardFingerprint(resolved), cardFingerprint(stale)
		if previous.Fingerprint == resolvedID || previous.Fingerprint == staleID {
			// Upgrade an existing terminal receipt without rewriting its remote card.
			if err := b.Hub.SaveFeishuCard(ctx, ws, key, previous.MessageID, "terminal:"+previous.Fingerprint); err != nil {
				return err
			}
			continue
		}
		state, err := b.Hub.FeishuPromptState(ctx, ws, id)
		if err != nil && !errors.Is(err, hub.ErrNotFound) {
			return err
		}
		card, fingerprint := stale, staleID
		if state == "resolved" {
			card, fingerprint = resolved, resolvedID
		}
		if err := upsert(key, "", "terminal:"+fingerprint, func() Card { return card }); err != nil {
			return err
		}
	}
	// Keep the durable checkpoint behind any failed delivery. Successful card
	// fingerprints and topic bindings let pending deliveries replay on restart.
	clear(failures)
	maps.Copy(failures, retrying)
	*cursor = max(*cursor, view.Seq)
	return b.checkpoint(ctx, group, *cursor, failures)
}

func (b *Bridge) checkpoint(ctx context.Context, group *hub.FeishuGroup, cursor int64, failures map[string]projectionFailure) error {
	if len(failures) != 0 || cursor <= group.Seq {
		return nil
	}
	if err := b.Hub.SetFeishuSeq(ctx, b.Config.WorkspaceID, cursor); err != nil {
		return err
	}
	group.Seq = cursor
	return nil
}

func terminalPromptID(key string, pending map[string]bool) (int64, bool) {
	if pending[key] || !strings.HasPrefix(key, promptPrefix) {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(key, promptPrefix), 10, 64)
	return id, err == nil && id > 0
}

func meaningful(event hub.Event) bool {
	switch event.Type {
	case "workspace.updated", "instance.activated", "instance.status_changed", "instance.observation_lost":
		return true
	case "instance.callback":
		var change struct {
			StatusChanged bool `json:"status_changed"`
		}
		return json.Unmarshal(event.Data, &change) == nil && change.StatusChanged
	default:
		return strings.HasPrefix(event.Type, "role.") || strings.HasPrefix(event.Type, "task.") ||
			strings.HasPrefix(event.Type, "prompt.")
	}
}

func cardFingerprint(card Card) string {
	encoded, _ := json.Marshal(card)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}
