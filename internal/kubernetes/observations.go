package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kedify/kedr/internal/model"
	"github.com/kedify/recommender/analysis"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func templateHash(template corev1.PodTemplateSpec) string {
	template = *template.DeepCopy()
	for _, key := range []string{"controller-uid", "job-name", "batch.kubernetes.io/controller-uid", "batch.kubernetes.io/job-name"} {
		delete(template.Labels, key)
	}
	data, _ := json.Marshal(template)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// Observe captures the live inventory and release metadata. The Prometheus
// adapter subsequently adds deleted pods using historical KSM ownership.
func (l *Loader) Observe(ctx context.Context, clients Clients, object model.Object) (model.Object, error) {
	object.Pods = []model.Pod{}
	object.InventoryAvailable = false
	object.InventoryObservedAt = 0
	if object.UID == "" {
		return object, nil
	}
	var standalone *corev1.Pod
	if object.Kind == model.StandalonePodKind {
		pod, err := clients.Typed.CoreV1().Pods(object.Namespace).Get(ctx, object.Name, metav1.GetOptions{})
		if err != nil {
			return object, fmt.Errorf("read standalone pod: %w", err)
		}
		if string(pod.UID) != object.UID || !isStandalonePod(pod) {
			object.IdentityAmbiguous = true
			return object, errors.New("standalone pod identity or ownership changed since discovery")
		}
		// Refresh allocations and identity together from this exact pod. Never
		// use a label selector to adopt similarly labelled or recreated pods.
		for _, fresh := range l.fromStandalonePod(object.Cluster, pod) {
			if fresh.Container == object.Container {
				object, standalone = fresh, pod
				break
			}
		}
		if standalone == nil {
			object.IdentityAmbiguous = true
			return object, fmt.Errorf("standalone pod container %q no longer exists", object.Container)
		}
	}
	if object.Generation > object.ObservedGeneration {
		object.IdentityAmbiguous = true
	}
	// Intermediate owner UID -> release. Direct owners use the workload UID.
	owners := map[string]string{}
	ownerKind := object.Kind
	switch object.Kind {
	case "Deployment", "Rollout":
		sets, err := clients.Typed.AppsV1().ReplicaSets(object.Namespace).List(ctx, metav1.ListOptions{LabelSelector: object.Selector})
		if err != nil {
			return object, fmt.Errorf("resolve ReplicaSet identities: %w", err)
		}
		ownerKind = "ReplicaSet"
		label := "pod-template-hash"
		if object.Kind == "Rollout" {
			label = "rollouts-pod-template-hash"
		}
		const revisionAnnotation = "deployment.kubernetes.io/revision"
		currentRevision, _ := strconv.ParseInt(object.Annotations[revisionAnnotation], 10, 64)
		var reusedSet string
		var interveningStart int64
		for _, set := range sets.Items {
			owner := metav1.GetControllerOf(&set)
			if owner == nil || owner.Name != object.Name || owner.Kind != object.Kind || string(owner.UID) != object.UID || set.UID == "" {
				continue
			}
			hash := set.Spec.Template.Labels[label]
			if hash == "" {
				continue
			}
			release := label + ":" + hash
			owners[string(set.UID)] = release
			revision, _ := strconv.ParseInt(set.Annotations[revisionAnnotation], 10, 64)
			info := model.Release{ID: release, Name: set.Name, OwnerUID: string(set.UID), Revision: revision}
			if !set.CreationTimestamp.IsZero() {
				info.CreatedAt = set.CreationTimestamp.UnixMilli()
			}
			for _, container := range set.Spec.Template.Spec.Containers {
				if container.Name == object.Container {
					info.Image = container.Image
				}
			}
			object.Releases = append(object.Releases, info)
			reused := set.Annotations["deployment.kubernetes.io/revision-history"] != ""
			if currentRevision > 1 && revision == currentRevision-1 && !reused {
				interveningStart = info.CreatedAt
			}
			if object.Kind == "Deployment" && revision > 0 && revision == currentRevision {
				if object.Release != "" && object.Release != release {
					object.IdentityAmbiguous = true
				}
				object.Release = release
				if object.Generation > 0 && object.Generation == object.ObservedGeneration {
					if !reused {
						// A new ReplicaSet may lose a Pod before the rollout completes.
						object.ReleaseStartedAt = info.CreatedAt
						object.RolloutBoundaryVerified = info.CreatedAt > 0
					} else {
						// A rollback reuses this UID and hash from an earlier activation.
						reusedSet = set.Name
					}
				}
			}
		}
		if reusedSet != "" {
			// Only creation of the immediately preceding, never-reused revision
			// proves when control passed away from this set. A pruned or reused
			// predecessor cannot date an activation from its birth timestamp.
			completed := object.DeploymentCompletedAt
			if interveningStart > 0 && completed > interveningStart && object.DeploymentCompletionMessage == fmt.Sprintf("ReplicaSet %q has successfully progressed.", reusedSet) {
				object.ReleaseStartedAt, object.ReleaseStartInferred, object.RolloutBoundaryVerified = completed, true, true
				object.RollbackIntervalStart = interveningStart
			} else {
				object.IdentityAmbiguous = true
				object.Warnings = append(object.Warnings, "RollbackActivationUnverified")
			}
		}
	case "CronJob":
		jobs, err := clients.Typed.BatchV1().Jobs(object.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return object, fmt.Errorf("resolve Job identities: %w", err)
		}
		ownerKind = "Job"
		for _, job := range jobs.Items {
			owner := metav1.GetControllerOf(&job)
			if owner != nil && owner.Kind == "CronJob" && string(owner.UID) == object.UID && job.UID != "" {
				owners[string(job.UID)] = "template:" + templateHash(job.Spec.Template)
			}
		}
	default:
		owners[object.UID] = object.Release
	}
	var items []corev1.Pod
	if standalone != nil {
		items = []corev1.Pod{*standalone}
	} else {
		listed, err := clients.Typed.CoreV1().Pods(object.Namespace).List(ctx, metav1.ListOptions{LabelSelector: object.Selector})
		if err != nil {
			return object, fmt.Errorf("read pod identities: %w", err)
		}
		items = listed.Items
	}
	object.InventoryAvailable = true
	object.InventoryObservedAt = time.Now().UnixMilli()
	currentReleases := map[string]bool{}
	for _, pod := range items {
		release := object.Release
		if standalone == nil {
			owner := metav1.GetControllerOf(&pod)
			if owner == nil || owner.Kind != ownerKind {
				continue
			}
			var owned bool
			release, owned = owners[string(owner.UID)]
			if !owned {
				continue
			}
		}
		if object.Kind == "StatefulSet" || object.Kind == "DaemonSet" {
			if hash := pod.Labels["controller-revision-hash"]; hash != "" {
				release = "controller-revision-hash:" + hash
			} else {
				release = ""
			}
		}
		var container *corev1.Container
		for i := range pod.Spec.Containers {
			if pod.Spec.Containers[i].Name == object.Container {
				container = &pod.Spec.Containers[i]
				break
			}
		}
		if container == nil || pod.UID == "" || release == "" || pod.CreationTimestamp.IsZero() {
			object.ExcludedPods++
			continue
		}
		deleted := pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
		failure := model.PodFailureObservation{PodName: pod.Name, PodUID: string(pod.UID), Release: release,
			Evicted: pod.Status.Phase == corev1.PodFailed && pod.Status.Reason == "Evicted"}
		gpuCount, gpuProfile := gpuAllocation(container.Resources.Limits)
		if gpuCount > 0 {
			if hold := podGPUHold(&pod); hold != "" {
				gpuProfile = hold
			}
		}
		p := model.Pod{GPUCount: gpuCount, GPUProfile: gpuProfile, JVMExpected: pod.Annotations["insights.kedify.io/jvm-container"] == object.Container, Name: pod.Name, UID: string(pod.UID), Release: release, CreatedAt: pod.CreationTimestamp.UnixMilli(), Deleted: deleted, Image: container.Image, Allocations: allocations(*container)}
		resizing := pod.Status.Resize != "" || slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool { //nolint:staticcheck // older kubelets expose resize state only here
			return c.Status == corev1.ConditionTrue && (c.Type == corev1.PodResizePending || c.Type == corev1.PodResizeInProgress)
		})
		p.CPURequests = appliedPodCPURequests(&pod, resizing)
		// Without applied status, an active resize leaves the current settings unknown.
		if resizing {
			for _, r := range []model.ResourceType{model.CPU, model.Memory} {
				p.Allocations.Requests[r], p.Allocations.Limits[r] = model.Unknown(), model.Unknown()
			}
		}
		if !deleted {
			currentReleases[release] = true
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != object.Container {
				continue
			}
			if p.JVMExpected && status.State.Waiting != nil && status.State.Waiting.Reason == "CrashLoopBackOff" && status.RestartCount > 0 {
				p.JVMBackoffRestarts = status.RestartCount
			}
			recordContainerFailure(&failure, status)
			if status.Resources != nil {
				// During an in-place resize desired and applied allocations can differ.
				p.Allocations = allocations(corev1.Container{Resources: *status.Resources})
			}
			p.ContainerID = status.ContainerID
			if status.State.Running != nil && !status.State.Running.StartedAt.IsZero() {
				p.ContainerStartedAt = status.State.Running.StartedAt.UnixMilli()
			}
			for _, terminated := range []*corev1.ContainerStateTerminated{status.State.Terminated, status.LastTerminationState.Terminated} {
				if terminated == nil || terminated.Reason != "OOMKilled" || terminated.FinishedAt.IsZero() {
					continue
				}
				ts := terminated.FinishedAt.UnixMilli()
				object.OOMKills = append(object.OOMKills, analysis.OOMKill{ID: fmt.Sprintf("%s/%s/%d", p.UID, object.Container, ts), PodUID: p.UID, WorkloadUID: object.UID, Release: release, Timestamp: ts})
			}
		}
		if failure.PodUID != "" && (failure.Evicted || failure.Restarts != nil) {
			object.LivePodFailures = append(object.LivePodFailures, failure)
		}
		object.Pods = append(object.Pods, p)
	}
	if object.Release == "" && object.Kind == "DaemonSet" {
		if len(currentReleases) == 1 {
			for release := range currentReleases {
				object.Release = release
			}
		} else if len(currentReleases) > 1 {
			object.IdentityAmbiguous = true
		}
	}
	if object.Kind == "StatefulSet" || object.Kind == "DaemonSet" {
		revisions, err := clients.Typed.AppsV1().ControllerRevisions(object.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			object.Warnings = append(object.Warnings, "ControllerRevisionMetadataUnavailable")
		} else {
			var latest model.Release
			for _, revision := range revisions.Items {
				owner := metav1.GetControllerOf(&revision)
				if owner == nil || owner.Kind != object.Kind || owner.Name != object.Name || string(owner.UID) != object.UID {
					continue
				}
				hash := revision.Name
				if object.Kind == "DaemonSet" {
					hash = strings.TrimPrefix(hash, object.Name+"-")
				}
				var data struct {
					Spec struct {
						Template corev1.PodTemplateSpec `json:"template"`
					} `json:"spec"`
				}
				if err := json.Unmarshal(revision.Data.Raw, &data); err != nil {
					continue
				}
				info := model.Release{ID: "controller-revision-hash:" + hash, Name: revision.Name, Revision: revision.Revision}
				if !revision.CreationTimestamp.IsZero() {
					info.CreatedAt = revision.CreationTimestamp.UnixMilli()
				}
				for _, container := range data.Spec.Template.Spec.Containers {
					if container.Name == object.Container {
						info.Image = container.Image
					}
				}
				object.Releases = append(object.Releases, info)
				if info.Revision > latest.Revision {
					latest = info
				}
			}
			if object.Kind == "DaemonSet" && latest.ID != "" {
				object.Release = latest.ID
				object.IdentityAmbiguous = object.Generation > object.ObservedGeneration
			}
		}
	}
	if l.cfg.ClassifyWorkloads {
		object.Classification = l.classify(ctx, clients, object, items)
	}
	sort.Slice(object.Pods, func(i, j int) bool { return object.Pods[i].Name < object.Pods[j].Name })
	return object, nil
}

