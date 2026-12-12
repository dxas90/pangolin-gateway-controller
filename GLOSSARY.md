# Glossary

The words this project uses for its domain. Code, comments and docs should use
these terms with these meanings.

## Pangolin side

**Site**: a Pangolin network location that a tunnel connects to. This
controller creates one newt-type site per Gateway, named `pgc-{gateway-name}`.

**Newt**: Pangolin's WireGuard tunnel client. One newt Deployment runs per
Gateway and connects the cluster to the Gateway's site.

**Newt credentials**: the ID and secret a newt uses to authenticate for its
site. Pangolin hands them out once, when the site is created, and never returns
them again.

**Resource**: something Pangolin exposes to users: a hostname (`mode: http`) or
a raw port (`mode: tcp` / `udp`). A resource has targets.

**Target**: a backend a resource forwards to: an IP and port reached through a
site, plus, for HTTP, a path, a path match type and a priority. Targets point
at Service ClusterIPs. Pangolin targets have no labels or other metadata.

**Domain**: a base domain configured in the Pangolin organisation. A hostname
can only become a resource if it falls under one of them.

## Kubernetes side

**Route kind**: one of the Gateway API route types this controller programs:
HTTPRoute, GRPCRoute, TCPRoute.

**Parent**: a Gateway a route attaches to through a `parentRef`. A parent is
*ours* when it is a Gateway of the controller's GatewayClass.

## Where the two meet

**Gateway site binding**: the contract tying a Gateway to its site: the site's
name, the `gateway.pangolin.net/site-id` label holding its ID, and the
`{gateway-name}-newt-cred` Secret holding the newt credentials. The Gateway
reconciler writes it; the Newt and route reconcilers read it.

**Invalidating a site**: clearing a Gateway's site-ID label because Pangolin
reported the site gone. The Gateway reconciler reacts by recreating the site.

**Resource binding**: the `gateway.pangolin.net/resource-id` label tying a
GRPCRoute or TCPRoute to its own resource. HTTPRoutes have no resource binding:
their resources are found by hostname.

**Shared resource**: an HTTP resource, named after its hostname, used by every
HTTPRoute that lists that hostname.

**Target ownership**: which targets on a resource belong to a route, and so
which ones it may delete. A GRPCRoute or TCPRoute owns every target on its
resource. An HTTPRoute owns the targets on its own rule paths, because the
resource is shared; that includes paths it programmed earlier and has since
dropped, until they are cleaned up.

**Programmed record**: the hostnames and rule paths an HTTPRoute has programmed
in Pangolin, kept in its `gateway.pangolin.net/programmed` annotation. It is how
the route finds state left over from a path or hostname edited out of its spec.

**Target set**: the targets a route wants on a resource. *Syncing* a target set
makes Pangolin match it: missing targets are created, drifted or disabled ones
are replaced, and owned targets that are no longer wanted are deleted.
*Releasing* it deletes everything the route owns.

**Orphan**: a target a route owns but no longer wants, for example after a
backend was removed from the route.

**Drift**: a difference between what a route wants and what Pangolin holds,
caused by a change made in Pangolin directly.

**Adopting**: taking over a Pangolin object that already exists under the
expected name instead of creating a duplicate, for example after a label was
lost or a concurrent reconcile created it first.

**Route lifecycle**: what reconciling any route kind has in common: fetching
the route, the finalizer, resolving parents, reporting per-parent status, and
releasing Pangolin state on delete.
