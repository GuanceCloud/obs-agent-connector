package receiver

import (
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/native"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/metrics"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/model"
)

func buildMetrics(spans []model.Span) []model.Metric {
	for _, span := range spans {
		if span.Attributes[native.CancelledOperationAttribute] == true {
			return cancellationMetrics(spans)
		}
	}
	return metrics.Build(spans)
}

func cancellationMetrics(spans []model.Span) []model.Metric {
	var out []model.Metric
	for _, span := range spans {
		// Keep source ownership exact, including operations with identical time
		// windows. A cancellation must not erase another failure's error type.
		points := metrics.Build([]model.Span{span})
		if span.Attributes[native.CancelledOperationAttribute] == true {
			for i := range points {
				if span.Attributes["error.type"] == nil || span.Attributes["error.type"] == "" {
					// _OTHER is the shared builder's unknown-error fallback, not
					// an exception reported by a cancelled native operation.
					delete(points[i].Attributes, "error.type")
				}
				if points[i].Name == "gen_ai.workflow.duration" {
					points[i].Attributes["final_status"] = span.Attributes["final_status"]
				}
			}
		}
		out = append(out, points...)
	}
	return out
}
