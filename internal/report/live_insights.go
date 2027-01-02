package report

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kedify/kedr/internal/model"
	"github.com/kedify/recommender/scaling"
)

func gcPercent(fraction float64) string {
	percent := 100 * fraction
	switch {
	case percent == 0:
		return "0%"
	case percent > 0 && percent < 0.01:
		return "<0.01%"
	case percent < 0.1:
		return fmt.Sprintf("%.2f%%", percent)
	default:
		return fmt.Sprintf("%.1f%%", percent)
	}
}

func liveEvidenceNotes(object model.Object, explain bool) string {
	var notes []string
	for _, f := range object.RuntimeGuidance {
		text := strings.ToUpper(f.Resource) + " · " + f.State + " · " + f.Summary
		for _, r := range f.Readings {
			switch r.Signal {
			case "allocation":
				text += fmt.Sprintf(" · %g %s allocated", r.Last, r.Profile)
			case "gc_fraction":
				text += " · GC " + gcPercent(r.Last)
			case "jvm_restart_backoff":
				text += fmt.Sprintf(" · restart backoff after %.0f restarts", r.Last)
			case "heap_used", "heap_committed", "heap_max", "container_working_set", "container_limit", "nonheap_used", "direct_used":
				text += fmt.Sprintf(" · %s %.1f MiB", strings.ReplaceAll(r.Signal, "_", " "), r.Last/(1<<20))
			case "utilization":
				measure := "utilization"
				if r.Source == "amd-device-metrics" {
					measure = "graphics activity (amd-device-metrics)"
				}
				text += fmt.Sprintf(" · %s %s %.1f%% %s", r.Device, r.Profile, r.Last, measure)
			case "framebuffer_used", "framebuffer_total":
				name := "framebuffer"
				if r.Source == "amd-device-metrics" {
					name = "VRAM"
				}
				measure := "used"
				if r.Signal == "framebuffer_total" {
					measure = "capacity"
				}
				text += fmt.Sprintf(" · %s %s %s %.1f %s", r.Device, name, measure, r.Last, r.Unit)
			}
		}
		if f.State == "proposal" && f.Unit == "bytes" {
			text += fmt.Sprintf(" · container limit %g → %g MiB", f.Original/(1<<20), f.Proposed/(1<<20))
		}
		if f.State == "proposal" && f.Unit == "devices" {
			text += fmt.Sprintf(" · GPU count %g → %g", f.Original, f.Proposed)
		}
		if trial := f.TrialConfidence; f.State == "proposal" && trial != nil {
			signal := strings.ReplaceAll(trial.LimitingSignal, "_", " ")
			if trial.LimitingDevice != "" {
				signal += " (" + trial.LimitingDevice + ")"
			}
			text += fmt.Sprintf(" · trial confidence %d%% · %s coverage %.1f%%", trial.Score, signal, trial.Coverage*100)
		}
		if f.ResourceHours != nil {
			text += fmt.Sprintf(" · %.2f GPU-hours observed", *f.ResourceHours)
		}
		if f.ReservationCoverage > 0 {
			text += fmt.Sprintf(" · reservation coverage %.1f%% of 15 min", 100*f.ReservationCoverage)
			if e := f.Efficiency; e != nil {
				rate := "≈" + strconv.FormatFloat(e.RequestsPerGPUHour, 'f', 0, 64)
				if e.RequestsPerGPUHour > 0 && e.RequestsPerGPUHour < 0.0001 {
					rate = "<0.0001"
				} else if e.RequestsPerGPUHour < 100 {
					rate = "≈" + strconv.FormatFloat(e.RequestsPerGPUHour, 'g', 4, 64)
				}
				text += fmt.Sprintf(" · %s successful requests per reserved GPU-hour over %.1f min", rate, float64(e.To-e.From)/60000)
			} else {
				text += " · efficiency unknown without aligned single-worker throughput"
			}
		}
		if len(f.Missing) > 0 {
			text += " (missing: " + strings.Join(f.Missing, ", ") + ")"
		}
		notes = append(notes, text)
	}
	if !explain {
		return strings.Join(notes, "; ")
	}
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
func liveScanNotes(scan model.Scan, explain bool) string {
	live := liveEvidenceNotes(scan.Object, explain)
	if !explain {
		return live
	}
	if impact := cpuTargetNotes(scan); impact != "" {
		if live == "" {
			return impact
		}
		return live + "; " + impact
	}
	return live
}
