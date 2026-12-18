# obs-agent-connector Usage Guide

## Overview

`obs-agent-connector` is a CLI for installing, discovering, updating, enabling, disabling, and removing OBS / GTrace plugins across supported AI Agents.

Supported Agents:

- `claude`
- `claude-desktop`
- `codebuddy`
- `codex`
- `copilot-cli`
- `copilot-vscode`
- `cursor`
- `dcode`
- `dsh`
- `grok`
- `hermes`
- `kiro`
- `mimo`
- `omp`
- `opencode`
- `openclaw`
- `pi`
- `qoder`
- `qwenwork-cn`
- `workbuddy`

Notes:

- `qoder` automatically detects global vs CN layouts
- Windows currently supports `claude`, `claude-desktop`, `codebuddy`, `codex`, `copilot-cli`, `copilot-vscode`, `cursor`, `dcode`, `dsh`, `grok`, `kiro`, `mimo`, `omp`, `openclaw`, `opencode`, `pi`, `qoder`, `qwenwork-cn`, and `workbuddy`

## Install obs-agent-connector

### macOS / Linux

Recommended bootstrap command:

```bash
curl -fsSL -O https://static.guance.com/obs-agent-connector/install.sh && \
sh install.sh \
  --endpoint=https://llm-openway.guance.com \
  --x-token=agent_xxx
```

What the installer does:

- downloads the correct binary for the current platform
- verifies `SHA256SUMS`
- writes `~/.obs-agent-connector/config.json`
- updates `PATH` when possible
- removes the downloaded `install.sh` after installation

### Windows

PowerShell example:

```powershell
Invoke-WebRequest -Uri "https://static.guance.com/obs-agent-connector/install.ps1" -OutFile "install.ps1"
.\install.ps1 -Endpoint "https://llm-openway.guance.com" -XToken "agent_xxx"
```

## Connector Config

Default config file:

```text
~/.obs-agent-connector/config.json
```

Typical content:

```json
{
  "download_base_url": "https://static.guance.com/obs-agent-connector",
  "plugin_source": "oss",
  "plugin_base_url": "https://static.guance.com/agent_plugins",
  "endpoint": "https://llm-openway.guance.com",
  "x_token": "agent_xxx"
}
```

Field reference:

| Field | Description |
| --- | --- |
| `download_base_url` | Download base URL for the connector itself, including metadata and binary packages |
| `plugin_source` | Agent plugin source, currently `oss` or `github` |
| `plugin_base_url` | Base URL used for Agent plugin downloads; OSS defaults to `agent_plugins`. With `plugin_source=github`, it may be an organization root or an exact `.../<plugin>/releases/download/<tag>` URL for RC validation. |
| `endpoint` | OBS / GTrace ingest endpoint |
| `x_token` | Authentication token |

Behavior notes:

- reinstalling the connector merges known values into the existing `config.json` and preserves unknown fields
- if `plugin_source` is omitted, it defaults to `oss`

## Installer Script Parameters

### `install.sh`

```bash
install.sh [--version <tag|latest>] \
           [--install-dir <path>] \
           [--config-dir <path>] \
           [--download-base-url <url>] \
           [--endpoint <url>] \
           [--x-token <token>] \
           [--plugin-source <oss|github>] \
           [--plugin-base-url <url>] \
           [--binary-only]
```

Parameters:

| Parameter | Description |
| --- | --- |
| `--version` | Install a specific connector version. Default: `latest` |
| `--install-dir` | Directory for the connector binary |
| `--config-dir` | Config directory. Default: `~/.obs-agent-connector` |
| `--download-base-url` | Download base for the connector binary and metadata |
| `--endpoint` | OBS / GTrace endpoint |
| `--x-token` | Authentication token |
| `--plugin-source` | Plugin source, `oss` or `github` |
| `--plugin-base-url` | Base URL for plugin downloads |
| `--binary-only` | Update the binary only and skip writing `config.json` |

Default behavior:

- if `--download-base-url` is omitted, it is derived from `--endpoint`  
  Example: `https://llm-openway.guance.com` -> `https://static.guance.com/obs-agent-connector`
- if `--plugin-source` is omitted, the default is `oss`
- if `plugin_source=oss` and `--plugin-base-url` is omitted, the value is derived from `download_base_url` and ends in `/agent_plugins`
- legacy OSS base URLs without `/agent_plugins` are normalized automatically

