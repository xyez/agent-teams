package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"agent-teams/internal/adapter"
)

// Usage records protocol values without deriving an unverified UI percentage.
type Usage struct {
	InputTokens   *int64 `json:"inputTokens"`
	TotalTokens   *int64 `json:"totalTokens"`
	ContextWindow *int64 `json:"contextWindow"`
}

type Prompt struct {
	ConnectionID string
	ThreadID     string
	TurnID       string
	RequestID    string
	Submitted    bool
	Kind         string
	Display      json.RawMessage
}

// Snapshot is the latest observed state of the exact native thread.
type Snapshot struct {
	ThreadID         string
	CLIVersion       string
	TurnID           string
	Status           string
	Usage            *Usage
	Pending          []Prompt
	ObservationError string
}

type nativeState struct {
	threadID          string
	cliVersion        string
	turnID            string
	nativeStatus      string
	rolloutPath       string
	initialIdle       bool
	stopPending       bool
	nativeIdle        bool
	turnCompleted     bool
	turnSucceeded     bool
	submitting        bool
	disconnected      bool
	usage             *Usage
	prompts           map[string]Prompt
	responding        map[string]bool
	observationError  string
	sequence          uint64
	reportedStatus    string
	lateReminder      <-chan wireMessage
	reminderTurn      string
	failedResolutions map[string]adapter.Callback
}

func (s *nativeState) status() string {
	switch {
	case s.disconnected:
		return "unknown"
	case len(s.prompts) > 0 || s.nativeStatus == "waiting":
		return "waiting"
	// Terminal completion and thread idle may arrive in either order.
	case !s.submitting && !s.stopPending && s.nativeIdle && (s.initialIdle || s.turnSucceeded):
		return "idle"
	case s.submitting || s.stopPending || s.nativeStatus == "active" || s.turnID != "" && !s.turnCompleted:
		return "busy"
	default:
		return "unknown"
	}
}

func (s *nativeState) startTurn(turnID string) {
	s.turnID = turnID
	s.nativeStatus = "active"
	s.initialIdle = false
	s.stopPending = false
	s.nativeIdle = false
	s.turnCompleted = false
	s.turnSucceeded = false
	s.prompts = nil
	s.responding = nil
}

type threadStatus struct {
	Type        string   `json:"type"`
	ActiveFlags []string `json:"activeFlags"`
}

func (s *nativeState) updateThreadStatus(status threadStatus) {
	s.nativeStatus = status.Type
	s.nativeIdle = status.Type == "idle" && len(status.ActiveFlags) == 0
	if !s.nativeIdle {
		s.initialIdle = false
		if s.nativeStatus == "idle" {
			s.nativeStatus = "unknown"
		}
	}
	for _, flag := range status.ActiveFlags {
		if strings.HasPrefix(flag, "waiting") {
			s.nativeStatus = "waiting"
			return
		}
	}
}

func (c *Client) attach(raw json.RawMessage) error {
	var reply struct {
		Thread struct {
			ID         string       `json:"id"`
			CLIVersion string       `json:"cliVersion"`
			Path       string       `json:"path"`
			Status     threadStatus `json:"status"`
			Turns      []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"turns"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return err
	}
	thread := reply.Thread
	if thread.ID == "" || c.expectedThread != "" && thread.ID != c.expectedThread {
		return errors.New("codex: app-server returned an unexpected thread")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &c.state
	s.threadID = thread.ID
	s.cliVersion = thread.CLIVersion
	s.rolloutPath = thread.Path
	for _, turn := range thread.Turns {
		if turn.ID != "" && turn.Status == "inProgress" {
			s.startTurn(turn.ID)
		}
	}
	s.updateThreadStatus(thread.Status)
	s.initialIdle = s.nativeIdle && s.turnID == ""
	return nil
}

func copyInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	valueCopy := *value
	return &valueCopy
}

func (c *Client) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &c.state
	result := Snapshot{ThreadID: s.threadID, CLIVersion: s.cliVersion, TurnID: s.turnID, Status: s.status(), ObservationError: s.observationError}
	if s.usage != nil {
		result.Usage = &Usage{InputTokens: copyInt64(s.usage.InputTokens), TotalTokens: copyInt64(s.usage.TotalTokens),
			ContextWindow: copyInt64(s.usage.ContextWindow)}
	}
	for _, prompt := range s.prompts {
		prompt.Submitted = s.responding[prompt.RequestID]
		prompt.Display = append(json.RawMessage(nil), prompt.Display...)
		result.Pending = append(result.Pending, prompt)
	}
	sort.Slice(result.Pending, func(i, j int) bool { return result.Pending[i].RequestID < result.Pending[j].RequestID })
	return result
}

