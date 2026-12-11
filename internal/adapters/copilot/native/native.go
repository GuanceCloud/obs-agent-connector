// Package native decodes Copilot's native file exporter and normalizes completed
// invocations. It does not infer a completed invocation from a stop Hook alone.
package native

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/privacy"
)

type Record struct {
	TraceID       string           `json:"trace_id"`
	SpanID        string           `json:"span_id"`
	ParentSpanID  string           `json:"parent_span_id,omitempty"`
	Name          string           `json:"name"`
	StartUnixNano int64            `json:"start_unix_nano"`
	EndUnixNano   int64            `json:"end_unix_nano"`
	Attributes    map[string]any   `json:"attributes,omitempty"`
	Resource      map[string]any   `json:"resource,omitempty"`
	Status        model.SpanStatus `json:"status"`
	Scope         model.Scope      `json:"scope"`
	Events        []Event          `json:"events,omitempty"`
}

type Event struct {
	Name         string         `json:"name"`
	TimeUnixNano int64          `json:"time_unix_nano,omitempty"`
	Attributes   map[string]any `json:"attributes,omitempty"`
}

type Options struct {
	ResourceAttributes map[string]any
	CaptureContent     string
	MaxChars           int
	// TerminalHints contains explicit agentStop reasons keyed by traceID/spanID.
	// A prompt Hook traceparent may identify the session anchor instead.
	TerminalHints map[string]string
}

// DecodeLine returns nil for native metrics, SDK diagnostics and unrelated host
// records. Host session anchors use integer milliseconds; native spans use
// [seconds, nanoseconds]. Neither timestamps nor names identify an invocation.
func DecodeLine(line []byte) (*Record, error) {
	var raw struct {
		Type       string          `json:"type"`
		TraceID    string          `json:"traceId"`
		SpanID     string          `json:"spanId"`
		ParentID   string          `json:"parentSpanId"`
		Name       string          `json:"name"`
		Start      json.RawMessage `json:"startTime"`
		End        json.RawMessage `json:"endTime"`
		Attributes map[string]any  `json:"attributes"`
		Status     struct {
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
		} `json:"status"`
		Resource struct {
			Attributes map[string]any `json:"attributes"`
		} `json:"resource"`
		Scope struct {
			Name       string         `json:"name"`
			Version    string         `json:"version"`
			Attributes map[string]any `json:"attributes"`
		} `json:"instrumentationScope"`
		Events []struct {
			Name       string          `json:"name"`
			Time       json.RawMessage `json:"time"`
			Attributes map[string]any  `json:"attributes"`
		} `json:"events"`
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode Copilot native record: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("decode Copilot native record: trailing JSON data")
	}
	anchor := raw.Type == "" && raw.Name == "vscode.agent_host.session"
	op := stringValue(raw.Attributes["gen_ai.operation.name"])
	if !anchor && (raw.Type != "span" || !supportedOperation(op)) {
		return nil, nil
	}
	if !anchor && raw.Scope.Name != "" && raw.Scope.Name != "github.copilot" {
		return nil, nil
	}
	traceID, spanID := validID(raw.TraceID, 16), validID(raw.SpanID, 8)
	if traceID == "" || spanID == "" {
		return nil, fmt.Errorf("invalid Copilot span identity")
	}
	parentID := validID(raw.ParentID, 8)
	if raw.ParentID != "" && (parentID == "" || parentID == spanID) {
		return nil, fmt.Errorf("invalid Copilot parent span identity")
	}
	start, err := timestamp(raw.Start, anchor)
	if err != nil {
		return nil, err
	}
	end, err := timestamp(raw.End, anchor)
	if err != nil {
		return nil, err
	}
	if start <= 0 || end < start {
		return nil, fmt.Errorf("invalid Copilot span time window")
	}
	code := "STATUS_CODE_UNSET"
	switch strings.Trim(string(raw.Status.Code), `"`) {
	case "1", "OK", "STATUS_CODE_OK":
		code = "STATUS_CODE_OK"
	case "2", "ERROR", "STATUS_CODE_ERROR":
		code = "STATUS_CODE_ERROR"
	}
	var events []Event
	for _, event := range raw.Events {
		switch event.Name {
		case "github.copilot.session.abort", "gen_ai.client.operation.exception", "github.copilot.skill.invoked", "github.copilot.user.message":
			at, _ := timestamp(event.Time, anchor)
			events = append(events, Event{Name: event.Name, TimeUnixNano: at, Attributes: event.Attributes})
		}
	}
	return &Record{
		TraceID: traceID, SpanID: spanID, ParentSpanID: parentID, Name: raw.Name,
		StartUnixNano: start, EndUnixNano: end, Attributes: raw.Attributes,
		Resource: raw.Resource.Attributes, Status: model.SpanStatus{Code: code, Message: raw.Status.Message},
		Scope:  model.Scope{Name: raw.Scope.Name, Version: raw.Scope.Version, Attributes: raw.Scope.Attributes},
		Events: events,
	}, nil
}

