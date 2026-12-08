package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kedify/kedr/internal/config"
	kube "github.com/kedify/kedr/internal/kubernetes"
	"github.com/kedify/recommender/scaling"
	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// scalingCommand works with the Kubernetes metrics API even on clusters
// without Prometheus. A bounded observation is kept in process for this run.
func scalingCommand() *cobra.Command {
	var ns, kubeconfig, cluster, operatorNamespace string
	var duration, interval time.Duration
	var jsonOutput bool
	cmd := &cobra.Command{Use: "scaling SCALEDOBJECT", Short: "Review live ScaledObject health, bounds, cooldown and queue activation", Args: cobra.ExactArgs(1)}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if ns == "" || duration < 0 || duration > 2*time.Hour || interval < 5*time.Second || interval > scaling.MaxGap {
			return errors.New("provide one namespace, a duration up to 2h, and an interval from 5s to 90s")
		}
		cfg := config.Default("simple")
		if kubeconfig != "" {
			cfg.Kubeconfig = &kubeconfig
		}
		if cluster != "" {
			cfg.ClusterValues = []string{cluster}
		}
		clients, err := kube.NewLoader(cfg).Clients(cmd.Context())
		if err != nil {
			return err
		}
		if len(clients) != 1 {
			return errors.New("select one Kubernetes context")
		}
		cli := clients[0].Typed.CoreV1().RESTClient()
		read := func(ctx context.Context, path string, out any) error {
			stream, err := cli.Get().RequestURI(path).SetHeader("Accept", "application/json").Stream(ctx)
			if apierrors.IsForbidden(err) {
				return scaling.ErrForbidden
			}
			if apierrors.IsNotFound(err) {
				return scaling.ErrNotFound
			}
			if err != nil {
				return err
			}
			defer func() { _ = stream.Close() }()
			return scaling.Decode(stream, out)
		}
		var sampler scaling.HTTPSampler
		fetch := func(ctx context.Context, p scaling.HTTPPod, path string, out any) error {
			return read(ctx, "/api/v1/namespaces/"+operatorNamespace+"/pods/"+p.Name+":9090/proxy"+path, out)
		}
		var history scaling.Input
		end := time.Now().Add(duration)
	observe:
		for {
			next := time.Now().Add(interval)
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			samples, err := scaling.Collect(ctx, read, ns, args[0], operatorNamespace, time.Now)
			if err == nil {
				sampler.Collect(ctx, read, fetch, operatorNamespace, samples, time.Now)
			}
			cancel()
			switch {
			case cmd.Context().Err() != nil && len(history.Samples) > 0:
				break observe
			case err != nil && (duration == 0 || len(history.Samples) == 0):
				return err
			case err != nil:
				// A failed pass breaks continuity. A later successful read may
				// start a new window; the last failed pass yields a hold.
				issue := "Scoped ScaledObject inventory could not be read"
				switch {
				case errors.Is(err, scaling.ErrForbidden):
					issue = "Scoped ScaledObject inventory read was denied"
				case errors.Is(err, context.DeadlineExceeded):
					issue = "Scoped ScaledObject inventory read timed out"
				case errors.Is(err, scaling.ErrNotFound):
					issue = "Scoped ScaledObject inventory was not found"
				}
				history.Append(scaling.Snapshot{Config: history.Config, Sample: scaling.Sample{At: time.Now().UnixMilli(), ControllerIssue: issue, Issue: issue}})
			case len(samples) != 1:
				return fmt.Errorf("scoped ScaledObject %s/%s is missing or excluded", ns, args[0])
			default:
				if duration > 0 && len(history.Samples) == 0 {
					warnRedisInterval(cmd, samples[0].Config, interval)
				}
				history.Append(samples[0])
			}
			if next.After(end) || time.Now().After(end) {
				break
			}
			select {
			case <-cmd.Context().Done():
				break observe
			case <-time.After(time.Until(next)):
			}
		}
		findings := scaling.Findings(history, time.Now())
		if jsonOutput {
			return writeScalingReport(cmd.OutOrStdout(), findings)
		}
		if len(findings) == 0 {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "No supported finding in the observed window.")
			return err
		}
		for i, result := range findings {
			change := ""
			if result.Remove {
				change = result.Field + " · remove explicit value\n"
			} else if result.Proposed != nil && result.Original != nil {
				change = fmt.Sprintf("%s · %d → %d\n", result.Field, *result.Original, *result.Proposed)
			} else if result.Proposed != nil {
				change = fmt.Sprintf("%s · propose %d\n", result.Field, *result.Proposed)
			} else if result.Field != "" && result.Original != nil {
				change = fmt.Sprintf("%s · current %d\n", result.Field, *result.Original)
			} else if result.Field != "" {
				change = result.Field + "\n"
			}
			scope := fmt.Sprintf("ScaledObject %s/%s · generation %d", ns, args[0], result.Config.Generation)
			if c := result.Config; c.Target != "" {
				scope += "\nTarget " + c.Target
				if c.Release != "" {
					scope += " · revision " + c.Release
				}
				if c.Controller != "" {
					scope += "\n" + c.ControllerKind + " " + c.Controller
				}
			}
			if result.Config.Version != "" {
				scope += " · KEDA " + result.Config.Version
			}
			if i > 0 {
				scope = "\n" + scope
			}
			if result.From > 0 && result.To > 0 {
				scope += "\nObserved " + time.UnixMilli(result.From).UTC().Format(time.RFC3339) + " – " + time.UnixMilli(result.To).UTC().Format(time.RFC3339)
			}
			if result.Confidence != nil {
				scope += fmt.Sprintf("\nConfidence %d/100 · %s", *result.Confidence, result.ConfidenceReason)
			}
			if result.Warning != "" {
				scope += "\nWarning: " + result.Warning
			}
			if d := result.Latest.HTTPDemand; d != nil {
				scope += "\n" + d.Summary()
				if !d.Verified {
					scope += " Coverage unverified."
				}
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\n%s%s\n%s\n", scope, change, result.Reason, result.Next)
			if err != nil {
				return err
			}
		}
		return nil
	}
	f := cmd.Flags()
	f.StringVar(&operatorNamespace, "keda-namespace", "keda", "Namespace of the KEDA operator")
	f.StringVarP(&ns, "namespace", "n", "", "Namespace containing the ScaledObject")
	f.StringVarP(&kubeconfig, "kubeconfig", "k", "", "Path to kubeconfig")
	f.StringVarP(&cluster, "context", "c", "", "Kubernetes context")
	f.StringVar(&cluster, "cluster", "", "Alias for --context")
	f.DurationVar(&duration, "observe", 0, "Live observation window")
	f.DurationVar(&interval, "interval", 10*time.Second, "Interval between read starts. Allow headroom for API latency. Use 5s for short Redis polling intervals.")
	f.BoolVar(&jsonOutput, "json", false, "Print the decision and measured evidence as JSON")
	return cmd
}

func warnRedisInterval(cmd *cobra.Command, c scaling.Config, interval time.Duration) {
	if gap := c.RedisActivationMaxGap(); c.RedisExtension && gap > 0 && interval >= gap {
		cmd.PrintErrf("The Redis evidence window allows %s between samples. Use a shorter --interval to allow for API latency.\n", gap)
	}
}

// Keep the original top-level fields specific to the Redis activation extension.
func writeScalingReport(w io.Writer, findings []scaling.Result) error {
	var legacy *scaling.Result
	for i := range findings {
		if findings[i].Setting == "redis-activation" {
			legacy = &findings[i]
			break
		}
	}
	if findings == nil {
		findings = []scaling.Result{}
	}
	return json.NewEncoder(w).Encode(struct {
		*scaling.Result
		Findings []scaling.Result `json:"findings"`
	}{legacy, findings})
}
