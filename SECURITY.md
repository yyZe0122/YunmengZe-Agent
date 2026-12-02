# Execution boundaries

`agent` mode executes tools with the current OS account's filesystem, process and network access. `read`, `write` and `edit` can use absolute paths outside the session workspace. Shell commands and MCP servers run with that access; the application has no approval prompts or capability grants. Use an externally managed account or sandbox when OS isolation is required.

`plan` blocks file writes, shell and MCP in both the tool list and the execution entry point. Child sessions inherit plan, explore children always use plan, and every child is a leaf. Plan saves conversations and summaries to the local session files and can contact providers and enabled web services. See [tool registry](internal/tools/registry.go).

In both modes, `glob` and `grep` use a directory handle rooted at the session workspace. Explicit paths must stay within that workspace and cannot traverse symbolic links or Windows junctions. Traversal skips links, junctions and special files and always prunes `.git`, `.cache` and `node_modules`. Control `.gitignore` filtering with `respect_gitignore`. See [workspace search](docs/wiki/tools.md#工作区搜索).

Disabled capabilities are omitted from the tool registry. The web switch governs built-in web tools and web child tasks. Shell and MCP networking follows OS permissions. See [configuration switches](docs/wiki/configuration.md).

Each tool call receives cancellation and a deadline. Shell cancellation terminates the process tree. Cancellation of an active MCP stdio call closes its pipes, terminates its process tree and waits for it to exit. The [tool reference](docs/wiki/tools.md) documents output and input limits.

`read` accepts regular files. The default scan records a write proof only after it validates all raw bytes as UTF-8 and reaches EOF within 8 MiB. Fast pages, including those for oversized files, preserve any existing proof. Each page fits the registry limit and a 16 KiB cap on serialized JSON.

The built-in `write` and `edit` tools recheck the raw bytes of existing files against a current-session proof or an explicit `expected_sha256`. When both are present, both must match. Proofs are kept in memory by the current Engine. A missing target with a proof causes a deletion conflict. A new `write` publishes exclusively, preserving a directory entry created first by a competing process. External editors and shell commands can still change existing files between the check and replacement.

Rules and skills are instruction text. Injection scanning and linked-file containment apply at their respective loading paths. Tool permissions are checked separately. Skill discovery bounds frontmatter reads to 1 MiB and scans the ID, name and description. Skill bodies and linked files also have a 1 MiB read limit. Suspicious phrases produce diagnostics, while invalid encoding and hidden control characters fail validation. Phrase scanning is not a security boundary. Remote pages and MCP responses are external task data.

Conversation messages and summaries are stored as plaintext under the configuration directory’s `sessions/`. Provider requests include the context assembled by the engine. TUI diagnostics are appended to `ymz.log` in the configuration directory. Treat the configuration directory, session files and diagnostic output as private.

Keep keys in environment variables, the configuration directory's `env`, or referenced files. Do not commit secrets or runtime data. Configuration and credential resolution results, including failures for unused models, are fixed at startup; restart after changing them. `ymz config validate` checks the main model and enabled-feature dependencies, reports other unavailable models without printing resolved credentials, and does not validate remote authentication. Review tool errors and logs before sharing them because external services can include their own diagnostic text.

To report a vulnerability, use GitHub's private vulnerability reporting for this repository when available. Include the affected version, OS, reproduction steps and expected boundary, with credentials and private conversation data removed.
