package kubernetes

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/kedify/kedr/internal/config"
	"github.com/kedify/kedr/internal/model"
)

func TestStandalonePodDiscovery(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "shell", Namespace: "default", UID: "shell-uid", Labels: map[string]string{"app": "shell"}, CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour))}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}, {Name: "sidecar"}}}}
	objects := make([]runtime.Object, 1, 10)
	objects[0] = pod
	for _, kind := range []string{"ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CustomController"} {
		managed := pod.DeepCopy()
		managed.Name = "managed-" + kind
		managed.OwnerReferences = controller(kind, "owner", "owner-uid")
		objects = append(objects, managed)
	}
	nonController := pod.DeepCopy()
	nonController.Name = "non-controller-owner"
	nonController.OwnerReferences = []metav1.OwnerReference{{Kind: "CustomResource", Name: "owner", UID: "owner-uid"}}
	mirror := pod.DeepCopy()
	mirror.Name = "mirror"
	mirror.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "hash"}
	unselected := pod.DeepCopy()
	unselected.Name, unselected.Labels = "unselected", nil
	otherNamespace := pod.DeepCopy()
	otherNamespace.Namespace = "other"
	objects = append(objects, nonController, mirror, unselected, otherNamespace)
	for _, resource := range []string{"*", "Pod", "Standalone Pod", "Deployment"} {
		t.Run(resource, func(t *testing.T) {
			cfg := config.Default("simple")
			cfg.NamespaceValues, cfg.ResourceValues = []string{"default"}, []string{resource}
			selector := "app=shell"
			cfg.Selector = &selector
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
			clients := Clients{Typed: fake.NewSimpleClientset(objects...), Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{scaledJobGVR: "ScaledJobList", rolloutGVR: "RolloutList"})}
			got, err := NewLoader(cfg).List(context.Background(), clients)
			if err != nil {
				t.Fatal(err)
			}
			want := 2
			if resource == "Deployment" {
				want = 0
			}
			if len(got) != want {
				t.Fatalf("got %d containers, want %d: %+v", len(got), want, got)
			}
			for _, object := range got {
				if object.Kind != model.StandalonePodKind || object.Name != pod.Name || object.Namespace != pod.Namespace || object.UID != string(pod.UID) || object.ReleaseStartedAt != pod.CreationTimestamp.UnixMilli() {
					t.Fatalf("standalone identity or filtering failed: %+v", object)
				}
			}
		})
	}
}

