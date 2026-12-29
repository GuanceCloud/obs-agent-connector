# Plugin Matrix

`obs-agent-connector` contains built-in adapters for Antigravity, Claude, Claude Desktop, CodeBuddy, Codex, GitHub Copilot, Cursor, Deep Agents Code, Devin CLI and Devin Local, Grok Build, Kiro CLI, OMP, Pi, QwenWork CN, and WorkBuddy. Other Agents delegate installation and configuration generation to external plugin installers.

Built-in `invoke_agent` spans do not carry token usage. Attributable token usage remains on `llm` spans and drives token metrics. Kiro's aggregate billing credit remains on `invoke_agent` because it has no per-call attribution. Turn-only token usage without supported per-call attribution is omitted from exported spans.

## Supported Agents

| Agent | Edition | Installer | Default Config | Default Install Marker |
| --- | --- | --- | --- | --- |
| `antigravity` | Antigravity App 2.0, IDE, and CLI (`agy`) | Current connector | `~/.obs-agent-connector/antigravity/gtrace.json` | Named `obs-agent-connector` entry in `~/.gemini/config/hooks.json` |
| `claude` | Claude | Current connector | `~/.obs-agent-connector/claude/gtrace.json` | Managed Hooks in `~/.claude/settings.json` |
| `claude-desktop` | Claude Desktop local Code and Cowork on macOS, Linux, and Windows | Current connector | `~/.obs-agent-connector/claude-desktop/gtrace.json` | OBS machine policy drop-in and runtime |
| `codebuddy` | Tencent Cloud CodeBuddy / WorkBuddy Enterprise IDE Agent | Current connector | `~/.obs-agent-connector/codebuddy/gtrace.json` | Managed Hook in `~/.codebuddy/settings.json` |
| `codex` | Codex CLI, desktop Codex, and local ChatGPT Work | Current connector | `~/.obs-agent-connector/codex/gtrace.json` | Managed Hook and trust state in `$CODEX_HOME/hooks.json` / `$CODEX_HOME/config.toml` (defaults to `~/.codex`) |
| `copilot-cli` | GitHub Copilot CLI | Current connector | `~/.obs-agent-connector/copilot-cli/gtrace.json` | Scoped CLI launch function |
| `copilot-vscode` | New VS Code Copilot Harness; excludes the old Local harness | Current connector | `~/.obs-agent-connector/copilot-vscode/gtrace.json` | Copilot-specific runtime path and title preference |
| `cursor` | Cursor with automatic `~/.cursor` or Cursor CLI-family detection, preferring `cursor-agent` | Current connector | `~/.obs-agent-connector/cursor/gtrace.json` | Managed Hooks in `~/.cursor/hooks.json` |
| `dcode` | Deep Agents Code with Hooks v2 (`dcode` 0.1.46 or later); normal `Stop` plus failed `SessionEnd` terminal telemetry | Current connector | `~/.obs-agent-connector/dcode/gtrace.json` | Managed Hooks in `~/.deepagents/hooks.json` |
| `devin` | Official Devin CLI and Devin Local in Devin Desktop | Current connector | `~/.obs-agent-connector/devin/gtrace.json` | Six command hooks in the Devin user configuration |
| `grok` | Grok Build CLI 1.0.5+ TUI/headless | Current connector | `~/.obs-agent-connector/grok/gtrace.json` | Managed global Hook in `~/.grok/hooks/obs-agent-connector.json` |
| `kiro` | Kiro CLI V3 interactive TTY (`kiro-cli chat --v3`) and Kiro IDE workspaces with connector Hooks | Current connector | `~/.obs-agent-connector/kiro/gtrace.json` | Managed V3 global Hooks in `~/.kiro/hooks/obs-agent-connector.json` |
| `omp` | Oh My Pi 18.1.15+ | Current connector | `~/.obs-agent-connector/omp/gtrace.json` | `~/.omp/agent/extensions/obs-agent-connector.js` |
| `pi` | Pi Coding Agent 0.85.1+ | Current connector | `~/.obs-agent-connector/pi/gtrace.json` | Managed extension registered in `~/.pi/agent/settings.json` |
| `dsh` | DeepSeek Harness | Unix: `https://static.guance.com/agent_plugins/dsh-otel-plugin/install.sh` Windows: `https://static.guance.com/agent_plugins/dsh-otel-plugin/install-release.ps1` | `$DSH_HOME/gtrace.json` (default `~/.dsh/gtrace.json`) | `$DSH_HOME/profiles/<profile>/node_modules/dsh-otel-plugin` |
| `hermes` | Hermes | `https://static.guance.com/agent_plugins/hermes-otel-plugin/install.sh` | `$HERMES_HOME/config.yaml` (default `~/.hermes/config.yaml`) | `$HERMES_HOME/plugins/hermes-otel-plugin` |
| `opencode` | OpenCode with automatic config-directory detection | Unix: `https://static.guance.com/agent_plugins/opencode-otel-plugin/opencode-otel-plugin.tar.gz`  Windows: `https://static.guance.com/agent_plugins/opencode-otel-plugin/install-release.ps1` | `~/.config/opencode/gtrace.json` | `~/.config/opencode/plugins/opencode-otel-plugin` |
| `mimo` | MiMo Code using the host-aware OpenCode plugin with `--variant mimo` | Same package and release installer as `opencode` (requires a host-aware release) | `~/.config/mimocode/gtrace.json` | `~/.config/mimocode/plugins/opencode-otel-plugin` |
| `openclaw` | OpenClaw | Unix: `https://static.guance.com/agent_plugins/openclaw-otel-plugin/install.sh`  Windows: `https://static.guance.com/agent_plugins/openclaw-otel-plugin/install-release.ps1` | `~/.openclaw/openclaw.json` | `~/.openclaw/extensions/openclaw-otel-plugin` |
| `qoder` | Qoder with automatic CN/global detection | Unix: `https://static.guance.com/agent_plugins/qoder-otel-plugin/qoder-otel-plugin.tar.gz`  Windows: `https://static.guance.com/agent_plugins/qoder-otel-plugin/install-release.ps1` | `~/.qoder/gtrace.json` or `~/.qoder-cn/gtrace.json` | `~/.qoder/plugins/cache/qoder-marketplace/qoder-otel-plugin` or `~/.qoder-cn/plugins/cache/qoder-marketplace/qoder-otel-plugin` |
| `workbuddy` | WorkBuddy with automatic profile-directory detection | Built into `obs-agent-connector` | `~/.obs-agent-connector/workbuddy/gtrace.json` (legacy profile config remains readable) | `<profile>/settings.json` managed Hooks |
| `qwenwork-cn` | QwenWork CN domestic desktop on macOS, Linux and Windows; Windows AMD64 user smoke test passed, Linux/Windows ARM64 runtime unverified; [local Hook contract](product-research/qwenwork-cn.md) | Built into `obs-agent-connector` | `~/.obs-agent-connector/qwenwork-cn/gtrace.json` | `~/.qwenworkcn/settings.json` managed Hooks |

