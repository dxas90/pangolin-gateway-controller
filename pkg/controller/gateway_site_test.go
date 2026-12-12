package controller

import (
	"context"
	"testing"

	"github.com/dxas90/pangolin-gateway-controller/pkg/config"
	"github.com/dxas90/pangolin-gateway-controller/pkg/pangolin"
	"github.com/dxas90/pangolin-gateway-controller/pkg/testutil"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// These tests drive the Gateway reconciler through Reconcile against an
// in-memory Pangolin and assert on the Gateway site binding it leaves behind:
// the site, the site-ID label, and the newt credentials Secret.

type gatewayWorld struct {
	t   *testing.T
	ctx context.Context
	k8s client.Client
	fp  *testutil.FakePangolin
	r   *GatewayReconciler
}

func newGatewayWorld(t *testing.T, objs ...client.Object) *gatewayWorld {
	t.Helper()
	scheme := makeGatewayTestScheme()
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&gatewayv1.Gateway{}).Build()
	fp := testutil.NewFakePangolin()
	return &gatewayWorld{
		t: t, ctx: context.Background(), k8s: k8s, fp: fp,
		r: &GatewayReconciler{
			Client: k8s, Log: logr.Discard(), Scheme: scheme, PangolinClient: fp,
			ControllerClass: lifecycleClass, NewtEndpoint: "https://pangolin.example.com",
			Config: &config.ControllerConfig{GatewayClassName: lifecycleClass}, Recorder: record.NewFakeRecorder(100),
		},
	}
}

func (w *gatewayWorld) reconcile(name string) {
	w.t.Helper()
	_, err := w.r.Reconcile(w.ctx, request(name))
	require.NoError(w.t, err)
}

func (w *gatewayWorld) gateway(name string) *gatewayv1.Gateway {
	w.t.Helper()
	gw := &gatewayv1.Gateway{}
	require.NoError(w.t, w.k8s.Get(w.ctx, types.NamespacedName{Name: name, Namespace: lifecycleNS}, gw))
	return gw
}

// credentials returns the newt ID and secret stored for a Gateway.
func (w *gatewayWorld) credentials(gw *gatewayv1.Gateway) (id, secret string) {
	w.t.Helper()
	s := &corev1.Secret{}
	require.NoError(w.t, w.k8s.Get(w.ctx, types.NamespacedName{Name: newtCredentialsSecretName(gw), Namespace: lifecycleNS}, s))
	// The fake cluster does not fold StringData into Data the way the API
	// server does; read whichever the writer used.
	read := func(key string) string {
		if v, ok := s.StringData[key]; ok {
			return v
		}
		return string(s.Data[key])
	}
	return read(newtIDKey), read(newtSecretKey)
}

func (w *gatewayWorld) siteNamed(name string) (pangolin.Site, bool) {
	sites, err := w.fp.ListSites(w.ctx)
	require.NoError(w.t, err)
	for _, s := range sites {
		if s.Name == name {
			return s, true
		}
	}
	return pangolin.Site{}, false
}

func TestGatewaySite_CreatesSiteBindingAndCredentials(t *testing.T) {
	w := newGatewayWorld(t, gatewayWith("gw", lifecycleClass, ""))

	w.reconcile("gw")

	site, ok := w.siteNamed("pgc-gw")
	require.True(t, ok, "the site is named after the Gateway")
	gw := w.gateway("gw")
	assert.Equal(t, testutilItoa(site.ID), gatewaySiteID(gw))
	id, secret := w.credentials(gw)
	assert.NotEmpty(t, id, "credentials from PickSiteDefaults are kept even though CreateSite does not return them")
	assert.NotEmpty(t, secret)
}

func TestGatewaySite_ReconcileIsIdempotent(t *testing.T) {
	w := newGatewayWorld(t, gatewayWith("gw", lifecycleClass, ""))

	w.reconcile("gw")
	firstID, firstSecret := w.credentials(w.gateway("gw"))
	w.reconcile("gw")
	w.reconcile("gw")

	assert.Equal(t, 1, w.fp.Calls("CreateSite"))
	id, secret := w.credentials(w.gateway("gw"))
	assert.Equal(t, firstID, id)
	assert.Equal(t, firstSecret, secret)
}

