# Execution boundaries

Native `agent` mode executes tools directly with the current OS account's filesystem, process and network access. `read`, `write` and `edit` can use absolute paths outside the session workspace. Shell commands and MCP servers run with that access. Use an externally managed account or sandbox when OS isolation is required.

Native `plan` blocks file writes, shell and MCP in both the tool list and the execution entry point. Descendants inherit these restrictions, and explore tasks always use plan. Plan can contact providers and enabled web services. Persistent plan sessions save conversations and summaries locally. See [tool registry](internal/tools/registry.go).

In both modes, `glob` and `grep` use a directory handle rooted at the session workspace. Explicit paths must stay within that workspace and cannot traverse symbolic links or Windows junctions. Traversal skips links, junctions and special files and always prunes `.git`, `.cache` and `node_modules`. Control `.gitignore` filtering with `respect_gitignore`. See [workspace search](docs/wiki/tools.md#工作区搜索).

Disabled capabilities are omitted from the tool registry. The web switch governs built-in web tools and web child tasks. Shell and MCP networking follows OS permissions. See [configuration switches](docs/wiki/configuration.md).

Each tool call receives cancellation and a deadline. Shell and active MCP stdio teardown attempt to terminate and reap the managed process tree and report incomplete cleanup. A shell timeout applies to that call. Turn cancellation, active-time budget expiry or Engine shutdown stops new dispatch and starts one shared three-second grace period for process cleanup, partial output and tool-result saves, and lease release across the parent and all children. [Tool reference](docs/wiki/tools.md)

Session file I/O lock waits observe cancellation and deadlines. Appends recheck the context, lease and Store state after acquiring the lock. Each canceled operation still releases its turn lock. Recovery marks missing tail results as `outcome_unknown` and never replays the corresponding operations.

Healthy MCP connections are cached per session and server, including across child task continuation. Engine shutdown seals that cache and closes the connections concurrently. It closes the Store after all active writers have exited within the grace period and reports a teardown timeout if a writer remains. [Engine lifecycle](docs/wiki/architecture.md#错误与取消)

`read` accepts regular files. The default scan records a write proof only after it validates all raw bytes as UTF-8 and reaches EOF within 8 MiB. Fast pages, including those for oversized files, preserve any existing proof. Each page fits the registry limit and a 16 KiB cap on serialized JSON.

The built-in `write` and `edit` tools recheck the raw bytes of existing files against a current-session proof or an explicit `expected_sha256`. When both are present, both must match. Proofs are kept in memory by the current Engine. A missing target with a proof causes a deletion conflict. A new `write` publishes exclusively, preserving a directory entry created first by a competing process. External editors and shell commands can still change existing files between the check and replacement.

Rules and skills are instruction text. Injection scanning and linked-file containment apply at their respective loading paths. Tool permissions are checked separately. Skill discovery bounds frontmatter reads to 1 MiB and scans the ID, name and description. Skill bodies and linked files also have a 1 MiB read limit. Suspicious phrases produce diagnostics, while invalid encoding and hidden control characters fail validation. Phrase scanning is not a security boundary. Remote pages and MCP responses are external task data.

Persistent Core stores task-tree events under `<config>/platform/v2/trees/` and plaintext Native conversation messages and summaries under `<config>/platform/v2/native-sessions/`. Provider requests include the context assembled by the engine. Persistent TUI diagnostics are appended to `<config>/starscode.log`. Treat the configuration directory and diagnostic output as private, including any historical `<config>/sessions/` or `<config>/core.db` data.

Keep keys in environment variables, the configuration directory's `env`, or referenced files. Do not commit secrets or runtime data. Configuration and credential resolution results, including failures for unused models, are fixed at startup; restart after changing them. `starscode config validate` checks the main model and enabled-feature dependencies, reports other unavailable models without printing resolved credentials, and does not validate remote authentication. Review tool errors and logs before sharing them because external services can include their own diagnostic text.

To report a vulnerability, use GitHub's private vulnerability reporting for this repository when available. Include the affected version, OS, reproduction steps and expected boundary, with credentials and private conversation data removed.
