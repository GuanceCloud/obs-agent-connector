# Shared OTLP Receiver

The shared receiver accepts OTLP/HTTP Trace, Metrics, and Logs on one configurable
listener. Multiple local or remote producers can use the same user service. It
preserves their resource attributes, Agent identities, host identities, and
business fields, then forwards each signal to a configured OTLP/HTTP destination.
It does not convert arbitrary product telemetry into GTrace semantics.

This is a development capability in the current checkout. Existing Agent
installations do not automatically use it. Copilot integration with the shared
receiver is a separate step; configuring this service does not change Copilot
settings, Hooks, shell profiles, or its existing collection mode.

## Configure and start

Configure a standard OTLP/HTTP destination:

```bash
obs-agent-connector receiver configure --endpoint http://127.0.0.1:4318
obs-agent-connector receiver status
```

`configure` enables the receiver and automatically registers and starts its
user service. The default listener is `127.0.0.1:14318`. An unconfigured or
disabled receiver with no enabled integration consumers does not run a service. Installing an Agent that uses Hooks
does not require this receiver.

The destination must accept standard OTLP. The receiver does not inherit the
connector's GTrace endpoint or `X-Token`: those defaults belong to Agent
integrations. Use `--header KEY=VALUE` for destination authentication when needed.
Ingress authentication is separate from destination authentication.

Integrations can register their own consumer demand and product processor.
These use `/agents/<consumer>/v1/traces`, `/v1/metrics`, and `/v1/logs` under
that consumer's prefix, sharing the same listener and bounded ingress queue.
Product processing is explicit; standard paths retain their original forwarding
behavior. A consumer can run without a generic forwarding destination. The
processor implementation must be registered by the executable. An unavailable
consumer returns HTTP 503 while other routes keep operating; startup fails if
no route is usable. Product processing failures do not terminate the shared
process or get silently forwarded to the generic destination.

Change the listener without changing the destination:

```bash
obs-agent-connector receiver configure --listen 127.0.0.1:24318
```

The configured address is reused after restart and upgrade. A port conflict is
an error; the receiver does not silently choose another port.

### Listener conflicts

If initial service startup reports that `127.0.0.1:14318` is already in use,
inspect the listener with the command for your operating system. Use the saved
port shown by `receiver status` if it differs from the default.

macOS:

```bash
lsof -nP -iTCP:14318 -sTCP:LISTEN
```

Linux:

```bash
ss -ltnp 'sport = :14318'
```

Windows PowerShell:

```powershell
Get-NetTCPConnection -LocalPort 14318 -State Listen | Select-Object LocalAddress, LocalPort, OwningProcess
```

To retry a first Copilot installation, choose a free local port, save it without
manual receiver demand, and run installation again:

```bash
obs-agent-connector receiver configure --listen 127.0.0.1:24318 --enabled=false
obs-agent-connector install copilot-cli
```

`24318` is an example and must be available. `--enabled=false` leaves manual
receiver demand off; the enabled Copilot consumer starts the service
automatically. Use `install copilot-vscode` instead for the new VS Code Harness.

## Protocol and signal destinations

| Signal | Receiver path | Default destination path |
| --- | --- | --- |
| Trace | `/v1/traces` | `<endpoint>/v1/traces` |
| Metrics | `/v1/metrics` | `<endpoint>/v1/metrics` |
| Logs | `/v1/logs` | `<endpoint>/v1/logs` |

All three paths use the same listener. Producers send HTTP POST requests with
`application/json` or `application/x-protobuf`. Gzip-compressed requests are
accepted. This receiver supports OTLP/HTTP, not OTLP/gRPC. Logs means OTLP log
records; reading log files or receiving Syslog requires a separate collector.

Override complete destination URLs independently:

```bash
obs-agent-connector receiver configure \
  --traces-endpoint https://collector.example.com/v1/traces \
  --metrics-endpoint https://metrics.example.com/v1/metrics \
  --logs-endpoint https://logs.example.com/v1/logs
```

An explicit signal URL takes precedence over `--endpoint`. If no base endpoint
is configured, signals without an explicit destination are rejected rather than
acknowledged and discarded. At least one destination is required when enabled.

