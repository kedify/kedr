package prometheus

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kedify/kedr/internal/model"
	"github.com/kedify/kedr/internal/strategy"
	"github.com/kedify/recommender/analysis"
	rg "github.com/kedify/recommender/runtimeguidance"
)

// RuntimeGuidance uses original scrape timestamps and the live Kubernetes Pod
// inventory, independently of CPU sizing history and its missing-data warnings.
func (c *Client) RuntimeGuidance(ctx context.Context, o model.Object, metrics strategy.Metrics) ([]rg.Finding, error) {
	input := strategy.Input(c.cfg, metrics, o)
	if len(input.Containers) != 1 {
		return nil, nil
	}
	obs := input.Containers[0]
	if o.InventoryObservedAt > 0 {
		obs.Inventory.Timestamp = o.InventoryObservedAt
	}
	scope := rg.CurrentScope(obs.Target, obs.Identity, obs.Inventory, obs.Memory.CurrentLimit, metrics.EvaluationTime)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if len(scope.CurrentPods) == 0 {
		return nil, nil
	}
	pods := map[string]model.Pod{}
	for _, pod := range o.Pods {
		if !pod.Deleted && pod.EndedAt == 0 && pod.Release != "" && pod.Release != o.Release {
			scope.Complete = false
		}
		if _, ok := scope.CurrentPods[pod.UID]; !ok || pod.Deleted || pod.EndedAt != 0 || pod.Release != o.Release {
			continue
		}
		pods[pod.UID] = pod
		if pod.GPUCount > 0 && gpuEvidenceHeld(pod) {
			scope.GPUAllocationConflict = true
		}
		if pod.JVMBackoffRestarts > 0 {
			scope.JVMRestarting = true
		}
	}
	rows, queryErr := c.runtimeRows(ctx, o, scope)
	if queryErr != nil {
		rows = nil
		scope.Complete = false
	}
	var streams []rg.Series
	allocated := map[string]bool{}
	for _, row := range rows {
		s := rg.FromLabels(func(k string) string { return row.Metric[k] })
		// The dedicated inventory marker comes from this live Kubernetes read.
		s.GPUInventory = ""
		pod, ok := pods[s.PodUID]
		if !ok || s.Namespace != o.Namespace || s.Container != o.Container || (s.WorkloadUID != "" && s.WorkloadUID != o.UID) || (s.Revision != "" && s.Revision != o.Release) {
			continue
		}
		// Current Pod status is authoritative for backoff. While the container
		// is waiting, no exporter reading identifies a live JVM lifetime.
		family := rg.ResourceForSignal(s.Signal)
		if family == "" || s.Signal == "jvm_restart_backoff" || s.Signal == "jvm_expected" {
			continue
		}
		if family == "jvm" && (pod.JVMBackoffRestarts > 0 || pod.ContainerStartedAt <= 0) {
			continue
		}
		if (gpuEvidenceHeld(pod) || pod.GPUCount <= 0) && family == "gpu" {
			continue
		}
		for _, p := range row.Values {
			s.Values = append(s.Values, analysis.Sample{Timestamp: int64(math.Round(p.Time * 1000)), Value: p.Value})
		}
		if s.Signal == "allocation" && s.Source == "kubernetes" && len(s.Values) > 0 {
			if s.Values[len(s.Values)-1].Timestamp < max(pod.ContainerStartedAt, scope.At-rg.Window.Milliseconds()) {
				// A lookbehind-only series supplies no allocation inside the finding window.
				continue
			}
			allocated[s.PodUID] = true
			if s.Profile != pod.GPUProfile || s.Values[len(s.Values)-1].Value != pod.GPUCount {
				scope.GPUAllocationConflict = true
			} else if pod.GPUProfile == "nvidia.com/gpu" {
				s.GPUInventory = rg.DedicatedGPUInventory
			}
		}
		streams = append(streams, s)
	}
	gpuSnapshots, jvmSnapshots := 0, 0
	for _, pod := range o.Pods {
		uid := pod.UID
		if _, present := pods[uid]; !present || pod.Deleted || pod.EndedAt != 0 || pod.Release != o.Release {
			continue
		}
		add := func(signal, profile string, value float64) {
			s := rg.Series{PodUID: uid, Namespace: o.Namespace, Container: o.Container, WorkloadUID: o.UID, Revision: o.Release, Signal: signal, Source: "kubernetes", Profile: profile, Values: []analysis.Sample{{Timestamp: obs.Inventory.Timestamp, Value: value}}}
			if signal == "allocation" && profile == "nvidia.com/gpu" {
				s.GPUInventory = rg.DedicatedGPUInventory
			}
			streams = append(streams, s)
		}
		if gpuSnapshots < runtimePodBudget && pod.GPUCount > 0 && !allocated[uid] && !gpuEvidenceHeld(pod) {
			gpuSnapshots++
			add("allocation", pod.GPUProfile, pod.GPUCount)
		}
		if jvmSnapshots < runtimePodBudget && pod.JVMExpected {
			jvmSnapshots++
			add("jvm_expected", "", 1)
			if pod.JVMBackoffRestarts > 0 {
				add("jvm_restart_backoff", "", float64(pod.JVMBackoffRestarts))
			}
		}
	}
	return rg.Analyze(scope, streams), queryErr
}

func gpuEvidenceHeld(pod model.Pod) bool {
	return pod.GPUProfile == "mixed" || pod.GPUProfile == "dra"
}

const runtimePodBudget = 32

func (c *Client) runtimeRows(ctx context.Context, o model.Object, scope rg.Scope) ([]series, error) {
	if len(scope.CurrentPods) > runtimePodBudget {
		return nil, fmt.Errorf("runtime exporter query exceeds the %d-Pod budget; native GPU and JVM snapshots are limited to %d Pods each", runtimePodBudget, runtimePodBudget)
	}
	ids := make([]string, 0, len(scope.CurrentPods))
	for uid := range scope.CurrentPods {
		ids = append(ids, regexp.QuoteMeta(uid))
	}
	slices.Sort(ids)
	q := fmt.Sprintf(`%s{namespace=%q,container=%q,podUID=~%q%s}[%ds]`, rg.Metric, o.Namespace, o.Container, strings.Join(ids, "|"), clusterMatcher(c.cfg), int64(rg.QueryWindow.Seconds()))
	rows, err := c.do(ctx, "/api/v1/query", url.Values{"query": {q}, "time": {strconv.FormatFloat(float64(scope.At)/1000, 'f', 3, 64)}, "limit": {"513"}})
	if err != nil {
		return nil, err
	}
	if len(rows) > 512 {
		return nil, errors.New("runtime exporter series budget exceeded")
	}
	return rows, nil
}
