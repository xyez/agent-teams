# 多助手协作 v2 参考资料提炼

依据 2026-12-05 本地资料快照，合并 A 部分 15 份、B 部分 18 份。以 EAI 的现有用法为例（#22516），agent-chat 已有消息、回执、任务和会话绑定，tmux 唤醒仍依赖终端识别和注入。cc-connect 已有飞书入口、Codex app-server 和 CLI 原生确认交互，路由状态与 agent-chat 分开。以下建议面向通用的多助手协作工具。EAI 仅用于说明现有接入，三家能力仍需实测。

## 1. 一页结论

1. **自研协作层，复用三家执行器。** v2 维护谁负责、消息到了哪一步、什么算交付。AGY、Codex、Claude 继续执行各自的会话。本轮范围是现有会话间协作。
2. **接入分三层。** Codex 优先走 app-server，它提供线程、轮次、事件与原生确认提示的程序接口。Claude 优先实测 Agent SDK 或结构化 CLI。AGY 优先找本机结构化接口，暂缺时用 PTY，即程序操控的终端。MCP 用来把 v2 的收件箱、认领和产物查询做成三家可调用的工具。A2A 是对外代理互通用的任务与产物协议，等需要跨系统时再接；资料没有证明三家 CLI 都能直接用 A2A 互通。
3. **身份、消息、任务共用一份权威记录。** 角色身份跨会话保持，重连或换窗时递增绑定版本。消息持久化后才唤醒，明确区分已投递、已接收、已执行、已交结果、已验收。断线补查，重复事件去重，旧会话结果不能覆盖新负责人。
4. **先判断是否能独立做，再并行。** 涉及同一接口或状态含义时，先由一个会话固定共同决定与验收样例。独立调查、对照实验和高风险复核适合并行。先拿单会话的质量、成本和耗时作比较基线。
5. **飞书和 tmux 读同一份状态。** 可复用 cc-connect 收发。飞书和 tmux 都能显示 CLI 当前的原生待确认提示，并让用户当场回应。换窗或断线重连后，重新显示仍待处理的提示。
6. **先验一条能恢复的交付链。** 在三家分别试忙态投递、双人抢任务、原生待确认提示跨窗口恢复、崩溃后接手、晚到结果和重复回执。每次交接能找到决定与证据。大范围调度、自动多轮复核和跨组织发现等首版稳定后再评估。

## 2. 清单外新机制总表

A 的 12 项和 B 的 20 项按同一设计动作归并。来源简称对应第 7 节编号。P0 为首版必须，P1 为应有，P2 为以后有需求再做。

