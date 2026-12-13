# 当前状态

> 增量约定：维护当前事实与未闭环项，不逐轮追加完成日志。订阅消息先 ACK，核对任务交付和实际 Git diff/commit 后再原位修改；无事实变化不写文件。保留最短必要证据索引。

## 已有能力

- 本地 Hub、SQLite WAL/迁移、三家受管 CLI、MCP、tmux 总览及任务审计已实现；迁移最新编号 `008`（v3 基线 `dbf0591`，当前能力基线 `7fbfcc2`）。[交接](../HANDOFF.md)
- 总览支持角色/任务 Tab、相关任务过滤与任务详情；hub-only 升级原地刷新总览，不重启角色。`2e4176f`
- 工作区独立 `tmux_session`、既有 pane 接管、`message_send`、operator `task amend`、安全 `inbox_act` 与中文固定提醒已合入。最近能力基线：`c36dcdf`。
- 按需角色（`mode: on_demand`）、`agt spawn`/`agt retire` 及待命显示已随任务 #14 合入 `dc8b1d4`。[交接](../HANDOFF.md#按需角色)
- v3 能力：指挥角色 MCP、工具画像、两级子任务（007）、讨论串（006）、任务池与 Auto-Scale（008）、`recycle --resume`、多工作区飞书 Bot。临时角色、角色 `model`、`review_role` 覆写、`lead.discussion` 旁听、`agt top` 视觉与重启、原位重启已合入 `7fbfcc2`。细节与边界见 [HANDOFF v3 增量](../HANDOFF.md#agt-v3-增量迁移-006008)。
- 规范入口记录 Sources/SHA；可选记忆源随同项目规范加载，不创建或回写用户全局记忆文件。配置与载入规则见 [HANDOFF](../HANDOFF.md)。

## 验证与后续

- 本地验证以隔离 SQLite/tmux、伪 CLI 和协议测试为证据；真实 CLI/飞书跨端回传仅按 F11 已验证能力开放。[设计与待验项](../02-design.md)
- 真实 Bot 联调与飞书文档生产发布接线仍需实际证据，不能宣称全链路已验收。[待确认想法](IDEAS.md)