## Antigravity

Install `antigravity` once for the App, IDE, and CLI. The connector adds its named entry to the shared user-level `~/.gemini/config/hooks.json` and preserves other entries. Start a new session or restart the client to load the hooks.

```bash
obs-agent-connector install antigravity
obs-agent-connector status antigravity
obs-agent-connector update antigravity
obs-agent-connector disable antigravity
obs-agent-connector enable antigravity
obs-agent-connector remove antigravity
```

Updates refresh the hooks and retain the existing `gtrace.json`. Enable and disable toggle collection in that file. Removal deletes the connector's named hook entry and keeps managed configuration and upload state. Add `--purge-config` to remove those files.

Status warns if `ANTIGRAVITY_OTEL_ENABLED` enables native OpenTelemetry export alongside GTrace. Linux `agy 1.5.27` passed live loopback testing. `owl` verified the traces and all four metric families in Guance. [Telemetry design and verification matrix](product-research/antigravity.md)

## Kiro telemetry

The Kiro installer writes a global Hook file for CLI V3. For IDE workspaces, configure the connector's command Hooks under the workspace's `.kiro/hooks/` directory. The Hooks must pass the local session ID to the connector. See [Kiro Hook configuration](https://kiro.dev/docs/hooks/).

Prompt Submit starts a background worker for the submitted turn. The worker checks the matching session's `messages.jsonl` for up to 30 minutes. An explicit `turn_end` closes the turn, including when Cancel prevents Stop from firing. Stop and recovery share the same upload state, so each turn is reported once. Legacy CLI V3 journals continue to use Stop.

An explicit credit summary is reported as `gen_ai.usage.credit` on `invoke_agent`. Empty summaries leave Credits unknown and omit the attribute.

## Claude Desktop

### Managed registration

Run these commands from the account that uses Claude Desktop. OBS requests
administrator authorization as needed for install, update, and removal. It uses
sudo on macOS and Linux and a UAC prompt on Windows. `--yes` skips the OBS
confirmation. Start a new local Code or Cowork session after installing or updating.

```bash
obs-agent-connector install claude-desktop
obs-agent-connector status claude-desktop
obs-agent-connector update claude-desktop
obs-agent-connector remove claude-desktop
```

The machine registration uses the following directories.

| Platform | Machine directory | Runtime |
| --- | --- | --- |
| macOS | `/Library/Application Support/ClaudeCode` | `obs-agent-connector-claude-desktop` |
| Linux | `/etc/claude-code` | `obs-agent-connector-claude-desktop` |
| Windows | `%ProgramFiles%\ClaudeCode` | `obs-agent-connector-claude-desktop.exe` |

Within the machine directory, OBS writes
`managed-settings.d/50-obs-claude-desktop.json`. The first file-based deployment
opts into merging Claude Desktop's host policy. The CLI reports conflicts with
known device policy, a custom `policyHelper`, or file settings that disable
Hooks or prevent the required first-policy merge. Status reports machine-file
presence and the current account's telemetry setting. `list` shows the
policy path for a verified machine registration.
[Anthropic managed settings documentation](https://code.claude.com/docs/en/managed-settings)

Check a new local Code session and a new Cowork session to confirm Claude loads
the policy. Native Linux and Windows validation is pending for the RC. Windows
Cowork requires the Cowork service included in Anthropic's full Desktop
installer and a compatible Windows device.
[Anthropic Windows deployment requirements](https://support.claude.com/en/articles/12622703-deploy-claude-desktop-for-windows)

The Hook runs as the OS account running the Desktop session and requires `enabled: true` in that
account's Desktop `gtrace.json`. OBS writes this file with private account permissions.
Additional accounts can configure their own
destination and enable telemetry without administrator authorization after the
machine registration is installed.

```bash
obs-agent-connector config claude-desktop edit --enabled=true \
  --endpoint=https://llm-openway.guance.com --x-token=agent_xxx
```

`update claude-desktop` refreshes the machine files from the current OBS binary.
`remove claude-desktop` deletes the machine files and keeps the user configuration
and Claude upload ledger.
Machine Hooks with an enabled user configuration can continue collecting after a
plain `uninstall`. Run `remove claude-desktop` before uninstalling the
connector when decommissioning the machine registration.

### Telemetry

The machine Hooks run on `Stop` and `SessionEnd`. Recognized Desktop sessions
use `agent_runtime=claude-desktop` and a `claude_surface` resource attribute of
`code` or `cowork`. Terminal Claude CLI sessions use `agent_runtime=claude`.
The adapter reads only the Desktop configuration for its endpoint,
headers, enabled state, and content capture. Use `disable claude-desktop` to stop
Desktop exports for the current account.

An existing `claude` installation and the Desktop machine Hook can handle the
same local Code turn. Both adapters use the Claude upload ledger, including a
`state_dir` override from the existing Claude configuration. The ledger locks each
session and turn and records trace and metrics success separately.
Configure both adapters for the same destination when they handle the same
Code sessions. If the legacy Hook uploads first, it labels the recognized
Desktop session as `claude-desktop` and uses the legacy Hook's configuration.

Removing the legacy `claude` adapter while Desktop Hooks are present preserves
the shared upload ledger, including any `state_dir` override from a discarded
Claude config.

## Codex

Run `obs-agent-connector install codex` from the account that uses Codex.
The connector can use the Codex executable from a desktop installation to
register and trust the shared `Stop` Hook even when the shell cannot find
`codex` on PATH.

- macOS checks ChatGPT bundles in `/Applications` and `~/Applications`.
- Windows checks the existing per-user Codex executable locations, then uses
  `app\resources\codex.exe` from the registered `OpenAI.Codex` package when
  needed. The official Windows EXE installer registers this package.
- Linux checks `/usr/lib/chatgpt/resources/codex` for the official desktop
  packages.

Set `CODEX_BINARY` or `CODEX_CLI_PATH` to the executable's path for another layout.
Native desktop Hook execution on Windows and Linux still needs client validation.

The Hook collects completed turns from the CLI, desktop Codex, and local
ChatGPT Work. The `invoke_agent` span adds `codex_surface=cli`, `desktop`, or
`work` when the session metadata identifies the entry point. Filter by this
field to distinguish the three sources. `agent_runtime` identifies them as
`codex`, and `session_channel` retains the original channel.

## Hermes Home Directory

Hermes uses a non-empty `HERMES_HOME` for plugin discovery, installed-version detection,
configuration lookup, installation, updates, and removal. An unset or empty value
falls back to `~/.hermes`. A leading `~/` is expanded before passing the same home
to the plugin installer.

`discover` detects the Hermes command on PATH. If the command is unavailable to
the connector process, an existing `config.yaml` or installed plugin under the
selected Hermes home also identifies the target (`COMMAND` is `data-dir`). An
empty directory or an environment variable alone is not enough. A custom home
never falls back to another user's default profile.

```bash
export HERMES_HOME="$HOME/custom-hermes"
obs-agent-connector install hermes
obs-agent-connector update hermes
obs-agent-connector remove hermes
```

Updates preserve existing configuration with `--no-config`. Removal deletes only
the plugin under the selected home and keeps `config.yaml` unless `--purge-config`
is supplied. Use the same `HERMES_HOME` for each command.

## GitHub Copilot

`copilot-cli` and `copilot-vscode` independently manage GitHub Copilot CLI and the new VS Code Copilot Harness. Each has its own configuration, upload credentials, Agent ID/name, enabled state and reported runtime. The targets share the native OTel adapter code and one on-demand receiver process/port. Old Local, Microsoft consumer Copilot and other Harness providers are excluded.

The CLI target configures only its scoped Shell function. The VS Code target configures only the Copilot-specific native runtime shim and title preference. Neither target modifies `~/.copilot/settings.json`. OTel and content capture are configured only in the selected child process; the parent Shell, editor and independently launched programs receive no connector exporter environment. Descendant tools, MCP servers and Agents can still inherit the selected runtime environment. Explicit personal or enterprise privacy settings can prevent native body export even with connector `preview` or `full`; those settings are respected.

Open a new terminal after CLI setup and fully quit/restart VS Code after Harness setup. Each `gtrace.json` references the shared service through `receiver.configFile`, `receiver.caFile` and its own `receiver.endpoint`, ending in `/agents/copilot-cli` or `/agents/copilot-vscode`. Updates preserve each target's settings with `--no-config`. Removing one restores only its owned product entries and unregisters only its consumer; the other target keeps working.

The reported `agent_runtime` is the explicit target name, with `copilot.entrypoint=cli` or `vscode` on spans and derived metrics. Identity comes from the configured target route, not inferred from optional SDK resource fields. Native Trace IDs, existing Span IDs and explicit business parent relationships are retained. Separate native Traces remain separate even when they share a Session or interaction ID. Each invocation retains its available native input and output, including system-notification inputs and structured tool-call outputs; unavailable content is marked without inventing a reply. Native Token usage is retained. Model inputs remain native, subject to configured capture, category filtering, redaction and length limits. Known input wrappers are extracted only from `invoke_agent`; unknown layouts remain preserved and marked. There is no business Hook, session-history reader, JSONL input or durable telemetry queue.

Structured model inputs and outputs also receive previews derived after privacy filtering, including tool-call requests and responses. Workflow duration retains each native invocation's measured duration. Its metric timestamp is the actual collection time, keeping parent/child observations with identical native end times from overwriting one another; Span timestamps and Token metrics are unchanged.

A missing main `invoke_agent` input can be supplemented with the confirmed original user task under the exact target, configured Agent ID, Session and explicit interaction ID. This task input explains which user request the continuation serves. Each `llm` span keeps the actual input and output exported for that model call under the configured privacy policy; the association never replaces those messages with the user task. Root input messages, preview and GTrace observation remain consistent, with `copilot.input.source=interaction_user_input`, `copilot.input.native_state=missing` and source Trace/Span IDs. Existing inputs and child-Agent inputs are preserved. The privacy-filtered cache expires after 30 minutes and stays within the existing target memory limit; unavailable or ambiguous associations keep the input missing. See [Associated user input](product-research/copilot.md#associated-user-input).

For `copilot-vscode`, a full installation defaults an unset `chat.agentHost.experimental.titleGeneration` to `"activeAgent"`. Explicit choices and later user edits/deletion are preserved. Set `"utility"` to keep or restore utility naming; separate title Sessions, Traces and real Token usage can reappear. This experimental application-level preference affects only new Harness Sessions, including other providers, and does not guarantee lower cost. It does not configure CLI naming. See [title strategy, UI behavior and restoration](product-research/copilot.md#vs-code-title-strategy).

See [Copilot activation, recovery and validation](product-research/copilot.md) for configuration ownership, user-policy boundaries and platform acceptance limits.

## WorkBuddy Migration

For WorkBuddy registration, legacy-plugin migration, and runtime limitations, see
[the built-in WorkBuddy adapter](product-research/workbuddy.md).

## Devin

Install `devin` once for the official CLI and Devin Local in Devin Desktop. Discovery checks the CLI version and the bundled harness. Install a compatible build from the 3000 series, starting with 3000.5.20. Cloud sessions and legacy Cascade are outside the scope of this integration.

```bash
obs-agent-connector install devin
obs-agent-connector status devin
obs-agent-connector disable devin
obs-agent-connector enable devin
obs-agent-connector update devin --no-config
obs-agent-connector remove devin
```

The connector adds command handlers to `$XDG_CONFIG_HOME/devin/config.json` (default `~/.config/devin/config.json`) or `%APPDATA%\devin\config.json` on Windows. It preserves other hooks and JSONC comments. Restart the client after hook changes. Check `/hooks` and the managed handler count in `status devin`. The connector leaves project settings, Claude imports and native OpenTelemetry settings alone.

Use `--tag user_id=alias-42 --tag "user_name=Example User"` to label this installation. Devin reads these optional strings only from `resourceAttributes` in the managed `gtrace.json`. Both trace and metric resources carry the labels even with `--capture-content none`. The collector omits blank values and labels containing control characters, slashes, backslashes or credentials detected by the built-in filters. Use stable, non-sensitive aliases. Tags are visible in the install plan and configuration, and pending uploads retain their original labels across retries.

The collector reads committed local session data when available. On the root span, `devin_surface=cli` identifies the CLI and `devin_surface=desktop` identifies Devin Local. Missing or conflicting evidence leaves this attribute absent. Automatic attribution depends on the process model and platform. Windows supports installation and runtime toggling. Windows CLI attribution requires launcher pipe evidence and can use a shared console when a synchronous input read is pending. Desktop attribution requires a direct process pair from one supported installation. See [Devin telemetry](product-research/devin.md) for process evidence, isolated launches, privacy defaults, cached input accounting and the effect of missing PostToolUse events.

On cached calls, the connector reports the full context input once when the same message records a matching sum of uncached input, cache reads and cache writes. Without this evidence, input and total stay absent. Available output and cache counts still appear. Spans marked `devin.synthetic_duration=true` retain their position in the trace without contributing to `gen_ai.agent.operation.duration`. A turn can have operation counts without measured durations.

Updates refresh the hook commands and preserve the managed configuration. Removal unregisters those commands and deletes the managed Devin directory, including logs and pending uploads. Global `uninstall --keep-config` retains the managed configuration and discards logs and state.

## Grok Build

The Grok adapter uses a hybrid journal and transcript-replay design. Hook handlers return quickly after recording bounded evidence. A detached worker uses the matching `updates.jsonl` terminal record to normalize and upload a completed turn.

- `Stop` is a blocking gate and may fire repeatedly. The connector requires a matching durable `TurnCompleted` record, so a blocked or repeated `Stop` does not upload a partial turn.
- `StopFailure` and `StopCancelled` preserve explicit failure or cancellation evidence. A later `UserPromptSubmit`, `idle_prompt` notification, or `SessionEnd` also recovers terminal turns that did not receive a final observable Stop event.
- Exact per-call model and token fields are emitted when `ResponseStarted` and `ResponseCompleted` provide stable call evidence. When Grok exposes only a complete multi-call turn aggregate, the connector conservatively apportions it across the validated LLM calls, preserves the exact total, and marks each allocation with `gtrace.usage.estimated=true`.
- Skill and subagent spans require stable IDs or a high-confidence `SKILL.md` path. The connector does not infer relationships from timing alone.
- Grok's native External OpenTelemetry stream may run at the same time. It exports logs and metrics, while the connector provides GTrace traces and derived metrics; enabling both can produce overlapping telemetry volume.

The connector owns `~/.grok/hooks/obs-agent-connector.json` and `~/.obs-agent-connector/grok/`. It preserves other global and project Hook files. Restart Grok after installation, or run `/hooks`, select the Hooks tab, and press `l` to reload.

See [Grok Build telemetry product research](product-research/grok.md) for schema and validation details.

## OMP

OMP uses a bundled native extension and a built-in Go worker. Fully exit and restart the OMP process after installing or updating; `/reload-plugins` does not reload this JavaScript extension. See [OMP integration](product-research/omp.md) for profiles, event semantics, validation, and limitations.

## Pi

Pi uses a native lifecycle extension registered through the global `extensions` setting. The connector preserves unrelated settings and extensions, and `/reload` or a new session loads an installed update. A terminal snapshot is handed to one bounded built-in Go queue worker only on `agent_settled`. The adapter derives LLM duration from `before_provider_request` through assistant `message_end`, derives TTFT from the first streaming `message_update`, and omits TTFT when no qualifying stream event exists. The official Subagent extension is observed as a regular `subagent` tool; independently launched child Pi processes produce separate traces and are not linked to the parent trace. See [Pi telemetry product research](product-research/pi.md).

## Qoder Variants

Both `qoder` and `qoder-cn` use the same plugin installer:

| Agent | Behavior |
| --- | --- |
| `qoder` | Detects the local layout, sets `QODER_HOME`, and passes `--variant cn` or `--variant global` |
| `qoder-cn` | Legacy compatibility target that forces the CN layout with `QODER_HOME=~/.qoder-cn` and `--variant cn` |

Qoder discovery requires an existing `~/.qoder` or `~/.qoder-cn` directory. If neither directory exists, the Agent is treated as not installed and its plugin is not installed.

This prevents the international and China editions from overwriting each other's plugin files and configuration.

## Windows Support

Windows installation and update are currently supported only for:

- `antigravity`
- `claude`
- `claude-desktop`
- `codex`
- `copilot-cli`
- `copilot-vscode`
- `cursor`
- `dcode`
- `devin`
- `grok`
- `kiro`
- `omp`
- `pi`
- `codebuddy`
- `dsh`
- `mimo`
- `opencode`
- `openclaw`
- `qoder`
- `qwenwork-cn`
- `workbuddy`

Antigravity, Claude, CodeBuddy, Codex, GitHub Copilot, Cursor, Deep Agents Code, Devin CLI and Devin Local, Grok Build, Kiro, OMP, Pi, QwenWork CN, and WorkBuddy register the current connector executable directly. Claude Desktop registers a machine-level policy and runtime with administrator authorization. External plugins download their PowerShell installer from the configured OSS or GitHub source.
If a user tries `install` or `update` with an unsupported Agent, the CLI returns a friendly error with the supported Windows Agent list.

## Install Parameters

Bootstrap stores shared defaults for `Endpoint` and `X-Token` in `~/.obs-agent-connector/config.json`.
At plugin install time, the CLI uses:

| Value | Source | Plugin Argument |
| --- | --- |
| `Endpoint` | `config.json` or `--endpoint` override | `--endpoint` |
| `X-Token` | `config.json` or `--x-token` override | `--x-token` |
| `Agent ID` | auto-generated `agid_<uuidv4-without-dashes>` or `--agent-id` override | `--tag agent_id=<value>` |
| `Agent Name` | `<hostname>_<agent>_<YYYYMMDD>` or `--agent-name` override | `--tag agent_name=<value>` |

The built-in Antigravity, Claude, Claude Desktop, CodeBuddy, Codex, GitHub Copilot, Cursor, Deep Agents Code, Devin CLI and Devin Local, Grok Build, Kiro, OMP, Pi, QwenWork CN, and WorkBuddy adapters accept `--trace-path`, `--metrics-path`, one or more `--header` parameters, one or more `--tag` parameters, `--capture-content`, `--max-chars`, `--enable`, and `--disable`. Values are merged into the existing `gtrace.json`, and unknown fields remain unchanged.

All built-in adapters support [category-level capture and redaction rules](telemetry-privacy.md) in the shared connector config.

Built-in Hook adapters write structured Hook logs to `~/.obs-agent-connector/<agent>/gtrace-hooks.json`; Copilot uses the shared receiver instead. For adapters with a legacy configuration layout, Agent-local configs are read as a compatibility fallback and are migrated into the managed directory when an install or config edit writes new values.

The CLI always uses `--type gtrace`.

## External Plugin Installer Contract

All external OTEL plugins follow one installer contract. The connector downloads
the platform installer and passes only the common telemetry arguments (`latest`,
`--type gtrace`, endpoint, token, tags, and plugin-specific options). The
installer is responsible for resolving its own release archive, verifying its
checksum, installing into the Agent profile, and merging Agent-local runtime
configuration. The connector must not inject `--source`, construct a plugin
archive URL, or write an external plugin's private configuration.

This keeps OSS and GitHub Release delivery interchangeable and makes Unix and
Windows installers equivalent. New external plugins should implement
`install.sh`, `install-release.sh`, and `install-release.ps1` against this
contract and add a regression test for the generated command.

## Runtime Toggle

`enable <agent>` and `disable <agent>` change the plugin runtime switch without reinstalling:

| Agent | Updated JSON path |
| --- | --- |
| `claude` | `enabled` |
| `claude-desktop` | `enabled` |
| `codebuddy` | `enabled` |
| `codex` | `enabled` |
| `copilot-cli`, `copilot-vscode` | `enabled` |
| `cursor` | `enabled` |
| `dcode` | `enabled` |
| `devin` | `enabled` |
| `antigravity` | `enabled` |
| `grok` | `enabled` |
| `kiro` | `enabled` |
| `omp` | `enabled` |
| `pi` | `enabled` |
| `dsh` | `enabled` |
| `mimo` | `enabled` |
| `opencode` | `enabled` |
| `openclaw` | `plugins.entries.openclaw-otel-plugin.enabled` |
| `qoder` | `enabled` |
| `workbuddy` | `enabled` |
| `qwenwork-cn` | `enabled` |

`hermes` is not included because its runtime config is `$HERMES_HOME/config.yaml` (default `~/.hermes/config.yaml`).

CodeBuddy accepts both legacy IDE `index.json` plus `messages/` transcripts and CodeBuddy Code CLI JSONL sessions through the same managed Hooks. No conversion script or version-specific configuration is required. See [CodeBuddy transcript semantics](product-research/codebuddy.md) for terminal states, token deduplication, and timing limits.
