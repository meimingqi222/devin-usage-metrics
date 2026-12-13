# Trae 用量统计接入可行性评估

日期：2026-11-02
工作区：本仓库 worktree，分支 `feat/trae-usage-stats`

## 结论

**部分能做。**

- **离线/批量导入（与现有 OMP、Claude 等数据源同构的模式）：基本不能做。** Trae CN 的本地会话数据库已确认加密，无法像其他 agent 那样只读解析本地文件获得历史用量。
- **在线桥接模式：可做，但与现有架构差异大。** 同机项目 `trae-cli/trae-acp` 已逆向并验证了 Trae agent 内核的本地 RPC 桥（loopback HTTP + bearer token），可列出会话、读取持久化消息、订阅实时事件流，事件流中确认存在 `token_usage` 和 `fee_usage` 事件。这能支撑"增量在线采集"，但不是"启动时扫描本地文件"的模式。
- 若接受"仅采集本应用运行期间的新用量 + 可选的历史会话元数据（标题/时间，未必含 token）"，工作量中等，可以落地；若要求与其他数据源一致的完整历史导入与输入/输出/缓存 token 拆分，目前做不到。

## 依据

### 1. 现有数据源抽象（worktree 内代码，已确认）

- Agent 枚举与注册：[model.go](../../internal/model/model.go#L7-L21) — 新增数据源需在 `Agent` 常量、`Agents` 列表、`Label()` 中注册。
- 加载分流：[data.go](../../internal/data/data.go#L250-L258) — `LoadContext` 按 agent 分两类：transcript 文件型（Claude/Codex/Pi/Omp/WorkBuddy/Grok）与 SQLite 数据库型（Devin/ZCode/OpenCode 等）。
- 文件发现：[files.go](../../internal/data/files.go#L170-L193) `roots()` 给每个 agent 指定本机目录（如 OMP → `~/.omp/agent/sessions`），`files()` 递归收集后按 mtime 排序、上限 20000。
- 数据库发现：[database.go](../../internal/data/database.go#L96-L120) `loadDBs()` 按 agent 拼 SQLite 路径，经 [sqlite.go](../../internal/sqlite/sqlite.go#L61-L108) 纯 Go 只读打开。
- 统一记录模型：[model.go](../../internal/model/model.go#L71-L91) `Turn`（input/output/cache_read/cache_creation tokens、Model、BillingModel、TTFT、DedupKey）。
- 计价：[pricing.go](../../internal/pricing/pricing.go#L191-L229) `Cost()` 优先用 `RecordedCost`，否则按模型名查价目表；价目来自远程目录刷新（[refresh.go](../../internal/pricing/refresh.go#L56-L70)，models.opencode.ai 等）。
- 去重：`Turn.DedupKey`，文件型源用消息 id/responseId（[files.go](../../internal/data/files.go#L766-L770)），数据库型源在 [database.go](../../internal/data/database.go#L305-L313) 按键去重。

接入一个新数据源的最小改动面因此是：`model.go` 注册 + `data.go` 分流 + 一个 loader（产出 `[]Session`/`[]Turn`）+ 计价映射。

### 2. 本机 Trae 数据抽样（已实际验证）

| 路径 | 验证结果 |
|---|---|
| `%APPDATA%\Trae CN\ModularData\ai-agent\database.db`（98 MB，WAL） | **已确认加密**。复制 db+wal 到临时目录后用本仓库 `internal/sqlite` 只读打开，报 `file is not a database`；文件头 64 字节为高熵随机数据，非 `SQLite format 3` 魔数。 |
| `%APPDATA%\Trae CN\ModularData\ai-chat\database.db`（72 KB） | **已确认非明文 SQLite**（文件头非 SQLite 魔数）。 |
| `~\.trae-acp\profile\ModularData\ai-agent\database.db` | 同上，非明文。 |
| `%APPDATA%\Trae CN\User\globalStorage\state.vscdb` | 进程占用无法读取（Trae 运行中），未验证内容。 |
| `~\.trae-cn\` | 只有配置/缓存（`trae-jwt-token`、`memory/`、`hub_event_cache/` 等），**无用量数据**。`memory/projects/**/session_memory_*.jsonl` 是本工具自己的会话记忆，不含 token 用量。 |
| `%APPDATA%\Trae CN\logs\...\ai_agent-*.alaudalog` | 存在但为二进制/压缩格式，未解析。 |
| `~\.trae-aicc\.code_contribution\_code_commit.db` | 是 JSON 文本，但内容为代码贡献统计，非 token 用量。 |

验证代码：worktree 内 [tools/probe-trae-db/main.go](../../tools/probe-trae-db/main.go)（只读探针，列出表结构与样例行；对加密库失败本身即证据）。运行期间产生的 `%TEMP%\trae-db-copy` 副本已删除。

### 3. 在线桥接通路（参考同机本地原型 trae-acp，未修改）

`trae-cli/trae-acp` 是同机已验证的逆向原型（README 标注各能力均 "verified live"）：

- 通路：通过 Trae 主进程 inspector 注入桥，`electron.ahaIpc` → agent 内核（`ai_agent.dll`），对外暴露 loopback HTTP RPC（trae-acp/README.md）。
- 凭证：从 Trae 本地 `storage.json` 解密真实账号 token，无需用户输入（trae-acp/src/trae/credentials.js）。
- 会话列表：`lite.list_chat_sessions` 已验证（本机 30 个会话）；历史消息：`lite.get_messages` 返回 `items:[{role, message_type, content, ...}]`（trae-acp/docs/PROTOCOL.md）。
- 用量事件：事件流枚举中确认有 `token_usage`、`fee_usage`、`context_usage`、`token_usage_by_display_type`（trae-acp/docs/PROTOCOL.md）；现有代码只消费了 `token_usage` 的聚合值（trae-acp/src/acp/agent.js：`used = used||total_tokens||input_tokens`，`size = context_window`）。
- 模型目录：`model.model_list_by_function` 返回每个 agent 的可用模型（如 Kimi-K3、Seed-Code 等），可作 `Turn.Model` 来源。

### 4. 字段可得性矩阵

| 字段（Turn/Session 需要） | 可得性 | 说明 |
|---|---|---|
| 会话 ID / 标题 / 时间 | ✅ 确认 | `list_chat_sessions` / `get_messages` |
| 模型名 | ✅ 确认 | `model_list_by_function`、事件 `metadata` |
| token 总量（used） | ✅ 确认 | 实时事件 `token_usage` |
| 输入/输出拆分、缓存 token | ⚠️ 未验证 | `token_usage_by_display_type`、`fee_usage` 的原始 payload 结构尚未抽样，可能含拆分，也可能只有上下文占用 |
| 单次请求费用 | ⚠️ 未验证 | `fee_usage` 事件名义上存在，字段未知；Trae 是订阅制（fast request 配额），按模型计价可能本就不适用 |
| TTFT / 耗时 | ⚠️ 部分 | `timing_events` 存在，结构未验证 |
| 去重键 | ✅ 可行 | 事件/metadata 含 `message_id`、`turn_id` |
| 历史批量回填 | ❌ 受阻 | 本地库加密；`get_messages` 是否携带历史消息的 usage 字段未验证 |

## 方案（最小可验证实现）

分两阶段，第一阶段结束前不写业务代码：

**阶段 0 — 字段验证（低成本，建议先做）**
写一个一次性 Go/Node 脚本，复用 trae-acp 的桥接方式（或直接在运行中的 Trae 上 attach）：
1. 调 `lite.list_chat_sessions` + `lite.get_messages`，确认历史消息是否带 usage 元数据；
2. 订阅一次真实 turn 的事件流，落盘原始 `token_usage` / `fee_usage` / `token_usage_by_display_type` payload。
产出决定后面走哪条路。预计 0.5–1 天。

**阶段 1 — 在线采集数据源（若阶段 0 证实字段可用）**
- `model.go` 注册 `Trae` agent；
- 新增 `internal/trae` 包：内嵌或调用桥接客户端（HTTP + token，参考 trae-acp `client.js`），后台常驻订阅事件流，把 `token_usage` 事件映射为 `Turn`（DedupKey 用 `turn_id`/`message_id`），经现有事件队列交付；
- `data.go` 为 Trae 走第三条加载路径（在线采集缓存文件，而非扫描 Trae 数据），采集结果落本地 JSONL 缓存以支持重启续传；
- 计价：Trae CN 为订阅制，优先用 `fee_usage` 的 RecordedCost；拿不到则不计费只记 token（需要产品决策）。

预计工作量：阶段 1 约 3–5 天（含凭据获取的 Windows 解密移植、断线重连、缓存格式）。

## 风险

1. **私有协议脆弱性**：桥接依赖 Trae 内部 RPC（inspector 注入、`user_info` 六字段严格结构），任何 Trae 升级都可能打破；trae-acp README 也自述为 research prototype。
2. **凭证处理**：需要解密本机存储的账号 token，触碰 AGENTS.md 的"不暴露账号凭证"红线边界——实现上必须只在内存使用、绝不落盘/上报。
3. **加密库不可读**：若未来加密方案变更或 trae-acp 通路失效，没有离线兜底。
4. **字段缺口**：输入/输出/缓存拆分与费用字段未验证，最坏情况只能展示"token 总量 + 会话数"，与本应用四卡片（费用/Token/缓存/模型 I/O）的信息层级不完全对齐。
5. **架构差异**：现有数据源全是"被动扫描本地文件/只读库"，Trae 需要"主动长连接采集"，会引入首个有状态在线源，后台任务与错误模型（[app.go](../../internal/desktop/app.go) 事件队列）需要适配。

## 本次产出物

- 工作区：本仓库 worktree，分支 `feat/trae-usage-stats`（复用了已存在的同名分支）。
- 验证代码：`tools/probe-trae-db/main.go`（只读探针，随本报告一同提交；其输出可能含会话内容样例，不要对外分享原始输出）。
- 主工作区与同机 trae-acp 原型未被修改。