// BuildTurns uses the nearest invocation ancestor, never the whole trace or the
// model-round counter. Records may arrive before their invocation and may be
// repeated after replay. Only a real completed invocation record is terminal.
func BuildTurns(records []Record, options Options) ([]model.Turn, error) {
	if options.MaxChars <= 0 && options.MaxChars != privacy.RawContent {
		options.MaxChars = 20_000
	}
	byID := make(map[string]Record, len(records))
	for _, record := range records {
		if validID(record.TraceID, 16) == "" || validID(record.SpanID, 8) == "" || record.StartUnixNano <= 0 || record.EndUnixNano < record.StartUnixNano {
			return nil, fmt.Errorf("invalid normalized Copilot span")
		}
		byID[key(record)] = record
	}
	roots := make([]Record, 0)
	children := make(map[string][]Record)
	for _, record := range byID {
		if operation(record) == "invoke_agent" {
			roots = append(roots, record)
			continue
		}
		if operation(record) != "chat" && operation(record) != "execute_tool" {
			continue
		}
		if owner := invocationAncestor(record, byID); owner != "" {
			children[owner] = append(children[owner], record)
		}
	}
	sortRecords(roots)
	turns := make([]model.Turn, 0, len(roots))
	for _, root := range roots {
		owned := children[key(root)]
		sortRecords(owned)
		turn, ok := normalize(root, owned, byID, options)
		if ok {
			turns = append(turns, turn)
		}
	}
	return turns, nil
}

