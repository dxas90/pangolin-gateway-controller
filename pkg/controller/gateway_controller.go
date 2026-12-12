// Package controller implements Kubernetes controllers for the Pangolin Gateway integration.
// The GatewayReconciler manages Gateway API resources and creates corresponding Pangolin sites.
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// FinalizerName is the finalizer added to Gateways to ensure cleanup
	FinalizerName = "gateway.pangolin.net/finalizer"

	// ResourceIDLabel binds a GRPCRoute or TCPRoute to its Pangolin resource.
	// HTTPRoutes do not use it: their resources are found by hostname.
	ResourceIDLabel = "gateway.pangolin.net/resource-id"

	// SiteIDLabel stores the Pangolin site ID for the Gateway
	SiteIDLabel = "gateway.pangolin.net/site-id"

	// ControllerName is the identifier for this controller in status updates
	ControllerName = "pangol.in/gateway-controller"

	// GatewayClassName is the GatewayClass this controller manages
	GatewayClassName = "pangolin"

	// ReconcileTimeout is the maximum time allowed for a reconciliation
	ReconcileTimeout = 30 * time.Second
)

// GatewayReconciler reconciles Gateway API resources and manages their
// corresponding Pangolin newt-type sites. It creates sites with names
// following the pattern "pgc-{gateway-name}" and stores credentials
// in Secrets for the newt controller to use.
type GatewayReconciler struct {
	client.Client
	Log             logr.Logger
	Scheme          *runtime.Scheme
	PangolinClient  pangolin.ClientInterface
	ControllerClass string
	NewtEndpoint    string
	Config          *config.ControllerConfig
	Recorder        record.EventRecorder
}

// Reconcile implements the main reconciliation loop for Gateway resources.
// It ensures that a Pangolin newt site exists for each Gateway and stores
// the site credentials in a Secret for the newt VPN pod.
//
// Returns:
//   - ctrl.Result: Indicates if/when reconciliation should be retried
//   - error: Any error encountered during reconciliation
func (r *GatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	startTime := time.Now()
	log := r.Log.WithValues("gateway", req.NamespacedName)
	log.Info("Reconciling Gateway")

	// Track reconciliation metrics
	defer func() {
		duration := time.Since(startTime).Seconds()
		metrics.ReconcileDuration.WithLabelValues("gateway").Observe(duration)
	}()

	ctx, cancel := context.WithTimeout(ctx, ReconcileTimeout)
	defer cancel()

	// Fetch the Gateway instance
	gateway := &gatewayv1.Gateway{}
	if err := r.Get(ctx, req.NamespacedName, gateway); err != nil {
		if errors.IsNotFound(err) {
			log.Info("Gateway resource not found, likely deleted")
			metrics.ReconcileTotal.WithLabelValues("gateway", "not_found").Inc()
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get Gateway")
		metrics.ReconcileTotal.WithLabelValues("gateway", "error").Inc()
		return ctrl.Result{}, err
	}

	// Check if the Gateway is using our GatewayClass
	if string(gateway.Spec.GatewayClassName) != r.ControllerClass {
		log.Info("Gateway is not using our GatewayClass, skipping", "class", gateway.Spec.GatewayClassName)
		metrics.ReconcileTotal.WithLabelValues("gateway", "skipped").Inc()
		return ctrl.Result{}, nil
	}

	// Count actual gateways in namespace for accurate metric
	var gatewayList gatewayv1.GatewayList
	if listErr := r.List(ctx, &gatewayList, client.InNamespace(gateway.Namespace)); listErr == nil {
		metrics.GatewayTotal.WithLabelValues(gateway.Namespace).Set(float64(len(gatewayList.Items)))
	}

	// Handle deletion
	if !gateway.ObjectMeta.DeletionTimestamp.IsZero() {
		result, err := r.handleDelete(ctx, gateway, log)
		if err != nil {
			metrics.ReconcileTotal.WithLabelValues("gateway", "error").Inc()
		} else {
			metrics.ReconcileTotal.WithLabelValues("gateway", "deleted").Inc()
		}
		return result, err
	}

	// Add finalizer if not present
	if !controllerutil.ContainsFinalizer(gateway, FinalizerName) {
		original := gateway.DeepCopy()
		controllerutil.AddFinalizer(gateway, FinalizerName)
		if err := r.Patch(ctx, gateway, client.MergeFrom(original)); err != nil {
			log.Error(err, "Failed to add finalizer")
			metrics.ReconcileTotal.WithLabelValues("gateway", "error").Inc()
			return ctrl.Result{}, err
		}
	}

	// Reconcile the Gateway
	result, err := r.reconcileGateway(ctx, gateway, log)
	if err != nil {
		metrics.ReconcileTotal.WithLabelValues("gateway", "error").Inc()
	} else if result.RequeueAfter > 0 {
		metrics.ReconcileTotal.WithLabelValues("gateway", "requeue").Inc()
	} else {
		metrics.ReconcileTotal.WithLabelValues("gateway", "success").Inc()
	}
	return result, err
}

// handleDelete handles the deletion of a Gateway resource by cleaning up
// Pangolin resources and removing the finalizer.
func (r *GatewayReconciler) handleDelete(ctx context.Context, gateway *gatewayv1.Gateway, log logr.Logger) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(gateway, FinalizerName) {
		return ctrl.Result{}, nil
	}

	log.Info("Deleting Gateway from Pangolin")

	siteIDStr := gatewaySiteID(gateway)
	if siteIDStr != "" {
		siteID, err := strconv.Atoi(siteIDStr)
		if err != nil {
			log.Error(err, "Failed to parse site ID", "siteID", siteIDStr)
		} else {
			// A site that is already gone needs no cleanup.
			if err := pangolin.DeleteSiteIfExists(ctx, r.PangolinClient, siteID); err != nil {
				log.Error(err, "Failed to delete site from Pangolin, will retry", "siteID", siteID)
				return ctrl.Result{RequeueAfter: 30 * time.Second}, err
			}
			log.Info("Deleted site from Pangolin", "siteID", siteID)
		}
	}

	// Remove finalizer
	original := gateway.DeepCopy()
	controllerutil.RemoveFinalizer(gateway, FinalizerName)
	if err := r.Patch(ctx, gateway, client.MergeFrom(original)); err != nil {
		log.Error(err, "Failed to remove finalizer")
		return ctrl.Result{}, err
	}

	// Update GatewayTotal metric with accurate remaining count in this namespace
	var remainingGateways gatewayv1.GatewayList
	if listErr := r.List(ctx, &remainingGateways, client.InNamespace(gateway.Namespace)); listErr == nil {
		metrics.GatewayTotal.WithLabelValues(gateway.Namespace).Set(float64(len(remainingGateways.Items)))
	}

	return ctrl.Result{}, nil
}

