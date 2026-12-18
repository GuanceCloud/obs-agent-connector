# Telemetry privacy

All agents with connector install mode `builtin` read telemetry privacy settings
from the `privacy` object in `~/.obs-agent-connector/config.json`. A process can
select a different connector config file with `OBS_AGENT_CONNECTOR_CONFIG`.
Agents with install mode `plugin` use their external exporters' settings.

## Built-in collectors and sources

Use the key in the first column under `privacy.agents`. Variants that use the
same built-in target share its policy.

| Policy key | Collector and content sources |
| --- | --- |
| `claude` | Claude Code terminal Hooks read conversation turns, tool calls, results, errors, and available Skill or tool-injected context from transcripts. |
| `claude-desktop` | Claude Desktop uses the shared Claude collector for detected Desktop sessions and applies the Desktop override. A Claude Code session uses the `claude` override. |
| `codebuddy` | The terminal worker reads JSONL or legacy indexed conversation files. It exports prompts, assistant text, tool calls, and results. These sources lack reliable Skill identity. |
| `codex` | The terminal Hook reads rollout files, including recorded system and developer instructions, tool history, and associated subagent rollouts when available. Attachment rules cover supported tool-result content. Native external OTLP export has separate settings. |
| `copilot-cli` | Native OTLP from GitHub Copilot CLI supplies the exported Agent, model, tool and content fields. The connector applies this target's policy in memory before GTrace export. |
| `copilot-vscode` | Native OTLP from the new VS Code Copilot Harness uses the same adapter with an independent policy. The old Local harness is excluded. |
| `cursor` | CLI and IDE Hooks supply prompts, responses or thought text, tools, and tool error details. Attachment content and provider system instructions are unavailable in the emitted spans. |
| `dcode` | Hooks, transcripts, and optional read-only checkpoint enrichment supply prompts, assistant and tool content, and earlier recorded messages. Both serialized and display copies of LLM history use the filtered messages. Unrecorded provider instructions and provider exception details are unavailable. |
| `grok` | Hooks, update and event files, and matching chat history supply prompts, assistant text, tools, errors, and Skill evidence. LLM history requires an exact call-count match. Grok's own External OpenTelemetry stream has separate settings. |
| `kiro` | Interactive CLI V3 and configured IDE Hooks use supported session records and the legacy session format where available. Stop can supply missing assistant text. The collector projects visible assistant operations and tool data. |
| `omp` | The bundled lifecycle extension supplies native messages, tool arguments and results, supported instructions, and Skill or subagent evidence. The connector applies policy before writing the terminal snapshot. The OMP bridge omits image bytes. |
| `pi` | The bundled lifecycle extension supplies native messages, tool arguments and results, supported instructions, image parts, and Skill evidence. The connector applies policy before writing the terminal snapshot. |
| `qwenwork-cn` | Desktop Hooks and transcripts supply explicit human prompts, assistant output, tool history, and Skill evidence. Native thinking is subject to both `captureThinking` and the assistant output category. |
| `workbuddy` | Desktop Hooks and transcripts supply user and assistant messages, reasoning, tool history, and available Skill metadata. Hook timing and correlation state use metadata and argument hashes. |

The connector filters content already exposed by each collector. Host-managed
transcripts, session databases, and independent exporters follow their own
settings. Attachments carried as typed blocks in an existing tool result
follow both `attachments` and `toolResults`. A collector that receives only
flattened text can apply text rules to that representation.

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

Cursor, Dcode, Grok, and Kiro filter captured Hook content before writing a
journal or handing it to a worker. Dcode reconstructs checkpoint records in
memory. Dcode, Grok, and Kiro keep a filtered turn for retry until the required
signals succeed. The worker reuses its content when the policy revision and
capture settings still match. A mismatched or unversioned normalized turn
retains its telemetry metadata and upload checkpoints while its cached
content is omitted. The worker can still retry an outstanding trace or
metrics upload. Journal data written under an earlier policy revision keeps
its event timing and correlation metadata. When the original application
transcript is available at collection time, the worker uses the current
policy on that source.

## Shared settings and agent overrides

Set shared values under `privacy.defaults` and override them under
`privacy.agents.<key>` using the collector key in the table above.

