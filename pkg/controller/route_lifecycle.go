package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/dxas90/pangolin-gateway-controller/pkg/config"
	"github.com/dxas90/pangolin-gateway-controller/pkg/metrics"
	"github.com/dxas90/pangolin-gateway-controller/pkg/pangolin"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The route lifecycle is everything HTTPRoute, GRPCRoute and TCPRoute
// reconciliation have in common: fetching the route, the finalizer, outcome
// metrics, resolving a parentRef to a Gateway with a Pangolin site, writing
// per-parent status, and keeping the one-resource-per-route binding alive.
// A route kind supplies only what is particular to it: the Pangolin state it
// wants, and how to release that state on delete.

// routeKind describes a Gateway API route type to the route lifecycle.
type routeKind[T client.Object] struct {
	// Kind is the API kind, e.g. "HTTPRoute".
	Kind string
	// Label is the metric label and log key, e.g. "httproute".
	Label string
	// New returns an empty route to fetch into.
	New func() T
	// Status returns the route's status block.
	Status func(T) *gatewayv1.RouteStatus
}

var (
	httpRouteKind = routeKind[*gatewayv1.HTTPRoute]{
		Kind: "HTTPRoute", Label: "httproute",
		New:    func() *gatewayv1.HTTPRoute { return &gatewayv1.HTTPRoute{} },
		Status: func(r *gatewayv1.HTTPRoute) *gatewayv1.RouteStatus { return &r.Status.RouteStatus },
	}
	grpcRouteKind = routeKind[*gatewayv1.GRPCRoute]{
		Kind: "GRPCRoute", Label: "grpcroute",
		New:    func() *gatewayv1.GRPCRoute { return &gatewayv1.GRPCRoute{} },
		Status: func(r *gatewayv1.GRPCRoute) *gatewayv1.RouteStatus { return &r.Status.RouteStatus },
	}
	tcpRouteKind = routeKind[*gatewayv1.TCPRoute]{
		Kind: "TCPRoute", Label: "tcproute",
		New:    func() *gatewayv1.TCPRoute { return &gatewayv1.TCPRoute{} },
		Status: func(r *gatewayv1.TCPRoute) *gatewayv1.RouteStatus { return &r.Status.RouteStatus },
	}
)

// routeSteps are the kind-specific parts of one reconcile.
type routeSteps[T client.Object] struct {
	// Reconcile makes Pangolin match the route.
	Reconcile func(ctx context.Context, route T, log logr.Logger) (ctrl.Result, error)
	// Release removes the route's Pangolin state when the route is deleted.
	// The finalizer is removed only once it returns nil.
	Release func(ctx context.Context, route T, log logr.Logger) error
	// Observe, if set, runs once the route has been fetched (for gauges).
	Observe func(ctx context.Context, route T)
	// DeferFinalizer leaves adding the finalizer to Reconcile, for kinds that
	// must first establish that the route is theirs to manage.
	DeferFinalizer bool
}