// reconcileGateway ensures a Pangolin newt site exists for the Gateway and
// creates a Secret with newt credentials. The newt controller will use this
// Secret to deploy a VPN pod that establishes a WireGuard tunnel to Pangolin.
func (r *GatewayReconciler) reconcileGateway(ctx context.Context, gateway *gatewayv1.Gateway, log logr.Logger) (ctrl.Result, error) {
	// Get or create the Pangolin site
	siteID := gatewaySiteID(gateway)

	if siteID == "" {
		// Create new site with newt configuration
		site, err := r.ensureSite(ctx, gateway, log)
		if err != nil {
			log.Error(err, "Failed to ensure site")
			r.updateGatewayStatus(ctx, gateway, gatewayv1.GatewayConditionProgrammed, false, "SiteError", sanitizeEventMessage(err))
			return ctrl.Result{RequeueAfter: 30 * time.Second}, err
		}

		// Create Secret with newt credentials (only if we have credentials;
		// when an existing site was found via ListSites the API doesn't return
		// credentials, so preserve whatever is already in the Secret).
		if site.NewtID != "" {
			if err := r.createNewtCredentialsSecret(ctx, gateway, site); err != nil {
				log.Error(err, "Failed to create newt credentials secret")
				return ctrl.Result{}, err
			}
			// Query the Pangolin server version via the newt auth handshake.
			// This is non-fatal — log the result and continue regardless.
			if r.Config != nil && r.Config.NewtEndpoint != "" {
				if version, verErr := r.PangolinClient.GetServerVersion(ctx, r.Config.NewtEndpoint, site.NewtID, site.Secret); verErr != nil {
					log.Info("Could not determine Pangolin server version", "error", verErr.Error())
				} else {
					log.Info("Connected to Pangolin server", "serverVersion", version)
				}
			}
		} else {
			log.Info("Site already existed in Pangolin; preserving existing newt credentials secret")
		}

		if err := bindGatewaySite(ctx, r.Client, gateway, site.ID); err != nil {
			log.Error(err, "Failed to update Gateway labels")
			return ctrl.Result{}, err
		}

		siteID = gatewaySiteID(gateway)
		r.Recorder.Eventf(gateway, corev1.EventTypeNormal, "SiteCreated", "Pangolin site %s (ID %s) created", siteNameFor(gateway), siteID)
		log.Info("Gateway configured with Pangolin site", "siteID", siteID)
	} else {
		// Verify site still exists in Pangolin, recreate if deleted
		if err := r.verifyOrRecreateSite(ctx, gateway, siteID, log); err != nil {
			log.Error(err, "Failed to verify/recreate site")
			r.updateGatewayStatus(ctx, gateway, gatewayv1.GatewayConditionProgrammed, false, "SiteVerificationFailed", sanitizeEventMessage(err))
			return ctrl.Result{RequeueAfter: 30 * time.Second}, err
		}
	}

	// Update Gateway status
	r.updateGatewayStatus(ctx, gateway, gatewayv1.GatewayConditionProgrammed, true, "Programmed", "Gateway is programmed in Pangolin")
	r.updateGatewayStatus(ctx, gateway, gatewayv1.GatewayConditionAccepted, true, "Accepted", "Gateway has been accepted")

	log.Info("Successfully reconciled Gateway", "siteID", siteID)
	// Requeue after 2 minutes to periodically verify site still exists.
	// Reduced from 15m so site deletions are caught faster as a safety net.
	return ctrl.Result{RequeueAfter: 2 * time.Minute}, nil
}

