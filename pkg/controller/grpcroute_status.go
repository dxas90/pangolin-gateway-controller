package controller

import (
	"context"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// updateRouteStatus reports the Accepted condition for the GRPCRoute's parent.
// A GRPCRoute is programmed against its first parentRef only.
func (r *GRPCRouteReconciler) updateRouteStatus(ctx context.Context, route *gatewayv1.GRPCRoute, accepted bool, reason, message string) {
	if len(route.Spec.ParentRefs) == 0 {
		return
	}
	writeParentStatus(ctx, r.Client, r.Log, grpcRouteKind, route, route.Spec.ParentRefs[0],
		parentCondition{Accepted: accepted, Reason: reason, Message: message})
}
