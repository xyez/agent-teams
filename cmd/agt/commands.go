package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/adapter/agy"
	"agent-teams/internal/adapter/claude"
	"agent-teams/internal/hub"
)

func runHook(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	var vendor, event string
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		vendor, args = args[0], args[1:]
	}
	f := flag.NewFlagSet("agt hook", flag.ContinueOnError)
	f.StringVar(&vendor, "adapter", vendor, "vendor")
	f.StringVar(&event, "event", "", "native hook event")
	if err := parse(f, args); err != nil {
		return err
	}
	hooks := nativeHooks(vendor)
	if hooks == nil {
		return fmt.Errorf("unknown hook vendor %q", vendor)
	}
	binding, bound, err := adapter.ResolveBinding(ctx)
	if err != nil || !bound {
		if err == nil && vendor == "claude" && !adapter.HasPaneEnv() {
			_, err = adapter.BindingFromEnv()
		}
		return err
	}
	data, err := io.ReadAll(io.LimitReader(in, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 1<<20 {
		return fmt.Errorf("hook payload exceeds 1 MiB")
	}
	if event == "" {
		var envelope struct {
			Hook    string `json:"hook_event_name"`
			AGYHook string `json:"hookEventName"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return err
		}
		event = envelope.Hook
		if vendor == "agy" {
			event = envelope.AGYHook
		}
		if event == "" {
			return fmt.Errorf("--event required for %s payload without an event name", vendor)
		}
	}
	callback, err := hooks.Parse(event, data)
	if err != nil {
		return err
	}
	if err := stageNativeHook(ctx, binding, callback); err != nil {
		return err
	}
	c := adapter.NewClient(binding)
	defer c.Close()
	result, err := c.Apply(ctx, callback)
	if err != nil {
		return err
	}
	if vendor == "claude" && event == claude.NativeEventStatus {
		_, err = fmt.Fprintln(out, claude.StatusText(callback))
		return err
	}
	if vendor == "agy" && event == "PreToolUse" {
		reply, err := agy.PreToolReply(data)
		if err != nil {
			return err
		}
		if reply != nil {
			return json.NewEncoder(out).Encode(reply)
		}
		return nil
	}
	if vendor == "agy" && event == "SessionStart" {
		if path := os.Getenv("AGT_SESSION_POLICY"); path != "" {
			return writeAGYSessionPolicy(out, binding, path)
		}
	}
	return json.NewEncoder(out).Encode(hooks.Reply(result))
}

func writeAGYSessionPolicy(out io.Writer, binding adapter.Binding, path string) error {
	suffix := filepath.Join("instances", strconv.FormatInt(binding.WorkspaceID, 10), strconv.FormatInt(binding.RoleID, 10),
		strconv.FormatInt(binding.Generation, 10), "GEMINI.md")
	stage := os.Getenv(stageEnv)
	if !filepath.IsAbs(path) || !strings.HasSuffix(filepath.Clean(path), string(filepath.Separator)+suffix) ||
		stage != "" && filepath.Dir(path) != filepath.Dir(stage) {
		return errors.New("AGY session policy path does not belong to the managed generation")
	}
	policy, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]any{
		"injectSteps": []any{map[string]any{"systemMessage": map[string]string{"systemMessage": string(policy)}}},
	})
}

type commandActor struct {
	Role       int64 `json:"role_id"`
	Generation int64 `json:"generation"`
}

func (actor *commandActor) flags(f *flag.FlagSet) {
	f.Int64Var(&actor.Role, "role", 0, "acting role ID")
	f.Int64Var(&actor.Generation, "generation", 0, "acting instance generation")
}

func (a *app) commandActorOrNative(f *flag.FlagSet, explicit commandActor) commandActor {
	var actorSet bool
	f.Visit(func(flag *flag.Flag) { actorSet = actorSet || flag.Name == "role" || flag.Name == "generation" })
	if actorSet {
		return explicit
	}
	return a.nativeActor
}

func (a *app) send(ctx context.Context, args []string) error {
	var to, task int64
	var key, subject, body string
	var actor commandActor
	f := flag.NewFlagSet("agt send", flag.ContinueOnError)
	f.Int64Var(&to, "to", 0, "recipient role ID")
	f.Int64Var(&task, "task", 0, "associated task ID")
	f.StringVar(&key, "key", "", "idempotency key (generated when omitted)")
	f.StringVar(&subject, "subject", "", "message subject")
	f.StringVar(&body, "body", "", "message body")
	actor.flags(f)
	if err := parse(f, args); err != nil {
		return err
	}
	actor = a.commandActorOrNative(f, actor)
	if to < 1 || body == "" {
		return fmt.Errorf("--to and --body are required")
	}
	if key == "" {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return err
		}
		key = hex.EncodeToString(random[:])
	}
	payload, err := json.Marshal(map[string]string{"subject": subject, "body": body})
	if err != nil {
		return err
	}
	var result struct {
		ID int64 `json:"id"`
	}
	err = a.client.call(ctx, "POST", a.base()+"/messages", struct {
		commandActor
		hub.MessageSpec
	}{actor, hub.MessageSpec{RecipientRoleID: to, TaskID: task, Payload: payload}}, &result, http.Header{"Idempotency-Key": []string{key}})
	if err != nil {
		return err
	}
	return a.print(map[string]any{"id": result.ID, "key": key})
}

func (a *app) task(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("task requires create, list, amend, claim, block, unblock, reopen, deliver, close, return or cancel")
	}
	verb := args[0]
	f := flag.NewFlagSet("agt task "+verb, flag.ContinueOnError)
	path := a.base() + "/tasks"
	switch verb {
	case "list":
		after := f.Int64("after", 0, "list task IDs after this cursor")
		limit := f.Int("limit", 50, "maximum tasks (1–100)")
		if err := parse(f, args[1:]); err != nil {
			return err
		}
		return a.request(ctx, "GET", fmt.Sprintf("%s?after=%d&limit=%d", path, *after, *limit), nil)
	case "create":
		var spec hub.TaskSpec
		var title, goal, acceptance string
		f.Int64Var(&spec.OwnerRoleID, "role", 0, "owner role ID")
		f.StringVar(&title, "title", "", "title")
		f.StringVar(&goal, "goal", "", "goal")
		f.StringVar(&acceptance, "acceptance", "", "acceptance criteria")
		deadline := f.String("deadline", "", "deadline in RFC3339")
		if err := parse(f, args[1:]); err != nil {
			return err
		}
		if spec.OwnerRoleID < 1 || title == "" || goal == "" || acceptance == "" {
			return fmt.Errorf("--role, --title, --goal and --acceptance are required")
		}
		var err error
		if *deadline != "" {
			value, err := time.Parse(time.RFC3339, *deadline)
			if err != nil {
				return err
			}
			spec.Deadline = &value
		}
		spec.Handoff, err = json.Marshal(map[string]string{"title": title, "goal": goal, "acceptance": acceptance})
		if err != nil {
			return err
		}
		return a.request(ctx, "POST", path, spec)
	case "amend":
		var id, owner int64
		var input struct {
			Version int64 `json:"contract_version"`
			hub.TaskAmendment
		}
		f.Int64Var(&id, "id", 0, "task ID")
		f.Int64Var(&input.Version, "version", 0, "contract version")
		f.Int64Var(&owner, "role", 0, "new owner role ID")
		fields := map[string]*string{}
		for _, name := range []string{"title", "goal", "acceptance"} {
			fields[name] = f.String(name, "", "updated "+name)
		}
		if err := parse(f, args[1:]); err != nil {
			return err
		}
		if id < 1 || input.Version < 1 {
			return fmt.Errorf("--id and --version are required")
		}
		updates := map[string]json.RawMessage{}
		f.Visit(func(value *flag.Flag) {
			if value.Name == "role" {
				input.OwnerRoleID = &owner
			}
			if field, ok := fields[value.Name]; ok {
				updates[value.Name], _ = json.Marshal(*field)
			}
		})
		if input.OwnerRoleID == nil && len(updates) == 0 {
			return fmt.Errorf("provide --role, --title, --goal or --acceptance")
		}
		if input.OwnerRoleID != nil && owner < 1 {
			return fmt.Errorf("--role must be positive")
		}
		if len(updates) > 0 {
			var task hub.Task
			if err := a.client.call(ctx, "GET", fmt.Sprintf("%s/%d", path, id), nil, &task); err != nil {
				return err
			}
			var err error
			input.Handoff, err = mergeTaskHandoff(task.Handoff, updates)
			if err != nil {
				return err
			}
		}
		return a.request(ctx, "POST", fmt.Sprintf("%s/%d/amend", path, id), input)
	case "unblock", "reopen":
		var id int64
		var input struct {
			commandActor
			Version int64           `json:"contract_version"`
			Handoff json.RawMessage `json:"handoff,omitempty"`
		}
		f.Int64Var(&id, "id", 0, "task ID")
		f.Int64Var(&input.Version, "version", 0, "contract version")
		input.flags(f)
		fields := map[string]*string{}
		if verb == "reopen" {
			for _, name := range []string{"title", "goal", "acceptance"} {
				fields[name] = f.String(name, "", "updated "+name)
			}
		}
		if err := parse(f, args[1:]); err != nil {
			return err
		}
		if id < 1 || input.Version < 1 {
			return fmt.Errorf("--id and --version are required")
		}
		if verb == "reopen" {
			var task hub.Task
			if err := a.client.call(ctx, "GET", fmt.Sprintf("%s/%d", path, id), nil, &task); err != nil {
				return err
			}
			input.Handoff = task.Handoff
			updates := map[string]json.RawMessage{}
			f.Visit(func(value *flag.Flag) {
				if field, ok := fields[value.Name]; ok {
					updates[value.Name], _ = json.Marshal(*field)
				}
			})
			var err error
			input.Handoff, err = mergeTaskHandoff(task.Handoff, updates)
			if err != nil {
				return err
			}
		}
		return a.request(ctx, "POST", fmt.Sprintf("%s/%d/%s", path, id, verb), input)
	case "claim", "block", "deliver", "close", "return", "cancel":
		var id int64
		var input struct {
			commandActor
			Version  int64  `json:"contract_version"`
			Message  int64  `json:"message_id"`
			Evidence string `json:"evidence"`
		}
		f.Int64Var(&id, "id", 0, "task ID")
		f.Int64Var(&input.Version, "version", 0, "contract version")
		f.Int64Var(&input.Message, "message", 0, "associated message ID")
		f.StringVar(&input.Evidence, "evidence", "", "delivery or stop evidence")
		input.flags(f)
		if err := parse(f, args[1:]); err != nil {
			return err
		}
		if id < 1 || input.Version < 1 {
			return fmt.Errorf("--id and --version are required")
		}
		if verb != "cancel" {
			input.commandActor = a.commandActorOrNative(f, input.commandActor)
		}
		if verb == "cancel" && input.Evidence == "" {
			var task hub.Task
			if err := a.client.call(ctx, "GET", fmt.Sprintf("%s/%d", path, id), nil, &task); err != nil {
				return err
			}
			if task.ClaimGeneration.Valid {
				verb = "request-cancel"
			}
		}
		return a.request(ctx, "POST", fmt.Sprintf("%s/%d/%s", path, id, verb), input)
	default:
		return fmt.Errorf("unknown task action %q", verb)
	}
}

func mergeTaskHandoff(raw json.RawMessage, updates map[string]json.RawMessage) (json.RawMessage, error) {
	if len(updates) == 0 {
		return raw, nil
	}
	var handoff map[string]json.RawMessage
	if err := json.Unmarshal(raw, &handoff); err != nil || handoff == nil {
		return nil, fmt.Errorf("cannot update fields in a non-object task handoff")
	}
	for name, value := range updates {
		handoff[name] = value
	}
	return json.Marshal(handoff)
}

func (a *app) prompt(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("prompt requires list or reply")
	}
	f := flag.NewFlagSet("agt prompt "+args[0], flag.ContinueOnError)
	var actor commandActor
	actor.flags(f)
	switch args[0] {
	case "list":
		if err := parse(f, args[1:]); err != nil {
			return err
		}
		if actor.Role == 0 && actor.Generation == 0 {
			var dashboard hub.Dashboard
			if err := a.client.call(ctx, "GET", a.base()+"/dashboard", nil, &dashboard); err != nil {
				return err
			}
			return a.print(dashboard.Prompts)
		}
		return a.request(ctx, "GET", fmt.Sprintf("%s/roles/%d/prompts?generation=%d", a.base(), actor.Role, actor.Generation), nil)
	case "reply":
		var id int64
		var answer string
		f.Int64Var(&id, "id", 0, "prompt ID")
		f.StringVar(&answer, "answer", "", "answer JSON")
		if err := parse(f, args[1:]); err != nil {
			return err
		}
		if id < 1 || actor.Role < 1 || actor.Generation < 1 || !json.Valid([]byte(answer)) {
			return fmt.Errorf("--id, --role, --generation and JSON --answer are required")
		}
		var response struct {
			Decision string              `json:"decision"`
			Answers  map[string][]string `json:"answers"`
		}
		decoder := json.NewDecoder(strings.NewReader(answer))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&response); err != nil {
			return err
		}
		switch response.Decision {
		case "accept", "decline", "cancel":
			if len(response.Answers) > 0 {
				return errors.New("provide a decision or answers")
			}
		case "":
			if len(response.Answers) == 0 {
				return errors.New("provide a decision or answers")
			}
		default:
			return errors.New("decision must be accept, decline or cancel")
		}
		return a.request(ctx, "POST", fmt.Sprintf("%s/prompts/%d/answer", a.base(), id), struct {
			commandActor
			Answer json.RawMessage `json:"answer"`
			Origin string          `json:"origin"`
		}{actor, json.RawMessage(answer), "terminal"})
	default:
		return fmt.Errorf("unknown prompt action %q", args[0])
	}
}
