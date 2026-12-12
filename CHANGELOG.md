# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed

- Deleting an HTTPRoute no longer removes the targets of other HTTPRoutes sharing the same hostname. Delete now releases only the targets on the route's own rule paths, the same ownership rule reconcile uses. The previous check looked for ownership labels on targets, which Pangolin targets do not have
- GRPCRoute: targets for backends removed from the route are now deleted
- Gateway: when a site is recreated and a site of the same name already exists in Pangolin, the newt credentials Secret is no longer overwritten with empty values and newt is no longer restarted
- HTTPRoute and GRPCRoute now ignore parent Gateways of another GatewayClass (and non-Gateway parentRefs) instead of programming them; no status is written for such parents
- GRPCRoute: a route that lost its `resource-id` label adopts its existing Pangolin resource instead of creating a duplicate
- Resource IDs of 1,000,000 and above are no longer rendered in exponent form
- A route listing the same backend endpoint twice creates one target, not two
- HTTPRoute: target priority is kept inside the 1–1000 range Pangolin accepts. A route with ten or more rules, or a backend weight above 1000, was rejected by Pangolin and failed to reconcile
- HTTPRoute: changing a rule path or removing a hostname no longer leaves the old target or resource behind in Pangolin. The route records what it programmed in the `gateway.pangolin.net/programmed` annotation and cleans up what its spec no longer lists, on reconcile and on delete
- HTTPRoute: a backend with `weight: 0` gets no target (it was sent with priority 0 and rejected)

### Changed

- HTTPRoute, GRPCRoute and TCPRoute share one route lifecycle (`route_lifecycle.go`), one target sync (`target_set.go`), one backend resolver (`backend.go`); Gateway and Newt share the Gateway site binding (`gateway_site.go`)
- Controllers use typed Pangolin functions (`pangolin.FetchResources`, `CreateOrAdoptResource`, `DeleteResourceIfExists`, `EnsureSite`, `FindSite`, `DeleteSiteIfExists`, `IsSiteGone`) instead of parsing raw response maps
- HTTPRoute and GRPCRoute status entries are keyed by controller name and full parentRef (namespace, name, sectionName, port), and no longer overwrite another controller's entry for the same Gateway. `observedGeneration` is the generation that was reconciled
- A disabled target is replaced for every route kind (previously TCPRoute only)
- On HTTPRoute delete, targets without a path are left in place along with their resource: the controller never creates such targets
- GRPCRoute and TCPRoute create conflicts (409) now adopt the existing resource (previously HTTPRoute only)
- `TargetCreated` events for HTTPRoute no longer include the rule index
- Default newt image is `fosrl/newt:1.22.2` (was 1.10.0 in the controller default and 1.19.1 in the Helm chart)
- Verified against Pangolin 1.28.3; no client changes were needed

### Removed

- Unused client methods `CreateTarget`, `ListTargets`, `CreateRule`, `ListRules`, `DeleteRule`, `SetResourceRoles`, and the unused `Target` type
- Unused `NewtReconciler.PangolinClient` and `NewtReconciler.PangolinBaseURL` fields

### Added

- `testutil.FakePangolin`, an in-memory Pangolin for state-based controller tests
- `GLOSSARY.md`

## [0.2.0] - 2026-10-07

### Changed

- Migrate all public-resource API endpoints from legacy `/resource/...` paths to canonical `/public-resource/...` paths for Pangolin 1.24.0 compatibility (Pangolin renamed these in the Integration API Swagger spec)
- `CreateResource`: `/org/{orgId}/resource` → `/org/{orgId}/public-resource`
- `ListResources`: `/org/{orgId}/resources` → `/org/{orgId}/public-resources`
- `DeleteResource`, `UpdateResource`, `DisableSSO`: `/resource/{id}` → `/public-resource/{id}`
- `CreateTarget`, `CreateTargetRaw`, `ListTargets`, `ListTargetsRaw`: `/resource/{id}/target[s]` → `/public-resource/{id}/target[s]`
- `CreateRule`, `ListRules`, `DeleteRule`: `/resource/{id}/rule[s]` → `/public-resource/{id}/rule[s]`
- `SetResourceRoles`: `/resource/{id}/roles` → `/public-resource/{id}/roles`

### Added

- `SiteResource.ResponseHeaders` field (`map[string]string`) for Pangolin 1.24.0 response header customization feature
- `RuleCondition.Type` now documents `"method"` as a valid value (HTTP method matching, added in Pangolin 1.24.0)

## [0.1.0] - 2026-03-12

### Added

- Gateway API controller with 5-tier reconciliation model (Gateway, Newt, HTTPRoute, GRPCRoute, GatewayClass)
- Pangolin Integration API client with bearer token authentication
- Circuit breaker for Pangolin API calls (custom implementation, no external dependency)
- Typed error handling via `PangolinAPIError` with `IsRetryable()`, `IsNotFound()`, `IsConflict()` helpers
- Prometheus metrics: 10+ metrics covering reconciliation, API latency, resource counts
- Exponential backoff rate limiter (token bucket + exponential backoff) for all controllers
- Status conditions with `observedGeneration` tracking on all managed resources
- Conflict retry pattern using `retry.RetryOnConflict()` for status updates
- Field indexing for O(1) lookups (Gateway by GatewayClassName, routes by parent Gateway)
- Controller owner references for automatic garbage collection of child resources
- Concurrent reconciliation (3-5 workers per controller)
- Kubernetes Events via `recorder.Eventf()` throughout all controllers
- Configuration validation at startup via `Validate()` method
- Build-time version injection via `-ldflags` in Makefile
- Enhanced readiness check (`/readyz`) that verifies live Pangolin API connectivity
- Leader election support for high availability
- RBAC with least privilege (generated by kubebuilder)
- Graceful shutdown with `terminationGracePeriodSeconds`
- Idempotent reconciliation with existence checks before resource creation
- Finalizers with operational runbook (`RUNBOOK.md`)
- Target metadata tracking with ownership labels for multi-route resource sharing
- Multi-backend weight support for canary deployments and weighted traffic splitting
- HTTPRoute controller split into 4 focused files (controller, helpers, targets, status)
- Helm chart with PodDisruptionBudget, NetworkPolicy, and ServiceMonitor templates
- Newt VPN auto-deployment (WireGuard) for Gateway resources
- SSO configuration via `gateway.pangolin.net/disable-sso` annotation
- GRPCRoute support for TCP/UDP services via `gateway.pangolin.net/protocol` annotation
- Pagination support for Pangolin API 1.16.0+ (`pageSize`/`page` query params)
- Config file support as alternative to environment variables
- Example manifests for path-based routing, canary, TCP/UDP, and full integration tests

[unreleased]: https://github.com/dxas90/pangolin-gateway-controller/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/dxas90/pangolin-gateway-controller/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/dxas90/pangolin-gateway-controller/releases/tag/v0.1.0
