# 多 agent 常驻团队协作工具 v2 · 架构与详细设计

状态：实施设计。依据 [需求](00-requirements.md)、[参考资料提炼](01-reference-digest.md) 和 [原生界面验证](spike/native-ui-pull.md)。本文中的「待验」是实施验收项，适配器能力在形成证据后方可标为支持。

## 1. 总体定位与不兼容清单

agt 为单用户维护常驻工作区和稳定角色，在 tmux 与飞书上操作同一团队。角色可从 Codex、Claude Code 或 AGY 选择运行实例。工作区事件、任务、收件箱及待用户处理事项随角色保留。指挥角色由模板默认提供，工作区可以不设置。CLI 内部 subagent、账号管理和项目开发规范由各方自行维护。

v2 使用新入口 `agt`、`agt-hub`、`agt-mcp`。旧 agent-chat 的数据和命令不迁移、不模拟；物理数字窗号不再用作身份；没有 `capture-pane` 猜状态、周期性脚本巡检或模型轮询；飞书使用新话题群与独立 Bot 配置，不接管 cc-connect 的旧路由、单聊或历史映射。旧服务可在切换前并行供原工作使用，v2 独立运行和验收。

**用户决定（2026-12-07）。** 全面切用 AGT 后，以简洁默认配置开箱即用。旧窗口、旧全局配置和旧系统兼容性退出设计范围，仅为迁就旧窗口设置的隔离绕路随切换结束。保留新工具自身的权限、凭据和运行边界。

## 2. 技术选型与仓库目录

Go 单仓，三个入口共享核心契约。使用纯 Go SQLite 驱动（如 `modernc.org/sqlite`，免 CGO 依赖，支持单二进制编译）操作本机 SQLite，开启 WAL 模式、外键及忙等待；同一事务提交业务状态与审计事件。生产数据库只有 hub 写入。网络、tmux 和模型工具执行在事务外，避免长时间占写锁。数据库及运行目录仅本用户可访问。SQLite 在线备份保留 WAL 一致性，恢复时先确认只有一个 hub。

```text
cmd/
  agt/       操作入口、启动与自检
  agt-hub/   持久化控制面和事件调度
  agt-mcp/   每实例的本地 stdio 工具代理
internal/
  store/     SQLite 迁移、事务和查询
  hub/       业务状态机、投递、实例监管和事件
  adapter/   codex/、claude/、agy/ 的原生协议与 hooks
  mcp/       工具定义、实例能力与调用校验
  tmux/      布局与 pane 生命周期
  feishu/    话题绑定、卡片和回调
  doctor/    检查、诊断和明确的恢复入口
```

## 3. 分层架构与数据流

SQLite 保存权威状态；agt-hub 提供 Unix socket 上的 HTTP API，回环 HTTP 用于明确配置的本机接入。CLI、tmux 和飞书使用同一组写命令及状态查询。MCP 过程将请求转给 hub，自身不存状态。常驻调度器不调用模型。注册事件、提交状态后唤醒内部调度；超时使用最近一个持久化截止点设置进程内定时器，启动或断线重连时补查未完成事件。

```text
用户/仓库事件 → agt 或飞书回调 → hub 写事务 → SQLite 状态 + events
                                  ↓
                         适配器发一次激活提示
                                  ↓
         同角色 CLI → stdio MCP 自取/交单 → hub 写事务
                                  ↓
                  增量事件 → tmux 总览 与 飞书卡片
```

API 最小面包括建工作区/角色、消息发送与增量查询、任务领取与交单、实例状态/生命周期、待确认事项答复、事件游标。`POST` 业务请求带幂等键，重复键且载荷相同返回原结果，载荷不同报冲突。状态字段不接受客户端任意覆盖；过时代次或非法迁移返回 `409`。事件订阅携带最近已应用的 seq，断开后按 seq 续读；缺游标时读快照加其 seq。

## 4. SQLite 核心表与事务契约

时间统一存 UTC，显示端按用户时区呈现。外部 ID 作为相关键，不能替代本地稳定 ID。角色、业务任务与消息绑定工作区和角色，外键保证作用域。

