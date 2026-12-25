package privacy

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func TestPolicyPreservesLegacyCredentialBehaviorAndObservesRawFields(t *testing.T) {
	value := map[string]any{
		"credentials": map[string]any{"payload": "fixture"},
		"message":     "Authorization: Basic TEST_FIXTURE\npassword=fixture-value\nBearer fixture-bearer\n",
		"pem":         "-----BEGIN PRIVATE KEY-----\nfixture\n-----END PRIVATE KEY-----",
	}
	safe, findings := (Policy{}).Apply("preview", ToolArguments, "tool.arguments", value, 4000)
	if want := Sanitize(value, 4000); !reflect.DeepEqual(safe, want) {
		t.Fatalf("legacy credential behavior changed: got %#v, want %#v", safe, want)
	}
	observed, observedFindings := (Policy{}).ApplyObserved("full", ToolArguments, "tool.arguments", value, 0)
	if !reflect.DeepEqual(observed, value) || !reflect.DeepEqual(observedFindings, findings) {
		t.Fatalf("observer did not preserve values or agree on findings: %#v %#v", observed, observedFindings)
	}
	for _, id := range []string{"credential-key", "credential-header", "credential-assignment", "credential-bearer", "credential-private-key-block"} {
		if !hasFinding(findings, id, "tool.arguments.*") {
			t.Errorf("missing %s finding: %#v", id, findings)
		}
	}
	observed.(map[string]any)["message"] = "changed"
	if value["message"] == "changed" {
		t.Fatal("observer returned an alias to the input")
	}
}

func TestJoinedAssistantTextReportsFindingsWithKeepOrDroppedParts(t *testing.T) {
	const path = "gen_ai.output.messages.0.content"
	raw := []any{
		map[string]any{"type": "text", "text": "Bearer"},
		map[string]any{"type": "text", "text": "fixture-split-value"},
	}
	kept := append([]any(nil), raw...)
	configPath := filepath.Join(t.TempDir(), "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", configPath)
	writeTestConfig(t, configPath, []byte(`{"privacy":{"defaults":{"rules":[
		{"id":"keep-joined","fieldPath":"gen_ai.output.messages.0.content","action":"keep"}
	]}}}`))
	policy, err := LoadPolicy("", "pi")
	if err != nil {
		t.Fatal(err)
	}
	joined, findings := policy.FilterJoinedText("full", AssistantOutput, path, raw, kept, 100)
	if joined != "" || !reflect.DeepEqual(kept, raw) || !hasFinding(findings, "credential-bearer", path) {
		t.Fatalf("configured keep did not retain multipart text and risk findings: %q, %v", joined, findings)
	}
	joined, findings = (Policy{}).FilterJoinedText("full", AssistantOutput, path, raw, nil, 100)
	if joined != "" || !hasFinding(findings, "credential-bearer", path) {
		t.Fatalf("dropped parts were restored or their risk was lost: %q, %v", joined, findings)
	}
}