| 优先级 | 是什么 | 解决什么 | 来源 |
| --- | --- | --- | --- |
| P0 | 按决策耦合度选单会话、并行调查或独立实现 | 文件无交集时也可能对接口含义理解不同，先让共享决定落到同一个负责人 | A2、C1、B5 |
| P0 | 版本化验收契约、确认接手与结果校验 | 交接带契约版本和证据要求，后续修改能发现旧任务，接手确认后再变更负责人 | A7、C1、B3、B6、B18 |
| P0 | 分开投递、接收、执行、交结果与验收 | 知道掉在哪一步，按阶段重试，避免把已读或轮次结束算成交付 | B2、B13、B18 |
| P0 | 能力声明、降级与同一组适配器合同测试 | 每家实测取消、原生确认交互、恢复、忙态消息；界面显示缺项或人工路径，升级后重测 | D1、D6、D7、B2、B9、B12 |
| P0 | 通知触发查询，断线主动对账 | 丢推送能补查，断线或重放后收敛到唯一状态 | B2、B9 |
| P0 | 取消分请求、确认停止和已发生副作用 | 防止晚到结果覆写新任务，也避免误认为取消撤回了外部写入 | B2、B9、B18 |
| P0 | CLI 原生待确认提示跨界面可处理 | 飞书与 tmux 都能看到并回应；保留提示的原生关联，换窗或重连后找回未处理项 | D3、B2 |
| P0 | 角色、原厂登录身份与会话代次分别记录 | 换窗保留责任，保持原厂登录身份，旧会话结果无法覆盖当前角色 | B9、B10、B11、B15 |
| P0 | 交接带决定来源，历史按需回放 | 摘要保留目标、约束、证据索引，接手人能补读获授权的相关工具轨迹，无需全量复制 | A1、A3、C1、B6、B13、B18 |
| P1 | 压缩质量回归与用户纠偏留存 | 换窗后仍能解释被否决的方案、找到失败证据并执行用户最新修正 | A3、A5、C1 |
| P1 | 用真实任务评估工具接口 | 检验重复提交、巨量返回、过期身份和部分失败，量化工具次数与 token | A1、A6 |
| P1 | 执行者自检和必要时的独立验收 | 先提供可重现验证，高风险任务再独立走用户入口检查 | A4、A5、A7 |
| P1 | 按风险路由，用单会话基线决定何时撤掉编排 | 计入沟通与返工后再比较总成本，去掉贡献有限的固定评审或额外分解 | A1、A7、B5、B7 |
| P1 | 可检查的规则来源、覆盖及有效版本 | 看得见启动时加载了什么，换会话能发现约束或权限漂移 | D3、D4 |
| P1 | 工具目录按需加载，保留定义来源 | 降低常驻工具描述占用，发现工具变化，显示工具定义来自哪个服务 | A6、D5 |
| P1 | 并行比较竞争假设 | 各自找反证，由一个人归并；适合根因定位而无需并行改实现 | A2、D1 |
| P1 | 可检索证据、决定与常用流程文档 | 文档责任人从原任务和证据沉淀短规则；公开档和恢复档分别授权 | A3、A5、B13 |
| P1 | 区分本次交付的任务组和可复用流程 | 同一任务可被多个交付引用，汇总时以实际通过验收为准 | B15 |
| P1 | 实现完成、候选合并、正式发布分别记 | 防止评审通过被误读为已上线；按各项目的发布流程记录状态，冲突时串行验证 | B15 |
| P1 | 调度、执行和验收责任按任务登记 | 跨会话仍知道谁决定、谁修改和谁验收，高风险任务可保留独立复核 | A7、B7、B15 |
| P1 | 故障检测与恢复策略分开 | 重复故障去重、空闲休眠、CLI 等待用户确认时标为待输入；重试前查权威状态 | B15、B17 |
| P1 | 可控的通信关系与人工接管入口 | 限定跨项目消息范围，用户可切回终端接管会话 | B13 |
| P1 | 共享只读、同仓共享与独立工作树 | 工作树是独立代码检出目录，按风险选择；共用端口、数据库另管 | B14、B18 |
| P1 | 看板按证据强度呈现进展 | 截图能说明某个画面，测试、提交和回执说明各自的状态，飞书只推有意义的变化 | B2、B9、B16 |
| P2 | 跨组织能力发现和工作交换 | 按需开放任务与产物互联，先解决外部身份、授权和责任 | B9、B15 |
| P2 | 定时或事件触发的可复用工作流 | 例行检查可暂停、追溯触发来源，继续复用同一任务状态机 | B11、B18 |

## 3. 四个痛点和六块支柱