| 表 | 关键字段、索引与约束 |
| --- | --- |
| `workspaces` | `id, key UNIQUE, root_path, config_json, created_at`。默认工作区也走相同生命周期。 |
| `roles` | `id, workspace_id, name, cli, duties, subscriptions_json, policy_json, current_generation`；唯一 `(workspace_id,name)`。策略保存规范文件清单及注入方式、复查角色、上下文阈值和 worktree 选项。 |
| `instances` | `id, role_id, generation, tmux_pane, cli_session_id, adapter, status, capabilities_json, context_value, context_sample_at, last_event_seq, started_at, ended_at`；唯一 `(role_id,generation)`。状态含 starting、idle、busy、waiting、draining、offline、unknown。记录进程和 socket 所属信息用于接附验证。 |
| `messages` | `id, workspace_id, sender_role_id, recipient_role_id, task_id, payload_json, state, idempotency_key, notified_generation, notified_at, pulled_at, acted_at, last_error, retry_at`；唯一 `(workspace_id,idempotency_key)`，按 `(recipient_role_id,state,id)` 查询待取。业务状态仅 queued / notified / pulled / acted。 |
| `tasks` | `id, workspace_id, owner_role_id, state, blocked_by, contract_version, handoff_json, claim_generation, claimed_at, deadline_at, delivery_ref, updated_at`。状态 open / claimed / delivered / blocked / cancelled / closed。多依赖用 `task_dependencies(task_id, prerequisite_id)`，`blocked_by` 标记当前阻塞主因或主依赖。 |
| `pending_prompts` | `id, instance_id, generation, native_scope, native_id, kind, state, display_json, answer_json, answer_origin, requested_at, resolved_at, expires_at`；唯一 `(instance_id,native_scope,native_id)`。原生 scope 含连接代次或原生 turn，避免重用编号误关联；保存两端展示/回执引用。 |
| `events` | `seq INTEGER PRIMARY KEY, workspace_id, role_id, instance_id, generation, type, entity_id, source, dedupe_key, happened_at, recorded_at, data_json`。对有键的事件做唯一去重，索引 `(workspace_id, seq)`。面向用户的事件只保留必要字段。 |

辅助表存飞书群/话题及卡片游标、订阅消费游标；无需把这些状态放回 CLI。实现时将迁移与状态机测试一起提交。

**投递。** 消息和 `message.queued` 同事务落盘。有效激活回执只充当 notified，失败留在当前状态并记录原因与下次尝试时间。提醒可能在传输和崩溃边界重复，按消息键、实例代次、激活 attempt 去重；后台恢复先补查幂等记录。MCP 明确 ACK 后才标 pulled，显式交单或处理回执才标 acted。消息状态单调，换代仍可查询未 acted 的既有消息；新实例可以接续确认，旧实例没有权写成功。对外部副作用，业务工具自身还须支持幂等或对账，无法确认时等待人工核对，避免把传输重试当作执行授权。

**任务。** open→claimed 用条件 UPDATE 及权威代次校验，竞争只允许一个赢家。claimed 可进 blocked 或 delivered，记录阻塞证据或交付产物，复核通过/无需复核后显式 closed。被退回重新打开时递增 contract_version，原交单只留审计。未领取可收回或与他单合并，领取后的取消先发指令并记录待确认，取得目标工作停止证据才写 cancelled；无法证实停止列入待您处理。依赖满足后定向通知负责人与指挥角色，保留人工/角色领取入口。逾期、阻塞通知在任务状态和截止点上去重。

**待确认。** 原生事件建 open；tmux/飞书答复竞争同一记录，事务抢占后为 responding。适配器用原生关联号回应，收到同实例、原生作用域和请求 ID 匹配的确认后写为 resolved。断开时保留 open/responding 并验证旧 request 是否还有效；无法核对则标 stale 并显示人工入口。重复卡片点击读回现态，不二次执行。原生界面直接答复后也须对账；未观察到结果时保持待核对，不能伪造通过。

## 5. 三家 CLI 的接入、空闲、唤醒和回传

