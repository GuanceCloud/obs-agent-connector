# Telemetry privacy

For built-in Agents, merge the top-level `privacy` object into
`~/.obs-agent-connector/config.json` (or the file selected by
`OBS_AGENT_CONNECTOR_CONFIG`). Preserve other settings. Configure host
transcripts and independent exporters, including plugins and native Codex
and Grok telemetry, separately.

## Capture modes and categories

Category names are case-sensitive. All six are enabled by default.

| Category | What it covers when available |
| --- | --- |
| `userInput` | User prompts |
| `assistantOutput` | Assistant replies and reasoning |
| `toolArguments` | Tool arguments and commands |
| `toolResults` | Tool results and tool errors |
| `systemInstructions` | System and developer instructions |
| `attachments` | Attachment content such as images |

Set `captureContent` in the Agent's runtime config. Both `preview` and `full`
apply privacy rules. `none` disables all content capture and content-based
risk checks. Identity and environment metadata such as work email, host,
working directory and session ID can still be sent.

- **Filter one category** with `"category": "userInput"` inside a rule.
- **Disable a category** with `"categories": {"userInput": false}` alongside
  `rules`. This skips capture and risk checks for prompts, including previews
  and copies in later messages.

## Replace only the matching digits

Save this as `privacy-test.json` to try a Codex-only rule.

```json
{
  "privacy": {
    "agents": {
      "codex": {
        "rules": [{
          "id": "test-number",
          "category": "userInput",
          "pattern": "\\b[0-9]{12}\\b",
          "action": "replace",
          "replacement": "[BANK_CARD]"
        }]
      }
    }
  }
}
```

In a prompt, `number 123456789012` becomes `number [BANK_CARD]`. This rule
leaves the same digits in answers, commands and tool results unchanged.

### Check a policy locally

```sh
OBS_AGENT_CONNECTOR_CONFIG=./privacy-test.json obs-agent-connector config privacy check
```

The check validates all overrides locally without starting an Agent or
contacting an endpoint. After merging, run `obs-agent-connector config privacy check`
on the active file. Verify the result with a synthetic prompt. A valid rule
can still miss the Agent, field or text.

## Shared settings and agent overrides

Use `privacy.defaults` for all built-in Agents. Under `privacy.agents.<key>`,
override individual switches or rules. For example, to mask email addresses
everywhere and disable tool results only in Claude Desktop, use these settings.

```json
{
  "privacy": {
    "defaults": {"rules": [{"id": "email-address", "enabled": true}]},
    "agents": {"claude-desktop": {"categories": {"toolResults": false}}}
  }
}
```

Rules run in array order within each layer, starting with Agent rules,
then shared rules, then remaining built-ins. Reuse an `id` to override a rule.
Omitted fields, including `enabled`, retain their inherited values.

New rules default to enabled. Each needs a unique `id`, an `action` and at
least one selector. **All supplied selectors must match.**

