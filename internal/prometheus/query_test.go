package prometheus

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kedify/kedr/internal/config"
	"github.com/kedify/kedr/internal/model"
	"github.com/kedify/recommender/analysis"
	"github.com/kedify/recommender/batch"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestCheckConnection(t *testing.T) {
	cfg := config.Default("simple")
	client, err := New(context.Background(), cfg, "https://prometheus.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	client.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/query" || r.URL.Query().Get("query") != "vector(1)" {
			t.Errorf("unexpected request: %s", r.URL.String())
		}
		body := `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]}]}}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	if err = client.CheckConnection(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestMetricQueries(t *testing.T) {
	cfg := config.Default("simple")
	label, value := "cluster", "prod"
	cfg.PrometheusLabel = &label
	cfg.PrometheusClusterLabel = &value
	object := model.Object{Namespace: "default", Container: "api", Pods: []model.Pod{{Name: "api-abc"}}}
	for _, name := range MetricsForStrategy(cfg) {
		q := BuildMetricQuery(name, object, cfg)
		if q == "" || !strings.Contains(q, `namespace="default"`) || !strings.Contains(q, `cluster="prod"`) {
			t.Fatalf("%s query=%s", name, q)
		}
	}
}

func TestConvertSeriesPrefersKubelet(t *testing.T) {
	input := []sampledSeries{{labels: map[string]string{"pod": "p", "uid": "pod", "job": "z", "id": "lifetime"}, samples: []analysis.Sample{{Timestamp: 1000, Value: 2}}}, {labels: map[string]string{"pod": "p", "uid": "pod", "job": "kubelet", "id": "lifetime"}, samples: []analysis.Sample{{Timestamp: 1000, Value: 3}}}}
	object := model.Object{UID: "workload", Container: "main", Pods: []model.Pod{{Name: "p", UID: "pod", Release: "A", CreatedAt: 1}}}
	got, excluded := convertUsage(input, object, analysis.SampleGauge)
	if excluded || len(got) != 1 || got[0].Samples[0].Value != 3 {
		t.Fatalf("got=%v", got)
	}
}

func TestMetricBatchesRunConcurrentlyWithinWorkerLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pods   int
		window time.Duration
		calls  int
	}{
		{"pod batches", 101, time.Hour, 1},
		{"time chunks", 1, 600 * time.Hour, 1},
		{"shared client limit", 1, 600 * time.Hour, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default("simple")
			cfg.MaxWorkers = 2
			client, err := New(context.Background(), cfg, "https://prometheus.example", nil)
			if err != nil {
				t.Fatal(err)
			}

			var active, maximum atomic.Int32
			started := make(chan struct{}, 16)
			release := make(chan struct{})
			client.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				current := active.Add(1)
				for previous := maximum.Load(); current > previous && !maximum.CompareAndSwap(previous, current); previous = maximum.Load() {
				}
				started <- struct{}{}
				<-release
				active.Add(-1)
				body := `{"status":"success","data":{"resultType":"vector","result":[]}}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}

			pods := make([]model.Pod, tc.pods)
			for i := range pods {
				pods[i].Name = "pod-" + strconv.Itoa(i)
			}
			done := make(chan error, tc.calls)
			for range tc.calls {
				go func() {
					now := time.Now()
					_, loadErr := client.loadMetric(context.Background(), "MemoryUsage", model.Object{Namespace: "default", Container: "app", Pods: pods}, now.Add(-tc.window), now)
					done <- loadErr
				}()
			}

			for range cfg.MaxWorkers {
				select {
				case <-started:
				case <-time.After(time.Second):
					close(release)
					t.Fatal("metric batches did not run concurrently")
				}
			}
			close(release)
			for range tc.calls {
				if err = <-done; err != nil {
					t.Fatal(err)
				}
			}
			if got := maximum.Load(); int64(got) != int64(cfg.MaxWorkers) {
				t.Fatalf("maximum concurrent requests=%d, want %d", got, cfg.MaxWorkers)
			}
		})
	}
}

func TestBatchHistoryWithWarningHolds(t *testing.T) {
	cfg := config.Default("simple")
	c, err := New(context.Background(), cfg, "https://prometheus.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("query")
		if !strings.Contains(q, `workloadUID="owner"`) || !strings.HasPrefix(q, "kedify_insights_batch_attempt{") {
			t.Errorf("unexpected query %s", q)
		}
		body := `{"status":"success","warnings":["partial response"],"data":{"resultType":"matrix","result":[]}}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	input := "small"
	result, warnings := c.GatherWindow(context.Background(), model.Object{Namespace: "ns", Name: "pages", Kind: "CronJob", UID: "owner", Container: "worker", BatchInput: &input}, time.Unix(1, 0), time.Unix(100, 0))
	if len(warnings) != 1 || warnings[0] != "BatchHistoryUnavailable" || result.Batch == nil || result.Batch.ProposedRequest != 0 || result.Batch.Input != input {
		t.Fatalf("partial history: %+v / %v", result.Batch, warnings)
	}
}

func TestQueueReviewNeedsAnUnpausedOwnerAndKnownAgent(t *testing.T) {
	client, err := New(t.Context(), config.Default("simple"), "https://prometheus.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	input := "small"
	object := model.Object{Namespace: "ns", Kind: "ScaledJob", Name: "pages", UID: "owner", Container: "worker", Generation: 3, BatchInput: &input, Allocations: model.EmptyAllocations()}
	for _, tc := range []struct {
		paused                string
		knownAgent, wantQueue bool
	}{
		{"false", true, true},
		{"False", true, true},
		{"0", true, true},
		{"true", true, false},
		{"invalid", true, false},
		{"false", false, false},
	} {
		object.Annotations = map[string]string{"autoscaling.keda.sh/paused": tc.paused}
		client.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			labels := `"namespace":"ns","workloadKind":"ScaledJob","workloadName":"pages","workloadUID":"owner","container":"worker","release":"rev","input":"small"`
			if tc.knownAgent {
				labels += `,"kedify_agent_id":"agent"`
			}
			body := fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[
				{"metric":{%[1]s,"observation":"owner_generation"},"values":[[99,"3"]]},
				{"metric":{%[1]s,"observation":"queue_wait_goal_ms"},"values":[[99,"9500"]]}
			]}}`, labels)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		got, warnings := client.GatherWindow(t.Context(), object, time.Unix(1, 0), time.Unix(100, 0))
		if len(warnings) != 0 || got.Batch == nil || got.Batch.OwnerGeneration != 3 || (got.Batch.Queue != nil) != tc.wantQueue {
			t.Fatalf("case %+v: warnings=%v batch=%+v", tc, warnings, got.Batch)
		}
	}
}