// ensureSite ensures a Pangolin newt-type site named after the Gateway exists.
// The returned site carries newt credentials only if this call created it: an
// existing site's credentials cannot be read back and are already in the
// Gateway's credentials Secret.
func (r *GatewayReconciler) ensureSite(ctx context.Context, gateway *gatewayv1.Gateway, log logr.Logger) (*pangolin.Site, error) {
	site, created, err := pangolin.EnsureSite(ctx, r.PangolinClient, siteNameFor(gateway))
	if err != nil {
		return nil, err
	}
	if created {
		log.V(1).Info("Created new Pangolin site", "siteID", site.ID, "siteName", site.Name)
	}
	return site, nil
}

// verifyOrRecreateSite checks if the site exists in Pangolin, verifies its
// name matches the expected pattern, and recreates if deleted.
func (r *GatewayReconciler) verifyOrRecreateSite(ctx context.Context, gateway *gatewayv1.Gateway, siteIDStr string, log logr.Logger) error {
	site, found, err := pangolin.FindSite(ctx, r.PangolinClient, siteIDStr)
	if err != nil {
		return err
	}
	if !found {
		log.Info("Site not found in Pangolin, will recreate", "siteID", siteIDStr)
		r.Recorder.Eventf(gateway, corev1.EventTypeWarning, "DriftDetected", "Pangolin site %s not found, recreating", siteIDStr)
		return r.recreateSite(ctx, gateway, siteIDStr, log)
	}

	// Verify site name matches expected pattern
	expectedName := siteNameFor(gateway)
	if site.Name != "" && site.Name != expectedName {
		log.Info("Site name drift detected", "expected", expectedName, "actual", site.Name, "siteID", siteIDStr)
		r.Recorder.Eventf(gateway, corev1.EventTypeWarning, "DriftDetected", "Pangolin site name drifted from %s to %s (cannot auto-correct, site rename not supported)", expectedName, site.Name)
	}

	return nil
}

