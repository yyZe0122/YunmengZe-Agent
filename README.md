# StarsCode

A text-based coding agent for your terminal, written in Go. Explore a codebase, edit files and run commands through an interactive UI or a scriptable CLI.

[简体中文](README.zh.md) · [Documentation](docs/wiki/README.md) · [Releases](https://github.com/yyZe0122/StarsCode/releases) · [Contributing](CONTRIBUTING.md)

## Features

- **Terminal workflow** — switch models, resume task trees, draft the next turn and answer questions without leaving the terminal.
- **Two execution modes** — inspect and plan with `plan`, or let `agent` edit files and execute commands.
- **Workspace search** — `glob` and `grep` respect `.gitignore` by default and report skipped entries and truncation.
- **Your choice of model** — connect OpenAI-compatible Chat Completions, Responses, Anthropic Messages or Gemini services, including compatible local endpoints.
- **Resumable turns** — Persistent TUI and CLI turns run in a local Core that starts on demand. Use the tree and run IDs to follow a turn from another terminal, or pass `--ephemeral` to keep the turn in memory until exit.
- **Optional capabilities** — load file-based skills and MCP servers, delegate child tasks and search the web. Each capability can be disabled in configuration.
- **One executable** — `starscode` runs on Windows, Linux and macOS; no separate service is needed.

Conversation storage is local. Model calls and enabled web and MCP tools use the services you configure.

## Installation

Prebuilt releases support Windows, Linux and macOS on amd64 and arm64. Go is only required when building from source.

**Windows — [Scoop](https://scoop.sh):**

```powershell
scoop bucket add starscode https://github.com/yyZe0122/scoop-bucket
scoop install starscode/starscode
```

**macOS — [Homebrew](https://brew.sh):**

```sh
brew install --cask yyZe0122/tap/starscode
```

**Linux / macOS — user installer:**

```sh
curl -fsSL https://raw.githubusercontent.com/yyZe0122/StarsCode/main/packaging/scripts/install-user.sh | sh
```

**Windows PowerShell — user installer without Scoop:**

```powershell
irm https://raw.githubusercontent.com/yyZe0122/StarsCode/main/packaging/scripts/install.ps1 | iex
```

The user installers download the selected release, verify SHA-256 and preserve existing files in the target configuration directory. Reopen your terminal after installation, then run `starscode version`.

You can also download an archive from [Releases](https://github.com/yyZe0122/StarsCode/releases), verify it against `checksums.txt`, and place `starscode` (`starscode.exe` on Windows) on your `PATH`.

<details>
<summary>Build from source</summary>

To build the current checkout, install **Go 1.26+** and clone the repository:

```sh
git clone https://github.com/yyZe0122/StarsCode.git
cd StarsCode
```

Linux / macOS:

```sh
make build
./bin/starscode version
```

Windows PowerShell:

```powershell
./scripts/dev.ps1 -Action build
./bin/starscode.exe version
```

</details>

See [installation](docs/wiki/installation.md) for updates, install locations and version selection. Before upgrading an existing installation, read the [migration instructions](docs/wiki/installation.md#从旧版迁移) and the version's release notes.

## Quick start

1. Run `starscode config validate` to create missing templates in `STARSCODE_HOME`, which defaults to `~/.starscode` (`$env:USERPROFILE\.starscode` on Windows).
2. Edit `agent.json` to select your provider and model, and add the API key to `env`. The generated example uses `deepseek1/deepseek-chat`. With that example, configuration validation reports a missing `DEEPSEEK1_API_KEY` until you set it.
3. Run `starscode config validate` to check local configuration, then start `starscode` from the project directory and enter a task. This check does not contact model services.

```sh
starscode
starscode --mode plan
starscode tui --mode plan
starscode --continue
starscode run --mode plan "Explain how this project is organized"
starscode run --continue "Continue the analysis"
starscode run --ephemeral --mode plan "Summarize the working tree"
starscode run --json "Summarize the changes in this workspace"
```

Use `starscode models` to list the configured main model, models configured for specific uses and provider catalog entries without requiring complete API credentials.

## Configuration

Persistent and ephemeral TUI and CLI modes use the same `STARSCODE_HOME` setting. `--config-dir` belongs to the internal `core serve` command. `agent.local.json` takes precedence over `agent.json`. Start from the [configuration example](configs/agent.json.example) to use another provider or model.

`provider.<id>` also accepts official coding agent declarations with `driver` (`codex`, `claude` or `acp`), `executable` and optional `env` entries for `LANG` and `LC_ALL`. ACP additionally uses `acp_profile` to select a verified product. The host derives a private authentication directory for each instance at `<config>/platform/v2/auth/<driver>/<id>/` and assembles a minimal subprocess environment from an allowlist. It loads `<config>/env` into a private lookup table and leaves the host process environment untouched. Official instance preparation rejects `--ephemeral`. [Official instances](docs/wiki/configuration.md#官方-agent-实例)

The production drivers are `native` (default), `codex`, `claude` and `acp`. For each Codex root or child invocation, Core starts a managed stdio app-server from the locally installed official `codex-cli 0.171.0` and binds it to an official thread. Codex requires persistent `agent` mode with file-write, shell and MCP permissions and declares `StrictPlan=false` and `HostTasks=true`. On open and resume, the driver verifies the full `workspaceWrite` sandbox policy, including workspace-only write access, `networkAccess=false` and temporary-directory exclusions. It also verifies the `untrusted` approval policy, the `user` reviewer, file-based credential storage, disabled built-in agents and the feature flags for MCP approvals and ordinary questions. [Codex app-server driver](docs/wiki/architecture.md#codex-app-server-驱动)

When a new Codex thread has `Task` permission, the driver registers the host `task` tool through `dynamicTools` and handles calls via `item/tool/call`. The original parent resumes a child by its StarsCode `task_id`. The Codex driver sends the committed official thread UUID in `thread/resume` and omits `dynamicTools`. Core rejects resumption if the thread registered `task` and the current invocation lacks `Task` permission. A thread created without the tool resumes without it. [Codex host tasks](docs/wiki/architecture.md#codex-宿主子任务)

Core runs the locally installed official Claude Code `2.1.332` over streaming stdio in persistent `agent` mode. The driver isolates authentication with `CLAUDE_CONFIG_DIR`, binds each root or child to an official session UUID and delivers the current rules on every invocation. With `Task` permission, it exposes `mcp__starscode__task` through SDK MCP. The original parent resumes the same child with its StarsCode `task_id`. [Claude Code CLI driver](docs/wiki/architecture.md#claude-code-官方-cli-驱动) · [Claude Code instance setup](docs/wiki/configuration.md#claude-code-实例)

On native Windows, the Claude driver enables one-time official approvals. Each approval authorizes the current tool call and grants no persistent permissions. Approved shell commands run with the current operating system user's permissions. Native Windows provides no OS-level filesystem or network sandbox. [Claude Code approvals](docs/wiki/architecture.md#claude-原生审批与提问)

Core runs ACP v1 over managed stdio for persistent `agent` root turns. Set `acp_profile` to `kimi-code` and use the official Kimi Code CLI `2.9.1` native executable for your platform. The driver checks its SHA-256, isolates authentication and verifies the selected model and `default` permission mode. The profile rejects nonempty StarsCode rules and supports resuming a verified rule-free session after Core restarts. [ACP driver](docs/wiki/architecture.md#acp-官方本机实例驱动) · [Kimi Code instance setup](docs/wiki/configuration.md#kimi-code-acp-实例)

StarsCode asks for one-time decisions on the permission requests Kimi Code sends for the active turn. Under Kimi Code's default policy, some read-only shell commands, qualifying `Write` and `Edit` calls in POSIX Git working trees, and the built-in `Agent` tool may run with direct approval from Kimi Code. StarsCode provides no additional OS-level sandbox for ACP. ACP roots cannot participate in handoffs or delegate host tasks. [ACP approvals](docs/wiki/architecture.md#acp-原生审批)

StarsCode resolves up to eight levels of `AGENTS.md` rules, first under `<config>` and then under `<workspace>/.starscode`. Within each scope, the default file comes first, followed by rules for the provider instance, full model reference and task role. Higher-priority named blocks replace earlier definitions. StarsCode computes a SHA-256 hash of the final rule text for each root or child invocation. [Runtime rules](docs/wiki/skills.md#运行规则)

Native models get a bounded list of skill IDs and descriptions and can load skill bodies on demand. The TUI's `/skills` catalog and `chat.commands` completion are specific to Native. Runtime rules and Native templates remain available when file skills are off. [Rules, skills and templates](docs/wiki/skills.md)

`chat.max_iterations` defaults to `0`, which leaves turns without a step limit. Values from `1` to `256` cap the logical model requests shared by a Native submission and its child tasks. Core requires unlimited steps for Codex, Claude and ACP invocations. The default active-time limit is 30 minutes. Core pauses the requesting task's active-time budget while it waits for a reply and to regain its execution slot. Native also stops after three consecutive identical tool batches or three repetitions of an alternating pair. [Chat settings](docs/wiki/configuration.md#chat)

The first root turn with recorded limits fixes `chat.task.max_depth` (default `5`, `0` for root only) and `chat.task.max_tree_nodes` (default `128` distinct nodes across turns, including the root) for the Core tree. Core checks these limits, ancestor permissions, remaining steps and active time, and inherited deadlines in one atomic admission. [Core task tree admission](docs/wiki/architecture.md#core-任务树准入)

`chat.task.max_concurrency` sets the number of execution slots shared by all workspaces and trees in a Core instance (default `2`, range `1`–`16`). A parent waiting for children yields its slot and rejoins the FIFO queue after they settle. Native, Codex and Claude can delegate to each other, so a single slot can run a tree such as `Native → Codex → Native`, `Native → Claude → Codex` or `Native → Claude → Native`. [Core task scheduling](docs/wiki/architecture.md#core-执行槽调度)

In persistent Core, a Native, Codex or Claude parent can pass `worktree: true` to its task tool to request a sibling checkout for a Native child. Core pins the parent workspace's Git repository and current commit at admission and creates a detached checkout at `<config>/platform/v2/worktrees/<tree_id>-<task_id>`. It registers the checkout only with the verified repository, including when repositories are nested, and rejects new allocations from managed worktrees. The isolated task and descendants sharing its directory use file tools within the checkout, excluding `.git`, with Shell and MCP disabled. Confirmed checkouts survive task completion, failure, cancellation and Core restarts. [Core worktrees](docs/wiki/architecture.md#core-同级-worktree)

Core cancellation cascades from a root or selected subtree to its active descendants. The affected calls share a three-second cleanup window from the first effective trigger for process termination, final writes and lease release. Session I/O lock waits respect that deadline. Healthy MCP connections can be reused when resuming a child task and close concurrently on shutdown. [Execution and cancellation](docs/wiki/architecture.md#错误与取消)

`internal/platform/proctree` manages interactive stdio through `StartInteractive`. Windows binds the suspended process to a Job Object with `KILL_ON_JOB_CLOSE` before resuming it. Unix uses `Setpgid` to create a process group and confirms group exit when `kill(-pgid, 0)` returns `ESRCH`. `ShutdownContext` requests graceful shutdown and follows the same shared deadline when given a Core cleanup context. Native Shell and stdio MCP use `Start`. [Managed subprocesses](docs/wiki/architecture.md#受管子进程启动与回收)

The following switches default to `true`, including when omitted. Set a switch to `false` to disable that capability. Existing sessions remain stored.

| Capability | Configuration key |
| --- | --- |
| File skills | `chat.skills.enabled` |
| Child tasks | `chat.task.enabled` |
| Web search, extraction and web child tasks | `chat.web.enabled` |
| MCP integrations | `mcp.enabled` |
| Automatic context compaction | `chat.compaction.enabled` |

The TUI's `/compact` only displays a reminder that compaction runs automatically. The Native session log stores the original transcript and publishes each summary with an anchor marking the last record it covers. [Context compaction](docs/wiki/architecture.md#上下文与压缩)

Core loads and caches its configuration snapshot on the first operation that resolves turn selection (including starting a turn or preparing a handoff). Missing credentials for the main model or an enabled capability block snapshot loading; other affected models report their resolution error when Core resolves them. Restart Core after changing a loaded configuration or its credentials. [Configuration](docs/wiki/configuration.md)

Declare custom task roles such as `reviewer` in the optional top-level `roles` array. Set model defaults by purpose under `models`. [Task roles](docs/wiki/configuration.md#任务角色)

## Working with the agent

| Native mode | Behavior |
| --- | --- |
| `agent` — default | Runs Native tools directly with your current OS account's access, including file changes and shell commands. |
| `plan` | Allows inspection, search and discussion. The tool registry blocks file changes, shell and MCP. |

`read` streams UTF-8 pages with a 16 KiB JSON cap. A default read scans files up to 8 MiB to record a full SHA-256. Use `page_only: true` for a fast page or start with `offset_bytes: 0` and follow `next_offset_bytes` to page through large files.

The built-in `write` and `edit` tools check existing files against a SHA-256 from the current session or an explicit `expected_sha256`. With either proof, a missing file or parent directory causes a deletion conflict. New files are created exclusively, preserving any directory entry that another process creates first. [File tools](docs/wiki/tools.md#文件命令与网页)

### Core TUI

`starscode`, `starscode [TUI flags]` and `starscode tui [flags]` all open the Core TUI and require terminal input and output. Start with a blank draft, use `--session T` to open a v2 tree in the current workspace by its 32-character lowercase hexadecimal ID, or use `--continue` to open the most recently active tree there. `--model` and `--mode` stage the next turn's selection. The first send from a blank draft creates a tree. Type `/` to browse built-in commands. [TUI flags and commands](docs/wiki/usage.md#tui-操作)

| Key or command | Action |
| --- | --- |
| `Ctrl+S` / `/sessions` / `/resume` | List and switch between workspace sessions |
| `Ctrl+L` / `/model` | Choose a backend and model for the next turn, including manual `provider/model` entry |
| `Tab` / `/mode` | Stage `agent` or `plan` for the next turn |
| `Ctrl+O` | Browse and expand root output blocks |
| `PgUp` / `PgDn` | Scroll root output. At the top, `PgUp` loads older pages. At the bottom, `PgDn` reloads evicted newer pages |
| `F5` | Browse the nested task tree |
| `F6` | Open approval and question cards. Use `←` / `→` to switch cards |
| `F7` | View handoff details for the displayed turn |

When opening a tree, the Core TUI shows the `root_view` excerpt of up to 8 KiB while subscribing to live output. If `root_history` is available, the first history page replaces the excerpt in place. If the capability is unavailable or the first read fails, the excerpt and any truncation notice stay visible and the live subscription continues.

You can page through committed root output with up to three history pages in memory. Evicting a page releases its source records and rendered lines. Loading pages preserves your scroll position and the expanded or collapsed state of output blocks. The view follows new output only when you are already at the bottom. The TUI paints streaming reply and thinking text incrementally on a 50 ms timer and finalizes the current reply segment as Markdown at `assistant_end`. [History and live output](docs/wiki/usage.md#历史与实时输出)

While a turn runs, text stays in the editor as a draft for that tree. Press Enter after the turn reaches a terminal state to send it. `/new` and session switching leave the current view while the running turn continues. On an idle tree, submitting a backend change or a change to an official instance or model opens the handoff confirmation panel. Press `e` in the preview to edit the summary. Supported handoffs are among Native, Codex and Claude. [Root turn handoff](docs/wiki/architecture.md#根轮交接与后端切换)

In a running view, Esc first closes any open panel or completion list. With those closed, press Esc to prompt for cancellation of the current turn, then press Esc or Enter to confirm. In persistent mode, `Ctrl+C`, `/quit` and a catchable terminal close detach without confirmation and leave the active turn running. After exiting the alternate screen, the TUI writes `starscode attach T R` and `starscode cancel T R` with the full IDs to stderr if it is writable and the current view has a known active turn. Run those commands with the same `STARSCODE_HOME`. [TUI exit and cancellation](docs/wiki/usage.md#退出与取消)

### CLI and ephemeral mode

For scripts, use `starscode run` and put flags before the task text. `--driver native|codex|claude|acp` selects the backend. `run` accepts the same v2 session targets as the TUI. `run --json` and `attach --json` emit one JSON event per line. [CLI usage](docs/wiki/usage.md#cli)

The start receipt prints the tree ID `T` and run ID `R` on stderr. Ctrl+C, SIGTERM or a closed output pipe detaches a persistent CLI. Use `starscode attach [--json] T R` to follow that turn again, or `starscode cancel T R` to request cancellation. The persistent CLI shows pending approvals and questions on stderr while it waits for another client to reply. [CLI and TUI usage](docs/wiki/usage.md)

`starscode tui --ephemeral` and `starscode run --ephemeral` each start a Native-only Core in the client process. Trees and conversations live in memory and are released on exit without writing runtime state or printing attach or cancel commands. The ephemeral TUI enables Native `ask_user` for root and child tasks. The ephemeral CLI leaves it disabled by default. `--ephemeral`, `--session` and `--continue` are mutually exclusive. `--mode` still controls workspace tool access. [Ephemeral sessions](docs/wiki/database.md#临时会话)

## Documentation

Double-click `docs/wiki/index.html` to read the wiki offline, or run `start-wiki.cmd` or `python scripts/serve_wiki.py` from the repository root to browse it locally.

- [Getting started](docs/wiki/installation.md) and [configuration](docs/wiki/configuration.md)
- [Tools](docs/wiki/tools.md), [rules and skills](docs/wiki/skills.md)
- [Architecture](docs/wiki/architecture.md), [provider adapters](docs/wiki/provider-protocols.md) and [session storage](docs/wiki/database.md)
- [Contributing](CONTRIBUTING.md) and [release process](docs/release.md)

The Core TUI negotiates IPC 1.7 with required `tree` and `root_view` capabilities. It requests `latest_root`, `list_roots`, `turn_selection`, `human_interactions`, `turn_handoff` and `root_history` as optional capabilities. `run`, `attach`, `cancel` and the ephemeral CLI use IPC 1.6 and require all five capabilities `tree`, `turn_selection`, `turn_rules`, `human_interactions` and `latest_root`. [Local IPC protocol](docs/wiki/architecture.md#本机-ipc-线协议) · [Current backlog](docs/backlog/current.md)

Persistent CLI and TUI sessions use trees under `platform/v2/trees/` and the Core's private Native store under `platform/v2/native-sessions/`. Use the TUI session picker to browse v2 roots. The legacy `starscode sessions` and `starscode sessions check` commands read v1 files under `sessions/`. [Session storage](docs/wiki/database.md)

Core supports local IPC 1.7, including bounded JSON frames, version negotiation, idempotent commands and resumable tree subscriptions. A connection that negotiates `turn_deadline` can set a server-side wall-clock deadline with the optional `start_turn.timeout_ms` (1–86,400,000 ms). `turn_rules` allows paged queries of committed rule summaries and delivery states. [Local IPC protocol](docs/wiki/architecture.md#本机-ipc-线协议)

Connections that negotiate `latest_root` can query the most recently active v2 root for an absolute workspace path. Core ranks matching trees by the timestamp of each tree's last committed event using read-only access to their log boundaries. [Latest root query](docs/wiki/architecture.md#最近根查询)

IPC 1.7 clients can independently negotiate `list_roots` to read up to 50 recently active v2 roots for a workspace. Each row contains a root ID and its last committed event time. The result includes `truncated` and `partial` flags. [Workspace root list](docs/wiki/architecture.md#工作区根列表查询)

Connections that negotiate IPC 1.7 and `root_view` can query a v2 root by workspace and tree ID. The response includes the committed run, effective binding, task states, pending interactions and up to 8 KiB of root reply text. Core confirms a cold tree before returning its head, so the client can subscribe directly from `head_seq`. [Root view query](docs/wiki/architecture.md#根线程首屏查询)

At an idle root-turn boundary, Core clients that negotiate `turn_handoff` and `turn_selection` can switch among Native, Codex and Claude within the same task tree. Use `prepare_handoff` to preview a draft or prepare edited text, confirm it in the next `start_turn.handoff`, and check delivery with `get_turn_handoff`. The target opens a fresh backend session. The root switches once `handoff.applied` commits. Core stores only handoff metadata, including SHA-256 digests, in the tree log. [Root turn handoff](docs/wiki/architecture.md#根轮交接与后端切换)

Core records Codex and Claude Code native approvals and questions, including Claude's `can_use_tool` and `AskUserQuestion`, in the M2.6 ledger. The same ledger handles ACP `session/request_permission` approvals and Native `ask_user` questions. Each `approval` or `question` carries the full `lineage` from the root to the requesting call. An interaction from a grandchild carries three lineage entries through the mixed tree. Codex approvals cover command execution, file changes and MCP tool calls that can be matched to the active turn. An `allow` decision authorizes only that operation. Clients that negotiate `human_interactions` on IPC 1.4 or later can take over a pending item with `get_interaction` and reply with `answer_approval` or `answer_question`. Core consumes each item atomically at most once. Once Core confirms the request, the calling task yields its slot and pauses its own active-time budget until it regains a slot to receive the reply. Running siblings keep counting active time, and server-side deadlines continue to run on wall time. [Core human interactions](docs/wiki/architecture.md#core-人工交互)

`internal/core` runs Native, Codex and Claude task trees and ACP root turns over local IPC. Core resolves the turn selection and checks the effective tool permissions before opening or resuming a backend session. It holds one run lease per tree and advances subscription cursors with committed tree events. The workspace Engine opens on demand. Persistent Core stores Native conversation history under `platform/v2/native-sessions/` and withdraws its endpoint after 60 seconds without activity. Core uses one three-second deadline for shutdown. [Core lifecycle](docs/wiki/architecture.md#core-生命周期)

The internal Windows IPC endpoint gives each user and canonical configuration directory a single named-pipe listener. Both sides check the peer's Windows process identity before exchanging frames. [Windows IPC endpoint](docs/wiki/architecture.md#windows-本机-ipc-端点)

The internal Linux and macOS IPC endpoint gives each effective user and canonical configuration directory a single Unix domain socket listener. Both sides verify the peer's effective UID before exchanging frames. [Linux and macOS IPC endpoint](docs/wiki/architecture.md#linux-与-macos-本机-ipc-端点)

The wiki describes the current checkout. For a packaged release, use the documentation at its matching Git tag.

## License

[Apache License 2.0](LICENSE).