// Notify signals work to the host without changing observed native status.
func (c *Client) Notify() { c.signal() }

// ErrReminderRejected is an explicit app-server response to the fixed reminder.
var ErrReminderRejected = errors.New("codex: reminder rejected")

type reminderReply struct {
	Turn struct {
		ID string `json:"id"`
	} `json:"turn"`
}

// Remind starts one fixed turn only after the native thread is confirmed idle.
// An uncertain write may already have been accepted, so does not restore idle.
func (c *Client) Remind(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.mu.Lock()
	if c.state.status() != "idle" || c.state.lateReminder != nil {
		c.mu.Unlock()
		return "", ErrNotIdle
	}
	threadID, previous := c.state.threadID, c.state.turnID
	c.state.submitting = true
	c.mu.Unlock()
	c.signal()

	var result reminderReply
	var late <-chan wireMessage
	err := c.requestWithLateReply(ctx, "turn/start", map[string]any{
		"threadId": threadID,
		"input":    []map[string]string{{"type": "text", "text": Reminder}},
	}, &result, &late)
	c.mu.Lock()
	if late != nil {
		c.state.lateReminder = late
		c.state.reminderTurn = previous
	}
	turn, err := c.finishReminder(previous, result, err)
	c.mu.Unlock()
	c.signal()
	return turn, err
}

// finishReminder applies a synchronous or late response to this exact request.
// c.mu is held by the caller.
func (c *Client) finishReminder(previous string, result reminderReply, err error) (string, error) {
	c.state.submitting = false
	var rejected *rpcError
	if errors.As(err, &rejected) {
		return "", fmt.Errorf("%w: %w", ErrReminderRejected, err)
	}
	if err == nil && result.Turn.ID == "" {
		err = errors.New("codex: reminder response omitted turn ID")
	}
	if c.state.turnID == previous {
		if err == nil {
			c.state.startTurn(result.Turn.ID)
		} else {
			c.state.nativeIdle = false
		}
	}
	return result.Turn.ID, err
}

// ReconcileReminder accepts a late answer only for the exact in-flight RPC.
// No response is evidence of uncertainty, even if the thread otherwise looks idle.
func (c *Client) ReconcileReminder() (turn string, err error, observed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case reply := <-c.state.lateReminder:
		c.state.lateReminder = nil
		var result reminderReply
		if reply.Error != nil {
			err = reply.Error
			if c.state.turnID == c.state.reminderTurn && c.state.nativeStatus == "idle" {
				c.state.nativeIdle = true
			}
		} else {
			err = json.Unmarshal(reply.Result, &result)
		}
		turn, err = c.finishReminder(c.state.reminderTurn, result, err)
		return turn, err, true
	default:
		return "", nil, false
	}
}

