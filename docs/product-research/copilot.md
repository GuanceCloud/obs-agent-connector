# GitHub Copilot Telemetry

## Scope

The single `copilot` target covers GitHub Copilot CLI and the new VS Code Copilot Harness. The old Local harness, Microsoft consumer Copilot, the Claude/Codex harnesses, remote extension hosts and cloud jobs are outside this automatic setup.

This is an unpublished development integration. Native Copilot OpenTelemetry is the sole business-data source. Installation does not register collection Hooks, read session history, consume native JSONL files, or replace the `copilot` command.

## Install and activate

```bash
obs-agent-connector install copilot
```

Use connector defaults or provide `--endpoint` and `--x-token` for the GTrace upload destination. These are cloud upload settings; they are separate from the shared receiver's local ingress address and bearer token. Installation does not install Copilot, sign in, choose a model, or call a model.

For the CLI, **open a new terminal window or tab**, then run the original command:

```bash
copilot
```

Exiting and restarting Copilot in the same terminal does not load a changed shell environment. No function, alias, executable replacement or additional launch command is installed. Existing aliases and functions remain unchanged.

For the new Harness, fully quit VS Code, launch it from that new terminal, and select **Copilot** in the Harness picker. The editor must inherit the native OTLP certificate and authentication environment. Opening an already running VS Code window is insufficient. Launching VS Code from a desktop icon is not covered by this shell-only activation path.

## What installation configures

The installer starts one shared receiver through the user's service manager. Copilot uses the same process and listener as other receiver consumers:

```text
Copilot CLI / VS Code Copilot Harness
  -> native OTLP/HTTP JSON over HTTPS
  -> shared receiver /agents/copilot/v1/traces
  -> Copilot semantic adapter
  -> GTrace Trace and derived Metrics
```

The default listener is `127.0.0.1:14318`. An existing configured port is preserved. The Copilot route also accepts the corresponding OTLP Metrics and Logs paths; acceptance does not imply that every native diagnostic record becomes a GTrace business span. The adapter decides which native records have supported business meaning.

For a previously unused receiver, installation creates a private CA, a loopback server certificate and a random ingress bearer token. Copilot's native runtime requires HTTPS in this integration. If an active receiver already serves HTTP clients, installation stops with a migration error instead of silently changing their protocol. Existing HTTPS requires a currently valid certificate covering the local endpoint and ingress authentication. A custom server certificate also requires an explicit client CA in the Copilot config's `sharedReceiver.caFile`; the installer verifies that CA chain instead of assuming the server leaf is a CA. A remote-only listener cannot be automatically configured as this local Copilot integration.

The generated CA lasts ten years and the server leaf lasts one year. After an owned leaf expires, explicitly run `install copilot` to renew only the leaf and its key using the same verified CA. Ordinary synchronization and configuration-preserving updates do not renew certificates. There is no background renewal timer or automatic CA replacement. An invalid or mismatched CA/key, insufficient remaining CA lifetime, or expired custom TLS requires explicit customer maintenance.

A marked block in supported shell profiles sources a connector-owned environment file. The block contains the file path, not the bearer token. On Unix-like systems, the managed environment files have mode `0600`; this mode does not establish equivalent Windows ACL protection. The environment includes:

