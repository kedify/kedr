package prometheus

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
		if len(findings) != 1 || findings[0].State != "held" || findings[0].Proposed != 0 || !slices.Contains(findings[0].Missing, "fresh, complete revision inventory") {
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