func TestBatchWindowFailsClosedOnLaterChunk(t *testing.T) {
	cfg := config.Default("simple")
	c, err := New(t.Context(), cfg, "https://prometheus.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	c.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if !strings.Contains(r.URL.Query().Get("query"), "[21600000ms]") {
			t.Errorf("unbounded batch query: %s", r.URL.Query().Get("query"))
		}
		body := `{"status":"success","data":{"resultType":"matrix","result":[]}}`
		if calls == 2 {
			body = `{"status":"success","warnings":["incomplete"],"data":{"resultType":"matrix","result":[]}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	input := "small"
	start := time.Unix(100, 0)
	result, warnings := c.GatherWindow(t.Context(), model.Object{Kind: "CronJob", Name: "pages", UID: "owner", Container: "worker", BatchInput: &input}, start, start.Add(12*time.Hour))
	if calls != 2 || len(warnings) != 1 || warnings[0] != "BatchHistoryUnavailable" || result.Batch == nil || result.Batch.ProposedRequest != 0 {
		t.Fatalf("calls=%d warnings=%v result=%+v", calls, warnings, result.Batch)
	}
}

// A Job can outlive a query chunk while the owner switches to another input.
func TestBatchWindowUsesLatestStateAndRetainsEarlierPeak(t *testing.T) {
	client, err := New(t.Context(), config.Default("simple"), "https://prometheus.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(100, 0)
	calls := 0
	client.http = &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		calls++
		at := start.Add(time.Duration(calls) * 6 * time.Hour).Unix()
		row := func(input, job, pod, field string, value int) string {
			return fmt.Sprintf(`{"metric":{"namespace":"ns","workloadKind":"CronJob","workloadName":"pages","workloadUID":"owner","container":"worker","release":"rev","input":%q,"jobUID":%q,"jobName":%q,"podUID":%q,"observation":%q},"values":[[%d,"%d"]]}`, input, job, job, pod, field, at, value)
		}
		input, outcome, peak := "old", 0, 150
		if calls == 2 {
			input, outcome, peak = "current", 2, 20
		}
		rows := []string{
			row(input, "", "", "current_request_bytes", 80),
			row("old", "job", "", "outcome", outcome),
			row("old", "job", "pod", "restarts", 0),
			row("old", "job", "pod", "observed_memory_bytes", peak),
		}
		body := `{"status":"success","data":{"resultType":"matrix","result":[` + strings.Join(rows, ",") + `]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	input := "current"
	object := model.Object{Namespace: "ns", Kind: "CronJob", Name: "pages", UID: "owner", Container: "worker", BatchInput: &input, Allocations: model.EmptyAllocations()}
	object.Allocations.Requests[model.Memory] = model.Number(80)
	got, warnings := client.GatherWindow(t.Context(), object, start, start.Add(12*time.Hour))
	review := got.Batch
	if calls != 2 || len(warnings) != 0 || review == nil || review.Input != input || review.OtherInputs != 1 || len(review.Runs) != 1 {
		t.Fatalf("calls=%d warnings=%v review=%+v", calls, warnings, review)
	}
	run := review.Runs[0]
	if run.Outcome != "failed" || len(run.Pods) != 1 || run.Pods[0].ObservedMemory != 150 {
		t.Fatalf("expected latest Job state and earlier peak: %+v", run)
	}
}

func TestBatchLiveLimitAndInput(t *testing.T) {
	input := "small"
	o := model.Object{Generation: 1, BatchInput: &input, Allocations: model.EmptyAllocations()}
	o.Allocations.Requests[model.Memory] = model.Number(80)
	r := batch.Review{Queue: &batch.QueueReview{ProposedSeconds: 5}, Cohort: batch.Cohort{Input: input}, OwnerGeneration: 1, CurrentRequest: 80, ProposedRequest: 100}
	for _, tc := range []struct {
		limit model.MaybeValue
		want  int64
	}{{model.Unset(), 0}, {model.Unknown(), 0}, {model.Number(99), 0}, {model.Number(100), 0}, {model.Number(101), 100}} {
		o.Allocations.Limits[model.Memory] = tc.limit
		if got := liveBatchReview(o, r); got.ProposedRequest != tc.want || got.Queue == nil {
			t.Fatalf("limit %+v: %+v", tc.limit, got)
		}
	}
	input = "large"
	if got := liveBatchReview(o, r); got.ProposedRequest != 0 || got.Queue != nil || !strings.Contains(got.Reason, "template") {
		t.Fatalf("stale live input: %+v", got)
	}
}