func normalize(root Record, children []Record, all map[string]Record, options Options) (model.Turn, bool) {
	a := root.Attributes
	if internalInvocation(a) {
		return model.Turn{}, false
	}
	if expected := tokenCount(a["github.copilot.turn_count"]); expected > 0 {
		var calls int64
		for _, child := range children {
			if operation(child) == "chat" && child.StartUnixNano >= root.StartUnixNano && child.EndUnixNano <= root.EndUnixNano {
				calls++
			}
		}
		// The native counter is completion evidence, not the exported business
		// call count. Include received internal chats here so excluding them
		// below cannot leave an otherwise complete invocation pending forever.
		if calls < expected {
			// The root can become visible before its calls, or after a native
			// write failure. Keep it pending rather than publish a complete tree.
			return model.Turn{}, false
		}
	}
	resource := map[string]any{}
	for _, name := range []string{"service.name", "service.namespace", "service.version", "telemetry.sdk.name", "telemetry.sdk.version", "telemetry.sdk.language", "host.name", "host.id", "os.type", "deployment.environment", "deployment.environment.name"} {
		if value := root.Resource[name]; value != nil {
			resource[name] = value
		}
	}
	for name, value := range options.ResourceAttributes {
		resource[name] = value
	}
	entrypoint := "cli"
	switch value := stringValue(a["copilot.entrypoint"]); value {
	case "copilot", "cli", "vscode":
		entrypoint = value
	}
	if stringValue(root.Resource["service.namespace"]) == "vscode.agent-host" {
		entrypoint = "vscode"
	}
	if parent, ok := all[root.TraceID+"/"+root.ParentSpanID]; ok && parent.Name == "vscode.agent_host.session" {
		entrypoint = "vscode"
	}
	turn := model.Turn{
		SessionID: stringValue(a["gen_ai.conversation.id"]), TurnID: root.SpanID,
		TraceID: root.TraceID, RootSpanID: root.SpanID,
		AgentRuntime: "copilot", AgentName: first(stringValue(resource["agent_name"]), "GitHub Copilot"),
		AgentVersion:  first(stringValue(root.Resource["service.version"]), root.Scope.Version),
		StartUnixNano: root.StartUnixNano, EndUnixNano: max(root.StartUnixNano+1, root.EndUnixNano),
		FinalStatus: model.FinalStatusCompleted, Resource: resource,
		ExtraAttributes: map[string]any{"copilot.entrypoint": entrypoint, "copilot.native.span_id": root.SpanID},
	}
	if turn.SessionID == "" {
		return model.Turn{}, false
	}
	if root.ParentSpanID != "" {
		turn.ExtraAttributes["copilot.native.parent_span_id"] = root.ParentSpanID
		if parent, ok := all[root.TraceID+"/"+root.ParentSpanID]; ok && operation(parent) == "execute_tool" {
			turn.ParentSpanID = parent.SpanID
			turn.ParentToolCallID = stringValue(parent.Attributes["gen_ai.tool.call.id"])
		}
	}
	turn.ErrorType, turn.Reason = operationError(root, options)
	hint := strings.ToLower(strings.TrimSpace(options.TerminalHints[key(root)]))
	if cancelled(hint) || cancelled(stringValue(a["copilot.stop_reason"])) || hasReason(a, cancelled) || hasAbort(root) {
		turn.FinalStatus = model.FinalStatusCancelled
		turn.Reason = first(hint, stringValue(a["copilot.stop_reason"]), "cancelled")
		turn.ErrorType = ""
	}
	var input inputNormalization
	turn.InputMessages, turn.InputPreview, turn.InputLength, input = invocationInput(a["gen_ai.input.messages"], turn.SessionID, options)
	turn.ExtraAttributes["copilot.input.normalization"] = input.state
	if input.template != "" {
		turn.ExtraAttributes["copilot.input.template"] = input.template
	}
	if input.reason != "" {
		turn.ExtraAttributes["copilot.input.reason"] = input.reason
	}
	turn.OutputMessages, turn.OutputPreview, turn.OutputLength = content(a["gen_ai.output.messages"], options)
	turn.ExtraAttributes["gen_ai.response.finish_reasons"] = reasons(a["gen_ai.response.finish_reasons"])
	copyNativeContent(a, turn.ExtraAttributes, options)
	for _, name := range []string{"gen_ai.provider.name", "gen_ai.request.model", "gen_ai.response.model", "gen_ai.agent.id", "gen_ai.agent.name", "gen_ai.agent.version", "github.copilot.agent.type"} {
		if value := stringValue(a[name]); value != "" {
			turn.ExtraAttributes[name] = privacy.Text(value, 256)
		}
	}
	// Keep explicitly classified internal work out of the business tree. A tool
	// with a real internal ancestor belongs to that work even without its own
	// classification; never infer this relationship from names or timestamps.
	businessChildren := make([]Record, 0, len(children))
	hasInternalCalls := false
	for _, record := range children {
		if record.StartUnixNano < root.StartUnixNano || record.EndUnixNano > turn.EndUnixNano {
			continue
		}
		if internalChild(record, all) {
			hasInternalCalls = true
			continue
		}
		businessChildren = append(businessChildren, record)
	}
	toolTriggers := make(map[string]string)
	for _, record := range businessChildren {
		if record.StartUnixNano < root.StartUnixNano || record.EndUnixNano > turn.EndUnixNano {
			// A span outside the explicit invocation window cannot safely be assigned.
			continue
		}
		a := record.Attributes
		errorType, reason := operationError(record, options)
		status := "ok"
		if errorType != "" {
			status = "error"
		}
		switch operation(record) {
		case "chat":
			call := model.LLMCall{
				CallID: record.SpanID, StartUnixNano: record.StartUnixNano, EndUnixNano: max(record.StartUnixNano+1, record.EndUnixNano),
				Provider: stringValue(a["gen_ai.provider.name"]), RequestModel: stringValue(a["gen_ai.request.model"]),
				ResponseModel: stringValue(a["gen_ai.response.model"]), FinishReasons: reasons(a["gen_ai.response.finish_reasons"]),
				Status: status, ErrorType: errorType, Reason: reason, Usage: usage(a),
				ExtraAttributes: map[string]any{"copilot.native.span_id": record.SpanID},
			}
			var inputLength, outputLength int
			call.InputMessages, call.InputPreview, inputLength = content(a["gen_ai.input.messages"], options)
			call.OutputMessages, call.OutputPreview, outputLength = content(a["gen_ai.output.messages"], options)
			call.ExtraAttributes["input_length"], call.ExtraAttributes["output_length"] = inputLength, outputLength
			copyNativeContent(a, call.ExtraAttributes, options)
			for _, name := range []string{"gen_ai.request.temperature", "gen_ai.request.top_p", "gen_ai.request.max_tokens", "gen_ai.request.stop_sequences"} {
				if value, present := a[name]; present && value != nil {
					if name == "gen_ai.request.stop_sequences" {
						if options.CaptureContent == "none" {
							continue
						}
						value = sanitize(decodeContent(value), options)
					}
					call.ExtraAttributes[name] = value
				}
			}
			call.OutputKind = outputKind(decodeContent(a["gen_ai.output.messages"]))
			if call.OutputKind != "" {
				call.ExtraAttributes["gen_ai.output.type"] = call.OutputKind
			}
			for _, name := range []string{"gen_ai.response.id", "github.copilot.interaction_id", "github.copilot.request.type"} {
				if value := stringValue(a[name]); value != "" {
					call.ExtraAttributes[name] = privacy.Text(value, 256)
				}
			}
			if hasAbort(record) {
				turn.FinalStatus = model.FinalStatusCancelled
				turn.ErrorType = ""
				turn.Reason = "user_cancelled"
				call.Status, call.ErrorType, call.Reason = "cancelled", "", "user_cancelled"
			}
			// Native OTel uses seconds for this GenAI latency attribute.
			if seconds := number(a["gen_ai.response.time_to_first_chunk"]); seconds > 0 && !math.IsInf(seconds, 0) {
				call.TTFTMs = seconds * 1000
			}
			turn.LLMCalls = append(turn.LLMCalls, call)
			addUsage(&turn.Usage, call.Usage)
			for _, id := range toolCallIDs(decodeContent(a["gen_ai.output.messages"])) {
				toolTriggers[id] = call.CallID
			}
		case "execute_tool":
			args := decodeContent(a["gen_ai.tool.call.arguments"])
			result := decodeContent(a["gen_ai.tool.call.result"])
			tool := model.ToolCall{
				CallID: stringValue(a["gen_ai.tool.call.id"]), SpanID: record.SpanID,
				Name:          first(stringValue(a["gen_ai.tool.name"]), strings.TrimPrefix(record.Name, "execute_tool ")),
				StartUnixNano: record.StartUnixNano, EndUnixNano: max(record.StartUnixNano+1, record.EndUnixNano),
				Status: status, ResultStatus: status, ErrorType: errorType, Reason: reason,
				ExtraAttributes: map[string]any{"copilot.native.span_id": record.SpanID},
			}
			if options.CaptureContent != "none" {
				tool.Arguments, tool.Result = sanitize(args, options), sanitize(result, options)
				if args != nil {
					tool.InputPreview = privacy.CapturePreview(args, options.MaxChars)
				}
				if result != nil {
					tool.OutputPreview = privacy.CapturePreview(result, options.MaxChars)
				}
				if obj, ok := args.(map[string]any); ok {
					tool.Command = privacy.CapturePreview(first(stringValue(obj["command"]), stringValue(obj["cmd"]), stringValue(obj["script"])), options.MaxChars)
				}
			}
			if parent, ok := all[record.TraceID+"/"+record.ParentSpanID]; ok && operation(parent) == "chat" {
				tool.TriggeringLLMCall = parent.SpanID
			}
			tool.Skill = nativeSkill(a, tool.CallID, status, options)
			for _, event := range record.Events {
				if event.Name != "github.copilot.skill.invoked" {
					continue
				}
				if tool.Skill == nil {
					tool.Skill = nativeSkill(event.Attributes, tool.CallID, status, options)
				}
				copySkillMetadata(event.Attributes, tool.ExtraAttributes)
			}
			copySkillMetadata(a, tool.ExtraAttributes)
			if tool.Skill != nil {
				tool.Skill.ErrorType, tool.Skill.Reason = tool.ErrorType, tool.Reason
			}
			turn.ToolCalls = append(turn.ToolCalls, tool)
		}
	}
	for index := range turn.ToolCalls {
		if turn.ToolCalls[index].TriggeringLLMCall == "" {
			turn.ToolCalls[index].TriggeringLLMCall = toolTriggers[turn.ToolCalls[index].CallID]
		}
	}
	// Invocation usage is an aggregate, not another model call. Prefer sums of
	// actual calls; use an invocation-only value only when that field is missing.
	// An aggregate cannot separate explicitly excluded internal work, so leave
	// missing business usage unknown rather than reintroducing internal tokens.
	if !hasInternalCalls {
		rootUsage := usage(root.Attributes)
		if turn.Usage.InputTokens == 0 {
			turn.Usage.InputTokens = rootUsage.InputTokens
		}
		if turn.Usage.OutputTokens == 0 {
			turn.Usage.OutputTokens = rootUsage.OutputTokens
		}
		if turn.Usage.CacheReadTokens == 0 {
			turn.Usage.CacheReadTokens = rootUsage.CacheReadTokens
		}
		if turn.Usage.CacheCreateTokens == 0 {
			turn.Usage.CacheCreateTokens = rootUsage.CacheCreateTokens
		}
		if turn.Usage.ReasoningTokens == 0 {
			turn.Usage.ReasoningTokens = rootUsage.ReasoningTokens
		}
	}
	if len(turn.LLMCalls) > 0 {
		last := turn.LLMCalls[len(turn.LLMCalls)-1]
		if turn.OutputLength == 0 && last.ExtraAttributes["output_length"] != nil {
			turn.OutputMessages, turn.OutputPreview = last.OutputMessages, last.OutputPreview
			turn.OutputLength = int(number(last.ExtraAttributes["output_length"]))
		}
		turn.ExtraAttributes["gen_ai.provider.name"] = first(last.Provider, stringValue(root.Attributes["gen_ai.provider.name"]))
		turn.ExtraAttributes["gen_ai.request.model"] = first(last.RequestModel, stringValue(root.Attributes["gen_ai.request.model"]))
		turn.ExtraAttributes["gen_ai.response.model"] = first(last.ResponseModel, stringValue(root.Attributes["gen_ai.response.model"]))
		if len(reasons(a["gen_ai.response.finish_reasons"])) == 0 && len(last.FinishReasons) > 0 {
			turn.ExtraAttributes["gen_ai.response.finish_reasons"] = last.FinishReasons
		}
	}
	if kind := outputKind(turn.OutputMessages); kind != "" {
		turn.ExtraAttributes["gen_ai.output.type"] = kind
	}
	var skillNames []string
	for _, record := range append([]Record{root}, businessChildren...) {
		if name := first(stringValue(record.Attributes["gen_ai.skill.name"]), stringValue(record.Attributes["github.copilot.skill.name"])); name != "" {
			skillNames = append(skillNames, privacy.Text(name, 256))
		}
		for _, event := range record.Events {
			if event.Name == "github.copilot.skill.invoked" {
				if name := first(stringValue(event.Attributes["gen_ai.skill.name"]), stringValue(event.Attributes["github.copilot.skill.name"])); name != "" {
					skillNames = append(skillNames, privacy.Text(name, 256))
				}
			}
		}
	}
	if len(skillNames) > 0 {
		// Most runtime Skill events are on chat/invocation spans and do not
		// identify a tool. Preserve the evidence without inventing a tool parent.
		turn.ExtraAttributes["copilot.skill.invoked"] = skillNames
	}
	return turn, len(turn.LLMCalls) > 0 || len(turn.ToolCalls) > 0 || turn.InputLength > 0 || turn.OutputLength > 0 || turn.ErrorType != "" || turn.FinalStatus == model.FinalStatusCancelled
}