func TestLoadPolicyMergesCategoriesAndRules(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", "")
	path := filepath.Join(home, ".obs-agent-connector", "config.json")
	writeTestConfig(t, path, []byte(`{
		"unrelated": {"preserve": true},
		"privacy": {
			"defaults": {
				"categories": {"toolResults": false, "assistantOutput": false},
				"rules": [
					{"id": "phone-number", "enabled": true},
					{"id": "custom", "fieldPath": "tool.arguments.*.note", "pattern": "fixture", "action": "replace", "replacement": "$literal", "riskType": "example"},
					{"id": "selected", "fieldPath": "tool.arguments.0.extra", "action": "drop"}
				]
			},
			"agents": {"codex": {
				"categories": {"toolResults": true},
				"rules": [{"id": "phone-number", "enabled": false}, {"id": "custom", "replacement": "override"}]
			}}
		}
	}`))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	codex, err := LoadPolicy("", "codex")
	if err != nil {
		t.Fatal(err)
	}
	pi, err := LoadPolicy(home, "pi")
	if err != nil {
		t.Fatal(err)
	}
	if !codex.Allows("full", ToolResults) || codex.Allows("full", AssistantOutput) || pi.Allows("preview", ToolResults) || !pi.Allows("preview", SystemInstructions) {
		t.Fatal("category merge changed unrelated categories")
	}
	if codex.Allows("none", ToolArguments) || pi.Allows("full", Category("unknown")) {
		t.Fatal("disabled mode or unknown category allowed content")
	}
	input := []any{
		map[string]any{"note": "fixture 415-555-0136", "extra": "omit", "other": "fixture"},
		map[string]any{"note": "unmatched", "extra": "preserve"},
	}
	got, findings := codex.ApplyObserved("preview", ToolArguments, "tool.arguments", input, 0)
	want := []any{
		map[string]any{"note": "override 415-555-0136", "other": "fixture"},
		map[string]any{"note": "unmatched", "extra": "preserve"},
	}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(findings, []Finding{
		{RuleID: "custom", RiskType: "example", Category: ToolArguments, FieldPath: "tool.arguments.*.*"},
	}) {
		t.Fatalf("unexpected per-agent result: %#v, %#v", got, findings)
	}
	got, findings = pi.Apply("full", ToolArguments, "tool.arguments", input, 4000)
	wantNote := "$literal [REDACTED]"
	if got.([]any)[0].(map[string]any)["note"] != wantNote || !hasFinding(findings, "phone-number", "tool.arguments.*.*") {
		t.Fatalf("unexpected shared result: %#v, %#v", got, findings)
	}
	for _, tc := range []struct {
		mode     string
		category Category
	}{{"none", ToolArguments}, {"full", ToolResults}} {
		if value, findings := pi.Apply(tc.mode, tc.category, "tool.arguments", "Bearer fixture-bearer", 20); value != nil || len(findings) != 0 {
			t.Fatalf("disabled category processed content: %#v, %#v", value, findings)
		}
	}
}

func TestLoadPolicyConfigOverrideAndUTF16(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", "")
	defaultPolicy, err := LoadPolicy(home, "omp")
	if err != nil || !defaultPolicy.Allows("preview", ToolResults) {
		t.Fatalf("missing optional config changed defaults: %v", err)
	}
	path := filepath.Join(t.TempDir(), "connector.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", " "+path+" ")
	words := utf16.Encode([]rune(`{"privacy":{"defaults":{"categories":{"attachments":false}}}}`))
	body := []byte{0xff, 0xfe}
	for _, word := range words {
		body = binary.LittleEndian.AppendUint16(body, word)
	}
	writeTestConfig(t, path, body)
	policy, err := LoadPolicy(home, "omp")
	if err != nil || policy.Allows("full", Attachments) {
		t.Fatalf("UTF-16 override ignored: %v", err)
	}
}

func TestLoadPolicyFailsClosedWithSafeDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "privacy-fixture.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", path)
	for _, config := range []string{
		`malformed {`,
		`{"privacy":null}`,
		`{"privacy":{"defaults":{"categories":{"toolResults":null}}}}`,
		`{"privacy":{"defaults":{"categories":{"result":false}}}}`,
		`{"privacy":{"defaults":{"rules":[null]}}}`,
		`{"privacy":{"defaults":{"rules":[{"id":"bad","pattern":"[fixture","action":"mask"}]}}}`,
		`{"privacy":{"agents":{"omp":{"rules":[{"id":"bad","fieldPath":"tool..arguments","action":"mask"}]}}}}`,
		`{"privacy":{"defaults":{"rules":[{"id":"bad","pattern":"fixture","action":"redact"}]}}}`,
		`{"privacy":{"defaults":{"rules":[{"id":"bad","action":"keep"}]}}}`,
		`{"privacy":{"defaults":{"rules":[{"id":"phone-number","enabled":true},{"id":"phone-number","enabled":false}]}}}`,
	} {
		writeTestConfig(t, path, []byte(config))
		policy, err := LoadPolicy("", "codex")
		if !errors.Is(err, errInvalidPolicy) || strings.Contains(err.Error(), "fixture") {
			t.Fatalf("expected generic diagnostic for invalid policy: %v", err)
		}
		value, findings := policy.Apply("full", UserInput, "user.input", "Bearer fixture-bearer", 4000)
		if value != nil || len(findings) != 0 || policy.Allows("preview", ToolResults) {
			t.Fatalf("invalid policy allowed content: %#v, %#v", value, findings)
		}
	}
}