### `install.ps1`

```powershell
install.ps1 [-Version <tag|latest>] `
            [-InstallDir <path>] `
            [-ConfigDir <path>] `
            [-DownloadBaseUrl <url>] `
            [-PluginSource <oss|github>] `
            [-PluginBaseUrl <url>] `
            [-Endpoint <url>] `
            [-XToken <token>] `
            [-BinaryOnly] `
            [-NoPathUpdate]
```

Additional parameter:

| Parameter | Description |
| --- | --- |
| `-NoPathUpdate` | Skip updating the user PATH |

## Command Summary

```bash
obs-agent-connector list
obs-agent-connector status codex
obs-agent-connector discover
obs-agent-connector discover -u
obs-agent-connector install codex
obs-agent-connector install codebuddy
obs-agent-connector install cursor
obs-agent-connector install dcode
obs-agent-connector config codex list
obs-agent-connector config codex edit --enabled=false --endpoint=https://llm-openway.truewatch.com
obs-agent-connector install opencode
obs-agent-connector update codex
obs-agent-connector enable codex
obs-agent-connector disable codex
obs-agent-connector remove codex
obs-agent-connector uninstall
obs-agent-connector install workbuddy
obs-agent-connector install dsh
obs-agent-connector version
obs-agent-connector version -u
```

## `list`

Show installed plugins:

```bash
obs-agent-connector list
```

The output includes:

- Agent name
- plugin version, when it can be detected
- runtime config path
- installed plugin path

If the version cannot be derived from the local layout or plugin manifest, the version column shows `-`.

Claude, Claude Desktop, CodeBuddy, Codex, GitHub Copilot, Cursor, Deep Agents Code, Grok Build, Kiro, OMP, Pi, QwenWork CN, and WorkBuddy use built-in runtimes. Other Agents use their external plugins.

## `status`

Show one Agent plugin status:

```bash
obs-agent-connector status codex
```

The output includes:

- resolved Agent command
- platform support
- install state
- detected version
- config path
- plugin path
- runtime `enabled` state when the Agent uses a supported JSON config

For `hermes`, `enabled` is shown as `unsupported` because its runtime config is YAML.

## `config`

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

Parameters:

| Parameter | Description |
| --- | --- |
| `--enabled=<true|false>` | Set the runtime enabled state |
| `--endpoint` | Set the OBS / GTrace endpoint |
| `--trace-path` | Set the trace upload path |
| `--metrics-path` | Set the metrics upload path |
| `--x-token` | Set the `X-Token` header |
| `--header` | Add one HTTP header. Supports one or more `--header` parameters |
| `--tag` | Add one resource attribute. Supports one or more `--tag` parameters |
| `--capture-content` | Set content capture to `none`, `preview`, or `full` |
| `--max-chars` | Set the maximum captured characters |

Notes:

- `list` prints the current managed `gtrace.json` values
- `edit` merges the supplied values into the existing config and rewrites the file
- built-in adapters write `~/.obs-agent-connector/<agent>/gtrace.json`; an existing Agent-local config is used as the migration source when necessary
- supported Agents: `claude`, `claude-desktop`, `codebuddy`, `codex`, `copilot-cli`, `copilot-vscode`, `cursor`, `dcode`, `dsh`, `grok`, `kiro`, `mimo`, `omp`, `pi`, `opencode`, `qoder`, `qwenwork-cn`, and `workbuddy`
- `hermes` and `openclaw` are not supported by this command

## `discover`

### Install missing plugins

```bash
obs-agent-connector discover
```

### Sync all detected Agents

This mode:

- updates plugins that are already installed
- installs plugins that are missing

```bash
obs-agent-connector discover -u
```

Also supported:

```bash
obs-agent-connector discover --update
```

### Parameters

| Parameter | Description |
| --- | --- |
| `--endpoint` | Override the configured endpoint for this run |
| `--x-token` | Override the configured token for this run |
| `--static-base` | Override the plugin download base URL for this run |
| `--yes` | Skip confirmation |
| `--dry-run` | Print the plan only |
| `-u`, `--update` | Update installed plugins and install missing plugins in one pass |

### Behavior

- discovers supported local Agents
- installs missing plugins by default
- switches to sync mode when `-u` or `--update` is used
- auto-generates:
  - `agent_id` as `agid_<32 lowercase hex chars>`
  - `agent_name` as `<hostname>_<agent>_<YYYYMMDD>`
- shows detected plugin versions in the output
- only includes `qoder` when `~/.qoder` or `~/.qoder-cn` already exists
- includes `cursor` when `~/.cursor` already exists, even if the Cursor CLI is not in `PATH`
- prefers `cursor-agent` when multiple compatible Cursor CLI binaries are present
- includes `dcode` when the Dcode command is available or `~/.deepagents` already exists
- Dcode normal turns use `Stop`; failed sessions use `SessionEnd(reason=other)` and omit unsupported provider error details, LLM spans, and usage data
- Kiro telemetry requires `kiro-cli chat --v3` in an interactive TTY; default V2 and non-interactive modes do not load the managed global Hooks
- also includes `opencode` when `~/.config/opencode` already exists, even if `opencode` is not in `PATH`
- only includes `workbuddy` when the WorkBuddy profile directory already exists, for example `~/.workbuddy`

Example:

```bash
obs-agent-connector discover \
  --endpoint https://llm-openway.guance.com \
  --x-token agent_xxx \
  --yes
