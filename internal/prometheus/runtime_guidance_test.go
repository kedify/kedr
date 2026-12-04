package prometheus

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kedify/kedr/internal/config"
	"github.com/kedify/kedr/internal/model"
	"github.com/kedify/kedr/internal/strategy"
)

func TestWaitingJVMIgnoresPreviousLifetime(t *testing.T) {
	// All rows match the same Pod and revision. Neither a stale positive
	// backoff nor an exporter gauge identifies a currently running container.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rows := make([]string, 0, 3)
		for _, row := range [][2]string{{"kubernetes", "jvm_expected"}, {"kubernetes", "jvm_restart_backoff"}, {"jvm-exporter", "heap_max"}} {
			rows = append(rows, fmt.Sprintf(`{"metric":{"source":%q,"signal":%q,"namespace":"insights-step6-jvm","podUID":"uid","container":"app","workloadUID":"work","workloadRevision":"r1"},"values":[[3600,"1"]]}`, row[0], row[1]))
		}
		if _, err := fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, strings.Join(rows, ",")); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client, err := New(t.Context(), config.Default("simple"), server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, marked := range []bool{false, true} {
		pod := model.Pod{UID: "uid", Release: "r1", JVMExpected: marked}
		if marked {
			pod.JVMBackoffRestarts = 3
		}
		obj := model.Object{Namespace: "insights-step6-jvm", Name: "worker", Kind: "Deployment", UID: "work", Container: "app", Release: "r1", ObservedAt: 3600000, InventoryAvailable: true, Pods: []model.Pod{pod}}
		findings, err := client.RuntimeGuidance(t.Context(), obj, strategy.Metrics{EvaluationTime: obj.ObservedAt})
		if err != nil {
			t.Fatal(err)
		}
		if !marked {
			if len(findings) != 0 {
				t.Fatalf("unmarked waiting container: %+v", findings)
			}
			continue
		}
		if len(findings) != 1 || findings[0].State != "held" || findings[0].Proposed != 0 || !slices.Contains(findings[0].Missing, "running JVM container lifetime") || slices.Contains(findings[0].Missing, "fresh, complete revision inventory") {
			t.Fatalf("marked waiting container: %+v", findings)
		}
		if len(findings[0].Readings) != 2 {
			t.Fatalf("retained previous lifetime: %+v", findings[0].Readings)
		}
		for _, r := range findings[0].Readings {
			if r.Source != "kubernetes" || (r.Signal == "jvm_restart_backoff" && (r.Last != 3 || r.Samples != 1)) {
				t.Fatalf("unexpected status: %+v", r)
			}
		}
	}
}

func runtimeObject() model.Object {
	const at = 3600000
	allocations := model.EmptyAllocations()
	allocations.Limits[model.Memory] = model.Number(256 << 20)
	pod := model.Pod{UID: "uid", Name: "pod", Release: "r1", ContainerStartedAt: 1, GPUCount: 2, GPUProfile: "nvidia.com/gpu", Allocations: allocations}
	return model.Object{Namespace: "insights-step6-mixed", Kind: "Deployment", Name: "worker", UID: "work", Container: "app", Release: "r1", ObservedAt: at, InventoryAvailable: true, InventoryObservedAt: at, Allocations: allocations, Pods: []model.Pod{pod}}
}

func TestIndependentRuntimeEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, profile      string
		recorded           float64
		missingGC, backoff bool
		wantGPU, wantJVM   string
	}{
		{"unmarked running exporter", "nvidia.com/gpu", 2, false, false, "proposal", "proposal"},
		{"allocation disagrees with Pod", "nvidia.com/gpu", 1, false, false, "held", "proposal"},
		{"ambiguous allocation", "mixed", 2, false, false, "held", "proposal"},
		{"claim backed allocation", "dra", 2, false, false, "held", "proposal"},
		{"retained GPU window during backoff", "nvidia.com/gpu", 2, false, true, "held", "held"},
		{"current named container in backoff", "nvidia.com/gpu", 2, false, true, "held", "held"},
		{"missing GC", "nvidia.com/gpu", 2, true, false, "proposal", "held"},
		{"previous container lifetime", "nvidia.com/gpu", 2, false, false, "proposal", "held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := runtimeObject()
			obj.Pods[0].GPUProfile = tc.profile
			// Current Waiting state has no running start. All remote gauges
			// still match Pod, workload and revision and look otherwise valid.
			if tc.backoff {
				obj.Pods[0].JVMExpected = true
				obj.Pods[0].JVMBackoffRestarts = 3
				if tc.name != "retained GPU window during backoff" {
					obj.Pods[0].ContainerStartedAt = 0
				}
			} else if tc.name == "previous container lifetime" {
				obj.Pods[0].ContainerStartedAt = 2750 * 1000
			}
			rows := []any{}
			add := func(signal, source, device, profile string, value float64) {
				labels := map[string]string{"signal": signal, "source": source, "podUID": "uid", "namespace": obj.Namespace, "container": "app", "workloadUID": "work", "workloadRevision": "r1", "deviceUUID": device, "profile": profile}
				samples := make([]any, 0, 17)
				minutes := 16
				if signal == "representative_peak" {
					minutes = 14
				}
				for m := minutes; m >= 0; m-- {
					samples = append(samples, []any{3600 - m*60, strconv.FormatFloat(value, 'g', -1, 64)})
				}
				rows = append(rows, map[string]any{"metric": labels, "values": samples})
			}
			add("allocation", "kubernetes", "", "nvidia.com/gpu", tc.recorded)
			if tc.name == "previous container lifetime" {
				// A prior lifetime returned inside the finding window cannot
				// contradict the allocation attested in the current lifetime.
				add("allocation", "kubernetes", "", "previous-profile", 42)
				rows[len(rows)-1].(map[string]any)["values"] = []any{[]any{2749, "42"}}
			}
			for i, uuid := range []string{"GPU-fixture-a", "GPU-fixture-b"} {
				add("utilization", "dcgm", uuid, "Tesla T4", float64(35*(1-i)))
				add("framebuffer_used", "dcgm", uuid, "Tesla T4", float64(4096*(1-i)))
				add("framebuffer_total", "dcgm", uuid, "Tesla T4", 15360)
				add("exclusive", "device-inventory", uuid, "Tesla T4", 1)
			}
			add("queue", "serving", "", "", 0)
			add("throughput", "serving", "", "", 10)
			add("single_device_capacity", "verified-canary", "", "Tesla T4", 16)
			add("representative_peak", "verified-history", "", "Tesla T4", 12)
			for name, value := range map[string]float64{"heap_used": 232 << 20, "heap_committed": 240 << 20, "heap_max": 240 << 20, "nonheap_used": 8 << 20, "direct_used": 8 << 20, "gc_fraction": 0.08, "container_limit": 256 << 20, "container_used": 245 << 20, "container_working_set": 241 << 20} {
				if name == "gc_fraction" && tc.missingGC {
					continue
				}
				source := "jvm-exporter"
				if strings.HasPrefix(name, "container_") {
					source = "cgroup"
				}
				add(name, source, "", "", value)
			}
			for key, foreign := range map[string]string{"namespace": "other", "workloadUID": "old", "container": "sidecar", "workloadRevision": "r0", "podUID": "prior"} {
				add("allocation", "kubernetes", "", "nvidia.com/gpu", 42)
				rows[len(rows)-1].(map[string]any)["metric"].(map[string]string)[key] = foreign
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": rows}}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			client, err := New(t.Context(), config.Default("simple"), server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			found, err := client.RuntimeGuidance(t.Context(), obj, strategy.Metrics{EvaluationTime: obj.ObservedAt})
			if err != nil || len(found) != 2 {
				t.Fatalf("findings %v error %v", found, err)
			}
			for _, f := range found {
				want := tc.wantGPU
				if f.Resource == "jvm" {
					want = tc.wantJVM
				}
				if f.State != want {
					t.Errorf("%s got %s want %s: %v", f.Resource, f.State, want, f.Missing)
				}
				if want == "proposal" {
					score := 95
					if f.Resource == "gpu" {
						score = 88 // 14 minutes of verified demand reporting.
					}
					if f.TrialConfidence == nil || f.TrialConfidence.Score != score {
						t.Errorf("%s trial confidence %+v, want %d", f.Resource, f.TrialConfidence, score)
					}
				} else if f.TrialConfidence != nil {
					t.Errorf("held %s trial has confidence: %+v", f.Resource, f.TrialConfidence)
				}
				// Stress a retained known start with a newer native backoff:
				// otherwise qualified GPU evidence cannot authorize a resize.
				if f.Resource == "gpu" && tc.name == "retained GPU window during backoff" && !slices.Contains(f.Missing, "running container lifetime for GPU sizing") {
					t.Fatalf("missing restart gate: %+v", f)
				}
				if f.Resource == "gpu" && tc.name == "previous container lifetime" {
					if slices.Contains(f.Missing, "GPU allocation consistent with current Pod inventory") || f.ResourceHours == nil {
						t.Fatalf("prior allocation affected current lifetime: %+v", f)
					}
					continue
				}
				if f.Resource == "gpu" && want == "held" && ((!tc.backoff && f.ResourceHours != nil) || f.Proposed != 0) {
					t.Errorf("ambiguous allocation produced sizing: %+v", f)
				}
			}
		})
	}
}

