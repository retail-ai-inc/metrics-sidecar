# Security review: metrics-sidecar

Reviewed commit: `6a554ed4c3f640c0e71326ab7a8ba0705a0c471c`.

Scope: all 14 tracked files in this checkout, its dependency declarations, Docker build, Cloud Build configuration, deployment example, and available GitHub repository metadata. This is a review of `retail-ai-inc/metrics-sidecar`, not an audit of every repository in the organization. The related `metrics-sidecar-injector` repository mentioned in the README was unavailable through the connected GitHub account. Production manifests, cluster policies, Cloud Build triggers/IAM, and deployed images were not available.

The findings below describe the original reviewed commit. The subsequent implementation changes are recorded here; no production exploit or container escape was demonstrated.

## Remediation implemented in this working tree

- Added an explicit HTTP server with header/read/write/idle deadlines and a 16 KiB header limit; only GET/HEAD are accepted. GET collection is limited to one operation, with a five-second cache and a ten-second cooperative context budget. The availability follow-up shares collection across up to 32 waiting requests, isolates client cancellation, and releases collection/waiter slots before writing responses. Replaced quadratic sidecar string concatenation.
- Added configurable bind address, optional constant-time bearer-token authentication from a mounted file, and optional TLS 1.2+ serving. Added an internal-Service deployment template and an ingress NetworkPolicy selecting the monitoring namespace and scraper Pods together.
- Replaced the TCP reader's 4 GiB allowance with a 16 MiB bounded, cancellable-between-reads IPv4 parser. Added a 1,024-destination budget per Pod, overflow aggregation and a gauge, unknown-state handling, node-response bounds, and Pod identity rechecks. The availability follow-up retains the busiest destinations, compacts destination detail before omitting Pods under response pressure, and reports detail/response limits explicitly. A node Pod read failure is isolated to that Pod; sidecar read failures and genuine collection deadlines still fail the scrape instead of generating fabricated usage data.
- Paginated Pod discovery with a combined 16 MiB/ten-second response budget. Initial discovery is required; later API outages preserve live TCP collection for known Pod UIDs and expose stale-discovery and last-refresh gauges instead of failing every node measurement after two minutes. New Pods remain undiscovered during the outage.
- Updated the module/builder to Go 1.27.5, pinned builder/runtime/Cloud Build images by registry-resolved digest, switched to a static non-root runtime image, and added tests/vet to the Docker build. Cloud Build now runs pinned govulncheck and passes Docker arguments directly without Bash. Added dependency-update configuration.
- Added list-only Pod RBAC, a dedicated deployment namespace, resource limits, dropped capabilities, no privilege escalation, RuntimeDefault seccomp, and a read-only root filesystem. The node template deliberately overrides the image's non-root default with UID 0 and hostPID; validate the minimum procfs permissions in staging.

Initial validation before the availability follow-up:

| Check | Result |
| --- | --- |
| Go 1.27.5 `go test -race ./...` and `go vet ./...` | Passed, including authentication, cache/backoff, concurrent collection rejection, deadline/cancellation, actual slow-header timeout, parsing/size limits, cardinality preservation, API pagination, cache freshness, and Pod identity tests. |
| Native and linux/amd64 `govulncheck ./...` | No vulnerabilities found. |
| Exact Cloud Build command: `go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...` | No vulnerabilities found. |
| `docker build -t metrics-sidecar:security .` | Passed, including Linux race-enabled tests and vet. |
| Live local container smoke test | Passed with UID 65532, no capabilities, read-only filesystem, a trusted test TLS certificate, bearer authentication, and GET/HEAD/POST checks; test containers and temporary files were removed. |
| Trivy image vulnerability scan with current downloaded database | No OS-package or Go-binary vulnerabilities found. |
| Trivy offline filesystem secret/config scan | No secrets reported. Docker root/floating-tag warnings resolved. Remaining findings are the documented node-mode root/hostPID exception and generic missing Docker HEALTHCHECK warning. |
| YAML parsing, build/deployment policy assertions, and `git diff --check` | Passed. |

