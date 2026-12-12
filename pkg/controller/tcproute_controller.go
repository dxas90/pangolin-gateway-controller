package controller

import (
	"context"
	stderrors "errors"
	"fmt"
	"strconv"
	"time"

	"github.com/dxas90/pangolin-gateway-controller/pkg/config"
	"github.com/dxas90/pangolin-gateway-controller/pkg/pangolin"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"
)

// TCPRouteReconciler reconciles TCPRoute resources, mapping each route to a
// Pangolin resource+target pair and exposing TCP services through the Pangolin
// reverse-proxy network.
type TCPRouteReconciler struct {
	client.Client
	Log            logr.Logger
	Scheme         *runtime.Scheme
	PangolinClient pangolin.ClientInterface
	Config         *config.ControllerConfig
	Recorder       record.EventRecorder
}

// Reconcile implements the reconciliation loop for TCPRoute resources.
func (r *TCPRouteReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return runRoute(ctx, r.Client, r.Log, req, tcpRouteKind, routeSteps[*gatewayv1.TCPRoute]{
		Reconcile: r.reconcileTCPRoute,
		// A TCPRoute has its own Pangolin resource; deleting it deletes its targets.
		Release: func(ctx context.Context, route *gatewayv1.TCPRoute, log logr.Logger) error {
			return releaseRouteResource(ctx, r.PangolinClient, route, log)
		},
		// The finalizer is added only once a parent Gateway turns out to be ours.
		DeferFinalizer: true,
	})
}

// tcpManagedParent is a parentRef that resolved to one of this controller's
// Gateways, with the TCP listener it attaches to.
type tcpManagedParent struct {
	parentRef gatewayv1.ParentReference
	gateway   *gatewayv1.Gateway
	proxyPort int
	siteID    int
}

// setParentStatus reports the Accepted and ResolvedRefs conditions for one of
// the TCPRoute's parents.
func (r *TCPRouteReconciler) setParentStatus(
	ctx context.Context,
	route *gatewayv1.TCPRoute,
	parentRef gatewayv1.ParentReference,
	accepted bool,
	reason, message string,
	refs refsResolution,
) {
	writeParentStatus(ctx, r.Client, r.Log, tcpRouteKind, route, parentRef,
		parentCondition{Accepted: accepted, Reason: reason, Message: message, Refs: &refs})
}