func copyNativeContent(source, target map[string]any, options Options) {
	if options.CaptureContent == "none" {
		return
	}
	for _, key := range []string{"gen_ai.system_instructions", "gen_ai.tool.definitions"} {
		if value, ok := source[key]; ok && value != nil {
			target[key] = sanitize(decodeContent(value), options)
		}
	}
}

func nativeSkill(attributes map[string]any, callID, status string, options Options) *model.SkillUse {
	name := first(stringValue(attributes["gen_ai.skill.name"]), stringValue(attributes["github.copilot.skill.name"]))
	if name == "" {
		return nil
	}
	skill := &model.SkillUse{Name: privacy.Text(name, 256), CallID: callID,
		SourceType: first(stringValue(attributes["gen_ai.skill.source.type"]), stringValue(attributes["github.copilot.skill.source"]), "copilot-native"),
		Status:     status, Version: privacy.Text(stringValue(attributes["gen_ai.skill.version"]), 128)}
	if options.CaptureContent != "none" {
		skill.Path = privacy.CaptureText(first(stringValue(attributes["gen_ai.skill.source.uri"]), stringValue(attributes["github.copilot.skill.path"])), options.MaxChars)
		skill.Description = privacy.CaptureText(stringValue(attributes["gen_ai.skill.description"]), options.MaxChars)
		skill.OutputPreview = privacy.CapturePreview(attributes["github.copilot.skill.content"], options.MaxChars)
	}
	return skill
}

