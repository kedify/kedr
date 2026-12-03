package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kedify/kedr/internal/config"
	"github.com/kedify/kedr/internal/model"
)

// Exercise the same live Kubernetes -> history -> runtime -> report path as
// the CLI. A marked JVM suffices to expose the shared revision-inventory gate.
func TestRuntimeInventoryIndependentOfReleaseHistory(t *testing.T) {
	for _, depth := range []int{1, 2} {
		for _, finished := range []bool{false, true} {
			t.Run(fmt.Sprintf("history-%d/previous-finished-%t", depth, finished), func(t *testing.T) {
				url := rolloutAPIs(t, finished)
				dir := t.TempDir()
				kc := filepath.Join(dir, "kubeconfig")
				report := filepath.Join(dir, "report.json")
				raw := fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","clusters":[{"name":"fixture","cluster":{"server":%q}}],"contexts":[{"name":"fixture","context":{"cluster":"fixture","user":"fixture"}}],"current-context":"fixture","users":[{"name":"fixture","user":{}}]}`, url)
				if err := os.WriteFile(kc, []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
				cfg := config.Default("simple")
				prom := url + "/prom"
				cfg.Kubeconfig, cfg.PrometheusURL, cfg.FileOutput = &kc, &prom, &report
				cfg.Format, cfg.NoSave, cfg.Quiet, cfg.RuntimeGuidance, cfg.ReleaseHistory = "json", true, true, true, depth
				cfg.NamespaceValues, cfg.ResourceValues = []string{rolloutNamespace}, []string{"Deployment"}
				if err := cfg.Validate(); err != nil {
					t.Fatal(err)
				}
				if err := Run(t.Context(), cfg); err != nil {
					t.Fatal(err)
				}
				root, err := os.OpenRoot(dir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := root.Close(); err != nil {
						t.Error(err)
					}
				})
				rawReport, err := root.ReadFile("report.json")
				if err != nil {
					t.Fatal(err)
				}
				var got struct{ Scans []model.Scan }
				if err := json.Unmarshal(rawReport, &got); err != nil {
					t.Fatal(err)
				}
				if len(got.Scans) != 1 {
					t.Fatalf("expected one scan, got %d", len(got.Scans))
				}
				obj := got.Scans[0].Object
				if len(obj.Releases) != depth || len(obj.Pods) != depth || len(obj.RuntimeGuidance) != 1 {
					t.Fatalf("display releases/pods/findings: %d/%d/%d", len(obj.Releases), len(obj.Pods), len(obj.RuntimeGuidance))
				}
				if mixed := slices.Contains(obj.RuntimeGuidance[0].Missing, "fresh, complete revision inventory"); mixed == finished {
					t.Fatalf("unexpected revision coverage: %+v", obj.RuntimeGuidance[0])
				}
			})
		}
	}
}

const rolloutNamespace = "insights-step6-rollout"

func rolloutAPIs(t *testing.T, finished bool) string {
	t.Helper()

	ts := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	labels := map[string]string{"app": "worker"}
	template := map[string]any{"metadata": map[string]any{"labels": labels}, "spec": map[string]any{"containers": []any{map[string]any{"name": "app", "image": "fixture:1"}}}}
	resource := func(kind, name, uid string, rev int, owner map[string]any) map[string]any {
		m := map[string]any{"name": name, "namespace": rolloutNamespace, "uid": uid, "creationTimestamp": ts, "labels": labels, "annotations": map[string]string{"deployment.kubernetes.io/revision": strconv.Itoa(rev), "insights.kedify.io/jvm-container": "app"}}
		if owner != nil {
			meta := owner["metadata"].(map[string]any)
			m["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": owner["kind"], "name": meta["name"], "uid": meta["uid"], "controller": true}}
		}
		return map[string]any{"kind": kind, "metadata": m}
	}
	dep := resource("Deployment", "worker", "work", 2, nil)
	dep["spec"] = map[string]any{"selector": map[string]any{"matchLabels": labels}, "template": template}
	rs, pods := []any{}, []any{}
	for rev := 1; rev <= 2; rev++ {
		id := "r" + strconv.Itoa(rev)
		set := resource("ReplicaSet", "worker-"+id, "rs-"+id, rev, dep)
		set["spec"] = map[string]any{"template": map[string]any{"metadata": map[string]any{"labels": map[string]string{"app": "worker", "pod-template-hash": id}}, "spec": template["spec"]}}
		p := resource("Pod", "worker-"+id+"-pod", "pod-"+id, rev, set)
		p["spec"] = template["spec"]
		phase := "Running"
		state := map[string]any{"running": map[string]any{"startedAt": ts}}
		if finished && rev == 1 {
			phase = "Succeeded"
			state = map[string]any{"terminated": map[string]any{"finishedAt": ts, "exitCode": 0, "reason": "Completed"}}
		}
		p["status"] = map[string]any{"phase": phase, "containerStatuses": []any{map[string]any{"name": "app", "state": state}}}
		rs = append(rs, set)
		pods = append(pods, p)
	}
	items := map[string][]any{"deployments": {dep}, "replicasets": rs, "pods": pods, "horizontalpodautoscalers": {}, "jobs": {}}
	kinds := map[string]string{"deployments": "Deployment", "replicasets": "ReplicaSet", "pods": "Pod", "horizontalpodautoscalers": "HorizontalPodAutoscaler", "jobs": "Job"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var out any
		if strings.HasPrefix(r.URL.Path, "/prom/") {
			kind, values := "matrix", []any{}
			if strings.Contains(r.URL.Query().Get("query"), "vector(1)") {
				kind = "vector"
				values = append(values, map[string]any{"metric": map[string]string{}, "value": []any{time.Now().Unix(), "1"}})
			}
			out = map[string]any{"status": "success", "data": map[string]any{"resultType": kind, "result": values}}
		} else {
			path := strings.Split(r.URL.Path, "/")
			kind := path[len(path)-1]
			if _, ok := kinds[kind]; !ok {
				http.NotFound(w, r)
				return
			}
			version := "v1"
			if path[1] == "apis" {
				version = path[2] + "/" + path[3]
			}
			out = map[string]any{"apiVersion": version, "kind": kinds[kind] + "List", "items": items[kind]}
		}
		if err := json.NewEncoder(w).Encode(out); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}