// reconcileTCPRoute ensures a Pangolin resource and target exist for the route.
func (r *TCPRouteReconciler) reconcileTCPRoute(ctx context.Context, route *gatewayv1.TCPRoute, log logr.Logger) (ctrl.Result, error) {
	// Build the current parentRef key set once; used for status pruning throughout.
	currentParentKeys := make(map[string]bool, len(route.Spec.ParentRefs))
	for _, pr := range route.Spec.ParentRefs {
		currentParentKeys[parentRefKey(pr)] = true
	}
	allResolved := refsResolution{}

	// detach stops forwarding for a route that no longer has a parent of ours.
	detach := func() error {
		if resourceID := route.Labels[ResourceIDLabel]; resourceID != "" {
			if err := r.deleteTCPPangolinResource(ctx, resourceID, route, log); err != nil {
				return err
			}
		}
		pruneParentStatuses(ctx, r.Client, r.Log, tcpRouteKind, route, currentParentKeys)
		return nil
	}

	if len(route.Spec.ParentRefs) == 0 {
		log.Info("No parent gateway references found")
		if err := detach(); err != nil {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, err
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// Collect all parent gateways managed by this controller and resolve each
	// to a proxyPort + siteID pair.
	var managed []tcpManagedParent
	anyGatewayNotReady := false

	for _, parentRef := range route.Spec.ParentRefs {
		parent, state, err := resolveRouteParent(ctx, r.Client, route.Namespace, parentRef, gatewayClassOf(r.Config))
		switch state {
		case parentNotOurs:
			log.V(1).Info("Parent is not a Gateway of this controller's class, skipping", "parent", parentRef.Name)
			continue
		case parentNotFound:
			log.V(1).Info("Failed to get parent Gateway", "gateway", parentRef.Name, "error", err)
			r.setParentStatus(ctx, route, parentRef, false, "ParentGatewayNotFound", "Parent gateway not found", allResolved)
			continue
		}

		// Validate that the parentRef points to a TCP listener. Reject if the
		// section name is given but does not match, or the matched listener is
		// not TCP protocol.
		listenerPort, ok := resolveTCPListenerPort(parent.Gateway, parentRef)
		if !ok {
			sectionHint := ""
			if parentRef.SectionName != nil {
				sectionHint = string(*parentRef.SectionName)
			}
			log.Info("No matching TCP listener for parentRef", "gateway", parentRef.Name, "sectionName", sectionHint)
			r.setParentStatus(ctx, route, parentRef, false, "NoMatchingListener",
				"No matching TCP listener found on parent gateway", allResolved)
			continue
		}

		if state == parentNotReady {
			log.Info("Gateway does not have site ID yet", "gateway", parentRef.Name)
			r.setParentStatus(ctx, route, parentRef, false, "GatewayNotReady", "Parent gateway is not ready", allResolved)
			anyGatewayNotReady = true
			continue
		}

		siteID, err := strconv.Atoi(parent.SiteID)
		if err != nil {
			log.Error(err, "Invalid site ID label on Gateway", "siteIDStr", parent.SiteID)
			r.setParentStatus(ctx, route, parentRef, false, "InvalidSiteID",
				fmt.Sprintf("Invalid site ID: %s", parent.SiteID), allResolved)
			continue
		}

		managed = append(managed, tcpManagedParent{
			parentRef: parentRef,
			gateway:   parent.Gateway,
			proxyPort: listenerPort,
			siteID:    siteID,
		})
	}

	if len(managed) == 0 {
		// No valid parent remains — clean up any previously owned Pangolin resource
		// to stop forwarding traffic for a definitively detached route.
		if err := detach(); err != nil {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, err
		}
		if anyGatewayNotReady {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		log.Info("No managed parent gateways found")
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// Add finalizer after confirming at least one gateway is ours.
	if err := ensureRouteFinalizer(ctx, r.Client, route, log); err != nil {
		return ctrl.Result{}, err
	}

	rejectAll := func(reason, message string) {
		for _, p := range managed {
			r.setParentStatus(ctx, route, p.parentRef, false, reason, message, allResolved)
		}
	}

	// Use the first managed parent as the primary for the Pangolin resource.
	// Additional parents are explicitly rejected (see status block below).
	primary := managed[0]

	// One Pangolin resource per TCPRoute, bound through the resource-ID label.
	resourceID, reason, err := ensureRouteResource(ctx, r.Client, r.PangolinClient, r.Recorder, route,
		r.routeResource(route, primary.proxyPort, log), log)
	if err != nil {
		log.Error(err, "Failed to ensure Pangolin resource")
		rejectAll(reason, sanitizeEventMessage(err))
		if reason == reasonResourceCreationFailed {
			r.Recorder.Eventf(route, corev1.EventTypeWarning, reason,
				"Failed to create Pangolin resource: %s", sanitizeEventMessage(err))
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}

	resolveReason, resolveMsg, err := r.reconcileTCPTargets(ctx, route, resourceID, primary.siteID, log)
	if err != nil {
		if pangolin.IsSiteGone(err) {
			invalidateGatewaySite(ctx, r.Client, r.Recorder, route, primary.gateway, log)
			rejectAll("SiteGone", "Parent gateway site was deleted; waiting for recreation")
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		log.Error(err, "Failed to reconcile TCP targets")
		rejectAll("TargetError", sanitizeEventMessage(err))
		r.Recorder.Eventf(route, corev1.EventTypeWarning, "TargetError", "Failed to reconcile targets: %s", sanitizeEventMessage(err))
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}

	// Mark the first (primary) parent as Accepted; explicitly reject additional
	// parents because only one site/proxyPort combination is programmed per route.
	for i, p := range managed {
		if i == 0 {
			r.setParentStatus(ctx, route, p.parentRef, true, "Accepted",
				"TCPRoute is configured in Pangolin", refsResolution{Reason: resolveReason, Message: resolveMsg})
		} else {
			r.setParentStatus(ctx, route, p.parentRef, false, "MultipleParentsNotSupported",
				"TCPRoute supports only one active parent; this parent is not programmed", allResolved)
		}
	}
	pruneParentStatuses(ctx, r.Client, r.Log, tcpRouteKind, route, currentParentKeys)
	r.Recorder.Eventf(route, corev1.EventTypeNormal, "Accepted", "TCPRoute configured in Pangolin")
	log.Info("Successfully reconciled TCPRoute", "resourceID", resourceID)
	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

// tcpResourceName is the name of a TCPRoute's Pangolin resource. The prefix
// keeps it from colliding with a GRPCRoute of the same namespace and name.
func tcpResourceName(route *gatewayv1.TCPRoute) string {
	return fmt.Sprintf("tcp-%s-%s", route.Namespace, route.Name)
}

// routeResource describes the Pangolin resource a TCPRoute keeps.
func (r *TCPRouteReconciler) routeResource(route *gatewayv1.TCPRoute, proxyPort int, log logr.Logger) routeResource {
	return routeResource{
		Name: tcpResourceName(route),
		Create: func(ctx context.Context) (string, error) {
			return r.createTCPPangolinResource(ctx, route, proxyPort, log)
		},
		// The Integration API cannot change proxyPort in place, so drift is
		// only reported; correcting it needs manual intervention.
		CheckDrift: func(existing pangolin.Resource) {
			if proxyPort <= 0 {
				return
			}
			if actual, ok := existing.ProxyPort(); ok && actual != proxyPort {
				log.Info("proxyPort drift detected (Integration API does not support PATCH; manual correction needed)",
					"resourceID", existing.ID, "expected", proxyPort, "actual", actual)
			}
		},
	}
}

// resolveTCPListenerPort returns the listener port and true when the parentRef
// maps to a TCP-protocol listener on the gateway. Returns (0, false) when:
//   - sectionName is specified but no listener with that name exists
//   - the matched listener's protocol is not TCPProtocolType
//   - no TCP listener exists at all (when sectionName is absent)
func resolveTCPListenerPort(gateway *gatewayv1.Gateway, parentRef gatewayv1.ParentReference) (int, bool) {
	if parentRef.SectionName != nil {
		for _, listener := range gateway.Spec.Listeners {
			if listener.Name == *parentRef.SectionName {
				if listener.Protocol != gatewayv1.TCPProtocolType {
					return 0, false
				}
				return int(listener.Port), true
			}
		}
		return 0, false // named section not found
	}
	// No sectionName: use the first TCP listener.
	for _, listener := range gateway.Spec.Listeners {
		if listener.Protocol == gatewayv1.TCPProtocolType {
			return int(listener.Port), true
		}
	}
	return 0, false
}

// deleteTCPPangolinResource removes a Pangolin resource by ID and clears the
// route's ResourceIDLabel. 404 errors are treated as already-deleted.
func (r *TCPRouteReconciler) deleteTCPPangolinResource(ctx context.Context, resourceID string, route *gatewayv1.TCPRoute, log logr.Logger) error {
	if err := pangolin.DeleteResourceIfExists(ctx, r.PangolinClient, resourceID); err != nil {
		return fmt.Errorf("failed to delete Pangolin resource %s: %w", resourceID, err)
	}
	original := route.DeepCopy()
	delete(route.Labels, ResourceIDLabel)
	if err := r.Patch(ctx, route, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("failed to clear resource ID label: %w", err)
	}
	log.Info("Deleted Pangolin resource and cleared label", "resourceID", resourceID)
	return nil
}

// createTCPPangolinResource creates a new Pangolin resource for this TCPRoute.
// TCPRoutes use "tcp" mode, indicating a raw TCP passthrough tunnel.
// The siteId field is intentionally omitted from the resource creation payload:
// Pangolin 1.25.3's strict schema does not accept it at resource creation time;
// site association is established through targets instead.
func (r *TCPRouteReconciler) createTCPPangolinResource(
	ctx context.Context,
	route *gatewayv1.TCPRoute,
	proxyPort int,
	log logr.Logger,
) (string, error) {
	resourceName := tcpResourceName(route)

	payload := map[string]any{
		"name": resourceName,
		"mode": "tcp",
	}
	if proxyPort > 0 {
		payload["proxyPort"] = proxyPort
	}

	resourceID, adopted, err := pangolin.CreateOrAdoptResource(ctx, r.PangolinClient, payload)
	if err != nil {
		return "", fmt.Errorf("failed to create Pangolin resource for TCPRoute %s/%s: %w",
			route.Namespace, route.Name, err)
	}
	if adopted {
		log.Info("Adopted existing resource after creation conflict", "resourceID", resourceID)
	}

	log.Info("Created Pangolin resource for TCPRoute", "resourceID", resourceID, "resourceName", resourceName)
	return resourceID, nil
}

// tcpBackendWeightsUnequal returns true when the rule has multiple backends
// with non-zero, non-equal weights. A single backend or nil/equal weights are fine.
func tcpBackendWeightsUnequal(refs []gatewayv1.BackendRef) bool {
	if len(refs) <= 1 {
		return false
	}
	var reference *int32
	for i := range refs {
		w := refs[i].Weight
		if w == nil || *w == 0 {
			continue
		}
		if reference == nil {
			reference = w
		} else if *w != *reference {
			return true
		}
	}
	return false
}

// reconcileTCPTargets creates Pangolin targets for each backend in the TCPRoute
// rules. Existing matching targets are preserved; stale targets are removed.
// Returns (resolveReason, resolveMsg, err):
//   - resolveReason/resolveMsg: non-empty when backend references could not be
//     fully resolved (e.g. denied ReferenceGrant, missing Service); used to set
//     the RouteConditionResolvedRefs status condition.
//   - err: a retriable API or Kubernetes error.
func (r *TCPRouteReconciler) reconcileTCPTargets(
	ctx context.Context,
	route *gatewayv1.TCPRoute,
	resourceID string,
	siteID int,
	log logr.Logger,
) (resolveReason, resolveMsg string, err error) {
	select {
	case <-ctx.Done():
		return "", "", ctx.Err()
	default:
	}

	var desired []desiredTarget

	setResolveErr := func(reason, msg string) {
		if resolveReason == "" {
			resolveReason = reason
			resolveMsg = msg
		}
	}

	for _, rule := range route.Spec.Rules {
		// Reject rules where backends specify unequal non-zero weights; Pangolin
		// TCP mode does not support weighted traffic distribution.
		if tcpBackendWeightsUnequal(rule.BackendRefs) {
			setResolveErr("UnsupportedValue",
				"unequal backend weights are not supported for TCP mode; all backends must have equal weights")
			continue
		}

		for _, backendRef := range rule.BackendRefs {
			// Skip zero-weight backends — they should not receive traffic.
			if backendRef.Weight != nil && *backendRef.Weight == 0 {
				log.V(1).Info("Skipping zero-weight backend", "backend", backendRef.Name)
				continue
			}

			// Only core (group="") Services are supported for TCP routing.
			if backendRef.Group != nil && string(*backendRef.Group) != "" {
				log.Info("Unsupported backend group, skipping", "group", string(*backendRef.Group), "backend", backendRef.Name)
				setResolveErr(string(gatewayv1.RouteReasonInvalidKind),
					fmt.Sprintf("unsupported backend group %q for backend %s", string(*backendRef.Group), backendRef.Name))
				continue
			}
			if backendRef.Kind != nil && string(*backendRef.Kind) != "Service" {
				log.Info("Unsupported backend kind, skipping", "kind", string(*backendRef.Kind), "backend", backendRef.Name)
				setResolveErr(string(gatewayv1.RouteReasonInvalidKind),
					fmt.Sprintf("unsupported backend kind %q for backend %s", string(*backendRef.Kind), backendRef.Name))
				continue
			}

			if backendRef.Port == nil {
				log.Error(nil, "BackendRef missing required Port, skipping", "backend", string(backendRef.Name))
				setResolveErr(string(gatewayv1.RouteReasonBackendNotFound),
					fmt.Sprintf("backend %s is missing required Port", backendRef.Name))
				continue
			}

			svcNS := route.Namespace
			if backendRef.Namespace != nil {
				svcNS = string(*backendRef.Namespace)
			}

			// ReferenceGrant check for cross-namespace Service references.
			// On explicit denial (allowed=false, err=nil) the backend is skipped
			// and orphan cleanup will remove any previously-created target.
			if svcNS != route.Namespace {
				allowed, refErr := r.checkReferenceGrant(ctx, route.Namespace, svcNS, backendRef.Name)
				if refErr != nil {
					return "", "", fmt.Errorf("failed to check ReferenceGrant for %s/%s: %w", svcNS, backendRef.Name, refErr)
				}
				if !allowed {
					log.Info("ReferenceGrant denied, skipping backend", "namespace", svcNS, "service", backendRef.Name)
					setResolveErr(string(gatewayv1.RouteReasonRefNotPermitted),
						fmt.Sprintf("ReferenceGrant does not permit reference from %s to %s/%s",
							route.Namespace, svcNS, backendRef.Name))
					continue
				}
			}

			select {
			case <-ctx.Done():
				return "", "", ctx.Err()
			default:
			}

			// A missing or headless Service is skipped; orphan cleanup then
			// removes any target previously created for it.
			svc, issue, svcErr := lookupBackendService(ctx, r.Client, route.Namespace, backendRef)
			if svcErr != nil {
				return "", "", svcErr
			}
			if issue != nil {
				log.Info("Backend Service cannot be used, skipping", "service", backendRef.Name, "namespace", svcNS, "reason", issue.Message)
				setResolveErr(string(issue.Reason), issue.Message)
				continue
			}
			ip := svc.Spec.ClusterIP

			// Verify the service exposes a matching TCP port before creating a target.
			portNum := int(*backendRef.Port)
			hasPort := false
			for _, sp := range svc.Spec.Ports {
				if int(sp.Port) == portNum && (sp.Protocol == "" || sp.Protocol == corev1.ProtocolTCP) {
					hasPort = true
					break
				}
			}
			if !hasPort {
				log.Info("Service has no matching TCP port, skipping", "service", backendRef.Name, "port", portNum)
				setResolveErr(string(gatewayv1.RouteReasonBackendNotFound),
					fmt.Sprintf("service %s/%s has no TCP port %d", svcNS, backendRef.Name, portNum))
				continue
			}

			desired = append(desired, desiredTarget{IP: ip, Port: portNum})
		}
	}

	// A TCPRoute has its own Pangolin resource, so it owns every target on it.
	// Disabled targets are replaced so backends are reliably in service.
	result, err := syncTargets(ctx, r.PangolinClient, resourceID, siteID, desired, ownsWholeResource(), log)
	if err != nil {
		return "", "", err
	}
	if len(result.DeleteFailures) > 0 {
		return "", "", fmt.Errorf("failed to delete orphaned TCP targets: %w", stderrors.Join(result.DeleteFailures...))
	}
	return resolveReason, resolveMsg, nil
}

// checkReferenceGrant verifies that a ReferenceGrant in toNamespace permits
// a TCPRoute in fromNamespace to reference the named Service.
// Returns (true, nil) when permitted, (false, nil) when explicitly denied
// (no matching grant), and (false, err) on a lookup failure.
func (r *TCPRouteReconciler) checkReferenceGrant(
	ctx context.Context,
	fromNamespace, toNamespace string,
	svcName gatewayv1.ObjectName,
) (bool, error) {
	var grants gatewayv1beta1.ReferenceGrantList
	if err := r.List(ctx, &grants, client.InNamespace(toNamespace)); err != nil {
		return false, fmt.Errorf("failed to list ReferenceGrants in %s: %w", toNamespace, err)
	}
	for _, grant := range grants.Items {
		for _, from := range grant.Spec.From {
			if string(from.Group) == gatewayv1.GroupName &&
				string(from.Kind) == "TCPRoute" &&
				string(from.Namespace) == fromNamespace {
				for _, to := range grant.Spec.To {
					// Core API group is represented as empty string only, not "core".
					if string(to.Group) == "" && string(to.Kind) == "Service" {
						if to.Name == nil || *to.Name == svcName {
							return true, nil
						}
					}
				}
			}
		}
	}
	return false, nil
}

// SetupWithManager registers the TCPRoute controller with the manager.
func (r *TCPRouteReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Allow updates that set DeletionTimestamp to pass even though they do not
	// change the Generation (so the finalizer cleanup loop is triggered).
	deletionTrigger := predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return false },
		DeleteFunc:  func(e event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld.GetDeletionTimestamp().IsZero() &&
				!e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("tcproute").
		For(&gatewayv1.TCPRoute{},
			builder.WithPredicates(predicate.Or(
				predicate.GenerationChangedPredicate{},
				deletionTrigger,
			)),
		).
		// Enqueue all TCPRoutes whose parent Gateway changed (e.g. site ID label added).
		Watches(&gatewayv1.Gateway{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				var routes gatewayv1.TCPRouteList
				if err := mgr.GetClient().List(ctx, &routes); err != nil {
					return nil
				}
				var reqs []reconcile.Request
				for _, route := range routes.Items {
					for _, ref := range route.Spec.ParentRefs {
						ns := route.Namespace
						if ref.Namespace != nil {
							ns = string(*ref.Namespace)
						}
						if string(ref.Name) == obj.GetName() && ns == obj.GetNamespace() {
							reqs = append(reqs, reconcile.Request{
								NamespacedName: types.NamespacedName{
									Name:      route.Name,
									Namespace: route.Namespace,
								},
							})
						}
					}
				}
				return reqs
			}),
		).
		// Enqueue all TCPRoutes referencing a Service whose ClusterIP changed.
		Watches(&corev1.Service{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				var routes gatewayv1.TCPRouteList
				if err := mgr.GetClient().List(ctx, &routes); err != nil {
					return nil
				}
				var reqs []reconcile.Request
				for _, route := range routes.Items {
					for _, rule := range route.Spec.Rules {
						for _, ref := range rule.BackendRefs {
							ns := route.Namespace
							if ref.Namespace != nil {
								ns = string(*ref.Namespace)
							}
							if string(ref.Name) == obj.GetName() && ns == obj.GetNamespace() {
								reqs = append(reqs, reconcile.Request{
									NamespacedName: types.NamespacedName{
										Name:      route.Name,
										Namespace: route.Namespace,
									},
								})
							}
						}
					}
				}
				return reqs
			}),
		).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.Config.MaxConcurrentReconciles,
			RateLimiter:             buildRateLimiter(r.Config),
		}).
		Complete(r)
}
