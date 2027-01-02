package report

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kedify/kedr/internal/config"
	"github.com/kedify/kedr/internal/model"
	rg "github.com/kedify/recommender/runtimeguidance"
)

func TestLiveEvidenceIsVisibleAndExcludedFromSavedScan(t *testing.T) {
	count := int32(1)
	scan := model.Scan{Object: model.Object{
		Release: "current", HPA: &model.HPA{Live: []model.HPAObservation{
			{Name: "hpa-one-live", Owner: "standalone", CurrentReplicas: &count, MinReplicas: 1, MaxReplicas: 3},
			{Name: "hpa-two-live", Owner: "standalone", MinReplicas: 1, MaxReplicas: 3},
		}}, LivePodFailures: []model.PodFailureObservation{
			{PodName: "pod-one-live", Release: "current", Restarts: &count, TerminationReason: "OOMKilled", TerminatedAt: 12345},
			{PodName: "old-pod-live", Release: "old", Restarts: &count},
		},
	}}
	text := liveEvidenceNotes(scan.Object, true)
	for _, token := range []string{"Multiple HPAs", "hpa-one-live", "hpa-two-live", "pod-one-live restarts 1", "OOMKilled", "desired unknown"} {
		if !strings.Contains(text, token) {
			t.Fatalf("missing %q in %q", token, text)
		}
	}
	if strings.Contains(text, "old-pod-live") {
		t.Fatalf("older release leaked into observations: %q", text)
	}
	saved, err := json.Marshal(scan)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "-live") {
		t.Fatalf("live evidence leaked into persisted scan: %s", saved)
	}
}

func TestRuntimeEvidenceShowsSelectedAllocationAndJVMCanary(t *testing.T) {
	object := model.Object{RuntimeGuidance: []rg.Finding{
		{Resource: "gpu", State: "held", Summary: "Idle compute still holds framebuffer memory", Readings: []rg.Reading{
			{Signal: "allocation", Last: 1, Profile: "nvidia.com/gpu"},
			{Signal: "utilization", Device: "GPU-a", Profile: "A100-SXM4-80GB", Unit: "%", Last: 0},
			{Signal: "framebuffer_used", Device: "GPU-a", Unit: "MiB", Last: 28672},
		}},
		{Resource: "gpu", State: "observed", Readings: []rg.Reading{
			{Signal: "allocation", Last: 1, Profile: "amd.com/gpu"},
			{Signal: "framebuffer_used", Source: "amd-device-metrics", Unit: "MiB", Last: 2048},
			{Signal: "framebuffer_total", Source: "amd-device-metrics", Unit: "MiB", Last: 196608},
		}},
		{Resource: "gpu", State: "proposal", Original: 2, Proposed: 1, Unit: "devices", ReservationCoverage: 1, Efficiency: &rg.ServingEfficiency{RequestsPerGPUHour: 18000, From: 1000, To: 901000},
			TrialConfidence: &rg.TrialConfidence{Score: 88, Coverage: 14.0 / 15, LimitingSignal: "framebuffer_used", LimitingDevice: "GPU-b"}},
		{Resource: "jvm", State: "proposal", Original: 256 << 20, Proposed: 288 << 20, Unit: "bytes", Readings: []rg.Reading{
			{Signal: "heap_committed", Last: 240 << 20},
			{Signal: "gc_fraction", Last: 0.08},
		}},
	}}
	cfg := config.Default("simple")
	cfg.RuntimeGuidance = true
	saved := fixture()
	saved.Scans[0].Object.RuntimeGuidance = object.RuntimeGuidance
	output, err := RenderFile(saved, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"reservation coverage 100.0% of 15 min", "≈18000 successful requests per reserved GPU-hour over 15.0 min", "1 nvidia.com/gpu allocated", "A100-SXM4-80GB 0.0% utilization", "framebuffer used 28672.0 MiB", "heap committed 240.0 MiB", "GC 8.0%", "container limit 256 → 288 MiB", "1 amd.com/gpu allocated", "VRAM used 2048.0 MiB", "VRAM capacity 196608.0 MiB", "GPU count 2 → 1", "trial confidence 88% · framebuffer used (GPU-b) coverage 93.3%"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in %q", want, output)
		}
	}
	if count := strings.Count(output, "trial confidence"); count != 1 {
		t.Fatalf("expected just the scored proposal in the table, got %d", count)
	}
	for _, format := range []string{"json", "yaml"} {
		cfg.Format = format
		structured, err := RenderFile(saved, cfg)
		if err != nil || strings.Count(structured, "trialConfidence") != 1 || !strings.Contains(structured, "limitingDevice") {
			t.Errorf("%s trial confidence and limiting signal: %s (%v)", format, structured, err)
		}
	}
}

func TestGCPercentKeepsSmallRecordedPauses(t *testing.T) {
	for f, want := range map[float64]string{0: "0%", 0.0000087: "<0.01%", 0.0002: "0.02%", 0.08: "8.0%"} {
		if got := gcPercent(f); got != want {
			t.Errorf("%v: got %q want %q", f, got, want)
		}
	}
}

func TestFullWindowJVMConfidenceNamesLimitingSignal(t *testing.T) {
	f := rg.Finding{Resource: "jvm", State: "proposal", Original: 256 << 20, Proposed: 288 << 20, Unit: "bytes",
		TrialConfidence: &rg.TrialConfidence{Score: 95, Coverage: 1, LimitingSignal: "heap_max"}}
	notes := liveEvidenceNotes(model.Object{RuntimeGuidance: []rg.Finding{f}}, false)
	if !strings.Contains(notes, "trial confidence 95% · heap max coverage 100.0%") {
		t.Fatal(notes)
	}
}

func TestGPURequestRatePrecision(t *testing.T) {
	for _, tc := range []struct {
		rate float64
		want string
	}{
		{0, "≈0"}, {0.00001, "<0.0001"}, {0.0001, "≈0.0001"},
		{99.94, "≈99.94"}, {100, "≈100"}, {100.4, "≈100"},
	} {
		object := model.Object{RuntimeGuidance: []rg.Finding{{
			Resource: "gpu", ReservationCoverage: 1,
			Efficiency: &rg.ServingEfficiency{RequestsPerGPUHour: tc.rate, From: 1000, To: 901000},
		}}}
		if got := liveEvidenceNotes(object, true); !strings.Contains(got, tc.want+" successful requests per reserved GPU-hour") {
			t.Errorf("rate %g, want %s in %q", tc.rate, tc.want, got)
		}
	}
}
