# Antigravity telemetry

The `antigravity` target covers Antigravity App 2.0 (`desktop`), the standalone IDE (`ide`), and the `agy` CLI (`cli`). See [Antigravity commands](../plugins.md#antigravity) for setup and management.

## Shared hooks

All three clients share one `obs-agent-connector` entry in [Antigravity's hook configuration](https://antigravity.google/docs/hooks.md) at `~/.gemini/config/hooks.json`. Both tool hooks match every tool.

| Event | Response |
| --- | --- |
| `PreToolUse` | `{"decision":"allow"}` even when collection is disabled or fails |
| `PreInvocation`, `PostInvocation`, `PostToolUse`, `Stop` | `{}` |

The transcript path identifies the client. When the App and IDE share `~/.gemini/antigravity`, the connector checks process or environment markers to identify the IDE and defaults to `desktop`.

## Turns and transcripts

Invocation and tool hooks record timing and call IDs. At `Stop`, the connector reads the transcript at `transcriptPath` and exports only completed, failed, or cancelled turns. A `Stop` with `fullyIdle=false` defers normal completion until an idle `Stop` for the same execution. If cancellation interrupts a tool before `Stop`, the next invocation in that conversation can recover the turn.

### CLI transcript (`agy 1.5.27`, `transcript_full.jsonl`)

- **Prompts** start with explicit `USER_INPUT`. The connector extracts the text inside `<USER_REQUEST>` and ignores checkpoints and system messages.
- **Tokens** are counted per model call. Input is `input_tokens + cache_read_tokens`. The connector counts `output_tokens` once, including reasoning.
- **LLM messages** start with the user prompt. Each `PLANNER_RESPONSE` produces one LLM span whose output includes any text and all tool requests from that step. The next LLM span takes the matched results from that batch as input. Several consecutive tools can share one LLM call.
- **Tool calls** use hook IDs when available. The connector assigns fallback IDs only when planned calls and results align. The LLM span ends by the time the first tool starts, even if `PostInvocation` arrives later.
- **Command failures** include nonzero `run_command` exit codes even when the transcript reports `GENERIC:DONE`.
- **Skill spans** require a `read_file` call with one unambiguous absolute path to `SKILL.md`. Subagent calls appear as tool spans.

## Uploads and recovery

The connector derives four GTrace metric families from the exported spans. A failed job gets one retry, even if it timed out waiting for the transcript. If the retry fails, the connector discards the job.

The connector tracks trace and metric uploads separately. If the receiver accepts traces but the metrics upload fails, the connector retries only the saved metrics batch without rereading the transcript or resending traces.

## Configuration and removal

Runtime settings live in `~/.obs-agent-connector/antigravity/gtrace.json`. Enabling native export with `ANTIGRAVITY_OTEL_ENABLED` alongside the connector can duplicate traces.

| Setting | Behavior |
| --- | --- |
| `enabled` | Turns collection on or off. |
| `cancelRecovery` | Enables recovery of cancelled turns by default. |
| `captureContent` | Accepts `none`, `preview` (default), or `full`. |
| `maxChars` | Limits text after redaction in both capture modes. Defaults to 20,000 characters, up to 100,000. |
| `state_dir` or `stateDir` | `state_dir` takes precedence. Relative paths resolve from the configuration directory. |

By default, the connector stores state in `state/` beside `gtrace.json`. If you specify a directory, the connector uses a private `.obs-agent-connector-antigravity/` subdirectory there.

Updates preserve configuration. Removal deletes the named hook entry and keeps configuration and upload state. With `--purge-config`, removal also deletes the managed configuration, hook log, and adapter-owned state. A full uninstall clears the same files. With `--keep-config`, only the configuration remains.

## Verification matrix

| Platform or check | Result |
| --- | --- |
| Linux x86_64, `agy 1.5.27` | Live loopback passed. `owl` confirmed traces and all four metric families in Guance. |
| macOS Apple Silicon | Guance traces confirmed all three clients, including IDE attribution on the shared App path and long response capture. |
| Windows x86_64 | All three clients sent traces to Guance with manually corrected hook commands. Fresh installation remains unverified. |
| Linux ARM64, macOS Intel, Windows ARM64 | Cross-builds passed. Live clients remain unverified. |
| All three clients | Hook reload in a running session and automatic idle `Stop` delivery after background work remain unverified. |
