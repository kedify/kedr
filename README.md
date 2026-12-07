# KEDR

KEDR is a fast, standalone Kubernetes resource recommender written entirely in Go. It reads workload configuration from Kubernetes, queries a Prometheus-compatible metrics service, and produces CPU and memory request/limit recommendations.

KEDR uses [`github.com/kedify/recommender/analysis`](https://github.com/kedify/recommender)
for all recommendation calculations through `analysis.Analyze`. 

## Demo

[![KEDR terminal demo: cluster recommendations, explain row 25, and OOMKill-aware memory sizing](docs/images/kedr-demo.gif)](docs/images/kedr-demo.gif)

Recorded against a live Kubernetes context with these commands (collection is
sped up 3×; results are shown as returned):

```sh
./bin/kedr simple
./bin/kedr explain 25
./bin/kedr simple -n parca --use-oomkill-data
```

`explain 25` generates the HTML report for the `kedify-agent` workload's `manager`
container in this scan, with CPU/memory charts and the reasoning behind each
recommendation. [View the report screenshot](docs/images/kedify-agent-explain.png).
Row numbers belong to the saved scan and may differ in your cluster.

This recording shows an earlier OOM policy. Current scans require an observed
limit at termination for an OOM-based increase. An unknown failed limit holds a decrease.
KEDR reports recommendations; it does not apply resource changes to the cluster.

## Install and run

Homebrew (available after the first release publishes the cask):

```sh
brew install --cask kedify/tap/kedr
kedr simple
```

Or update

```sh
kedr version
brew update && brew upgrade --cask kedify/tap/kedr
kedr version
```

Or build from source:

```sh
go build -o bin/kedr ./cmd/kedr
./bin/kedr simple
```

If your cluster has no Prometheus, install it with kube-state-metrics and cAdvisor scraping:

```sh
cat <<VALS | helm upgrade -i prometheus oci://ghcr.io/prometheus-community/charts/prometheus \
  --version 29.36.1 -n monitoring --create-namespace -f -
alertmanager:
  enabled: false
prometheus-node-exporter:
  enabled: false
prometheus-pushgateway:
  enabled: false
kube-state-metrics:
  enabled: true
  metricLabelsAllowlist: ["pods=[controller-revision-hash]"]
scrapeConfigs:
  prometheus: {enabled: false}
  kubernetes-api-servers: {enabled: false}
  kubernetes-nodes: {enabled: false}
  kubernetes-service-endpoints: {enabled: false}
  kubernetes-service-endpoints-slow: {enabled: false}
  prometheus-pushgateway: {enabled: false}
  kubernetes-services: {enabled: false}
  kubernetes-pods: {enabled: false}
  kubernetes-pods-slow: {enabled: false}
  kube-state-metrics:
    static_configs:
      - targets: [prometheus-kube-state-metrics:8080]
VALS
```

Review an owning ScaledObject with `kedr scaling NAME -n NAMESPACE`. It checks controller health, repeated HPA ceiling or minimum constraints, replica readiness and KEDA scale-to-zero cooldown. The minimum is an investigation. Set `insights.kedify.io/ready-within-seconds` and `insights.kedify.io/max-extra-idle-seconds` on a single-trigger, zero-minimum owner to evaluate repeated cold returns. Two observed returns establish a cooldown candidate in whole polling intervals. A later return must confirm it within the idle budget. HPA stabilization is a separate setting.

For a multi-trigger ScaledObject, the scaling driver review names the trigger the generated HPA selected for its last reported calculation. Two-trigger reviews compare the reported readings with their targets. The report identifies missing competitor readings, composite formulas and unrecognized controller wording. The HPA can select one representative when metrics tie. Its requested replica count can also reflect limits or stabilization. The newest eight runs of observed selections are available in JSON history.

For a ceiling review, set `insights.kedify.io/max-safe-replicas` to the largest count the workload owner has approved for cost and downstream capacity. Observe for more than five minutes. One external `AverageValue` metric can support a numeric `spec.maxReplicaCount` when the HPA reports fresh per-replica values that rise and fall within one replica-count band at the existing cap. One CPU utilization trigger can support one additional worker when the HPA limit and request-based CPU readings agree on that step. At larger replica counts the HPA tolerance can make a single-worker step unobservable. Unclear metric identity, precision, coverage or budget produces an investigation. The report uses the generated HPA's existing readings.

With exactly two triggers, KEDR compares each HPA reading to its own target and takes the larger supported replica count. Both readings must cover five minutes of uninterrupted pressure at the cap. A changing winner or a tie can still produce one consistent count. CPU-led pressure supports at most one more worker with a verified CPU request. When the HPA selects a measured external metric, its supported count can also govern a pair with CPU. HTTP and forecasts need independent corroboration. A leading forecast needs a second, measured external signal that supports the increase. If the HPA names only the forecast, the measured signal must cross a level of pressure the HPA acted on in that window. Demand above the approved ceiling remains an investigation.

Supported external pairs include Redis lists, metrics-api, `kedify-http`, `kedify-envoy-http`, `kedify-predictive`, `kedify-otel`, `kedify-kafka` and `kafka`. The HTTP target describes the configured request rate or concurrency. Older HTTP add-ons can combine both signals in the HPA reading. For a single `kedify-http` trigger, KEDR also reads both measurements from the interceptors. A verified managed gateway fleet and agreement with the configured metric can support a numeric ceiling. For a single external Envoy trigger, KEDR shows both readings and holds the ceiling because gateway coverage is unknown. In a two-trigger review, an HTTP winner needs a separate measured external trigger to support the same count. Kafka uses effective consumer lag after the scaler's partition rules. OTel uses the value of the configured expression. The advice changes only `spec.maxReplicaCount`. Live review uses the existing Kubernetes observations.

An optional Redis list extension evaluates queue activation when the owner declares an exclusive consumer and wait objective:

```sh
kedr scaling my-worker --namespace my-app --context my-cluster --observe=12m --interval=5s
```

The report names the owning field, effective controller, evidence window and missing gates. Use `--json` for the normalized decision. A single read can explain a missing input. A numeric activation change requires two measured cold starts, the owner annotations `insights.kedify.io/queue-wait-seconds` and `insights.kedify.io/queue-consumer: exclusive`, and read access to the matching external metric. Set `--keda-namespace` when the operator is outside `keda`.

Use `kedr simple --help` or `kedr simple_limit --help` for the complete option reference.

Table output includes a saved-run reference and an `explain` hint. Add `--explain`
to include the diff legend, workload diagnostics, rollout comparisons, and score.
By default, the table shows only rows with at least one visible request or limit
change. Rows with only unchanged or unknown (`?`) recommendations are hidden;
`--full` shows every row. Unchanged request and limit cells (including
`unset -> unset`) stay blank in both modes. Other output formats and saved scans retain all rows.
Row numbers can have gaps because they keep their saved-run mapping for `kedr explain`.
With `--verbose`, the calculating indicator becomes a single
`Calculating recommendations` log line so it does not interrupt the logs.
Verbose logs also show the Kubernetes context, selected Prometheus URL (and whether
it was auto-discovered), and collection diagnostics such as missing CPU or memory
metrics. URL credentials and query parameters are omitted.
Discovery lists matching Prometheus, Mimir, VictoriaMetrics, and Thanos services
and ingresses. A single endpoint is selected automatically; multiple endpoints
open a numbered choice showing the backend, namespace, resource name, and URL.
Enter a number to select one or `q` to cancel. The prompt uses stderr, so reports
can still be redirected. Without an interactive stdin and stderr, kedr lists the
candidates and exits with instructions to supply `--prometheus-url <URL>`.
That flag bypasses discovery and the prompt, including in scripts. Discovered
Kubernetes service-proxy URLs can be passed directly and use the context's credentials.
When every applicable workload in a context is missing the same metrics, kedr
prints one warning with setup guidance, even without `--verbose`. KSM ownership
metrics require kube-state-metrics to be installed and scraped; CPU and memory
usage require kubelet/cAdvisor scraping. The warning also calls out endpoint,
tenant, filtering, and Mimir remote-write configuration. These shared problems
are summarized instead of repeating their codes in verbose logs. Detailed codes
remain in saved scans and reports, and the summary is included in JSON/YAML errors.

## Explain a recommendation

```sh
kedr simple
kedr explain 1                          # Explain row 1 of the latest saved scan
kedr explain 1 --offline                # Saved decision, without metric queries
kedr explain 1 --format text            # Full terminal walkthrough, no network
kedr explain 1 --output ./explain.html  # Choose the HTML destination
kedr explain 1 --run <run-id>            # Explain a row from an older saved scan
```

`explain` prints the selected workload, context, scan timestamp, and all four
request/limit decisions. By default it also creates a standalone HTML report with
interactive CPU/memory charts, calculation steps, quality guards, and rollout
comparisons. Click the terminal file link (or open the printed path) to view it;
**kedr never launches a browser**. Charts support hover, synchronized time zoom,
and pod/release/reference-line toggles. No external web assets are required.

Rows retain the displayed order: workload name, cluster, namespace, kind, then
container. Numbers belong to a particular saved run, not permanently to a workload.
Each completed scan saves its exact row mapping, allocation states, analyzer policy
and decision traces, original query window, pod identities/lifetimes, and release
metadata. Metric samples are **not** stored by scanning. The latest 10 runs live in
`os.UserCacheDir()/kedr/runs` (`~/Library/Caches/kedr/runs` on macOS;
`$XDG_CACHE_HOME/kedr/runs` or `~/.cache/kedr/runs` on Linux). Generated explanations
live alongside their run by default and are removed with it during retention cleanup.
Use `--output` to preserve a report elsewhere, or `--no-save` on scans to opt out.
Saved files use private permissions and exclude arbitrary workload annotations,
authentication headers/tokens, and URLs containing user credentials, query strings,
or fragments. Run references do not add text to machine-readable scan output.

For HTML charts, kedr reconnects to the saved metrics source/context and requests
**the original time window and pod identities**. It does not analyze today's
workload instead. A metric fingerprint indicates whether retrieved observations
match the saved scan. Changed, expired, or unavailable data never changes the
original recommendation; missing charts show an explanation and the saved rationale
remains readable. Rollout history is limited to releases retained by the original
scan, including potentially different CPU and memory fallback sources.

Credentials are resolved again at explanation time. Existing connection flags are
supported, for example `--kubeconfig`, `--prometheus-url`,
`--prometheus-auth-header`, `--prometheus-headers`, and AWS authentication flags.
Supply secret headers again if the source requires them. An explicit replacement
endpoint does not inherit the original Kubernetes bearer token. A changed or missing
saved Kubernetes context produces a chart diagnostic rather than silently using the
current context. `--offline` and `--format text` need no credentials.

Use `kedr export-patch <row> [--run <run-id>]` to export a Deployment container
patch for review as JSON. The export uses the saved decision without network
access and preserves held settings. Offline exports mark workload identity, revision, current settings, and freshness checks as unperformed. Older runs need a new scan to export changes that depend on newer safety checks. Use `--cluster-id` to use a registered cluster ID in place
of the saved Prometheus label or kubeconfig context name.

The report explains the strategy's actual behavior, including retained limits,
material-change thresholds, HPA suppression, insufficient evidence, OOM adjustments,
and bounds. `simple` retains CPU limits; `explain` does not introduce limit removal.

## Strategies

- `simple`: nearest-rank CPU percentile **per container lifetime**, then the maximum
  across replicas; changes CPU requests only. Existing CPU limits are retained,
  not removed. The default percentile is 95.
- `simple_limit`: the same CPU aggregation with default request percentile 66;
  CPU limits use `request × --cpu-limit-ratio` (default 5). The old `--cpu-limit`
  percentile flag is rejected with a migration message.
- Both use selected-release peak memory with `--memory-buffer-percentage`
  (default 15%), and a memory limit/request ratio of 1, subject to retained settings
  and the analyzer's safety guards.

Known unset requests and limits can receive initial values below the analyzer's
minimum-change thresholds. These thresholds apply only to existing numeric
settings. New CPU caps must cover recurring current-runtime demand. Reducing an
existing CPU cap also requires aligned current-runtime CFS intervals at its applied
quota, checked with `container_spec_cpu_quota` and `container_spec_cpu_period`.
Evidence and safety guards still apply; `simple` continues to leave CPU
limits unchanged, while `simple_limit` can initialize them.

The analyzer requires one hour of observed history by default, 30 distinct
observation times, 90% coverage,
and fresh observations. Missing historical samples reduce measured coverage but
do not independently block recommendations. `--history-duration-hours` defaults to
48 hours and controls the query window; it does **not** weaken these guards. Explicitly change
`--minimum-history-hours` when a shorter evidence requirement is appropriate.
`--points-required` applies to distinct observations, not repeated query evaluations.
CPU and memory retain native scrape samples; `--timeframe-duration` only controls
the optional OOM expression's query step.

### Release selection

Recommendations remain **per workload/container**, not per pod. Workloads are
scoped by cluster, namespace, kind and name; recreating a workload with the same
name is intentionally treated as the same workload. Pod-level observations remain
separate for CPU rates, percentiles, and memory-leak detection.

`--release-history N` retains up to N rollouts within the query window, including
current (default **4**, allowed **1–4**). CPU and memory each try the current
rollout first. If its usage is missing or has insufficient history or samples,
the analyzer tries the previous rollout, then the one before it, stopping after
**three previous rollouts**. Each candidate must independently pass the history,
sample-count, coverage, and historical freshness checks. Short histories are
never combined. Set `--release-history 1` to disable historical fallback.

Recommendations still target the current workload/container and use its current
resource settings and identity. Current HPA, inventory, OOM, and material-change
guards still apply; missing current pod observations can still block downsizing.
OOM adjustments and leak findings remain scoped to the current rollout. Unknown
image-only cohorts cannot supply fallback usage.

Reports identify the selected sizing source for each resource. Raw analysis adds
`rolloutFallback` with the source rollout, historical evaluation time, and the
current rollout's failed evidence checks. Historical samples keep their original
timestamps and are evaluated at the end of their observed segment, capped by the
current rollout's start. Release comparisons keep their own usage/history, with
`sizingResources` identifying which supply recommendations. Unselected rollouts
remain comparison only. The 30-observation default allows a rollout with one hour
of minute-level scrapes to qualify, including modest gaps within the 90% coverage
guard. Pod uptime alone does not guarantee enough observed history or coverage.
An explicit `--points-required 100` still requires 100 distinct observation times.

Deployments use the controller-owned ReplicaSet for the current revision. A
new ReplicaSet's creation time includes failures that occur before the rollout
finishes. On rollback, KEDR checks that the current ReplicaSet's completion
follows the first activation of the preceding revision. A missing or reused
predecessor leaves the activation unverified and holds sizing. A kill in the
uncertain interval before verified completion, or in a surviving Pod before the
rollback, holds memory decreases. Reusing an
image tag without changing the Pod template keeps the same release.

StatefulSets and DaemonSets use controller revisions. KEDR can use a historical
Pod for sizing when its UID, creation time, controller UID and revision are
known. Export `kube_pod_labels{label_controller_revision_hash="..."}` with
kube-state-metrics to supply that revision. When only an image is known, KEDR
keeps the Pod in an image cohort for comparison and reports
`HistoricalReleaseIdentityUsesImage`.

KEDR retains its HPA guard, severity, and scoring. Unless `--allow-hpa` is set,
HPA-managed resources display `?`. Raw analyzer output remains available for
auditing, with `suppressedResources` recording which results the report withheld.
Consumers acting on reports must honor that suppression. An analyzer no-action
result retains the current setting; unavailable evidence displays `?`.

### Optional diagnostics

Every scan uses verified OOMKilled events already present in Pod status. Enable
`--use-oomkill-data` to also collect kube-state-metrics termination history and display the OOM column. Repeated observations use the
same event ID. Current-rollout OOM evidence can trigger a memory increase without
usage samples, minimum history, coverage, or fresh usage. The failed limit is used
when known. Pod status and stock kube-state-metrics omit the applied limit at
termination, so their events protect existing settings without setting a numeric floor. Repeated events do not
compound the multiplier. Unknown failed limits block reductions. Existing resource
bounds and change thresholds still apply, including the default 100Mi minimum.
`--oom-memory-buffer-percentage` defaults to 50 (a multiplier of 1.5).
Try the [OOM kill demo](examples/oom-kill/README.md) to generate an event with a
128 MiB limit.
With this flag enabled, the table ends with `OOMKilled`, showing the latest
selected event as `Yes (59s ago)`, `Yes (5m ago)`, or a local clock time for events
older than 15 minutes. Earlier days include `yesterday` or the date. Rows with an
OOM event remain visible even when no resource change can be recommended.
KSM exposes the last termination reason/time and a restart counter for all causes,
so the table retains the timestamp instead of presenting an incomplete OOM count.
`kedr explain` plots the saved OOM events and memory allocation reference lines
even offline or when historical usage is unavailable. The walkthrough shows the
OOM sizing base, multiplier, resulting floor, and any minimum/maximum bounds;
for example, `50Mi × 1.5 = 75Mi`, raised to the configured `100Mi` minimum.
Event markers and calculations always come from the original scan.

### Optional workload classification

Pass `--classify-workloads` to `simple` or `simple_limit` to add a comma-separated
`Features` table column. Tagged rows remain visible even without a sizing change
or enough sizing history. Use `--full` to include untagged rows too.

```sh
kedr simple --namespace my-app --classify-workloads
kedr explain 1 --offline
```

The shared recommender assigns zero or more advisory tags:

| Feature | Evidence |
| --- | --- |
| `leader-election` | An active same-namespace Lease attributed to an owned pod or workload. Repeated on every container row in that workload. |
| `high-variance-cpu` | Per-lifetime CPU coefficient of variation ≥0.5 and P95−P5 spread ≥50m. |
| `high-variance-memory` | The same calculation for memory, with spread ≥32 MiB. |
| `oom-killed` | A verified OOM termination within the current release and query window. |
| `memory-leak` | A positive finding from the existing advisory lower-baseline trend detector. |
| `cpu-throttled` | Positive increments in cAdvisor CPU throttling counters. |
| `has-http-traffic` | A Service port named for HTTP, HTTPS, REST, API or web, or with an HTTP appProtocol hint. Health/probe/metrics-only port names are excluded. |
| `has-metrics` | A successful endpoint response containing valid Prometheus/OpenMetrics samples. |

Classification displays advisory findings. Verified OOM events from its history
query also inform memory sizing. `--use-oomkill-data` enables the dedicated OOM column; `--detect-memory-leaks`
still controls the dedicated leak column. OOM and leak tags are independent.

Variance uses the latest 24 hours within the requested window and current release,
removes five minutes of warmup per container lifetime, and requires 30 minutes,
30 samples, and 70% coverage. It does not pool replicas. Leak classification uses
the existing detector defaults, including at least six hours of usable history.
Missing or insufficient evidence leaves a tag absent; absence does not establish
that the workload lacks the feature.

KEDR optionally collects `container_cpu_cfs_throttled_seconds_total`,
`container_cpu_cfs_throttled_periods_total`, and `container_cpu_cfs_periods_total`.
`explain` reports throttled seconds per observed second and, when matching total
periods exist, the percentage of quota periods throttled. Throttled seconds per
second may exceed one; these counters do not measure application latency.

HTTP is inferred from associated Service metadata, not observed request volume.
A probe declaration alone never establishes an API listener. Metrics discovery
uses Service target ports, declared container ports, and `prometheus.io/*` hints,
but requires verification. It probes `/metrics` and safe annotation-specified
paths through the Kubernetes pod proxy, with a three-second request timeout,
fifteen-second workload budget, sixteen candidate limit, and one MiB response
limit. Redirects are not followed. Ambiguous multi-container ports are left
unassigned. Endpoints requiring application authentication may remain unverified.

The scanning identity needs `list` on Services and `leases.coordination.k8s.io`
in scanned namespaces and `get` on `pods/proxy` for endpoint verification.
Denied discovery, failed probes, and missing counters are retained as evidence
without failing resource recommendations. No additional classification requests
are made without the flag.

JSON/YAML analysis and saved runs retain tags and detector evidence. The `explain`
command shows badges and evidence in HTML or plain text; offline explanations do
not probe again. CSV and standalone HTML report layouts are unchanged.

Try the [HTTP/metrics demo](examples/http-metrics/README.md),
[leader election demo](examples/leader-election/README.md),
[variance demo](examples/high-variance/README.md), and
[CPU throttling demo](examples/cpu-throttle/README.md).

### Optional memory-leak detection

`--detect-memory-leaks` enables the module's advisory lower-baseline trend detector.
It is off by default, does not change sizing, and uses its own six-hour minimum history, independent of the one-hour sizing
default. A customized longer sizing guard can still block sizing while leak
detection reports potential growth. A potential leak is
not a diagnosis; useful allocations and growing caches can look similar.
See the [memory leak demo](examples/memory-leak/README.md) for a workload and manifests that exercise this detector.

In table output, the flag adds a `Potential Mem Leak` column. Positive findings appear as red `yes` when color is enabled,
and remain visible even when no resource change is recommended.
See the [memory leak demo](examples/memory-leak/README.md) for a workload and manifests that exercise this detector.

## Workloads and metrics

The [leader election demo](examples/leader-election/README.md) runs three replicas
with one Lease holder using more CPU and memory. Leadership is contested again
when its ten-minute term ends or its pod is deleted.

The [high variance demo](examples/high-variance/README.md) runs one pod with three
containers that rapidly vary memory, CPU, or both, with container and pod-level
resource settings.

The [CPU throttling demo](examples/cpu-throttle/README.md) continuously calculates
digits of π under a 20m CPU limit, producing cAdvisor throttling metrics.

Discovery supports Deployment, StatefulSet, DaemonSet, Job, CronJob, GroupedJob,
Argo Rollout, and standalone pods. StrimziPodSet and OpenShift DeploymentConfig are intentionally
unsupported. A GroupedJob spans independent Job UIDs and cannot currently be passed
as one trustworthy analyzer target: it is reported with unavailable identity and
`GroupedJobIdentityUnsupported`, not a pooled recommendation.

Pods with no owner references, such as those created with `kubectl run`, are included
by default with `Kind = Standalone Pod`, one row per regular container. Mirror/static
pods are excluded. Use `--resource Pod` (or `--resource StandalonePod`) to scan only
standalone pods; namespace and label filters apply as usual. The pod UID and creation
time define its history boundary. Container restarts within that pod remain eligible;
an older pod with the same name is not a previous rollout or fallback source. These
pods use the same evidence requirements and recommendation policies as other workloads.

KEDR supports an explicit Prometheus URL and in-cluster discovery of Prometheus, VictoriaMetrics, Thanos, and Mimir. Authentication options include arbitrary headers, bearer tokens, custom CAs through the base64-encoded `CERTIFICATE` environment variable, Amazon Managed Prometheus SigV4/role assumption, Coralogix, and OpenShift service-account tokens. The `--openshift` flag controls only Prometheus authentication; it does not enable DeploymentConfig discovery.

The Prometheus-compatible service should expose:

- `container_cpu_usage_seconds_total`
- `container_memory_working_set_bytes`
- For finite CPU limit reductions, the three `container_cpu_cfs_*` counters above
  and `container_spec_cpu_quota` and `container_spec_cpu_period` from cAdvisor.
- Historical ownership: `kube_pod_owner`, and `kube_replicaset_owner` for
  Deployments/Rollouts. Historical Pods need their own UID and creation time.
  Stock KSM can attribute a Pod born after its still-live controller using its
  controller name and the creation time verified from Kubernetes. Deleted
  controllers require enriched owner UIDs throughout the chain.
- Historical metadata: `kube_pod_created`, `kube_replicaset_created`, and
  `kube_pod_container_info`; `kube_pod_labels` supplies controller revisions when
  that pod label is allowed in KSM.
- For optional OOM history: `kube_pod_container_status_last_terminated_reason`
  and `kube_pod_container_status_last_terminated_timestamp`.

Usage is attributed by the metric's Pod UID, a matching Pod UID in its cgroup path,
or the verified live runtime. A reused Pod name alone cannot establish membership.
Usage queries fetch individual CPU counters and memory gauges using instant
range-vector queries, not precomputed rates/percentiles/maxima or a resampled
`query_range` grid. Every original scrape timestamp is preserved. Batches contain
at most 50 distinct pod names. Usage time chunks allow up to 300 pod-hours per
request (six hours for 50 pods, longer for smaller workloads). Chunks run
concurrently within the shared `--max-workers` request limit; windows entirely
outside known pod lifetimes are skipped. Optional OOM queries keep six-hour
chunks and retain observations of earlier events. Replicated scrape sources
are selected deterministically, preferring `job="kubelet"`; they are not pooled.

The Kubernetes service account needs access to workload objects, pods,
ReplicaSets, ControllerRevisions (for StatefulSets/DaemonSets), and Jobs for
CronJob ownership. Standalone pod discovery and observation need `list` and `get`
access to pods. Pod UIDs, revision identity, pod creation time, and container
lifetime IDs are retained when available. When cAdvisor
does not expose a lifetime ID, only the API-verified current container lifetime is
used. Unobserved controller generations and inconsistent replica resource settings
block affected recommendations.

The API supplies the live inventory, while KSM supplies historical membership.
Pod replacement within the same release therefore does not reset its history.
Missing KSM ownership produces a specific `HistoricalOwnershipUnavailable`
warning; the unconditional `HistoricalPodsRequireVerifiedIdentity` warning has
been removed. Jobs/CronJobs retain the API-based adapter. Without an activation
boundary, release-start inference remains subject to the shared analyzer's
documented rollback limitations.

## Reports

Table resource quantities are rounded to whole numbers. CPU always uses the
nearest millicore (`m`), including values above one core (`542.55m` becomes `543m`);
memory uses binary units.
Diff columns show total request changes across current pods; previously unset or
unchanged requests leave the diff cell blank. OOM rows with no current pods show the
per-container memory change, so `50Mi -> 100Mi` displays `+50Mi` instead of `+0`.
Request and limit columns show per-container
values with vertically aligned arrows. Diffs are
calculated before display rounding, so small rounding differences can occur when
multiplying the displayed per-container value.
Structured and raw reports retain the original recommendation precision.

Available formatters are `table`, `json`, `yaml`, `pprint`, `csv`, `csv-raw`, and `html`. Write a copy with `--fileoutput PATH`, or use `--fileoutput-dynamic` to create `kedr-YYYYMMDDhhmmss.FORMAT`.

```sh
kedr simple --quiet --formatter json > report.json
kedr simple --formatter csv --fileoutput report.csv
```

JSON/YAML retain the existing report layout and add each scan's full `analysis`
output (effective policy, detector/policy versions, evidence, quality reasons,
OOM adjustments, and optional leak findings), `object.releases`, and
`releaseComparisons` (CPU in millicores; memory in bytes). CSV adds a `Notes` column;
table/HTML output also identifies sizing versus comparison releases and exposes
diagnostic reasons and notices. Insufficient history includes observed and required
hours. Credentials remain
masked in serialized configuration.

## Development

The supported toolchain is Go 1.27 or newer.

```sh
go test ./...
go test -race ./...
make build
```

Integration tests use Kubernetes fake clients and local HTTP servers and do not require a cluster. Before a release, test against at least one real cluster with kube-state-metrics and cAdvisor data.

Use `--verbose --logtostderr` to see endpoint discovery, workload discovery, and
per-container inventory, historical metadata, usage collection, and analysis
timings. Repeatable collection/decoding benchmarks are available with:

```sh
go test -run '^$' -bench 'Benchmark(NativeHistoryDecode|HistoryRoundTrips)$' -benchmem ./internal/prometheus
```

See [performance measurements](docs/performance.md) for the bottlenecks, changes,
and a read-only cluster benchmark.

See [release and Homebrew setup](docs/releases.md) for the tap repository,
publishing token, and release workflow.

## License and attribution

KEDR's Kedify-owned code is covered by the Kedify Commercial Subscription License;
see [LICENSE](LICENSE). Third-party attribution and license notices are in
[NOTICE](NOTICE).
The linked Kedify Recommender module has separate commercial/public-source terms;
see that module's `LICENSE` and `PUBLIC_SOURCE_LICENSE`. Include applicable
dependency license notices when distributing binaries.

## GPU and JVM observations

Pass `--runtime-guidance` with the Prometheus URL of a configured exporter source. KEDR joins the [normalized inputs](https://github.com/kedify/recommender/tree/e7b5ce63656ea7ba949d1cce5547392eb34632ef/runtimeguidance) to live workload and container identity. The table shows the finding and selected readings. JSON includes each source, Pod UID, device profile, minute maxima, observation coverage, and any missing inputs.

Current whole-device GPU limits are visible with a single live observation. GPU-hours require interval measurements. An attributable AMD exporter can show graphics activity and VRAM use for a whole `amd.com/gpu` allocation. A two-device NVIDIA worker can qualify for an advisory one-device canary when its device, serving, trial and history evidence satisfy the linked policy. KEDR verifies dedicated NVIDIA eligibility against the current Pod’s regular and init containers, extended resource requests and limits, and resource claims. A Prometheus label cannot supply this check.

A Pod with a GPU limit and multiple positive extended resource types (including an RDMA sidecar), fractional GPU quantities, or a dynamic resource claim cannot establish dedicated GPU attribution. Its GPU guidance is held, with no attributed GPU-hours. JVM evidence is evaluated separately. KEDR queries the exporter for at most 32 current Pods and accepts at most 512 returned series. Above either budget, it reports incomplete coverage and uses native observations from up to 32 Pods per resource. Each selected GPU Pod contributes an allocation. Each selected marked JVM Pod contributes its marker and, when Kubernetes reports backoff, one restart count.

Add the Pod template annotation `insights.kedify.io/jvm-container: app` for a JVM container named `app` when you want missing exporter data to produce an explicit hold. When that container is currently in restart backoff, KEDR reports the live Kubernetes restart count and holds memory changes. A configured source can report JVM measurements without the annotation.

A numeric proposal is a canary suggestion for operator review. Its trial confidence measures coverage of the required inputs. The table, JSON and YAML identify the limiting signal. A full window scores 95. The [Step 6 fixtures](https://github.com/kedify/examples/tree/fd9bb3a/test-data/insights-step6) exercise a live JVM and a replayed two-device serving worker.
