# Telemetry privacy

Claude Code, Claude Desktop, Codex, OMP, and Pi read telemetry privacy settings from the `privacy` object in
`~/.obs-agent-connector/config.json`. A process can select a different connector
config file with `OBS_AGENT_CONNECTOR_CONFIG`.

## Capture modes and categories

Set the adapter's `captureContent` to `none`, `preview`, or `full` as before.
`none` disables content collection and content-based risk checks. The other two
modes retain their adapter-specific payload formats. A category set to `false`
disables collection and risk checks for that category, including previews and
copies embedded in later model messages.

| Category | Content |
| --- | --- |
| `userInput` | User prompt text |
| `assistantOutput` | Assistant text and reasoning, where captured |
| `toolArguments` | Tool arguments and commands |
| `toolResults` | Tool results and tool error details |
| `systemInstructions` | System instruction text, where captured |
| `attachments` | Attachment content, where captured |

Categories are enabled by default and only control content the adapter already
collects. Trace relationships, timing, usage, and existing identity and environment
metadata such as usernames, work email addresses, hosts, working directories, and
session IDs remain available. These settings apply to connector telemetry and its
handoff data. Agent applications manage their own transcripts independently.

Claude Code and Claude Desktop read the transcript at turn completion. The
policy applies to tool commands, error details, skill previews, and copies of
tool results in later model inputs. Claude's tool-injected context is controlled
by both `toolResults` and `systemInstructions`. Attachment blocks carried by a
tool result are controlled by both `toolResults` and `attachments`.

The OMP and Pi bridges buffer native events in memory and send the terminal
snapshot to the local connector over stdin. The connector filters the data
before writing the queue file and reevaluates queued content if the policy
changes. Preparing the queue file can block the terminal handler for up to two
seconds. The upload runs in a separate background process.

OMP and Pi apply nested tool-result rules to subsequent model inputs before
extracting the text of a result. For example, a Pi result with a `content`
array can use `gen_ai.tool.call.result.content.0.text`, while an OMP result
with a top-level array can use `gen_ai.tool.call.result.0.text`. Queued
findings survive policy changes while their category and rule remain enabled
and the risk type and field selector still apply. On upgrade, legacy flattened
tool-result history is omitted because its nested fields cannot be recovered.
Dropping an array element in a queued snapshot leaves a `null` slot so an
indexed rule still targets the original position during replay. Older queued
arrays are omitted when an indexed rule could refer to a lost position.

Pi image parts follow both the attachment policy and rules on their enclosing
tool result. OMP and Pi also check joined message text for matches spanning
multiple parts. A joined copy uses `gen_ai.output.messages.<index>.content`
for assistant output or `gen_ai.input.messages.<index>.content` for inputs.
The connector discards the joined copy when the queued policy revision changes
because it no longer has the original part boundaries.

## Shared settings and agent overrides

Set shared values under `privacy.defaults` and override them under
`privacy.agents.claude`, `privacy.agents.claude-desktop`, `privacy.agents.codex`,
`privacy.agents.omp`, or `privacy.agents.pi`. Category
overrides apply to individual switches. Rule overrides use the rule's `id`.

This example disables tool results for every supported adapter, disables assistant
output in Pi, and replaces a test phone-number pattern in collected content.

```json
{
  "privacy": {
    "defaults": {
      "categories": { "toolResults": false },
      "rules": [
        {
          "id": "test-phone",
          "pattern": "\\b202-555-01[0-9]{2}\\b",
          "action": "replace",
          "replacement": "[PHONE]"
        }
      ]
    },
    "agents": {
      "pi": { "categories": { "assistantOutput": false } }
    }
  }
}
```

Each rule has an `id`, one or both of `fieldPath` and `pattern`, and an
`action`. A field path selects a content field. Dots separate path segments
and `*` matches one segment. A pattern uses Go regular expression syntax.
If both selectors are present, both must match. Actions are `keep`, `mask`,
`replace`, and `drop`. Set `enabled` to `false` to disable a rule by ID.
Malformed privacy configuration disables content processing while allowing
metadata collection to continue.

- `keep` preserves a selected value or text match.
- `mask` writes `[REDACTED]`.
- `replace` writes the configured `replacement` as literal text.
- `drop` omits the selected value. A matching pattern drops the entire value.

Tool rules can target `gen_ai.tool.call.arguments` and
`gen_ai.tool.call.result`, including nested fields. For example,
`gen_ai.tool.call.arguments.customer.phone` selects `customer.phone` under a
structured arguments object. Custom rules run ahead of implicit credential
redaction. Rule fields inherit the settings of the same rule ID from lower
layers.

## Built-in rules for common scenarios

The following rules use `[REDACTED]` and are opt-in. Add an entry with the
rule ID and `"enabled": true` to `privacy.defaults.rules` to apply it to all
supported adapters. Use `privacy.agents.<agent>.rules` to enable or disable a
rule for a single adapter.

| Rule ID | What it matches in captured content | Example use |
| --- | --- | --- |
| `phone-number` | Mainland China mobile numbers and formatted North American numbers | Customer phone numbers in prompts and tool results |
| `email-address` | Common ASCII email address formats | Contact addresses in support transcripts |
| `ipv4-address` | IPv4 addresses with decimal octets | Internal IP addresses in command output |
| `credential-jwt` | Three-part JWT-shaped strings with base64url segments | Tokens pasted into messages or printed by tools |

The IPv4 pattern can also match four-part version strings. The JWT pattern
matches token shape and does not verify signatures. Resource identity metadata,
including the work email and hostname attached to a span, keeps its existing
format. These rules operate on captured content.

This example masks contact information across adapters, masks JWTs in Codex
content, and disables tool result capture for Claude Desktop.

```json
{
  "privacy": {
    "defaults": {
      "rules": [
        { "id": "phone-number", "enabled": true },
        { "id": "email-address", "enabled": true }
      ]
    },
    "agents": {
      "codex": {
        "rules": [{ "id": "credential-jwt", "enabled": true }]
      },
      "claude-desktop": {
        "categories": { "toolResults": false }
      }
    }
  }
}
```

The existing credential rule IDs are
`credential-key`, `credential-private-key-block`,
`credential-private-key-remainder`, `credential-header`, `credential-assignment`,
`credential-bearer`, and `credential-token`.

## Risk findings

The connector checks enabled content for risk before applying redaction and
clipping. A rule with `riskType` can also report a finding. Findings are written
to the OTLP span attribute `gtrace.risk.findings` as a JSON array containing
rule ID, risk type, category, field path, trace ID, and span ID. Findings omit
the matched values. Asterisks in a finding path represent nested keys and array
indexes supplied by the captured content. Each span exports up to 32 distinct
findings.

The connector retains the existing credential replacement defaults. Validate
the platform's alert behavior with your rules before adopting an explicit
credential replacement. Local OTLP acceptance verifies the span attribute and
redacted payload are transmitted. Platform alert verification requires an alert
event correlated to the synthetic trace and span. See [telemetry privacy
validation](privacy-validation.md) for the local test suite and platform checks.
