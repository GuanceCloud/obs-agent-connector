package receiver

import (
	"reflect"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func TestCancellationMetricsDoNotRelabelOtherOperations(t *testing.T) {
	operation := func(name, status string) model.Span {
		return model.Span{
			Name: name, Status: model.SpanStatus{Code: "STATUS_CODE_ERROR"},
			DurationMs:        1000,
			StartTimeUnixNano: "1000000000", EndTimeUnixNano: "2000000000",
			Attributes: map[string]any{"status": status, "gen_ai.operation.name": "chat"},
		}
	}
	cancelledRoot := operation("invoke_agent", "error")
	cancelledRoot.Attributes["gen_ai.operation.name"] = "invoke_agent"
	cancelledRoot.Attributes["final_status"] = "cancelled"
	cancelledRoot.Attributes[native.CancelledOperationAttribute] = true
	cancelledCall := operation("llm", "error")
	cancelledCall.Attributes[native.CancelledOperationAttribute] = true
	unknownFailure := operation("llm", "error")
	typedFailure := operation("llm", "error")
	typedFailure.Attributes["error.type"] = "ProviderFailure"
	labelledCancellation := operation("llm", "error")
	labelledCancellation.Attributes[native.CancelledOperationAttribute] = true
	labelledCancellation.Attributes["error.type"] = "ExplicitCancelType"
	completed := operation("llm", "ok")
	completed.Status.Code = "STATUS_CODE_OK"
	completed.Attributes["gen_ai.usage.input_tokens"] = int64(17)
	completed.Attributes["gen_ai.usage.output_tokens"] = int64(9)
	spans := []model.Span{cancelledRoot, cancelledCall, unknownFailure, typedFailure, labelledCancellation, completed}
	got := buildMetrics(spans)
	var workflows, cancelledOperations, unknownErrors, typedErrors, successful, tokenSamples int
	for _, point := range got {
		if point.Name == "gen_ai.workflow.duration" {
			workflows++
			if point.Attributes["final_status"] != "cancelled" || point.Attributes["status"] != "error" || point.Attributes["error.type"] != nil {
				t.Fatal("workflow cancellation lost its terminal state or invented an exception", point.Attributes)
			}
		}
		if point.Name == "gen_ai.agent.operation.count" {
			switch point.Attributes["error.type"] {
			case "_OTHER":
				unknownErrors++
			case "ProviderFailure", "ExplicitCancelType":
				typedErrors++
			case nil:
				if point.Attributes["status"] == "error" {
					cancelledOperations++
				} else if point.Attributes["status"] == "ok" {
					successful++
				}
			}
		}
		if point.Name == "gen_ai.client.token.usage" {
			tokenSamples++
			if point.Attributes["status"] != "ok" || point.Value != 17 && point.Value != 9 {
				t.Fatal("completed model usage/status changed")
			}
		}
	}
	if workflows != 1 || cancelledOperations != 1 || unknownErrors != 1 || typedErrors != 2 || successful != 1 || tokenSamples != 2 {
		t.Fatalf("mixed-batch cancellation affected another operation: %d %d %d %d %d %d", workflows, cancelledOperations, unknownErrors, typedErrors, successful, tokenSamples)
	}
	if unknownFailure.Attributes["error.type"] != nil || typedFailure.Attributes["error.type"] != "ProviderFailure" {
		t.Fatal("metric normalization mutated source spans")
	}
	// Unmarked spans use the exact shared path, including existing behavior
	// for other Agent models; no shared semantic/metric implementation changes.
	plain := []model.Span{unknownFailure, typedFailure, completed}
	if !reflect.DeepEqual(buildMetrics(plain), metrics.Build(plain)) {
		t.Fatal("non-cancellation metrics changed")
	}
}