以 [native-ui-pull](spike/native-ui-pull.md) 为实测主证据，Codex 采用 #22573 的成功补测。早期 401 样本解释登录失败，现役 [cc-connect 证据](spike/codex-appserver-evidence.md) 不能替代隔离探针。工具底座取舍见 [五项底座验证](spike/base-evaluation.md)，[接口盘点](spike/cli-interfaces.md) 中实验路径仅作补充。

### 5.1 共用 MCP

各实例以本地 stdio 启动 agt-mcp，注入工作区、角色、实例代次及启动签发的会话绑定。工具面至少含 `inbox_list(cursor,limit)`、`inbox_ack(ids)`、`task_claim(id,contract_version)`、`task_deliver(id,contract_version,evidence)`、`task_close(id,contract_version)` 和任务阻塞/处理回执。三家受管配置默认放行 `agt-mcp` 自身协作工具白名单（`inbox_list`、`inbox_ack`、`task_*`），避免自家协作工具触发原生确认卡死；不放开 Bash、写文件等常规确认。取件列表只读，ACK 表示实际取件，任务领取和交单各自单独记结果。工具默认给增量和有界返回，不把整张看板塞给模型。

### 5.2 Claude Code

注册 `SessionStart`、`Stop`、`PermissionRequest`、`Notification`、`SessionEnd`，受管配置默认放行 `agt-mcp` 协作工具白名单（`inbox_list`/`inbox_ack`/`task_*`），不放开 Bash/写文件等常规确认。SessionStart 绑定、校验实际加载规范；Stop 有待取件时用 block 续接固定 MCP 取件指令。用续接状态与 Stop.active 等实测标志区分中间 Stop 和最后 Stop，按实例/待办批次最多安排一次续接。statusLine 的结构化百分比用于上下文阈值，缺值显示未知。已经空闲后到达的新消息用固定短提醒；敲入提醒前先检查对应 tmux pane 当前输入行无未提交草稿，有草稿则暂缓敲键并在总览标「待取件」，防止撞坏用户输入。

F6 将原生确认或提问事件交 hub；计划由可阻塞等待的 hook 等飞书/本地答复，再按实际支持的原生响应规则返回。Bash/AskUserQuestion 及原生等待 UI 已见，跨端阻塞回传、过期和重连接续待验。若事件无法完整获得问题或 hook 返回不能表达答案，保留用户在原生 pane 处理。

### 5.3 AGY

直接启动原生 AGY，由角色配置选择 `--sandbox` 和原生执行模式。在用户原生注册表合并单份 AGT hooks 与 MCP 条目，代次和工作区从环境传入。普通 AGY 的 AGT hook 静默退出，AGT MCP 不提供工具。受管会话用 `SessionStart.injectSteps` 注入本代项目规范，用户的 `~/.gemini/GEMINI.md` 可继续独立使用。AGT 只放行自身 MCP 白名单，普通命令由 AGY 原生权限策略处理。同一 `event_id` 幂等消费。原生未提供事件 ID 或可确认的跨轮关联时，审计标记缺少去重证据，仍处理回调，并按实例和待办批次限制 Stop 续接。不重复注册来弥补事件缺口。SessionStart、调用/工具前后事件更新观测，使用 Stop.fullyIdle 确认最终空闲。候选首次就绪可由 SessionStart 确认，也可由归属和进程均匹配的存活窗格提供原生主界面空输入框证据。Stop 续接可以直接取件 ACK，已经空闲的新消息走固定短提醒；敲入提醒前先检查对应 tmux pane 当前输入行无未提交草稿，有草稿则暂缓敲键并在总览标「待取件」，防止撞坏用户输入。权限提示时窗口状态为 waiting/unknown，不猜测为 idle。

F6 已看到 MCP/命令确认 UI，PreToolUse 在其前触发，专用等待/提交事件和 SessionEnd 未验证。先实测单份 hook 能否保持原生等待并消费飞书/本地回执。在能力可用前，符合原生权限模型的处理入口是终端；飞书只展示已核实的原生待确认信息和人工入口，不显示可执行的假按钮。原生 `/context` 可人工查看，已测 hooks 无结构化上下文百分比。

