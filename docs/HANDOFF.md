# AGT 自开发工作台交接

- 二期合入基线 `4d98d1db1a73ef9c0dedfdc950f9ba7f0aeb59ac`（迁移 `005`）；AGT v3 基线 `dbf0591`，SQLite 迁移最新编号 `008`。
- 使用五角色工作区配置启动，随后核对 doctor 与总览。

```sh
bin/agt init  # 没有现成配置时，在工作区根目录生成三个默认角色
bin/agt up   # 准备好自开发工作区配置时，改用 bin/agt --config /path/to/workspace.json up
tmux a -t agt
bin/agt doctor
bin/agt top --once
```

## 全面切换后的默认配置

全面切用 AGT 后，以简洁默认配置开箱即用。旧窗口、旧全局配置和旧系统兼容性退出设计范围，仅为迁就旧窗口设置的隔离绕路随切换结束。保留新工具自身的权限、凭据和运行边界。

guard 使用原生 `--model gemini-4-neon-high`，订阅 `task.delivered` 并复查 Git diff。[自开发策略模板](self-dev-policy.md)

## 已实现

- 一期覆盖本地 Hub、SQLite、stdio MCP、三家原生 CLI、tmux 总览、提醒、交单和换代。
- 二期飞书覆盖独立 Bot、固定角色话题、主线总览、消息幂等与按能力开放的原生待答回传。[飞书配置](02-design.md)
- F7 生成受管规范入口、记录 SHA，并支持指定角色复查、退回与结单。
- F12 按角色配置独立 worktree，续会话与换代复用目录和分支。
- F8 订阅事件入箱，本地 Markdown 同步核保留版本与发布状态，飞书文档客户端接口使用模拟验证。[工程配置](phase2-engineering.md)

## 新工作台验证

- 用独立真实飞书 Bot 与话题群核对主线、角色消息、卡片、断线补读和终端/飞书答复竞争。
- 用实际规范和复查角色核对 F7 的启动、换代、规范漂移及退回后重新交付。
- 用隔离 Git 仓核对 F12 的分支归属及续会话/换代复用。
- 用真实事件与测试文档核对 F8 收件、单向发布和失败重试，并核实文档客户端接线。
- 顺手复扫二期防御代码，优先核对重复校验、重试和无谓读写。

二期合并验证通过全量常规与竞态测试，空库和飞书 004 均升级至 005；v3 在其上增加迁移 006–008（见下节）。

本地升级运行 `scripts/upgrade.sh`，自定义工作区可传 `--config PATH` 等 AGT 全局参数。脚本先在目标磁盘构建并校验，随后用现有 AGT 停止工作台、替换二进制并沿用原数据库启动。出现原生确认时，在总览「待您处理」打开对应窗格。

`scripts/upgrade.sh --hub-only` 保留原生角色进程，优雅重启 Hub 后，在原 pane 刷新同 Hub 的受管总览以加载新二进制。角色通过原 socket 重连，原生状态仍按已有证据重新确认；直接运行 `agt restart-hub` 仍只重启 Hub。

## AGT v3 增量（迁移 006–008）

- **指挥角色（commander）。** 角色配置 `"commander": true` 后，Hub 内置 MCP 目录向其开放 `role_list/create/update/delete`、`role_spawn/recycle/retire`、`task_create/amend/cancel`；指挥角色可直接关闭已交单任务，`inbox_list` 附带精简团队名册。目录由 Hub 托管，`agt-mcp` 仅薄代理并热刷新工具列表。
- **工具画像。** 角色 `"tool_profile": "worker"|"orchestrator"`；`orchestrator` 在原生侧声明式禁止直接写文件，适配三家 CLI。角色级 `policy_files` 与 `agt init --template` 工作区模板可叠加项目规范。
- **子任务（007）。** 两级任务树：负责人领取且 `allow_subtasks` 的任务可用 `subtask_create` 拆分，Sub-Lead 权限限于自己的父任务。
- **讨论串（006）。** `discussion_create/post/read/close` 提供结构化讨论，轮次上限 1–5，每角色每轮一帖，关闭时记录结论与产物引用。
- **任务池（008）。** 任务可带 `pool`，角色用 `pools` 声明可领池；`task_list` 支持自行领取。池内待领任务多于在线容量时，按需角色按池自动 spawn（Auto-Scale）；依赖满足时自动通知负责人并拉起待命按需角色。
- **换代。** `agt recycle --resume` 与指挥角色 `role_recycle` 的 resume 复用当前原生会话；要求当前实例有会话 ID 且有效 CLI 一致，不可对 adopted 会话使用。退回或重开任务自动通知负责人。
- **飞书。** 支持多工作区 Bot 与一条命令建话题群，默认自动发现 `feishu.json`。
- **总览。** 增加角色/任务 Tab、任务详情，并显示 `context_refs`、`owned_paths`（均为建议性交接字段，不构成强制写权限）。

