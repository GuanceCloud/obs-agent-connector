# GitHub Copilot Telemetry

## Scope

The `copilot-cli` target covers GitHub Copilot CLI. The independent `copilot-vscode` target covers the new VS Code Copilot Harness using Agent Host. Each target has separate configuration, upload credentials, Agent identity, enabled state and ownership. The old Local harness, Microsoft consumer Copilot, other Harness providers, remote extension hosts and cloud jobs are outside this automatic setup.

Copilot support is available in testing prereleases, including [v0.1.38-copilot-rc3](../releases/v0.1.38-copilot-rc3.md). This guide describes the current source checkout, which can include changes after that prerelease. Native Copilot OpenTelemetry is the sole business-data source. No collection Hook, session-history reader, native JSONL reader or private receiver is installed.

## Install and activate

The CLI target requires GitHub Copilot CLI **1.0.117 or later**. The VS Code target requires **VS Code 1.148.0 or later with the new Copilot Harness** and a compatible native runtime.

```bash
obs-agent-connector install copilot-cli
obs-agent-connector install copilot-vscode
```

Use connector defaults or provide `--endpoint` and `--x-token` for the GTrace upload destination. These cloud settings are separate from the shared receiver's local HTTPS address and ingress token. Installation does not install Copilot, sign in, choose a model or invoke a model.

Install only the target you need, or install both to use the same public receiver process and port. Installation of one target does not change the other.