This example disables tool results across supported adapters and replaces a
test phone-number pattern with `[PHONE]`. Pi also disables assistant output and
uses `[CONTACT]` for the same pattern in the content it still captures.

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
      "pi": {
        "categories": { "assistantOutput": false },
        "rules": [{ "id": "test-phone", "replacement": "[CONTACT]" }]
      }
    }
  }
}
```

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

Each new rule needs an `id`, an `action`, and one or both of `fieldPath` and
`pattern`. A field path selects a content field. Dots separate path segments
and `*` matches one segment. A pattern uses Go regular expression syntax.
If both selectors are present, both must match. Actions are `keep`, `mask`,
`replace`, and `drop`.

`enabled` is optional. A new custom rule such as `test-phone` starts enabled.
When you override an existing rule by `id`, omitting `enabled` preserves its
inherited state. For example, `phone-number` and `email-address` are opt-in
built-in rules. Set `"enabled": true` to activate them. Set `"enabled": false`
to disable a rule by ID.

Malformed privacy configuration disables content processing while allowing
metadata collection to continue.

- `keep` preserves a selected value or text match.
- `mask` writes `[REDACTED]`.
- `replace` writes the configured `replacement` as literal text.
- `drop` omits the selected value. A matching pattern drops the entire value.

Tool rules can target `gen_ai.tool.call.arguments` and
`gen_ai.tool.call.result`, including nested fields. For example,
`gen_ai.tool.call.arguments.customer.phone` selects `customer.phone` under a
structured arguments object. The same canonical tool paths apply to argument
and result copies in reconstructed history. Common message selectors use
`gen_ai.input.messages.<index>.parts.<index>.content` and
`gen_ai.output.messages.<index>.parts.<index>.content`; the available fields
and positions depend on the collector and its source.

### Policy precedence

1. **Capture mode and category.** `captureContent: none` disables content
   processing. In `preview` or `full`, each category uses the agent setting
   when present, then `privacy.defaults`, then the built-in default of `true`.
   A disabled category skips both rule actions and risk detection.
2. **Configuration layers.** Rules listed for the selected agent come first,
   followed by shared rules and then any remaining built-in rules. Each
   configured list keeps its JSON array order. An entry with an existing `id`
   replaces the inherited entry and inherits any fields it leaves out. In the
   example above, Pi inherits the pattern and action from `test-phone`.
3. **Whole-field actions.** The first matching configured rule without a
   `pattern` governs the field before any regex-based edits on that value.
   For a scalar, a whole-field `keep` returns the captured value subject to
   size limits.
   For an object or array, `keep` skips implicit credential redaction in the
   subtree and configured rules can still apply to its children.
4. **Regex-based actions.** The connector matches configured patterns against
   the original value. Earlier rules claim overlapping text ranges and edits to
   separate ranges can coexist. Any matching regex `drop` removes the whole
   value, even when an earlier regex matches part of it. Where the adapter
   applies implicit credential redaction, it can still mask portions of a
   credential match that the configured edits leave uncovered.

Risk detection checks enabled rules before the connector applies these actions.
A `keep` or `drop` can therefore still produce a finding.

## Built-in rules

Put a built-in rule ID in `privacy.defaults.rules` to configure it across
supported adapters, or in `privacy.agents.<agent>.rules` to configure it for
one adapter. Set `"enabled": true` to turn on an opt-in rule or
`"enabled": false` to disable a rule and its findings. Overlapping rules can
still match the same content. Existing credential rules apply their default
redaction where the adapter already sanitizes the field. Configure a rule
explicitly by ID to apply it to matching captured fields that otherwise only
report credential findings.

### Credentials enabled by default

| Rule ID | What it matches in captured content | Default redaction |
| --- | --- | --- |
| `credential-key` | Structured keys containing credential names such as `authorization`, `cookie`, `password`, `token`, or `api_key` | Masks the entire field value with `[REDACTED]` |
| `credential-private-key-block` | A private-key block with a header and footer | Replaces the block with `[REDACTED PRIVATE KEY]` |
| `credential-private-key-remainder` | A private-key header followed by the remaining text | Replaces the remainder with `[REDACTED PRIVATE KEY]` |
| `credential-header` | Header-style `Authorization` and `Cookie` entries | Keeps the header name and replaces the value with `[REDACTED]` |
| `credential-assignment` | Assignments with names such as `password`, `secret`, `token`, `api-key`, or `access-key` | Keeps the name and replaces the value with `[REDACTED]` |
| `credential-bearer` | Bearer credentials in text | Replaces the match with `Bearer [REDACTED]` |
| `credential-token` | Tokens with recognized `sk-` or GitHub token prefixes | Replaces the match with `[REDACTED]` |

### Opt-in rules

The following rules mask matches with `[REDACTED]` once enabled.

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

## Risk findings

The connector checks enabled content for risk before applying redaction and
clipping. A rule with `riskType` can also report a finding. Findings are written
to the OTLP span attribute `gtrace.risk.findings` as a JSON array containing
rule ID, risk type, category, field path, trace ID, and span ID. Findings omit
the matched values. Asterisks in a finding path represent nested keys and array
indexes supplied by the captured content. Each span exports up to 32 distinct
findings.

Rules selecting `input_preview` or `output_preview` also apply when user or
assistant text is disabled but independently enabled tool parts remain visible.
Those preview findings use the originating `toolArguments` or `toolResults`
category and the preview field path. They cover only parts rendered in that
preview, including its length limit; hidden or disabled text does not create
preview findings. Rules on source fields still check their enabled source
content before clipping. GTrace observation copies use the filtered preview and
cannot restore content removed by a preview rule.

The connector retains the existing credential replacement defaults. Validate
the platform's alert behavior with your rules before adopting an explicit
credential replacement. Local OTLP acceptance verifies the span attribute and
redacted payload are transmitted. Platform alert verification requires an alert
event correlated to the synthetic trace and span. See [telemetry privacy
validation](privacy-validation.md) for the local test suite and platform checks.
