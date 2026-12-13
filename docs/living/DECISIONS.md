# 有效决定

> 增量约定：只保留已确认、仍生效的决定；同一主题原位更新，不按消息追加流水账。变更注明任务、commit 或源码证据；被替代的决定合并或移除。

- **状态与审计归 Hub。** SQLite 是消息、任务、代次和事件的权威状态；业务状态与审计同事务提交。提醒不代表取件或完成，原生状态缺证据时显示 unknown，不靠屏幕猜运行状态。[架构](../02-design.md)
- **默认环境保持原生。** 日常沿用系统 tmux、用户配置和账号；`tmux_session` 按工作区持久化，缺省为 `agt`。测试使用隔离资源，不迁就旧工作台增加绕路，不自动改动真实 CLI 配置。[约束](../self-dev-policy.md)、`8749104`
- **任务修订必须升版。** operator 的 `task amend` 令旧版本失效；同 owner 保留进行中的认领及停止意图，改派或撤回交付则清理旧 claim/review，由新合同继续。消息和新旧负责人通知原子提交。`eceb052`、`internal/hub/task_amend.go`
- **消单不替代交单。** 先 `inbox_list`、`inbox_ack`；普通活跃派单走任务动作，纯消息、真实订阅通知或已终态任务的消息才可 `inbox_act`。已消单重试仍校验当前代次。`c36dcdf`、`internal/hub/messages.go`
- **按需角色退休保留身份。** `retire` 仅在空闲且无原生待答时先预留 `draining` 再停止受管 pane，保留角色、任务、收件箱与 worktree；未决提示记 `stale` 而非通过，不停止 adopted 外部会话；下次 spawn 递增代次。任务 #14，`internal/hub/retire.go`
- **记忆分层且不自动扩权。** 加载顺序为全局偏好/想法、项目必需规范、项目可选资料；项目约束优先，IDEAS 不等于已批准指令。全局记忆改动必须有用户授权，不能把项目事实自动提升为全局偏好。`internal/policy/policy.go`、[交接约定](../HANDOFF.md)
- **任务拆分与池化受控。** 子任务仅限已领取且 `allow_subtasks` 的负责人在自己的父任务下创建（两级）；池任务由声明对应 `pools` 的角色领取，按需角色按池容量 Auto-Scale。指挥权限由角色 `commander` 显式授予。迁移 007/008，`internal/hub/subtasks.go`、`internal/hub/task_pools.go`
- **规范顺序与复查可覆写。** 角色 `policy_files` 先于工作区 `policy_files`；常驻任务可按合同版本用 `review_role` 指定复查者或 `none`（不自动关闭）。`801dbae`、`45a632f`
- **`unknown` 不等于可强停。** 仅在用户确认已停止（`--confirm-stopped`）且无 `busy`/未决原生提示时，才允许 unknown 角色换代；死窗格如实显示已退出。`98b5cd7`
- **重启保持窗口位置。** `--resume` 与死窗格原位 `respawn-pane`；普通换代先验证后 `swap-window` 回原编号，用户 split 不动。`7fbfcc2`