func TestPolicyFindsRisksBeforeDroppingAndClipping(t *testing.T) {
	policy := testPolicy(t, `{"defaults":{"rules":[
		{"id":"drop-container","fieldPath":"tool.results.*.container","action":"drop"},
		{"id":"late-value","pattern":"end-fixture","action":"mask","riskType":"example"}
	]}}`)
	container := map[string]any{"fixture-file.md": "Bearer fixture-bearer", "secret": "fixture"}
	value := []any{map[string]any{"container": container}, strings.Repeat("x", 100) + "end-fixture"}
	safe, findings := policy.Apply("preview", ToolResults, "tool.results", value, 4)
	want := []any{map[string]any{}, "xxxx"}
	if !reflect.DeepEqual(safe, want) {
		t.Fatalf("drop and clipping mismatch: %#v", safe)
	}
	for _, id := range []string{"credential-key", "credential-bearer"} {
		if !hasFinding(findings, id, "tool.results.*.*.*") {
			t.Errorf("missing %s finding on dropped child: %#v", id, findings)
		}
	}
	if !hasFinding(findings, "late-value", "tool.results.*") {
		t.Fatalf("risk past preview limit not found: %#v", findings)
	}

	items := make([]any, maxItems+1)
	items[maxItems] = "end-fixture"
	_, findings = policy.Apply("full", ToolResults, "tool.results", items, 20)
	if !hasFinding(findings, "late-value", "tool.results.*") {
		t.Fatal("risk past the collection item limit was missed")
	}
	nested := any("end-fixture")
	for range maxDepth + 2 {
		nested = []any{nested}
	}
	_, findings = policy.Apply("full", ToolResults, "tool.results", nested, 20)
	if !hasFinding(findings, "late-value", "tool.results"+strings.Repeat(".*", maxDepth+2)) {
		t.Fatal("risk past the collection depth limit was missed")
	}
}

func TestPolicyJSONArgumentRulesPreserveStringRepresentation(t *testing.T) {
	policy := testPolicy(t, `{"defaults":{"rules":[
		{"id":"keep-header","fieldPath":"tool.arguments.headers.authorization","action":"keep"},
		{"id":"remove-file","fieldPath":"tool.arguments.files.0.fixture-file","action":"drop"},
		{"id":"phone-number","enabled":true}
	]}}`)
	raw := ` { "headers": {"authorization":"Bearer fixture-bearer"}, "files":[{"fixture-file":"omit"}], "text":"+86 13800138000 and (415) 555-0136", "n":9007199254740993 } `
	safe, findings := policy.Apply("full", ToolArguments, "tool.arguments", raw, 4000)
	want := `{"files":[{}],"headers":{"authorization":"Bearer fixture-bearer"},"n":9007199254740993,"text":"[REDACTED] and [REDACTED]"}`
	if safe != want {
		t.Fatalf("unexpected JSON argument: %s", safe)
	}
	if !hasFinding(findings, "credential-key", "tool.arguments.*.*") ||
		!hasFinding(findings, "phone-number", "tool.arguments.*") {
		t.Fatalf("missing JSON argument findings: %#v", findings)
	}
	if got := FormatPreview(safe, 4000); !strings.Contains(got, "Bearer fixture-bearer") {
		t.Fatalf("preview re-sanitized an explicit keep: %s", got)
	}
	unmatched := ` {"metadata":{"id":7}} `
	if got, _ := policy.Apply("full", ToolArguments, "tool.arguments", unmatched, 4000); got != unmatched {
		t.Fatalf("rewrote a JSON argument with no applicable rule: %#v", got)
	}
	if got, _ := (Policy{}).ApplyObserved("preview", ToolArguments, "tool.arguments", raw, 0); got != raw {
		t.Fatalf("observer rewrote a JSON argument by default: %#v", got)
	}
}

