# 二期工程能力

## 订阅与文档

角色的 `subscriptions` 可设为 `{"events":["decision","release","incident","task.closed"]}`。事件和订阅通知在同一 SQLite 事务中写入，每个事件序号对同一角色只投递一次。通知走已有收件箱，包含事件编号、类型、对象 ID 和事件资料。订阅生效后接收新事件。

已获授权的调用者可向本地 hub 发 `POST /v1/workspaces/{workspace}/events`。例如 `{"type":"decision","key":"release-rule-2026-12","data":{"ref":"docs/decisions.md"}}`。同一个 workspace 内重试时沿用原 key。任务关闭由任务流程自动产生 `task.closed`。

文档角色编辑本地 Markdown 后，调用 `docsync.New(store, client).Sync(ctx, workspaceID, "docs/decisions.md", documentID)`。`Client.PutMarkdown` 接收目标 ID、本地完整 Markdown、内容 SHA-256 和持久版本号。连接飞书的调用方实现该接口，并令同一目标和版本的重试幂等。版本和最近状态可用 `Status` 查询。重新运行 `Sync` 可重试失败的版本，或发布新的本地版本。同步过程只读取本地工作区内的 Markdown；当前是内部 Go 库。调用方须提供远端客户端，并在单个发布进程内复用一个 Syncer。库按工作区和文档串行发布，调用方用 context 设置远端请求时限。

## 规范、复查和工作树

工作区配置中的 `policy_files` 列出规范文件。相对路径按工作区根解析。角色实例启动、换代或切换 CLI 时生成该代的受管入口。实例事件与总览记录入口、规范源路径和各自 SHA-256，`agt doctor` 可核对本地漂移。任务携带规范索引，正文仍留在原规范文件和受管入口。

角色配置可指定 `"review_role":"reviewer"`。该角色交付后，已指定的复查角色从收件箱读取证据，使用 `agt task close` 或 MCP `task_close` 通过复查。退回用 `agt task return --evidence ...` 或 MCP `task_return`，并递增契约版本。省略 `review_role` 沿用常规结单。

角色配置 `"worktree_repo":"."` 为工作区对应的 Git 仓选择独立工作树。角色续会话或换代复用该目录和分支。省略设置时使用共享工作目录。合并及清理按仓库流程处理。
