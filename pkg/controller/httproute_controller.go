package controller

import (
	"context"
	stderrors "errors"
	"fmt"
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

// HTTPRouteReconciler reconciles HTTPRoute resources
type HTTPRouteReconciler struct {
	client.Client
	Log            logr.Logger
	Scheme         *runtime.Scheme
	PangolinClient pangolin.ClientInterface
	Config         *config.ControllerConfig
	Recorder       record.EventRecorder
}

// Reconcile implements the reconciliation logic for HTTPRoute resources
func (r *HTTPRouteReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return runRoute(ctx, r.Client, r.Log, req, httpRouteKind, routeSteps[*gatewayv1.HTTPRoute]{
		Reconcile: r.reconcileHTTPRoute,
		Release:   r.releaseHTTPRoute,
		Observe: func(ctx context.Context, route *gatewayv1.HTTPRoute) {
			var routes gatewayv1.HTTPRouteList
			if err := r.List(ctx, &routes, client.InNamespace(route.Namespace)); err == nil {
				metrics.HTTPRouteTotal.WithLabelValues(route.Namespace).Set(float64(len(routes.Items)))
			}
		},
	})
}

// releaseHTTPRoute removes a deleted HTTPRoute's state from Pangolin. An
// HTTPRoute shares its hostnames' resources with other HTTPRoutes, so it
// releases only the targets on its own rule paths, and deletes a resource only
// once no targets remain on it.
func (r *HTTPRouteReconciler) releaseHTTPRoute(ctx context.Context, route *gatewayv1.HTTPRoute, log logr.Logger) error {
	log.Info("Deleting HTTPRoute targets from Pangolin")

	// Fetch all resources once before the loop to avoid an N+1 ListResources call.
	resources, err := pangolin.FetchResources(ctx, r.PangolinClient)
	if err != nil {
		log.Error(err, "Failed to list Pangolin resources for deletion cleanup")
		// Continue with no resources — don't block deletion entirely.
	}

	var deletionErrors []error

	for _, hostname := range route.Spec.Hostnames {
		if err := ctx.Err(); err != nil {
			return err
		}

		resource, found := resources.ByName(string(hostname))
		if !found {
			log.Info("Resource not found, skipping target deletion", "hostname", hostname)
			continue
		}
		resourceID := resource.ID

		// Release only the targets on this route's paths: other HTTPRoutes may
		// share the hostname's resource and keep their own targets.
		released, err := releaseTargets(ctx, r.PangolinClient, resourceID, httpRouteOwnership(route), log)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Error(err, "Failed to release targets for deletion", "resourceID", resourceID)
			continue
		}
		deletionErrors = append(deletionErrors, released.DeleteFailures...)
		log.Info("Deleted targets for hostname", "hostname", hostname, "resourceID", resourceID, "count", len(released.Deleted))

		if released.Remaining == 0 {
			log.Info("No targets remain, deleting resource", "resourceID", resourceID, "hostname", hostname)
			if err := r.PangolinClient.DeleteResource(ctx, resourceID); err != nil {
				log.Error(err, "Failed to delete resource", "resourceID", resourceID)
				deletionErrors = append(deletionErrors, fmt.Errorf("resource %s: %w", resourceID, err))
			} else {
				log.Info("Successfully deleted resource", "resourceID", resourceID)
			}
		}
	}

	if len(deletionErrors) > 0 {
		log.Info("Some Pangolin resources could not be deleted, will retry", "errorCount", len(deletionErrors))
		return stderrors.Join(deletionErrors...)
	}
	return nil
}

