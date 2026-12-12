# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

A Kubernetes Gateway API controller that integrates with Pangolin for advanced traffic management and secure access control. The controller implements a 5-tier reconciliation model bridging Kubernetes Gateway API resources with Pangolin's access management platform via REST API.

## Essential Commands

### Development

```bash
# Run locally (requires environment variables)
export PANGOLIN_API_KEY=xxx PANGOLIN_ORG_ID=xxx
export PANGOLIN_BASE_URL=https://api.example.com/v1
export ENABLE_LEADER_ELECTION=false LOG_LEVEL=debug
make run

# Build binary
make build              # Outputs to bin/controller

# Run tests
make test               # Runs all unit tests with coverage
go test ./pkg/...       # Run specific package tests
go test ./pkg/controller -run TestGatewayControllerSuite -v  # Run specific suite

# Lint and format
make fmt                # Format code
make vet                # Run go vet
make lint               # Run golangci-lint
```

### Testing

```bash
# Run all tests with envtest
make test

# Run specific test suite
go test ./pkg/controller -run TestGatewayControllerSuite -v

# Run with coverage report
go test ./... -coverprofile=coverage.out
go tool cover -html=coverage.out

# Install envtest binaries (one-time setup)
go install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest
setup-envtest use 1.28.x!
```

New controller tests should run `Reconcile` against the in-memory
`testutil.FakePangolin` and assert on the state Pangolin ends up holding (see
`route_lifecycle_test.go`, `gateway_site_test.go`, `target_set_test.go`).

**See `TESTING.md` for comprehensive testing guide.**

### Docker & Deployment

```bash
# Build and deploy to kind
make docker-build IMG=pangolin-gateway-controller:latest
kind load docker-image pangolin-gateway-controller:latest
make deploy

# Install Gateway API CRDs (v1.4.1)
make install

# Deploy examples
make deploy-examples
```

## Architecture

### Reconcilers

Domain terms used below (site, resource, target, target set, binding) are
defined in `GLOSSARY.md`.

1. **Gateway Reconciler** (`pkg/controller/gateway_controller.go`)
   - Controller name: `gateway-site` (unique identifier)
   - Creates Pangolin newt-type Site named `pgc-{gateway-name}`
   - Stores site ID in Gateway label: `gateway.pangolin.net/site-id`
   - Creates Secret with newt credentials for VPN authentication
   - Finalizer ensures site deletion when Gateway is deleted

2. **Newt Reconciler** (`pkg/controller/newt_controller.go`)
   - Controller name: `gateway-newt` (unique identifier)
   - Automatically deploys WireGuard VPN instances for Gateways
   - Reads credentials from Secret: `{gateway-name}-newt-cred`
   - Creates Deployment + ClusterIP Service for WireGuard (ports 51820, 51821 UDP)
   - Newt endpoint auto-derived: `api.example.com` → `pangolin.example.com`

3. **HTTPRoute Reconciler** (`pkg/controller/httproute_*.go`)
   - One Pangolin resource per unique hostname (shared across HTTPRoutes)
   - Resources named by full hostname (e.g., "test.dev0ps.me")
   - Path-based target ownership: Each HTTPRoute manages only its rule paths
   - SSO configuration via annotation: `gateway.pangolin.net/disable-sso=true`

4. **GRPCRoute Reconciler** (`pkg/controller/grpcroute_*.go`)
   - Handles TCP/UDP services; one resource per route, named `{namespace}-{name}`
   - Protocol specified via annotation: `gateway.pangolin.net/protocol` (tcp/udp)
   - Creates Pangolin resources with `mode: tcp` or `mode: udp` (canonical field since 1.19.x)

5. **TCPRoute Reconciler** (`pkg/controller/tcproute_controller.go`)
   - One resource per route, named `tcp-{namespace}-{name}`, `mode: tcp`
   - `proxyPort` comes from the parent Gateway's TCP listener
   - Programs the first parent of ours; further parents get `MultipleParentsNotSupported`
   - Reports `ResolvedRefs`; checks ReferenceGrant for cross-namespace Services

6. **Pangolin Client** (`pkg/pangolin/client.go`)
   - REST API wrapper for Pangolin Integration API
   - Bearer token authentication
   - All responses wrapped in `{"data": {...}}` structure

### Shared Modules

The route reconcilers are thin: each one says what Pangolin state its route kind
wants. What they have in common lives in these modules, and that is where
changes to shared behaviour belong.

- **Route lifecycle** (`pkg/controller/route_lifecycle.go`): `runRoute` is the
  `Reconcile` body of all three route kinds (fetch, finalizer, outcome metrics,
  release on delete). Also parent resolution (`resolveRouteParent`, including the
  GatewayClass filter), per-parent status (`writeParentStatus`,
  `pruneParentStatuses`) and the one-resource-per-route binding used by GRPCRoute
  and TCPRoute (`ensureRouteResource`, `releaseRouteResource`).
