# Telemetry privacy validation

Run the local acceptance suite with `go test ./internal/integration -count=1`. The tests use synthetic transcripts, Hook events, terminal snapshots or native OTLP fixtures for all registered built-in adapters, including Claude Desktop routing, Codex rollout recovery, OMP/Pi native terminal snapshots and Copilot native telemetry. Each scenario uses a temporary connector configuration and a loopback OTLP/HTTP receiver. The receiver decodes both protobuf signals. A registry check requires a privacy scenario for each built-in installation target.

The suite checks category selection across span attributes, previews, and mixed-role model history. Claude fixtures verify attachment filtering in tool results, error details, Skill previews, and separate policies for Claude Code and Claude Desktop. Other attachment fixtures verify continued omission of payloads those adapters already excluded. The tests check redaction and findings on the exported wire data, and compare span structure, timing, status, token usage, resource metadata, and metrics with the legacy configuration. The retry case rejects the first metrics upload, reprocesses the same turn, and verifies that only the missing metrics signal is sent before the turn is marked complete. The OMP harness resubmits the fixture after its failed handoff is removed. The Pi case uses the queue worker.

Copilot acceptance uses local native OTLP fixtures for both `copilot-cli` and
`copilot-vscode`, with no model calls or product configuration changes. The
regression matrix requires these assertions on the exported wire data:

| Case | Required result |
| --- | --- |
| JSON and Protobuf ingress; `full`, `preview` and `none` | Apply capture settings consistently. `none` exports neither content nor content-based findings. |
| Shared defaults and independent target overrides | Each target resolves its own six category switches and configured rules; one target's override does not alter the other. |
| Native `parts` and legacy `role`/`content` messages | Filter source and canonical tool paths once, preserve unaffected numeric argument types, and prevent removed content from returning through previews or observations. |
| Disabled user/assistant text with enabled tool parts | Honor preview `mask`, `replace` and `drop` rules. Attribute preview findings to the visible tool source category and preview path, with no findings from disabled or clipped-out parts. |
| Privacy filtering and retry | Preserve native IDs, parents, timing and true Token measurements; do not duplicate span or metric uploads or reapply a non-idempotent replacement to cached content. |

These are local acceptance requirements, not a claim of platform alert
verification. See [capture policy and findings](telemetry-privacy.md).

With Node.js available, the suite also replays synthetic lifecycle events into the embedded OMP and Pi bridges. Each bridge starts a temporary connector executable through its normal hook command. The receiver checks the persisted handoff during upload for the safe replacements, the credential finding, and the absence of suppressed or raw values.

## Guance alert acceptance

Guance documents Agent Behavior Analysis (ABA) detection on tool and model spans. The published sensitive-credential example, `AI_AGENT_002`, describes detection based on sensitive file paths, successful access, or credential patterns in results. Redacted evidence in a resulting alert is a documented output of that rule. [Agent Behavior Analytics](https://www.guance.com/en/product/agent-behavior-analytics)

Guance documents custom ABA scripts, alert policy associations, and drill-down from a risk event to the Agent Trace and Span. The public contract leaves two points open. Can detection rules read `gtrace.risk.findings`, and can a finding preserve an existing raw-content rule match? [Security rule API](https://docs.guance.com/en/open-api/security-rule__add/) · [Agent Monitoring](https://docs.guance.com/en/agent/)

Local tests verify the OTLP span attribute and its linkage to the originating trace and span. Platform acceptance remains open. This assessment used public documentation and a local receiver.

A platform owner can complete acceptance in an isolated, authorized test workspace.

1. Identify the exact existing ABA rule that detects a credential in a tool argument. Confirm its input field and match conditions. Exercise an inert synthetic match under the legacy policy and record the signal, alert status, and corresponding Trace and Span IDs.
2. Reproduce the same condition on a distinct turn with explicit replacement. Confirm that the stored Trace and Span contain the replacement and the finding, and that the original synthetic value is absent. Discover the indexed field and its type in the `agent_monitor` namespace. Verify separately that the ABA engine can access that field and parse its JSON array. [Text data schema API](https://docs.guance.com/en/open-api/metric__text-data-schema/)
3. Confirm that a signal and alert are emitted from the finding with equivalent risk classification, severity, and policy routing. Open the signal and verify that it resolves to the correct tool span and that alert evidence contains no raw value. If this requires a new ABA mapping or rule, record that dependency and verify the mapped path separately.
4. Repeat without a matching credential and with the tool-arguments category disabled. Verify that neither run generates the finding or the corresponding alert. Record the workspace edition, ingestion route, and rule revision along with the results.