// recreateSite creates a new Pangolin site for a Gateway after the original was deleted.
func (r *GatewayReconciler) recreateSite(ctx context.Context, gateway *gatewayv1.Gateway, oldSiteIDStr string, log logr.Logger) error {
	newSite, err := r.ensureSite(ctx, gateway, log)
	if err != nil {
		return fmt.Errorf("failed to recreate site: %w", err)
	}

	// Only a newly created site comes with credentials. If a site of this
	// name already existed, the Secret holds the credentials that go with it
	// and must not be overwritten with empty ones.
	rotated := newSite.NewtID != ""
	if rotated {
		if err := r.createNewtCredentialsSecret(ctx, gateway, newSite); err != nil {
			return fmt.Errorf("failed to update credentials secret: %w", err)
		}
	} else {
		log.Info("Site already existed in Pangolin; preserving existing newt credentials secret")
	}

	if err := bindGatewaySite(ctx, r.Client, gateway, newSite.ID); err != nil {
		return fmt.Errorf("failed to update Gateway with new site ID: %w", err)
	}

	if rotated {
		restartNewt(ctx, r.Client, gateway, log)
	}

	log.Info("Recreated site after deletion", "oldSiteID", oldSiteIDStr, "newSiteID", newSite.ID)
	return nil
}

// createNewtCredentialsSecret creates a Kubernetes Secret containing the
// newt VPN credentials (NEWT_ID and NEWT_SECRET). This Secret is owned by
// the Gateway and will be automatically deleted when the Gateway is deleted.
// The newt controller watches for this Secret to deploy the VPN pod.
func (r *GatewayReconciler) createNewtCredentialsSecret(ctx context.Context, gateway *gatewayv1.Gateway, site *pangolin.Site) error {
	secretName := newtCredentialsSecretName(gateway)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: gateway.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "newt",
				"app.kubernetes.io/instance":   gateway.Name,
				"app.kubernetes.io/managed-by": "pangolin-gateway-controller",
			},
		},
		StringData: map[string]string{
			newtEndpointKey: r.NewtEndpoint,
			newtIDKey:       site.NewtID,
			newtSecretKey:   site.Secret,
		},
	}

	if err := controllerutil.SetControllerReference(gateway, secret, r.Scheme); err != nil {
		return fmt.Errorf("failed to set owner reference on secret: %w", err)
	}

	if err := r.Create(ctx, secret); err != nil {
		if errors.IsAlreadyExists(err) {
			// Secret already exists — patch only the data fields so we don't
			// clobber metadata (owner refs, resource version, etc.).
			existing := &corev1.Secret{}
			if getErr := r.Get(ctx, client.ObjectKey{Namespace: secret.Namespace, Name: secret.Name}, existing); getErr != nil {
				return fmt.Errorf("failed to get existing secret: %w", getErr)
			}
			existing.StringData = secret.StringData
			return r.Update(ctx, existing)
		}
		return fmt.Errorf("failed to create secret: %w", err)
	}

	return nil
}

// updateGatewayStatus updates the Gateway status condition with conflict retry.
func (r *GatewayReconciler) updateGatewayStatus(ctx context.Context, gateway *gatewayv1.Gateway, condType gatewayv1.GatewayConditionType, condStatus bool, reason, message string) {
	key := client.ObjectKeyFromObject(gateway)
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &gatewayv1.Gateway{}
		if err := r.Get(ctx, key, current); err != nil {
			return err
		}
		condition := metav1.Condition{
			Type:               string(condType),
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: current.Generation,
			LastTransitionTime: metav1.Now(),
		}
		if condStatus {
			condition.Status = metav1.ConditionTrue
		}
		// Preserve LastTransitionTime if status hasn't changed
		for _, existing := range current.Status.Conditions {
			if existing.Type == condition.Type && existing.Status == condition.Status {
				condition.LastTransitionTime = existing.LastTransitionTime
				break
			}
		}
		found := false
		for i, cond := range current.Status.Conditions {
			if cond.Type == condition.Type {
				current.Status.Conditions[i] = condition
				found = true
				break
			}
		}
		if !found {
			current.Status.Conditions = append(current.Status.Conditions, condition)
		}
		return r.Status().Update(ctx, current)
	}); err != nil {
		r.Log.Error(err, "Failed to update Gateway status")
	}
}

// SetupWithManager registers the controller with the manager to watch Gateway resources
func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Scheme == nil {
		return fmt.Errorf("scheme is required for GatewayReconciler")
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("gateway-site").
		For(&gatewayv1.Gateway{}, builder.WithPredicates(
			predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.LabelChangedPredicate{},
			),
		)).
		Owns(&corev1.Secret{}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.Config.MaxConcurrentReconciles,
			RateLimiter:             buildRateLimiter(r.Config),
		}).
		Complete(r)
}
