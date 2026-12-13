[English](README.md) | 简体中文

# AGT · Agent Teams

AGT 在本地 tmux 工作区中统一编排 Codex、Claude Code 和 AGY。每个角色都有稳定的身份、收件箱和任务历史。你可以进入窗格直接操作原生 CLI，也可以用 `agt top` 查看整个团队。

## 快速上手

在 Linux 上安装 tmux，并至少安装、登录一种受支持的 CLI。AGT 沿用现有 tmux 配置和 CLI 账号。

**从源码构建：** 使用 Go 1.24 或更高版本，在仓库根目录执行：

```sh
go build -o bin/ ./cmd/agt ./cmd/agt-hub ./cmd/agt-mcp
export PATH="$PWD/bin:$PATH"
```

**或下载发行版：** 打开本仓库的 **Releases** 页面。如果有适合当前平台的二进制包，解压后将三个可执行文件放到 PATH 中的同一目录。没有对应的包时，请从源码构建。

进入希望团队工作的项目目录，执行：

```sh
agt init
# 启动前编辑命令输出所指的 workspace.json。
agt up
agt doctor
agt top
```

`agt init` 默认为每种 CLI 创建一个角色，不覆盖已有文件。请移除未安装的 CLI 对应的角色。要让某个角色通过 MCP 管理团队并派单，在该角色配置中设置 `"commander": true`。

用 `tmux attach -t agt` 进入默认会话。总览中按 **Tab** 切换到任务，**j/k** 选择，**Enter** 打开角色窗格，**d** 查看详情。彩色圆角卡片会适应终端宽度，显示状态、上下文用量、任务耗时和最近动态。设置 `NO_COLOR=1` 可关闭颜色，`agt top --once` 输出纯文本快照。用 `agt down` 停止工作台。

## 团队使用

- **按角色切换模型。** 将 `model` 设为该角色 CLI 支持的模型 ID，重启角色后生效。清空该字段即可使用 CLI 默认模型。
- **原位重启与续会话。** 以默认 Codex 角色为例，`agt recycle --role codex --resume` 在原窗格续接同一原生会话。当前实例须由 AGT 托管、具备会话 ID、允许停旧，且 CLI 不变。续会话先停止旧实例。已退出的窗格也会原位复活。普通换代则另开候选窗口，等新实例就绪再交换回原窗口编号；候选启动失败时旧实例继续运行。
- **按需使用角色。** 为具名角色设置 `"mode": "on_demand"`，用 `agt spawn --role NAME` 启动、`agt retire --role NAME` 退休。对一次性任务，指挥角色可在 `task_create` 中指定 `ephemeral_cli`，选填 `ephemeral_model`。AGT 会创建匿名临时工，任务收尾后自动回收。
- **派单前做一轮反证讨论。** 遇到争议或改错代价高的决定时，用 `discussion_create` 设置 `max_rounds: 1`，请参与者寻找反例，再把结论转成具体验收条件。
- **异构单审。** 将执行角色的 `review_role` 指向另一种 CLI 的角色，例如让 AGY 复查 Codex 的交付。复查人可结单或退回。对明确指定具名负责人的只读取证单，可在 `task_create` 或 `task_amend` 顶层设置 `"review_role": "none"`，仅当前合同版本免审。交单不会自动结单；升版时若未再次指定，恢复角色默认复查规则。

## 架构概览

```text
agt（命令行、总览）──┐
                      ├── Unix socket ── agt-hub ── SQLite (WAL)
原生 CLI ── agt-mcp ──┘
```

`agt` 管理 tmux 窗格和实例生命周期。`agt-hub` 管理工具目录、任务状态、消息与事件日志。`agt-mcp` 是轻量的 stdio 代理，权限变化时热刷新可用工具列表。原生 hooks 和 Codex app-server 事件提供运行状态证据；证据不足时显示未知，不推断为空闲。

## 许可证

[MIT](LICENSE)
