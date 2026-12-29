# Devin telemetry

The `devin` integration covers the official Devin CLI and [Devin Local in Devin Desktop](https://docs.devin.ai/desktop/devin-local/overview). Both clients use the same local harness and [user configuration](https://docs.devin.ai/desktop/devin-local/customizations). One installation serves both. The connector does not register for Devin Cloud, remote sessions, legacy Cascade or unofficial tools named Devin.

## Installation and settings

Use [the Devin commands](../plugins.md#devin) after configuring the connector endpoint and token. Installation flags take precedence over connector defaults. Discovery tries `DEVIN_BINARY`, `DEVIN_CLI_PATH`, the executable on `PATH`, standard user installation paths and the harness bundled under `resources/app/extensions/windsurf/devin/bin`. For a custom location, point `DEVIN_BINARY` at the absolute path of the CLI executable, including the bundled one for a Desktop-only installation.

The version probe expects the official build format, for example `devin 3000.18.2 (b22fc24837bd)`. The supported 3000 series starts at 3000.5.20 for the terminal hook fields. A data directory alone does not establish compatibility. The version probe distinguishes known same-name tools and provides no signature verification.

| File | Purpose |
| --- | --- |
| `$XDG_CONFIG_HOME/devin/config.json` on Linux and macOS, default `~/.config/devin/config.json` | User hooks shared by the CLI and Devin Local |
| `%APPDATA%\devin\config.json` on Windows | User hooks |
| `~/.obs-agent-connector/devin/gtrace.json` | Upload settings, resource attributes, content limits and enabled switch |
| `~/.obs-agent-connector/devin/gtrace-hooks.json` | Diagnostic events with short session hashes |
| `~/.obs-agent-connector/devin/state/devin.db` | Private journal, pending batches and delivery receipts |

The installer merges command handlers into the existing JSONC document. It leaves unrelated commands, project configuration and Claude settings in place. It rejects invalid documents and checks for concurrent edits before replacing files. Close the client and retry if its settings changed. Start a new CLI session or restart Desktop after installing, updating or removing hooks. Use `/hooks` to check that client policy allows them. The connector avoids processing a Devin import of its Claude hook when the event has Devin's project environment and lacks a Claude transcript.

## Client attribution

The resource has `agent_runtime=devin`. Only the `invoke_agent` root can have `devin_surface`. The connector checks the native process chain while the hook is running. It may skip one hook shell, or up to two on Windows for nested Git Bash or a command interpreter invoking PowerShell. It never skips a shell between the harness and its launcher. It does not read other processes' arguments or environment.

| Value | Evidence |
| --- | --- |
| `cli` | The local ACP subprocess and its direct launcher run the same Devin executable. Linux checks that the launcher holds the other ends of both standard I/O pipes. A bounded scan can leave attribution unknown if the launcher has many open descriptors or access is restricted. macOS checks for two pipes via `lsof`. Windows checks one-way pipes tied to the direct launcher, with an additional check for a pending console read described below. |
| `desktop` | The bundled harness runs directly under its matching extension host in the same installation. When the extension signature is required or present, the host PID must match `WINDSURF_EXT_HOST_PID` and both `ACP_BACKEND` and `WINDSURF_IDE_TYPE` must be `windsurf`. |
| Absent | Missing access to process evidence, shared daemon without a verifiable launcher, incompatible client layouts, conflicting signals or unknown origin |

On Windows the connector follows live, direct parent IDs and compares absolute local image paths without regard to case. It rejects cycles, reused IDs with newer creation times and missing timestamps. If two processes share a clock tick, the kernel process sequence must confirm their order. When that information is unavailable the link remains unverified. An unavailable or exiting ancestor cannot establish a new surface and does not by itself erase a surface proved by an earlier hook. Conflicting evidence still clears the surface for the whole turn.

A direct pair of `Devin.exe` and `resources\app\extensions\windsurf\devin\bin\devin.exe` under the same directory is evidence of Desktop even if all three extension variables are absent. Partial or conflicting signatures still block attribution. This layout was checked in the official 3.18.13 Windows archives.

For a matching Windows CLI pair only, the connector checks a snapshot of at most 4,096 harness handles. The inheritance flag controls propagation to future children and can be clear by the time a hook runs. The connector identifies file handles using a local pipe and requests only existing metadata rights, plus synchronization access for a console input check. It never requests pipe data access or reads pipe names, contents, process memory or command lines.

Windows normally requires a read-only pipe and a write-only pipe with the launcher identified by the OS on each. A synchronous read can block the endpoint query. When the harness and launcher share a nonzero console host, a zero-time wait can identify a non-signaled read pipe. This alternative also requires two distinct, unaliased write pipes on which **both** endpoint PIDs identify the direct launcher. It does not establish the input peer. A non-signaled handle, two aliases of one output or a shared console alone cannot qualify.

The pipe check has a 100 ms budget. Up to four workers check independent candidates so one pending operation cannot block the entire scan. A hook process allows at most two scans in flight. A blocked OS request may outlive the wait and hold its private handles until it returns or the hook process exits. The connector does not cancel client I/O. If neither check succeeds, the origin remains unknown.

A shared daemon can have the same executable and parent as an interactive client. A separate ACP client can supply a client name. The same backend label appears in ordinary local sessions. These signals alone do not qualify. An integrated terminal, inherited IDE environment, working directory, installation state, prompt text and startup or resume events cannot establish the surface.

For a dedicated new launch where the client cannot be identified, an operator can supply `OBS_DEVIN_SURFACE=cli` or `desktop` together with a separate absolute `DEVIN_SESSIONS_DIR`. For example, the following Unix command leaves the existing session directory untouched.

```bash
DEVIN_SESSIONS_DIR="$HOME/.local/share/devin-isolated-cli" OBS_DEVIN_SURFACE=cli devin
```

Use a different new directory for each client and scope the variables to the launch. Avoid setting them in a shell profile or sharing a daemon. An explicit value is an operator assertion. The connector checks for an absolute path and rejects conflicting evidence. It cannot prove directory isolation. Keep the ordinary settings when resuming existing sessions.

An isolated `OBS_DEVIN_SURFACE=desktop` launch can supply the missing origin when the process is inaccessible or the editor uses a custom installation layout. If any of the three Desktop variables above are present, all three must be present and consistent. The host PID must be positive and match the direct parent whenever visible. Conflicting client evidence, an unrelated visible launcher or an inherited partial signature leaves the field absent. A CLI launched from an integrated terminal cannot establish Desktop attribution through inherited variables alone.

## Turn and delivery rules

The [hook contract](https://docs.devin.ai/cli/extensibility/hooks/overview) supplies session and prompt identities. The connector registers `UserPromptSubmit`, `PreToolUse`, `PermissionRequest`, `PostToolUse`, `Stop` and `SessionEnd`. Handlers return silently, including on errors. A permission request records that approval was requested and never provides a decision. A missing Post event leaves the result unknown unless a committed result supplies the outcome.

A detached worker reads a bounded selection of committed rows in a read-only SQLite transaction. It checks `sessions` and `message_nodes`, follows the message branch, and associates tool requests and results within their model call. The default database is `$XDG_DATA_HOME/devin/cli/sessions.db` (normally `~/.local/share/devin/cli/sessions.db`) or `%APPDATA%\devin\cli\sessions.db` on Windows. An absolute `DEVIN_SESSIONS_DIR` replaces the root above `cli`. The connector never edits native session records.

If the store is missing, uses the files backend or has an unsupported schema, a submitted prompt and a terminal Stop with an answer can support a reduced trace. With `DEVIN_SESSION_STORE=files` or other hook-only collection, a `PreToolUse` without a matching `PostToolUse` leaves the turn pending. This can happen on a failed file read. If the missing evidence never arrives, the entire turn produces no trace or metrics. Pending records become eligible for cleanup after 24 hours of inactivity when a subsequent hook runs. With committed database evidence, the worker can instead recover a tool result or complete a confirmed answer while omitting an unproven execution. Session end alone cannot prove completion. Missing model calls and token values stay absent. Only explicitly attributable usage is attached to the corresponding model call. Replay, resume and compaction can repeat rows, so the collector uses stable identities and suppresses ambiguous turns.

**Cached calls.** A local macOS check found the following relationship in 28 of 28 message records. This observation can vary by client version. The connector checks each new record independently.

```text
context_input_tokens = input_tokens + cache_read_tokens + cache_creation_tokens
```

When the equation holds within one `metadata.metrics` record, the collector reports `context_input_tokens` once as `gen_ai.usage.input_tokens`, the input point of `gen_ai.client.token.usage` and `gtrace.usage.input`. For example, 235 uncached tokens and 38,400 cache reads give 38,635 input tokens. Cache reads and writes remain separate trace details. The total adds only the full input and output.

An explicit zero uncached count can describe a fully cached call. A missing input cannot. Devin can omit `cache_read_tokens` or `cache_creation_tokens` or set either to JSON `null`. Each omitted or null component contributes zero to the equation and produces no cache attribute. For cached calls, the remaining values must still explain the explicit context. Older uncached records without a context field still use `input_tokens`.

A null input, output or context count remains unknown. Counters must be nonnegative whole numbers within the exact integer range through 2^53 − 1. Missing, invalid or contradictory evidence for a cached input leaves input and total absent. Available output still contributes to the output metric. Totals require both counts and a sum within the same safe range. Only positive token counts produce metric points.

Repeated rows can finalize output independently. The collector never assembles an input equation across rows. A partial update cannot replace a verified input. Conflicting verified snapshots for the same request suppress input and cache details. Previously frozen batches retain their original usage on retry.

**Operation timing.** The local message store provides a creation time for a model response. It does not establish when the model request began. The connector uses a 1 ms interval marked `devin.synthetic_duration=true` to order these spans. A tool without reliable timing also gets this marker, and a skill inherits its tool's interval and marker. The connector excludes marked spans from `gen_ai.agent.operation.duration`. Measured durations, including a measured 1 ms interval, remain eligible. Operation counts, workflow duration and supported token points remain available. A turn with no measured operations has no operation duration points. Time between tools can include scheduling and local work.

The [Devin CLI OpenTelemetry reference](https://docs.devin.ai/cli/reference/otel) lists `duration_ms` on `api_request` events and an optional request ID. The connector does not subscribe to those logs or change the client's telemetry settings.

The worker derives `gen_ai.workflow.duration`, `gen_ai.client.token.usage`, `gen_ai.agent.operation.count` and `gen_ai.agent.operation.duration` from the same span batch when the source provides the necessary evidence. It uploads gzip-compressed OTLP Protobuf over HTTP. GTrace defaults to `/v1/write/otel-llm` and `/v1/write/otel-metrics`. Trace and metric receipts are separate. A later hook can retry a pending signal. Check for overlapping metrics if [native OpenTelemetry](https://docs.devin.ai/cli/reference/otel) is also enabled.

### Local queue recovery

The timing and token rules apply when a new batch is built. Retries preserve the previously prepared signals and skip confirmed ones. Older pending batches can still contain placeholder durations and output-only totals. Existing privacy checks still apply.

Only the connector's private `devin.db` uses the connector's WAL settings. Opening an older queue switches it to WAL in place. Hooks allow up to two seconds for local lock retries and return silently if that budget runs out. Check for `hook journal unavailable` with `sqlite_busy` in the hook log. An event that never reached the journal may be lost.

After a successful HTTP response, the worker creates an empty `.ack` file for that exact signal and retries the local receipt for up to five seconds. A `receipt pending` event leaves the five-minute lease in place. After expiry, a later hook can start a worker that consumes the marker and continues with any unsent signal. Keep the queue, its WAL side files and receipt markers together. Removing the integration discards this recovery state.

Delivery can still repeat if the receiver accepts a request but the client loses the response, exits before recording success, or loses both local records. No background timer guarantees recovery without another hook. A crash after a database commit can leave an unused empty marker until removal.

## Privacy and troubleshooting

The optional installation labels `user_id` and `user_name` remain independent of the content capture mode. Devin omits a label if the active user input policy suppresses it or changes its value, including when the optional `credential-jwt` rule matches. Pending requests are checked again before transmission. Use non-sensitive aliases even when filtering is enabled.

The default capture mode is `preview` with a 20,000-character limit per value. Use `--capture-content none` to suppress message and tool content. Use `full` only when the content is appropriate for the destination. Connector privacy rules and credential filtering apply before storage and clipping. Preview lengths count Unicode characters after filtering. A dropped preview has no length attribute. The journal can contain filtered content and should be protected like the upload configuration.

Check `status devin` for the enabled flag, paths and registered handlers. A disabled hook writes no journal or diagnostic events. For enabled collection, check the hook log for `hook invoked`, `parsed transcript`, `uploaded spans`, `uploaded metrics` and `turn uploaded`. If a turn stays pending, check client restart, hook policy, terminal evidence and session-store access. Run `update devin --no-config` after moving the connector. This refreshes the hook paths while keeping the runtime configuration byte-for-byte.

## Validation limits

Linux amd64 offline testing with CLI 3000.18.2 verified registration, synthetic ACP session events and the daemon counterexample. Desktop 3.18.2 launcher evidence comes from inspecting its Linux bundle. Synthetic process fixtures and OTLP loopback covered both surface values and the absent case. Windows amd64 command quoting was exercised under Wine. Linux, macOS and Windows amd64 and arm64 builds passed with CGO disabled.

Earlier macOS candidates produced traces and metrics for both the CLI and Devin Local. A follow-up check confirmed that synthetic model intervals were excluded from operation duration. All observed model calls had cache reads. Windows amd64 RC3 delivered input tokens for both clients with a null cache creation field, but the surface was absent. On native Windows amd64, CLI 3000.18.2 and Devin Local in Desktop 3.18.2 each read a test file through two Git Bash processes. The outgoing OTLP batches carried `cli` and `desktop` respectively on the root only. Each had five spans and nine metric points, with cached usage matching the two distinct model requests in the local store. Uncached calls and other client versions remain unverified. Process evidence depends on client versions and operating system permissions. Treat missing attribution as unknown.