```

## `uninstall`

Uninstall the connector itself:

```bash
obs-agent-connector uninstall
```

Parameters:

| Parameter | Description |
| --- | --- |
| `--yes` | Skip confirmation |
| `--dry-run` | Print the uninstall plan only |
| `--keep-config` | Keep global and per-Agent connector-managed configuration |

Behavior:

- removes the current connector binary
- removes per-user built-in adapters, including Pi, and compatible legacy plugin residue where applicable
- removes connector-managed per-Agent config, Hook logs, and upload state by default
- keeps Claude Desktop's account config and shared Claude upload state while its machine files are present. Run `remove claude-desktop` before uninstalling to remove the machine files.
- removes the global connector config by default
- with `--keep-config`, preserves global and per-Agent config while still removing Hooks, logs, and upload state
- removes the PATH entry previously added by the installer when it can be identified
- on Windows, schedules self-delete after the process exits

## `install`

Install a single Agent plugin:

```bash
obs-agent-connector install codex
obs-agent-connector install cursor
obs-agent-connector install dcode
obs-agent-connector install kiro
obs-agent-connector install pi
```

Install a built-in adapter with the ordinary command:

```bash
obs-agent-connector install claude
obs-agent-connector install codebuddy
obs-agent-connector install codex
obs-agent-connector install cursor
obs-agent-connector install dcode
obs-agent-connector install kiro
obs-agent-connector install pi
```

Parameters:

| Parameter | Description |
| --- | --- |
| `--endpoint` | Set the OBS / GTrace endpoint |
| `--x-token` | Set the authentication token |
| `--agent-id` | Override the generated `agent_id` |
| `--agent-name` | Override the generated `agent_name` |
| `--trace-path` | Override the Trace upload path for a built-in adapter |
| `--metrics-path` | Override the Metrics upload path for a built-in adapter |
| `--header` | Add one built-in adapter HTTP header. Supports one or more `--header` parameters |
| `--tag` | Add one resource attribute. Supports one or more `--tag` parameters |
| `--capture-content` | Set built-in adapter content capture to `none`, `preview`, or `full` |
| `--max-chars` | Set the built-in adapter content length limit |
| `--enable` / `--disable` | Set the runtime enabled state |
| `--static-base` | Override the external plugin download base URL |
| `--yes` | Skip confirmation |
| `--dry-run` | Print the install plan and command preview only |

Example:

```bash
obs-agent-connector install codex \
  --endpoint https://llm-openway.guance.com \
  --x-token agent_xxx \
  --agent-id agid_550e8400e29b41d4a716446655440000 \
  --agent-name prod_codex \
  --yes
