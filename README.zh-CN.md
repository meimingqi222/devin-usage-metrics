# Agent Usage Metrics

[English](README.md) | **简体中文**

本地编码 Agent 用量统计工具，主实现已迁移到 **Go + [MyGo 原生 UI](https://github.com/egoist/mygo)**。桌面构建不再需要编译 Rust、WebView、JavaScript 运行时或 cgo。

> 当前是 Go 实现，不代表已经证明与旧 Rust 版本完全等价。旧 Rust 源码已随迁移完成从仓库移除，历史实现以 git 历史与 `docs/go-migration.md` 为准。已知差异和验证边界见 [迁移状态](docs/go-migration.md)。

## 功能

- 读取 Devin、Claude Code、Codex、Step Code、Antigravity、Grok Build、ZCode、OpenCode、pi-agent、omp、MimoCode、WorkBuddy / CodeBuddy、DimAgent、DeepSeek Harness、River Pilot 的本地历史。
- 按日（15 天）/ 周（12 周）/ 月（12 个月）聚合，堆叠 Token 图、模型分布、自报/API 等价费用、设备筛选。
- 最近 500 条会话、搜索、模型识别、Token 总数、时间范围、TTFT 中位数、生成/端到端 TPS 及续读命令。
- Claude、Codex、Grok、Devin、Antigravity 实时配额，缓存过期标记与限流冷却；钥匙串访问需明确开启。
- 可选的 Devin / Claude Code / Codex / Antigravity / Grok 账号切换：从配额卡片或托盘选择账号；需要在设置中明确开启，开启后仅在本机保存账号名称与登录副本，运行中的会话在重启前仍使用原账号。
- 添加账号不覆盖当前登录：Devin 使用官方授权码页面或 Token/JSON 导入（兼容 cockpit-tools 的 Windsurf 账号导出），Claude Code / Codex 在独立配置目录里走官方浏览器登录，Antigravity 使用应用内 Google OAuth，登录完成后直接加入账号列表。Codex 的 API 模式、以及没有本地 OAuth 登录的 Claude API-key 模式不会被当成可切换账号；配额卡片仍可显示其 API 模式状态。
- 账号支持加密导入导出和自动同步：导入先预览，账号新增、改名、备用凭证更新和删除可在设备间同步；密码可由系统记住，当前 Agent 登录保持不变。详见[账号备份与迁移](docs/account-backups.md)。
- Claude / Codex 历史压缩回放、确认应用本机配置、外部修改保护及跨重启撤销。估算不预测质量、订阅配额或实际账单。
- 默认关闭的 GitHub 身份验证 + 自建 API 同步；导入 v1/v2 历史，以内容寻址 v3 协议发布。
- 原生桌面窗口与托盘配额面板，中英双语 UI 并记住选择。CLI 人类可读输出目前仍为英文，CSV 列名固定英文。

- River Pilot（`--agent riverpilot`，兼容 `river-pilot` / `river_pilot`）：只读连接 `threads.sqlite` 的 `threads` 与 `events` 表，不读取登录凭证或应用配置。默认位置是 Windows `%LOCALAPPDATA%\river-pilot\threads.sqlite`、macOS `$HOME/Library/Application Support/river-pilot/threads.sqlite`、Linux `${XDG_DATA_HOME:-$HOME/.local/share}/river-pilot/threads.sqlite`；可设置 `RIVER_PILOT_HOME` 指定其数据目录（`$RIVER_PILOT_HOME/threads.sqlite`）。每个带用量的 `kind:call` 事件按完成时间生成一个 Turn（缺失时回退到开始时间），模型取 `routing.model`。River Pilot 的 `input_tokens` 已含缓存读取和写入、`output_tokens` 含推理 Token，导入时只拆分一次以避免重复累计。首字延迟与总耗时分别由 `startedAt`、`firstVisibleAt`、`completedAt` 计算，`responseId` 用于线程内去重；无用量或缺失开始时间的事件不生成 Turn，格式错误的 JSON 记录错误后继续读取。当前不读取 `archived_segments` 压缩归档段，因此超出实时事件列表的历史不在统计范围。

### 会话速度指标

会话详情与请求明细同时展示两种互补的输出速度。**生成 TPS** 按 `OutputTokens / (TotalTimeMs - TTFTMs) * 1000` 衡量持续流式生成速度，不含首字延迟；已有的突发响应/计时过滤以及缺少 TTFT 时长回复的下限估算保持不变。**端到端 TPS** 按 `OutputTokens / TotalTimeMs * 1000` 衡量用户感受到的完整响应吞吐，含首字延迟。会话汇总采用 Token 总量除以符合条件的总耗时，而非逐请求速度的平均值。

两种指标使用相同的导入后 `OutputTokens`：Agent 将推理输出计入其中时也一并统计，缓存读取/写入属于输入，不重复添加。突发响应和缺少 TTFT 的响应也有端到端 TPS；只有输出或总耗时缺失、非正数或非有限值时不显示。大于零的亚毫秒耗时受支持。计时范围取决于各导入器记录的模型响应耗时，不一定等于整段对话的实际墙上时间。

## 环境要求

- **Go 1.27.3+**。`go.mod` 固定 MyGo 精确版本，`go tool mygo` 与库版本一致。
- Windows 10/11、macOS 12+，或安装 GTK 3 的 Linux。Linux 托盘额外需要 `libayatana-appindicator3` 及支持 indicator 的桌面，使用托盘菜单打开面板，不支持与 Windows/macOS 相同的直接点击交互。
- 本机使用过至少一种受支持的 Agent，才有真实统计数据。

SQLite 通过纯 Go 的 [`github.com/ncruces/go-sqlite3`](https://github.com/ncruces/go-sqlite3) 编译进可执行文件，无需 C 编译器，也不需要任何原生动态库：单个 exe（或 `.app`）就是完整应用。

## 运行、验证与打包

```sh
go run .
go run . --cli --agent claude --days 30
go run . --cli --agent all --by-agent --since 2026-08-20 --until 2026-08-30 --format csv
go run . --cli --help

gofmt -l main.go internal
go vet ./...
go test -race ./...
CGO_ENABLED=0 go build ./...

# 原生打包，不需要 Bun/npm
go tool mygo build
go tool mygo build -platform darwin/arm64,windows/amd64
```

Windows PowerShell 应先执行 `$env:CGO_ENABLED = '0'`，再执行 `go build ./...`，不要直接使用上面的 shell 环境变量赋值语法。Race 检测需 Go 的 race 工具链/C 编译器；正式构建不需要。

输出位于 `build/<os>-<arch>/`。macOS 签名/DMG 必须在 macOS 执行；Windows 安装器需要 NSIS（MyGo 可获取），发布工作流分发只含 `devin-usage-metrics.exe` 的便携 ZIP。自动更新的安装/重启流程仍需原生平台实测后才能发布。

同步服务本来就是独立的 Go module，不改服务端协议：

```sh
(cd sync-server && go test -race ./... && go vet ./...)
```

## 数据与兼容

数据源位置基本与旧版一致：Claude 在 `~/.claude/projects`，Codex 在 `$CODEX_HOME`（默认 `~/.codex`），Step Code 在 `$STEPCODE_HOME/agent/sessions`（默认 `~/.stepcode/agent/sessions`），Antigravity 同时读取桌面端 `~/.gemini/antigravity/conversations` 与 CLI 的 `~/.gemini/antigravity-cli/conversations`，DeepSeek Harness 在 `$DSH_HOME/sessions`（默认 `~/.dsh/sessions`），其他默认路径见 [英文数据源表](README.md#data-sources)。支持 WorkBuddy/CodeBuddy 路径别名、Claude 子 Agent 归并和跨文件去重、Codex 累积用量去重、DeepSeek 多代 JSONL 选新与 zstd 压缩日志，以及只读 SQLite 导入。

Go 磁盘缓存与 Rust 快照分开，TTL 为 5 分钟；强制重新加载绕过缓存，进程内按文件/数据库签名复用解析结果。配置目录继续使用平台目录下的 `devin-usage-metrics/`：Linux `~/.config`、macOS `~/Library/Application Support`、Windows `%APPDATA%`。保留设备 ID、语言偏好、同步设置、加密登录及旧版压缩撤销记录。

## 隐私和网络

- 仅在开启同步后向用户配置的自建 API 发送本地历史，GitHub 仅用于身份验证。
- 实时配额访问对应供应商 API，OAuth 轮换可能写回 Agent 凭证；钥匙串发现需要明确授权。
- 账号切换默认关闭；开启后会在本机保存账号名称和 Agent 登录副本，切换会改写 Agent 自己的登录存储。Devin 切号会同时更新 CLI（`credentials.toml` 和 `config.json` 中的组织 ID）和桌面 IDE：重写加密的 `state.vscdb`，写入账号的会话令牌，并关闭再重新打开 IDE。携带 auth1 长期凭证的账号会先刷新会话令牌；仅有授权码或已保存会话令牌的账号无需 auth1 也能切换两端。添加 Devin 账号会访问 Devin 登录服务（令牌交换、身份查询，auth1 账号还包括 IDE 令牌注册）；仅网页 Cookie 的旧记录仍只用于配额查询，同一组织下的多个 Devin 账号互不覆盖。切换到登录已到期的 Codex 存档账号时，会先访问 OpenAI 续期该副本；若其 refresh token 已不被接受则拒绝切换，现有登录保持不变。Codex 应用或后台服务在运行时，切换会先说明将关闭或重启什么并征得同意，再关闭并重新打开应用，用 `codex app-server daemon restart` 重启后台服务。删除账号只删本应用的副本，不会撤销上游会话。
- 定价从 `models.opencode.ai` 与 Devin 文档刷新，缓存 24h，失败退避 1h。`DEVIN_USAGE_DISABLE_MODELS_FETCH=1` 关闭定价拉取；`DEVIN_USAGE_MODELS_URL` / `DEVIN_USAGE_MODELS_PATH` 可覆盖来源和缓存。
- 打包版本启动 10 秒后及每 4 小时检查一次 GitHub 更新并自动下载（`config.json` 中 `auto_check_updates: false` 可关闭），安装仍需用户确认；ZIP SHA-256 校验用于检测损坏，不代替发布者签名。
- 压缩建议只有明确应用/撤销才修改 Claude/Codex 设置，保留无关内容、拒绝覆盖检测到的外部修改；撤销记录不参与同步。应用后请开启新的 Agent 会话。

## 代码边界

`main.go` 选择 GUI/CLI；`internal/desktop/host.go` 独占窗口/托盘/生命周期，`app.go` 管理状态和后台事件。`internal/` 下按数据、定价、统计、CLI、配额、同步、压缩建议、更新器分包。`mygo.json` 管理打包，`sync-server/` 独立。`src/`、Cargo 文件和 Rust 测试目前仅用于迁移对照。

私有项目，暂未指定开源许可证。