| Variable | Purpose |
| --- | --- |
| `COPILOT_OTEL_ENABLED` | Enable native export; set to `false` when the target is disabled |
| `COPILOT_OTEL_EXPORTER_TYPE` | Select `otlp-http` |
| `COPILOT_OTEL_FILE_EXPORTER_PATH` | Clear the retired file-export selection |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Shared HTTPS base URL ending in `/agents/copilot` |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/json` |
| `OTEL_EXPORTER_OTLP_CERTIFICATE` | Local receiver trust certificate |
| `OTEL_EXPORTER_OTLP_HEADERS` | Local ingress authorization; not the GTrace upload token |
| `NODE_EXTRA_CA_CERTS` | Additional CA trust for the Node-based Harness forwarder |

The standard `OTEL_*` variables are inherited by other OTel applications, tools, MCP servers and child processes started from the same shell. They are not isolated to Copilot. `NODE_EXTRA_CA_CERTS` also changes the additional trusted CAs of other Node programs inheriting this environment; it is needed because the inspected Harness forwards with Node HTTP/fetch and does not use the native OTLP certificate variable. An existing different Node CA path is rejected rather than silently replaced; a matching path is preserved. Existing conflicting standard exporter variables detected in the installer process also cause an explicit error. A startup file or policy loaded later can still override the installed values. The installer does not edit administrator-managed policy files or set operating-system-wide environment variables.

Automatic shell setup covers bash, zsh and standard Windows PowerShell profiles. An absolute `ZDOTDIR` is respected. Symlinked profiles and edited managed blocks are not overwritten. Other shells, custom startup paths, shells that skip profiles, desktop launchers and remote environments require separate activation.

The installer merges the native content switch into personal `~/.copilot/settings.json`, or the corresponding directory under `COPILOT_HOME`:

```json
{
  "telemetry": {
    "captureContent": true
  }
}
```

This enables native prompt, response and tool-content capture; it does not select the exporter. The connector's `captureContent=none` selects `false`. Existing fine-grained capture settings, `headersProvider` and unrelated settings are preserved. Product policies, fine-grained settings and inherited environment can override content capture. The connector's preview/full/none policy and redaction also apply before GTrace upload.

Existing standard VS Code stable/Insiders user settings receive only the supported activation keys: `chat.agentHost.otel.enabled`, `exporterType`, `otlpEndpoint`, `otlpProtocol`, `captureContent`, `outfile` and `dbSpanExporter.enabled`. The Harness endpoint is the complete signal URL ending in `/agents/copilot/v1/traces`; its forwarder does not append a signal path to an endpoint that already has a path. The CLI environment keeps the OTLP base URL ending in `/agents/copilot`. Native file/database exporters are disabled for this path. The installer does not write `chat.agentHost.otel.headers`: the inspected Harness registered that key without forwarding it to the native runtime. Authentication and CA trust therefore use the inherited environment. Nondefault user-data directories, portable installations and named profiles are not automatically discovered.

## Lifecycle and data boundaries

```bash
obs-agent-connector status copilot
obs-agent-connector update copilot
obs-agent-connector disable copilot
obs-agent-connector enable copilot
obs-agent-connector remove copilot
```

The consumer registration is written after local installation files succeed. Startup failures restore Copilot's product files and demand without replacing concurrent consumer registrations. A disabled common config and small generated TLS files can remain after a failed first installation; TLS material already used by another consumer is preserved. A configuration change reconciles shared service demand and reloads the Copilot processor. Disabling Copilot retains a disabled registration; removal deletes its demand. Other enabled consumers and explicit generic receiver demand keep the shared service running.

`update` preserves existing GTrace settings, shell activation and product settings with `--no-config`. A retired development file/private-receiver installation requires one explicit `install copilot` to migrate. The old configuration is backed up, only connector-owned legacy activation is removed, and native history is not replayed. Upload credentials and unrelated customer settings are preserved.

Changes to the shared port, token or TLS configuration refresh still-owned Copilot ingress settings. Existing processes retain their old environment: open a new terminal and fully restart VS Code from it after changing these values. The connector cannot change the environment of an already running application.

Removal restores only unchanged connector-owned product/profile entries, removes managed integration files and reconciles shared service demand. It does not remove the common receiver configuration, another consumer or Copilot's own history. Edited product/profile entries and unrelated user preferences are preserved. The private environment files are generated artifacts: synchronization replaces their contents and removal deletes them, including the local ingress credential.

If the service manager cannot stop or reload the receiver during removal, the command still removes owned shell activation and private environment credentials where possible, retains the ownership receipt and GTrace config for a removal retry, and reports failure. Already running shells and applications retain their environment until closed.

The shared receiver uses a bounded memory queue and finite retries; there is no durable telemetry queue or replay across restarts. Capacity pressure, exhausted retries, process termination and a lost acknowledgement can lose or duplicate telemetry. A successful local OTLP response proves local acceptance, not backend ingestion. The receiver does not write native telemetry payload files, so this collection path requires no active JSONL truncation or archival cleanup. See [Shared receiver](../receiver.md) for common limits and lifecycle behavior.

Native content is reported as received, subject to upload capture/redaction. For example, a Copilot-injected timestamp or reminder can appear alongside the user's prompt. Missing model, usage, Skill or Subagent evidence is not fabricated. Complete conversation history is not assumed from a native model span's content. An independent assistant event is not invented when the source does not provide one.

| Managed item | Location |
| --- | --- |
| GTrace upload settings and ingress reference | `~/.obs-agent-connector/copilot/gtrace.json` |
| Settings/profile ownership receipt | `~/.obs-agent-connector/copilot/registration.json` |
| Native exporter environment | `~/.obs-agent-connector/copilot/otel-env.sh` and `otel-env.ps1` |
| Shared listener, token and consumers | `~/.obs-agent-connector/receiver/config.json`, or the selected receiver config |
| Default shared TLS material | `tls/` beside the shared receiver config |
| Native CLI content switch | `~/.copilot/settings.json`, or configured `COPILOT_HOME` |

## Validation status

Local installer tests use temporary homes, synthetic files, a shell that sources only a fixture profile, and fake service callbacks. They cover fresh installation, settings ownership, configured ports, independent consumers, failed startup, configuration-preserving update, legacy migration and removal without running a model or registering a real user service.

A local end-to-end run used Copilot CLI 1.0.120 and the cached official VS Code Agent Host 1.150 runtime (SDK 2.0.10), a fresh temporary home, a fake service manager and loopback mock models. The Host environment was derived from the installed user settings; the desktop GUI launcher was not exercised. Native HTTPS authentication and CA trust reached the shared process and produced GTrace Protobuf uploads. Decoding verified 7 agent spans, 10 model spans, view/skill/task tools, one bound Skill span and the Subagent parent link. The Harness normal, Skill, Subagent, cancellation and HTTP 400 cases all completed their expected runtime outcome; cancellation and error classifications were preserved. Synthetic successful calls totaled 136 input and 24 output tokens across both entry points. This validates transport and mapping, not billing accuracy.

The same isolated installation passed configuration-preserving update, disable, shared-port reconfiguration, enable and removal. The owned editor preferences were restored and all test processes were stopped. No account or paid inference was used, and no real user service was registered.

Whole-process resource observations include the shared ingress and Copilot adapter. CPU is the fraction of one core, sampled on one macOS ARM64 machine using process counters after installation:

| Scenario | CPU | Sampled RSS | Telemetry disk bytes written |
| --- | ---: | ---: | ---: |
| Idle for 8 seconds | 0.002% | 13.61 MiB | 0 |
| 2 native requests/s, 100,396 bytes and 79 native spans/request | 3.831% | peak 24.89 MiB | 0 |

All 16 replayed requests returned HTTP 200 and produced 16 Trace plus 16 derived Metrics uploads. This is synthetic fixture replay without model calls. Request payload accounting is bounded separately from total process RSS; runtime objects, TLS and decoding add overhead. These measurements are a development baseline, not fixed memory or zero-impact guarantees. The adapter defaults to 16 MiB of accounted buffer memory, 8 MiB per native trace, at most 10,000 retained identities, three upload attempts and a 30-second batch lifetime. Its worker blocks while idle. Capacity pressure and failed retries may drop telemetry instead of growing disk or memory indefinitely.

These tests do not establish desktop-icon activation, native Windows ACLs, Linux/Windows service-manager execution, complete GUI acceptance or backend ingestion. Product-runtime evidence and local processor tests must be reported separately from installer tests and cross-compilation. No model quota is required for this validation.

References:

- [GitHub Copilot OpenTelemetry reference](https://docs.github.com/en/copilot/reference/enterprise-administrators/opentelemetry-reference)
- [GitHub Copilot CLI configuration directory](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-config-dir-reference)
- [VS Code Agent monitoring](https://code.visualstudio.com/docs/agents/guides/monitoring-agents)
