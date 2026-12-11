# Antigravity telemetry

## Agent and hook scope

The `antigravity` target covers Antigravity App 2.0, the standalone Antigravity IDE, and the `agy` CLI. They share the user-level `~/.gemini/config/hooks.json`, so one named registration covers all three surfaces. Discovery recognizes the corresponding Antigravity data directories, `agy` on PATH, and the shared hook file. A data directory can identify a profile even when the client executable is unavailable on PATH. [Antigravity hook documentation](https://antigravity.google/docs/hooks.md)

The installer registers `PreInvocation`, `PostInvocation`, `PreToolUse`, `PostToolUse`, and `Stop` under `obs-agent-connector`. The tool events use an all-tools matcher. `agy 1.5.27` requires `PreToolUse` to return `{"decision":"allow"}`. The connector returns that decision even when disabled or unable to process the event. The other four hooks return `{}`. On Windows, use a connector path without percent signs or exclamation marks because `cmd.exe` can expand those characters inside quotes.

## Collection architecture

The adapter uses Architecture C, a bounded hook journal with transcript replay. Invocation and tool hooks record timestamps and correlation fields. On `Stop`, a detached worker waits briefly for the transcript to settle, then reads the latest records for the terminal turn. An explicit `fullyIdle=false` defers normal completion until an idle Stop arrives for that turn's current execution. Another terminal turn in the same conversation can still upload. Older clients can omit `fullyIdle`. Cancellation and errors use their own terminal evidence. A bounded recovery attempt can collect a cancelled turn when the next invocation begins. The adapter derives the four standard GTrace metrics from the same spans it exports over OTLP. Separate trace and metric checkpoints allow a worker to retry metrics after the corresponding traces were accepted.

In `agy 1.5.27`, Antigravity fires `PostInvocation` after tool calls finish. When a model invokes tools, the earliest observed tool start bounds the LLM span. A final invocation without tool calls ends at `PostInvocation` when that event is available.

A LoongSuite-style polling daemon can inspect Antigravity's local data stores independently of hooks. The shared hook registration already supplies the transcript locator and the tool IDs needed to correlate steps. This implementation uses those events to start short-lived workers and needs no SQLite reader, CGO dependency, or persistent process.

## CLI transcript observations

Observations from `agy 1.5.27` established the following behavior. The hooks' `transcriptPath` points to `transcript_full.jsonl`.

| Field or record | Adapter interpretation |
| --- | --- |
| `input_tokens` and `cache_read_tokens` | `input_tokens` excludes cached reads. The exported input token count adds `cache_read_tokens`. |
| `output_tokens` | The value is the call's total output count, including reasoning output. It is counted once for that call. |
| `tool_calls[]` | Observed transcript tool calls lacked IDs. The adapter prefers hook IDs and uses deterministic fallback IDs only when planner calls and result steps align. |
| `USER_INPUT.content` | The CLI wraps explicit prompts in `<USER_REQUEST>` and appends client metadata. The adapter uses the inner request for prompt matching and capture. |
| `CHECKPOINT` and `SYSTEM_MESSAGE` | These records do not produce user turns or per-call token usage. Turns begin with explicit user input. |
| `run_command` | The CLI can record a nonzero shell exit as `GENERIC:DONE` without a hook error. The adapter checks the structured exit code when present and otherwise parses the exit status from the generated result header, before command output. |
| Mid-tool timeout | The CLI can end with `GENERIC:CANCELED` and skip `PostToolUse`, `PostInvocation`, and `Stop`. The adapter can recover the cancelled turn on the next invocation in the same conversation. A later completed planner response keeps a turn completed. |
| Skill reads | A `read_file` call can produce a skill span when its argument identifies a single absolute, unambiguous `SKILL.md` path. The adapter does not infer skills from commands or text mentions. |

The `antigravity-cli` and `antigravity-ide` transcript path segments identify `cli` and `ide` directly. On macOS, the IDE can also launch `agy --hub --app_data_dir=antigravity` and share `~/.gemini/antigravity` with the desktop app. For this shared root, the synchronous hook checks a bounded parent-process chain before the worker detaches. It checks selected IDE environment markers if the process tree is inconclusive and defaults to `desktop` when no marker identifies the IDE. Windows uses the environment markers. The journal and worker queue retain only the surface label from this check. Replay uses the turn's recorded label, including when recovering a cancelled turn. Unrecognized transcript roots omit the attribute.

## Configuration and limits

Runtime configuration lives at `~/.obs-agent-connector/antigravity/gtrace.json`. Set `captureContent` to `none`, `preview`, or `full`. The `maxChars` setting limits exported text after redaction in both `preview` and `full` modes. The default is 20,000 characters and the maximum is 100,000. The adapter protects captured content before writing journal records or exporting it. The journal and queue have file and age limits. Delayed or incomplete transcript writes can defer collection. A retry can reuse saved metrics within the retention window. Ambiguous tool correlations and unfinished turns are omitted. The adapter gives subagent calls tool spans and does not infer cross-trace parentage between independent sessions.

Updates preserve the runtime configuration. Default removal keeps configuration and upload state and clears the connector's named hook entry. Add `--purge-config` to remove the managed configuration, hook log, and adapter-owned state. The purge checks both the default state location and the configured location. `state_dir` takes precedence over `stateDir` when both are set. Relative paths resolve from the directory containing `gtrace.json`, and a leading `~/` resolves from the user home. Purge preserves unrelated files in shared state directories. Full `uninstall` also cleans the hook, log, and state. `uninstall --keep-config` retains the configuration.

Native Antigravity OpenTelemetry uses `ANTIGRAVITY_OTEL_*` settings. Enabling it alongside the connector may produce overlapping traces. `obs-agent-connector status antigravity` checks `ANTIGRAVITY_OTEL_ENABLED` locally and reports the potential overlap without reading exporter credentials.

Fresh Linux CLI processes loaded workspace hooks during live verification. Minimum supported App and IDE versions and `Stop` delivery on other cancellation paths remain unverified. Native delivery of a follow-up idle Stop after background work finishes also remains unverified across App, IDE, and CLI. When a client does not pick up changed hooks, start a new session or restart it. Older clients that do not load the shared hooks cannot collect through this adapter.

## Verification matrix

| Surface or platform | Verification |
| --- | --- |
| Linux x86_64, `agy 1.5.27` | Live loopback end-to-end and Guance cloud verification passed. `owl` confirmed traces in `AM::agent_trace` and all four GTrace metric families in `M::agent_runtime`. |
| macOS Apple Silicon (ARM64) | Live verification in Guance passed for Antigravity App 2.0 (`desktop`), Antigravity IDE (`ide`), and `agy` (`cli`). It confirmed IDE attribution on the shared `~/.gemini/antigravity` root and complete capture of a multi-hundred-character response. |
| Windows x86_64 | Live hook execution and Guance trace ingestion passed for Antigravity App (`desktop`), IDE (`ide`), and CLI (`cli`) after correcting the hook command to `"<exe>" hook antigravity <Event>`. A fresh end-to-end Windows installer check is pending for `v0.1.36-rc4`. |
| Linux ARM64, macOS Intel (x86_64), and Windows ARM64 | Cross-builds verified. Live client behavior is unverified. |
| Hook reload in an already-running session | Unverified. |