## Authentication and remote access

`configure` generates an ingress bearer token unless a token already exists or
`--auth-token-file <path>` supplies one. The token is stored in the private
receiver configuration and is not printed by the CLI. Producers must send:

```text
Authorization: Bearer <receiver-auth-token>
```

For an SDK that accepts standard OTLP header configuration, configure
`OTEL_EXPORTER_OTLP_HEADERS` with `Authorization=Bearer <receiver-auth-token>`
in that producer's environment. Set its OTLP endpoint to the receiver's URL and
select a supported HTTP encoding. Use the Agent's own supported settings when
available. The receiver does not modify producer environments automatically.

Remote listening requires all of the following: an explicit `--allow-remote`,
a TLS certificate and private key, and an ingress token of at least 32 characters.
For example:

```bash
obs-agent-connector receiver configure \
  --listen 0.0.0.0:14318 \
  --allow-remote \
  --tls-cert-file /path/to/server-cert.pem \
  --tls-key-file /path/to/server-key.pem \
  --endpoint https://collector.example.com:4318
```

Remote producers use the receiver machine's reachable IP or DNS name, such as
`https://receiver.example.com:14318`, and must trust its certificate. The
certificate must cover that name. `0.0.0.0` is a listening address, not a producer
endpoint. Network and firewall rules must allow access to the configured port.
Use `[::]:14318` when explicitly configuring an IPv6 wildcard listener.

`--ca-file <path>` supplies an additional CA for verifying the **destination**.
It does not configure what certificates remote producers trust.

## Configuration

The default file is `~/.obs-agent-connector/receiver/config.json`. If
`OBS_AGENT_CONNECTOR_CONFIG` selects a custom connector config file, the receiver
default is `receiver/config.json` under that file's directory. Every receiver
command also accepts `--config <path>`.

Configuration updates preserve existing values unless an option explicitly
overrides them. `configure` enables the receiver by default; use
`--enabled=false` to save a disabled configuration. Relative TLS and CA paths
in a manually edited config are resolved against its directory.

The following JSON shows the main fields. Supply your actual private token and
destination before enabling it:

```json
{
  "enabled": true,
  "listen": "127.0.0.1:14318",
  "auth_token": "<at-least-32-characters>",
  "endpoint": "http://127.0.0.1:4318",
  "max_request_bytes": 4194304,
  "max_queue_bytes": 33554432,
  "queue_capacity": 64,
  "workers": 2,
  "max_connections": 32,
  "timeout_ms": 5000,
  "max_attempts": 3
}
```

`traces_endpoint`, `metrics_endpoint`, and `logs_endpoint` override complete
signal URLs. `headers` contains destination headers. Remote settings are
`allow_remote`, `tls_cert_file`, and `tls_key_file`; `ca_file` verifies the
destination. Changes to a manually edited config take effect after service
reconciliation with `obs-agent-connector receiver reconcile`.

## Resource and delivery limits

| Setting | Default |
| --- | --- |
| Request body limit, including after decompression | 4 MiB |
| Accounted queue payload budget | 32 MiB |
| Queue request limit, including validation and in-flight requests | 64 |
| Forwarding workers | 2 |
| Incoming connection limit | 32 |
| Destination timeout per attempt | 5 seconds |
| Maximum attempts per request | 3 |

These are payload and concurrency limits, not a fixed process RSS guarantee.
Validation, decoding, connection buffers, and the Go runtime also use memory.
Parsing concurrency is limited to the worker count. Requests also have a
structure limit of 64 nesting levels and 131,072 Protobuf fields or JSON tokens
to bound decoding work; overly complex requests are rejected before decoding.
JSON uses one bounded structural/identifier pass followed by official Protobuf
JSON validation. Unknown fields use the same depth and token budget. When all
validation slots are occupied, the receiver returns HTTP 503 without reading
the new request body instead of parking additional uploads behind slow clients.