### 5.4 Codex

agt 按「每实例独立托管一个 app-server 进程」管理 app-server 与原生 TUI，支持自定义启动命令和环境变量。账号包装器沿用其默认账号根与账号选择，角色也可显式指定账户。受管启动器将 hooks 写入该次运行的私有目录，MCP 配置通过命令行覆盖传入。包装器生成的 TOML 保持原样。原生 TUI 只负责通过 `codex resume --remote <app-server 地址> <thread ID>` 接附同一个地址、同一个线程，TUI 关闭或重建不丢失后台会话。新线程的 rollout 尚未落盘时，使用原生 `thread/inject_items` 写入最小会话标记，再接附原线程。该初始化不触发模型轮次。程序用 `turn/start` 同线程发送固定提醒，模型回复和用户消息在原生界面同步。实测 #22573 正常完成，同线程收取 `thread/tokenUsage/updated`。首次连接时，同线程的启动或恢复响应明确为原生 idle 且无活动轮或待确认项，即可发送首条提醒。进入活动轮后，同一轮成功完成且同线程报告原生 idle 即可恢复空闲。原生待答项及已观察到的进行中或阻塞 Stop 继续暂停派发。notify 仅用于唤醒调度或刷新。并发窗口拒绝提交时保留收件箱与激活原因。用量样本由协议结构化事件保存；实测没有证明和 UI 百分比的精确换算，未验证换算前直接展示原始样本或明确标示估计。

F6 通过 app-server 接原生 server request，记录连接/线程/轮次/请求标识，以对应 RPC 响应回传。区分命令确认、文件确认和用户输入。断线恢复同线程、跨端审批/回答整链、独立的等待用户输入信号均需实测后开放对应操作。若 hub 无当前可证的 request 归属，让用户在终端完成，并同步已核实的结果。

### 5.5 F11 能力矩阵

能力按 CLI 版本、运行模式和实例代次落入 `capabilities_json`，每项含状态、证据来源、最后验证时间及降级入口。总览标记缺项，未知不能伪装成空闲。

| 能力 | Claude Code | AGY | Codex |
| --- | --- | --- | --- |
| 生命周期观测 | 所列 hooks 已测 | 部分 hooks 与 fullyIdle 已测，SessionEnd 待验 | hooks 和原生状态已测，独立提问信号待验 |
| MCP 取件/ACK，Stop 续接 | 已测 | 已测，确认策略需明确 | 已测 |
| 已空闲后固定短提醒 | 已测，编辑竞态待验 | 已测，编辑竞态待验 | TUI 短提醒已测；同线程程序投递及正常完成已另行实测 |
| 原生界面程序投递 | 固定提醒路径 | 固定提醒路径，探测的 SendMessage 返回 404 | 同线程 app-server 探针通过 |
| 上下文可观测 | statusLine 结构化百分比 | 原生面板可看，结构化百分比缺项 | 原生用量事件及 UI 可见，比例换算待验 |
| 跨端确认、提问和恢复 | 设计走 hook，往返待验，终端可处理 | 专用回调待验，终端可处理 | 设计走 RPC，往返与断线恢复待验 |

## 6. 关键闭环、换代和恢复