func copySkillMetadata(source, target map[string]any) {
	for _, key := range []string{"github.copilot.skill.plugin_name", "github.copilot.skill.plugin_version", "github.copilot.skill.source", "github.copilot.skill.invocation_trigger"} {
		if value := stringValue(source[key]); value != "" {
			target[key] = privacy.Text(value, 256)
		}
	}
}

// outputKind classifies available output structure; it does not synthesize a
// separate assistant event or recover content absent from the native source.
func outputKind(value any) string {
	if value == nil {
		return ""
	}
	if len(toolCallIDs(value)) > 0 {
		return "tool_call"
	}
	if explicitJSON(value) {
		return "json"
	}
	text := strings.TrimSpace(messageText(value))
	if text == "" {
		return ""
	}
	if (strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[")) && json.Valid([]byte(text)) {
		return "json"
	}
	return "text"
}

func explicitJSON(value any) bool {
	switch value := value.(type) {
	case []any:
		for _, part := range value {
			if explicitJSON(part) {
				return true
			}
		}
	case map[string]any:
		if kind := stringValue(value["type"]); kind == "json" || kind == "json_object" {
			return true
		}
		for _, key := range []string{"parts", "content"} {
			if explicitJSON(value[key]) {
				return true
			}
		}
	}
	return false
}

func timestamp(raw json.RawMessage, milliseconds bool) (int64, error) {
	var parts []json.Number
	if !milliseconds {
		if err := json.Unmarshal(raw, &parts); err != nil || len(parts) != 2 {
			return 0, fmt.Errorf("invalid Copilot native timestamp")
		}
		seconds, firstErr := parts[0].Int64()
		nanos, secondErr := parts[1].Int64()
		if firstErr != nil || secondErr != nil || seconds <= 0 || seconds > (math.MaxInt64-999999999)/1_000_000_000 || nanos < 0 || nanos >= 1e9 {
			return 0, fmt.Errorf("invalid Copilot native timestamp")
		}
		return seconds*1e9 + nanos, nil
	}
	value, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || value <= 0 || value > math.MaxInt64/1_000_000 {
		return 0, fmt.Errorf("invalid Copilot host timestamp")
	}
	return value * 1e6, nil
}

func invocationAncestor(record Record, all map[string]Record) string {
	seen := map[string]bool{key(record): true}
	parentID := record.ParentSpanID
	for parentID != "" {
		parentKey := record.TraceID + "/" + parentID
		if seen[parentKey] {
			return ""
		}
		seen[parentKey] = true
		parent, ok := all[parentKey]
		if !ok {
			return ""
		}
		if operation(parent) == "invoke_agent" {
			return parentKey
		}
		parentID = parent.ParentSpanID
	}
	return ""
}

func content(value any, options Options) (any, string, int) {
	value = decodeContent(value)
	text := messageText(value)
	length := utf8.RuneCountInString(text)
	if options.CaptureContent == "none" || value == nil {
		return nil, "", length
	}
	return sanitize(value, options), privacy.CapturePreview(text, options.MaxChars), length
}

func sanitize(value any, options Options) any {
	if value == nil {
		return nil
	}
	return privacy.CaptureValue(value, options.MaxChars)
}

func decodeContent(value any) any {
	if text, ok := value.(string); ok && (strings.HasPrefix(strings.TrimSpace(text), "[") || strings.HasPrefix(strings.TrimSpace(text), "{")) {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		var parsed any
		if decoder.Decode(&parsed) == nil {
			var trailing any
			if decoder.Decode(&trailing) == io.EOF {
				return parsed
			}
		}
	}
	return value
}

func messageText(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case []any:
		var parts []string
		for _, part := range value {
			if text := messageText(part); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		for _, key := range []string{"parts", "content", "text"} {
			if part := value[key]; part != nil {
				return messageText(part)
			}
		}
	}
	return ""
}

func toolCallIDs(value any) []string {
	var ids []string
	switch value := value.(type) {
	case []any:
		for _, part := range value {
			ids = append(ids, toolCallIDs(part)...)
		}
	case map[string]any:
		switch stringValue(value["type"]) {
		case "tool_call", "toolCall", "tool-call":
			if id := first(stringValue(value["id"]), stringValue(value["call_id"])); id != "" {
				ids = append(ids, id)
			}
		}
		for _, field := range []string{"parts", "content"} {
			ids = append(ids, toolCallIDs(value[field])...)
		}
	}
	return ids
}

func usage(attributes map[string]any) model.Usage {
	return model.Usage{
		InputTokens: tokenCount(attributes["gen_ai.usage.input_tokens"]), OutputTokens: tokenCount(attributes["gen_ai.usage.output_tokens"]),
		CacheReadTokens: tokenCount(attributes["gen_ai.usage.cache_read.input_tokens"]), CacheCreateTokens: tokenCount(attributes["gen_ai.usage.cache_write.input_tokens"]),
		ReasoningTokens: tokenCount(attributes["gen_ai.usage.reasoning.output_tokens"]),
	}
}

func tokenCount(value any) int64 {
	var count int64
	switch value := value.(type) {
	case int64:
		count = value
	case int:
		count = int64(value)
	case json.Number:
		var err error
		count, err = value.Int64()
		if err != nil {
			return 0
		}
	case string:
		var err error
		count, err = strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0
		}
	case float64:
		if value <= 0 || value >= float64(math.MaxInt64) || math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) {
			return 0
		}
		count = int64(value)
	}
	if count <= 0 {
		return 0
	}
	return count
}