- **Target set** (`pkg/controller/target_set.go`): `syncTargets` makes a
  resource's targets match what a route wants, and `releaseTargets` removes them
  on delete. It owns target matching, drift replacement, orphan cleanup and the
  ownership rule. No reconciler calls `CreateTargetRaw`/`DeleteTarget` directly.
- **Backend resolution** (`pkg/controller/backend.go`): backendRef → Service →
  ClusterIP, for all route kinds.
- **Gateway site binding** (`pkg/controller/gateway_site.go`): the names derived
  from a Gateway, the site-ID label, the newt credentials Secret keys, site
  invalidation and the newt restart.
- **Pangolin seam** (`pkg/pangolin/resources.go`, `sites.go`): typed lookups and
  the idempotency rules (`FetchResources`, `CreateOrAdoptResource`,
  `DeleteResourceIfExists`, `EnsureSite`, `FindSite`, `DeleteSiteIfExists`,
  `IsSiteGone`). Reconcilers use these instead of parsing raw response maps.

### Key Design Patterns

#### Resource Idempotency

- Always look for an existing resource by name before creating
- `pangolin.FetchResources()` returns a snapshot with `ByName()` / `ByID()`
- `pangolin.CreateOrAdoptResource()` adopts the existing resource on a 409
- GRPCRoute/TCPRoute go through `ensureRouteResource()`, which also adopts by
  name when the resource-ID label was lost and recreates when the resource was
  deleted in Pangolin

#### Target Ownership

- A GRPCRoute or TCPRoute owns every target on its resource (`ownsWholeResource()`)
- HTTPRoutes sharing a hostname share its resource; each owns only the targets
  on its own rule paths (`ownsPaths(...)`)
- The same rule is used on reconcile and on delete
- Pangolin targets carry no labels: ownership cannot be stored on the target
- An HTTPRoute therefore records what it programmed (hostname → paths) in the
  `gateway.pangolin.net/programmed` annotation (`httproute_programmed.go`). It
  also owns recorded paths and hostnames that were edited out of its spec, until
  they are cleaned up — unless another HTTPRoute now declares that path

#### Credential Preservation (CRITICAL)

Newt credentials exist only at creation time: the controller takes them from
`PickSiteDefaults()` and sends them with `CreateSite()`. They cannot be read
back later (`GET /site/{id}` and the site list never return the secret). `pangolin.EnsureSite()` owns this:

```go
site, created, err := pangolin.EnsureSite(ctx, client, siteName)
// created == true:  site.NewtID / site.Secret are set — write the Secret
// created == false: the site already existed — its credentials are in the
//                   Secret already; do NOT overwrite it
```

#### Controller Name Uniqueness

Multiple controllers watching the same resource type MUST have unique names:

```go
ctrl.NewControllerManagedBy(mgr).
    For(&gatewayv1.Gateway{}).
    Named("gateway-site").  // Unique identifier
    Complete(r)
```

## API Integration

### Pangolin Integration API Endpoints

- **Integration API** (`api.example.com/v1`) - Bearer token auth, used by controller
- **UI API** (`pangolin.example.com/api`) - Session cookie auth, web interface

Key Integration API endpoints:

- `GET /org/{orgId}/pick-site-defaults` - Auto-allocate subnet, exit node, credentials
- `PUT /org/{orgId}/site` - Create site (the secret is only available at creation, never afterwards)
- `GET /org/{orgId}/sites` - List sites
- `DELETE /site/{siteId}` - Delete site
- `PUT /org/{orgId}/public-resource` - Create resource (returns resourceId)
- `POST /public-resource/{resourceId}` - Update resource (used for SSO and headers)
- `PUT /public-resource/{resourceId}/target` - Create target with routing properties (`priority` must be 1–1000)
- `DELETE /public-resource/{resourceId}` - Delete resource
- `DELETE /target/{targetId}` - Delete target

### API Limitations

- Self-hosted Integration API has limited endpoints vs official API
- The legacy `/resource/...` paths are still served, but `/public-resource/...` is canonical since 1.24
- Resources are updated with `POST /public-resource/{resourceId}` (there is no PATCH); `DisableSSO()` uses it
- A resource's `proxyPort` cannot be changed after creation
- Targets cannot be named or labelled through the target endpoints (names are blueprint-only)
- Target schema uses IP addresses (ClusterIP), not DNS names

## Configuration

### Environment Variables