- **稳定角色。** hub 给每次运行实例递增 generation。换代先进入 draining，等到真实任务边界或用户确认停稳，保存交接，再启动新实例。新实例报告会话 ID、已加载规范与交接摘要后，事务切换角色当前代次并记审计。切换后按代次拒绝旧入站状态写入与交单，迟到结果隔离可查。开机继续旧实例前先验证进程、pane、会话三者归属。
- **上下文换窗。** 阈值配置按 CLI 能力读取最新有效样本，超阈值安排在自证空闲时回收。未知百分比可人工请求换窗。交接包保存在 SQLite，包括任务/契约版本、角色持有的未处理消息游标、用户纠正、已否决方案、关键证据索引和待办。飞书待答期间向用户显示原因，由人处理或显式处置后再换代。新实例确认交接前保持角色收件队列可查询，启动失败提示重试，不推测任务已继承。
- **F7 规范。** 规范由工作区配置引用，启动/换窗/换 CLI 生成受管入口并记录实际载入路径和 SHA；派活自动关联同一版约束，默认不搬运无关全文。可选复查角色收到交付与证据索引，通过后推进 closed。规范或契约变化写版本，便于回看。
- **F8 订阅。** 事件按配置路由角色、去重并写收件箱。文档角色在本地仓库整理决定、上线、复盘；飞书文档从本地单向同步，记版本/状态和失败，回复不会覆盖本地源。没有事件时后台只维护计时与连接。
- **F12 worktree。** 默认使用共享代码；配置启用时给角色在已登记仓库建独立工作树和分支，续会话复用。合并人与冲突处理仍按项目流程。本期不建文件锁或自动合并。
- **恢复和自检。** `agt up` 幂等启动或连接唯一 hub，恢复工作区和未完成队列，先确认现有 pane/app-server 能否接附，再重建有证据已不存在的实例。后台可由用户服务拉起。启动重查过期任务、悬挂激活和待答项，按 ACK/审计和原生状态对账，不自动重放有不确定副作用的任务。`agt doctor` 报告 WAL/迁移、socket、tmux 所属、CLI 版本、hooks 重复、代次绑定、飞书健康和缺项，失败给出具体处置入口。

## 7. 飞书话题群与 tmux 双屏

一个工作区一个话题群。群主线是指挥入口和总览卡，每角色一行显示状态、当前任务、上下文占用/未知、最后更新时间。顶部「待您处理」列待确认、提问、受阻及逾期。每角色固定话题，切换实例不改主题路由。飞书回调以事件/动作 ID 幂等写入，回包对应同一 task/prompt，SQLite 状态更新后刷新两屏。Bot 采用独立配置与凭据，复用现有接入经验；现役 cc-connect 的路由和服务无需切换。

tmux 一角色一窗格加一个总览窗格，可就地输入与人工处理原生等待。总览窗格运行常驻的 `agt top` 进程，按 `seq` 增量订阅刷新各角色状态、上下文占用百分比及「待您处理」区，支持快捷键跳切角色窗格或查看详情。hub 用适配器事件与已登记 pane 生命周期更新状态。在飞书只推任务、等待、结果、角色可用性等有意义变化，抑制用量微动和重复卡片；断线后读取最新快照及未决事项。已发送、已取、已执行的文案与 SQLite 状态一致。

### 二期飞书入口