func addUsage(target *model.Usage, value model.Usage) {
	target.InputTokens += value.InputTokens
	target.OutputTokens += value.OutputTokens
	target.CacheReadTokens += value.CacheReadTokens
	target.CacheCreateTokens += value.CacheCreateTokens
	target.ReasoningTokens += value.ReasoningTokens
}

func operationError(record Record, options Options) (string, string) {
	errorType := stringValue(record.Attributes["error.type"])
	message := record.Status.Message
	for _, event := range record.Events {
		if event.Name == "gen_ai.client.operation.exception" {
			errorType = first(errorType, stringValue(event.Attributes["github.copilot.error_type"]), stringValue(event.Attributes["exception.type"]), "CopilotError")
			message = first(message, stringValue(event.Attributes["exception.message"]), stringValue(event.Attributes["github.copilot.message"]))
		}
	}
	if errorType == "" && (record.Status.Code == "STATUS_CODE_ERROR" || hasReason(record.Attributes, func(value string) bool { return value == "error" })) {
		errorType = "CopilotError"
	}
	reason := ""
	if errorType != "" && options.CaptureContent != "none" {
		reason = privacy.CapturePreview(message, options.MaxChars)
	}
	return privacy.Text(errorType, 256), reason
}

func reasons(value any) []string {
	var out []string
	switch value := decodeContent(value).(type) {
	case []any:
		for _, reason := range value {
			if text := stringValue(reason); text != "" {
				out = append(out, privacy.Text(text, 128))
			}
		}
	case []string:
		for _, reason := range value {
			out = append(out, privacy.Text(reason, 128))
		}
	case string:
		if value != "" {
			out = append(out, privacy.Text(value, 128))
		}
	}
	return out
}

