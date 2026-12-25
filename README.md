# What is Metrics-Sidecar

`Metrics-Sidecar` monitors the local port usage of Pods:
- How many local ports are in use, grouped by remote address and TCP state.
- How many local ports can be used totally.

It runs in one of two modes:

| Mode | How it runs | Status |
|---|---|---|
| `node` | One collector per node (DaemonSet), reports every Pod on that node | **Recommended** |
| `sidecar` | One extra container in every app Pod, injected by `metrics-sidecar-injector` | Legacy, to be removed after migration |

# Node Mode (DaemonSet)

![Node mode: one collector per node](static/node-collector.svg)

The collector runs with `hostPID: true`, so it can see every process on the node:

1. It lists the Running Pods on its node from the API server every 30 seconds (`hostNetwork` Pods are skipped).
2. When the five-second scrape cache expires it walks `/proc` and maps processes to Pods via the Pod UID in `/proc/<pid>/cgroup`.
3. All containers in a Pod share one network namespace, so it reads `/proc/<pid>/net/tcp` (IPv4 only, same as sidecar mode) of one process per Pod.

App Pods need no extra container, label or Service. New Pods and new nodes are covered automatically.

## Deploy

Deploy through the existing Helm release. Update that chart's image, ServiceAccount/RBAC, resources, security context, and NetworkPolicy; do not apply [deploy/node.yaml](deploy/node.yaml) alongside it. That file is a reference example for installations without an existing collector deployment. Applying it in addition to the Helm DaemonSet would collect and scrape each node twice.

When adapting the reference settings, keep the chart's existing release names, namespace, selectors, and Service consistent. Allow only the intended scraper Pods in the NetworkPolicy, and verify your CNI enforces it. The example deliberately requires a hostPID admission exception; it does not relax namespace admission automatically. Verify there is only one collector DaemonSet for each intended scope after rollout.

Node mode explicitly runs as UID 0 with every capability dropped, a read-only root filesystem, RuntimeDefault seccomp, and privilege escalation disabled. Validate `port_collector_pods{result="missing"}` on your supported kernels/runtimes before rollout. If procfs restrictions prevent collection, determine the minimum required access instead of enabling `privileged` or broad capabilities. The image itself defaults to UID 65532 for sidecar use. The essential node configuration is:

```yaml
spec:
  template:
    spec:
      serviceAccountName: port-collector   # needs only list on pods
      hostPID: true
      containers:
      - name: collector
        image: asia.gcr.io/<project_name>/metrics-sidecar:<tag>
        securityContext:
          runAsUser: 0
          runAsGroup: 0
          allowPrivilegeEscalation: false
          readOnlyRootFilesystem: true
          capabilities:
            drop: [ALL]
        env:
        - name: MODE
          value: node
        - name: NODE_NAME
          valueFrom:
            fieldRef:
              fieldPath: spec.nodeName
        - name: METRICS_SIDECAR_PORT
          value: "9900"
        ports:
        - containerPort: 9900
          name: metrics
```

Expose it with a Service that has the `prometheus.io/scrape: "true"` and `prometheus.io/port` annotations, so the existing `kubernetes-service-endpoints` scrape job picks it up.

| Env | Description |
|---|---|
| `MODE` | `node` |
| `NODE_NAME` | Required, set from `spec.nodeName` via the downward API |
| `POD_SELECTOR` | Optional label selector to limit which Pods are reported, e.g. `raicart.io/metrics-sidecar in (enabled,true,on)` |
| `METRICS_SIDECAR_PORT` | Listen port, default `9999` |
| `METRICS_LISTEN_ADDRESS` | Bind host/IP, default `0.0.0.0`; use `127.0.0.1` when scraping through a proxy in the same Pod |
| `METRICS_BEARER_TOKEN_FILE` | Optional mounted token file; when set, requests require `Authorization: Bearer <token>`; read at startup, restart to rotate |
| `METRICS_TLS_CERT_FILE`, `METRICS_TLS_KEY_FILE` | Optional PEM certificate/key files; both must be configured to serve HTTPS (TLS 1.2 or newer) |

## Scrape security and collection limits