If initial receiver startup reports that `127.0.0.1:14318` is already in use,
check the owner with the [operating-system listener commands](../receiver.md#listener-conflicts).
Choose a free port and retry installation:

```bash
obs-agent-connector receiver configure --listen 127.0.0.1:24318 --enabled=false
obs-agent-connector install copilot-cli
```

`24318` is only an example. This saves the listener without adding manual receiver
demand; installation of an enabled consumer starts the service automatically.
For the Harness, retry `install copilot-vscode` instead. The configured port is
saved and reused; the connector does not select a replacement automatically.

For `copilot-cli`, close old terminals and open a new terminal, then use the normal command:

```bash
copilot
```

A marked bash/zsh or standard PowerShell profile block defines a launch function. Loading the profile does not export OTel variables or load the private activation document into the Shell. The function calls the connector's internal launcher, which constructs the selected child process environment. It is a launch wrapper; direct executable paths, renamed commands, custom launchers and shells that skip profiles can bypass it. Existing customer functions, aliases, symlinked profiles and edited managed blocks are not overwritten. An absolute `ZDOTDIR` is respected.

The selected CLI path is recorded at installation. `COPILOT_BINARY` can explicitly select a renamed CLI when running installation. Startup compares the executable's SHA256 with the recorded digest before injecting settings. A changed executable starts with its original inherited environment and a warning; run `update copilot-cli` to refresh the generated activation metadata. The digest detects changes to the selected file; it is not a vendor-signature or package-provenance verification.

For `copilot-vscode`, fully quit and restart VS Code, then select Copilot. Installation sets the Copilot-specific `chat.agentHost.copilot.runtimePath` to a connector-owned runtime shim and applies the title default described below. That shim starts the separately recorded native SDK `copilot-runtime`; it does not start the terminal CLI in its place. Parameters, standard input/output, and exit status are forwarded to the native runtime. The shim is a copy of the same Go connector binary, not a second telemetry service.

The Shell, editor process and other Harness providers receive no connector exporter environment. This path does not depend on launching VS Code from a specially configured terminal. Manual macOS smoke tests and the remaining GUI validation boundaries are described under [Limits and validation](#limits-and-validation).

Automatic Harness discovery selects one matching standard VS Code installation/profile and its bundled platform runtime. It does not point Insiders to an unrelated stable runtime. A preconfigured native runtime is retained as the wrapped target. On Windows, the selected official `code.cmd` identifies its active app payload, including versioned app directories and ZIP installations on `PATH`; discovery does not choose an arbitrary older version directory. Nondefault or portable user-data directories, unavailable platform runtimes and incompatible SDK versions require explicit compatible configuration; missing runtime discovery is reported instead of claiming a complete Harness installation. Existing user or enterprise telemetry policy can override native exports and is not bypassed.

On Windows, CLI activation requires the native Copilot `.exe`; explicit `.cmd` or `.bat` targets are rejected. The VS Code target uses its bundled native runtime independently of CLI availability. Use `COPILOT_BINARY` to select the native CLI executable when needed. VS Code's `code.cmd` is supported for the fixed version-discovery probe, not as the Copilot runtime.

The Windows launch shim waits for the native process to finish console cancellation and preserves its exit code. Ctrl+C reaches the native process through the shared console; the shim does not forward another interrupt or exit before that process finishes its cleanup.

The Windows native CLI can extract its package on first use. Installation first reads the selected executable's version resource when it explicitly identifies GitHub Copilot CLI and supplies a valid ProductVersion; this does not execute or unpack Copilot. Metadata is a compatibility check, not vendor-signature verification. If usable metadata is absent, a native CLI version command has a 120-second limit. Other platforms and VS Code command probes retain a five-second limit. Failed or timed-out probes are reported separately from unsupported versions. The shared Windows receiver uses Task Scheduler's one-minute recovery trigger and intentional-stop safeguards described in [Service lifecycle](../receiver.md#service-lifecycle).

## VS Code title strategy

When `install copilot-vscode` first configures the selected VS Code Harness settings, the installation adds the following default only if the property is absent:

```json
{
  "chat.agentHost.experimental.titleGeneration": "activeAgent"
}
```

An existing explicit value is preserved. After this choice is recorded, later full installations also preserve user changes or deletion of the property; they do not force `activeAgent` again. Ordinary `update copilot-vscode` uses `--no-config` and leaves VS Code preferences unchanged. The CLI target does not own or restore this preference. This is an experimental application-level preference exposed by VS Code 1.150, so it can also affect automatic naming in other new Agent Host Harness Sessions. It does not configure Copilot CLI.

The default keeps naming work in the main Agent Session through `rename_chat`. With VS Code's `utility` strategy, initial title generation and later refinement can instead create separate temporary SDK Sessions, Traces and LLM spans with real Token usage, even for a single user message. Native exports do not always link these helpers explicitly to the owning user Session or turn, so the connector does not merge them by timing or title text.

Only new Sessions use the changed strategy. Existing Sessions retain their saved strategy and historical telemetry is unchanged. The visible chat title initially uses a local seed from the first message; the main Agent can then update it through `rename_chat`, which may appear in tool activity when exposed by the UI. If the model does not call the naming tool, the seed title can remain. The main Agent may need an additional tool call or model step, affecting Token usage and response time; `activeAgent` does not guarantee lower cost, fewer model calls or zero title-generation overhead.

To keep utility naming, set `utility` before the first full installation that applies this default. To restore it later, set the same value at any time:

```json
{
  "chat.agentHost.experimental.titleGeneration": "utility"
}
```

Use **Preferences: Open User Settings (JSON)** in the VS Code Command Palette and preserve the other settings. For standard macOS VS Code, the file is `~/Library/Application Support/Code/User/settings.json`. Start a new Session afterward. Separate title Sessions, Traces and their Token usage can reappear with `utility`; they are actual naming requests, not duplicated chat collection. Removing the property returns to VS Code's effective default, which can vary by release or experiment; Stable 1.150's built-in default is `utility`.

Removal deletes a connector-added title default if it is still unchanged. Preexisting preferences and subsequent user edits are retained.

A local protocol simulation with official Host 1.150, the current native runtime and a mock model executed a real `rename_chat` operation. That single-turn case produced one SDK Session and one invocation with two LLM spans and a rename tool span, retaining each call's Token values. This establishes the local flow, not a guarantee of identical GUI behavior, model choices or cost with hosted models. No collection Hook or session-history reader is required for this option.

## Data flow

```text
CLI launch function / Copilot-specific Harness runtime shim
  -> selected Copilot child with native exporter environment
  -> native OTLP/HTTP JSON over HTTPS
  -> shared receiver /agents/copilot-cli/v1/traces
     or /agents/copilot-vscode/v1/traces
  -> Copilot semantic adapter
  -> GTrace Trace and derived Metrics
```

Identity is assigned by the installed target route. All normalized spans and derived Metrics use `agent_runtime=copilot-cli` with `copilot.entrypoint=cli`, or `agent_runtime=copilot-vscode` with `copilot.entrypoint=vscode`. Optional native namespaces or Host anchors do not determine the target. Each target keeps independent buffers, deduplication and upload state. Each normal install generates its own Agent ID and Agent Name unless explicitly provided.

The shared listener defaults to `127.0.0.1:14318`; a configured address and port are preserved. The one shared user service starts automatically when an integration or manual receiver configuration needs it. Hook-only integrations do not start it.

For a previously unused receiver, installation creates a private CA, loopback server certificate and random ingress bearer token. An active plaintext receiver is not silently converted: existing clients must be migrated to HTTPS first. Existing custom TLS needs an explicit client CA and a valid chain covering the local endpoint. A remote-only listener cannot be automatically used by this local integration.

The generated CA lasts ten years and the leaf lasts one year. An explicit installation of either target can renew an expired, verified connector-owned leaf/key while retaining the CA. Ordinary synchronization and configuration-preserving updates do not renew certificates. Custom TLS, invalid CA material and insufficient CA lifetime require explicit maintenance; there is no background renewal timer or automatic root replacement.

## Environment and privacy boundaries

Each target's private `activation.json` contains its single selected executable, its digest, the target identity and native exporter values. Unix files are mode `0600`; this does not establish equivalent Windows ACL protection.

The launched Copilot process receives `COPILOT_OTEL_ENABLED`, `COPILOT_OTEL_EXPORTER_TYPE=otlp-http`, the local `OTEL_EXPORTER_OTLP_ENDPOINT`, protocol, certificate and ingress headers, plus an explicit content capture mode. Inherited signal-specific exporter overrides are removed only in that child so they cannot redirect its export. File export is cleared. No `NODE_EXTRA_CA_CERTS` is injected; customer Node trust remains unchanged. The GTrace upload token is not passed to the Copilot process.

The parent Shell and independently launched applications keep their original variables, including any customer OTel configuration. No Shell-wide endpoint override is configured.

**Tools, MCP servers and child Agents started by Copilot can still inherit the Copilot environment.** This integration does not promise isolation inside that process tree. It also does not change another Agent's configuration precedence or filter its environment to conceal inheritance.

Neither target creates or modifies `~/.copilot/settings.json` or writes personal `telemetry.captureContent`. Each target applies a native content enum only to its selected runtime and uses its own adapter privacy policy. Connector `none` maps to `NO_CONTENT`; preview/full request native span content, followed by connector capture, truncation and redaction. Selecting `none` for the CLI does not write a shared personal privacy setting that could affect VS Code.

Native content export works without a personal settings file. An explicit personal `telemetry.captureContent=false`, fine-grained product controls or enterprise policy can prevent body export even when the connector requests `preview` or `full`. These restrictions are respected; the connector cannot reconstruct content Copilot did not export. Token usage can still be exported without body content.

Both targets read the connector's shared `privacy.defaults` and independent `privacy.agents.copilot-cli` or `privacy.agents.copilot-vscode` overrides. Configured filtering and length limits take precedence over preserving LLM content; they do not replace model context with the user task or change native IDs and Token usage. See [capture categories, target overrides and preview findings](../telemetry-privacy.md).

Completed native model spans provide the content actually exported by Copilot. Model inputs can include runtime timestamps and reminders and retain that native content under the configured privacy policy. Missing complete conversation history, cancelled partial output, child-model input or independent assistant-event identity is not reconstructed or fabricated. Native diagnostic metrics/logs are not counted again as business operations; the four GTrace metrics derive once from normalized spans.

Only `invoke_agent` inputs receive limited template extraction, before privacy filtering and truncation. A single structured user text can lose one validated date prefix, optionally followed by the exact context-window trailer (with matching session identity and consistent counters), the observed Harness title-reminder literal, or the observed combined Integrations/title-reminder literal. The combined reminder must match its complete verified text, including its integration entry; changed entries or prose remain unrecognized. The connector does not remove arbitrary XML, recursively strip nested wrappers or trim user whitespace. Fenced code/XML is treated as user content. Unknown, changed, incomplete or ambiguous layouts retain their original input under the normal capture policy.

Invocation attributes `copilot.input.normalization` (`extracted`, `preserved`, `missing` or `associated`), `copilot.input.template` and `copilot.input.reason` describe the outcome without duplicating content. Invocation input messages, preview, length and GTrace observation input derive from the same result. A missing input is never filled from model context or an unrelated Trace. The supported native-event fallback and explicitly marked original-user-input association are described below. Model spans, native Token values and the four derived Metrics are unchanged by this extraction. These are finite, version-observed templates, not a guarantee of recovering arbitrary original user text.

Each invocation keeps its available native input and output. A continuation can start with a system notification that a background Agent has completed; that notification is retained as this invocation's input, rather than replaced with the first user question or removed as an input wrapper. An explicit native notification event can supply an otherwise absent input and sets `copilot.invocation.trigger=system_notification`. Structured assistant output can contain text, reasoning or tool calls. A tool-only output remains structured output and receives a readable preview of that actual structure; the adapter does not invent a reply such as "task started" or copy a later Trace's final answer.

Model input/output previews follow the same structured-content handling, including tool-call requests, mixed text/tool calls and tool-call responses. `input_preview` / `output_preview` and `gtrace.observation.input` / `gtrace.observation.output` derive from the retained content after the normal capture, truncation and redaction policy. Preview generation does not rewrite native model messages or unwrap their XML. Disabled or filtered content cannot reappear through previews.

The content-free `copilot.input.state` and `copilot.output.state` attributes distinguish `present`, `empty`, `missing`, `filtered` and `disabled`. `present` means retained content is available from the marked source; `empty` means an exported field had no message content and no supported fallback; `missing` means no supported source supplied content. `filtered` means source content existed but the capture pipeline removed its body; its source marker remains available. `disabled` means connector content capture is off or the corresponding `userInput` or `assistantOutput` privacy category is disabled; its source marker is omitted. Invocation `copilot.input.source` and `copilot.output.source` identify `native_invocation`, `native_event`, `last_model_call` or `interaction_user_input` as applicable. An available native invocation output always wins. Only an absent or empty output can use the actual last direct LLM output owned by that same invocation; a child Agent's answer, another Trace or a later continuation is never substituted. When a fallback is used, `copilot.input.native_state` or `copilot.output.native_state` retains the original field's availability. `copilot.input.missing_reason` and `copilot.output.missing_reason` use `not_exported` for missing source content, not filtered content. Availability markers are separate from input-template normalization. Missing content is not an error status, an empty user question, or evidence of zero Token usage.

## Associated user input

When the connector supplements a main `invoke_agent` input, it records the original user task served by that execution segment. A continuation can have no native input even though it belongs to an earlier user question. For a missing main `invoke_agent` input only, the adapter can supplement that task input with the confirmed original user question under the exact tuple of connector target, configured Agent ID, Session and explicit, validated `interaction_id`. Missing or conflicting identifiers do not match. CLI and VS Code processors and their identities remain isolated.

The main-Agent task input and each model call's input have different purposes. The supplemented task input lets a reader understand why a later Trace is running. Each `llm` span continues to record the actual messages exported for that individual model call, including any available model context, tool results or runtime reminders, under the configured capture and redaction policy. This association does not change LLM input/output messages or substitute the initial user question for them.

Only a confirmed user-triggered main invocation with retained user text can supply the input. Child-Agent instructions, tool results, model context and system notifications are not sources. A present native input, an explicit empty input, filtered or disabled input and any child-Agent invocation are never overwritten. Ambiguous root identity is skipped. A real system-notification input remains the continuation's input.

The supplemented root receives consistent `gen_ai.input.messages`, `input_preview`, `input_length` and `gtrace.observation.input`. Its provenance is explicit:

| Attribute | Value |
| --- | --- |
| `copilot.input.source` | `interaction_user_input` |
| `copilot.input.state` | `present` |
| `copilot.input.native_state` | `missing` |
| `copilot.input.normalization` | `associated` |
| `copilot.input.source_trace_id` | Native Trace ID that supplied the user input |
| `copilot.input.source_span_id` | Native Span ID that supplied the user input |

This root input is the original user task associated with the continuation. The provenance records that the connector supplied it and that Copilot did not export the continuation's root input. The adapter removes the current `not_exported` missing reason while retaining the native missing state. It does not copy the source root's template marker. Native Trace/Span IDs, parents, Span times, LLM messages and supplied Token usage remain unchanged. No new Span, model request or metric observation is generated by this association. The same task can appear on several native Traces within one interaction without representing additional user questions or model requests.

The cache retains only privacy-filtered, length-limited user content, its derived preview and source metadata. Policy revisions invalidate reuse. Different confirmed questions under the same key disable reuse for the retained entry; a content-free conflict marker prevents a later continuation from selecting one arbitrarily.

Entries expire after 30 minutes without extension on lookup. An entry is limited to 8 KiB including its accounted payload and metadata. The cache is capped at the smaller of 512 KiB and one eighth of the target memory budget; its bytes are included in the existing default 16 MiB limit, not added to it. Under memory pressure, cached context is reclaimed before pending native traces. Oversized source content is not retained for reuse. Cache state is released on processor shutdown and is never written to disk.

If the source has not arrived, expired, was evicted, conflicted or was lost at restart, the continuation keeps its missing input. The adapter does not wait for a source, match by time, query session logs or resend an already uploaded root to add an input later. Separate native Traces remain separate.

## Upgrade, configuration and removal

Each target's `gtrace.json` uses `receiver` for its reference to the public shared service:

| Field | Meaning |
| --- | --- |
| `receiver.configFile` | Absolute path to the shared receiver configuration |
| `receiver.caFile` | Absolute path to the client trust file |
| `receiver.endpoint` | Local HTTPS ingress URL ending in `/agents/copilot-cli` or `/agents/copilot-vscode` |

The `receiver` reference contains only `configFile`, `caFile` and `endpoint`. Listener settings and ingress credentials belong to the shared service. Upload endpoints, headers, paths, identity, privacy options and unrelated fields remain unchanged unless installation explicitly overrides them. Installation uses atomic writes and restores the previous configuration if setup fails.

```bash
obs-agent-connector status copilot-cli
obs-agent-connector update copilot-cli
obs-agent-connector disable copilot-cli
obs-agent-connector enable copilot-cli
obs-agent-connector remove copilot-cli

obs-agent-connector status copilot-vscode
obs-agent-connector update copilot-vscode
obs-agent-connector disable copilot-vscode
obs-agent-connector enable copilot-vscode
obs-agent-connector remove copilot-vscode
```

`update` preserves GTrace and user settings with `--no-config`, while refreshing generated launcher files and target fingerprints. Collection uses scoped native OTLP export to the shared receiver.

Port, ingress authentication, capture or enabled-state changes update the private activation document. New CLI/runtime processes read the new values; already running processes retain their old environment. Disabling removes active receiver demand immediately. Other consumers and explicit manual receiver demand keep the shared service running.

Removal uses the ownership receipt. It removes unchanged managed Shell blocks, private activation credentials and runtime shims, restores still-owned product settings and unregisters only the selected target's shared consumer. The other Copilot target and any other consumers keep working. Customer edits, original executables, other integrations and Copilot session history remain. Normal removal deletes the selected target's entire connector-managed directory, including user-edited `gtrace.json`. Product preferences and unrelated user configuration are preserved.

Close old terminals after removal because an external uninstall process cannot unload a function already present in its parent Shell. Restart VS Code after its runtime path changes. A missing/corrupt activation document falls back to the explicitly recorded original executable without injecting connector settings; it does not search arbitrary applications on PATH. The CLI function carries its fallback path; the Harness requires an intact ownership receipt. If both Harness records are missing or invalid, reinstall the integration to restore its target.

If service reconciliation or shim deletion fails, removal reports failure, cleans owned future activation and credentials where possible, and retains metadata for a retry. A running Windows shim may require closing VS Code before retrying; removal does not terminate the editor or other providers. Connector-wide uninstall preserves its CLI when Copilot cleanup fails so the operation can be retried.

## Limits and validation

### Native Trace boundaries

The adapter retains Copilot's valid native Trace IDs, existing Span IDs and explicit parent relationships. Trace IDs use the standard 16-byte OTLP representation and Span IDs use 8 bytes. Neither ID is generated from a Session or interaction identifier. The connector does not create a synthetic request root, reparent invocations under an extra attempt container, or merge separate native Traces into one user-question Trace.

A native Trace can contain the main Agent, its task tool, a child Agent and that child's LLM calls. When Copilot later starts another main-Agent invocation in response to a background completion notification, it can assign a different native Trace ID. That continuation remains a separate Trace even when its Session and `github.copilot.interaction_id` match an earlier invocation. Those fields provide correlation; they are not a reason to replace Trace IDs or wait for a global interaction-end signal. VS Code Host Session anchors remain context rather than synthetic business roots.

An invocation's root carries `github.copilot.interaction_id` only when its own native root, user-message event or owned LLM spans supply one consistent, valid identifier. `copilot.interaction.association` records `explicit`, `unavailable`, `invalid` or `conflict`. Invalid or conflicting values are omitted rather than guessed from another Trace; this association never changes native IDs or parents. The separately marked root-input enrichment is described in [Associated user input](#associated-user-input).

Completed native invocations are processed independently. Later child records do not cause an earlier root or its LLM calls to be resent. Receiving an invocation does not close all later data with the same interaction ID. A pending native invocation or unavailable ancestor does not hold unrelated completed invocations in the same Session.

Child batches can arrive before their parent. The adapter waits up to 30 minutes from first receipt for an unavailable native ancestor, subject to the memory limits below. Repeated packets do not restart that wait. If the ancestor is still unavailable, the native parent ID is retained with `copilot.parent.resolution=unresolved`; the adapter does not invent a new standalone root or Trace ID. Known excluded Host context is identified separately, with its original parent ID retained for diagnosis. Incomplete native buffers can expire, and shutdown can omit unresolved children.

When admitting a request or an encoded upload batch would exceed the shared target budget, the adapter first reclaims the oldest pending native traces, ordered by their first buffered record. It evicts each selected trace as a whole, including its raw records and open identity entries. This can discard data before 30 minutes, keeping an old waiting Session from monopolizing the buffer needed by a new Session. Eviction increments `evicted_traces`, `evicted_spans` and dropped-span counters. There is no extra priority queue or disk spool. Evicted raw data loses its deduplication history and can be admitted again if the native exporter replays it.

Incoming requests are validated before eviction. The adapter protects native traces touched by the request, queued uploads and closed deduplication identities. An oversized request, a per-trace limit violation, or capacity occupied entirely by protected data can still be refused. If reclamation cannot make enough room, existing pending data remains intact. Neither target evicts the other target's data.

Each physical model call keeps its native input, output, failure status and supplied Token usage. A failed provider attempt and a successful retry remain distinct LLM spans. Missing usage stays unknown rather than being assigned zero or estimated from another call. Token metrics derive only from those LLM spans; the corresponding invocation provides the workflow-duration observation. There is no additional whole-question root or workflow metric. Native exporter omissions, including an observed reused background child's model call, remain explicit limitations of this native-only source; this change does not add a session-history reader or recover a call absent from native export.

Explicit native cancellation marks the affected invocation and cancelled operations with `status=error`, OTLP error status and `copilot.operation.cancelled=true`. The invocation retains `final_status=cancelled` and its source-supported reason; previously completed model and tool calls retain their own outcomes. Cancellation alone does not invent an exception type or Token usage. Derived metric status is `error`, the workflow retains its cancellation terminal marker, and the adapter omits an inferred unknown-error type for these cancelled operations. Source-reported failure types on other operations remain intact. This normalization is limited to Copilot.

The workflow histogram records each native invocation's duration unchanged, including child invocations. Its timestamp is the actual first metric collection time, rather than the native Span end time: parent and child can finish at the same instant with identical metric labels, which can otherwise overwrite a sample in millisecond-based storage. The existing worker timer waits for a later real millisecond before collecting another workflow sample. This uses constant clock state, no additional queue or metric identity labels, and no fabricated timestamp offsets. DELTA collection intervals do not overlap, and retries reuse the original encoded sample. Native Span times and all operation/Token measurements retain their existing values and timestamps. Workflow charts therefore place an observation at collection time; they do not measure the end-to-end duration of a whole user question or add up to wall-clock time when parent/child work overlaps.

Native buffers and encoded batches share the existing target budget. Normal per-span deduplication and compact context for later children use the existing five-minute in-memory window; they are not a durable or unlimited exactly-once guarantee. Invocation attributes retain the producer's positive `github.copilot.turn_count`, when available, and the observed `copilot.native.received_model_calls` at normalization. `copilot.native.model_calls.state` compares these values as `matched`, `incomplete`, `exceeds_counter` or `unknown`. A model retry can produce two physical calls for one native turn, so `exceeds_counter` does not drop either call. These markers do not certify whole-Trace or Session completeness, estimate missing Token usage, or update an earlier root when later spans arrive. Processor statistics expose dropped and incomplete spans, eviction counts and a content-free last error. Earlier uploaded records are not rewritten.

The shared ingress and Copilot adapter use bounded memory and finite retries. There is no durable telemetry queue, native payload file or cross-restart replay. Overload, exhausted retries, a crash, forced shutdown or a lost acknowledgement can lose or duplicate telemetry. An HTTP success means local admission, not backend ingestion.

Each enabled target has its own processor and defaults to 16 MiB of accounted buffers, 8 MiB per native trace, 10,000 retained identities, three upload attempts and a 30-second batch lifetime. Enabling both targets permits up to 32 MiB of accounted adapter buffers in that same process, in addition to the public receiver's own queue budget. Accounted buffers are not total RSS. Idle work blocks on channels rather than polling files. See [Shared receiver](../receiver.md) and [receiver resource measurements](../receiver-performance.md).

The preceding local macOS ARM64 receiver/adapter baseline measured idle CPU 0.002% of one core with 13.61 MiB RSS, and 3.831% with peak 24.89 MiB RSS at two 100,396-byte native requests per second. Telemetry disk writes were zero after installation. These are synthetic observations, not fixed resource or zero-impact guarantees.

Executable identity checks add startup work: three local cached SHA256 readings of the 221,765,632-byte CLI took approximately 118-146 ms each. Cold storage and other machines can differ. These checks occur on launch and explicit lifecycle operations, never as idle polling.

Regression tests use temporary homes, fake service callbacks and synthetic programs. They cover parent/Shell environment preservation, configured Claude/CodeBuddy/Kiro/QwenWork destinations and credentials, customer OTel and Node trust, arguments and exit status, executable replacement, disabled activation, ownership, configuration-preserving updates, removal and retry.

Local runtime validation uses Copilot CLI 1.0.120 and the official cached Agent Host 1.150/SDK 2.0.10 with mock models. The provider-specific native runtime can emit authenticated HTTPS traces while both Host and runtime remain alive, without Host OTel or Node CA variables. Raw-source and full receiver-to-GTrace results are checked separately. No account or paid inference is required.

Native-schema probes additionally use CLI 1.0.127 and VS Code's SDK package `2.0.10-unstable.48192117278.g64d038d`, whose native runtime is `1.0.122-unstable.r48192117278.g64d038d`. The isolated runtimes use temporary homes, disabled GitHub authentication and local mock model endpoints. Captured cases include successful replies, tools, provider retry, child failure followed by continuation, final failure, cancellation and consecutive user questions. Sanitized fixtures cover JSON and Protobuf delivery, native identity and parent relationships, real continuation content, missing content, privacy and bounded-memory behavior. They establish observed schema paths, not one final Trace per user question or complete coverage of calls missing from native export.

User-reported manual smoke tests on macOS succeeded for Copilot CLI and the new VS Code Copilot Harness. These checks do not establish a complete desktop GUI acceptance matrix.

Linux AMD64 acceptance used published RC2, official Copilot CLI 1.0.127 and deterministic local mock models on Ubuntu 22.04 with an active systemd user manager. The evaluated cases covered native authenticated HTTPS OTLP and CA activation, automatic service startup and crash recovery, multi-turn conversations, tools, synchronous/background child Agents, provider failure/retry, cancellation, concurrent Sessions, privacy, update, enable/disable and removal. Native identities, parsed content, supplied model usage and the four derived metric families were reconciled in the evaluated records. The usage came from the mock responses and was not a billing measurement.

Workspace ingestion in that Linux run used a loopback SSH tunnel and a temporary Mac gateway. It did not exercise a direct Linux-to-workspace HTTPS connection or GitHub-hosted model inference. Agent Monitoring queries returned `partial=true`, so the observations do not establish unconditional backend completeness. An occupied new port during reconfiguration also interrupted ingestion after the desired configuration was saved; recovery was verified after freeing the port or restoring the previous listener, without atomic rollback.

Windows AMD64 regression used an unpublished source build on Windows Server 2022 as a non-administrator interactive user, official Copilot CLI 1.0.127 and the native Harness bundled with VS Code 1.150.0. The evaluated cases covered cold CLI version discovery without package extraction, automatic discovery of the active versioned VS Code payload, both targets' local mock-model scenarios, cancellation status and usage, receiver startup, two forced-process-exit recoveries, intentional-stop suppression, an actual running-service binary upgrade, privacy controls, independent target enable/disable, listener conflicts and recovery, configuration preservation, automatic startup after a real reboot and removal. Removing the CLI target preserved the installed Harness and its working service; removing the final target removed its service registration and restored owned user settings while preserving unrelated configuration.

The healthy receiver retained one process across repeated triggers; the two forced exits recovered without manual reconciliation in approximately 29 and 60 seconds. Automatic startup after reboot was observed in approximately 12 seconds with an active interactive user session, without manual reconciliation. After upgrade, a single console Ctrl+C reached the native CLI and the launch shim waited for native cleanup, returning exit code 130 without relaying a second interrupt.

That Windows run used deterministic local model endpoints and workspace ingestion through a loopback SSH tunnel and temporary Mac gateway. It did not establish direct Windows-to-workspace HTTPS, GitHub-hosted inference or a billing measurement. Successful mock usage and evaluated cancellation metrics were reconciled against captured uploads and workspace queries; Agent Monitoring's `partial=true` limitation remains applicable. SDK events are supplemental test evidence, not a new production collection source or proof that the entire SDK tool-result envelope is exported by native OTel.

The Linux run covered only `copilot-cli`. Linux VS Code Harness acceptance, Windows ARM64 runtime acceptance, comprehensive Windows ACL behavior and a complete desktop GUI acceptance matrix remain unverified. The Windows Harness checks exercised the selected bundled native runtime and configured shim, rather than the desktop chat UI. Local runtime simulations and cross-compilation do not establish those additional results.

| Managed item | Location |
| --- | --- |
| Independent upload settings | `~/.obs-agent-connector/copilot-cli/gtrace.json` and `~/.obs-agent-connector/copilot-vscode/gtrace.json` |
| Ownership and fallback target record | `~/.obs-agent-connector/<target>/registration.json` |
| Private process activation | `~/.obs-agent-connector/<target>/activation.json` |
| Native runtime shim, when configured | `~/.obs-agent-connector/copilot-vscode/copilot-runtime[.exe]` |
| Shared listener and consumers | `~/.obs-agent-connector/receiver/config.json`, or selected config |
| Harness-specific entry | Selected VS Code user settings, `chat.agentHost.copilot.runtimePath` |

References:

- [Copilot OpenTelemetry reference](https://docs.github.com/en/copilot/reference/enterprise-administrators/opentelemetry-reference)
- [Copilot CLI configuration](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-config-dir-reference)
- [VS Code Agent monitoring](https://code.visualstudio.com/docs/agents/guides/monitoring-agents)
- [VS Code automatic title strategies](https://github.com/microsoft/vscode/blob/main/src/vs/platform/agentHost/AGENTS.md#automatic-titles)