Deployment templates have not been applied. Existing Helm deployments must incorporate the settings into their current release; `deploy/node.yaml` is reference-only and must not be applied alongside that release. Verify NetworkPolicy enforcement, node procfs access, and exactly one intended collector per node. Configure TLS/authentication for the deployment's trust boundary. The initial remote Cloud Build success applies to commit `154c8ed`; the owner separately approved committing/pushing the availability follow-up and one additional Cloud Build validation. Check the follow-up commit's actual CI result before treating its remote validation as successful. The historical findings below retain the original commit's source line references.

### Local availability follow-up verification

- `go test -race ./...` and `go vet ./...`: passed. Regressions cover owner/waiter cancellation, shared collection and waiter saturation, slow response writes, stale discovery health, busiest-destination retention, response compaction, explicit omissions, and isolation of a Pod read failure.
- `docker build -t metrics-sidecar:availability-review .`: passed, including Linux race-enabled tests and vet.
- `govulncheck ./...`: no vulnerabilities found.
- `BenchmarkGroupConnectionsHighCardinality`: 65,536 distinct destinations took approximately 57 ms and allocated approximately 19 MB per iteration on an Apple M3. This measures one grouping operation, not an entire node scrape or peak resident memory, and is not production capacity validation.
- `git diff --check`: passed. The local checks did not change GCP resources, modify a Helm release, or start Cloud Build. The approved push will start one additional validation build; it does not change existing production triggers.

Remaining tradeoffs: the 16 MiB TCP input cap can still omit the affected Pod; a real collection deadline or failed initial discovery can still fail a scrape. Discovery outages prevent discovery of new Pods. Aggregate output preserves connection totals only for the tables successfully read; missing and response-limited diagnostics must be alerted on. Validate budgets and resource settings against real node workloads before rollout.

## Findings and proposed changes

### 1. High: reachable scrape endpoint permits unbounded collection work

