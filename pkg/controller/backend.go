package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// backendIssue is a reason a backendRef cannot be turned into a Pangolin
// target. It is about the route's configuration, not a failure of the
// reconcile: route kinds that report ResolvedRefs put it in that condition.
type backendIssue struct {
	Reason  gatewayv1.RouteConditionReason
	Message string
}

func (i *backendIssue) Error() string { return i.Message }

// lookupBackendService resolves a backendRef to its Service. Pangolin targets
// point at ClusterIPs, so a Service without one (headless) cannot be a backend.
//
// A backendRef that cannot be resolved comes back as an issue; err is reserved
// for failures to ask the cluster at all.
func lookupBackendService(
	ctx context.Context,
	c client.Client,
	routeNamespace string,
	ref gatewayv1.BackendRef,
) (svc *corev1.Service, issue *backendIssue, err error) {
	namespace := routeNamespace
	if ref.Namespace != nil {
		namespace = string(*ref.Namespace)
	}
	key := types.NamespacedName{Name: string(ref.Name), Namespace: namespace}

	svc = &corev1.Service{}
	if err := c.Get(ctx, key, svc); err != nil {
		if errors.IsNotFound(err) {
			return nil, &backendIssue{
				Reason:  gatewayv1.RouteReasonBackendNotFound,
				Message: fmt.Sprintf("service %s not found", key),
			}, nil
		}
		return nil, nil, fmt.Errorf("failed to get service %s: %w", key, err)
	}

	if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return nil, &backendIssue{
			Reason:  gatewayv1.RouteReasonBackendNotFound,
			Message: fmt.Sprintf("service %s has no ClusterIP", key),
		}, nil
	}
	return svc, nil, nil
}

// requireBackendService is lookupBackendService for route kinds that treat an
// unresolvable backend as a failed reconcile (HTTPRoute, GRPCRoute).
func requireBackendService(ctx context.Context, c client.Client, routeNamespace string, ref gatewayv1.BackendRef) (*corev1.Service, error) {
	svc, issue, err := lookupBackendService(ctx, c, routeNamespace, ref)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return nil, fmt.Errorf("failed to get service %s: %w", ref.Name, issue)
	}
	return svc, nil
}