func TestDeploymentDiscovery(t *testing.T) {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "default"}, Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}, {Name: "sidecar"}}}}}}
	typed := fake.NewSimpleClientset(deployment)
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	cfg := config.Default("simple")
	cfg.NamespaceValues = []string{"default"}
	cfg.Namespaces = []string{"default"}
	cfg.ResourceValues = []string{"Deployment"}
	cfg.Resources = []string{"Deployment"}
	loader := NewLoader(cfg)
	name := "test"
	objects, err := loader.List(context.Background(), Clients{Name: &name, Typed: typed, Dynamic: dynamic})
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || objects[0].Kind != "Deployment" || objects[0].Selector != "app=api" {
		t.Fatalf("objects=%+v", objects)
	}
	data, err := json.Marshal(objects[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(data) == "" || objects[0].Pods == nil || objects[0].Labels == nil || objects[0].Annotations == nil {
		t.Fatalf("stable empty collections were not initialized: %s", data)
	}
}

func TestMetricsDiscoveryUsesOneInventoryPerKind(t *testing.T) {
	service := func(name string, selector map[string]string) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "monitoring", Labels: selector}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 9090}}}}
	}
	prometheus := service("prom", map[string]string{"app.kubernetes.io/name": "prometheus", "app.kubernetes.io/component": "server"})
	vm := service("vm", map[string]string{"app": "vmselect"})
	mimir := service("mimir", map[string]string{"app.kubernetes.io/name": "mimir", "app.kubernetes.io/component": "query-frontend"})
	ingress := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "monitoring", Labels: map[string]string{"app": "vmselect"}}, Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "metrics.example"}}}}
	for _, tc := range []struct {
		name    string
		objects []runtime.Object
		inside  bool
		want    []string
	}{
		{"late selector", []runtime.Object{prometheus}, false, []string{"https://cluster/api/v1/namespaces/monitoring/services/prom:9090/proxy"}},
		{"all services", []runtime.Object{vm, prometheus, mimir}, false, []string{"https://cluster/api/v1/namespaces/monitoring/services/mimir:9090/proxy/prometheus", "https://cluster/api/v1/namespaces/monitoring/services/prom:9090/proxy", "https://cluster/api/v1/namespaces/monitoring/services/vm:9090/proxy/select/0/prometheus"}},
		{"services and ingresses", []runtime.Object{prometheus, ingress}, false, []string{"https://cluster/api/v1/namespaces/monitoring/services/prom:9090/proxy", "http://metrics.example/select/0/prometheus"}},
		{"service and matching ingress", []runtime.Object{vm, ingress}, false, []string{"http://metrics.example/select/0/prometheus", "https://cluster/api/v1/namespaces/monitoring/services/vm:9090/proxy/select/0/prometheus"}},
		{"mimir path", []runtime.Object{mimir}, false, []string{"https://cluster/api/v1/namespaces/monitoring/services/mimir:9090/proxy/prometheus"}},
		{"in cluster", []runtime.Object{prometheus, ingress}, true, []string{"http://prom.monitoring.svc.cluster.local:9090"}},
		{"missing", nil, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typed := fake.NewSimpleClientset(tc.objects...)
			name := "test"
			clients := Clients{Typed: typed, REST: &rest.Config{Host: "https://cluster"}}
			if !tc.inside {
				clients.Name = &name
			}
			endpoints, err := DiscoverMetricsEndpoints(context.Background(), clients)
			got := make([]string, 0, len(endpoints))
			for _, endpoint := range endpoints {
				got = append(got, endpoint.URL)
				if endpoint.Backend == "" || endpoint.Namespace != "monitoring" || endpoint.Name == "" || endpoint.Kind == "" {
					t.Fatalf("missing endpoint identity: %+v", endpoint)
				}
			}
			if !slices.Equal(got, tc.want) || (err != nil) != (len(tc.want) == 0) {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
			counts := map[string]int{}
			for _, action := range typed.Actions() {
				if action.GetVerb() != "list" {
					t.Fatalf("unexpected API action: %+v", action)
				}
				counts[action.GetResource().Resource]++
			}
			if counts["services"] != 1 || counts["ingresses"] > 1 || tc.inside && counts["ingresses"] != 0 {
				t.Fatalf("redundant discovery calls: %v", counts)
			}
		})
	}
}

func TestBatchChildVisibilityFollowsSelectedParent(t *testing.T) {
	cfg := config.Default("simple")
	cfg.NamespaceValues = []string{"default"}
	cfg.ResourceValues = []string{"Job", "ScaledJob"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	controller := true
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "default", UID: "job", OwnerReferences: []metav1.OwnerReference{{APIVersion: "keda.sh/v1alpha1", Kind: "ScaledJob", Name: "hidden", UID: "parent", Controller: &controller}}}, Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{batchInputLabel: "small"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}}}}}
	clients := Clients{Typed: fake.NewSimpleClientset(job), Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{scaledJobGVR: "ScaledJobList"})}
	got, err := NewLoader(cfg).List(t.Context(), clients)
	if err != nil || len(got) != 1 || got[0].UID != "job" || got[0].BatchInput == nil {
		t.Fatalf("unrepresented parent hid Job: %+v (%v)", got, err)
	}
	spec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&job.Spec)
	if err != nil {
		t.Fatal(err)
	}
	parent := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledJob",
		"metadata": map[string]any{"name": "hidden", "namespace": "default", "uid": "parent"},
		"spec":     map[string]any{"jobTargetRef": spec},
	}}
	parent.SetLabels(map[string]string{"team": "batch"})
	parent.SetAnnotations(map[string]string{"description": "fixture"})
	parent.SetCreationTimestamp(metav1.Unix(1000, 0))
	if _, err := clients.Dynamic.Resource(scaledJobGVR).Namespace("default").Create(t.Context(), parent, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err = NewLoader(cfg).List(t.Context(), clients)
	if err != nil || len(got) != 1 || got[0].Kind != "ScaledJob" || got[0].UID != "parent" || got[0].Labels["team"] != "batch" || got[0].Annotations["description"] != "fixture" {
		t.Fatalf("selected parent did not replace its child: %+v (%v)", got, err)
	}
}