func TestPolicyRuleOverridesAndPreviewFormatting(t *testing.T) {
	policy := testPolicy(t, `{"defaults":{"rules":[
		{"id":"credential-assignment","enabled":false},
		{"id":"keep-text","pattern":"Bearer safe-fixture","action":"keep"},
		{"id":"credential-bearer","action":"replace","replacement":"$literal"},
		{"id":"drop-text","pattern":"omit-me","action":"drop"}
	]}}`)
	value, findings := policy.Apply("preview", UserInput, "user.input", "password=fixture\nBearer safe-fixture\tBearer replace-fixture", 4000)
	if got := FormatPreview(value, 4000); got != "password=fixture Bearer safe-fixture $literal" {
		t.Fatalf("unexpected processed preview: %q", got)
	}
	if hasFinding(findings, "credential-assignment", "user.input") || !hasFinding(findings, "credential-bearer", "user.input") {
		t.Fatalf("unexpected findings for configured credential rules: %#v", findings)
	}
	value, findings = policy.Apply("full", UserInput, "user.input", "omit-me Bearer fixture-bearer", 4000)
	if value != nil || !hasFinding(findings, "credential-bearer", "user.input") {
		t.Fatalf("drop discarded risk findings or retained content: %#v, %#v", value, findings)
	}
	if got := FormatPreview("α\tβγ", 3); got != "α β" || FormatPreview(nil, 3) != "" {
		t.Fatalf("preview did not normalize whitespace after rune clipping: %q", got)
	}
}

func TestAttachFindingsIsBoundedStableAndDeduplicated(t *testing.T) {
	span := model.Span{TraceID: "trace-fixture", SpanID: "span-fixture"}
	var candidates []Finding
	for index := 0; index < 50; index++ {
		candidates = append(candidates, Finding{RuleID: fmt.Sprintf("rule-%02d", index), RiskType: "fixture", Category: ToolArguments, FieldPath: "tool.arguments.*"})
	}
	AttachFindings(&span, candidates[20:])
	AttachFindings(&span, candidates)
	body := span.Attributes[findingsAttribute].(string)
	AttachFindings(&span, candidates[:20])
	if span.Attributes[findingsAttribute] != body {
		t.Fatal("attaching duplicates changed the encoded attribute")
	}
	var payload []spanFinding
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload) != maxFindings {
		t.Fatalf("expected writer limit of %d, got %d", maxFindings, len(payload))
	}
	for index, item := range payload {
		if item.Finding != candidates[index] || item.TraceID != span.TraceID || item.SpanID != span.SpanID {
			t.Fatalf("wrong order, finding, or origin: %#v", item)
		}
	}
	if strings.Contains(body, "offset") || strings.Contains(body, "snippet") {
		t.Fatal("unexpected payload data in risk findings")
	}
}

func TestOptInBuiltInScenarios(t *testing.T) {
	policy := testPolicy(t, `{"defaults":{"rules":[
		{"id":"email-address","enabled":true},
		{"id":"ipv4-address","enabled":true},
		{"id":"credential-jwt","enabled":true}
	]}}`)
	const path = "gen_ai.tool.call.result"
	for _, item := range []struct{ value, rule string }{
		{"fixture.user+tag@example.invalid", "email-address"},
		{"192.0.2.42", "ipv4-address"},
		{"eyJmaXh0dXJl.eyJzeW50aGV0aWM.fixture-signature", "credential-jwt"},
	} {
		if value, findings := (Policy{}).Apply("full", ToolResults, path, item.value, 1024); value != item.value || len(findings) != 0 {
			t.Fatalf("%s should be disabled by default", item.rule)
		}
		value, findings := policy.ApplyObserved("full", ToolResults, path, item.value, 1024)
		if value != masked || !hasFinding(findings, item.rule, path) {
			t.Fatalf("%s did not mask and report the enabled scenario", item.rule)
		}
		if len((Policy{}).RetainFindings("full", findings)) != 0 || len(policy.RetainFindings("none", findings)) != 0 {
			t.Fatalf("%s survived replay with the rule or capture disabled", item.rule)
		}
	}
}

func hasFinding(findings []Finding, id, path string) bool {
	for _, finding := range findings {
		if finding.RuleID == id && finding.FieldPath == path {
			return true
		}
	}
	return false
}

