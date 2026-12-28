# Command Reference

## Usage

```bash
obs-agent-connector <command> [arguments]
```

## Commands

| Command | Purpose |
| --- | --- |
| `agents` | List supported Agents and platforms, regardless of local installation state. No configuration or network access is required. |
| `list` | List installed Agent plugins detected on the local machine, including best-effort plugin version detection. |
| `status <agent>` | Show one Agent plugin status, including install state, config path, plugin path, version, and runtime `enabled` state when supported. |
| `discover` | Detect supported local Agents and install any missing plugins by using connector defaults from `config.json`. Use `discover -u` to update installed plugins and install any missing plugins in one run. |
| `install <agent>` | Install one Agent integration. Built-in Agents register the current connector; external Agents use their plugin installers. |
| `config <agent>` | List or edit the managed runtime `gtrace.json` for supported Agents. |
| `config privacy check` | Validate all [telemetry privacy rules](telemetry-privacy.md) locally without editing files or starting an Agent. |
| `enable <agent>` | Enable one installed Agent plugin by setting its runtime JSON `enabled` switch to `true`. |
| `disable <agent>` | Disable one installed Agent plugin by setting its runtime JSON `enabled` switch to `false`. |
| `update <agent>` | Update one installed Agent plugin without modifying its current configuration. |
| `remove <agent>` | Remove one installed Agent plugin. Built-in Agents also remove their connector-managed directory. Antigravity keeps its managed directory unless `--purge-config` is used. Legacy and external configuration is kept by default. |
| `uninstall` | Uninstall all managed built-in adapters and then remove `obs-agent-connector`, its config, and its managed PATH entry. |
| `version` | Show the current CLI version, check the latest GitHub release, and print or run a matching self-update action when a newer release is available. |
| `receiver` | Configure and manage optional shared OTLP/HTTP Trace, Metrics, and Logs ingress. See the [receiver guide](receiver.md). |

Tables and details fit the current terminal width. Long paths may be abbreviated
in tables, and very narrow terminals show each row as labeled fields. Redirect
output to a file to capture complete paths, for example `obs-agent-connector list > list.txt`.

Antigravity, Claude, Claude Desktop, CodeBuddy, Codex, GitHub Copilot, Cursor, Deep Agents Code, Grok Build, Kiro, OMP, Pi, QwenWork CN, and WorkBuddy are built into the connector. Other Agents use their external plugins.

The shared receiver is configured separately from Agent plugins. For example,
`obs-agent-connector receiver configure --endpoint http://127.0.0.1:4318`
enables a user service listening on `127.0.0.1:14318`; both the listener and
destination are configurable. `receiver status`, `receiver disable`, and
`receiver remove` manage that service without changing Agent registrations.
Remote access and authentication are described in the [receiver guide](receiver.md).

## Bootstrap

Initialize the CLI and save shared OBS defaults:

```bash
curl -fsSL -O https://static.guance.com/obs-agent-connector/install.sh
sh install.sh --endpoint=https://llm-openway.guance.com --x-token=agent_xxx
```

The installer writes:

- `download_base_url`
- `endpoint`
- `x_token`

into `~/.obs-agent-connector/config.json`.
When no download source is supplied, the installer derives it from the endpoint root domain and verifies the selected package against `SHA256SUMS`.

## Discover

Auto-install missing plugins for detected local Agents:

```bash
obs-agent-connector discover
```

Update installed plugins and install any missing plugins in one run:

```bash
obs-agent-connector discover -u
```

Preview only:

```bash
obs-agent-connector discover --dry-run
```

Override stored defaults for a single run:

```bash
obs-agent-connector discover \
  --endpoint https://llm-openway.guance.com \
  --x-token agent_xxx \
  --yes
```

