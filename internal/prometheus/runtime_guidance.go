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
	scope := rg.CurrentScope(obs.Target, obs.Identity, obs.Inventory, obs.Memory.CurrentLimit, metrics.EvaluationTime)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var ids []string
	for uid := range scope.CurrentPods {
		ids = append(ids, regexp.QuoteMeta(uid))
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 32 {
		return nil, errors.New("runtime Pod budget exceeded")
	}
	slices.Sort(ids)
	q := fmt.Sprintf(`%s{namespace=%q,container=%q,podUID=~%q%s}[%ds]`, rg.Metric, o.Namespace, o.Container, strings.Join(ids, "|"), clusterMatcher(c.cfg), int64(rg.QueryWindow.Seconds()))
	pods := map[string]model.Pod{}
	for _, pod := range o.Pods {
		if !pod.Deleted && pod.EndedAt == 0 && pod.Release != "" && pod.Release != o.Release {
			scope.Complete = false
		}
		if _, ok := scope.CurrentPods[pod.UID]; ok {
			pods[pod.UID] = pod
			// A backed-off JVM remains identifiable, but has no running
			// container lifetime eligible for the revision's runtime window.
			if pod.JVMBackoffRestarts > 0 {
				scope.Complete = false
			}
		}
	}
	rows, queryErr := c.do(ctx, "/api/v1/query", url.Values{"query": {q}, "time": {strconv.FormatFloat(float64(scope.At)/1000, 'f', 3, 64)}, "limit": {"513"}})
	if len(rows) > 512 {
		queryErr = errors.New("runtime exporter series budget exceeded")
	}
	if queryErr != nil {
		rows = nil
		scope.Complete = false
	}
	var streams []rg.Series
	allocated := map[string]bool{}
	marked := map[string]bool{}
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
		if s.Signal == "jvm_restart_backoff" || (pod.ContainerStartedAt <= 0 && (s.Source == "jvm-exporter" || s.Source == "cgroup")) || (pod.JVMBackoffRestarts > 0 && isJVMRuntimeInput(s)) {
			continue
		}
		if (gpuEvidenceHeld(pod) || pod.GPUCount <= 0) && !isJVMRuntimeInput(s) {
			continue
		}
		for _, p := range row.Values {
			s.Values = append(s.Values, analysis.Sample{Timestamp: int64(math.Round(p.Time * 1000)), Value: p.Value})
		}
		if s.Signal == "allocation" && s.Source == "kubernetes" && len(s.Values) > 0 {
			if s.Values[len(s.Values)-1].Timestamp < scope.At-rg.Window.Milliseconds() {
				// A lookbehind-only series supplies no allocation inside the finding window.
				continue
			}
			allocated[s.PodUID] = true
			if s.Profile != pod.GPUProfile || pod.GPUCount <= 0 || s.Values[len(s.Values)-1].Value != pod.GPUCount {
				scope.Complete = false
			} else if pod.GPUProfile == "nvidia.com/gpu" {
				s.GPUInventory = rg.DedicatedGPUInventory
			}
		}
		if s.Signal == "jvm_expected" && s.Source == "kubernetes" {
			if !pod.JVMExpected {
				continue
			}
			marked[s.PodUID] = true
		}
		streams = append(streams, s)
	}
	for uid, pod := range pods {
		add := func(signal, profile string, value float64) {
			s := rg.Series{PodUID: uid, Namespace: o.Namespace, Container: o.Container, WorkloadUID: o.UID, Revision: o.Release, Signal: signal, Source: "kubernetes", Profile: profile, Values: []analysis.Sample{{Timestamp: o.ObservedAt, Value: value}}}
			if signal == "allocation" && profile == "nvidia.com/gpu" {
				s.GPUInventory = rg.DedicatedGPUInventory
			}
			streams = append(streams, s)
		}
		if pod.GPUCount > 0 && !allocated[uid] && !gpuEvidenceHeld(pod) {
			add("allocation", pod.GPUProfile, pod.GPUCount)
		}
		if pod.JVMExpected && !marked[uid] {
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

func isJVMRuntimeInput(s rg.Series) bool {
	return s.Source == "jvm-exporter" || s.Source == "cgroup" || (s.Source == "kubernetes" && s.Signal == "jvm_expected")
}
