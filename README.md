English | [简体中文](README.zh-CN.md)

# AGT · Agent Teams

AGT runs Codex, Claude Code and AGY together in a local tmux workspace.
Each role has a stable identity, inbox and task history. Open a pane to work
directly in the native CLI, or follow the whole team from `agt top`.

## Quick start

Use a Linux machine with tmux and at least one supported CLI installed and
signed in. AGT uses your existing tmux configuration and CLI accounts.

**Build from source** with Go 1.24 or newer, from the repository root:

```sh
go build -o bin/ ./cmd/agt ./cmd/agt-hub ./cmd/agt-mcp
export PATH="$PWD/bin:$PATH"
```

**Or download a release:** open this repository's **Releases** page. If a
binary bundle is available for your platform, unpack it and put the three
executables together in a directory on your PATH. Otherwise build from source.

From the project directory you want the team to work in:

```sh
agt init
# Edit the printed workspace.json before starting.
agt up
agt doctor
agt top
```

`agt init` creates one role per CLI and will not overwrite an existing file.
Remove roles for CLIs you don't use. To let a role manage the team and assign
tasks through MCP, set `"commander": true` on that role.

Attach with `tmux attach -t agt` (default session). In the dashboard, press
**Tab** for tasks, **j/k** to select, **Enter** to open a role and **d** for
details. The rounded cards adapt to terminal width and show status, context
usage, elapsed task time and recent activity. Use `NO_COLOR=1` to disable
color or `agt top --once` for a plain-text snapshot. Run `agt down` to stop
the workspace.

## Running a team

- **Choose a model per role.** Set `model` to a model ID supported by the
  role's CLI. Recycle the role to apply a change. Clear the field to use
  the CLI default.
- **Keep your place.** With the default Codex role, run
  `agt recycle --role codex --resume` to continue the same native session in
  the same pane. This requires a session ID, an unchanged CLI and a managed,
  stoppable instance. Resume stops the old instance first. Dead panes also
  restart in place. A regular recycle starts a candidate separately, waits
  for readiness, then swaps it into the original window slot. A failed
  startup leaves the old instance running.
- **Scale down between tasks.** Set `"mode": "on_demand"` for a named role;
  use `agt spawn --role NAME` and `agt retire --role NAME`. For a one-off
  task, a commander can pass `ephemeral_cli` and optionally `ephemeral_model`
  to `task_create`. AGT creates an anonymous worker and retires it after
  the task finishes.
- **Challenge an assumption before assigning work.** For a disputed or
  costly decision, use `discussion_create` with `max_rounds: 1`. Ask for a
  counterexample and turn the conclusion into a concrete acceptance check.
- **Use one independent reviewer.** Set the worker's `review_role` to a
  role using another CLI, for example an AGY reviewer for a Codex worker.
  The reviewer can close or return the delivery. For a read-only task
  assigned to a named owner, set top-level `"review_role": "none"` on
  `task_create` or `task_amend` to skip review for that contract version
  only. Delivery does not auto-close the task. A new version inherits the
  role default unless overridden again.

## Architecture

```text
agt (CLI, dashboard) ──┐
                       ├── Unix socket ── agt-hub ── SQLite (WAL)
native CLI ── agt-mcp ─┘
```

`agt` manages tmux panes and instance lifecycles. `agt-hub` owns the tool
catalog, task transitions, messages and event log. `agt-mcp` is a thin
stdio proxy that refreshes the available tools as permissions change.
Native hooks and Codex app-server events supply runtime evidence. Missing
evidence is shown as unknown, not idle.

## License

[MIT](LICENSE)
