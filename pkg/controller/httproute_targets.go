package controller

import (
	"context"
	"fmt"
	"strconv"

	"github.com/dxas90/pangolin-gateway-controller/pkg/metrics"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// httpRulePath returns the path and Pangolin match type of an HTTPRoute rule.
// Only the first match of a rule is used.
func httpRulePath(rule gatewayv1.HTTPRouteRule) (path, matchType string) {
	path, matchType = "/", "prefix"
	if len(rule.Matches) == 0 || rule.Matches[0].Path == nil {
		return path, matchType
	}
	m := rule.Matches[0].Path
	if m.Value != nil {
		path = *m.Value
	}
	if m.Type != nil {
		switch *m.Type {
		case gatewayv1.PathMatchExact:
			matchType = "exact"
		case gatewayv1.PathMatchPathPrefix:
			matchType = "prefix"
		case gatewayv1.PathMatchRegularExpression:
			matchType = "regex"
		}
	}
	return path, matchType
}

// Pangolin accepts target priorities in this range only; anything outside it
// is rejected with a 400.
const (
	minTargetPriority = 1
	maxTargetPriority = 1000
)

// httpTargetPriority is the Pangolin priority of an HTTPRoute backend: its
// weight when one is set, otherwise its position (rule, then backend). The
// result is kept inside the range Pangolin accepts, so a route with ten or
// more rules, or a weight above 1000, is still programmed.
func httpTargetPriority(ruleIdx, backendIdx int, weight *int32) int {
	priority := (ruleIdx+1)*100 + (backendIdx+1)*10
	if weight != nil {
		priority = int(*weight)
	}
	return min(max(priority, minTargetPriority), maxTargetPriority)
}

// httpRouteOwnership is the set of targets an HTTPRoute's current spec owns on
// a shared (per-hostname) Pangolin resource: those on the route's rule paths.
// Reconcile and delete widen it with the paths the route programmed earlier
// (see ownedPaths).
func httpRouteOwnership(route *gatewayv1.HTTPRoute) targetOwnership {
	return ownsPaths(httpRulePaths(route)...)
}

// reconcileTargets creates or updates backend targets in Pangolin.
// Each HTTPRoute backend becomes a target with routing properties (path,
// match type, priority); the target set applies the difference to the targets
// the route owns. It returns how many owned, unwanted targets could not be
// deleted.
func (r *HTTPRouteReconciler) reconcileTargets(ctx context.Context, route *gatewayv1.HTTPRoute, resourceID, siteID string, owns targetOwnership, log logr.Logger) (undeleted int, err error) {
	siteIDInt, err := strconv.Atoi(siteID)
	if err != nil {
		return 0, fmt.Errorf("invalid site ID %s: %w", siteID, err)
	}

	var desired []desiredTarget
	for ruleIdx, rule := range route.Spec.Rules {
		if len(rule.BackendRefs) == 0 {
			log.V(1).Info("Skipping rule with no backends", "ruleIndex", ruleIdx)
			continue
		}
		path, pathMatchType := httpRulePath(rule)

		for backendIdx, backendRef := range rule.BackendRefs {
			if err := ctx.Err(); err != nil {
				return 0, err
			}

			serviceName := string(backendRef.Name)
			svc, err := requireBackendService(ctx, r.Client, route.Namespace, backendRef.BackendRef)
			if err != nil {
				return 0, err
			}
			clusterIP := svc.Spec.ClusterIP

			if backendRef.Port == nil {
				log.Error(nil, "BackendRef missing required Port, skipping backend", "service", serviceName, "ruleIndex", ruleIdx, "backendIndex", backendIdx)
				continue
			}

			// A zero-weight backend must receive no traffic, so it gets no target.
			if backendRef.Weight != nil && *backendRef.Weight == 0 {
				log.V(1).Info("Skipping zero-weight backend", "service", serviceName, "ruleIndex", ruleIdx, "backendIndex", backendIdx)
				continue
			}
			priority := httpTargetPriority(ruleIdx, backendIdx, backendRef.Weight)

			desired = append(desired, desiredTarget{
				IP:   clusterIP,
				Port: int(*backendRef.Port),
				Routing: &targetRouting{
					Path:          path,
					PathMatchType: pathMatchType,
					Method:        "http",
					Priority:      priority,
				},
			})
		}
	}

	result, err := syncTargets(ctx, r.PangolinClient, resourceID, siteIDInt, desired, owns, log)
	metrics.PangolinTargets.WithLabelValues("true").Set(float64(result.Remaining))
	for _, t := range result.Created {
		r.Recorder.Eventf(route, corev1.EventTypeNormal, "TargetCreated",
			"Created target %s (backend %s:%d, path=%s)", t.ID, t.IP, t.Port, t.path())
	}
	// A target that could not be deleted is retried on the next reconcile; it
	// must not stop the route's other targets from being served. The count is
	// reported so the route keeps remembering the paths it still has to clean.
	return len(result.DeleteFailures), err
}
