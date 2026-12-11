# GitHub Copilot Telemetry

## Scope

The `copilot-cli` target covers GitHub Copilot CLI. The independent `copilot-vscode` target covers the new VS Code Copilot Harness using Agent Host. Each target has separate configuration, upload credentials, Agent identity, enabled state and ownership. The old Local harness, Microsoft consumer Copilot, other Harness providers, remote extension hosts and cloud jobs are outside this automatic setup.

This is an unpublished development integration. Native Copilot OpenTelemetry is the sole business-data source. No collection Hook, session-history reader, native JSONL reader or private receiver is installed.

## Install and activate

```bash
obs-agent-connector install copilot-cli
obs-agent-connector install copilot-vscode
```

Use connector defaults or provide `--endpoint` and `--x-token` for the GTrace upload destination. These cloud settings are separate from the shared receiver's local HTTPS address and ingress token. Installation does not install Copilot, sign in, choose a model or invoke a model.

Install only the target you need, or install both to use the same public receiver process and port. Installation of one target does not change the other.

For `copilot-cli`, close old terminals and open a new terminal, then use the normal command:

```bash
copilot
```

A marked bash/zsh or standard PowerShell profile block defines a launch function. Loading the profile does not export OTel variables or load the private activation document into the Shell. The function calls the connector's internal launcher, which constructs the selected child process environment. It is a launch wrapper; direct executable paths, renamed commands, custom launchers and shells that skip profiles can bypass it. Existing customer functions, aliases, symlinked profiles and edited managed blocks are not overwritten. An absolute `ZDOTDIR` is respected.

The selected CLI path is recorded at installation. `COPILOT_BINARY` can explicitly select a renamed CLI when running installation. Startup compares the executable's SHA256 with the recorded digest before injecting settings. A changed executable starts with its original inherited environment and a warning; run `update copilot-cli` to refresh the generated activation metadata. The digest detects changes to the selected file; it is not a vendor-signature or package-provenance verification.

For `copilot-vscode`, fully quit and restart VS Code, then select Copilot. Installation sets the Copilot-specific `chat.agentHost.copilot.runtimePath` to a connector-owned runtime shim and applies the title default described below. That shim starts the separately recorded native SDK `copilot-runtime`; it does not start the terminal CLI in its place. Parameters, standard input/output, and exit status are forwarded to the native runtime. The shim is a copy of the same Go connector binary, not a second telemetry service.

The Shell, editor process and other Harness providers receive no connector exporter environment. This path does not depend on launching VS Code from a specially configured terminal. Desktop GUI acceptance is still a separate validation boundary.

Automatic Harness discovery selects one matching standard VS Code installation/profile and its bundled platform runtime. It does not point Insiders to an unrelated stable runtime. A preconfigured native runtime is retained as the wrapped target. Nondefault user-data directories, portable layouts, unavailable platform runtimes and incompatible SDK versions require explicit compatible configuration; missing runtime discovery is reported instead of claiming a complete Harness installation. Existing user or enterprise telemetry policy can override native exports and is not bypassed.

On Windows, CLI activation requires the native Copilot `.exe`; explicit `.cmd` or `.bat` targets are rejected. The VS Code target uses its bundled native runtime independently of CLI availability. Use `COPILOT_BINARY` to select the native CLI executable when needed. VS Code's `code.cmd` is supported for the fixed version-discovery probe, not as the Copilot runtime.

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

Identity is assigned by the installed target route. All normalized spans and derived Metrics use `agent_runtime=copilot-cli` with `copilot.entrypoint=cli`, or `agent_runtime=copilot-vscode` with `copilot.entrypoint=vscode`. Optional native namespaces or Host anchors do not determine the target. Each target keeps independent deduplication and upload state; even identical native IDs cannot merge the two normalized traces. Each normal install generates its own Agent ID and Agent Name unless explicitly provided.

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

Completed native model spans provide the content actually exported by Copilot. Model inputs can include runtime timestamps and reminders and retain that native content under the configured privacy policy. Missing complete conversation history, cancelled partial output, child-model input or independent assistant-event identity is not reconstructed or fabricated. Native diagnostic metrics/logs are not counted again as business operations; the four GTrace metrics derive once from normalized spans.

Only the root `invoke_agent` input receives limited template extraction, before privacy filtering and truncation. A single structured user text can lose one validated date prefix, optionally followed by the exact context-window trailer (with matching session identity and consistent counters), the observed Harness title-reminder literal, or the observed combined Integrations/title-reminder literal. The combined reminder must match its complete verified text, including its integration entry; changed entries or prose remain unrecognized. The connector does not remove arbitrary XML, recursively strip nested wrappers or trim user whitespace. Fenced code/XML is treated as user content. Unknown, changed, incomplete or ambiguous layouts retain their original input under the normal capture policy.

Root attributes `copilot.input.normalization` (`extracted`, `preserved` or `missing`), `copilot.input.template` and `copilot.input.reason` describe the outcome without duplicating content. Root input messages, preview, length and GTrace observation input derive from the same result. A missing native root input stays missing rather than copying model context into it. Model spans, native Token values and the four derived Metrics are unchanged by this extraction. These are finite, version-observed templates, not a guarantee of recovering arbitrary original user text.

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

The shared ingress and Copilot adapter use bounded memory and finite retries. There is no durable telemetry queue, native payload file or cross-restart replay. Overload, exhausted retries, a crash, forced shutdown or a lost acknowledgement can lose or duplicate telemetry. An HTTP success means local admission, not backend ingestion.

Each enabled target has its own processor and defaults to 16 MiB of accounted buffers, 8 MiB per native trace, 10,000 retained identities, three upload attempts and a 30-second batch lifetime. Enabling both targets permits up to 32 MiB of accounted adapter buffers in that same process, in addition to the public receiver's own queue budget. Accounted buffers are not total RSS. Idle work blocks on channels rather than polling files. See [Shared receiver](../receiver.md) and [receiver resource measurements](../receiver-performance.md).

The preceding local macOS ARM64 receiver/adapter baseline measured idle CPU 0.002% of one core with 13.61 MiB RSS, and 3.831% with peak 24.89 MiB RSS at two 100,396-byte native requests per second. Telemetry disk writes were zero after installation. These are synthetic observations, not fixed resource or zero-impact guarantees.

Executable identity checks add startup work: three local cached SHA256 readings of the 221,765,632-byte CLI took approximately 118-146 ms each. Cold storage and other machines can differ. These checks occur on launch and explicit lifecycle operations, never as idle polling.

Regression tests use temporary homes, fake service callbacks and synthetic programs. They cover parent/Shell environment preservation, configured Claude/CodeBuddy/Kiro/QwenWork destinations and credentials, customer OTel and Node trust, arguments and exit status, executable replacement, disabled activation, ownership, configuration-preserving updates, removal and retry.

Local runtime validation uses Copilot CLI 1.0.120 and the official cached Agent Host 1.150/SDK 2.0.10 with mock models. The provider-specific native runtime can emit authenticated HTTPS traces while both Host and runtime remain alive, without Host OTel or Node CA variables. Raw-source and full receiver-to-GTrace results are checked separately. No account or paid inference is required.

Full desktop GUI acceptance, native Linux/Windows service-manager execution, Windows ACL behavior and live cloud ingestion are not established by these local tests or cross-compilation.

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