为工作区配置一个已有话题群，并将独立 Bot 加入群。Bot 在飞书开放平台使用长连接接收 `im.message.receive_v1` 和 `card.action.trigger`，需要发群消息、回复话题和更新自身卡片的权限。AGT 为每个角色建立固定话题，在群主线发送总览卡，并将标识保存在 Hub SQLite。角色话题中的普通文本进入该角色收件箱。主线使用 `@角色名 正文` 指定收件角色。群话题的原生 `root_id` 和 `thread_id` 规则见[飞书话题介绍](https://open.larksuite.com/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/thread-introduction)。

独立配置文件示例：

```json
{
  "workspace_id": 1,
  "chat_id": "oc_example",
  "app_id": "cli_example",
  "app_secret_file": "feishu.secret",
  "operators": ["ou_example"]
}
```

在启动 Hub 的进程环境中设置 `AGT_FEISHU_CONFIG` 为配置文件路径。直接启动 `agt-hub` 时也可用 `--feishu-config` 指定。独立 Bot 的凭据存入单独的私有文件，由 Hub 读取。相对路径以配置文件所在目录为基准。已运行的 Hub 会继续使用自身启动时的配置。

`operators` 填写允许通过飞书答复的用户 open_id。卡片只在当前实例的 F11 标记原生回传已验证且运行实例启用了该通道时显示按钮。注册答复后显示等待原生确认，飞书与本地提交共用同一条待答记录。

### 一期本地入口

首次运行将 `agt`、`agt-hub`、`agt-mcp` 放在同一目录。工作区 JSON 至少包含 `key`、绝对路径 `root_path` 和 `roles`，角色记录包含 `name` 与 `cli`（`claude`、`codex` 或 `agy`）。角色可指定 `program`、`args`、`env` 和 `duties`。运行状态和受管实例配置写入 `$XDG_STATE_HOME/agt`，缺省为 `~/.local/state/agt`。显式指定数据库时，状态根跟随数据库目录。AGT 使用默认 tmux 服务并沿用用户配置，用 `tmux a -t agt` 进入。关闭工作台时只移除 AGT 标记的窗格，用户自己开的窗口和窗格继续保留。

```sh
agt --config /path/to/workspace.json up
agt doctor
agt top --once
agt send --to 1 --subject 检查 --body "请查看已分配的任务" --key demo-check
agt task create --role 1 --title 检查 --goal 确认状态 --acceptance "附检查证据"
agt task list
agt prompt list
agt recycle --role 1
agt down
```

修改已注册角色的 CLI、程序、参数或环境后，用 `agt --config /path/to/workspace.json recycle --role ID` 应用。新实例以原生会话就绪为切换点。候选启动失败时可继续使用旧窗格，原任务和角色身份仍属于同一角色。Hub 单独重启后，已接附 Claude 或 AGY 可通过后续原生事件刷新状态。如果总览仍显示未知，在角色窗口人工确认已停稳后，可用 `agt recycle --role ID --confirm-stopped` 换代。未答的原生提示仍需在角色窗口核对。

在同一 tmux server 内，`agt adopt --pane %ID --role ID或角色名` 可以接入已有的三家原生会话。AGT 只登记当前代并链接窗格所在窗口，原生进程继续运行。已安装通用 hook 和 MCP 的会话按窗格识别角色，MCP 在绑定变化时刷新工具列表。旧会话可以在同一窗格中运行 `agt inbox` 和任务命令；AGT 只在核实空输入框后发固定提醒。

全局参数 `--db`、`--socket` 和 `--workspace` 放在子命令前。隔离测试可显式提供 `--tmux-socket`。首次按配置注册后，可用 `--workspace ID` 指向已有工作区。交单使用 `task deliver --id ID --version VERSION --role ROLE --generation GEN --evidence 文本`，关闭使用 `task close --id ID --version VERSION`。取消未领取的任务直接生效，已领取任务先登记取消请求，核实停止后用 `task cancel --id ID --version VERSION --evidence 文本` 结清。可回传的待答项使用 `prompt reply --id ID --role ROLE --generation GEN --answer '{"decision":"accept"}'`，总览会标记需在原生窗格处理的条目。

## 8. 两期实施与验收计划

| 阶段 | 实施交付 | 验收 |
| --- | --- | --- |
| 一期，全三家本地闭环 | Go 核心、SQLite 迁移/WAL、Unix socket、stdio MCP、受管 hooks、tmux 总览、三家适配、结构化交单和本地待确认入口。 | 三家真实 CLI 分别验证忙态队列、空闲取件与 ACK、交付终态及事件可追溯。两个并发领取只成功一个；换窗/换 CLI 后任务和未读继承，旧代次交单返回冲突；进程在写入前/后及提交后无回包时退出，`agt up` 运行后状态可对账。另测用户草稿、同线程 Codex 双向显示、Stop 与 notify 先后顺序、AGY 双 hook 去重。 |
| 二期，飞书及工程增强 | 话题群、总览、确认回传、规范注入与可选复查、可选 worktree、文档角色单向飞书同步。 | 每角色固定话题，tmux/飞书同时查看同一任务与未决提示。重复回调和两端竞争只接受一个答复，断线重连能够区分已回答、仍待答及已失效；只开放实际验证可回传的 CLI 能力。工作区切换与回收后核对规范版本，复查过后才结清。验证 worktree 恢复、文档重试、只推有意义变化及现役 cc-connect 无干扰。 |

一期合同测试使用真实 SQLite 与伪适配器覆盖并发、幂等和崩溃点，再用隔离的三个真实 CLI 做正常入口验收。二期增加飞书测试群与失效回调。验收以可追溯的事件与状态证据为准，单凭模型回应或 UI 看起来空闲不算通过。机器重启验收在隔离环境执行。
