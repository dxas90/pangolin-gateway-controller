package controller

import (
	"context"
	"time"

	"github.com/dxas90/pangolin-gateway-controller/pkg/config"
	"github.com/dxas90/pangolin-gateway-controller/pkg/metrics"
	"github.com/dxas90/pangolin-gateway-controller/pkg/pangolin"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// GRPCRouteReconciler reconciles GRPCRoute resources for TCP/UDP services
type GRPCRouteReconciler struct {
	client.Client
	Log            logr.Logger
	Scheme         *runtime.Scheme
	PangolinClient pangolin.ClientInterface
	Config         *config.ControllerConfig
	Recorder       record.EventRecorder
}

// Reconcile implements the reconciliation logic for GRPCRoute resources
func (r *GRPCRouteReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return runRoute(ctx, r.Client, r.Log, req, grpcRouteKind, routeSteps[*gatewayv1.GRPCRoute]{
		Reconcile: r.reconcileGRPCRoute,
		// A GRPCRoute has its own Pangolin resource; deleting it deletes its targets.
		Release: func(ctx context.Context, route *gatewayv1.GRPCRoute, log logr.Logger) error {
			return releaseRouteResource(ctx, r.PangolinClient, route, log)
		},
		Observe: func(ctx context.Context, route *gatewayv1.GRPCRoute) {
			var routes gatewayv1.GRPCRouteList
			if err := r.List(ctx, &routes, client.InNamespace(route.Namespace)); err == nil {
				metrics.GRPCRouteTotal.WithLabelValues(route.Namespace).Set(float64(len(routes.Items)))
			}
		},
	})
}

// reconcileGRPCRoute reconciles the GRPCRoute with Pangolin
func (r *GRPCRouteReconciler) reconcileGRPCRoute(ctx context.Context, route *gatewayv1.GRPCRoute, log logr.Logger) (ctrl.Result, error) {
	// Get the parent Gateway
	if len(route.Spec.ParentRefs) == 0 {
		log.Info("No parent gateway references found")
		r.updateRouteStatus(ctx, route, false, "NoParentGateway", "No parent gateway references configured")
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	parent, state, err := resolveRouteParent(ctx, r.Client, route.Namespace, route.Spec.ParentRefs[0], gatewayClassOf(r.Config))
	switch state {
	case parentNotFound:
		log.Error(err, "Failed to get parent Gateway")
		r.updateRouteStatus(ctx, route, false, "ParentGatewayNotFound", "Parent gateway not found")
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	case parentNotOurs:
		// Another implementation's Gateway: not ours to program or report on.
		log.V(1).Info("Parent is not a Gateway of this controller's class, skipping")
		return ctrl.Result{}, nil
	case parentNotReady:
		log.Info("Gateway does not have site ID yet")
		r.updateRouteStatus(ctx, route, false, "GatewayNotReady", "Parent gateway is not ready")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	gateway, siteIDStr := parent.Gateway, parent.SiteID

	// One Pangolin resource per GRPCRoute, bound through the resource-ID label.
	resourceID, reason, err := ensureRouteResource(ctx, r.Client, r.PangolinClient, r.Recorder, route, r.routeResource(route, log), log)
	if err != nil {
		log.Error(err, "Failed to ensure Pangolin resource")
		r.updateRouteStatus(ctx, route, false, reason, sanitizeEventMessage(err))
		if reason == reasonResourceCreationFailed {
			r.Recorder.Eventf(route, corev1.EventTypeWarning, reason, "Failed to create Pangolin resource: %s", sanitizeEventMessage(err))
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}

	// Create or update targets for backends
	if err := r.reconcileTargets(ctx, route, resourceID, siteIDStr, log); err != nil {
		// If the site was deleted in Pangolin, clear the gateway site-id label to
		// trigger immediate re-creation by the gateway-site controller.
		if pangolin.IsSiteGone(err) {
			invalidateGatewaySite(ctx, r.Client, r.Recorder, route, gateway, log)
			r.updateRouteStatus(ctx, route, false, "SiteGone", "Parent gateway site was deleted; waiting for recreation")
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		log.Error(err, "Failed to reconcile targets")
		r.updateRouteStatus(ctx, route, false, "TargetError", sanitizeEventMessage(err))
		r.Recorder.Eventf(route, corev1.EventTypeWarning, "TargetError", "Failed to reconcile targets: %s", sanitizeEventMessage(err))
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}

	// Update GRPCRoute status
	r.updateRouteStatus(ctx, route, true, "Accepted", "GRPCRoute is configured in Pangolin")
	r.Recorder.Eventf(route, corev1.EventTypeNormal, "Accepted", "GRPCRoute configured in Pangolin")

	log.Info("Successfully reconciled GRPCRoute", "resourceID", resourceID)
	// Requeue after 5 minutes to periodically verify resource still exists
	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

// SetupWithManager sets up the controller with the Manager
func (r *GRPCRouteReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("grpcroute").
		For(&gatewayv1.GRPCRoute{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.Config.MaxConcurrentReconciles,
			RateLimiter:             buildRateLimiter(r.Config),
		}).
		Complete(r)
}
