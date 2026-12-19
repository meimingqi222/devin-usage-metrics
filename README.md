# Agent Usage Metrics

**English** | [简体中文](README.zh-CN.md)

Local coding-agent analytics, now implemented in **Go + [MyGo native UI](https://github.com/egoist/mygo)**. No Rust compilation, WebView, JavaScript runtime, or cgo is required to build the desktop application.

> The Go implementation is a migration candidate, not a claim of proven Rust feature parity. The previous Rust sources were removed once the migration was declared complete; the historical implementation is preserved in git history and [migration status and limitations](docs/go-migration.md).

## Features

- Local history importers: Devin, Claude Code, Codex, Step Code, Antigravity, Grok Build, ZCode, OpenCode, pi-agent, omp, MimoCode, WorkBuddy / CodeBuddy, DimAgent, DeepSeek Harness, and River Pilot (`riverpilot`).
- Daily (15), weekly (12), and monthly (12) calendar buckets, stacked token charts, per-model distributions, recorded/API-equivalent costs, and device filtering.
- Latest 500 sessions, search, token totals, model resolution, timestamps, median TTFT, generation/end-to-end TPS and resume commands.
- Live quotas for Claude, Codex, Grok, Devin and Antigravity, including cached/stale results and rate-limit cooldowns. Keychain discovery requires opt-in.
- Optional account switching for Devin, Claude Code, Codex, Antigravity and Grok from the quota card or tray. It stores account names and sign-in copies locally only after opt-in; running sessions keep their account until restarted.
- Adding an account does not replace the current sign-in: Devin uses the official authorization-code page or Token/JSON import (including cockpit-tools Windsurf exports), Claude Code and Codex use their own browser login in an isolated config directory, and Antigravity uses in-app Google OAuth. Codex API-key mode, and Claude setups with only an API key and no local OAuth login, are not treated as switchable accounts; the quota card can still show the API mode.
- Password-encrypted account import/export and automatic account sync for additions, names, saved-credential updates and deletions. The system credential store can remember the sync password. Imports show a preview and current agent sign-ins stay unchanged; see [account backups and migration](docs/account-backups.md).
- Claude/Codex historical compaction analysis, explicit local apply, external-edit protection and durable undo. Estimates do not predict task quality or subscription billing.
- Opt-in, GitHub-authenticated self-hosted synchronization, v1/v2 imports and content-addressed v3 publication.
- Native desktop window and tray quota panel; English/Chinese UI with persisted preference. CLI human-readable output currently remains English; CSV columns are stable English identifiers.

- River Pilot (`--agent riverpilot`, with aliases `river-pilot` / `river_pilot`): connects read-only to the `threads` and `events` tables in `threads.sqlite`; it never reads sign-in credentials or application configuration. Default locations are Windows `%LOCALAPPDATA%\river-pilot\threads.sqlite`, macOS `$HOME/Library/Application Support/river-pilot/threads.sqlite`, and Linux `${XDG_DATA_HOME:-$HOME/.local/share}/river-pilot/threads.sqlite`. Set `RIVER_PILOT_HOME` to override its data directory (`$RIVER_PILOT_HOME/threads.sqlite`). Each usage-bearing `kind:call` event becomes a Turn at `completedAt` (or `startedAt` when completion is absent), using `routing.model`. River Pilot's `input_tokens` already includes cache reads/writes and `output_tokens` includes reasoning, so the importer separates these counters once instead of counting them twice. TTFT and total duration use `startedAt`, `firstVisibleAt`, and `completedAt`. `responseId` deduplicates calls within a thread; events without usage or a valid `startedAt` do not become Turns, and malformed JSON records an error without aborting other events. The compressed `archived_segments` encoding is not currently decoded, so history outside the live event list is not imported.

### Session speed metrics

Session details and their request tables show two complementary output-speed metrics. **Generation TPS** measures sustained streaming as `OutputTokens / (TotalTimeMs - TTFTMs) * 1000` and excludes first-token latency; its existing burst/timing checks and lower-bound fallback for long replies without TTFT are unchanged. **End-to-end TPS** measures user-perceived response throughput as `OutputTokens / TotalTimeMs * 1000`, including first-token latency. Session values use summed output divided by summed eligible time, not an average of per-request speeds.

Both metrics use the same imported `OutputTokens`, including reasoning output where the agent includes it; cache read/write tokens are inputs and are not added. End-to-end TPS also applies to bursts and responses without TTFT. It is omitted only when output or total duration is missing, non-positive, or non-finite; positive sub-millisecond durations are supported. Timing is limited to each importer's recorded model-response duration, not necessarily wall-clock time for an entire conversation.

## Requirements

- Go **1.27.3 or newer**. MyGo is pinned to an exact version in `go.mod`; the CLI tool uses the same version.
- Windows 10/11, macOS 12+, or Linux with GTK 3. Linux tray support additionally needs `libayatana-appindicator3` and a desktop with an indicator host. Linux uses a tray menu rather than direct tray-icon clicks.
- At least one supported agent's local history for real usage data.

SQLite is compiled into the executable through the pure-Go [`github.com/ncruces/go-sqlite3`](https://github.com/ncruces/go-sqlite3), so builds need no C compiler and no native library: the executable (or `.app`) is the whole app.

## Run, test and package

```sh
go run .
go run . --cli --agent claude --days 30
go run . --cli --agent all --by-agent --since 2026-08-20 --until 2026-08-30 --format csv
go run . --cli --help

gofmt -l main.go internal
go vet ./...
go test -race ./...
CGO_ENABLED=0 go build ./...

# Privacy gate: personal data is refused before it enters history
python scripts/privacy_scan.py --install   # pre-commit hook, once per clone
python scripts/privacy_scan.py --history   # what the CI job runs

# Native packaging; no Bun/npm needed
go tool mygo build
go tool mygo build -platform darwin/arm64,windows/amd64
```

Windows PowerShell: set `$env:CGO_ENABLED = '0'` before `go build ./...` instead of using shell-style environment assignment. Race tests need the Go race toolchain/C compiler; release builds do not.

Packaged apps appear in `build/<os>-<arch>/`. macOS signing/DMG creation must run on macOS. Windows installers require NSIS (MyGo can obtain it); the release workflow distributes a portable ZIP holding `devin-usage-metrics.exe`. Updater installation/restart still requires native-platform validation before release.

The sync server is a separate, existing Go module:

```sh
(cd sync-server && go test -race ./... && go vet ./...)
```

## Data sources

| Agent | Default history location |
| --- | --- |
| Devin | `~/.local/share/devin/{cli,cli-next}/sessions.db` (platform data directory on Windows) |
| Claude Code | `~/.claude/projects/**/*.jsonl` |
| Codex | `$CODEX_HOME/{sessions,archived_sessions}/**/*.jsonl`, default `~/.codex` |
| Step Code | `$STEPCODE_HOME/agent/sessions/**/*.jsonl`, default `~/.stepcode` |
| Antigravity | `~/.gemini/antigravity/conversations/*.db` (app) and `~/.gemini/antigravity-cli/conversations/*.db` (CLI) |
| Grok Build | `~/.grok/sessions/*/{summary.json,updates.jsonl}` |
| ZCode | `~/.zcode/cli/db/db.sqlite` |
| OpenCode | platform data directory `opencode/opencode.db`, including `opencode2` |
| pi-agent | `~/.pi/agent/sessions/**/*.jsonl` |
| omp | `~/.omp/agent/sessions/**/*.jsonl` |
| MimoCode | platform data directory `mimocode/mimocode.db` |
| WorkBuddy | `~/.{workbuddy,workbuddy-ai,codebuddy}/projects/**/*.jsonl`; `WORKBUDDY_CONFIG_DIR` / `CODEBUDDY_CONFIG_DIR` supported |
| DimAgent | `~/.dimcode-alpha/rust/dimcode.sqlite`, `~/.dimcode/rust/dimcode.sqlite`, `~/.dimcode/v2/dimcode.sqlite` |
| DeepSeek Harness | `$DSH_HOME/sessions/**/session*.jsonl(.zstd)`, default `~/.dsh` |

The Go disk cache has a five-minute TTL and is separate from Rust snapshots. Reload bypasses snapshots. Transcript/database signatures support in-process reuse. Reads never modify session databases.

## Configuration and privacy

Configuration stays in `devin-usage-metrics/` under the OS configuration directory: `~/.config` on Linux, `~/Library/Application Support` on macOS, `%APPDATA%` on Windows. Existing device identity, language preference, sync configuration, encrypted login and compaction undo records are reused.

- Local history is sent only to the configured self-hosted API while sync is enabled. GitHub is used for identity.
- Quota queries contact provider APIs and may rotate/write agent OAuth credentials. Keychain access is opt-in.
- Account switching for Devin, Claude Code, Codex, Antigravity and Grok is opt-in. Enabling it stores account names and copies of the agents' sign-ins locally; switching rewrites the agent's own sign-in store. Devin switching updates both the CLI (`credentials.toml` and the org ID in `config.json`) and the desktop IDE, whose encrypted `state.vscdb` is rewritten with the account's session token and the IDE is closed and reopened. An account that carries the long-lived auth1 credential refreshes its session token first; a saved session-token or authorization-code account switches both stores without auth1. Adding a Devin account contacts Devin's login services (token exchange, identity lookup, and for auth1 IDE token registration); web cookie-only records remain quota-only and accounts in one organization stay separate. Switching to a saved Codex account whose sign-in ran out contacts OpenAI to renew that copy first, and is refused, with the current sign-in left alone, when its refresh token is no longer accepted. While the Codex app or its background service is running, the switch says what it will stop and asks first, then closes and reopens the app and restarts the service with `codex app-server daemon restart`. Running sessions keep their account until restarted. Removing an account deletes only this app's copy and does not revoke anything upstream.
- Pricing catalogs refresh from `models.opencode.ai` and Devin documentation (24h TTL, 1h failure backoff). Set `DEVIN_USAGE_DISABLE_MODELS_FETCH=1` to disable catalog fetching; `DEVIN_USAGE_MODELS_URL` / `DEVIN_USAGE_MODELS_PATH` override its source/cache.
- Packaged builds check GitHub for updates 10 seconds after launch and every four hours and download them (set `auto_check_updates` to `false` in `config.json` to opt out); installing still needs user action. ZIP checksums detect corruption, not publisher authenticity.
- Only explicit compaction Apply/Undo changes Claude/Codex settings; unrelated fields are preserved, external edits refused, undo stays local. Start a new agent session afterwards.

## Layout

`main.go` selects native GUI or CLI. `internal/desktop/host.go` owns windows/tray/lifecycle; `app.go` owns state and event delivery. Other `internal/` packages own `data`, `model`, `pricing`, `analytics`, `cli`, `quota`, `syncclient`, `compaction`, and `updater`. `mygo.json` configures packaging. `sync-server/` remains independent. `src/`, Cargo manifests, and Rust tests are retained only for migration comparison.

Private project; no open-source license assigned.