// reconcileHTTPRoute reconciles the HTTPRoute with Pangolin
func (r *HTTPRouteReconciler) reconcileHTTPRoute(ctx context.Context, route *gatewayv1.HTTPRoute, log logr.Logger) (ctrl.Result, error) {
	if len(route.Spec.ParentRefs) == 0 {
		log.Info("No parent gateway references found")
		r.updateRouteStatus(ctx, route, false, "NoParentGateway", "No parent gateway references configured")
		return ctrl.Result{}, nil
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

	if len(route.Spec.Hostnames) == 0 {
		log.Info("No hostnames specified, cannot create resources")
		r.updateRouteStatus(ctx, route, false, "NoHostnames", "HTTPRoute has no hostnames configured")
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
	}

	// Cache domain list once for the entire reconciliation
	domains, err := r.PangolinClient.ListDomains(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list domains: %w", err)
	}

	// Cache resource list once and build a name→resourceID map
	resources, err := pangolin.FetchResources(ctx, r.PangolinClient)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list resources: %w", err)
	}
	// Update gauge with current total Pangolin resources
	metrics.PangolinResources.Set(float64(len(resources)))

	processedHostnames := 0
	for _, hostname := range route.Spec.Hostnames {
		_, _, err := extractSubdomainFromDomains(string(hostname), domains)
		if err != nil {
			log.Info("Skipping hostname that doesn't match any Pangolin domain", "hostname", hostname)
			continue
		}

		// One Pangolin resource per hostname, named after it and shared by
		// every HTTPRoute that lists the hostname.
		existing, found := resources.ByName(string(hostname))
		resourceID := existing.ID

		if !found {
			resourceName := string(hostname)
			newResourceID, err := r.createPangolinResourceForHostname(ctx, route, string(hostname), resourceName, domains, log)
			if err != nil {
				log.Error(err, "Failed to create Pangolin resource", "hostname", hostname)
				r.updateRouteStatus(ctx, route, false, "ResourceCreationFailed", sanitizeEventMessage(err))
				r.Recorder.Eventf(route, corev1.EventTypeWarning, "ResourceCreationFailed", "Failed to create Pangolin resource for hostname %s: %s", hostname, sanitizeEventMessage(err))
				return ctrl.Result{RequeueAfter: 30 * time.Second}, err
			}
			resourceID = newResourceID
			log.Info("Created Pangolin resource", "resourceID", resourceID, "hostname", hostname, "resourceName", resourceName)
			r.Recorder.Eventf(route, corev1.EventTypeNormal, "ResourceCreated", "Created Pangolin resource %s for hostname %s", resourceID, hostname)
		} else {
			log.V(1).Info("Using existing Pangolin resource", "resourceID", resourceID, "hostname", hostname)
			// Verify resource config matches desired state (drift detection)
			if err := r.verifyOrUpdateResource(ctx, route, resourceID, string(hostname), resources, log); err != nil {
				log.Error(err, "Failed to verify resource drift", "resourceID", resourceID)
				// Non-fatal: continue to target reconciliation
			}
		}

		if err := r.reconcileTargets(ctx, route, resourceID, siteIDStr, log); err != nil {
			// If the site was deleted in Pangolin, clear the site-id label on the
			// parent Gateway. The gateway-site controller watches label changes via
			// LabelChangedPredicate and will immediately recreate the site.
			if pangolin.IsSiteGone(err) {
				invalidateGatewaySite(ctx, r.Client, r.Recorder, route, gateway, log)
				r.updateRouteStatus(ctx, route, false, "SiteGone", "Parent gateway site was deleted; waiting for recreation")
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
			log.Error(err, "Failed to reconcile targets", "resourceID", resourceID, "hostname", hostname)
			r.updateRouteStatus(ctx, route, false, "TargetError", sanitizeEventMessage(err))
			r.Recorder.Eventf(route, corev1.EventTypeWarning, "TargetError", "Failed to reconcile targets for hostname %s: %s", hostname, sanitizeEventMessage(err))
			return ctrl.Result{RequeueAfter: 30 * time.Second}, err
		}
		processedHostnames++
	}

	if processedHostnames == 0 {
		log.Info("No hostnames matched Pangolin domains, HTTPRoute has no valid hostnames")
		r.updateRouteStatus(ctx, route, false, "NoMatchingDomains", "None of the hostnames match Pangolin domains")
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
	}

	r.updateRouteStatus(ctx, route, true, "Accepted", "HTTPRoute is configured in Pangolin")
	r.Recorder.Eventf(route, corev1.EventTypeNormal, "Accepted", "HTTPRoute configured in Pangolin (%d hostname(s))", processedHostnames)

	log.Info("Successfully reconciled HTTPRoute", "processedHostnames", processedHostnames, "totalHostnames", len(route.Spec.Hostnames))
	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

// SetupWithManager sets up the controller with the Manager
func (r *HTTPRouteReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("httproute").
		For(&gatewayv1.HTTPRoute{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.Config.MaxConcurrentReconciles,
			RateLimiter:             buildRateLimiter(r.Config),
		}).
		Complete(r)
}