Restrict ingress to trusted monitoring Pods even when authentication is configured. Metrics contain connection destinations and Pod identities. Use bearer authentication with direct TLS or a trusted TLS-terminating proxy when crossing network trust boundaries. Do not expose the Service publicly. When enabling direct TLS, update your scrape configuration to use HTTPS and verify the server certificate with your CA. Do not use `insecure_skip_verify`.

Only GET and HEAD are accepted; HEAD checks access without collecting. GET results and actual exporter failures are cached for five seconds. Only one collection can run at once. Up to 32 overlapping uncached requests wait for the same result; only requests exceeding that waiter limit receive HTTP 503 with Retry-After. Cancelling a waiting request releases its waiter slot. A client disconnect does not cancel or poison the shared collection: it continues with its own ten-second context budget, with checks between reads and processing steps. The collection slot is released before writing responses, so a slow reader cannot block the next collection. Server header/read/write/idle timeouts are 5/10/15/60 seconds; headers are limited to 16 KiB. Cancellation is cooperative and cannot interrupt an OS read already in progress.

Each IPv4 TCP table is limited to 16 MiB. Each Pod retains at most 1,024 distinct low-port destinations with the largest current connection counts (ties are sorted by destination); the remainder is aggregated into OTHER and counted by `port_collector_overflow_connections`. Totals are preserved when destination detail is reduced. Ranking uses the byte-bounded input, so it cannot grow beyond the table limit.

Node responses are limited to 16 MiB including reserved diagnostics. Under response pressure, a Pod's destinations are first aggregated into OTHER while its totals and usage remain available. `port_collector_detail_limited` is 1 when destination detail was reduced by either budget. If even compact metrics do not fit, that Pod is omitted and counted in `port_collector_pods{result="response_limited"}`; already collected Pods are retained instead of failing the entire node scrape. A node Pod with an oversized or unreadable TCP table is skipped and counted as missing. Sidecar read failures still return HTTP 503 because there is no other Pod data to serve. A genuine collection deadline failure also remains a failed scrape.

Pod discovery is paginated with a combined 16 MiB/ten-second budget. Until the first successful discovery, node collection returns HTTP 503. During later API outages, it continues reading live TCP data for the last successfully discovered Pod UIDs and checks their process identities; it does not replay old TCP measurements. Discovery older than two minutes sets `port_collector_pod_cache_stale` to 1 and exposes its last-success timestamp. Newly created Pods and metadata changes cannot be discovered until the API recovers. Treat a stale discovery cache as incomplete coverage.

Alert on `port_collector_pod_cache_stale == 1`, missing/response-limited Pods, and `port_collector_detail_limited == 1`. Tune scrape/sample limits and collector resources against production node sizes before rollout; limits intentionally trade destination detail for bounded resource usage and do not guarantee complete data above the input/output budgets.

The ServiceAccount's node and label selectors are collection filters, not RBAC restrictions. Cluster-wide list permission can enumerate Pods outside the node filter. Use namespace-scoped Roles where the monitored workload scope permits it. Sidecar Pods do not need API access and should set `automountServiceAccountToken: false` when their application does not require that token.

## Build and validation

Go 1.27.5 or newer is required. The Dockerfile pins the patched builder and a minimal distroless static runtime by digest, runs race-enabled tests and vet before compiling, and uses a static binary with a non-root default user. Cloud Build runs a pinned govulncheck before building/pushing and passes Docker arguments directly without shell interpretation. Invalid branch-derived image tags fail rather than execute commands. Keep the pinned builder/runtime/Cloud Build digests updated; Dependabot covers the module and Dockerfile.

```sh
go test -race ./...
go vet ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
docker build -t metrics-sidecar:security .
```

Image signing/provenance, repository branch protections, build-trigger trust/IAM, and production deployment require controls outside this checkout. Use the built image's immutable digest in deployment manifests.

Pull-request validation is configured through [cloudbuild/pull-request.yaml](cloudbuild/pull-request.yaml) and the dedicated `metrics-sidecar-pr-validation` GitHub trigger. It builds/tests the image and runs govulncheck without publishing images or deploying. A checked-in build config alone does not create a Cloud Build trigger. See [PR validation setup](cloudbuild/PR_VALIDATION_SETUP.md) for the provisioned PR trigger, its limited service account, and the approval boundary for GCP changes. The existing production trigger is separate.

