package report

import (
	"strings"
	"testing"

	"github.com/kedify/kedr/internal/model"
)

func TestLiveCPURequestImpact(t *testing.T) {
	scan := model.Scan{Object: model.Object{Container: "worker", Release: "rs", InventoryAvailable: true, Pods: []model.Pod{{Release: "rs", CPURequests: map[string]float64{"worker": 200, "sidecar": 100}}}, HPA: &model.HPA{Live: []model.HPAObservation{{Name: "queue", Owner: "standalone", Metrics: []model.HPAMetricObservation{{Type: "Resource", Resource: model.CPU, TargetType: "Utilization", Target: 50}}}}}},
		Recommended: model.Recommendation{Requests: map[model.ResourceType]model.RecommendationValue{model.CPU: {Value: model.Number(.1)}}}}
	if got := cpuTargetNotes(scan); !strings.Contains(got, "150.00m → 100.00m") {
		t.Fatal(got)
	}
	scan.Object.ExcludedPods = 1
	if got := cpuTargetNotes(scan); !strings.Contains(got, "unavailable") {
		t.Fatal(got)
	}
}