The receiver uses an in-memory queue and performs short, bounded retries for
transient failures. A full queue returns HTTP 503. HTTP 200 acknowledges
acceptance into memory, not durable storage or confirmed backend ingestion.
Shutdown attempts a bounded flush. Crashes, forced shutdown, exhausted retries,
and restarts can lose accepted data; there is no disk queue or cross-restart
replay. An ambiguous network failure followed by a retry can duplicate data.
The receiver does not claim exactly-once delivery. A destination's partial-success
response is counted without replaying the entire request.

The authenticated `/health` response includes readiness, a configuration
fingerprint, queue usage, and request outcomes. It excludes payloads and secrets.

## Service lifecycle

One user owns one shared receiver service. Its manager is launchd on macOS,
systemd's user manager on Linux, or Task Scheduler on Windows. An active user
service manager/session is required. Linux operation after logout depends on
the user's systemd/linger configuration. Windows uses a least-privilege user
logon task with an additional one-minute repeating trigger. Task Scheduler
ignores that trigger while the existing instance is running, so it does not
launch another connector process or interrupt healthy work. After a process
exit, the next scheduled attempt starts it again while the user is logged on.
Scheduling delays and an unavailable user session can delay recovery. A running
but unresponsive process requires explicit reconciliation.

Windows restart and removal suspend task triggers before ending the process.
Restart re-enables the same task; stop, upgrade pause and removal unregister it,
so automatic recovery cannot undo an intentional shutdown. Explicit
reconciliation also restores a disabled recovery schedule for a healthy owned
receiver without restarting that process. No additional connector watchdog
process is installed; macOS and Linux retain their service-manager restart rules.

```bash
obs-agent-connector receiver disable
obs-agent-connector receiver enable
obs-agent-connector receiver remove
obs-agent-connector receiver remove --purge-config
```

`disable` stops and unregisters the service while retaining configuration.
If an enabled integration still requires it, `disable` removes only manual
demand and the service keeps running. `remove` refuses while enabled integration
consumers exist; disable or remove those integrations first. Connector-wide
uninstall clears all demand before stopping the service.
`enable` starts it again using the saved configuration. `remove` unregisters the
service and keeps a disabled config by default; `--purge-config` deletes that
managed configuration. `status` is read-only. `receiver run --config <path>` runs
an enabled configuration in the foreground for diagnostics; it does not register
a service.

Automatic service registration records the connector configuration selected by
`OBS_AGENT_CONNECTOR_CONFIG`, or `~/.obs-agent-connector/config.json` by default.
Built-in adapters hosted by that receiver read their privacy policies from this
file. The selected path is preserved across restarts and upgrades; setting a
different value in a later terminal does not change the installed service's
selection. Edit the selected file and use separate `privacy.agents` keys for
different target policies. Other Agent processes keep their own configuration
selection. For foreground diagnostics, `receiver run --config <receiver.json>
--connector-config <connector.json>` selects a policy file only for that process;
without the flag, the usual environment/default selection applies.

Service reconciliation compares the service definition and executable content
fingerprint with the installed record. When the definition is unchanged, an
updated executable restarts the existing task without unregistering it or
rewriting its definition: launchd uses `kickstart`, systemd uses `restart`, and
Task Scheduler stops and reruns the existing task. An older record without a
fingerprint is refreshed once. The new fingerprint is recorded only after the
restarted service is ready; a failed restart leaves the registration and previous
record available for retry. An unchanged, healthy service keeps running. A changed
definition, missing registration or previously stopped service uses registration
again. This reduces re-registration; macOS can still show its own notifications.

On macOS and Linux, the installer detects this capability in the downloaded
binary, atomically replaces the executable, and reconciles the existing service.
Older releases retain the previous stop-and-restore upgrade path. Failed upgrades
can unregister the new service while restoring the previous binary. The Windows
installer still stops the managed receiver before replacing its executable to
release file locks, then restores it from the preserved configuration.
Connector uninstall stops and unregisters the receiver before deleting the
binary. `uninstall --keep-config` keeps configuration, not a running service or
its startup registration. Removing an Agent unregisters only that integration's
consumer demand. Other enabled integrations or explicit manual demand keep the
shared service running. When neither remains, the service stops and its startup
registration is removed while the shared configuration is preserved.