func testPolicy(t *testing.T, privacy string) Policy {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("OBS_AGENT_CONNECTOR_CONFIG", path)
	writeTestConfig(t, path, []byte(`{"privacy":`+privacy+`}`))
	policy, err := LoadPolicy("", "codex")
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func writeTestConfig(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyBridgePreservesLegacyCredentialStages(t *testing.T) {
	const value = "token=Bearer fixture-bearer\nBearer\u00a0fixture-nbsp\nAuthorization\u3000: fixture-header"
	want := "token=[REDACTED] [REDACTED]\nBearer [REDACTED]\nAuthorization: [REDACTED]"
	safe, findings := (Policy{}).ApplyBridge("full", ToolArguments, "tool.arguments", value, 4000)
	if safe != want {
		t.Fatalf("bridge credential output changed: got %q, want %q", safe, want)
	}
	for _, id := range []string{"credential-assignment", "credential-bearer", "credential-header"} {
		if !hasFinding(findings, id, "tool.arguments") {
			t.Errorf("missing bridge risk finding for %s: %#v", id, findings)
		}
	}
	safe, _ = (Policy{}).Apply("full", ToolArguments, "tool.arguments", "token=Bearer fixture-value", 4000)
	if safe != "token=[REDACTED] fixture-value" {
		t.Fatalf("bridge ordering changed the legacy Go-only path: %q", safe)
	}
	safe, _ = (Policy{}).ApplyBridge("full", ToolArguments, "tool.arguments", "token=Bearer Kfixture", 4000)
	if safe != "token=[REDACTED] Kfixture" {
		t.Fatalf("bridge matching changed the legacy ASCII case folds: %q", safe)
	}

	disabled := testPolicy(t, `{"defaults":{"rules":[{"id":"credential-bearer","enabled":false}]}}`)
	safe, findings = disabled.ApplyBridge("preview", UserInput, "user.input", "Bearer\u00a0fixture-nbsp", 4000)
	if safe != "Bearer\u00a0fixture-nbsp" || len(findings) != 0 {
		t.Fatalf("disabling a bridge credential rule left one stage active: %q, %#v", safe, findings)
	}
	keep := testPolicy(t, `{"defaults":{"rules":[{"id":"keep-fixture","pattern":"Bearer.fixture-nbsp","action":"keep"}]}}`)
	safe, findings = keep.ApplyBridge("preview", UserInput, "user.input", "Bearer\u00a0fixture-nbsp", 4000)
	if safe != "Bearer\u00a0fixture-nbsp" || !hasFinding(findings, "credential-bearer", "user.input") {
		t.Fatalf("explicit keep or bridge detection was lost: %q, %#v", safe, findings)
	}
}

func TestPolicyBridgePreservesCollectionLimitAndDetection(t *testing.T) {
	items := make([]any, maxItems+1)
	items[maxItems] = "Bearer fixture-bearer"
	safe, findings := (Policy{}).ApplyBridge("full", ToolArguments, "tool.arguments", items, 4000)
	if len(safe.([]any)) != maxItems || !hasFinding(findings, "credential-bearer", "tool.arguments.*") {
		t.Fatalf("bridge collection limit or detection changed: %#v", findings)
	}
}

func TestPolicyFingerprintReflectsEffectivePolicy(t *testing.T) {
	baseline := (Policy{}).Fingerprint()
	if len(baseline) != 64 || baseline != testPolicy(t, `{"defaults":{"categories":{"userInput":true}}}`).Fingerprint() {
		t.Fatal("equivalent defaults should share the same fingerprint")
	}
	first := testPolicy(t, `{"defaults":{"categories":{"toolResults":false,"userInput":true},"rules":[{"id":"phone-number","enabled":true}]}}`)
	second := testPolicy(t, `{"defaults":{"rules":[{"enabled":true,"id":"phone-number"}],"categories":{"userInput":true,"toolResults":false}}}`)
	if first.Fingerprint() == baseline || first.Fingerprint() != second.Fingerprint() {
		t.Fatal("fingerprint depends on JSON key ordering or ignored an effective change")
	}
	if first.Fingerprint() == testPolicy(t, `{"defaults":{"categories":{"toolResults":false}}}`).Fingerprint() ||
		first.Fingerprint() == testPolicy(t, `{"defaults":{"rules":[{"id":"phone-number","enabled":true}]}}`).Fingerprint() ||
		baseline == (Policy{closed: true}).Fingerprint() {
		t.Fatal("fingerprint missed a rule, category, or fail-closed change")
	}
	rulesA := testPolicy(t, `{"defaults":{"rules":[{"id":"a","pattern":"fixture","action":"keep"},{"id":"b","pattern":"fixture","action":"drop"}]}}`)
	rulesB := testPolicy(t, `{"defaults":{"rules":[{"id":"b","pattern":"fixture","action":"drop"},{"id":"a","pattern":"fixture","action":"keep"}]}}`)
	if rulesA.Fingerprint() == rulesB.Fingerprint() {
		t.Fatal("fingerprint missed a rule ordering change")
	}
}