| 维度 | 资料中值得借用的做法 | v2 建议 |
| --- | --- | --- |
| 角色绑定漂移 | Gas Town 区分长寿角色和短会话；App Server 提供线程标识；Settings 可查实际加载配置 | 按项目管理角色和会话绑定版本，恢复时核对工作目录、策略和任务所有权 |
| 排队丢消息 | Teams 邮箱、Agent Mail 独立确认；A2A 提供状态查询与通知 | 先持久化后唤醒，投递与确认独立记；飞书和窗口断线后按游标补查并去重 |
| 任务闭环弱 | Beads 依赖解锁；Harness 用结果证据与独立验收；AGY 可校验结果结构 | 任务终态附最小可核验产物，发生取消、失败和待人处理时给出可见的单独状态 |
| Token 消耗大 | 即时检索、紧凑工具返回、按难度分配人手和模型 | 首轮给上下文索引，按权限补读；跟踪每个验收通过项的 token、耗时与返工 |
| 代码隔离与文件租约 | Claude Squad 用工作树；Agent Mail 路径预约可限时和排他 | 高争用写任务隔离，轻任务可共享；租约记录路径、时限和所有者，共用外部资源另登记 |
| 任务依赖图与原子认领 | Teams 和 Beads 对认领加锁，完成后解锁依赖 | 在一次数据库事务里检查依赖、状态与负责人并认领；过期重领有新版本，集成测试覆盖抢领 |
| 点对点通信与权限边界 | Teams 直接消息，Agent Mail 联系授权，A2A 分任务和产物 | 以真实身份校验发收角色，任务内默认点对点；跨项目和证据权限单独授权 |
| 事件总线与生命周期钩子 | Claude Hooks 区分阻塞门禁和通知；App Server 提供原生事件 | 保存原始事件种类与统一状态，关键门禁同步检查；通知可以重放，UI 不推测终态 |
| CLI 待确认提示的可见与处理 | App Server 提供原生待确认请求；Claude 的程序化接口与终端确认行为需分别验证 | 飞书和 tmux 都显示 CLI 原生提示并允许当场回应；换窗或重连后对照 CLI 当前状态，恢复仍待处理的提示 |
| 崩溃恢复与检查点 | Claude headless 区分停止和完成；长任务手册用 Git、进度与验收接续 | 恢复时查执行状态、工作区和 CLI 仍待处理的提示；副作用未知先对账，通过会话代次拦截过期结果 |

## 4. 反方挑战与我们的回应

1. **并行代理会基于隐含决定各做各的。** 文件租约挡不住语义冲突。先由一个负责人冻结接口语义及验收样例，再派独立工作。用带跨端隐藏依赖的任务对照串行和并行，比较集成通过率与返工。
2. **交接摘要容易漏掉原始约束。** 持久留存决策来源和证据引用，接手按需读相关轨迹。测试中途纠正、旧方案否决、工具反例三种情形；恢复者应能引用最新约束，缺证时显式停在待核对。
3. **可靠投递依旧有沟通成本。** 对同一输入比较单会话、仅摘要、带来源交接，统计总 token、修正轮次、实际耗时和产物质量。收益不足就保留同一会话执行。
4. **系统容易因为有调度能力就多派角色。** 让收缩回单会话成为正常操作。验证能撤销未领工作、标记旧契约下的任务、保留证据和已发生副作用。复杂编码默认由一个人保持决策连续，独立调查和验收仍可同时进行。

这些是可验证设计条件。Cognition 的反例解释了为何会失败，文章没有给出本项目任务集的实验结果。 [C1 原文](../../ref/multi-agent/counterpoints/dont-build-multi-agents.md)

## 5. A、B 的分歧和取舍

| 张力 | 判断 |
| --- | --- |
| Cognition 强调共享完整轨迹，B 的 SDK handoff 与 AGY 强调过滤和选择回放 | A 的反方收集了摘要丢条件的反例。默认发语义完整的交接包，原始可见轨迹按权限查阅。测试恢复质量以后决定带多少历史。 |
| A 的长期项目实验使用独立评价者和反复契约谈判，B 更强调确定性工作流和低成本启动 | A 后续也删除固定 sprint。确定的门槛交给代码，独立评价按风险加，复杂产品才把契约协商做重。 |
| A 的 Claude Teams 可自动解锁和派工，B 的 Beads 强调认领须原子，部分接口可能降级 | 两份功能表不能互换。v2 自己保证状态与权限检查；外部只提供证据或投影，阻塞任务不能靠适配器自动越过。 |
| B 的 CAO、Claude Squad 把 tmux 作为日常入口，A 的 headless/SDK 与 B 的 App Server 提供结构化接口 | 保留终端的可接管性，同时优先用结构化证据判断运行、原生待确认提示和结果。终端兼容层缺某个信号时在看板显示缺证。 |
| A 的研究实践扩展并行可显著获益，A 的反方与 B 的实践指南都强调单会话基线 | 独立检索与耦合实现的工作负载不同。先做匹配本项目的对照，优先把并行用在任务边界明确、交付证据能独立验证的场合。 |