func hasReason(attributes map[string]any, predicate func(string) bool) bool {
	for _, reason := range reasons(attributes["gen_ai.response.finish_reasons"]) {
		if predicate(strings.ToLower(reason)) {
			return true
		}
	}
	return false
}

func cancelled(value string) bool {
	switch strings.ToLower(value) {
	case "cancelled", "canceled", "user_cancel", "user_cancelled", "user_canceled", "aborted", "abort":
		return true
	}
	return false
}

func hasAbort(record Record) bool {
	for _, event := range record.Events {
		if event.Name == "github.copilot.session.abort" {
			return true
		}
	}
	return false
}

func internalInvocation(attributes map[string]any) bool {
	// The context skill list and an initiator of "agent" are not proof of an
	// internal request. Only an explicit invocation classification suppresses it.
	for _, field := range []string{"github.copilot.request.type", "copilot.request.type"} {
		switch strings.ToLower(stringValue(attributes[field])) {
		case "title", "summary", "heartbeat", "compaction":
			return true
		}
	}
	return false
}

// internalChild follows only observed parent links within an invocation. It
// also handles direct tool classifications without suppressing its real root.
func internalChild(record Record, all map[string]Record) bool {
	seen := make(map[string]bool)
	for {
		if internalInvocation(record.Attributes) {
			return true
		}
		if record.ParentSpanID == "" || seen[key(record)] {
			return false
		}
		seen[key(record)] = true
		parent, ok := all[record.TraceID+"/"+record.ParentSpanID]
		if !ok || operation(parent) == "invoke_agent" {
			return false
		}
		record = parent
	}
}

func operation(record Record) string {
	if record.Name == "vscode.agent_host.session" {
		return ""
	}
	return stringValue(record.Attributes["gen_ai.operation.name"])
}

func key(record Record) string { return record.TraceID + "/" + record.SpanID }

func supportedOperation(value string) bool {
	return value == "invoke_agent" || value == "chat" || value == "execute_tool" || value == "plan"
}

func sortRecords(records []Record) {
	sort.Slice(records, func(i, j int) bool {
		if records[i].StartUnixNano != records[j].StartUnixNano {
			return records[i].StartUnixNano < records[j].StartUnixNano
		}
		return key(records[i]) < key(records[j])
	})
}

func validID(value string, size int) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != size*2 || strings.Trim(value, "0") == "" {
		return ""
	}
	if _, err := hex.DecodeString(value); err != nil {
		return ""
	}
	return value
}

func stringValue(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func number(value any) float64 {
	switch value := value.(type) {
	case json.Number:
		n, _ := value.Float64()
		return n
	case float64:
		return value
	case int:
		return float64(value)
	case int64:
		return float64(value)
	case string:
		n, _ := strconv.ParseFloat(value, 64)
		return n
	}
	return 0
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