func TestNativeSnapshotsOverPodBudget(t *testing.T) {
	obj := runtimeObject()
	pod := obj.Pods[0]
	obj.Pods = nil
	for i := range runtimePodBudget + 1 {
		p := pod
		p.JVMExpected = true
		p.UID = fmt.Sprintf("uid-%d", i)
		obj.Pods = append(obj.Pods, p)
	}
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("oversized exporter query") }))
	defer server.Close()
	client, err := New(t.Context(), config.Default("simple"), server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	obj.ObservedAt -= 120000
	found, err := client.RuntimeGuidance(t.Context(), obj, strategy.Metrics{EvaluationTime: obj.InventoryObservedAt})
	if err == nil || !strings.Contains(err.Error(), "32-Pod budget") || len(found) != 2 {
		t.Fatalf("got %v, %v", found, err)
	}
	for _, f := range found {
		if f.State != "held" || len(f.Readings) != runtimePodBudget {
			t.Fatalf("%s %s retained %d snapshots", f.Resource, f.State, len(f.Readings))
		}
		for _, r := range f.Readings {
			if r.LastAt != obj.InventoryObservedAt {
				t.Errorf("snapshot %d vs inventory %d", r.LastAt, obj.InventoryObservedAt)
			}
		}
	}
}

func TestNativeBackoffWithEmptyOrUnavailableExporter(t *testing.T) {
	for _, tc := range []struct {
		name       string
		response   string
		queryError bool
	}{
		{name: "empty source", response: `[]`},
		// A correctly decoded 513th series makes the exporter unavailable
		// under the adapter budget without waiting for HTTP retry backoff.
		{name: "source exceeds series budget", response: "[" + strings.Repeat("{},", 512) + "{}]", queryError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":%s}}`, tc.response)
			}))
			defer server.Close()
			client, err := New(t.Context(), config.Default("simple"), server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			obj := runtimeObject()
			obj.Pods[0].GPUCount = 0
			obj.Pods[0].JVMExpected = true
			obj.Pods[0].JVMBackoffRestarts = 4
			obj.Pods[0].ContainerStartedAt = 0
			f, err := client.RuntimeGuidance(t.Context(), obj, strategy.Metrics{EvaluationTime: obj.InventoryObservedAt})
			if (err != nil) != tc.queryError || len(f) != 1 || f[0].State != "held" || len(f[0].Readings) != 2 {
				t.Fatalf("findings %+v error %v", f, err)
			}
			if !slices.Contains(f[0].Missing, "running JVM container lifetime") || slices.Contains(f[0].Missing, "fresh, complete revision inventory") != tc.queryError {
				t.Fatalf("misclassified runtime hold: %v", f[0].Missing)
			}
			for _, r := range f[0].Readings {
				if r.Source != "kubernetes" || r.LastAt != obj.InventoryObservedAt || r.Signal == "jvm_restart_backoff" && r.Last != 4 {
					t.Fatalf("unexpected native reading %+v", r)
				}
			}
		})
	}
}

func TestExporterCannotAttestDedicatedGPUInventory(t *testing.T) {
	obj := runtimeObject()
	obj.Pods[0].GPUProfile = "nvidia.com/mig-1g.5gb"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"source":"kubernetes","signal":"allocation","profile":%q,"gpuInventory":"dedicated-v1","namespace":%q,"container":"app","workloadUID":"work","workloadRevision":"r1","podUID":"uid"},"values":[[3600,"2"]]}]}}`, obj.Pods[0].GPUProfile, obj.Namespace)
	}))
	defer server.Close()
	client, err := New(t.Context(), config.Default("simple"), server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, err := client.RuntimeGuidance(t.Context(), obj, strategy.Metrics{EvaluationTime: obj.InventoryObservedAt})
	if err != nil || len(f) != 1 || len(f[0].Readings) != 1 || f[0].State != "held" || f[0].Readings[0].GPUInventory != "" {
		t.Fatalf("forged dedicated inventory: %+v, %v", f, err)
	}
}

func TestGPUAllocationBeforeReleaseBoundary(t *testing.T) {
	obj := runtimeObject()
	obj.RolloutBoundaryVerified, obj.ReleaseStartedAt = true, 3_570_000
	for _, ts := range []int64{3569, 3570} {
		t.Run(strconv.FormatInt(ts, 10), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"signal":"allocation","source":"kubernetes","podUID":"uid","namespace":"insights-step6-mixed","container":"app","profile":"nvidia.com/gpu"},"values":[[%d,"42"]]}]}}`, ts)
			}))
			defer server.Close()
			client, err := New(t.Context(), config.Default("simple"), server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			findings, err := client.RuntimeGuidance(t.Context(), obj, strategy.Metrics{EvaluationTime: obj.ObservedAt})
			if err != nil || len(findings) != 1 {
				t.Fatalf("findings: %+v, %v", findings, err)
			}
			f := findings[0]
			conflict := slices.Contains(f.Missing, "GPU allocation consistent with current Pod inventory")
			if conflict != (ts*1000 >= obj.ReleaseStartedAt) {
				t.Fatalf("allocation conflict at %d: %s (%v)", ts, f.Summary, f.Missing)
			}
			if !conflict && (len(f.Readings) != 1 || f.Readings[0].Last != 2 || f.Readings[0].LastAt != obj.InventoryObservedAt) {
				t.Fatalf("expected live native allocation: %+v", f.Readings)
			}
		})
	}
}