```

Notes:

- if `--agent-id` is omitted, the CLI generates `agid_<uuidv4-without-dashes>`
- if `--agent-name` is omitted, the CLI generates `<hostname>_<agent>_<YYYYMMDD>`
- `install` accepts a single Agent target only
- Claude installation replaces legacy `claude-otel-plugin` Hook entries and preserves unrelated `Stop` and `SessionEnd` Hooks
- `install claude-desktop` registers machine Hooks for local Code and Cowork with administrator authorization on macOS, Linux, and Windows. [Claude Desktop setup](plugins.md#claude-desktop)
- CodeBuddy installation replaces legacy `codebuddy-hook` entries and preserves unrelated `Stop` and `SessionEnd` Hooks
- Codex installation replaces legacy `codex-otel-plugin` Hook entries, updates managed Stop Hooks, and preserves unrelated Hook entries
- Codex installation, discovery, runtime state, trust, and removal use `CODEX_HOME`; when it is unset, they use `~/.codex`
- Dcode installation manages Hooks v2 in `~/.deepagents/hooks.json` and preserves unrelated Hook groups and handlers; start a new session or run `/reload` after installation; failed sessions with `SessionEnd(reason=other)` produce an error root Trace without fabricated LLM or usage data
- Kiro installation manages `~/.kiro/hooks/obs-agent-connector.json`, preserves unrelated entries in that file, and replays the exact modern or legacy terminal session selected by the Hook session ID; the supported launch mode is `kiro-cli chat --v3` in an interactive TTY
- existing runtime configuration and upload state are preserved unless explicitly changed or purged

## `update`

Update a single installed plugin:

```bash
obs-agent-connector update codex
```

Parameters:

| Parameter | Description |
| --- | --- |
| `--static-base` | Override the plugin download base URL for this run |
| `--yes` | Skip confirmation |
| `--dry-run` | Print the update plan and command preview only |

Notes:

- `update` accepts a single Agent target only
- the command preserves the existing runtime config
- built-in adapters reconcile their managed Hooks or extensions without modifying `~/.obs-agent-connector/<agent>/gtrace.json`
- external plugin installers receive `--no-config`

## `enable` / `disable`

Enable a plugin:

```bash
obs-agent-connector enable codex
```

Disable a plugin:

```bash
obs-agent-connector disable codex
```

Parameters:

| Parameter | Description |
| --- | --- |
| `--dry-run` | Print the config change without writing it |

Notes:

- these commands update the Agent runtime config in place
- currently supported: `claude`, `claude-desktop`, `codebuddy`, `codex`, `copilot-cli`, `copilot-vscode`, `cursor`, `dcode`, `dsh`, `grok`, `kiro`, `mimo`, `omp`, `openclaw`, `opencode`, `pi`, `qoder`, `qwenwork-cn`, and `workbuddy`
- `hermes` is not supported because its runtime config is YAML, not the JSON `enabled` structure handled by this CLI

## `remove`

Remove a plugin:

```bash
obs-agent-connector remove codex
```

Also remove legacy Agent-local or external plugin configuration:

```bash
obs-agent-connector remove codex --purge-config
```

Parameters:

| Parameter | Description |
| --- | --- |
| `--yes` | Skip confirmation |
| `--dry-run` | Print the removal plan only |
| `--purge-config` | Also remove legacy Agent-local or external plugin config and built-in upload state |

Notes:

- built-in removal deletes connector-owned user files. Antigravity keeps its managed configuration and upload state unless `--purge-config` is supplied. `remove claude-desktop` removes the machine policy and runtime and keeps the per-user configuration.
- legacy Agent-local and external plugin configuration is kept unless `--purge-config` is supplied
- `remove` accepts a single Agent target only
- `remove claude` and `remove codebuddy` preserve unrelated entries in their settings files. If Desktop Hooks remain, `remove claude` keeps Claude's shared upload ledger and `state_dir`.
- `remove dcode` removes connector-owned handlers from `~/.deepagents/hooks.json` and preserves unrelated Hook groups and handlers
- `remove kiro` removes connector-owned entries from `~/.kiro/hooks/obs-agent-connector.json` and preserves unrelated entries
- `remove codex` removes connector-owned Codex Hooks and trust state and also attempts to clean legacy `codex-otel-plugin` residue without blocking removal on legacy cleanup failures

## `version`

Show the current version and check the latest release:

```bash
obs-agent-connector version
```

Run self-update immediately:

```bash
obs-agent-connector version -u
```

Show local version only:

```bash
obs-agent-connector version --offline
```

Parameters:

| Parameter | Description |
| --- | --- |
| `-u` | Update the connector to the latest release |
| `--offline` | Skip remote release checks |

Notes:

- `version` reads `download_base_url` from `config.json`
- for OSS installs, the latest version is read from `latest.txt`
- for GitHub installs, the latest version is resolved through the GitHub Releases latest API so version checks are not pinned to an old tag
- `version -u` downloads and replaces the current platform binary

## Windows Support

Supported Agents on Windows:

- `claude`
- `claude-desktop`
- `codebuddy`
- `codex`
- `copilot-cli`
- `copilot-vscode`
- `cursor`
- `dcode`
- `dsh`
- `grok`
- `kiro`
- `mimo`
- `omp`
- `pi`
- `opencode`
- `openclaw`
- `qoder`
- `qwenwork-cn`
- `workbuddy`

Notes:

- built-in adapters register the current connector executable directly. Claude Desktop registers machine Hooks with administrator authorization.
- external plugins use the PowerShell installer from the configured OSS or GitHub source
- unsupported Agents return a friendly error

## GitHub Copilot Notes

Use `copilot-cli` for GitHub Copilot CLI and `copilot-vscode` for the new VS Code Copilot Harness. The old Local harness is excluded. Each target has separate configuration, upload credentials, Agent identity, enabled state and reported `agent_runtime`. Install only the target you need, or install both:

```bash
obs-agent-connector install copilot-cli
obs-agent-connector install copilot-vscode
```

The CLI target adds a marked launch function to supported Shell profiles. The VS Code target configures its Copilot-specific native runtime path and defaults an unset title strategy to `activeAgent`; it does not edit Shell profiles. Neither target modifies `~/.copilot/settings.json`. These launchers enable native HTTPS OTLP and content capture only in their selected child process, followed by each adapter's privacy policy. Explicit personal or enterprise privacy restrictions are respected and can prevent native body export even with connector `preview` or `full`. The parent Shell and editor receive no connector exporter environment; descendant tools, MCP servers and Agents can still inherit the Copilot environment.

Both targets share one receiver process and port, with independent `/agents/copilot-cli` and `/agents/copilot-vscode` routes. The receiver starts automatically on demand and adapts native telemetry to GTrace. No collection Hook, native JSONL reader or durable telemetry queue is installed.

Open a new terminal window or tab for the CLI; restarting Copilot in the same terminal does not load the launch function. Fully quit and reopen VS Code for the Harness runtime-path change. Updates preserve each target's GTrace and user settings while refreshing generated launchers and target fingerprints. Removal restores only the selected target's still-owned product entries and unregisters only its receiver consumer. The other target keeps working. Close old terminals after CLI removal to unload their function.

See [Copilot setup and validation](product-research/copilot.md) for target selection, recovery, resource limits and pending platform/GUI acceptance, and [Shared OTLP receiver](receiver.md) for listener configuration and service lifecycle.

## Qoder Notes

`qoder` automatically detects the local layout:

| Layout | Directory |
| --- | --- |
| Global | `~/.qoder` |
| China | `~/.qoder-cn` |

Behavior:

- install uses the correct `--variant global` or `--variant cn`
- discovery skips `qoder` until one of the directories exists
- `qoder-cn` is kept as a compatibility target, but `qoder` is the preferred public target

## Common Examples

### Initialize the connector and save shared defaults

```bash
curl -fsSL -O https://static.guance.com/obs-agent-connector/install.sh && \
sh install.sh \
  --endpoint=https://llm-openway.guance.com \
  --x-token=agent_xxx
```

### Install missing plugins for detected Agents

```bash
obs-agent-connector discover
```

### Sync all detected Agents

```bash
obs-agent-connector discover -u --yes
```

### Install one plugin

```bash
obs-agent-connector install qoder --yes
```

### Update one plugin

```bash
obs-agent-connector update codex --yes
```

### Disable a plugin

```bash
obs-agent-connector disable codex
```

### Remove a plugin but keep its config

```bash
obs-agent-connector remove codex --yes
```

### Check version and update the connector itself

```bash
obs-agent-connector version
obs-agent-connector version -u
```

## Additional Notes

- runtime config content is owned by the matching built-in or external Agent installer, not by connector command handlers
- plugin version detection is best-effort; if the plugin layout changes, the version column may show `-`
- the installer verifies package integrity and stops on checksum failures