`discover` detects supported Agent commands in `PATH`, skips Agents whose plugins are already installed by default, and switches to update mode when `-u` is provided.
For new plugin installs it generates one `agid_<uuidv4-without-dashes>` `agent_id` and uses `<hostname>_<agent>_<YYYYMMDD>` as the default `agent_name`.
The output also shows the detected plugin version when it can be resolved from the local install layout.
Claude Desktop discovery looks for the macOS application bundle, the Linux
launcher, or the Windows MSIX package registered for the current account. The
plan lists the machine files and administrator authorization before installing or
updating them. `discover --update` refreshes an existing machine registration
and can repair an incomplete one.
Qoder is skipped until either `~/.qoder` or `~/.qoder-cn` has been created by the Agent.
OpenCode is also detected when `~/.config/opencode` already exists, even if `opencode` is not currently in `PATH`.
CodeBuddy is detected when the `codebuddy` command is in `PATH` or `~/.codebuddy` exists.
Cursor is detected when `~/.cursor` already exists, or when the Cursor CLI family is available in `PATH`. `cursor-agent` is preferred when multiple compatible Cursor binaries are present.
Dcode is detected when `dcode` or `deepagents-code` is available in `PATH`, or when `~/.deepagents` already exists. Telemetry collection requires Hooks v2 from Dcode 0.1.46 or later. Normal turns use `Stop`; locally validated Dcode 0.1.60 model/API failures use `SessionEnd(reason=other)` as terminal evidence and produce an error root Trace without fabricated LLM or usage data.
Grok Build is detected when `grok` is available in `PATH` or `~/.grok` exists. The built-in integration supports Grok Build CLI 1.0.5 or later in TUI and headless sessions. Versions known to be older than 1.0.5 are rejected; an unparseable version is allowed with a warning.
Kiro is detected when `kiro-cli` is available, `~/.kiro/session-index` exists, or the legacy `~/.kiro/sessions/cli` store exists. Kiro CLI telemetry uses an interactive V3 TTY session started with `kiro-cli chat --v3`. Default V2 and `--no-interactive` sessions do not load standalone global Hooks. Kiro IDE workspaces that invoke the connector with a session ID use the same modern journal. The IDE Prompt Submit Hook starts recovery for terminal turns that do not fire Stop. See [Kiro telemetry](plugins.md#kiro-telemetry).
Missing or invalid connector defaults are reported as `discover failed` errors.

## Status

Show one Agent plugin status:

```bash
obs-agent-connector status codex
```

The output includes:

- Agent name
- resolved command name
- whether the Agent is supported on the current platform
- whether the plugin is installed
- detected plugin version, when available
- runtime config path
- installed plugin path
- runtime `enabled` state for Agents that use a supported JSON config

For plugins such as `hermes`, whose runtime config is YAML, the `enabled` field is reported as `unsupported`.

`status claude-desktop` reports machine policy and runtime presence and the current
account's telemetry setting. `list` and `status claude-desktop` read the installed
machine runtime's version offline. The version shows `-` when it is unavailable.
`list` also displays the path to a verified machine policy.

QwenWork CN status includes read-only native token-flag diagnostics, usage
observation/source timestamps, separate trace/metric upload outcomes and pending
queue-file count. Unknown or stale evidence is explicit; HTTP acceptance is not
proof of backend storage. See [QwenWork diagnostics](product-research/qwenwork-cn.md#read-only-diagnostics).

## Config

List the current managed runtime config:

```bash
obs-agent-connector config codex list
```

Edit one or more runtime parameters:

```bash
obs-agent-connector config codex edit \
  --enabled=false \
  --endpoint=https://llm-openway.truewatch.com
```

Supported edit parameters:

| Parameter | Description |
| --- | --- |
| `--enabled=<true|false>` | Set runtime enabled state |
| `--endpoint` | Set the OBS / GTrace endpoint |
| `--trace-path` | Set the trace upload path |
| `--metrics-path` | Set the metrics upload path |
| `--x-token` | Set the `X-Token` header |
| `--header` | Add one HTTP header. Supports one or more `--header` parameters |
| `--tag` | Add one resource attribute. Supports one or more `--tag` parameters |
| `--capture-content` | Set content capture mode to `none`, `preview`, or `full` |
| `--max-chars` | Set the maximum captured characters |

Notes:

- `edit` merges the supplied values into the existing config and rewrites the file atomically
- supported Agents: `antigravity`, `claude`, `claude-desktop`, `codebuddy`, `codex`, `copilot-cli`, `copilot-vscode`, `cursor`, `dcode`, `dsh`, `grok`, `kiro`, `mimo`, `omp`, `pi`, `opencode`, `qoder`, `qwenwork-cn`, and `workbuddy`
- `hermes` and `openclaw` are excluded because they do not use the managed `gtrace.json` layout

## Install

With an endpoint and token configured, run
`obs-agent-connector install opencode --capture-content none` and restart OpenCode.
Use a compatible plugin build. Plugin v0.1.6 cannot load on OpenCode 2.6.7.
With the updated installer, omitting the flag retains the saved mode.
`update opencode` leaves configuration unchanged.

Install one Agent with stored connector defaults:

```bash
obs-agent-connector install codex
obs-agent-connector install copilot-cli
obs-agent-connector install copilot-vscode
obs-agent-connector install cursor
obs-agent-connector install dcode
obs-agent-connector install grok
obs-agent-connector install kiro
obs-agent-connector install omp
obs-agent-connector install pi
```

Install and manage the machine Hook policy for local Claude Desktop Code and
Cowork on macOS, Linux, and Windows. [Claude Desktop setup](plugins.md#claude-desktop)

```bash
obs-agent-connector install claude-desktop --dry-run
obs-agent-connector install claude-desktop
obs-agent-connector status claude-desktop
obs-agent-connector update claude-desktop
obs-agent-connector remove claude-desktop
```

OBS requests administrator authorization for the machine install, update, and
remove operations. The preview and status commands run as the current account.
`--yes` skips OBS confirmation. The operating system still checks authorization
through sudo on macOS and Linux or UAC on Windows when elevation is required.

Install the default built-in adapters:

```bash
obs-agent-connector install claude
obs-agent-connector install codebuddy
obs-agent-connector install codex
obs-agent-connector install copilot-cli
obs-agent-connector install copilot-vscode
obs-agent-connector install cursor
obs-agent-connector install dcode
obs-agent-connector install grok
obs-agent-connector install kiro
obs-agent-connector install omp
obs-agent-connector install pi
```

Override stored defaults or identity values:

```bash
obs-agent-connector install codex \
  --endpoint https://llm-openway.guance.com \
  --x-token agent_xxx \
  --agent-id agent_xxx \
  --agent-name production-codex \
  --yes
```

By default, `install` reuses the CLI download source recorded in `~/.obs-agent-connector/config.json`.
If that source is unavailable, `install` derives the installer base from `--endpoint`.
For example, `https://llm-openway.guance.com` maps to `https://static.guance.com/agent_plugins`, and `https://llm-openway.truewatch.com` maps to `https://static.truewatch.com/agent_plugins`.
Use `--static-base` when you need to override the installer base.
On Windows, Antigravity, Claude, CodeBuddy, Codex, GitHub Copilot, Cursor, Deep Agents Code, Grok Build, Kiro, OMP, Pi, QwenWork CN, and WorkBuddy register the current connector executable directly. External plugins use the PowerShell installer from the configured OSS or GitHub source.
Claude Desktop uses administrator authorization for its machine-level Hook policy.
Windows supports `antigravity`, `claude`, `claude-desktop`, `codebuddy`, `codex`, `copilot-cli`, `copilot-vscode`, `cursor`, `dcode`, `dsh`, `grok`, `kiro`, `mimo`, `omp`, `openclaw`, `opencode`, `pi`, `qoder`, `qwenwork-cn`, and `workbuddy`. Platform support describes connector installation and builds; product acceptance limits are listed in the [plugin matrix](plugins.md).
For Grok Build, installation creates the global trusted Hook file at `~/.grok/hooks/obs-agent-connector.json`. Restart Grok, or run `/hooks`, select the Hooks tab, and press `l` to reload it in an active session. Runtime config, Hook logs, and durable queue/upload state are stored under `~/.obs-agent-connector/grok/`.

For QwenWork CN, a normal install registers local Hooks and enables native token
reporting with `QODERCN_EXPOSE_TOKEN_USAGE=1` in `~/.qwenworkcn/.env`, preserving
unrelated entries. `--no-config` and explicitly disabled installs do not change
the dotenv file. Start a new conversation; restart the client if a worker has
already loaded its environment. Process-environment and project-local dotenv
overrides can take precedence; see the [QwenWork contract](product-research/qwenwork-cn.md).

When `--agent-id` or `--agent-name` are omitted, the CLI generates them automatically. The default generated `agent_id` uses the format `agid_<uuidv4-without-dashes>`.

Preview only:

```bash
obs-agent-connector install codex \
  --endpoint https://llm-openway.guance.com \
  --x-token agent_xxx \
  --agent-id agent_xxx \
  --agent-name production-codex \
  --dry-run
```

### GitHub Copilot

Install and manage the CLI and the new VS Code Copilot Harness independently:

```bash
obs-agent-connector install copilot-cli
obs-agent-connector status copilot-cli
obs-agent-connector config copilot-cli list
obs-agent-connector update copilot-cli
obs-agent-connector remove copilot-cli

obs-agent-connector install copilot-vscode
obs-agent-connector status copilot-vscode
obs-agent-connector config copilot-vscode list
obs-agent-connector update copilot-vscode
obs-agent-connector remove copilot-vscode
```

Each target has its own `~/.obs-agent-connector/<target>/gtrace.json`, upload settings, Agent identity, enabled state and ownership record. Their reported `agent_runtime` values are `copilot-cli` and `copilot-vscode`. Installing one does not configure the other.

The CLI target configures a scoped launch function. The VS Code target configures the Copilot-specific `chat.agentHost.copilot.runtimePath` and defaults an unset title strategy to `activeAgent`; it does not edit Shell profiles. Neither target modifies `~/.copilot/settings.json`. Content capture uses each target's process environment and adapter privacy settings. Explicit personal or enterprise privacy restrictions can prevent native body export even with connector `preview` or `full`. The old VS Code Local harness is outside this integration.

Both use native HTTPS OTLP through the same on-demand receiver process and port, with independent product routes and uploads. Removing or disabling one target leaves the other active. Open a new terminal for the CLI and fully restart VS Code after Harness setup. Updates preserve each target's GTrace and user settings with `--no-config`. See [Copilot activation and validation](product-research/copilot.md).

## Update

Update one installed plugin:

```bash
obs-agent-connector update codex
```

`update` intentionally requires a single Agent name.

Updates preserve existing configuration. Built-in adapters reconcile their Hooks with the current connector runtime; external plugins receive `--no-config`.
On Windows, external plugins use their PowerShell installer from the configured source. Built-in adapters refresh their registration through the connector. Both follow the same support matrix as `install` and preserve runtime configuration.

For `qoder`, the CLI also detects the local layout and passes the matching `--variant cn` or `--variant global` flag before running the installer.

## Enable And Disable

Enable one installed plugin:

```bash
obs-agent-connector enable codex
```

Disable one installed plugin:

```bash
obs-agent-connector disable codex
```

Preview the config change without writing:

```bash
obs-agent-connector disable codex --dry-run
```

`enable` and `disable` update the Agent runtime JSON config in place:

- `antigravity`, `claude`, `claude-desktop`, `codebuddy`, `codex`, `copilot-cli`, `copilot-vscode`, `cursor`, `dcode`, `grok`, `kiro`, `dsh`, `mimo`, `opencode`, `pi`, `qoder`, `qwenwork-cn`, and `workbuddy` set top-level `enabled`
- `openclaw` sets `plugins.entries.openclaw-otel-plugin.enabled`

`hermes` is not currently supported because its runtime config is YAML rather than a supported JSON `enabled` switch.

## Remove

Remove a built-in adapter, its managed Hooks, and its connector-managed files:

```bash
obs-agent-connector remove codex
```

Also remove legacy Agent-local configuration and upload state:

```bash
obs-agent-connector remove codex --purge-config
```

Preview removal:

```bash
obs-agent-connector remove codex --dry-run
```

For built-in Agents, `remove` deletes the connector's Hook registration and files
under `~/.obs-agent-connector/<agent>/` by default. `remove antigravity` keeps its
managed configuration and upload state unless `--purge-config` is supplied.
`remove claude-desktop` removes the two machine files and keeps per-user configuration. Add `--purge-config` where
supported to also delete legacy Agent-local configuration and upload state or
configuration owned by an external plugin.

## Version

Show the current version and check for a newer release:

```bash
obs-agent-connector version
```

Run self-update directly when a newer release is available:

```bash
obs-agent-connector version -u
```

`version` reads CLI metadata from `~/.obs-agent-connector/config.json`. The standard installer writes `download_base_url`, `endpoint`, and `x_token`, and later self-update commands use the same download source.

Skip the remote release check:

```bash
obs-agent-connector version --offline
```

## Uninstall

Uninstall the connector itself:

```bash
obs-agent-connector uninstall
```

Preview only:

```bash
obs-agent-connector uninstall --dry-run
```

Keep connector config:

```bash
obs-agent-connector uninstall --keep-config
```

Behavior:

- removes the current `obs-agent-connector` binary
- removes current-user registrations for Antigravity, Claude, CodeBuddy, Codex, GitHub Copilot, Cursor, Deep Agents Code, Grok Build, Kiro, OMP, Pi, QwenWork CN, and WorkBuddy, including compatible legacy plugin residue where applicable
- removes connector-managed per-user config, Hook logs, and upload state by default. A remaining Claude Desktop machine registration keeps its per-user config and shared Claude upload state.
- run `remove claude-desktop` before uninstalling to decommission the machine registration and stop its Hooks
- removes `~/.obs-agent-connector/config.json` by default
- keeps connector-managed global and per-Agent configuration when `--keep-config` is used; Hooks, logs, and upload state are still removed
- removes the installer-managed PATH export from `~/.zshrc`, `~/.bashrc`, or `~/.profile` when found
- removes the connector install directory from the Windows user PATH when present


### MiMo Code

`discover` recognizes the `mimo` executable or an existing MiMo config/data directory.
The default directories are `~/.config/mimocode` and `~/.local/share/mimocode`,
including on Windows (under the user home). Absolute `XDG_CONFIG_HOME` and
`XDG_DATA_HOME` override their respective roots. An absolute `MIMOCODE_HOME`
takes precedence and uses `<root>/config` and `<root>/data`; an empty root alone
is not a discovery signal. A relative `MIMOCODE_HOME` is invalid. OpenCode paths
and `OPENCODE_HOME` do not identify a MiMo installation.

```bash
obs-agent-connector install mimo
obs-agent-connector status mimo
obs-agent-connector update mimo
obs-agent-connector disable mimo
obs-agent-connector enable mimo
obs-agent-connector config mimo
obs-agent-connector remove mimo
```

This target requires a host-aware `opencode-otel-plugin` release supporting
`--variant mimo` (`-Variant mimo` on Windows). Older installers reject the variant;
the connector must not fall back to installing the OpenCode target. Development
validation uses local packaged artifacts until that release is available.

The connector passes the resolved directory as `MIMOCODE_CONFIG_DIR`. The plugin
installer owns registration in `mimocode.json` / `mimocode.jsonc` and runtime
configuration. Updates preserve telemetry configuration with `--no-config`.
Removal invokes the packaged unregistration helper before deleting plugin files,
and aborts if that helper fails. Node.js must remain available for removal.
By default `gtrace.json` is retained; `remove mimo --purge-config` deletes only
that telemetry configuration. Authentication, providers, memory and unrelated
plugin registrations are preserved. Supporting native installation does not fix
the separate missing LLM-input telemetry after tool calls.
