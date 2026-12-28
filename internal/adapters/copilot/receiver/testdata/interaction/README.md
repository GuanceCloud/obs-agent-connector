# Native interaction fixtures

These business-span fixtures were captured on 2026-12-16 from actual isolated
Copilot runtimes connected only to local mock OpenAI-compatible model servers.
No online model, customer login or live workspace was used.

- `cli-*` use Copilot CLI runtime `1.0.127`.
- `harness-*` use the installed VS Code Copilot SDK package
  `2.0.10-unstable.48192117278.g64d038d`, whose native runtime and OTel scope
  version is `1.0.122-unstable.r48192117278.g64d038d`.

Only `invoke_agent`, `chat` and `execute_tool` spans are retained. Native source
IDs, timestamps, causal edges, usage, finish reasons and user-message/abort/error
events are preserved. User/model text is replaced with synthetic XML/text;
long system prompts and environment details are omitted. Tool-call identities
and structures are retained, while arguments and result bodies use synthetic
values. No credentials or customer content are present.

Tests retain each native Trace ID and Span ID, including when several native
Traces share an interaction ID. They do not combine these fixtures into a
synthetic user-request Trace.

The subagent-retry fixtures demonstrate the actual multi-invocation boundary.
The intermediate main invocation has an error status and a `tool_calls` finish
reason. Its child fails with `error`. The main continuation uses the same
interaction ID, a different native Trace ID, and ends with `stop`.

The provider-retry fixture contains two physical chat spans sharing one main
turn ordinal. Its root `github.copilot.turn_count` is `1`, so that counter must
not be mistaken for the exact number of physical model requests.

The consecutive fixture has two new user prompts in the same Session, with
distinct interaction IDs and user-message starts. Their turn ordinals both
start at zero.