## Metrics

```
# HELP port_total Total Local Port Count
# TYPE port_total gauge
port_total{namespace="<ns>",pod_name="<pod_name>",app="<app>"} 28232
# HELP port_used Used Local Port Count
# TYPE port_used gauge
port_used{namespace="<ns>",pod_name="<pod_name>",app="<app>",remote_addr="<remote_ip> [<remote_port>:<port_name>]",state="ESTABLISHED"} 800
port_used{namespace="<ns>",pod_name="<pod_name>",app="<app>",remote_addr="OTHER",state="TIME_WAIT"} 300
# HELP port_usage Local Port Usage Percentage
# TYPE port_usage gauge
port_usage{namespace="<ns>",pod_name="<pod_name>",app="<app>"} 3.896
# HELP port_collector_pods Pods on this node by collection result
# TYPE port_collector_pods gauge
port_collector_pods{result="collected"} 12
port_collector_pods{result="missing"} 0
```

- **port_used**: How many local ports are in use, grouped by `remote_addr` and `state`. Connections whose remote port is a temporary port (>= 32768) are counted together as `OTHER`.
- **port_total**: How many local ports are available totally (`ip_local_port_range`).
- **port_usage**: observed IPv4 socket entries as a percentage of `port_total`. This includes listeners/inbound connections and is not a direct measurement of ephemeral-port exhaustion; connections may reuse a local port across destinations.
- **port_collector_pods**: Pods with published measurements (`collected`), unavailable/unreadable TCP data (`missing`), or omitted because compact measurements did not fit (`response_limited`).
- **port_collector_overflow_connections**: Current connections aggregated into OTHER because a destination or response budget was exceeded (gauge).
- **port_collector_detail_limited**: 1 when a Pod's destination detail was reduced by a destination or response budget, otherwise 0.
- **port_collector_pod_cache_stale**: 1 when successful Pod discovery is over two minutes old, otherwise 0. Alert because new Pods may not be covered.
- **port_collector_pod_cache_last_success_timestamp_seconds**: Unix timestamp of the last successful Pod discovery refresh.
- `app` is taken from the Pod label `app.kubernetes.io/name`, `app` or `app.kubernetes.io/instance`.

Differences from sidecar mode:
- `tcp6` is not read, as in sidecar mode. It holds no real IPv6 peers in our clusters, only `::` listeners and IPv4-mapped inbound connections, which in istio Pods would count each inbound connection twice.
- `port_total` is the collector's own `ip_local_port_range`; Pods that override this sysctl are not detected.

# Sidecar Mode (Legacy)

`MODE=sidecar` is the default. It runs as an extra container named `metrics` in each app Pod and reads the Pod's own `/proc/net/tcp` (IPv4 only), because all containers in a Pod share the same network namespace. The same HTTP safeguards and collection limits apply in both modes.

![Sidecar mode: metrics-sidecar-injector + metrics-sidecar](static/current-sidecar.svg)

In practice the container is added by `metrics-sidecar-injector` to Pods labeled `raicart.io/metrics-sidecar: enabled`, and each app needs its own `*-metrics` Service with the `prometheus.io/*` annotations. Metrics only have the `pod_name` label:

```
port_used{pod_name="<pod_name>",remote_addr="<remote_ip> [<remote_port>:<port_name>]",state="ESTABLISHED"} 800
port_total{pod_name="<pod_name>"} 28232
port_usage{pod_name="<pod_name>"} 5.667
```

Collection failures return HTTP 503 while the process continues running; startup/configuration/listen errors terminate the process. Avoid liveness probes on the metrics endpoint: temporary collection errors should not restart the application Pod.

# Create Charts for Better Viewing

If you are using GCP Monitoring, you can create a monitoring line chart to show metrics data, click [here](https://cloud.google.com/monitoring/charts/metrics-explorer) for more guidance. Finally, you can see a chart like following.

![image](static/chart.jpg)

Or if you are using Grafana, following document may be helpful: https://prometheus.io/docs/visualization/grafana/