## 6. 建议先读的五份

1. [Cognition · Don’t Build Multi-Agents](../../ref/multi-agent/counterpoints/dont-build-multi-agents.md)。看为什么两个分开通过的小任务仍可能拼错。
2. [Codex App Server](../../ref/multi-agent/openai/codex-app-server.md)。核对线程、轮次、原生确认交互和断线恢复的真实接口边界。
3. [Claude Code Agent Teams](../../ref/multi-agent/anthropic/claude-code-docs/claude-code-agent-teams.md)。共享任务与直接消息的现成设计，也能看到恢复和权限继承限制。
4. [Harness design for long-running application development](../../ref/multi-agent/anthropic/articles/harness-design-long-running-apps.md)。验收契约如何工作，以及什么时候应该删掉固定流程。
5. [MCP Agent Mail](../../ref/multi-agent/open-source/mcp-agent-mail-README.md)。对照现有 agent-chat，查看已读确认、文件预约、联系授权和查询档案的分工。

## 7. 附录 · 33 份资料摘要

路径相对当前文档，指向本地快照。每行保留一份资料及其主要启示。

| 编号与资料 | 要点 |
| --- | --- |
| [A1 · Multi-agent research system](../../ref/multi-agent/anthropic/articles/multi-agent-research-system.md) | 主代理并行派发独立检索，限制预算并引用外部证据。搜索收益不能直接外推给多人写同一功能。 |
| [A2 · Building effective agents](../../ref/multi-agent/anthropic/articles/building-effective-agents.md) | 从简单调用开始，有条件地选择路由、并行和迭代评价。 |
| [A3 · Effective context engineering](../../ref/multi-agent/anthropic/articles/effective-context-engineering-for-ai-agents.md) | 即时检索、短指令、结构化笔记与压缩，保留可回溯依据。 |
| [A4 · Effective harnesses for long-running agents](../../ref/multi-agent/anthropic/articles/effective-harnesses-for-long-running-agents.md) | 启动约定、功能清单、Git 和实际验证让新会话接着做。 |
| [A5 · Claude Code best practices](../../ref/multi-agent/anthropic/articles/claude-code-best-practices.md) | 项目指令分层，给可运行验证，对强制规则使用执行边界。 |
| [A6 · Writing tools for agents](../../ref/multi-agent/anthropic/articles/writing-tools-for-agents.md) | 工具围绕任务设计，用真实样本评价，压缩返回并提供可纠正的错误。 |
| [A7 · Harness design for long-running apps](../../ref/multi-agent/anthropic/articles/harness-design-long-running-apps.md) | 规划、生成、评价可先约定验收契约，按模型和任务能力删去不必要门槛。 |
| [D1 · Claude Code Agent Teams](../../ref/multi-agent/anthropic/claude-code-docs/claude-code-agent-teams.md) | 独立队员、任务锁和邮箱；同一团队的恢复与权限继承有限制。 |
| [D2 · Claude Code Subagents](../../ref/multi-agent/anthropic/claude-code-docs/claude-code-sub-agents.md) | 角色可声明工具、记忆和工作树，以角色卡思路借用。 |
| [D3 · Claude Code Hooks](../../ref/multi-agent/anthropic/claude-code-docs/claude-code-hooks.md) | 确定性门槛、生命周期事件、压缩和工作树钩子，条件与阻塞语义随事件变化。 |
| [D4 · Claude Code Settings](../../ref/multi-agent/anthropic/claude-code-docs/claude-code-settings.md) | 显示设置来源及有效配置，注意优先级和列表合并。 |
| [D5 · Claude Code MCP](../../ref/multi-agent/anthropic/claude-code-docs/claude-code-mcp.md) | 工具服务器配置、权限、发现及重连；推送能力需要单验。 |
| [D6 · Claude Code Headless](../../ref/multi-agent/anthropic/claude-code-docs/claude-code-headless.md) | 程序消费结构化流和恢复会话，退出、终止和完成需要分别判断。 |
| [D7 · Claude Agent SDK overview](../../ref/multi-agent/anthropic/claude-code-docs/agent-sdk-overview.md) | Python/TypeScript 可嵌入执行器，概览不足以证明能接管现有 tmux 会话。 |
| [C1 · Don’t Build Multi-Agents](../../ref/multi-agent/counterpoints/dont-build-multi-agents.md) | 全轨迹有价值，真正难点是并行行动带来彼此看不到的隐含决定。 |
| [B1 · Codex README](../../ref/multi-agent/openai/codex-README.md) | CLI 的启动和认证入口，协议能力另查 App Server。 |
| [B2 · Codex App Server](../../ref/multi-agent/openai/codex-app-server.md) | 线程、轮次、事件和原生确认请求，协商能力后仍须处理断线对账。 |
| [B3 · Swarm](../../ref/multi-agent/openai/swarm-README.md) | 结构化控制转移，调用方负责保存历史和状态。 |
| [B4 · OpenAI Agents SDK 首页](../../ref/multi-agent/openai/agents-python-index.md) | Agent、Runner、会话与追踪可参考，追踪需限制可见数据。 |
| [B5 · OpenAI Agents SDK 编排](../../ref/multi-agent/openai/agents-python-multi_agent.md) | 确定步骤用代码，探索时可由模型路由，独立支线才并行。 |
| [B6 · OpenAI Agents SDK 交接](../../ref/multi-agent/openai/agents-python-handoffs.md) | 结构化交接、钩子和历史过滤；过滤缺证会改变执行结果。 |
| [B7 · Practical guide](../../ref/multi-agent/openai/practical-guide-to-building-agents.pdf) | 先试单代理和强模型基线，按风险加护栏及人工升级。 |
| [B8 · Unlocking the Codex harness](../../ref/multi-agent/openai/unlocking-the-codex-harness.md) | 执行核心与客户端分离，共享原生事件与确认交互。 |
| [B9 · A2A 规范](../../ref/multi-agent/protocols/a2a-specification.md) | 能力发现以及任务、消息、产物分层；流和推送仍须对账。 |
| [B10 · MCP 概览](../../ref/multi-agent/protocols/mcp-overview.md) | 宿主、客户端和服务端协商工具、资源与提示能力。 |
| [B11 · CLI Agent Orchestrator](../../ref/multi-agent/open-source/cli-agent-orchestrator-README.md) | 三家 CLI 的原生认证、统一操作入口、tmux 接管和触发式工作流。 |
| [B12 · Beads](../../ref/multi-agent/open-source/beads-README.md) | 依赖就绪、原子认领和关闭；接入方式不同可能有降级。 |
| [B13 · MCP Agent Mail](../../ref/multi-agent/open-source/mcp-agent-mail-README.md) | 邮箱确认、联系授权、带时限的文件预约和可检索档案。 |
| [B14 · Claude Squad](../../ref/multi-agent/open-source/claude-squad-README.md) | tmux 会话与工作树分别隔离，终端界面支持切换和接管。 |
| [B15 · Gas Town](../../ref/multi-agent/open-source/gastown-README.md) | 长寿身份、任务组、可复用步骤、监护和串行合并，可择需借用。 |
| [B16 · AGY swarm_pane](../../ref/multi-agent/antigravity/swarm_pane/SKILL.md) | 结构化计划、看板进展和截图证据。 |
| [B17 · AGY swarm_monitor](../../ref/multi-agent/antigravity/swarm_monitor/SKILL.md) | 识别停滞、去重告警、空闲休眠与恢复。 |
| [B18 · AGY run-workflow](../../ref/multi-agent/antigravity/run-workflow/SKILL.md) | 校验结果、复用上下文、选择历史和工作区，取消后核对副作用。 |