Evidence: [main.go:220](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/main.go#L220), [node.go:87](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/node.go#L87), [node.go:32](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/node.go#L32), [main.go:158](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/main.go#L158).

The server uses `http.ListenAndServe` with no read-header, write, or idle timeouts. Each request independently reads connection tables; node mode also walks host processes and reads their cgroups. There is no collection concurrency limit, cache, or request-context check. An actor who can reach the port can retain slow connections or repeatedly trigger concurrent CPU, filesystem, and allocation work. Sidecar mode additionally appends every sample to an immutable string, repeatedly copying an increasingly large response.

Impact: loss of metrics availability and potential resource pressure on application Pods or nodes. Severity assumes access from an untrusted workload or network; external exposure and practical exhaustion thresholds were not tested.

Proposed change: use an explicit `http.Server` with `ReadHeaderTimeout`, `WriteTimeout`, and `IdleTimeout`; start with values such as 5s, 15s, and 60s, adjusted to the actual scrape budget. Permit only intended HTTP methods. Collect on a bounded schedule and atomically serve the latest snapshot, or allow a small bounded number of concurrent collections and reject excess work. Use `strings.Builder` in sidecar mode. Handle server startup errors. HTTP write deadlines alone will not cancel collection: collection must also have a work budget and cancellation checks.

Validation after fixing: concurrent scrape requests should share or cap collection work; incomplete headers should time out; cancellation should stop unnecessary work. Measure CPU, allocation volume, and latency against representative large process/socket fixtures. [Go server timeout semantics](https://go.dev/src/net/http/server.go?h=serve) document the timeout behavior.

### 2. Medium: metrics disclose cross-Pod network topology to any reachable client

Evidence: [main.go:220](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/main.go#L220), [node.go:117](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/node.go#L117), [collect.go:21](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/collect.go#L21), [README.md:53](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/README.md#L53).

The server listens on all IPv4 interfaces and exposes metrics without authentication or TLS. In node mode, a successful scrape reveals namespace, Pod name, application label, remote IP, service port, and connection state for collected Pods on the node. A tenant that can reach the endpoint can therefore learn about other workloads. The repository provides no NetworkPolicy or authenticated proxy configuration; equivalent controls could exist elsewhere.

Proposed change: ship an ingress NetworkPolicy allowing only the monitoring namespace and intended scraper Pods, and use an internal Service. Add authenticated TLS or an authenticated proxy where network isolation does not establish the required trust boundary. Make the listen address configurable. A loopback default is appropriate only when the scraper/proxy shares the network namespace. Do not publish this Service through an ingress or public load balancer. [Prometheus security guidance](https://prometheus.io/docs/operating/security/) explicitly covers disclosure and overload risks at metrics endpoints.

Validation after fixing: authorized scraping succeeds; a Pod outside the allowed monitoring identity cannot access the endpoint.

### 3. Medium: build toolchain predates published security fixes

Evidence: [Dockerfile:15](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/Dockerfile#L15), [go.mod:3](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/go.mod#L3), [pods.go:121](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/pods.go#L121), [pods.go:131](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/pods.go#L131).

Docker builds with Go 1.27.3. The installed Go 1.27.4 toolchain was used for both the native and Linux-target `govulncheck` runs. Both reported four advisories with symbol-level call paths and two additional package-only advisories. The four symbol-level reports all specify Go 1.27.5 as the fixed release:

| Advisory | Reported issue | Applicability to this application |
| --- | --- | --- |
| [GO-2026-7038](https://pkg.go.dev/vuln/GO-2026-7038) | Excessive CPU/memory while decoding JSON | `podCache.list` decodes the API response. Exploitation would require a response with the malicious structure; ordinary Kubernetes-generated JSON was not shown to trigger it. |
| [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051) | Excessive CPU converting invalid Unicode hostnames | The request URL is constructed from cluster environment variables. Normal scrape callers cannot supply its hostname; exploitability was not established. |
| [GO-2026-7049](https://pkg.go.dev/vuln/GO-2026-7049) | HTTPS proxy connection-pooling disclosure | The custom transport has no proxy configured. The advisory's proxy prerequisite is absent in the inspected code. |
| [GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052) | Excessive CPU handling many trailers through ReverseProxy | No ReverseProxy is used. Static HTTP call paths were reported, but the described attack path was not established. |

Package-only reports were GO-2026-7039 and GO-2026-7037; the scanner found no calls to their vulnerable symbols. Neither `github.com/prometheus/procfs v0.23.0` nor `golang.org/x/sys v0.50.0` produced a module vulnerability finding in these scans.

Proposed change: build and test with Go 1.27.5 or a later supported patched release, update the Docker builder and the module's minimum toolchain policy consistently, and rebuild deployed images. The `go` directive alone does not update the toolchain in an existing image. Add `govulncheck` to the release gate. The exact Go 1.27.3 production binary was not scanned, so the four reports are not a complete inventory for that image. [Go release history](https://go.dev/doc/devel/release) confirms the December 8, 2026 security release.

### 4. High if untrusted input reaches the substitution: shell interpolation in Cloud Build

Evidence: [cloudbuild/cloudbuild.yaml:7](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/cloudbuild/cloudbuild.yaml#L7).

`$_BRANCH_` is substituted into the text passed to `bash -c`. If a trigger derives it from an attacker-controlled branch name, payload field, or build input without validation, shell syntax becomes executable build-step text. This can execute commands with the build step's access and credentials. YAML quoting around the command does not protect the substituted value from Bash parsing.

The unsafe construction is present, but trigger bindings and permissions were unavailable. This is a conditional finding, not a demonstrated ability for an external contributor to execute build commands.

Proposed change: remove `entrypoint: bash` and pass Docker arguments individually, as already done for the push steps. The build arguments can be expressed as:

```yaml
args:
  - build
  - -t
  - asia.gcr.io/$PROJECT_ID/metrics-sidecar:${_BRANCH_}
  - -t
  - asia.gcr.io/$PROJECT_ID/metrics-sidecar:$SHORT_SHA
  - .
```

Validate or normalize the tag value separately; branch names can contain characters invalid in image tags even without an injection attempt. Restrict untrusted build triggers and use a service account with only necessary registry access. [Cloud Build substitutions documentation](https://docs.cloud.google.com/build/docs/configuring-builds/substitute-variable-values) shows substitution into individual Docker arguments.

Validation after fixing: metacharacters remain part of one Docker argument and invalid tags fail validation without executing additional commands.

### 5. Medium: host process access is paired with insufficient deployment hardening

Evidence: [README.md:34](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/README.md#L34), [Dockerfile:25](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/Dockerfile#L25), [pods.go:104](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/pods.go#L104).

Node mode deliberately uses `hostPID: true`. The Dockerfile sets no non-root user, and the deployment example sets no security context, capability restrictions, seccomp profile, or resource limits. This leaves the collector's privileges dependent on image/runtime/admission defaults and increases the consequences of a future compromise. Host PID sharing alone is not proof of host code execution or unrestricted access to every process.

The README also recommends `get/list/watch` on Pods, while this implementation uses only `list`. A node-name field selector and `POD_SELECTOR` filter requests and exported data; they are not RBAC restrictions on the ServiceAccount token.

Proposed change: publish complete deployment manifests with `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `seccompProfile.type: RuntimeDefault`, explicit CPU/memory requests and limits, and a minimal capability set. Use non-root execution in sidecar mode. For node mode, first validate cross-process procfs permissions on supported kernels/runtimes; an unconditional non-root change or dropping every capability may prevent collection. Document the minimum required privilege rather than adding `privileged: true` or broad capabilities to work around failures. Keep the hostPID admission exception confined to the collector's namespace/service account. Kubernetes [Pod Security Standards](https://kubernetes.io/docs/concepts/security/pod-security-standards/) treat host process namespace sharing as an exception to baseline isolation.

Grant only Pod `list` permission for this polling implementation, scoped to intended namespaces where practical. If cluster-wide discovery is necessary, document that the token can list beyond its node filter. Disable ServiceAccount token mounting in sidecar deployments that do not need the API. [Kubernetes security contexts](https://kubernetes.io/docs/tasks/configure-pod-container/security-context/) describe the relevant hardening controls.

### 6. Medium: destination labels have no cardinality budget

Evidence: [collect.go:16](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/collect.go#L16), [main.go:179](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/main.go#L179), [node.go:119](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/node.go#L119).

For remote ports below 32768, every distinct IP/port/state becomes a separate label set. A workload able to establish many connections to distinct destinations can expand the exporter response and generate high time-series churn in Prometheus. Node mode multiplies this across Pods. The `OTHER` grouping for high remote ports does not cap these lower-port destinations.

Proposed change: offer an aggregate-by-service mode, a destination allowlist, or a deterministic per-Pod destination budget with overflow aggregated into `OTHER`. Expose an overflow counter so dropped detail is visible. Add scrape sample/body limits in the monitoring configuration as a backstop; those limits do not prevent the exporter from generating the response. [Prometheus instrumentation guidance](https://prometheus.io/docs/practices/instrumentation/) explains the resource cost of each label set.

### 7. Low: image selection and release checks are not reproducible or enforced here

Evidence: [Dockerfile:15](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/Dockerfile#L15), [Dockerfile:25](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/Dockerfile#L25), [cloudbuild/cloudbuild.yaml:5](https://github.com/retail-ai-inc/metrics-sidecar/blob/6a554ed4c3f640c0e71326ab7a8ba0705a0c471c/cloudbuild/cloudbuild.yaml#L5).

The runtime uses the floating `gcr.io/distroless/base` tag; builder and Cloud Build images are also selected by mutable tags. The checked-in pipeline builds and pushes without a test, vulnerability, or image-scan gate. Other organization-level checks could exist and were not visible.

Proposed change: select an explicit runtime distro and pin reviewed image digests, with automated updates so pinning does not freeze security patches. Test before publishing; scan the resulting image, generate an SBOM/provenance, and deploy by digest. Verify upstream image signatures as appropriate. Distroless documents its [image variants and signature verification](https://github.com/GoogleContainerTools/distroless/blob/main/README.md).

## Additional correctness and operational improvements

- **Avoid misleading successful scrapes.** `getPortTotalCount` returns `1` on errors and `getPortUsed` returns an empty map on read failure, while handlers return HTTP 200. A permission or procfs failure can therefore look like healthy low usage or extreme usage. Export explicit collection success/error and last-success timestamps; omit invalid measurements. Alert on cache refresh failures and stale Pod metadata.
- **Clarify metric semantics.** The code divides all observed IPv4 socket entries, including listeners and inbound connections, by the ephemeral-port range. This is not a direct measurement of ephemeral-port exhaustion: local ports can be reused across destination tuples. Rename/document the metric or implement a separately defined ephemeral-port measurement before using it for exhaustion alerts.
- **Handle process churn.** Selection of one PID and later reading its connection table can race process exit/PID reuse. Recheck Pod identity and try another process when necessary; avoid attributing a reused PID's data to the previous Pod.
- **Improve defensive parsing and API bounds.** Guard the `stateArray[c.St]` lookup with an unknown-state fallback. Kernel procfs is the input here, so this is robustness against unexpected states, not an established remote-input panic. Bound API response size and use pagination if needed for very large nodes; record truncation/failure rather than silently presenting complete data.
- **Make exposition explicit.** Set the Prometheus text Content-Type and terminate sidecar output with a newline. Prefer a maintained exposition library or centralized label escaping if arbitrary label sources are later added. The current Kubernetes label constraints do not justify a claim of attacker-controlled quote/newline injection.

## Validation and repository checks

| Check | Result and limits |
| --- | --- |
| `go test -race ./...` | Passed using Go 1.27.4 on darwin/arm64; fixture tests do not validate Linux hostPID permissions. |
| `go vet ./...` | Passed. |
| `govulncheck -show verbose ./...` | Four symbol-level Go standard-library reports, two package-only reports; exit code 3 indicates findings. |
| `GOOS=linux GOARCH=amd64 govulncheck -show verbose ./...` | Same findings for the production OS target; static analysis, not a deployed-image scan. |
| Trivy filesystem scan, secret + misconfiguration scanners | No secrets reported in the scanned working tree. Docker checks reported floating runtime tag (DS-0001), no non-root USER (DS-0002), and no HEALTHCHECK (DS-0026). Used embedded checks offline because no downloaded checks cache was present. Git history was not secret-scanned. |
| GitHub repository metadata | Default branch `develop`, public repository. Ruleset endpoint returned an empty list. Legacy branch-protection read returned 403, so protection cannot be declared absent. |

The generic HEALTHCHECK warning is not treated as a security vulnerability: Docker health checks are not a substitute for Kubernetes probes, and the README deliberately avoids sidecar probes. For node mode, readiness and freshness checks may be useful after defining failure behavior.

Repository follow-up: verify branch protections/required reviews and checks on `develop` and the release branch, enable dependency updates and secret push protection where available, add ownership for security-sensitive deployment/build files, and publish a private vulnerability-reporting route. The checked-in file list contains no GitHub workflow, Dependabot configuration, CODEOWNERS, or SECURITY.md; absence from this checkout does not prove all equivalent organization controls are absent.

## Suggested implementation order

1. Upgrade the Go builder to at least 1.27.5 and rebuild images; restrict metrics ingress and add server deadlines/concurrency bounds.
2. Remove Bash interpolation from the build step; review trigger input trust and build service-account permissions.
3. Add complete hardened manifests with verified procfs access, minimal RBAC, and resource limits.
4. Add destination budgets, accurate collection/freshness signals, and targeted tests for the new failure and concurrency behavior.
5. Gate releases on tests, vulnerability/image scans, and reviewed immutable image references; verify repository governance with an account able to inspect the settings.