## v3 后续增量（`b51cf5b` 之后至 `7fbfcc2`，无新迁移，仍为 `008`）

- **临时角色。** `task_create` 的 `ephemeral_cli` 为单个任务创建临时工作角色，同时存在上限 `MaxEphemeralRoles=4`，任务收尾后自动回收；`ephemeral_model` 可为其指定原生模型，缺 `ephemeral_cli` 或模型非法返回 400。
- **角色 `model`。** 角色 policy 的 `model` 经 `ValidateModel`（空串可用；禁前导 `-`、空白/控制字符、超 128 字符）后透传：Codex 用 `-c model="..."`，Claude/AGY 用 `--model`。commander 的 `role_list` 返回 model，`role_create/role_update` 可设置或用空串清除，并同步工作区配置。
- **复查覆写。** `task_create/task_amend` 顶层 `review_role` 可取 `none`（只交付、不自动关闭）或其他有效角色名，按合同版本记录；未重申则回到角色默认，自审、池单非法。`task_create` 描述提示派单前先做一轮反证。
- **规范顺序。** 角色级 `policy_files` 现排在工作区 `policy_files` 之前：全局记忆 → 模板规范 → 角色 `policy_files` → 工作区 `policy_files` → 可选文件。
- **事件与交接。** `task.closed` 携带负责人、标题及有界 `delivery_ref`；`task_claim` 返回确定性交接、上游交付与讨论上下文。
- **`lead.discussion`。** AGY 指挥角色的真实对话按工作区/会话/用户 step 去重，静默 60 秒后攒批（最近 10 轮、总文本 ≤2400 runes），经同事务路由为 `lead.discussion` 事件，供订阅角色（如 docs）旁听。未到期批次仅在 Hub 进程内，关闭即丢弃。
- **提醒补发。** Stop 切 idle 时若提醒返回 `ReminderAmbiguous`，复用 `recheckDraft` 同批复查一次（5 秒），避免待取件漏唤醒。
- **`agt top`。**
  - 外观：圆角卡片、中英文列宽对齐、状态配色、8 格上下文进度条（60%/80% 阈值）。交互式 TTY 才着色，`NO_COLOR`、`--once` 与非 TTY 保持纯文本。
  - 内容：角色行显示 `name (cli · model)`，Codex 上下文如 `37% (95k/258k)`，AGY 取最后一条 `input_tokens+cache_read_tokens`（不猜窗口），无样本显示 `—`；存活但待回调的 unknown 显示「待同步」，死窗格显示「已退出」；首屏含任务简题与耗时、上次活跃时间和「最近动态」卡片（最多 5 条白名单事件）。
  - 重启：`r`/`R` 重启选中角色。`unknown` 角色需确认已停止（`y` 附 `--confirm-stopped`，状态变化则取消）；Codex confirmed-unknown 允许热切代，`busy` 或未决原生提示仍拒绝；多工作区下不再误读默认 `workspace.json`。
- **原位重启。** `--resume` 与死窗格用 `respawn-pane` 在同窗格复活；普通换代先验证就绪，再用 `swap-window` 换回精确窗口号并仅清理旧受管 pane，用户 split 保留，启动失败保留旧代。

## 活文档与可选记忆

项目当前记忆放在 [有效决定](living/DECISIONS.md)、[待确认想法](living/IDEAS.md)、[当前状态](living/STATUS.md)。维护当前有效事实，不把对话或任务状态逐条抄成流水账；无变化不写文件。

`policy.Load` 依次读取以下来源，并把实际源路径、各源 SHA 和合并 SHA 记录到规范快照：