// A Pod can acquire a DRA-backed extended resource through status alone.
func podGPUHold(pod *corev1.Pod) string {
	if len(pod.Spec.ResourceClaims) > 0 || len(pod.Status.ResourceClaimStatuses) > 0 || pod.Status.ExtendedResourceClaimStatus != nil {
		return "dra"
	}
	// Inspect every extended request and limit, including init containers. Device
	// plugin names alone cannot prove a whole-device scope when other resources coexist.
	var first corev1.ResourceName
	for _, containers := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for _, c := range containers {
			if len(c.Resources.Claims) > 0 {
				return "dra"
			}
			for _, resources := range []corev1.ResourceList{c.Resources.Requests, c.Resources.Limits} {
				for name, quantity := range resources {
					if !strings.Contains(string(name), "/") || quantity.Sign() <= 0 {
						continue
					}
					if (first != "" && name != first) || quantity.CmpInt64(quantity.Value()) != 0 {
						return "mixed"
					}
					first = name
				}
			}
			for name, request := range c.Resources.Requests {
				if isGPUResource(string(name)) && request.Sign() > 0 && request.Cmp(c.Resources.Limits[name]) != 0 {
					return "mixed"
				}
			}
		}
	}
	return ""
}

// AMD mixed resource naming encodes both compute and memory partition modes.
func amdPartitionResource(name string) bool {
	profile, ok := strings.CutPrefix(name, "amd.com/")
	if !ok {
		return false
	}
	compute, memory, ok := strings.Cut(profile, "_")
	if !ok {
		return false
	}
	switch compute {
	case "spx", "dpx", "tpx", "qpx", "cpx":
		switch memory {
		case "nps1", "nps2", "nps4", "nps8":
			return true
		}
	}
	return false
}