// runRoute is the reconcile entry point shared by every route kind.
func runRoute[T client.Object](
	ctx context.Context,
	c client.Client,
	baseLog logr.Logger,
	req ctrl.Request,
	kind routeKind[T],
	steps routeSteps[T],
) (ctrl.Result, error) {
	startTime := time.Now()
	log := baseLog.WithValues(kind.Label, req.NamespacedName)
	log.Info("Reconciling " + kind.Kind)
	defer func() {
		metrics.ReconcileDuration.WithLabelValues(kind.Label).Observe(time.Since(startTime).Seconds())
	}()
	outcome := func(o string) { metrics.ReconcileTotal.WithLabelValues(kind.Label, o).Inc() }

	ctx, cancel := context.WithTimeout(ctx, ReconcileTimeout)
	defer cancel()

	route := kind.New()
	if err := c.Get(ctx, req.NamespacedName, route); err != nil {
		if errors.IsNotFound(err) {
			log.V(1).Info(kind.Kind + " resource not found, likely deleted")
			outcome("not_found")
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get "+kind.Kind)
		outcome("error")
		return ctrl.Result{}, err
	}

	if steps.Observe != nil {
		steps.Observe(ctx, route)
	}

	if !route.GetDeletionTimestamp().IsZero() {
		result, err := finalizeRoute(ctx, c, route, log, steps.Release)
		if err != nil {
			outcome("error")
		} else {
			outcome("deleted")
		}
		return result, err
	}

	if !steps.DeferFinalizer {
		if err := ensureRouteFinalizer(ctx, c, route, log); err != nil {
			outcome("error")
			return ctrl.Result{}, err
		}
	}

	result, err := steps.Reconcile(ctx, route, log)
	switch {
	case err != nil:
		outcome("error")
	case result.RequeueAfter > 0:
		outcome("requeue")
	default:
		outcome("success")
	}
	return result, err
}

// ensureRouteFinalizer adds the controller's finalizer if it is missing.
func ensureRouteFinalizer(ctx context.Context, c client.Client, route client.Object, log logr.Logger) error {
	if controllerutil.ContainsFinalizer(route, FinalizerName) {
		return nil
	}
	original := route.DeepCopyObject().(client.Object)
	controllerutil.AddFinalizer(route, FinalizerName)
	if err := c.Patch(ctx, route, client.MergeFrom(original)); err != nil {
		log.Error(err, "Failed to add finalizer")
		return err
	}
	return nil
}

// finalizeRoute releases a deleted route's Pangolin state and then removes
// the finalizer. The finalizer stays, and the delete is retried, for as long
// as release fails.
func finalizeRoute[T client.Object](
	ctx context.Context,
	c client.Client,
	route T,
	log logr.Logger,
	release func(ctx context.Context, route T, log logr.Logger) error,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(route, FinalizerName) {
		return ctrl.Result{}, nil
	}
	if err := release(ctx, route, log); err != nil {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}
	original := route.DeepCopyObject().(client.Object)
	controllerutil.RemoveFinalizer(route, FinalizerName)
	if err := c.Patch(ctx, route, client.MergeFrom(original)); err != nil {
		log.Error(err, "Failed to remove finalizer")
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// gatewayClassOf returns the GatewayClass this controller manages. Empty
// means "do not filter by class".
func gatewayClassOf(cfg *config.ControllerConfig) string {
	if cfg == nil {
		return ""
	}
	return cfg.GatewayClassName
}

// --- parent resolution -----------------------------------------------------

// parentState says how far a parentRef got towards a usable Pangolin site.
type parentState int

const (
	// parentReady: the Gateway is ours and has a Pangolin site.
	parentReady parentState = iota
	// parentNotOurs: the parentRef is not a Gateway of this controller's
	// class. No status may be written for it.
	parentNotOurs
	// parentNotFound: the Gateway does not exist (or could not be read).
	parentNotFound
	// parentNotReady: the Gateway is ours but has no Pangolin site yet.
	parentNotReady
)

// routeParent is a parentRef resolved to its Gateway.
type routeParent struct {
	Ref     gatewayv1.ParentReference
	Gateway *gatewayv1.Gateway
	// SiteID is the Gateway's Pangolin site, set when the state is parentReady.
	SiteID string
}

// resolveRouteParent resolves one parentRef of a route in routeNamespace.
// The error is only set alongside parentNotFound, and is the lookup failure.
func resolveRouteParent(
	ctx context.Context,
	c client.Client,
	routeNamespace string,
	ref gatewayv1.ParentReference,
	gatewayClass string,
) (routeParent, parentState, error) {
	parent := routeParent{Ref: ref}

	// Default Group is gateway.networking.k8s.io and default Kind is Gateway;
	// a parentRef naming anything else is for some other implementation.
	if ref.Group != nil && string(*ref.Group) != gatewayv1.GroupName {
		return parent, parentNotOurs, nil
	}
	if ref.Kind != nil && string(*ref.Kind) != "Gateway" {
		return parent, parentNotOurs, nil
	}

	namespace := routeNamespace
	if ref.Namespace != nil {
		namespace = string(*ref.Namespace)
	}
	gateway := &gatewayv1.Gateway{}
	if err := c.Get(ctx, types.NamespacedName{Name: string(ref.Name), Namespace: namespace}, gateway); err != nil {
		return parent, parentNotFound, err
	}
	parent.Gateway = gateway

	if gatewayClass != "" && string(gateway.Spec.GatewayClassName) != gatewayClass {
		return parent, parentNotOurs, nil
	}

	parent.SiteID = gatewaySiteID(gateway)
	if parent.SiteID == "" {
		return parent, parentNotReady, nil
	}
	return parent, parentReady, nil
}

// --- parent status -----------------------------------------------------------

// parentCondition is what a route reports about one of its parents.
type parentCondition struct {
	Accepted bool
	Reason   string
	Message  string
	// Refs, when set, also reports the ResolvedRefs condition.
	Refs *refsResolution
}

// refsResolution is the outcome of resolving a route's backend references.
// The zero value means every reference resolved.
type refsResolution struct {
	Reason  string
	Message string
}

// parentRefKey identifies a ParentReference by (namespace, name, sectionName,
// port), so that two parentRefs to different listeners of one Gateway keep
// separate status entries.
func parentRefKey(pr gatewayv1.ParentReference) string {
	ns := ""
	if pr.Namespace != nil {
		ns = string(*pr.Namespace)
	}
	section := ""
	if pr.SectionName != nil {
		section = string(*pr.SectionName)
	}
	port := ""
	if pr.Port != nil {
		port = strconv.Itoa(int(*pr.Port))
	}
	return ns + "/" + string(pr.Name) + "/" + section + "/" + port
}

func ownsParentStatus(ps gatewayv1.RouteParentStatus, key string) bool {
	return string(ps.ControllerName) == ControllerName && parentRefKey(ps.ParentRef) == key
}

// writeParentStatus records what this controller has to say about one parent
// of a route, replacing its own previous entry for that parent and leaving
// other controllers' entries alone. observedGeneration comes from the route
// as it was reconciled, not from a fresh read, so a generation is never
// reported before it has been processed. Failures are logged, not returned:
// status is rewritten on the next reconcile.
func writeParentStatus[T client.Object](
	ctx context.Context,
	c client.Client,
	log logr.Logger,
	kind routeKind[T],
	route T,
	parentRef gatewayv1.ParentReference,
	cond parentCondition,
) {
	key := client.ObjectKeyFromObject(route)
	parentKey := parentRefKey(parentRef)
	generation := route.GetGeneration()

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := kind.New()
		if err := c.Get(ctx, key, current); err != nil {
			return err
		}
		status := kind.Status(current)

		now := metav1.Now()
		accepted := metav1.Condition{
			Type:               string(gatewayv1.RouteConditionAccepted),
			Status:             metav1.ConditionFalse,
			Reason:             cond.Reason,
			Message:            cond.Message,
			ObservedGeneration: generation,
			LastTransitionTime: now,
		}
		if cond.Accepted {
			accepted.Status = metav1.ConditionTrue
		}
		conditions := []metav1.Condition{accepted}

		if cond.Refs != nil {
			resolved := metav1.Condition{
				Type:               string(gatewayv1.RouteConditionResolvedRefs),
				Status:             metav1.ConditionTrue,
				Reason:             string(gatewayv1.RouteReasonResolvedRefs),
				Message:            "All backend references are resolved",
				ObservedGeneration: generation,
				LastTransitionTime: now,
			}
			if cond.Refs.Reason != "" {
				resolved.Status = metav1.ConditionFalse
				resolved.Reason = cond.Refs.Reason
				resolved.Message = cond.Refs.Message
			}
			conditions = append(conditions, resolved)
		}

		index := -1
		for i, ps := range status.Parents {
			if ownsParentStatus(ps, parentKey) {
				index = i
				break
			}
		}

		// A condition's LastTransitionTime only moves when its status does.
		if index >= 0 {
			for i := range conditions {
				for _, existing := range status.Parents[index].Conditions {
					if existing.Type == conditions[i].Type && existing.Status == conditions[i].Status {
						conditions[i].LastTransitionTime = existing.LastTransitionTime
					}
				}
			}
		}

		entry := gatewayv1.RouteParentStatus{
			ParentRef:      parentRef,
			ControllerName: gatewayv1.GatewayController(ControllerName),
			Conditions:     conditions,
		}
		if index >= 0 {
			status.Parents[index] = entry
		} else {
			status.Parents = append(status.Parents, entry)
		}
		return c.Status().Update(ctx, current)
	})
	if err != nil {
		log.Error(err, "Failed to update "+kind.Kind+" status")
	}
}

// pruneParentStatuses removes this controller's status entries for parents
// that are no longer in the route's spec (keep holds the parentRefKey of each
// current parentRef). Entries owned by other controllers are preserved.
func pruneParentStatuses[T client.Object](
	ctx context.Context,
	c client.Client,
	log logr.Logger,
	kind routeKind[T],
	route T,
	keep map[string]bool,
) {
	key := client.ObjectKeyFromObject(route)

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := kind.New()
		if err := c.Get(ctx, key, current); err != nil {
			return err
		}
		status := kind.Status(current)

		var kept []gatewayv1.RouteParentStatus
		changed := false
		for _, ps := range status.Parents {
			if string(ps.ControllerName) == ControllerName && !keep[parentRefKey(ps.ParentRef)] {
				changed = true
				continue
			}
			kept = append(kept, ps)
		}
		if !changed {
			return nil
		}
		status.Parents = kept
		return c.Status().Update(ctx, current)
	})
	if err != nil {
		log.Error(err, "Failed to prune stale "+kind.Kind+" parent statuses")
	}
}