func TestGatewaySite_IgnoresGatewayOfAnotherClass(t *testing.T) {
	w := newGatewayWorld(t, gatewayWith("gw", "someone-else", ""))

	w.reconcile("gw")

	assert.Equal(t, 0, w.fp.Calls("CreateSite"))
	assert.Empty(t, gatewaySiteID(w.gateway("gw")))
}

func TestGatewaySite_SiteDeletedInPangolinIsRecreatedWithNewCredentials(t *testing.T) {
	gw := gatewayWith("gw", lifecycleClass, "")
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: newtWorkloadName(gw), Namespace: lifecycleNS}}
	w := newGatewayWorld(t, gw, deployment)
	w.reconcile("gw")
	oldSite, _ := w.siteNamed("pgc-gw")
	oldID, _ := w.credentials(w.gateway("gw"))
	require.NoError(t, w.fp.DeleteSite(w.ctx, oldSite.ID))

	w.reconcile("gw")

	newSite, ok := w.siteNamed("pgc-gw")
	require.True(t, ok)
	assert.NotEqual(t, oldSite.ID, newSite.ID)
	current := w.gateway("gw")
	assert.Equal(t, testutilItoa(newSite.ID), gatewaySiteID(current))
	newID, _ := w.credentials(current)
	assert.NotEqual(t, oldID, newID, "the new site's credentials replace the old ones")

	restarted := &appsv1.Deployment{}
	require.NoError(t, w.k8s.Get(w.ctx, types.NamespacedName{Name: newtWorkloadName(gw), Namespace: lifecycleNS}, restarted))
	assert.NotEmpty(t, restarted.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"],
		"newt is restarted so it picks up the rotated credentials")
}

// A Gateway whose bound site ID no longer exists, while a site of the right
// name does: the existing site is adopted. Its credentials cannot be read back
// from Pangolin, so the Secret must be left exactly as it is and newt must not
// be restarted onto empty credentials.
func TestGatewaySite_AdoptingExistingSiteKeepsCredentials(t *testing.T) {
	gw := gatewayWith("gw", lifecycleClass, "")
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: newtWorkloadName(gw), Namespace: lifecycleNS}}
	w := newGatewayWorld(t, gw, deployment)
	w.reconcile("gw")
	site, _ := w.siteNamed("pgc-gw")
	wantID, wantSecret := w.credentials(w.gateway("gw"))

	// Point the Gateway at a site ID that does not exist.
	stale := w.gateway("gw")
	stale.Labels[SiteIDLabel] = "999999"
	require.NoError(t, w.k8s.Update(w.ctx, stale))

	w.reconcile("gw")

	current := w.gateway("gw")
	assert.Equal(t, testutilItoa(site.ID), gatewaySiteID(current), "rebound to the existing site")
	assert.Equal(t, 1, w.fp.Calls("CreateSite"), "no second site")
	gotID, gotSecret := w.credentials(current)
	assert.Equal(t, wantID, gotID, "credentials are preserved")
	assert.Equal(t, wantSecret, gotSecret)

	untouched := &appsv1.Deployment{}
	require.NoError(t, w.k8s.Get(w.ctx, types.NamespacedName{Name: newtWorkloadName(gw), Namespace: lifecycleNS}, untouched))
	assert.Empty(t, untouched.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"])
}

func TestGatewaySite_DeleteRemovesSite(t *testing.T) {
	w := newGatewayWorld(t, gatewayWith("gw", lifecycleClass, ""))
	w.reconcile("gw")
	require.NoError(t, w.k8s.Delete(w.ctx, w.gateway("gw")))

	w.reconcile("gw")

	_, ok := w.siteNamed("pgc-gw")
	assert.False(t, ok)
}

func TestGatewaySite_DeleteToleratesSiteAlreadyGone(t *testing.T) {
	w := newGatewayWorld(t, gatewayWith("gw", lifecycleClass, ""))
	w.reconcile("gw")
	site, _ := w.siteNamed("pgc-gw")
	require.NoError(t, w.fp.DeleteSite(w.ctx, site.ID))
	require.NoError(t, w.k8s.Delete(w.ctx, w.gateway("gw")))

	_, err := w.r.Reconcile(w.ctx, request("gw"))
	require.NoError(t, err, "a site that is already gone does not block Gateway deletion")
}

func testutilItoa(i int) string { return numericToString(i) }