- `category` selects the source, even in later message history.
- `fieldPath` selects a [field](#find-the-field-path). Pair
  `gen_ai.tool.call.arguments.customer.number` with `"pattern": "[0-9]{12}"`
  to edit only matching digits in that field.
- `pattern` matches scalar values using Go regular expressions. Double
  backslashes in JSON. Omit the pattern to act on the whole selected value.

| Action | Effect |
| --- | --- |
| `mask` | Write `[REDACTED]` for each match. |
| `replace` | Write the literal `replacement` for each match. |
| `drop` | Remove the entire value, even for a partial match. |
| `keep` | Preserve the value or match. On a container this skips implicit credential masking below it. Explicit child rules still apply. |

The first matching whole-field rule takes precedence over patterns on that
value. Patterns match the original text. Earlier matches win overlaps,
except that any matching pattern with `drop` removes the value.

## Built-in rules

Credential checks are enabled by default for `credential-key`,
`credential-private-key-block`, `credential-private-key-remainder`,
`credential-header`, `credential-assignment`, `credential-bearer` and
`credential-token`. **A finding does not guarantee masking.** Some fields
only report credentials by default. Configure a rule explicitly by ID to
apply its action there.

Opt in with `"enabled": true` for `phone-number`, `email-address`,
`ipv4-address` or `credential-jwt` to mask matches. IPv4 can match version
numbers and JWT checks only the token shape. Set `"enabled": false` to
disable a rule and its findings. Other rules may still match.

## Risk findings

Add `riskType` to a custom rule to report matches. IDs and risk types accept
1–64 ASCII letters, digits, underscores or hyphens. Detection runs before
redaction and clipping, so even `keep` and `drop` can produce findings.
The span attribute `gtrace.risk.findings` records up to 32 distinct findings
without matched values. [Verify platform alerts separately](privacy-validation.md).

## Find the field path

Use the collector's source path. A preview-only edit can leave structured
content intact. For flattened text or varying positions, prefer `category`
with `pattern`.

| Category | Common field path |
| --- | --- |
| `userInput` | `gen_ai.input.messages.*.parts.*.content` |
| `assistantOutput` | `gen_ai.output.messages.*.parts.*.content` |
| `toolArguments` | `gen_ai.tool.call.arguments` |
| `toolResults` | `gen_ai.tool.call.result` |

Append keys or zero-based indexes with dots. Each segment is one wildcard
(`*`) or 1–64 ASCII letters, digits, underscores or hyphens. Paths can be
up to 256 bytes. Use the tool roots above to cover copies in history.

### Agent-specific paths

Use these keys under `privacy.agents`. The examples supplement the common paths.
For Claude, Claude Desktop, CodeBuddy, Codex and Cursor prompt and reply
text, use message and part index 0. Typed tool attachments in shared
collectors, Claude and Codex require both `attachments` and `toolResults`.

| Agent key | Paths and exceptions |
| --- | --- |
| `antigravity` | Commands use `gen_ai.tool.call.arguments.CommandLine`. Errors use `reason` under `toolResults` or `assistantOutput`. Mandatory credential masking still applies. |
| `claude`, `claude-desktop` | `claude.injected_context.value` requires both `systemInstructions` and `toolResults`. Images use `gen_ai.tool.call.result.*.source.data`. |
| `codebuddy` | Text uses message and part index 0. Structured commands can use `gen_ai.tool.call.arguments.command`. |
| `codex` | Reasoning uses `gen_ai.output.messages.0.parts.0.reasoning`. Instructions include `gen_ai.system_instructions.0.content` (base), `gen_ai.system_instructions.1.content` (developer), `gen_ai.tool.definitions` and `gen_ai.request.stop_sequences`. Tool errors use `gen_ai.tool.call.result.error`. Images use `gen_ai.tool.call.result.content.*.image_url`. |
| `copilot-cli` | Native OTLP from GitHub Copilot CLI supplies the exported Agent, model, tool and content fields. The connector applies this target's policy in memory before GTrace export. |
| `copilot-vscode` | Native OTLP from the new VS Code Copilot Harness uses the same adapter with an independent policy. The old Local harness is excluded. |
| `cursor` | `reason` carries tool errors under `toolResults` and terminal errors under `assistantOutput`. |
| `dcode` | Input content can include system instructions and prior replies. History results can use `gen_ai.input.messages.*.parts.*.response`. |
| `grok` | `assistantOutput` includes `grok.stop_reason` and prior replies at the input content path. |
| `kiro` | Arguments can also appear at `gen_ai.output.messages.*.parts.*.arguments`. |
| `omp`, `pi` | Input content can include system instructions and prior replies. Assistant errors use `gen_ai.response.error`. Example result paths are `gen_ai.tool.call.result.0.text` (OMP) and `gen_ai.tool.call.result.content.0.text` (Pi). |
| `qwenwork-cn`, `workbuddy` | Reasoning uses the output content path. Earlier `toolResults` use the input content path. QwenWork also requires `captureThinking` for native reasoning. |

OMP and Pi also check joined text at `gen_ai.input.messages.*.content` and
`gen_ai.output.messages.*.content`.

**Pi images** such as `gen_ai.tool.call.result.content.1.data` can remain
when tool results are disabled. Disable both `attachments` and `toolResults`
to suppress both.

## Copilot privacy

Copilot's native records and bounded retry batches stay in memory; the connector
does not write a telemetry journal or durable queue. Its associated user-task
input cache retains only filtered, limited content and invalidates reuse when
the policy revision changes. Copilot's own session files and independent
exporters remain outside this policy. Personal or enterprise Copilot restrictions
can prevent native body export; the connector does not recover omitted content.

For Copilot, preserving LLM input means no replacement with the user task and
no template extraction from model context. Configured capture, category,
redaction and length limits still apply. These can remove or transform content;
unaffected native value types, Trace/Span IDs, parent relationships, timing and
Token usage are retained. See [Copilot boundaries](product-research/copilot.md#environment-and-privacy-boundaries).

Copilot targets use separate override keys even when both use the same receiver.
For example, this configuration disables tool results by default, enables them
for the CLI, and also disables assistant text and reasoning for VS Code:

```json
{
  "privacy": {
    "defaults": { "categories": { "toolResults": false } },
    "agents": {
      "copilot-cli": { "categories": { "toolResults": true } },
      "copilot-vscode": { "categories": { "assistantOutput": false } }
    }
  }
}
```

The shared defaults still apply to other built-in collectors. Each Copilot
override affects only its named target; neither changes Copilot's own settings.

Rules selecting `input_preview` or `output_preview` also apply when user or
assistant text is disabled but independently enabled tool parts remain visible.
Those preview findings use the originating `toolArguments` or `toolResults`
category and the preview field path. They cover only parts rendered in that
preview, including its length limit; hidden or disabled text does not create
preview findings. Rules on source fields still check their enabled source
content before clipping. GTrace observation copies use the filtered preview and
cannot restore content removed by a preview rule.

## Troubleshooting

- **Check failed?** Fix the first error and rerun. Rule indexes start at 0.
  `agents[0]` refers to the first alphabetically sorted key. Check spelling,
  case, JSON escapes and boolean switches.
- **Missing file or `privacy`?** The check fails, but runtime uses built-in defaults.
- **Unreadable file, malformed JSON or invalid rule?** Even one invalid Agent
  override disables content and content-based findings across built-in Agents.
  Metadata can still be sent. Check stderr or supported Hook logs for
  `PRIVACY_POLICY_INVALID`.
- **No match?** Check the Agent key, capture mode, category switches, earlier
  rules and actual payload structure. A flattened string has no child paths.