// --- one resource per route --------------------------------------------------

// setResourceIDLabel records the Pangolin resource a route is bound to.
func setResourceIDLabel(ctx context.Context, c client.Client, route client.Object, resourceID string) error {
	original := route.DeepCopyObject().(client.Object)
	labels := route.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ResourceIDLabel] = resourceID
	route.SetLabels(labels)
	return c.Patch(ctx, route, client.MergeFrom(original))
}

// routeResource describes the single Pangolin resource a route kind keeps per
// route (GRPCRoute, TCPRoute).
type routeResource struct {
	// Name is the resource's name in Pangolin, unique to the route.
	Name string
	// Create creates the resource and returns its ID.
	Create func(ctx context.Context) (string, error)
	// CheckDrift, if set, inspects the existing resource. It is informational:
	// the Integration API cannot update these resources in place.
	CheckDrift func(existing pangolin.Resource)
}

// Reasons ensureRouteResource reports when it fails.
const (
	reasonResourceCreationFailed     = "ResourceCreationFailed"
	reasonResourceVerificationFailed = "ResourceVerificationFailed"
)

// ensureRouteResource makes sure the route's Pangolin resource exists and that
// the route's resource-ID label points at it, and returns its ID.
//
//   - No label yet: adopt a resource already carrying the route's name (the
//     label was lost, or a concurrent reconcile won the race), else create one.
//   - Label set and the resource exists: nothing to do beyond a drift check.
//   - Label set but the resource is gone: adopt by name, else recreate.
//
// On failure, reason is the status reason to report.
func ensureRouteResource(
	ctx context.Context,
	c client.Client,
	pc pangolin.ClientInterface,
	recorder record.EventRecorder,
	route client.Object,
	spec routeResource,
	log logr.Logger,
) (resourceID, reason string, err error) {
	bound := route.GetLabels()[ResourceIDLabel]

	resources, listErr := pangolin.FetchResources(ctx, pc)

	if bound == "" {
		if listErr != nil {
			log.V(1).Info("Could not list resources for adopt check, proceeding to create", "error", listErr)
		} else if existing, ok := resources.ByName(spec.Name); ok {
			log.Info("Adopted existing Pangolin resource by name", "resourceID", existing.ID, "name", spec.Name)
			recorder.Eventf(route, corev1.EventTypeNormal, "ResourceAdopted", "Adopted existing Pangolin resource %s", existing.ID)
			if err := setResourceIDLabel(ctx, c, route, existing.ID); err != nil {
				return "", reasonResourceCreationFailed, fmt.Errorf("failed to record resource ID %s on route: %w", existing.ID, err)
			}
			return existing.ID, "", nil
		}

		id, err := spec.Create(ctx)
		if err != nil {
			return "", reasonResourceCreationFailed, err
		}
		if err := setResourceIDLabel(ctx, c, route, id); err != nil {
			return "", reasonResourceCreationFailed, fmt.Errorf("failed to record resource ID %s on route: %w", id, err)
		}
		log.Info("Created Pangolin resource", "resourceID", id)
		recorder.Eventf(route, corev1.EventTypeNormal, "ResourceCreated", "Created Pangolin resource %s", id)
		return id, "", nil
	}

	if listErr != nil {
		// A transient error is not evidence that the resource is gone.
		return "", reasonResourceVerificationFailed, fmt.Errorf("failed to list resources for verification: %w", listErr)
	}

	if existing, ok := resources.ByID(bound); ok {
		if existing.Name != spec.Name {
			log.Info("Resource name drift detected (cannot auto-correct)", "resourceID", bound, "expected", spec.Name, "actual", existing.Name)
		}
		if spec.CheckDrift != nil {
			spec.CheckDrift(existing)
		}
		return bound, "", nil
	}

	// The bound resource was deleted in Pangolin.
	if existing, ok := resources.ByName(spec.Name); ok {
		if err := setResourceIDLabel(ctx, c, route, existing.ID); err != nil {
			return "", reasonResourceVerificationFailed, fmt.Errorf("failed to adopt existing resource %s: %w", existing.ID, err)
		}
		log.Info("Adopted existing resource with matching name after deletion", "resourceID", existing.ID, "name", spec.Name)
		recorder.Eventf(route, corev1.EventTypeWarning, "DriftDetected", "Adopted existing Pangolin resource %s for %s", existing.ID, spec.Name)
		return existing.ID, "", nil
	}

	log.Info("Resource not found in Pangolin, recreating", "resourceID", bound)
	recorder.Eventf(route, corev1.EventTypeWarning, "DriftDetected", "Pangolin resource %s not found, recreating", bound)
	id, err := spec.Create(ctx)
	if err != nil {
		return "", reasonResourceVerificationFailed, fmt.Errorf("failed to recreate resource: %w", err)
	}
	if err := setResourceIDLabel(ctx, c, route, id); err != nil {
		return "", reasonResourceVerificationFailed, fmt.Errorf("failed to patch route with new resource ID: %w", err)
	}
	log.Info("Recreated resource after deletion", "oldResourceID", bound, "newResourceID", id)
	recorder.Eventf(route, corev1.EventTypeNormal, "ResourceRecreated", "Recreated Pangolin resource (old: %s, new: %s)", bound, id)
	return id, "", nil
}

// releaseRouteResource deletes the Pangolin resource a route is bound to, and
// with it the resource's targets.
func releaseRouteResource(ctx context.Context, pc pangolin.ClientInterface, route client.Object, log logr.Logger) error {
	resourceID := route.GetLabels()[ResourceIDLabel]
	if resourceID == "" {
		log.Info("No resource ID found in labels, skipping Pangolin cleanup")
		return nil
	}
	if err := pangolin.DeleteResourceIfExists(ctx, pc, resourceID); err != nil {
		log.Error(err, "Failed to delete resource from Pangolin, will retry", "resourceID", resourceID)
		return err
	}
	log.Info("Deleted Pangolin resource", "resourceID", resourceID)
	return nil
}