func isGPUResource(name string) bool {
	return name == "nvidia.com/gpu" || name == "amd.com/gpu" || amdPartitionResource(name) || strings.HasPrefix(name, "nvidia.com/mig-")
}

func gpuAllocation(limits corev1.ResourceList) (float64, string) {
	var gpuCount float64
	gpuProfile := ""
	for name, quantity := range limits {
		res := string(name)
		if quantity.Sign() > 0 && isGPUResource(res) {
			gpuCount += quantity.AsApproximateFloat64()
			if gpuProfile != "" {
				gpuProfile = "mixed"
			} else {
				gpuProfile = res
			}
		}
	}

	return gpuCount, gpuProfile
}

// During a resize, the HPA denominator is the kubelet-applied request. An
// absent status is usable only when the Pod has no resize in progress.
func appliedPodCPURequests(p *corev1.Pod, resizing bool) map[string]float64 {
	if p.Spec.Resources != nil {
		return nil
	}

	applied := map[string]float64{}
	for _, statuses := range [][]corev1.ContainerStatus{p.Status.ContainerStatuses, p.Status.InitContainerStatuses} {
		for _, s := range statuses {
			if s.Resources != nil {
				applied[s.Name] = float64(s.Resources.Requests.Cpu().MilliValue())
			}
		}
	}
	out := map[string]float64{}
	add := func(c corev1.Container) bool {
		n, ok := applied[c.Name]
		if !ok {
			if resizing {
				return false
			}
			n = float64(c.Resources.Requests.Cpu().MilliValue())
		}
		out[c.Name] = n
		return true
	}
	for _, c := range p.Spec.Containers {
		if !add(c) {
			return nil
		}
	}
	for _, c := range p.Spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways && !add(c) {
			return nil
		}
	}
	return out
}