type nativeParams struct {
	ThreadID  string          `json:"threadId"`
	TurnID    string          `json:"turnId"`
	RequestID json.RawMessage `json:"requestId"`
	Turn      struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"turn"`
	Status threadStatus `json:"status"`
	Run    struct {
		EventName string `json:"eventName"`
		Status    string `json:"status"`
	} `json:"run"`
	TokenUsage struct {
		Last struct {
			InputTokens *int64 `json:"inputTokens"`
			TotalTokens *int64 `json:"totalTokens"`
		} `json:"last"`
		ContextWindow *int64 `json:"modelContextWindow"`
	} `json:"tokenUsage"`
}

func (c *Client) applyNative(message wireMessage) {
	var event nativeParams
	if json.Unmarshal(message.Params, &event) != nil {
		return
	}
	c.mu.Lock()
	s := &c.state
	if event.ThreadID == "" || event.ThreadID != s.threadID {
		c.mu.Unlock()
		return
	}
	delta := adapter.Callback{Adapter: "codex", Event: message.Method, SessionID: s.threadID}
	prior := s.reportedStatus
	switch message.Method {
	case "turn/started":
		if event.Turn.ID != "" && event.Turn.ID != s.turnID {
			s.startTurn(event.Turn.ID)
		}
	case "turn/completed":
		if event.Turn.ID != "" && event.Turn.ID == s.turnID {
			s.turnCompleted = true
			s.turnSucceeded = event.Turn.Status == "completed"
		}
	case "thread/status/changed":
		s.updateThreadStatus(event.Status)
	case "hook/started", "hook/completed":
		if strings.EqualFold(event.Run.EventName, "stop") && event.TurnID != "" && event.TurnID == s.turnID {
			// A witnessed Stop still in progress blocks reminders. A Stop
			// notification is optional on an otherwise completed native turn.
			s.stopPending = message.Method == "hook/started" || event.Run.Status == "blocked"
			if event.Run.Status == "blocked" {
				s.nativeIdle = false
			}
		}
	case "thread/tokenUsage/updated":
		usage := event.TokenUsage
		s.usage = &Usage{InputTokens: usage.Last.InputTokens, TotalTokens: usage.Last.TotalTokens, ContextWindow: usage.ContextWindow}
		delta.Context = &adapter.ContextSample{InputTokens: copyInt64(s.usage.InputTokens), TotalTokens: copyInt64(s.usage.TotalTokens), ContextWindow: copyInt64(s.usage.ContextWindow)}
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/tool/requestUserInput":
		if len(message.ID) > 0 && string(message.ID) != "null" && event.TurnID != "" && event.TurnID == s.turnID && !s.turnCompleted {
			id := string(message.ID)
			kind := promptKind(message.Method)
			if s.prompts == nil {
				s.prompts = map[string]Prompt{}
			}
			if _, present := s.prompts[id]; !present {
				prompt := Prompt{ConnectionID: c.connectionID, ThreadID: s.threadID, TurnID: s.turnID,
					RequestID: id, Kind: kind, Display: append(json.RawMessage(nil), message.Params...)}
				s.prompts[id] = prompt
				delta.PromptReplyEnabled = c.allowResponses
				delta.Prompt = &adapter.Prompt{NativeScope: prompt.ConnectionID, NativeID: prompt.RequestID,
					Kind: kind, Display: append(json.RawMessage(nil), prompt.Display...)}
			}
		}
	case "serverRequest/resolved":
		if prompt, ok := s.prompts[string(event.RequestID)]; ok {
			delta.PromptResolved = &adapter.PromptResolution{NativeScope: prompt.ConnectionID, NativeID: prompt.RequestID, Evidence: "codex serverRequest/resolved"}
			delete(s.prompts, prompt.RequestID)
			delete(s.responding, prompt.RequestID)
		}
	}
	status := s.status()
	if prior != status {
		s.reportedStatus = status
		delta.Status = status
		if status == "idle" {
			delta.Event = "NativeIdle"
		}
	}
	if delta.Status == "" && delta.Context == nil && delta.Prompt == nil && delta.PromptResolved == nil {
		c.mu.Unlock()
		return
	}
	s.sequence++
	delta.EventID = fmt.Sprintf("codex:%s:%d", c.connectionID, s.sequence)
	resolved := delta.PromptResolved
	delta.PromptResolved = nil
	c.mu.Unlock()
	c.signal()
	if resolved != nil {
		c.observe(adapter.Callback{Adapter: "codex", Event: "serverRequest/resolved", EventID: delta.EventID + ":resolution",
			SessionID: delta.SessionID, PromptResolved: resolved})
	}
	if delta.Status != "" || delta.Context != nil || delta.Prompt != nil {
		c.observe(delta)
	}
}

func promptKind(method string) string {
	switch method {
	case "item/commandExecution/requestApproval":
		return "command"
	case "item/fileChange/requestApproval":
		return "file"
	default:
		return "input"
	}
}

// ResolvePrompt sends a native response only for a request observed on this connection.
// Cross-end operation stays opt-in until verified against a native TUI.
func (c *Client) ResolvePrompt(ctx context.Context, ref Prompt, decision string, answers map[string][]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.allowResponses {
		return errors.New("codex: native responses are disabled")
	}
	c.mu.Lock()
	current, ok := c.state.prompts[ref.RequestID]
	if !ok || current.ConnectionID != ref.ConnectionID || current.ThreadID != ref.ThreadID || current.TurnID != ref.TurnID ||
		c.state.responding[ref.RequestID] {
		c.mu.Unlock()
		return errors.New("codex: request is not pending on this connection and turn")
	}
	var result json.RawMessage
	if current.Kind == "input" {
		if decision != "" || len(answers) == 0 {
			c.mu.Unlock()
			return errors.New("codex: input request requires answers")
		}
		wrapped := make(map[string]map[string][]string, len(answers))
		for id, values := range answers {
			wrapped[id] = map[string][]string{"answers": values}
		}
		result, _ = json.Marshal(map[string]any{"answers": wrapped})
	} else {
		if len(answers) != 0 || decision != "accept" && decision != "decline" && decision != "cancel" {
			c.mu.Unlock()
			return errors.New("codex: unsupported approval decision")
		}
		result, _ = json.Marshal(map[string]string{"decision": decision})
	}
	if c.state.responding == nil {
		c.state.responding = map[string]bool{}
	}
	c.state.responding[ref.RequestID] = true
	c.mu.Unlock()
	return c.write(wireMessage{ID: json.RawMessage(current.RequestID), Result: result})
}

func (c *Client) observe(event adapter.Callback) {
	if c.sink == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := c.sink(ctx, event); err != nil {
		c.mu.Lock()
		c.state.observationError = err.Error()
		if event.PromptResolved != nil {
			if c.state.failedResolutions == nil {
				c.state.failedResolutions = map[string]adapter.Callback{}
			}
			c.state.failedResolutions[event.PromptResolved.NativeID] = event
		}
		c.mu.Unlock()
		c.signal()
	}
}

// ReconcilePrompt resends only an observed native resolution whose Hub receipt failed.
func (c *Client) ReconcilePrompt(ctx context.Context, scope, id string) (bool, error) {
	c.mu.Lock()
	resolution, ok := c.state.failedResolutions[id]
	c.mu.Unlock()
	if !ok || resolution.PromptResolved.NativeScope != scope {
		return false, nil
	}
	_, err := c.sink(ctx, resolution)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	delete(c.state.failedResolutions, id)
	c.mu.Unlock()
	return true, nil
}

// RepublishStatus restores the hub's observation after it reconnects. Hold the
// native state lock until this snapshot is sent so a newer event cannot be
// published first and then be overwritten by this status.
func (c *Client) RepublishStatus(ctx context.Context) error {
	if c.sink == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	status := c.state.status()
	if status == "unknown" {
		return nil
	}
	event := "NativeSnapshot"
	if status == "idle" {
		event = "NativeIdle"
	}
	_, err := c.sink(ctx, adapter.Callback{Adapter: "codex", Event: event,
		SessionID: c.state.threadID, Status: status})
	return err
}