```bash
# Required
PANGOLIN_API_KEY=xxx
PANGOLIN_ORG_ID=xxx

# Optional (with defaults)
PANGOLIN_BASE_URL=https://api.pangolin.net/v1
NEWT_ENDPOINT=https://api.pangolin.net  # Auto-derived from BASE_URL
NEWT_IMAGE=docker.io/fosrl/newt:1.22.2
GATEWAY_CLASS_NAME=pangolin
WATCH_NAMESPACE=""  # Empty = all namespaces
ENABLE_LEADER_ELECTION=true
LOG_LEVEL=info
```

### Config File

Alternative to environment variables:

```bash
./bin/controller --config config/config.example.yaml
```

## Testing Strategy

### Local Testing with Kind

```bash
# 1. Create cluster and install CRDs
kind create cluster
make install

# 2. Build and load image
make docker-build IMG=pangolin-gateway-controller:latest
kind load docker-image pangolin-gateway-controller:latest

# 3. Set up credentials
kubectl create namespace pangolin-system
kubectl create secret generic pangolin-api-credentials \
  --from-literal=apiKey=$PANGOLIN_API_KEY \
  --from-literal=orgId=$PANGOLIN_ORG_ID \
  -n pangolin-system

# 4. Deploy controller
make deploy

# 5. Deploy test application
kubectl apply -f examples/full-test.yaml

# 6. Check newt VPN logs
kubectl logs -l app.kubernetes.io/name=newt --tail=50
# Expected: "Tunnel connection to server established successfully!"

# 7. Verify site online
curl -H "Authorization: Bearer $PANGOLIN_API_KEY" \
  https://api.example.com/v1/org/home/sites | jq '.data.sites[] | {name, online}'
```

### Common Test Scenarios

- **Path-based routing**: `examples/httproute.yaml`
- **Weighted traffic splitting**: `examples/canary.yaml`
- **TCP/UDP services**: `examples/grpcroute.yaml`
- **Full integration test**: `examples/full-test.yaml`

## Gateway API Version Requirements

- **Gateway API v1.4.1** (updated from v1.0.0)
- GRPCRoute moved to `v1` (was `v1alpha2`)
- Import path: `gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"`
- Use `metav1.Condition` for status, NOT `gatewayv1.Condition`

## Pangolin API Version Compatibility

- **Targeting**: Pangolin 1.28.3 (verified against tag `1.28.3` in `references/pangolin/`); newt 1.22.2
- **1.25.3 → 1.28.3**: no change needed in the client. New optional fields only (`matchBaseDomain` on resources, site `status`/`labels`); target `path` now rejects backticks and control characters
- **Breaking change in 1.16.0**: `GET /org/{orgId}/sites` and `GET /org/{orgId}/resources` changed pagination:
  - Old (≤1.15.x): `?limit=1000&offset=0` — **default 1000 items**
  - New (1.16.0+): `?pageSize=20&page=1` — **default dropped to 20 items**
  - Fix: client now passes `?pageSize=1000&page=N` and paginates (constants: `listPageSize=1000`, `listMaxPages=100`)
  - Backward-compatible: old servers ignore unknown query params and return their own default
- **1.19.x resource `mode` field**: `http` and `protocol` on create/update resource bodies are now
  marked `deprecated: true` in the integration API zod schema. The server still accepts them and
  translates via `migrateModeFromHttpProtocol()`, but the canonical field is `mode` (one of
  `http|tcp|udp|ssh|rdp|vnc`). This controller now sends `mode` directly:
  - HTTPRoute → `"mode": "http"`
  - GRPCRoute → `"mode": "tcp"` or `"mode": "udp"` (driven by the `gateway.pangolin.net/protocol` annotation)
  - TCPRoute → `"mode": "tcp"`
- **1.19.x listResources projection**: the `listResources` response no longer includes `http`,
  `protocol`, or `subdomain` columns — it now exposes `mode`, `fullDomain`, and a richer set of
  policy-effective fields. The controller only reads `name` and `resourceId` from this list, so the
  drop is transparent; any future resource-by-subdomain lookups must use `fullDomain` instead.
- **1.25.x new `inference` mode**: resource `mode` enum now includes `"inference"` for AI gateway
  resources. This controller never creates inference-mode resources; the field is ignored on reads.
- **1.25.x target ownership**: targets can now belong to an `aiProvider` instead of a `resource`.
  `deleteTarget` response may omit `resourceId`. Our client ignores the delete response body, so
  this is transparent.
- **1.25.x `subnet` DB rename**: the internal DB column `subnet` was renamed to `exitNodeSubnet`
  for sites, but the Integration API JSON response key remains `"subnet"` — no client change needed.
- **Target list pagination**: `GET /resource/{id}/targets` still uses `limit`/`offset` (unlike sites/resources),
  matching the existing Go client.

## Common Pitfalls

