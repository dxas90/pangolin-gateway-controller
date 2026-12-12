package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The Gateway site binding is the contract between a Gateway and its Pangolin
// site. Several reconcilers meet on it: the Gateway reconciler creates the
// site and writes the binding, the Newt reconciler reads it to run the tunnel,
// and the route reconcilers read the site ID and invalidate it when Pangolin
// says the site is gone. Everything they must agree on lives here: the names
// derived from a Gateway, the label holding the site ID, and the layout of the
// newt credentials Secret.

// Keys of the newt credentials Secret. The newt container reads its
// environment from these, so they are also its environment variable names.
const (
	newtEndpointKey = "PANGOLIN_ENDPOINT"
	newtIDKey       = "NEWT_ID"
	newtSecretKey   = "NEWT_SECRET"
)

// siteNameFor is the name of a Gateway's Pangolin site.
func siteNameFor(gateway *gatewayv1.Gateway) string {
	return fmt.Sprintf("pgc-%s", gateway.Name)
}

// newtCredentialsSecretName is the name of the Secret holding a Gateway's
// newt credentials.
func newtCredentialsSecretName(gateway *gatewayv1.Gateway) string {
	return fmt.Sprintf("%s-newt-cred", gateway.Name)
}

// newtWorkloadName is the name of a Gateway's newt Deployment and Service.
func newtWorkloadName(gateway *gatewayv1.Gateway) string {
	return fmt.Sprintf("%s-newt", gateway.Name)
}

// gatewaySiteID returns the ID of the Pangolin site a Gateway is bound to, or
// "" if it has none yet.
func gatewaySiteID(gateway *gatewayv1.Gateway) string {
	return gateway.Labels[SiteIDLabel]
}

// bindGatewaySite records on the Gateway which Pangolin site it is bound to.
func bindGatewaySite(ctx context.Context, c client.Client, gateway *gatewayv1.Gateway, siteID int) error {
	original := gateway.DeepCopy()
	if gateway.Labels == nil {
		gateway.Labels = make(map[string]string)
	}
	gateway.Labels[SiteIDLabel] = strconv.Itoa(siteID)
	return c.Patch(ctx, gateway, client.MergeFrom(original))
}

// invalidateGatewaySite reacts to Pangolin reporting that a Gateway's site no
// longer exists: it clears the binding, which makes the Gateway reconciler
// recreate the site straight away. reporter is the object the event is
// recorded on (the route that noticed).
func invalidateGatewaySite(
	ctx context.Context,
	c client.Client,
	recorder record.EventRecorder,
	reporter client.Object,
	gateway *gatewayv1.Gateway,
	log logr.Logger,
) {
	siteID := gatewaySiteID(gateway)
	log.Info("Site deleted from Pangolin, clearing gateway site-id to trigger immediate recreation", "siteID", siteID)
	recorder.Eventf(reporter, corev1.EventTypeWarning, "SiteGone", "Pangolin site %s was deleted; triggering gateway reconcile", siteID)
	original := gateway.DeepCopy()
	delete(gateway.Labels, SiteIDLabel)
	if err := c.Patch(ctx, gateway, client.MergeFrom(original)); err != nil {
		log.Error(err, "Failed to clear gateway site-id label")
	}
}

// restartNewt rolls a Gateway's newt Deployment so its pods pick up changed
// credentials. Kubernetes does not restart pods when a Secret referenced
// through SecretKeyRef changes, so the pod template is bumped explicitly. A
// Deployment that does not exist yet needs no restart.
func restartNewt(ctx context.Context, c client.Client, gateway *gatewayv1.Gateway, log logr.Logger) {
	name := newtWorkloadName(gateway)
	deployment := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: gateway.Namespace, Name: name}, deployment); err != nil {
		if !errors.IsNotFound(err) {
			log.Error(err, "Failed to get newt deployment for restart", "deployment", name)
		}
		return
	}
	patch := client.MergeFrom(deployment.DeepCopy())
	if deployment.Spec.Template.Annotations == nil {
		deployment.Spec.Template.Annotations = make(map[string]string)
	}
	deployment.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = time.Now().UTC().Format(time.RFC3339)
	if err := c.Patch(ctx, deployment, patch); err != nil {
		log.Error(err, "Failed to restart newt deployment", "deployment", name)
		return
	}
	log.Info("Triggered newt deployment restart", "deployment", name)
}
