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
	q := fmt.Sprintf(`%s{namespace=%q,container=%q,podUID=~%q%s}[%ds]`, rg.Metric, o.Namespace, o.Container, strings.Join(ids, "|"), clusterMatcher(c.cfg), int64(rg.Window.Seconds()))
	rows, err := c.do(ctx, "/api/v1/query", url.Values{"query": {q}, "time": {strconv.FormatFloat(float64(scope.At)/1000, 'f', 3, 64)}, "limit": {"513"}})
	if err != nil {
		return nil, err
	}
	if len(rows) > 512 {
		return nil, errors.New("runtime exporter series budget exceeded")
	}
	var streams []rg.Series
	for _, row := range rows {
		s := rg.FromLabels(func(k string) string { return row.Metric[k] })
		if _, ok := scope.CurrentPods[s.PodUID]; !ok {
			continue
		}
		if s.Signal == "allocation" && (s.Profile != o.GPUProfile || o.GPUCount <= 0) {
			scope.Complete = false
		}
		for _, p := range row.Values {
			s.Values = append(s.Values, analysis.Sample{Timestamp: int64(math.Round(p.Time * 1000)), Value: p.Value})
		}
		if s.Signal == "allocation" && len(s.Values) > 0 && s.Values[len(s.Values)-1].Value != o.GPUCount {
			scope.Complete = false
		}
		streams = append(streams, s)
	}
	for _, pod := range o.Pods {
		if _, ok := scope.CurrentPods[pod.UID]; ok && pod.JVMExpected && !slices.ContainsFunc(streams, func(s rg.Series) bool { return s.PodUID == pod.UID && s.Signal == "jvm_expected" }) {
			streams = append(streams, rg.Series{PodUID: pod.UID, Namespace: o.Namespace, Container: o.Container, Signal: "jvm_expected", Source: "kubernetes", Values: []analysis.Sample{{Timestamp: o.ObservedAt, Value: 1}}})
		}
	}
	for uid := range scope.CurrentPods {
		if o.GPUCount > 0 {
			recorded := false
			for _, s := range streams {
				if s.PodUID == uid && s.Signal == "allocation" {
					recorded = true
					break
				}
			}
			if !recorded {
				streams = append(streams, rg.Series{PodUID: uid, Namespace: o.Namespace, Container: o.Container, Signal: "allocation", Source: "kubernetes", Profile: o.GPUProfile, Values: []analysis.Sample{{Timestamp: o.ObservedAt, Value: o.GPUCount}}})
			}
		}
	}
	return rg.Analyze(scope, streams), nil
}
