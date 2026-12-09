# StarsCode

A text-based coding agent for your terminal, written in Go. Explore a codebase, edit files and run commands through an interactive UI or a scriptable CLI.

[简体中文](README.zh.md) · [Documentation](docs/wiki/README.md) · [Releases](https://github.com/yyZe0122/StarsCode/releases) · [Contributing](CONTRIBUTING.md)

## Features

- **Terminal workflow** — switch models, resume conversations, steer an active turn and answer questions without leaving the terminal.
- **Two execution modes** — inspect and plan with `plan`, or let `agent` edit files and execute commands.
- **Workspace search** — `glob` and `grep` respect `.gitignore` by default and report skipped entries and truncation.
- **Your choice of model** — connect OpenAI-compatible Chat Completions, Responses, Anthropic Messages or Gemini services, including compatible local endpoints.
- **Resumable CLI turns** — Persistent turns run in a local Core that starts on demand. Use the tree and run IDs to follow a turn from another terminal, or pass `--ephemeral` to keep the turn in memory until exit.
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
./bin/starscode
```

Windows PowerShell:

```powershell
./scripts/dev.ps1 -Action build
./bin/starscode.exe
```

</details>

See [installation](docs/wiki/installation.md) for updates, install locations and version selection. Before upgrading an existing installation, read the [migration instructions](docs/wiki/installation.md#从旧版迁移) and the version's release notes.

## Quick start

1. Run `starscode` in an interactive terminal to create the configuration files in `~/.starscode` (`$env:USERPROFILE\.starscode` on Windows). For headless setup, run `starscode config validate`.
2. Edit `agent.json` to select your provider and model, and add the API key to the `env` file. The generated example uses `deepseek1/deepseek-chat` and `DEEPSEEK1_API_KEY`; the first launch reports a missing key until it is set.
3. Run `starscode config validate` to check local configuration, then start `starscode` from the project directory and enter a task. This check does not contact model services.

```sh
starscode
starscode --mode plan
starscode --continue
starscode run --mode plan "Explain how this project is organized"
starscode run --continue "Continue the analysis"
starscode run --ephemeral --mode plan "Summarize the working tree"
starscode run --json "Summarize the changes in this workspace"
```

Use `starscode models` to list the configured main model, models configured for specific uses and provider catalog entries without requiring complete API credentials.

## Configuration

`STARSCODE_HOME` changes the configuration directory. Run `starscode config validate` to initialize it before using either persistent or ephemeral CLI mode. `agent.local.json` takes precedence over `agent.json`. Start from the [configuration example](configs/agent.json.example) to use another provider or model.

`provider.<id>` also accepts official coding agent declarations with `driver` (`codex`, `claude` or `acp`), `executable` and optional `env` entries for `LANG` and `LC_ALL`. ACP additionally uses `acp_profile` to select a verified product. The host derives a private authentication directory for each instance at `<config>/platform/v2/auth/<driver>/<id>/` and assembles a minimal subprocess environment from an allowlist. It loads `<config>/env` into a private lookup table and leaves the host process environment untouched. Official instance preparation rejects `--ephemeral`. [Official instances](docs/wiki/configuration.md#官方-agent-实例)

The production drivers are `native` (default), `codex`, `claude` and `acp`. For each Codex root or child invocation, Core starts a managed stdio app-server from the locally installed official `codex-cli 0.171.0` and binds it to an official thread. Codex requires persistent `agent` mode with file-write, shell and MCP permissions and declares `StrictPlan=false` and `HostTasks=true`. On open and resume, the driver verifies the full `workspaceWrite` sandbox policy, including workspace-only write access, `networkAccess=false` and temporary-directory exclusions. It also verifies the `untrusted` approval policy, the `user` reviewer, file-based credential storage, disabled built-in agents and the feature flags for MCP approvals and ordinary questions. [Codex app-server driver](docs/wiki/architecture.md#codex-app-server-驱动)

When a new Codex thread has `Task` permission, the driver registers the host `task` tool through `dynamicTools` and handles calls via `item/tool/call`. The original parent resumes a child by its StarsCode `task_id`. The Codex driver sends the committed official thread UUID in `thread/resume` and omits `dynamicTools`. Core rejects resumption if the thread registered `task` and the current invocation lacks `Task` permission. A thread created without the tool resumes without it. [Codex host tasks](docs/wiki/architecture.md#codex-宿主子任务)

Core runs the locally installed official Claude Code `2.1.332` over streaming stdio in persistent `agent` mode. The driver isolates authentication with `CLAUDE_CONFIG_DIR`, binds each root or child to an official session UUID and delivers the current rules on every invocation. With `Task` permission, it exposes `mcp__starscode__task` through SDK MCP. The original parent resumes the same child with its StarsCode `task_id`. [Claude Code CLI driver](docs/wiki/architecture.md#claude-code-官方-cli-驱动) · [Claude Code instance setup](docs/wiki/configuration.md#claude-code-实例)

On native Windows, the Claude driver enables one-time official approvals. Each approval authorizes the current tool call and grants no persistent permissions. Approved shell commands run with the current operating system user's permissions. Native Windows provides no OS-level filesystem or network sandbox. [Claude Code approvals](docs/wiki/architecture.md#claude-原生审批与提问)

Core runs ACP v1 over managed stdio for persistent `agent` root turns. Set `acp_profile` to `kimi-code` and use the official Kimi Code CLI `2.9.1` native executable for your platform. The driver checks its SHA-256, isolates authentication and verifies the selected model and `default` permission mode. The profile rejects nonempty StarsCode rules and supports resuming a verified rule-free session after Core restarts. [ACP driver](docs/wiki/architecture.md#acp-官方本机实例驱动) · [Kimi Code instance setup](docs/wiki/configuration.md#kimi-code-acp-实例)

StarsCode asks for one-time decisions on the permission requests Kimi Code sends for the active turn. Under Kimi Code's default policy, some read-only shell commands, qualifying `Write` and `Edit` calls in POSIX Git working trees, and the built-in `Agent` tool may run with direct approval from Kimi Code. StarsCode provides no additional OS-level sandbox for ACP. ACP roots cannot participate in handoffs or delegate host tasks. [ACP approvals](docs/wiki/architecture.md#acp-原生审批)

StarsCode resolves up to eight levels of `AGENTS.md` rules, first under `<config>` and then under `<workspace>/.starscode`. Within each scope, the default file comes first, followed by rules for the provider instance, full model reference and task role. Higher-priority named blocks replace earlier definitions. StarsCode computes a SHA-256 hash of the final rule text for each root or child invocation. [Runtime rules](docs/wiki/skills.md#运行规则)

The model gets a bounded list of skill IDs and descriptions and can load skill bodies on demand. Runtime rules and `chat.commands` templates remain available when file skills are off. See [rules, skills and templates](docs/wiki/skills.md).

`chat.max_iterations` defaults to `0`, which leaves turns without a step limit. Values from `1` to `256` cap the logical model requests shared by a Native submission and its child tasks. Core requires unlimited steps for Codex, Claude and ACP invocations. The default active-time limit is 30 minutes. The in-process TUI pauses its shared time budget while a question is pending. Native also stops after three consecutive identical tool batches or three repetitions of an alternating pair. [Chat settings](docs/wiki/configuration.md#chat)

The first root turn with recorded limits fixes `chat.task.max_depth` (default `5`, `0` for root only) and `chat.task.max_tree_nodes` (default `128` distinct nodes across turns, including the root) for the Core tree. Core checks these limits, ancestor permissions, remaining steps and active time, and inherited deadlines in one atomic admission. [Core task tree admission](docs/wiki/architecture.md#core-任务树准入)

`chat.task.max_concurrency` sets the number of execution slots shared by all workspaces and trees in a Core instance (default `2`, range `1`–`16`). A parent waiting for children yields its slot and rejoins the FIFO queue after they settle. Native, Codex and Claude can delegate to each other, so a single slot can run a tree such as `Native → Codex → Native`, `Native → Claude → Codex` or `Native → Claude → Native`. The in-process TUI runs up to two independent leaf tasks concurrently. [Core task scheduling](docs/wiki/architecture.md#core-执行槽调度)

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

Manual `/compact [focus]` remains available when automatic compaction is off. The session log stores the original transcript and publishes each summary with an anchor marking the last record it covers. [Context compaction](docs/wiki/architecture.md#上下文与压缩)

Missing credential references block startup only for the main model or enabled capabilities. Other affected models appear unavailable and report the reason when selected. Configuration, resolved credentials and resolution errors are fixed at startup; restart after changing them. See [configuration](docs/wiki/configuration.md) for model defaults and enabled-feature dependencies.

Declare custom task roles such as `reviewer` in the optional top-level `roles` array. Set model defaults by purpose under `models`. [Task roles](docs/wiki/configuration.md#任务角色)

## Working with the agent

| Native mode | Behavior |
| --- | --- |
| `agent` — default | Runs Native tools directly with your current OS account's access, including file changes and shell commands. |
| `plan` | Allows inspection, search and discussion. The tool registry blocks file changes, shell and MCP. |

`read` streams UTF-8 pages with a 16 KiB JSON cap. A default read scans files up to 8 MiB to record a full SHA-256. Use `page_only: true` for a fast page or start with `offset_bytes: 0` and follow `next_offset_bytes` to page through large files.

The built-in `write` and `edit` tools check existing files against a SHA-256 from the current session or an explicit `expected_sha256`. With either proof, a missing file or parent directory causes a deletion conflict. New files are created exclusively, preserving any directory entry that another process creates first. [File tools](docs/wiki/tools.md#文件命令与网页)

In the terminal UI, press **Tab** to switch modes while idle, **Ctrl+L** to choose a model, and **Ctrl+S** to resume a session. **Enter** sends a message or queues steering during a run; **Esc** cancels the turn. `/help` lists commands.

The TUI requires terminal input and output. For scripts, use `starscode run` and put flags before the task text. `--driver native|codex|claude|acp` selects the backend. Use `--session T` with a 32-character lowercase hexadecimal v2 tree ID or `--continue` for the most recently active tree in the current workspace. `--json` emits one JSON event per line. [CLI usage](docs/wiki/usage.md#cli)

The start receipt prints the tree ID `T` and run ID `R` on stderr. Ctrl+C, SIGTERM or a closed output pipe detaches a persistent CLI. Use `starscode attach [--json] T R` to follow that turn again, or `starscode cancel T R` to request cancellation. The CLI shows pending approvals and questions on stderr while it waits for another client to reply. [CLI and TUI usage](docs/wiki/usage.md)

`starscode run --ephemeral` starts a Native-only Core in the CLI process. It keeps tree events and conversations in memory and closes on exit. The temporary TUI uses its own in-process memory store and skips TUI log files, including Bubble Tea diagnostics. `--mode` still controls tool access. [Execution boundaries](SECURITY.md)

## Documentation

Double-click `docs/wiki/index.html` to read the wiki offline, or run `start-wiki.cmd` or `python scripts/serve_wiki.py` from the repository root to browse it locally.

- [Getting started](docs/wiki/installation.md) and [configuration](docs/wiki/configuration.md)
- [Tools](docs/wiki/tools.md), [rules and skills](docs/wiki/skills.md)
- [Architecture](docs/wiki/architecture.md), [provider adapters](docs/wiki/provider-protocols.md) and [session storage](docs/wiki/database.md)
- [Contributing](CONTRIBUTING.md) and [release process](docs/release.md)

The CLI uses IPC 1.6 to discover or start a local Core and follow turns. The TUI still calls `agent.Engine` directly in-process. Optional capabilities use explicit composition and startup switches. Removing a capability from source also requires updating its configuration, prompts and UI entries. [Module boundaries](docs/wiki/architecture.md#模块边界与可选能力) · [Current backlog](docs/backlog/current.md)

The persistent CLI uses v2 trees under `platform/v2/trees/` and the Core's private Native store under `platform/v2/native-sessions/`. `starscode sessions` and `starscode sessions check` still read the TUI's v1 Store under `sessions/`. To attach to a v2 turn, use the two IDs from its start receipt. [Session storage](docs/wiki/database.md)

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
