# Changelog

## [v0.35.2] - 2026-12-13

### 🐛 Bug Fixes
- **`AgentTaskReconciler` Optimistic-Lock Conflict Handling (`internal/controller/`) (#381)**: Wrapped `AgentTaskReconciler.Reconcile` so `apierrors.IsConflict(err)` logs at `V(1)` and requeues after `100ms` instead of emitting `409 Conflict` error stack traces when concurrent `Pod`, `SandboxClaim`, and `AgentTask` watches race against informer cache updates, and propagated `Status().Patch` errors during `Active` phase refreshes.

### 🔧 CI & Build
- **BuildKit GHA Cache Export Resilience (`.github/workflows/`) (#382)**: Added `ignore-error=true` to `cache-to: type=gha,...` across `ci.yml`, `e2e.yaml`, and `release.yml` so transient concurrent cache export conflicts do not fail otherwise passing builds.

---

## [v0.35.1] - 2026-12-13

### 🐛 Bug Fixes
- **`agy 1.5.28` CLI Flag & Prompt Ordering (`internal/agentrunner/`) (#379)**: Attached the prompt directly to `-p=<prompt>` after all flags and added `--disable-slash-commands` in `BuildDriverInvocation` (`fix(agentrunner): attach prompt to -p=<prompt> after flags for agy 1.5.28`), preventing `agy 1.5.28` CLI flag parsing errors and safely handling prompts starting with `-`.

---

## [v0.35.0] - 2026-12-12

### 🚀 Highlights & New Features
- **Conflict-Free `AgentTask` Status Clocks, `SandboxClaim` Watch & Unified `diverge-agent-runner` (`internal/controller/`, `internal/agentrunner/`) (#377)**: Replaced mid-reconcile `setTaskTimestampAnnotation` metadata patches with atomic `SandboxProvisioning` and `SandboxActive` status conditions (clearing legacy annotations on resume and refreshing condition clocks across retries/resumes) plus `equality.Semantic.DeepEqual` guards on unchanged polling ticks; added a conditional direct `SandboxClaim` `.Owns` watch and backing `sb-claim-*` `Pod` mapper for sub-second terminal detection; and unified `diverge-agent-runner` with compact `/dev/termination-log` JSON digests, `agy`/`claude`/`opencode` CLI driver invocations, `stream-json` usage aggregation (including Claude `--verbose` and string-valued `"result"` records), provider-routed egress env injection, and `CONVERGE_*` drop-in fallbacks.

---

## [v0.34.1] - 2026-12-12

### 🐛 Bug Fixes
- **`agent-sandbox v1beta1` Status & Container Inspection (`internal/sandbox/`) (#375)**: Added `status.sandbox.{name,podIPs}` fallback and label-selector backing Pod resolution for warmpool-adopted pods, derived `Phase`/`Ready` directly from the backing Pod when `SandboxClaim.status.phase` is absent (clearing inherited readiness when `PodReady=False`), resolved `"sandbox"` containers alongside `"agent"` in `populatePodContainerStatus` and `StreamLogs`, and added regression tests.

---

## [v0.34.0] - 2026-12-12

### 🚀 Highlights & New Features
- **Hardened `AgentTask` Secrets, NetworkPolicies, Status & Admission (`api/v1alpha1/`, `internal/controller/`, `internal/sandbox/`) (#371)**: Added per-task mounted Secret projection (`/run/diverge/secrets`) for `secretEnv` and `pushMode: none` signed URLs, per-task egress `NetworkPolicy` profiles (`airgapped-codemod`, `egress-proxy-only`, `preview-verify`), structured termination/artifact digests (`exitCode`, `terminationReason`, `artifacts.patchSha256`/`metaSha256`), and stricter `poolRef`/`templateRef` admission rules.
- **Cache Volumes & Explicit `spec.preview` Bridge (`api/v1alpha1/`, `internal/sandbox/`, `internal/controller/`) (#372)**: Added read-only `sandbox.cacheVolumes` PVC mounts for inline sandboxes and first-class `spec.preview` configuration with `status.previewEnvironmentName` / `status.previewURL` syncing.
- **Event-Driven Watches, `secretRef`, `imagePullSecrets`, Fast-Fail & OSS Hygiene (`api/v1alpha1/`, `internal/controller/`, `internal/sandbox/`, `internal/agentrunner/`, `charts/diverge/`) (#373)**: Added `.Owns(Pod)` and `.Owns(Environment)` controller watches + Kubernetes `Event` recording; added `sandbox.secretRef` (with `fsGroup`/`runAsGroup` `10001`, `0440` Secret mode, `ValidatingAdmissionPolicy` CEL support, and `DIVERGE_SECRETS_DIR` runner support), `sandbox.imagePullSecrets`, configurable `egressProxyPorts` and cross-namespace `previewNamespace`, `provisioningTimeoutSeconds` with separate `provisioning-since`/`active-since` clocks and startup-failure fast-fail teardown retries, and generic `sandbox.podLabels` propagated to both pods and `SandboxClaim`s.

---

## [v0.33.0] - 2026-12-11

### 🚀 Highlights & New Features
- **Zero-Credential `AgentTask` Hardening & External Orchestration (`api/v1alpha1/`, `internal/sandbox/`, `internal/agentrunner/`, `internal/controller/`) (#369)**: Preserved `env`, `additionalPodMetadata.labels`, `lifecycle.shutdownPolicy=Delete`, and `ttlSecondsAfterFinished` on `PoolRef`/`TemplateRef` `SandboxClaim` specs; added `repository.pushMode: none` (signed HTTPS `tarballURL` download with safe unpacking + `refs/diverge/baseline` `patch.diff` and `builder_meta.json` PUT upload, stripping `DIVERGE_SCM_TOKEN` and `GIT_*` overrides); and added `orchestrationMode: external` (skipping Macaroon/MCP/metering and enforcing `ttlSecondsAfterFinished` CR cleanup via `CompletionTime`).
- **Scoped Controller & Chart Hardening (`cmd/controller/main.go`, `charts/diverge/`) (#369)**: Added `--enable-environments` and `--webhook-port<=0` clean shutdown (including gating Git-provider webhook handlers), strict `ValidatingWebhookConfiguration` port checks, `pushMode: none` CEL rules in `ValidatingAdmissionPolicy`, `disableServerEgress`/`disablePublicEgress` NetworkPolicy toggles, and bumped `github.com/klauspost/compress` to `v1.20.2` (`CVE-2026-116591`).

---

## [v0.32.0] - 2026-12-06

### 🚀 Highlights & New Features
- **Dedicated Resolver Port & Separate Helm Service (`cmd/server/main.go`, `internal/server/tunnel_proxy.go`, `charts/diverge/`) (#367)**: Added `--resolver-port` (`DIVERGE_RESOLVER_PORT` / Helm `server.resolverPort` and `server.resolverService.*` creating `server-resolver-service.yaml`) so `PreviewResolverService` can run on a dedicated authenticated listener separated from the `:8081` tunnel data-plane port.
- **HA Lease-Based Tunnel-Proxy Pod Targeting (`internal/deployer/local.go`, `internal/controller/environment_controller.go`, `internal/server/tunnel.go`) (#367)**: Added `Lease`-based tunnel-proxy pod IP resolution and controller watch so tunnel-backed `mode: local` `EndpointSlice`s route directly to the `diverge-server` pod holding the active tunnel lease in multi-replica deployments.

### 🐛 Bug Fixes, Testing & CI
- **Server Test Flake Fixes & Helm Assertions (`internal/server/tunnel_resolve_test.go`, `internal/server/tunnel_test.go`, `scripts/test-helm.sh`) (#367)**: Eliminated nondeterministic races in `TestTunnelManager_PrometheusMetrics` and `TestTunnelManager_ShutdownEvictsEarlyHandshake`, and added Helm template rendering assertions in `scripts/test-helm.sh`.
- **Istio Ambient Tunnel-Backed Local E2E Conformance (`test/e2e/istio_test.go`, `test/e2e/setup_istio.sh`) (#366)**: Added `TestIstio_TunnelBackedLocalPreview` verifying real reverse-tunnel `mode: local` traffic end-to-end through an Istio Ambient waypoint mesh.
- **Faster Sharded CI & Release Pipeline (`.github/workflows/ci.yml`, `.github/workflows/e2e.yaml`, `.github/workflows/release.yml`, `.goreleaser.yaml`, `Dockerfile.agent-runner`, `ci/proto_module_test.go`) (#365)**: Added `dorny/paths-filter` gating, 3-way sharded `go test -race` with `coverage-gate`, parallel `integration-test` with cached `envtest`, BuildKit/npm/golangci-lint caching, native-platform `agent-runner` parallel release builds, trimmed darwin builds from cluster-only GoReleaser targets, and separated stderr in `runGoInAPIGen`.

---

## [v0.31.0] - 2026-12-06

### 🚀 Highlights & New Features
- **Tunnel-Backed `mode: local` Previews (`api/v1alpha1/`, `internal/deployer/`, `internal/controller/`, `internal/routing/`, `internal/cli/dev.go`, `cmd/controller/main.go`, `charts/diverge/`) (#363)**: Added `Environment.spec.serviceConfig.tunnel` (mutually exclusive with static IPv4 `endpoint`) and allowed `PreviewGroup` services with `mode: local` to omit `endpoint` for reverse-tunnel routing. Upgraded `LocalDeployer` to provision ClusterIP `Service` + `EndpointSlice` resources, resolve ready pod IPs from `--tunnel-server-service` (port `--tunnel-proxy-port`, default `8081`), and return an empty status slice once deleted during teardown; wired `LocalRoutingDeployer` and a `TunnelServerService` `EndpointSlice` watch in `EnvironmentReconciler`; injected `X-Diverge-Env`, `X-Diverge-Namespace`, and `X-Diverge-Service` via `GatewayRouter` on tunnel-backed routes; and aligned `diverge dev` to omit `endpoint` on tunnel-backed `PreviewGroup`s.
- **Resolver-Only `:8081` Proxy Authentication (`internal/server/tunnel_proxy.go`, `internal/server/tunnel.go`, `cmd/server/main.go`, `charts/diverge/`) (#363)**: Added `--tunnel-proxy-auth-resolver-only` (`DIVERGE_TUNNEL_PROXY_TOKEN_RESOLVER_ONLY` / Helm `server.tunnelProxy.authTokenResolverOnly`) so `PreviewResolverService` on `:8081` continues enforcing `X-Diverge-Proxy-Token` (with path-cleaned routing) while gateway and waypoint data-plane requests omit the shared secret and strip any inbound `X-Diverge-Proxy-Token` header before entering developer tunnels.

---

## [v0.30.1] - 2026-12-01

### 🐛 Bug Fixes
- **Gateway Routing Header Propagation for `PreviewGroup` Members (`internal/routing/gateway.go`, `internal/routing/gateway_test.go`) (#361)**: Preserved the preview routing header on Gateway API `HTTPRoute`s for `Environment`s created by the `PreviewGroup` controller (`divergedev.com/previewgroup` label) instead of stripping it at the edge, allowing member services to propagate the header to downstream services in the group while standalone previews continue stripping the header at the edge.
- **Deduplicated GitLab MR Notes & Push-Triggered Updates (`internal/notifier/gitlab.go`, `internal/notifier/gitlab_notes.go`, `internal/notifier/gitlab_previewgroup.go`, `internal/controller/environment_controller.go`, `internal/controller/environment_lifecycle.go`, `internal/controller/environment_quota.go`) (#358)**: Tagged GitLab MR environment notes with an `<!-- diverge:environment=<ns>/<name> -->` marker and reused marker lookup when `status.commentID` is unset (re-posting cleanly if a note was deleted), persisted `commentID` immediately after the initial note, updated `status.commitSHA` and re-sent Ready notes and commit statuses on subsequent pushes, and counted pushes as traffic to wake idle-hibernated standalone previews (while respecting `PreviewGroup`-managed hibernation).

---

## [v0.30.0] - 2026-11-27

### 🚀 Highlights & New Features

#### ⚡ Reverse HTTP/2 Tunnels (`Protocol v3`), Atomic Leases & Auth Hardening (`#352`, `#353`, `#354`)
- **Reverse HTTP/2 Tunnel Data Plane (`internal/server/tunnel_conn.go`, `internal/server/tunnel.go`, `internal/server/tunnel_proxy.go`, `api/proto/diverge/v1alpha1/tunnel.proto`) (#352)**: Replaced buffered HTTP-in-Protobuf v2 forwarding with bidirectional Go stdlib `net/http` HTTP/2 (`h2c`) over ConnectRPC `raw_data` (`Protocol v3`) and `httputil.ReverseProxy` on both server and CLI, delivering native RFC 9113 per-stream flow control, unbounded SSE/ConnectRPC streaming, HTTP/2 trailers, immediate client-disconnect cancellation, and redirect-free loopback forwarding (while keeping legacy `Protocol v2` compatibility).
- **Multi-Service Previews, Atomic Leases & Lifecycle Hardening (`internal/server/tunnel_lease.go`, `internal/server/tunnel_gc.go`, `internal/server/tunnel_naming.go`, `cmd/server/main.go`) (#352)**: Keyed active tunnels and `<= 63`-char DNS-1123 Services/Leases by `(namespace, preview_id, service)`, added per-machine `client_instance_id` reconnect fencing alongside elevated cross-user `--force` RBAC (`update` + `delete` `environments`) and `--shared-preview-owners` CI hybrid attachment, enforced `UID` + `ResourceVersion` preconditions in `TunnelLease.Release` and `TunnelGC`, added `SIGTERM` tunnel draining (`CLOSE_CODE_SERVER_SHUTDOWN`), and moved readiness probes to `/readyz`.
- **Tunnel Auth & Data-Plane Guardrails (`internal/server/auth/`, `internal/server/authz.go`, `internal/server/audit.go`, `internal/server/tunnel_proxy.go`) (#352)**: Enforced prefixed OIDC SAR identities (`--oidc-username-prefix` / `--oidc-groups-prefix`, defaulting to `"oidc:"` and blocking `system:` / `divergedev:`), rejected `diverge_token` cookies and Macaroon capability tokens on `TunnelService/Tunnel`, bounded tunnel lifetimes with periodic 5m SAR re-checks (`CLOSE_CODE_AUTH_EXPIRED`), wired `StreamLimiter` and `AuditLogger`, returned deep-copied `TokenCache` entries, and added optional `--tunnel-proxy-auth-token` (`X-Diverge-Proxy-Token`) verification on `:8081`.
- **Unified Preview Resolution & Tunnel Listing (`internal/server/tunnel_resolve.go`, `internal/server/streaming/informer.go`, `internal/server/metrics.go`) (#353)**: Added `TunnelDirectory`, ConnectRPC `PreviewResolverService.ResolvePreview` (`NO_SIDE_EFFECTS` HTTP/2 POST + GET on `:8081`) combining active local tunnels (tunnel-wins precedence) and ready `Environment` previews with immediate initial `InformerManager` sync, authenticated `TunnelService.ListTunnels` with per-namespace SAR, and Prometheus metrics (`diverge_server_tunnels_active`, `diverge_server_tunnel_requests_total`, `diverge_server_tunnel_request_duration_seconds`, `diverge_server_resolve_requests_total`).

#### 💻 Kubeconfig-Free `diverge tunnel` CLI, Direct IdP PKCE `diverge login` & Helm Updates (`#354`, `#355`)
- **Standalone `diverge tunnel` & `internal/tunnelclient` (`internal/cli/tunnel.go`, `internal/cli/tunnel_token.go`, `internal/cli/supervisor.go`, `internal/cli/dev.go`, `internal/tunnelclient/`) (#354)**: Added zero-kubeconfig `diverge tunnel` (`--json` NDJSON event stream, `--wait-ready`, `--meta`, `--force`, `--skip-k8s-service`) and `diverge tunnel list` backed by the Kubernetes-free `internal/tunnelclient` package, POSIX-split `singleflight` `--token-cmd` execution (blocking untrusted repo `.diverge.yaml` overrides), process-group-safe `Supervisor` child teardown, and hardened `dev.go` session/tunnel error handling.
- **Direct IdP OIDC PKCE Login (`internal/cli/login.go`, `internal/server/oidc_handler.go`, `internal/server/auth/oidc_provider.go`) (#355)**: Added RFC 8252 `diverge login` / `diverge login status` / `diverge login clear` with `/auth/config` discovery (`--oidc-cli-client-id`), dual-audience `OIDCProvider` JWT verification, file-locked OAuth2 refresh with rotated-grant preservation (`PendingIDToken`), `prompt=consent` for `offline_access`, and web OIDC cookie `SameSite=Lax` compatibility.
- **Helm Chart Updates (`charts/diverge/`) (#354, `#355`)**: Added `server.service.appProtocol` (`kubernetes.io/h2c`), opt-in `diverge-tunnel-proxy` `:8081` Service (`app.kubernetes.io/component: tunnel-proxy`), `/readyz` readiness probe, `512Mi` memory limit with dynamic `GOMEMLIMIT`, `server.rbac.oidcTunnelGroups` RBAC templates, `server.auth.oidc.{cliClientId,usernamePrefix,groupsPrefix}` quoting, and `replicaCount > 1` safety `fail` guards.

#### 📦 Standalone `api/gen` Go Submodule & CI Hardening (`#356`, `#357`, `#359`)
- **Zero-Kubernetes Proto Module (`api/gen/go.mod`, `.github/workflows/release.yml`, `ci/proto_module_test.go`) (#356, `#359`)**: Extracted `github.com/divergedev/diverge/api/gen` into an independent Go submodule free of `k8s.io/*` / `controller-runtime` / `grpc` dependencies, pinned the published submodule in root `go.mod` without `replace` directives so `go install github.com/divergedev/diverge/cmd/diverge@latest` succeeds, and added automated `api/gen/vX.Y.Z` release tagging.
- **CI & CLI Polish (`internal/cli/preview_compose.go`, `docs/`) (#357)**: Hardened `diverge preview leave` error propagation and git test isolation.

---

## [v0.29.0] - 2026-11-23

### 🚀 Highlights & New Features

#### 🔗 Turnkey Multi-MR `PreviewGroup` Composition Across All Surfaces (`#349`)
- **Shared Composition Engine & Concurrency Guards (`internal/previewgroup/compose.go`, `internal/controller/previewgroup_controller.go`, `internal/controller/previewgroup_groupdb.go`, `internal/controller/atlas_runner.go`, `internal/controller/environment_provisioner.go`, `internal/controller/environment_teardown.go`) (#349)**: Added atomic `Join` / `Leave` / `SyncMemberEnvironment` / `DetachMemberByPR` primitives tracked via `divergedev.com/group-members` and `divergedev.com/composed: "true"`, supporting deterministic `NormalizeGroupName` slugs (with 8-char SHA-256 truncation over 63 chars), SCM provider + project collision guards (`--force` takeover), monotonic `EnvironmentResourceVersion` ordering, auto-delete on final active service departure with `UID` + `ResourceVersion` preconditions, source-bound standalone PR hibernation (`divergedev.com/attached-previewgroup`, `divergedev.com/group-hibernated`) gated on replacement readiness and preserving independent pauses, shared group-level database provisioning (CNPG cross-namespace `<svc>.<anchorNS>.svc` DNS rewrite, Neon CoW, durable group migration digests, child draining before disabling shared DB, and Atlas/DSN Secret cleanup), and `divergedev.com/ttl-renewed-at` TTL anchoring.
- **CLI & Turnkey CI/CD Templates (`internal/cli/preview_compose.go`, `internal/cli/preview.go`, `action.yml`, `scripts/ci-preview.sh`, `templates/preview/template.yml`, `ci/gitlab/.gitlab-ci-component.yml`) (#349)**: Added `diverge preview join` (`--service`, `--from-env`, `--db-mode`, `--cluster`, `--cluster-secret`, `--force`, `--prune-mr`, `--dry-run`) and `diverge preview leave` (`--service`, `--from-env`, `--mr`, `--project`), plus opt-in `group` / `diverge_group` inputs on the GitHub Action and GitLab CI component to join shared branch-slug `PreviewGroup`s across repos, read back effective routing headers post-join, prune reverted services, and detach only the closing PR/MR on teardown.
- **PR/MR Slash Commands & Automatic Webhook Sync (`internal/webhook/commands_group.go`, `internal/webhook/commands.go`, `internal/webhook/github.go`, `internal/webhook/gitlab.go`, `internal/webhook/gitlab_previewgroup.go`, `internal/webhook/dedup.go`, `internal/notifier/previewgroup_notifier.go`) (#349)**: Added `/diverge group <name> [--db-mode <mode>]` (`join`) and `/diverge ungroup [name]` (`leave`) slash commands, automatic image sync to joined `PreviewGroup`s on PR/MR commit pushes, automatic per-MR detachment on PR/MR close/merge or `/diverge teardown`, 5xx webhook delivery dedup release for retries, and comment-source tracking across promoted MRs.
- **ConnectRPC RBAC Hardening & MCP Compose Tools (`internal/server/previewgroup.go`, `internal/server/authz.go`, `internal/cli/mcp_previewgroup.go`, `internal/cli/mcp.go`) (#349)**: Added `diverge_join_preview_group` and `diverge_leave_preview_group` (gated behind `--allow-destructive` for leave) MCP tools, `If-Match` optimistic concurrency on `DeletePreviewGroup`, CRD `TopologyOverrides` preservation on `UpdatePreviewGroup`, per-service-namespace `environments` SAR authorization (blocking cross-namespace TTL/member spoofing and Macaroon escape), duplicate `group-members` validation, cursor-based (`after:<name>`) filtered list pagination, and `DELETED` watch events when a group leaves a watched namespace.
- **Web Dashboard Composer & Detach UX (`web/src/components/ComposePreviewGroupModal.tsx`, `web/src/pages/PreviewGroups.tsx`, `web/src/pages/PreviewGroupDetail.tsx`, `web/src/lib/previewgroup.ts`, `web/src/api/queries.ts`, `web/src/hooks/useWatch.ts`) (#349)**: Added the **Compose Preview Group** and **Join Services** interactive modal (multi-page standalone Environment picker, custom/baseline rows, shared DB policy selector, ownership/stale-revision checks, and conflict-retry merge), per-service **Detach** with `If-Match` final-service delete confirmation and source promotion, transient poll-error resilience, and native `<dialog>` focus restoration.

---

## [v0.28.0] - 2026-11-20

### 🚀 Highlights & New Features

#### 🌍 Multi-Cluster Federation Phase 2: Config, CLI, CI, Argo & Dashboard (`#347`)
- **`.diverge.yaml` `deploy.cluster_ref` & Generated Schemas (`api/proto/diverge/v1alpha1/config.proto`, `internal/config/`, `schemas/diverge.schema.json`, `internal/cli/schema/diverge-config.schema.json`, `Makefile`) (#347)**: Added `deploy.cluster_ref` (`name`, `kubeconfig_secret_name`, `kubeconfig_secret_key`) with partial environment/label override validation (`ValidatePartial`), secret-free `local` default normalization when merging remote overrides, and synchronized Protobuf, JSON Schema (`make schemas`), and Helm CRD (`make manifests`) artifacts.
- **Federated CLI, GitHub Action & GitLab CI Component (`internal/cli/`, `action.yml`, `scripts/ci-preview.sh`, `templates/preview/template.yml`, `ci/gitlab/.gitlab-ci-component.yml`) (#347)**: Added `--cluster` and `--cluster-secret` to `diverge create` and `diverge preview create` (plus `-c, --config` on `diverge preview create`), dynamic `CLUSTER` columns/metadata in `diverge list`, `diverge top`, and `diverge preview status`, and `cluster` / `cluster-secret` (`diverge_cluster` / `diverge_cluster_secret`) CI inputs with effective `PreviewGroup` target-cluster `$GITHUB_STEP_SUMMARY` reporting.
- **Argo CD, Argo Rollouts, `diverge doctor` (`DIV-111`) & Web Dashboard UX (`internal/argocd/`, `internal/deployer/argorollouts.go`, `pkg/doctor/diagnostics.go`, `web/src/`) (#347)**: Routed remote `ArgoCD` `Application`s by logical spoke `destination.name`, extended `ArgoRolloutsDeployer` to reconcile spoke `Rollout`s and hub-credential-free remote `AnalysisTemplate` verification Jobs (`--base-url`, `--preview-url`, `--header-key`, `--header-value`, `--skip-doctor`), added `DIV-111` spoke reachability and combined spoke + hub pod diagnostics to `diverge doctor`, and surfaced target-cluster inputs and badges across `CreateEnvironmentModal`, `EnvironmentTable`, `EnvironmentDetail`, and `PreviewGroupDetail`.

#### 🐘 Neon Serverless Postgres Copy-on-Write (CoW) Branching Provider (`#347`)
- **Instant CoW Branch Lifecycle & Dual Pooled/Direct Endpoints (`internal/database/neon/`, `internal/controller/environment_provisioner.go`, `internal/deployer/fetcher_serviceconfig.go`, `cmd/controller/main.go`) (#347)**: Added the `neon` database provider (`--database-provider=neon`, `spec.database.mode: neon`, or `divergedev.com/database-provider: neon`) provisioning deterministic `diverge-<env>-<8hex>` CoW branches via the Neon REST API v2, writing pooled `DATABASE_URL` and unpooled `DATABASE_URL_DIRECT` endpoints (falling back to the pooled URI when unpooled lookup fails) into `diverge-db-env-<env>`, requeueing every `3s` on `init` or `423 Locked` branch states, enforcing HTTPS + dial-time SSRF validation, requiring a Secret-scoped `apiKey` whenever `connectionRef` overrides `baseUrl`, and isolating hub Neon API Secrets from preview workloads even when `spec.database.mode` is `shared`.

#### 📈 MCP Historical FinOps Parity (`#347`)
- **Historical Ledger Parameters on `diverge_get_cost_summary` (`internal/cli/mcp_cost.go`, `internal/cli/mcp_tools.go`, `docs/guides/mcp-server.md`) (#347)**: Exposed `include_historical` and `window_days` (`1`–`30`, with `0` defaulting to `30`) on `diverge_get_cost_summary` (`diverge mcp` stdio and `diverge-server /mcp`), applying positive `top_limit` (`0` = unlimited) truncation consistently across both `TopConsumers` and `HistoricalConsumers`.

---

## [v0.27.0] - 2026-11-18

### 🚀 Highlights & New Features

#### 🌍 Multi-Cluster Preview Federation (`spec.deploy.clusterRef` & `PreviewGroupSpec.ClusterRef`) (`#345`)
- **Hub-and-Spoke Client Manager & SSRF-Hardened Kubeconfig Validation (`internal/multicluster/manager.go`, `api/v1alpha1/`) (#345)**: Added `ClusterTargetRef` (`name` + same-namespace `kubeconfigSecretRef`, defaulting to key `kubeconfig` then `value`) on `Environment.spec.deploy.clusterRef`, `PreviewGroup.spec.clusterRef`, and `PreviewGroup.spec.services[].clusterRef`, with immutable write-ahead `status.targetCluster` pinning, admission webhook immutability checks (including deleting resources and `"local"` sentinel reservation), SHA-256 cached spoke clients, HTTPS enforcement, dial-time private/loopback/link-local SSRF blocking, `HTTP_PROXY`/`HTTPS_PROXY` bypass prevention, and exec/auth-provider plugin rejection.
- **Federated Workload, Routing, Database & `StreamLogs` Execution (`internal/deployer/`, `internal/routing/`, `internal/database/cnpg/`, `internal/controller/`, `internal/server/`, `charts/diverge/`) (#345)**: Extended `DirectDeployer` (fetching source `ConfigMap` manifests from the hub while deploying workloads and ownership-verified 15-kind teardowns on the target spoke), `KEDAHTTPScaledObjectDeployer`, `GatewayRouter`, `IstioRouter`, `CNPGDatabaseProvider`, in-cluster `configmap` feature flags, migration/post-deploy hooks (with `divergedev.com/force-teardown: "true"` escape hatch), and `diverge-server` `StreamLogs` (`server.rbac.multiClusterSecrets` / `server.rbac.multiClusterSecretNames`, denying Macaroon spoke log access) to operate seamlessly across federated spoke clusters.

#### 📈 Historical FinOps Ledger & 7d / 30d Trend Analytics (`#345`)
- **30-Day Per-Namespace FinOps Teardown Ledger (`internal/finops/ledger.go`, `internal/finops/summary.go`, `internal/metrics/cost.go`, `internal/controller/environment_teardown.go`) (#345)**: Snapshots torn-down `Environment` lifetime, active vs. hibernated hours, accrued spend, hibernation savings, and causal `DeltaIntervals` `PreviewGroup` delta-routing savings into per-namespace `diverge-finops-ledger` `ConfigMap`s (`records.json`, 30-day retention, 500-entry cap, UID deduplication, `BillableEndAt` capping, and explicit `0` rate-card preservation).
- **Historical `diverge cost` Flags & `/analytics` Daily Trend Chart (`internal/cli/cost.go`, `api/proto/diverge/v1alpha1/cluster.proto`, `web/src/pages/CostAnalytics.tsx`) (#345)**: Added `include_historical` and `window_days` to `ClusterService.GetCostSummary`, `--history` and `--window-days` (`1`–`30`, with `0` defaulting to `30`) to `diverge cost`, and interactive `7d` / `30d` daily spend & savings trend bars plus Active + Closed consumer toggles in the Web Dashboard.

#### 🕸️ Istio Ambient + Waypoint East-West GAMMA E2E Conformance (`#345`)
- **Ambient `ztunnel` + Waypoint L7 GAMMA Conformance (`test/e2e/setup_istio.sh`, `test/e2e/istio_test.go`, `.github/workflows/e2e-istio.yml`) (#345)**: Upgraded the Istio E2E conformance suite to run Istio `ambient` profile (`istio.io/dataplane-mode=ambient` + `istioctl waypoint apply --enroll-namespace`), validating north-south Gateway header routing, east-west GAMMA pod-to-pod `X-Preview-Env` propagation through the L7 waypoint proxy, and clean route teardown without unauthorized hub informer cache waits.
- **Container Builder Security Upgrade (`Dockerfile`, `Dockerfile.agent-runner`) (#346)**: Upgraded multi-arch Go builder images to `golang:1.26.11` (`sha256:4165ee6bf3b7811fd7b40373290405c83d0167dcb87ee5f29c427cdcef45ff8f`) to remediate Go `stdlib` `CVE-2026-97054`.

---

## [v0.26.0] - 2026-11-16

### 🚀 Highlights & New Features

#### 💰 FinOps Phase 2: `diverge cost` CLI, MCP Tool, OpenCost Enrichment & Budget Alerts (`#343`, `#344`)
- **`diverge cost` CLI & Chargeback Export (`internal/cli/cost.go`, `internal/finops/summary.go`) (#343, #344)**: Added `diverge cost` (`--namespace` / `-n`, `--all-namespaces` / `-A`, `--output table|json|csv`, `--top`, `--opencost-url`, `--fail-on-budget-warning`) supporting both `diverge-server` ConnectRPC (`DIVERGE_SERVER_URL` / `--server-url`, requiring no local kubeconfig) and direct Kubernetes API execution, with RFC 4180 CSV chargeback export and CI budget-gate exit codes.
- **MCP `diverge_get_cost_summary` Tool (`internal/cli/mcp_cost.go`) (#343)**: Exposed `ClusterService.GetCostSummary` over MCP (`diverge mcp` stdio and `diverge-server /mcp`) with `namespace`, `top_limit`, and `output` (`markdown` | `json`) parameters, working automatically with scoped `diverge_get_cost_summary` Macaroon capability tokens.
- **Live OpenCost / Kubecost Allocation Enrichment (`internal/finops/opencost.go`, `api/proto/diverge/v1alpha1/cluster.proto`) (#343, #344)**: Added optional live allocation queries (`DIVERGE_OPENCOST_URL` / `--opencost-url` / Helm `finops.openCostUrl`, `window=1h`, `aggregate=namespace,label:divergedev.com/environment`) to enrich active preview hourly burn and CPU/RAM usage with live OpenCost allocation estimates (on-demand list pricing) while falling back per-environment to `CostRateCard` estimates (`cost_source` and `opencost_enabled`).
- **Automated Slack / HTTP Namespace Budget Webhook Alerts (`internal/finops/alerter.go`, `internal/controller/environment_reconciler.go`) (#343)**: Added deduplicated warning (`>=80%` default or custom `divergedev.com/budget-alert-threshold`) and critical (`>=100%`) budget webhook notifications (`DIVERGE_BUDGET_WEBHOOK_URL` or per-namespace Secret `divergedev.com/budget-alert-secret` in the target namespace, cooldown via `DIVERGE_BUDGET_ALERT_COOLDOWN`) with SSRF validation (`AllowPrivateTargets`) and Prometheus counter `diverge_finops_budget_alerts_total`.
- **Web Dashboard `/analytics` Chargeback Export & Attribution Upgrade (`web/src/pages/CostAnalytics.tsx`, `web/src/lib/finops.ts`) (#344)**: Added 1-click **Export CSV** (with formula-injection protection) and **Export JSON** toolbar actions, inline **OpenCost Live** / **Rate-Card Estimate** and per-row `Live` attribution badges, dynamic per-namespace `alert_threshold_percent` progress-bar coloring (`warn @ X%`), High Contrast (`forced-colors`) focus-ring fallbacks, and accessible `/analytics` + `/usage` routing.

#### 🌐 Gateway API Routing & Multi-Mesh E2E Conformance (`#344`)
- **Standalone `ServiceConfig` Routing & Default Gateway Fallback (`internal/routing/gateway.go`) (#344)**: Updated `GatewayRouter` to provision preview `HTTPRoute`s, GAMMA mesh `HTTPRoute`s, and cross-namespace `ReferenceGrant`s when `spec.serviceConfig.serviceName` is set without `spec.deploy.changedServices`, and to fall back to `default/<gatewayName>` when `<env.Namespace>/<gatewayName>` is `NotFound`.
- **Istio, Linkerd & Cilium Conformance Suites (`test/e2e/`, `.github/workflows/e2e-*.yml`) (#344)**: Restored all three nightly service-mesh E2E conformance workflows with SHA-pinned GitHub Actions, Gateway API experimental CRDs, Linkerd `edge-26.11.2` ECDSA P-256 trust anchors, Cilium Kind `kubeProxyMode: none` host-network Gateway routing, and `gateway,istio` composite routing verification.

---

## [v0.25.0] - 2026-11-13

### 🚀 Highlights & New Features

#### 💰 FinOps Cost Attribution, Hibernation Savings & Usage Analytics (`#341`)
- **Configurable Preview Cost Engine & Hibernation Transition Tracking (`internal/metrics/cost.go`, `internal/controller/`, `internal/server/environment.go`) (#341)**: Added `CostRateCard` (`DIVERGE_COST_VCPU_HOUR_USD`, `DIVERGE_COST_MEMORY_GIB_HOUR_USD`, `DIVERGE_COST_DB_SCHEMA_HOUR_USD`, `DIVERGE_COST_DB_DEDICATED_HOUR_USD`, honoring explicit `0` overrides and rejecting `NaN`/`Inf`/negative values), multi-service preview attribution, sleep/wake transition tracking (`divergedev.com/hibernated-at` and `divergedev.com/hibernated-seconds`), isolated database burn retention during workload hibernation, and terminal spend preservation (`divergedev.com/terminated-at`).
- **Prometheus FinOps & Lifecycle Telemetry (`internal/metrics/cost.go`, `internal/controller/environment_finalizer.go`) (#341)**: Added `diverge_environment_hibernation_savings_hourly_usd`, `diverge_environment_cpu_cores_requested`, `diverge_environment_memory_gib_requested`, and `diverge_environment_lifetime_seconds` alongside `diverge_environment_estimated_hourly_cost_usd`.
- **ConnectRPC `ClusterService.GetCostSummary` & Scoped Macaroon Authorization (`api/proto/diverge/v1alpha1/cluster.proto`, `internal/server/cost_analytics.go`, `internal/server/authz.go`) (#341)**: Added `ClusterService.GetCostSummary` (authorized via dedicated `AuthorizeCostSummary` for the `diverge_get_cost_summary` Macaroon capability without granting `Environment` list/watch access) returning fleet hourly burn, monthly run-rate, hibernation savings, `PreviewGroup`-deduplicated delta-routing savings, active service-hours, `AgentTask` LLM spend, per-namespace quota utilization (including `divergedev.com/max-cnpg-clusters`), per-service footprint, and per-PR/branch top consumers with TTL warnings.
- **Web Dashboard Cost & Usage Analytics (`/analytics`) (`web/src/pages/CostAnalytics.tsx`, `web/src/pages/EnvironmentDetail.tsx`, `web/src/pages/EnvironmentList.tsx`, `web/src/lib/finops.ts`) (#341)**: Added a first-class **Cost & Usage Analytics** page (`/analytics`) with namespace scope filtering, native `<progress>` quota utilization meters, accessible sortable PR consumer tables with View Transitions, hibernation savings badges, and namespace budget / TTL lifecycle warnings across the Environment list and detail views.

---

## [v0.24.0] - 2026-11-11

### 🚀 Highlights & New Features

#### ☸️ Helm Chart Operator Customization & Native Notifier Config
- **Native Notifier Token & Base URL Configuration (`charts/diverge/templates/deployment.yaml`, `charts/diverge/values.yaml`) (#336, #338)**: Added `notifier.baseUrl` and `notifier.tokenSecretRef` to Helm chart values, wiring them to `DIVERGE_NOTIFIER_BASE_URL` and `DIVERGE_NOTIFIER_TOKEN` environment variables on the controller deployment.
- **Operator `extraArgs` & `extraEnv` Support (`charts/diverge/templates/deployment.yaml`, `charts/diverge/values.yaml`) (#336)**: Enabled configuring arbitrary command-line arguments and environment variables (such as flags, proxies, or secret references) directly on the controller container via Helm values without requiring custom manifests or manual patches.

#### 🪝 Webhook Image Repository Overrides & Auto-Discovery
- **Per-Project Preview Image Repository in `.diverge.yaml` (`internal/deployer/config.go`, `internal/deployer/config_test.go`) (#335, #338)**: Added `image.repository` field support to repository-level `.diverge.yaml` manifests, allowing repositories using alternate container registries (e.g., self-hosted Harbor, GitLab Container Registry, or custom AWS ECR / GCP Artifact Registry paths) to override the webhook's global `--image-repo` default while preserving and validating safe OCI repository naming conventions.
- **Automatic Non-Diverge Repository Skipping under ServiceConfig (`internal/webhook/config_fetcher_github.go`, `internal/webhook/config_fetcher_gitlab.go`) (#337, #338)**: In `serviceconfig` webhook mode, repositories without a `.diverge.yaml` configuration file are now cleanly skipped with an informational log rather than triggering preview deployments or throwing configuration errors, preventing unconfigured repositories from scheduling unnecessary preview workloads.

#### 🔔 Notifier Base URL Decoupling & Provider Resilience
- **Decoupled Notifier Base URL (`DIVERGE_NOTIFIER_BASE_URL`) (`cmd/controller/main.go`, `internal/notifier/`, `internal/testing/`) (#338)**: Separated SCM notifier API endpoints from the application replay baseline (`DIVERGE_BASE_URL`) by introducing `DIVERGE_NOTIFIER_BASE_URL` with structured fallback to `--gitlab-url`, `GITLAB_API_URL`, and `GITHUB_API_URL`. This ensures replay traffic probes target application services while status comments and PR notifications reach self-hosted GitLab/GitHub Enterprise instances without credential leakage.

---

## [v0.23.0] - 2026-11-10

### 🚀 Highlights & New Features

#### 🔗 Stateful Multi-Step Trace Chaining (`extract` & `{{var}}`) & Sequential Replay
- **Per-Environment Variable Extraction & Interpolation (`pkg/replay/chaining.go`, `pkg/replay/runner.go`, `pkg/replay/trace.go`) (#333)**: Trace entries now support `extract` rules (`$.nested.items[0].id`, `$header.<Name>` / `header:<Name>`, `$status`) and `{{var}}` template interpolation across subsequent request paths, headers, and bodies. `Runner.Run` maintains isolated `baseVars` and `prevVars` stores per environment so multi-step CRUD workflows (`POST /orders` → `GET /orders/{{order_id}}`) replay deterministically even when baseline and preview generate divergent dynamic IDs or tokens, while automatically switching to sequential execution whenever chaining is detected or `--sequential` is enabled.
- **Header-Extracted Credential Masking in Reports (`pkg/replay/runner.go`) (#333, #334)**: Values extracted via response header selectors (`$header.<Name>` / `header:<Name>`) are automatically masked with `[REDACTED]` in `EntryResult.ExtractedVars` (normalizing surrounding whitespace on inline `extract` keys) before rendering CLI tables, Markdown summaries, JSON outputs, Web Dashboard badges, or self-healing `AgentTask` objectives, while preserving the real unmasked values inside `chainStore` for subsequent chained requests. Note that masking applies to `EntryResult.ExtractedVars` and does not mask values interpolated into `EntryResult.Path`, which could otherwise expose credentials in reports — avoid placing credentials in URL paths.
- **CLI, MCP, Server & Web Dashboard Integration (`internal/cli/replay.go`, `internal/cli/mcp_replay.go`, `internal/server/verify_replay.go`, `web/src/components/VerifyReplayTab.tsx`) (#333)**: Added `--sequential` to `diverge replay`, `sequential` and `extract` schema fields to the `diverge_replay` MCP tool, `sequential` to `POST /api/v1/environments/replay`, and extracted variable badges to CLI/Markdown reports and the Web Dashboard.

#### 🎙️ Auto-Chain Traffic Recording (`diverge record --auto-chain`) & Listener `h2c` / Trailer Forwarding
- **Automatic CRUD ID Chaining (`pkg/replay/sanitize.go`, `internal/cli/record.go`) (#333)**: Added `--auto-chain` to `diverge record` (`RecorderProxy.AutoChain`) to inspect `2xx` `POST`/`PUT` JSON responses for top-level `id` or `uuid` fields (omitting `Accept-Encoding` on upstream requests so Go's `http.Transport` transparently decompresses gzipped responses), attach `extract` rules (`stepN_id: $.id` or `stepN_uuid: $.uuid`), and rewrite matching path segments in subsequent recorded requests (`/api/v1/carts/cart-123` → `/api/v1/carts/{{step1_id}}`).
- **Listener HTTP/2 Cleartext (`h2c`) & Upstream Trailer Forwarding (`pkg/replay/sanitize.go`, `internal/cli/record.go`) (#333)**: Added `NewRecorderServer` with `HTTP1` + `UnencryptedHTTP2` (`h2c`) support on incoming listener connections and upstream HTTP/2 trailer forwarding (`http.TrailerPrefix`) for REST, ConnectRPC, gRPC-Web, and request patterns (such as unary gRPC over `https://`) that close their send stream before awaiting a response. Upstream `http://` targets use HTTP/1.1 rather than cleartext `h2c` (so `h2c`-only backends are not covered), and because the recorder reads the complete request body before sending it upstream, bidirectional gRPC clients that wait for a response before closing their send stream can hang.
- **Fail-Closed Query Redaction & Template Preservation (`pkg/replay/sanitize.go`, `pkg/replay/property_test.go`) (#333)**: Hardened `redactRawQuerySegments` to fail closed on malformed `%`-escaped query keys whenever any query redaction rules are active (even when `--strip-auth=false`), preserved `{{var}}` placeholders in `SanitizeURLString`, and added `pgregory.net/rapid` property tests (`TestProperty_InterpolateAndExtractRoundTrip`).

---

## [v0.22.0] - 2026-11-09

### 🚀 Highlights & New Features

#### 🎙️ Traffic Recording Proxy (`diverge record`) & Deep Trace Sanitization (`diverge replay sanitize`)
- **Live Reverse-Proxy Traffic Recorder (`pkg/replay/sanitize.go`, `internal/cli/record.go`) (#331)**: Added `diverge record [env-name] --target <upstream-url> --output <trace.jsonl>` (`--listen`, `--max-requests`, `--duration`, `--strip-auth`, `--strip-header`, `--redact-query`, `--redact-body-field`) to proxy live HTTP, ConnectRPC, gRPC-Web, and binary Protobuf-over-HTTP traffic (preserving upstream `3xx` redirects and injecting preview routing headers when targeting `<env-name>`) while writing deterministic `.jsonl` traces with default auth header/token stripping and opt-in `--redact-body-field` JSON body scrubbing.
- **Standalone Trace Sanitizer & Query/Body Redaction (`pkg/replay/sanitize.go`, `pkg/replay/runner.go`, `internal/cli/replay.go`, `internal/cli/mcp_replay.go`) (#331)**: Added `diverge replay sanitize --from <trace.har|trace.jsonl> --output <clean.jsonl>`, URL userinfo and default auth query token stripping (`token`, `access_token`, `id_token`, `refresh_token`, `api_key`, `apikey`, `key`, `secret`, `client_secret`, `password`, `sig`, `signature`, `x-amz-signature`, `x-amz-security-token`, `x-goog-signature`, including fail-closed redaction of malformed `%`-escaped query keys when `--strip-auth` is enabled), custom query parameter redaction (`--redact-query` / `redact_query_params` across `&` and `;` separators), and recursive JSON request body field redaction (`--redact-body-field` / `redact_body_fields`).
- **Property-Based Sanitization Invariants (`pkg/replay/property_test.go`) (#331)**: Added `pgregory.net/rapid` property tests verifying URL userinfo/query redaction and recursive JSON body field scrubbing invariants.

#### 🤖 Closed-Loop Self-Healing (`--auto-fix` / `--fix` → `AgentTask`)
- **Automatic `AgentTask` Creation & Steering on Verification/Replay Failure (`internal/cli/replay.go`, `internal/cli/verify.go`, `internal/webhook/commands.go`, `action.yml`, `scripts/ci-preview.sh`) (#331)**: Added `--auto-fix` to `diverge verify` and `diverge replay`, `auto-fix: "true"` to the GitHub Action, `diverge_auto_fix: "true"` to the GitLab CI component, and `--fix` / `--auto-fix` to `/diverge verify` and `/diverge replay` PR/MR slash commands to automatically create or steer an autonomous `AgentTask` (`autofix-verify-<env>` / `autofix-replay-<env>`) seeded with the Markdown failure scorecard.

#### 🖥️ Web Dashboard **Verify & Replay** Tab & Control-Plane REST Endpoints
- **Server Verification & Replay API (`internal/server/verify_replay.go`, `cmd/server/main.go`) (#331)**: Added `POST /api/v1/environments/verify` and `POST /api/v1/environments/replay` on `diverge-server` with Kubernetes RBAC checks (`get`/`update` on `environments`, `create`/`update` on `agenttasks`), environment-scoped target/redirect host allowlisting (`status.url`, `spec.routing.externalUrl`, `DIVERGE_BASE_URL`, `DIVERGE_ALLOWED_HOSTS`), and optional `autoFix` `AgentTask` spawning.
- **Interactive Dashboard UI (`web/src/pages/VerifyReplayPage.tsx`, `web/src/api/queries.ts`) (#331)**: Added a first-class **Verify & Replay** page (`/verify-replay`) in the React Web Dashboard to run health/latency probes and `.jsonl`/`.har` contract replay with inline JSON/Protobuf diff tables and one-click self-healing `AgentTask` links.

#### 🦊 GitLab CI Component Parity & Subdomain-Routed Webhook Replay
- **Full GitLab CI Component Parity (`ci/gitlab/.gitlab-ci-component.yml`, `templates/preview/template.yml`) (#331)**: Added `diverge_verify`, `diverge_verify_path`, `diverge_verify_max_latency`, `diverge_replay_strip_auth` (`"true"` by default), `diverge_replay_redact_query`, `diverge_replay_redact_body_fields`, `diverge_replay_filter_hosts`, `diverge_replay_ignore_fields`, `diverge_replay_max_latency`, `diverge_replay_compare_values`, `diverge_replay_fail_on_extra_fields`, and `diverge_auto_fix` inputs to the GitLab CI component.
- **Subdomain-Routed `/diverge verify` & `/diverge replay` (`internal/webhook/commands.go`) (#331)**: Enabled `/diverge verify` and `/diverge replay` PR/MR slash commands for subdomain-routed preview environments when a baseline URL is configured via `spec.routing.externalUrl` or `DIVERGE_BASE_URL`.

---

## [v0.21.0] - 2026-11-08

### 🚀 Highlights & New Features

#### 🎯 Argo Rollouts Progressive Delivery Deployer (`--deploy-provider=argo-rollouts` / `argorollouts`)
- **Native `argoproj.io/v1alpha1` `Rollout` Deployer (`internal/deployer/argorollouts.go`, `internal/deployer/keda.go`, `cmd/controller/main.go`, `charts/diverge/`) (#329)**: Added `ArgoRolloutsDeployer` (`--deploy-provider=argo-rollouts` / `argorollouts`) to provision unstructured `argoproj.io/v1alpha1` `Rollout` resources alongside preview `Service`s (`<env>-<service>`), `ConfigMap`s, and `Secret`s using Server-Side Apply.
- **Background Canary `AnalysisTemplate` & KEDA `Rollout` ScaleTargetRef (#329)**: Supports `divergedev.com/rollout-analysis-template: <template-name>` (and automatic template generation via `divergedev.com/rollout-analysis: "true"`) to attach background canary `AnalysisTemplate` verification (`diverge verify` or `diverge replay`), maps `Rollout` `Paused` (`CanaryPause` / `AnalysisRun`) and `Degraded` phases into `DeploymentStatus`, and automatically targets `argoproj.io/v1alpha1` `Rollout` in `KEDAHTTPScaledObjectDeployer` when wrapping `ArgoRolloutsDeployer`.

#### 🛡️ Replay Trace Sanitization, Host Filtering & Property-Based Testing
- **Trace Host Filtering & Credential Sanitization (`pkg/replay/runner.go`, `internal/cli/replay.go`, `internal/cli/mcp_replay.go`, `internal/cli/mcp_tools.go`) (#329)**: Added `--filter-host` (exact and `*.domain` wildcard matching), `--strip-header`, and `--strip-auth` (`Authorization`, `Proxy-Authorization`, `Cookie`, `X-Api-Key`) to `diverge replay` and `diverge_replay`, plus automatic removal of `diverge_env` sticky-routing cookies from both baseline and preview requests so multi-cookie headers preserve non-routing cookies without contaminating baseline responses.
- **Property-Based Testing (`pkg/replay/property_test.go`) (#329)**: Added `pgregory.net/rapid` property-based tests verifying `ComparePayloads`, `stripDivergeCookie`, `stripDivergeBaggage`, and `percentileInt64` invariants.

#### ⚙️ First-Class `diverge replay` in GitHub Actions & GitLab CI Component
- **Composite GitHub Action & GitLab CI Replay Support (`action.yml`, `scripts/ci-preview.sh`, `ci/gitlab/.gitlab-ci-component.yml`, `templates/preview/template.yml`) (#329)**: Added `action: replay` and post-deploy `replay: "true"` inputs (`replay-from`, `replay-max-latency`, `replay-compare-values`, `replay-fail-on-extra-fields`, `replay-ignore-fields`, `replay-filter-hosts`, `replay-strip-auth`, `replay-proto-descriptor`, `replay-proto-message`) to the GitHub Action and `diverge_replay_from` to the GitLab CI component.

#### 💬 Interactive `/diverge verify` & `/diverge replay` PR/MR Slash Commands
- **PR/MR Verification & Replay Slash Commands (`internal/webhook/commands.go`) (#329)**: Added `/diverge verify [path]` and `/diverge replay [path ...]` slash commands for GitHub Pull Requests and GitLab Merge Requests, running Kubernetes workload `doctor` diagnostics, routed HTTP readiness checks, and baseline-vs-preview JSON/Protobuf contract replay directly from PR/MR comments and posting a Markdown scorecard reply.
- **Upgrade Note — Fail-Closed GitLab Slash-Command Authorization (`internal/webhook/gitlab.go`, `cmd/controller/main.go`, `charts/diverge/`) (#330)**: GitLab `Note Hook` MR slash commands now require an explicit allowlist of immutable numeric GitLab user IDs configured via `webhook.gitlabAllowedUsers` in the Helm chart, `--gitlab-allowed-users`, or `DIVERGE_GITLAB_ALLOWED_USERS`. Upgrading with the empty default disables GitLab MR slash-command execution (returning HTTP 200 without feedback); configure authorized numeric GitLab user IDs before upgrading.

---

## [v0.20.0] - 2026-11-05

### 🚀 Highlights & New Features

#### 🔁 Deterministic Traffic Replay & Protobuf/ConnectRPC/JSON Contract Diffing (`diverge replay` & `diverge_replay`)
- **Multi-Protocol Replay Engine (`pkg/replay/`, `internal/cli/replay.go`, `internal/cli/mcp_replay.go`) (#327)**: Added `diverge replay <env-name> --from <trace.jsonl|trace.har|trace.json>` and the `diverge_replay` MCP tool to replay recorded HTTP, ConnectRPC (`application/connect+proto`, `application/connect+json`), gRPC (`application/grpc`, `application/grpc+proto`), and gRPC-Web (`application/grpc-web+proto`, `application/grpc-web+json`) request traces against baseline and preview environments.
- **Schema-Less Wire & Descriptor-Backed Protobuf Diffing (`pkg/replay/diff.go`) (#327)**: Compares binary Protobuf responses directly at the wire level (`protowire` varint, fixed32/64, length-delimited nested messages, and repeated message element boundaries) without requiring `.proto` files, or resolves human-readable field paths (`dynamicpb`) and map keys when `--proto-descriptor <file.binpb>` and `--proto-message` are provided. Unwraps 5-byte gRPC / Connect streaming / gRPC-Web envelopes and compares HTTP/2 `Grpc-Status` trailers and Connect end-of-stream error frames.
- **JSON Structural Contract Diffing & SSRF-Hardened Transport (`pkg/replay/diff.go`, `pkg/replay/runner.go`) (#327)**: Detects missing fields, type mismatches, array element schema regressions, and trailing JSON stream tokens, while enforcing dial-time SSRF validation (`secureHTTPClient`), redirect target validation, and baseline routing header / W3C `baggage` (`diverge.env`) sanitization.

#### 🤖 Automated Draft PR / MR Creation & `status.prURL` Reporting for `AgentTask` Sandboxes
- **Automated GitHub PR & GitLab MR Creation (`internal/agentrunner/`, `internal/sandbox/`) (#326)**: `diverge-agent-runner` now automatically opens a Draft (or Ready-for-Review) GitHub Pull Request or GitLab Merge Request after committing and pushing an `AgentTask`'s working branch when an SCM token (`divergedev.com/scm-secret` or `DIVERGE_SCM_TOKEN` / `GH_TOKEN` / `GITHUB_TOKEN` / `GITLAB_TOKEN`) is mounted.
- **`AgentTaskStatus.PRURL` Reporting & Dashboard Deep-Links (`api/v1alpha1/agenttask_types.go`, `internal/server/llm_meter.go`, `web/src/pages/AgentTaskDetail.tsx`) (#326)**: Reports `prUrl` via `POST /api/v1/agenttask/meter`, persists `status.prURL` on the `AgentTask` CR, and surfaces an **Open PR** button and status badge in the Web Dashboard and `diverge task status`.

---

## [v0.19.0] - 2026-11-04

### 🚀 Highlights & New Features

#### 🤖 `AgentTask` Production Readiness, `.diverge/agent.yaml` & `diverge task` CLI
- **Spec-Driven Agent Task CLI (`internal/cli/task*.go`) (#322)**: Added `diverge task init` (scaffolding `.diverge/agent.yaml`), `diverge task create`, `status`, `list`, `logs`, `guide`, `pause`, `resume` (with additive `--budget +15.00` and `--tokens` bumps), and `delete`.
- **Idempotent LLM Metering & Live Steering (`internal/server/llm_meter.go`, `api/v1alpha1/agenttask_types.go`) (#322)**: Added `requestId` deduplication via a bounded 32-entry ring buffer (`status.lastMeterRequestIds`) on `AgentTaskStatus`, `iteration` / `maxIterations` enforcement, wildcard model capability matching (`MatchesAllowedModel`), and live `guidance` + `previewUrl` delivery in `POST /api/v1/agenttask/meter` responses (plus Python `diverge-sdk` and Node.js `@divergedev/sdk` updates).
- **Sandbox Suspension & Linked Preview Hibernation (`internal/controller/agenttask_controller.go`, `internal/sandbox/`) (#322)**: Added `AgentTaskPhasePausing`, `SandboxSuspender` (`spec.operatingMode: Suspended` on `SandboxClaim` or pod scale-down), automatic hibernation of linked preview `Environment`s (`divergedev.com/hibernated: "true"`) on pause, and automatic wake-up + volume-projected Macaroon token rotation on resume.
- **In-Cluster HTTP Port `8080`, `google/ax` Integration & `agent-runner` Release Publishing (`charts/diverge/`, `Dockerfile.agent-runner`, `.github/workflows/release.yml`, `internal/agentrunner/`) (#322)**: Exposed in-cluster HTTP port `8080` (`http-compat`) on `diverge-server`, wired `DIVERGE_MCP_URL` and `DIVERGE_METER_URL` into sandbox pods, packaged `diverge-agent-runner` (`ghcr.io/divergedev/agent-runner`) with `google/ax` workspace and MCP wiring, and added multi-arch (`linux/amd64`, `linux/arm64`) publishing, Cosign signing, and per-platform SPDX SBOM attachment for `ghcr.io/divergedev/agent-runner` in the release pipeline.
- **`PreviewGroup` Diagnostics, Multi-Service `diverge verify`, Docs Schema Validation & Security Hardening (`pkg/doctor/`, `internal/cli/verify.go`, `internal/cli/validate_test.go`, `docs/`, `Dockerfile`) (#323, #324)**: Extended `diverge doctor` and `diverge verify` to inspect child `Environment`s, pods, and all exposed service URLs belonging to a `PreviewGroup`, added automated JSON Schema validation across all `.diverge.yaml` blocks in `README.md` and `docs/`, and upgraded builder images (`golang:1.26.10`) and `github.com/go-jose/go-jose/v4` (`v4.1.6`) to resolve `CVE-2026-111943` and `CVE-2026-116587`.

---

## [v0.18.0] - 2026-10-17

### 🚀 Highlights & New Features

#### 🗄️ PostgreSQL Schema Foreign-Key, Sequence & View Cloning
- **Topological FK & View Cloning (`internal/database/schemaprovider/schema.go`) (#320)**: Upgraded `schema` database seeding (`seedSource: public` or `schema:<name>`) to clone foreign-key constraints (`pg_constraint`), synchronize `SERIAL` / `IDENTITY` sequence values (`setval`), and recreate non-materialized views (`pg_views`) with schema-qualified references rewrite in topological order.

#### 🪣 S3 / GCS / MinIO Object Storage Key-Prefix Isolation
- **Object Storage Async Provisioner (`internal/async/storage.go`) (#320)**: Added `s3`, `gcs`, and `minio` protocols to `AsyncRouteSpec`, provisioning deterministic per-preview object storage prefixes (`DIVERGE_STORAGE_PREFIX=preview/<env>/`) and optional S3-compatible prefix cleanup on teardown.
- **Cross-Language SDK Helpers (#320)**: Added `ResolveStorageKey` (Go `pkg/sdk/http`), `resolveStorageKey` (Node.js `@divergedev/sdk`), and `resolve_storage_key` (Python `diverge-sdk`).

#### 🌐 Gateway API `parentRef` Auto-Discovery & Wildcard TLS / ExternalDNS Polish
- **Gateway Auto-Discovery & Annotations (`internal/routing/gateway.go`, `charts/diverge/`) (#320)**: Auto-discovers `Gateway` resources when `parentRef` is omitted (`divergedev.com/default-gateway` or single namespace `Gateway`), propagates `external-dns.alpha.kubernetes.io/hostname` and `divergedev.com/tls-secret` annotations onto `HTTPRoute`s and `GRPCRoute`s, and adds `gateway.tls` + `gateway.externalDns` Helm values.

#### ✅ `diverge verify` Verification Suite, GitHub Step Summary & Stack Auto-Detection
- **`diverge verify` CLI & GitHub Actions Integration (`internal/cli/verify.go`, `action.yml`, `scripts/ci-preview.sh`) (#320)**: Unified preview verification CLI combining `doctor` workload checks, routed HTTP readiness probes, `--max-latency` SLO assertions, `--body-contains` checks, `--compare-baseline` parity checks, `--github-summary` (`$GITHUB_STEP_SUMMARY` Markdown scorecards), and `::error` workflow annotations.
- **Auto-Doctor on CI Timeout & Stack Auto-Detection (`scripts/ci-preview.sh`, `internal/cli/init.go`)**: Automatically runs `diverge doctor` when `kubectl wait` times out in CI, and auto-detects PostgreSQL, Redis/Valkey, S3/GCS/MinIO, Kafka, and Temporal dependencies during `diverge init --config`.

---

## [v0.17.0] - 2026-10-17

### 🚀 Highlights & New Features

#### 💬 Bidirectional SCM Bot Interaction & Runtime Steering
- **Interactive Agent Steering & PR/MR Feedback (#319)**: Added bidirectional GitHub PR and GitLab MR comment steering, runtime guidance injection for running `AgentTask` sandboxes, and interactive status updates.

#### 🛡️ Baseline Drift Detection, Redis/Valkey Isolation & FinOps Namespace Quotas
- **Baseline Drift Detection (`internal/controller/drift.go`) (#317)**: Computes deterministic SHA-256 fingerprints across baseline `Deployment`s, `ConfigMap`s, and `Secret`s (`BaselineDriftDetected` condition and `divergedev.com/drift-policy: warn | sync`).
- **Redis / Valkey Key-Prefix Isolation (`internal/async/redis.go`) (#317)**: Added `redis` and `valkey` `AsyncRouteSpec` provisioners (`DIVERGE_REDIS_PREFIX=preview:<env>:`) with non-blocking RESP `SCAN` + `UNLINK` teardown and SDK `ResolveRedisKey` helpers.
- **Namespace FinOps Quotas (`internal/controller/quotas.go`) (#317)**: Enforces `divergedev.com/max-active-environments`, `divergedev.com/max-cnpg-clusters`, and `divergedev.com/max-hourly-cost-usd` with `hibernate-oldest` and `reject` policies.
- **100% Pure Apache-2.0 Open-Source Unification (#317)**: Removed all commercial license gates across CLI, controller, and server features.

---

## [v0.16.0] - 2026-10-16

### 🚀 Highlights & New Features
- **Cross-Namespace Gateway `ReferenceGrant`s, Schema Seeding, `diverge mcp setup`, & `diverge top` (#314, #315, #316)**: Added automatic Gateway API `ReferenceGrant` reconciliation, CloudNativePG (`cnpg`) database branching, `diverge top` terminal dashboard, and one-command `diverge mcp setup`.

---

## [v0.15.0] - 2026-10-12

### 🚀 Highlights & New Features

#### 🚩 Unleash Enterprise Feature Flag Provider
- **Unleash Admin API v4.2+ Provider (`pkg/features/unleash.go`, `pkg/features/unleash_client.go`) (#309)**: Native `unleash` feature flag provider (`spec.features.provider: unleash`) supporting environment-scoped `flexibleRollout` strategies (`sortOrder: 0`, `title: "diverge-<namespace>-<env>"`, `diverge.environment IN [<env>]`), `"false"` override `NOT_IN` exclusion constraints on existing strategies, strategy-level variant overrides (`json`, `csv`, and `string` payloads), and automatic environment toggle activation (`POST .../environments/{env}/on`).
- **4-Tier Credential Resolution & SSRF Hardening (#309)**: Resolves credentials from `spec.features.connectionRef` Secret, default `unleash-credentials` Secret, `DIVERGE_UNLEASH_*` environment variables, or in-cluster default (`https://unleash.default.svc.cluster.local:4242`), with Secret-supplied URL token isolation (`resolveCredentialsForClient`) and dial-time SSRF IP pinning (`newUnleashHTTPClient` blocking RFC 1918, loopback, link-local, CGNAT `100.64.0.0/10`, and Alibaba Cloud metadata `100.100.100.200/32`).
- **Lifecycle Reconciliation & Dashboard Integration (#309)**: Cleans up stale strategies when keys are removed from `spec.features.overrides`, scans all project features during `Teardown` when overrides were cleared prior to deletion, and links directly to the Unleash Admin UI in the Web Dashboard `FlagsTab`.

#### 📦 Native Kubernetes Pod (`k8s-pod`) Sandbox Provider & Automatic Fallback
- **Zero-CRD `PodSandboxProvider` (`internal/sandbox/pod.go`, `pod_register.go`) (#308)**: Added native `pod` (`k8s-pod`) sandbox provider (`DIVERGE_SANDBOX_PROVIDER=pod`) that provisions hardened Kubernetes Pods (`automountServiceAccountToken: false`, `runAsNonRoot: true`, `allowPrivilegeEscalation: false`, `seccompProfile: RuntimeDefault`, `capabilities.drop: ["ALL"]`, `/workspace` `emptyDir`) with full `Exec` and `StreamLogs` support.
- **Automatic Fallback from `AgentSandboxProvider` (#308)**: When `extensions.agents.x-k8s.io` `SandboxClaim` CRDs are not installed on the cluster, `AgentSandboxProvider` automatically falls back to `PodSandboxProvider` (`divergedev.com/sandbox-backend: pod`).

#### 🌐 Node.js (`@divergedev/sdk`) & Python (`diverge-sdk`) SDK Parity
- **Live LLM Usage Metering (`meterLLMUsage` / `meter_llm_usage`) (#308)**: Added client helpers in both Node.js and Python SDKs for reporting LLM token and USD spend to `POST /api/v1/agenttask/meter`, raising typed `DivergeBudgetExceededError` (`429`) and `DivergeModelNotAllowedError` (`403`) exceptions when task guardrails trip.
- **Kafka & Temporal Context Propagation (#308)**: Added `injectKafkaHeaders`, `extractKafkaContext`, `resolvePreviewTopic`, `injectTemporalHeaders`, and `extractTemporalContext` (and Python snake_case equivalents) across `@divergedev/sdk` and `diverge-sdk`.

#### 🖥️ Interactive Web Dashboard & Quality Gates
- **Interactive Feature Flag Override Editor (#308)**: Added inline override creation, editing, and deletion in `FlagsTab.tsx` backed by `EnvironmentService.UpdateEnvironment`.
- **`PreviewGroup` & `AgentTask` Linked Environment Navigation (#308)**: Added tabbed `Overview`/`Services`/`YAML` navigation with child `Environment` deep-links in `PreviewGroupDetail.tsx` and a linked preview `Environment` status card in `AgentTaskDetail.tsx`.
- **Zero `.testignore` `TODO` Exemptions & VS Code Extension CI (#308, #309)**: Eliminated all remaining `TODO` exemptions in `.testignore`, added `vscode-extension` CI verification, and expanded Hegel property-based test suites (`pkg/features/unleash_property_test.go`).

---

## [v0.14.0] - 2026-10-12

### 🚀 Highlights & New Features

#### 🤖 Autonomous Agent Sandboxes (`AgentTask`), Macaroon Auth & Live LLM Metering
- **`AgentTask` CRD & Reconciler (#290, #295, #298, #299)**: Provision isolated Kubernetes sandboxes (`gVisor` / `Kata` / standard runtime classes) with egress `NetworkPolicy` isolation (blocking cloud metadata `169.254.169.254` / `fd00:ec2::254`, Kubernetes API server, and RFC 1918 private CIDRs), `ResourceQuota`, and `LimitRange` enforcement.
- **Macaroon Capability Tokens (`pkg/auth`)**: Mint HMAC-SHA256 chained Macaroon tokens with caveats for `task_id`, `namespace`, `repo`, `branch`, `max_cost_usd`, `max_tokens`, and `allowed_models`, backed by `diverge-agenttask-tokens` O(1) index Secret revocation.
- **Live LLM Cost & Token Metering (`POST /api/v1/agenttask/meter`) (#301)**: Real-time token and USD spend reporting endpoint on `diverge-server` that validates `allowed_models`, accumulates usage with Kubernetes optimistic concurrency (`RetryOnConflict`), and automatically pauses the `AgentTask` (`spec.suspended = true`, `429 Too Many Requests`) and revokes its Macaroon token when budget thresholds are exceeded.
- **Automatic Linked Preview Environments (#301)**: `AgentTask` resources with `divergedev.com/preview-enabled: "true"` automatically provision and own a linked `Environment` (`agent-preview-<task>`), surfacing `divergedev.com/preview-url` and `PreviewEnvironmentReady` status conditions.

#### 🔌 Built-In Model Context Protocol (MCP) Server
- **Streamable HTTP & Stdio MCP Server (`diverge mcp`, `/mcp`) (#294, #296)**: Exposes 16 tools across `EnvironmentService`, `PreviewGroupService`, `AgentTaskService`, and diagnostic workflows (`diverge_fetch_errors`, `diverge_inspect_preview`, `diverge_run_test`) for Claude Code, Cursor, and Windsurf agents.

#### 💬 Interactive GitHub PR & GitLab MR Slash Commands
- **Webhook Slash Commands (#301)**: Comment `/diverge preview`, `/diverge fix <objective>`, `/diverge extend-ttl [duration]`, `/diverge teardown`, `/diverge pause`, or `/diverge resume` directly on GitHub Pull Requests (`issue_comment`) or GitLab Merge Requests (`Note Hook`), gated to `OWNER`, `MEMBER`, and `COLLABORATOR` roles.

#### ⚡ Turnkey CI/CD Integrations: GitHub Action & GitLab CI/CD Component
- **Composite GitHub Action (`divergedev/diverge@v1` / `action.yml`) (#304)**: One-step `validate`, `diff`, `deploy`, and `teardown` automation with Playwright/Cypress-ready outputs (`preview-name`, `changed-services`, `changed-count`, `skipped`, `routing-header`, `routing-header-json`, `preview-url`).
- **GitLab CI/CD Catalog Component (`templates/preview/template.yml`, `ci/gitlab/.gitlab-ci-component.yml`) (#304)**: Automatic `diverge diff` delta detection, `PreviewGroup` deployment, dynamic GitLab `environment.on_stop` teardown, and dotenv-safe `preview.env` reports (`DIVERGE_ROUTING_HEADER_B64`, `DIVERGE_CHANGED_SERVICES_CSV`).

#### 🛠️ Developer Experience, Protobuf Config Schema & Observability
- **Protobuf-Driven `.diverge.yaml` JSON Schema (#302)**: Defined `DivergeConfig` in `api/proto/diverge/v1alpha1/config.proto` and generated Draft-07 JSON Schema (`schemas/diverge.schema.json`, `diverge validate --print-schema`) for IDE autocomplete and validation.
- **Interactive `diverge init`, `diverge trace`, & Shell Completions (#302)**: Added `diverge init` (auto-detecting services from `docker-compose.yml`, `Chart.yaml`, and `Dockerfile`s), `diverge trace` L7 hop-by-hop routing diagnostics, and `bash`/`zsh`/`fish`/`powershell` completions (`diverge completion`).
- **Stable `diverge doctor` Diagnostic Codes (#302)**: Every cluster health check now emits a stable diagnostic code (`DIV-DOC-001` through `DIV-DOC-009`) and remediation command in text and `--output json` modes.
- **Scale-to-Zero Wake-Up Splash Page & Cost Metrics (#301, #302)**: `activator-proxy` now supports `--wake-splash` (`202 Accepted` auto-refreshing HTML splash screen polling `GET /-/wakeup-status`), and the controller exports `diverge_environment_estimated_hourly_cost_usd` alongside bundled Grafana dashboards and Prometheus rules.
- **Full-Stack Reference Monorepo & Visual Assets (#303, #304)**: Added runnable 3-service reference monorepo (`examples/fullstack-demo` with `storefront-web`, `checkout-api`, `fulfillment-worker`, and `e2e-verify.sh`), architecture SVGs (`docs/assets/`), and VHS terminal tapes (`docs/demos/`).

#### 🛡️ Security Hardening & Property-Based Testing (Hegel PBT)
- **Security & Concurrency Hardening (#300, #301)**: Cross-namespace reverse tunnel isolation, URL fetcher DNS-rebinding/SSRF protection (`DialContext` IP pinning), hop-by-hop `Connection` header stripping protection in `diverge-proxy` and `activator-proxy`, durable schema-provider role passwords across restarts, and auto-provisioned `diverge-db-env-<env>` Secrets.
- **Comprehensive Hegel PBT Suite (#301)**: Added property-based testing across `pkg/auth`, `pkg/topology`, `pkg/license`, `pkg/secrets`, `internal/git`, `internal/config`, `internal/controller`, `internal/proxy`, `internal/server`, `internal/webhook`, `internal/metrics`, and `api/v1alpha1`.

---

## [v0.11.0] - 2026-09-11

### ⚠️ Critical Migration Notice: CRD API Group Transition to `divergedev.com`
The CRD API group, labels, annotations, and RBAC bindings have migrated from `diverge.io` to `divergedev.com` (e.g. `divergedev.com/v1alpha1`).
- Upgrading clusters must install the new CRD manifests: `charts/diverge/crds/divergedev.com_*.yaml`.
- Existing `Environment` and `PreviewGroup` custom resources under `diverge.io/v1alpha1` should be updated to `divergedev.com/v1alpha1`.

### ⚠️ Breaking: Unleash Feature Provider Removed
The `unleash` feature flag provider has been removed. Use the **OpenFeature provider** or migrate to `flipt` / `flagsmith`.

**If you have existing Environments with `spec.features.provider: unleash`:**
1. Update each Environment CR to use `configmap`, `flipt`, or `flagsmith`.
2. Manually remove any orphaned strategy constraints from your Unleash instance
   (strategies with `contextName: "divergeEnvironment"` created by Diverge).
3. When CRD validation ratcheting is enabled (default since Kubernetes v1.33),
   unchanged `unleash` values may persist across updates until the provider
   is explicitly changed to a valid value.

### 🚀 Highlights & New Features

#### 🚩 Enterprise Feature Flag Providers & OpenFeature Integration
- **Flagsmith Provider**: Full enterprise integration supporting identity and trait targeting (`pkg/features/flagsmith`).
- **Flipt Provider**: Dual-tier secret resolution and evaluation provider (`pkg/features/flipt`).
- **OpenFeature Hook**: Generic OpenFeature evaluation hook injecting Diverge preview context into flag evaluations (`pkg/sdk/openfeature`).
- **Dashboard Feature Flags Tab**: Dedicated Feature Flags view in the web dashboard for inspecting active provider state and evaluation rules per environment.

#### 🩺 Cluster Doctor & Preview Verification Suite
- **`diverge doctor` Diagnoser**: Automated health check CLI diagnosing cluster connectivity, CRD installation, DNS resolution, and ingress routes.
- **Preview Verification Suite**: Comprehensive automated test harness validating end-to-end routing integrity, header propagation, and container health across preview environments.

#### 💻 Unified VS Code & OpenCode Extension
- Released unified editor extension (`editors/vscode`) providing preview environment lifecycle controls, active session status bars, and direct terminal launching inside IDEs.

#### 👥 Multi-User Conflict Detection & Session Leasing
- Advanced session leasing and route conflict detection for `diverge dev` (Pro), preventing concurrent developers on shared clusters from overwriting routes.

#### 🗄️ Database Migration Isolation with Atlas
- Support for standalone Atlas migration jobs with production-grade local bundling, lifecycle gating, and CLI support.

#### 🌐 Advanced Routing, IPv6, and Gateway API Conformance
- Support for multi-provider routing composition, IPv6 CIDRs, and direct ingress gateway routing.
- Added comprehensive Kubernetes Gateway API conformance test suite.

#### 📦 Cross-Language Context Propagation SDKs
- Published context propagation and header injection SDKs across multiple languages:
  - Go: `pkg/sdk/http`, `pkg/sdk/grpc`, `pkg/sdk/connect`, `pkg/sdk/kafka`
  - Node.js: `@divergedev/sdk` in `pkg/sdk/node`
  - Python: `diverge-sdk` in `pkg/sdk/python`

#### 🔐 Dynamic TokenSource & OpenBao Integration
- Introduced dynamic `TokenSource` with automatic credential reloading, OpenBao support, and in-cluster `KubeTokenSource`.

### 🛠️ Bug Fixes & Hardening

- **HTTP/2 h2c Tunnel Transport (#281)**: Enabled plaintext h2c protocol negotiation on unencrypted server connections, resolving HTTP 505 errors when running behind ingress proxies or development clusters without TLS.
- **Unbounded Tunnel Stream Timeouts (#282)**: Removed `ReadTimeout` limitation on long-lived bidirectional reverse tunnel streams.
- **Tunnel Service Resolution on kube-dns (#283)**: Fixed `Endpoints` sweeping, label selectors, and transition handling for CoreDNS/kube-dns clusters.
- **Browser Authentication Redirects (#284)**: Redirects unauthenticated browser sessions to the login endpoint with strict URL sanitization to prevent open-redirect vulnerabilities, while preserving HTTP 401 for API clients.
- **CRD `local` Provider Support (#286)**: Added `local` to `EnvironmentSource.Provider` enum and made `Project` optional, enabling `diverge dev` to natively create valid `PreviewGroup` resources.
- **Graceful CLI Cleanup (#285)**: Ensures `diverge dev` terminates cleanly and removes local artifacts even if the cluster runs in a degraded or restricted mode.
- **Flaky Load Test Stabilization (#286)**: Stabilized baseline comparisons in CLI load test smoke tests against CI runner thread scheduling jitter.

---

## [v0.4.0] - 2026-08-16

### 🚀 ConnectRPC Server Foundation

Diverge now includes a stateless ConnectRPC API server, giving developers access to preview environments without needing direct Kubernetes credentials.

#### Highlights
- **ConnectRPC Server**: Full CRUD API for Environments and PreviewGroups over HTTP/2 + gRPC
- **OIDC Authentication**: Zitadel-compatible OIDC auth with K8s TokenReview fallback
- **Streaming**: Real-time watch events and multi-pod log streaming with 4-hour max duration
- **CLI Login**: `diverge login --server <url> --token <token>` with secure credential storage
- **Context Switching**: `diverge context` for managing multiple server connections
- **Dual-Mode Client**: CLI works with direct K8s access OR via ConnectRPC server
- **Helm Chart**: `server.enabled: true` deploys the API server alongside the controller

#### Security
- Auth interceptor covers both unary and streaming RPCs
- RBAC via SubjectAccessReview on all operations
- Error sanitization prevents K8s internal state leakage
- Atomic config file saves prevent credential corruption
- Callback server binds to localhost only

#### Infrastructure
- Property-based tests for CRD types using pgregory.net/rapid
- Bounded broadcaster with 64-event ring buffer
- Stream concurrency limits (max 100)
- CI: buf lint/breaking checks, generated file staleness detection
- Proto stability enforcement with field number locking

### Previous Releases
See [GitHub Releases](https://github.com/divergedev/diverge/releases) for v0.1.0–v0.3.0.
