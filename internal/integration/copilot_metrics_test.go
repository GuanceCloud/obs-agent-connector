package integration_test

import (
	"reflect"
	"testing"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/otlp"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/proto"
)

func assertCopilotMetricMeasurementsEqual(t *testing.T, got, want []byte) {
	t.Helper()
	decode := func(body []byte) otlp.ExportMetricsServiceRequest {
		request, err := proto.DecodeExportMetricsServiceRequest(body)
		if err != nil {
			t.Fatal(err)
		}
		for _, resource := range request.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if metric.Name != "gen_ai.workflow.duration" || metric.Histogram == nil {
						continue
					}
					for i := range metric.Histogram.DataPoints {
						point := &metric.Histogram.DataPoints[i]
						if point.TimeUnixNano == 0 || point.StartTimeUnixNano > point.TimeUnixNano {
							t.Fatal("invalid workflow metric collection interval")
						}
						// Separate processor runs observe workflows at different real
						// times. Compare every measurement and label, excluding only
						// this collection interval; operation/Token times stay exact.
						point.StartTimeUnixNano, point.TimeUnixNano = 0, 0
					}
				}
			}
		}
		return request
	}
	if !reflect.DeepEqual(decode(got), decode(want)) {
		t.Fatal("Copilot content processing changed derived metric measurements")
	}
}