1. `os.UserConfigDir()/agt/memory/PREFERENCES.md`、`GLOBAL_IDEAS.md`。Linux 设置 `XDG_CONFIG_HOME` 时使用其目录，否则通常为 `~/.config`；不是固定绝对路径 `/agt/memory`，也不是仓库下的 `agt/memory`。只读现有文件，不创建目录或写回。
2. 工作区 `policy_files`，保持原有顺序和必需性。
3. 工作区 `optional_policy_files`。相对路径以工作区根为准，也可使用绝对路径。

全局及项目可选项缺失或不是常规文件时跳过；常规文件的权限或其他读取错误仍报错。必需项缺失或非 regular 仍报错。全无实际来源时不生成规范快照。项目约束优先于全局偏好；想法文件不是执行授权。规范或记忆变化后，通过换代重新加载并用 `agt doctor` 核对漂移。

在既有工作区配置中可按需加入：

```json
{
  "optional_policy_files": [
    "docs/living/DECISIONS.md",
    "docs/living/IDEAS.md",
    "docs/living/STATUS.md"
  ]
}
```

全局记忆的新增、修改或删除须有用户明确授权；范围不清时只作一句话确认，未授权只提出建议，不自动写 `~/.config/agt/memory/`。获授权并完成改动后，只向用户发一句极短确认，例如“已更新全局偏好”。

### 订阅维护闭环

- 文档维护者可订阅 `task.closed`、`decision`、`release`、`incident`、`user.message`；事件提交与订阅入箱同事务，重复事件不重复投递。
- 先 `inbox_list`、`inbox_ack`，再读取关联任务的真实 `delivery_ref`，对照实际 Git diff/commit 和相关文档核实增量。通知不一定携带完整交付正文，不能只凭消息标题认定实现完成。
- 只更新受影响的 living 条目，区分已确认决定、待验证想法和当前状态；证据不足就保留待验，不扩写猜测。
- 处理完纯订阅通知后用 `inbox_act` 消单；不要为了处理 `task.closed` 通知再 claim 已关闭任务。普通活跃派单仍按任务领取、交单和复查流程处理。
- `task.closed` 由任务流程自动产生；其余类型由已授权调用者显式调用现有 `POST /v1/workspaces/{workspace}/events` 发布，重试沿用原 key。`user.message` 仅用于经过确认的真实用户内容；不会把 `source=operator`、role send、原生固定提醒自动当成人类发言，也不新增后台采集。

## 按需角色

角色可配置 `"mode": "on_demand"`；省略或 `persistent` 沿用常驻启动。
`agt up` 注册并更新按需角色，但没有实际运行实例时保持待命；用
`agt spawn --role ID或角色名` 启动，重复启动复用已有实例。
`agt retire --role ID或角色名` 在实例空闲且没有原生待答项时停止本代，
保留角色、任务、收件箱以及 worktree 目录和分支。核实原生工作可停止后可用
`--confirm-stopped` 显式确认；它不绕过归属检查，不允许停止 adopted 外部会话，
也不允许在有存活候选时退休。未收尾的换代应先恢复完成。
下一次 spawn 使用新代；常驻角色退休后下一次 up 也会重新启动。

退休先事务预留 `draining`，停止准确的受管 pane/controller，最后记录 `offline`，
未决原生提示变为 `stale`，不是审批通过。停止失败保留预留并报错，可重试同一退休。
预留只保证检查时的空闲/待答边界，不新增任务写权限规则：同代在 draining/offline
期间仍沿用现有任务写入语义，离线恢复快照仍可读；下一次 spawn 后旧代写入被拒绝。

保留已有同名窗口安全边界：若保留下来的用户 split 所在窗口恰好使用内部
角色 target 名，下一次 spawn 会明确报归属歧义，不改名或接管该用户窗口。
同 Hub 尚活但没有可续接 stage 证据的按需候选 controller 也会保留并提示人工恢复，
不会为显示待命而自动停止它。
退休单次操作用同一 tmux 快照中的 server PID 与 pane PID 核对停止证据；
历史数据库裸 pane 编号不能证明当前进程归属，重启复用编号不会据此阻挡或停止新用户窗格。
未完成的 `draining` 须先完成退休，不能由 up/spawn 自动跳过。