1. **Missing GatewayClass filter**: Gateway/Newt reconcilers check `gateway.Spec.GatewayClassName == r.ControllerClass`; route reconcilers get it from `resolveRouteParent()` — don't fetch parent Gateways by hand
2. **Credential loss**: site credentials cannot be read back after creation - use `pangolin.EnsureSite()` and only write the Secret when it reports `created`
3. **Wrong endpoint for newt**: Newt connects to `pangolin.example.com`, not `api.example.com/v1`
4. **Finalizer deadlock**: Remove finalizer AFTER cleaning up Pangolin resources
5. **Service ClusterIP**: Use ClusterIP addresses in targets, not DNS names
6. **RBAC permissions**: Requires Secrets, Deployments, Services - not just Gateway API resources
7. **Controller name conflicts**: Use unique names via `.Named()` when multiple controllers watch same resource
8. **Shared resource deletion**: Only delete targets matching current HTTPRoute's paths — go through `syncTargets`/`releaseTargets`, never delete targets directly
9. **Invalid hostnames**: Filter hostnames that don't match Pangolin domains
10. **Status for foreign parents**: Never write route status for a Gateway of another class
11. **Numeric IDs**: IDs arrive as JSON `float64`; `fmt.Sprintf("%v")` renders large ones as `1e+06`. Use the typed `pangolin` functions

## Debugging

### Newt VPN Won't Connect

```bash
# Check credentials secret
kubectl get secret {gateway-name}-newt-cred -o yaml

# Check PANGOLIN_ENDPOINT (should be https://pangolin.example.com, not api.example.com/v1)
kubectl get secret {gateway-name}-newt-cred -o jsonpath='{.data.PANGOLIN_ENDPOINT}' | base64 -d

# Check newt logs
kubectl logs -l app.kubernetes.io/name=newt --tail=50
# Common errors: 401 (bad credentials), 405 (wrong endpoint)
```

### Site Not Created

```bash
# Check controller logs
kubectl logs -n pangolin-system -l app=pangolin-gateway-controller --tail=50

# Test API manually
curl -H "Authorization: Bearer $PANGOLIN_API_KEY" \
  https://api.example.com/v1/org/home/sites | jq
```

### Gateway Stuck in Non-Programmed State

```bash
# Check Gateway status conditions
kubectl describe gateway {name}

# Verify GatewayClass exists
kubectl get gatewayclass pangolin -o yaml
```

### Enable Debug Logging

```bash
# Set LOG_LEVEL=debug or use --zap-log-level=1 flag
export LOG_LEVEL=debug
make run

# In deployed controller
kubectl set env deployment/pangolin-gateway-controller LOG_LEVEL=debug -n pangolin-system
```

## Project Structure

```shell
.
├── cmd/controller/          # Main entry point
├── pkg/
│   ├── config/             # Configuration loading and validation
│   ├── controller/         # Reconcilers (gateway, newt, httproute, grpcroute, tcproute)
│   │                       #   + shared modules: route_lifecycle, target_set,
│   │                       #     backend, gateway_site
│   ├── metrics/            # Prometheus metrics definitions
│   ├── pangolin/           # Pangolin API client, typed resource/site functions
│   └── testutil/           # envtest suite, fixtures, in-memory FakePangolin, mock
├── config/                 # Kubernetes manifests (RBAC, deployment)
├── examples/               # Example Gateway/HTTPRoute resources
├── k8s/
│   ├── app/               # Kubernetes app manifests
│   └── chart/             # Helm chart
└── docs/                  # Documentation
```

## Additional Documentation

- **GLOSSARY.md** - Domain vocabulary (site, resource, target set, bindings)
- **IMPROVEMENTS.md** - Detailed roadmap of implemented and pending improvements
- **RUNBOOK.md** - Operational procedures for finalizers, troubleshooting, and emergencies
- **OPERATOR-PATTERNS.md** - Production operator patterns implementation status

## Logging Strategy

- **Info level** (default): Reconciliation events, errors, major state changes
- **V(1) Debug level**: Verbose details for troubleshooting
  - Use `log.V(1).Info()` for debug-level logs
  - Set via `LOG_LEVEL=debug` or `--zap-log-level=1`
  - Includes domain matching, target drift detection, resource existence checks

## Operator Best Practices

This controller implements production-grade operator patterns:

- ✅ **Status Conditions** with `observedGeneration` tracking
- ✅ **Conflict Retry Pattern** using `retry.RetryOnConflict()`
- ✅ **Field Indexing** for O(1) lookups (vs O(n) scans)
- ✅ **Controller Ownership** for automatic garbage collection
- ✅ **Concurrent Reconciliation** (3-5 parallel per controller)
- ✅ **Typed Errors** with `PangolinAPIError` for intelligent retry
- ✅ **Prometheus Metrics** for observability (10+ metrics)
- ✅ **Idempotent Reconciliation** safe to run multiple times

See `OPERATOR-PATTERNS.md` for complete implementation details.
