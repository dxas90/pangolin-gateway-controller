package controller

import (
	"context"
	"fmt"
	"strconv"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// reconcileTargets creates or updates backend targets in Pangolin
func (r *GRPCRouteReconciler) reconcileTargets(ctx context.Context, route *gatewayv1.GRPCRoute, resourceID, siteID string, log logr.Logger) error {
	// Check for context cancellation before starting expensive operations
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	// Collect all unique backends from all rules (ordered, deterministic)
	type orderedBackend struct {
		key        string
		backendRef gatewayv1.BackendRef
	}
	var backends []orderedBackend
	seenKeys := make(map[string]bool)

	for _, rule := range route.Spec.Rules {
		for _, backendRef := range rule.BackendRefs {
			if backendRef.Port == nil {
				log.Error(nil, "BackendRef missing required Port, skipping backend", "service", string(backendRef.Name))
				continue
			}
			key := fmt.Sprintf("%s:%d", string(backendRef.Name), *backendRef.Port)
			if !seenKeys[key] {
				seenKeys[key] = true
				backends = append(backends, orderedBackend{key: key, backendRef: backendRef.BackendRef})
			}
		}
	}

	if len(backends) == 0 {
		return fmt.Errorf("no backend services found in GRPCRoute")
	}

	siteIDInt, err := strconv.Atoi(siteID)
	if err != nil {
		return fmt.Errorf("invalid site ID %s: %w", siteID, err)
	}

	desired := make([]desiredTarget, 0, len(backends))

	// Get Service ClusterIP for each backend
	for _, backend := range backends {
		backendRef := backend.backendRef
		// Check for context cancellation in loop
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		svc, err := requireBackendService(ctx, r.Client, route.Namespace, backendRef)
		if err != nil {
			return err
		}
		clusterIP := svc.Spec.ClusterIP

		desired = append(desired, desiredTarget{IP: clusterIP, Port: int(*backendRef.Port)})
	}

	// A GRPCRoute has its own Pangolin resource, so it owns every target on it.
	result, err := syncTargets(ctx, r.PangolinClient, resourceID, siteIDInt, desired, ownsWholeResource(), log)
	for _, t := range result.Created {
		r.Recorder.Eventf(route, corev1.EventTypeNormal, "TargetCreated",
			"Created target %s (%s:%d)", t.ID, t.IP, t.Port)
	}
	return err
}
