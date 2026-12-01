package report

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kedify/kedr/internal/model"
	"github.com/kedify/recommender/scaling"
)

func liveEvidenceNotes(object model.Object) string {
	var notes []string
	for _, failure := range object.LivePodFailures {
		if failure.Release != object.Release || object.Release == "" {
			continue
		}
		if failure.Evicted {
			notes = append(notes, failure.PodName+" eviction observed")
		}
		if failure.Restarts == nil {
			continue
		}
		detail := fmt.Sprintf("%s restarts %d", failure.PodName, *failure.Restarts)
		if failure.TerminatedAt != 0 {
			detail += fmt.Sprintf(", last termination %s at %s", failure.TerminationReason, time.UnixMilli(failure.TerminatedAt).UTC().Format(time.RFC3339))
		}
		notes = append(notes, detail)
	}
	if object.HPA == nil || len(object.HPA.Live) == 0 {
		return strings.Join(notes, "; ")
	}
	if len(object.HPA.Live) > 1 {
		notes = append(notes, "Multiple HPAs target this workload")
	}
	for _, hpa := range object.HPA.Live {
		notes = append(notes, fmt.Sprintf("HPA %s (%s), replicas current %s / desired %s / min %d / max %d",
			hpa.Name, hpa.Owner, knownReplicas(hpa.CurrentReplicas), knownReplicas(hpa.DesiredReplicas), hpa.MinReplicas, hpa.MaxReplicas))
		for _, metric := range hpa.Metrics {
			scope := metric.Type
			if metric.Container != "" {
				scope += " " + metric.Container
			}
			format := tableQuantity(metric.Resource)
			if metric.TargetType == "Utilization" {
				format = func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) + "%" }
			}
			current := "unknown"
			if metric.Current != nil {
				current = format(*metric.Current)
			}
			notes = append(notes, fmt.Sprintf("%s %s %s, current %s / target %s", scope, metric.Resource, metric.TargetType, current, format(metric.Target)))
		}
	}
	return strings.Join(notes, "; ")
}

func knownReplicas(value *int32) string {
	if value == nil {
		return "unknown"
	}
	return strconv.Itoa(int(*value))
}

// cpuTargetNotes describes the hypothetical equivalent average CPU, without
// forecasting replicas. Every selected replica must agree on the baseline.
func cpuTargetNotes(scan model.Scan) string {
	obj := scan.Object
	target := scan.Recommended.Requests[model.CPU].Value
	if obj.HPA == nil || len(obj.HPA.Live) != 1 || obj.HPA.Live[0].Owner == "unknown owner" || obj.IdentityAmbiguous || !target.Set || target.Unknown {
		return ""
	}
	var notes []string
	for _, m := range obj.HPA.Live[0].Metrics {
		if m.Resource != model.CPU || m.TargetType != "Utilization" || m.Type == "ContainerResource" && m.Container != obj.Container {
			continue
		}
		var impact *scaling.CPUImpact
		valid := obj.InventoryAvailable && obj.ExcludedPods == 0 && obj.Release != ""
		for _, p := range obj.Pods {
			if p.Deleted {
				continue
			}
			v, ok := scaling.UtilizationImpact(m.Type, m.TargetType, m.Container, obj.Container, int(m.Target), p.CPURequests, target.Value*1000)
			if !ok || p.Release != obj.Release || (impact != nil && *impact != v) {
				valid = false
				break
			}
			impact = &v
		}
		if valid && impact != nil {
			notes = append(notes, fmt.Sprintf("Equivalent CPU target %.2fm → %.2fm per replica", impact.Before, impact.After))
		} else {
			notes = append(notes, "Equivalent CPU target unavailable: verify current Pod requests")
		}
	}
	return strings.Join(notes, ", ")
}
func liveScanNotes(scan model.Scan) string {
	live := liveEvidenceNotes(scan.Object)
	if impact := cpuTargetNotes(scan); impact != "" {
		if live == "" {
			return impact
		}
		return live + "; " + impact
	}
	return live
}
