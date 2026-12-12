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
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// These tests drive the route reconcilers through Reconcile against an
// in-memory Pangolin and a fake cluster, and assert on the state both end up
// in. They cover what the route kinds share (the route lifecycle) and the
// seams where each kind plugs in.

const (
	lifecycleNS    = "default"
	lifecycleClass = "pangolin"
)

type routeWorld struct {
	t      *testing.T
	ctx    context.Context
	k8s    client.Client
	fp     *testutil.FakePangolin
	http   *HTTPRouteReconciler
	grpc   *GRPCRouteReconciler
	tcp    *TCPRouteReconciler
	events *record.FakeRecorder
}

func newRouteWorld(t *testing.T, objs ...client.Object) *routeWorld {
	t.Helper()
	scheme := makeGatewayTestScheme()
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&gatewayv1.HTTPRoute{}, &gatewayv1.GRPCRoute{}, &gatewayv1.TCPRoute{}).
		Build()
	fp := testutil.NewFakePangolin()
	fp.SeedDomains(map[string]interface{}{"baseDomain": "example.com", "domainId": "d1"})
	cfg := &config.ControllerConfig{GatewayClassName: lifecycleClass}
	events := record.NewFakeRecorder(200)
	log := logr.Discard()
	return &routeWorld{
		t: t, ctx: context.Background(), k8s: k8s, fp: fp, events: events,
		http: &HTTPRouteReconciler{Client: k8s, Log: log, Scheme: scheme, PangolinClient: fp, Config: cfg, Recorder: events},
		grpc: &GRPCRouteReconciler{Client: k8s, Log: log, Scheme: scheme, PangolinClient: fp, Config: cfg, Recorder: events},
		tcp:  &TCPRouteReconciler{Client: k8s, Log: log, Scheme: scheme, PangolinClient: fp, Config: cfg, Recorder: events},
	}
}

func request(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: lifecycleNS}}
}

func (w *routeWorld) get(name string, into client.Object) {
	w.t.Helper()
	require.NoError(w.t, w.k8s.Get(w.ctx, types.NamespacedName{Name: name, Namespace: lifecycleNS}, into))
}

func (w *routeWorld) resourceNamed(name string) (pangolin.Resource, bool) {
	return pangolin.ResourcesFromRaw(w.fp.Resources()).ByName(name)
}

// gatewayWith builds a Gateway of the given class with one TCP listener on
// 5432. A non-empty siteID marks it as having a Pangolin site.
func gatewayWith(name, class, siteID string) *gatewayv1.Gateway {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: lifecycleNS},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(class),
			Listeners: []gatewayv1.Listener{
				{Name: "tcp", Port: 5432, Protocol: gatewayv1.TCPProtocolType},
				{Name: "tcp-alt", Port: 6432, Protocol: gatewayv1.TCPProtocolType},
			},
		},
	}
	if siteID != "" {
		gw.Labels = map[string]string{SiteIDLabel: siteID}
	}
	return gw
}

func service(name, clusterIP string, port int32) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: lifecycleNS},
		Spec: corev1.ServiceSpec{
			ClusterIP: clusterIP,
			Ports:     []corev1.ServicePort{{Port: port, Protocol: corev1.ProtocolTCP}},
		},
	}
}

func backend(svc string, port int32) gatewayv1.BackendRef {
	p := gatewayv1.PortNumber(port)
	return gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{Name: gatewayv1.ObjectName(svc), Port: &p}}
}

func parent(gateway string) gatewayv1.ParentReference {
	return gatewayv1.ParentReference{Name: gatewayv1.ObjectName(gateway)}
}

func parentSection(gateway, section string) gatewayv1.ParentReference {
	s := gatewayv1.SectionName(section)
	return gatewayv1.ParentReference{Name: gatewayv1.ObjectName(gateway), SectionName: &s}
}

func tcpRoute(name string, svc string, parents ...gatewayv1.ParentReference) *gatewayv1.TCPRoute {
	return &gatewayv1.TCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: lifecycleNS, Generation: 1},
		Spec: gatewayv1.TCPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: parents},
			Rules:           []gatewayv1.TCPRouteRule{{BackendRefs: []gatewayv1.BackendRef{backend(svc, 5432)}}},
		},
	}
}

func httpRoute(name, hostname, path, svc string, parents ...gatewayv1.ParentReference) *gatewayv1.HTTPRoute {
	pathType := gatewayv1.PathMatchPathPrefix
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: lifecycleNS, Generation: 1},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: parents},
			Hostnames:       []gatewayv1.Hostname{gatewayv1.Hostname(hostname)},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches:     []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Type: &pathType, Value: &path}}},
				BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: backend(svc, 80)}},
			}},
		},
	}
}

func grpcRoute(name, svc string, parents ...gatewayv1.ParentReference) *gatewayv1.GRPCRoute {
	return &gatewayv1.GRPCRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: lifecycleNS, Generation: 1},
		Spec: gatewayv1.GRPCRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: parents},
			Rules:           []gatewayv1.GRPCRouteRule{{BackendRefs: []gatewayv1.GRPCBackendRef{{BackendRef: backend(svc, 9000)}}}},
		},
	}
}

func condition(parents []gatewayv1.RouteParentStatus, parentIndex int, condType gatewayv1.RouteConditionType) *metav1.Condition {
	if parentIndex >= len(parents) {
		return nil
	}
	for i := range parents[parentIndex].Conditions {
		if parents[parentIndex].Conditions[i].Type == string(condType) {
			return &parents[parentIndex].Conditions[i]
		}
	}
	return nil
}

// --- TCPRoute ----------------------------------------------------------------

func TestTCPRouteLifecycle_ProgramsResourceTargetAndStatus(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)

	result, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter, "a programmed route is re-verified periodically")

	res, ok := w.resourceNamed("tcp-default-pg")
	require.True(t, ok, "resource is named with the tcp- prefix, namespace and route name")
	port, _ := res.ProxyPort()
	assert.Equal(t, 5432, port, "proxyPort comes from the Gateway's TCP listener")
	assert.Equal(t, []string{"10.0.0.5:5432"}, endpoints(w.fp, res.ID))

	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	assert.Equal(t, res.ID, route.Labels[ResourceIDLabel])
	assert.Contains(t, route.Finalizers, FinalizerName)

	require.Len(t, route.Status.Parents, 1)
	assert.Equal(t, ControllerName, string(route.Status.Parents[0].ControllerName))
	accepted := condition(route.Status.Parents, 0, gatewayv1.RouteConditionAccepted)
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Equal(t, int64(1), accepted.ObservedGeneration)
	resolved := condition(route.Status.Parents, 0, gatewayv1.RouteConditionResolvedRefs)
	require.NotNil(t, resolved)
	assert.Equal(t, metav1.ConditionTrue, resolved.Status)
}

func TestTCPRouteLifecycle_ReconcileIsIdempotent(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)

	for i := 0; i < 3; i++ {
		_, err := w.tcp.Reconcile(w.ctx, request("pg"))
		require.NoError(t, err)
	}

	assert.Len(t, w.fp.Resources(), 1)
	assert.Equal(t, 1, w.fp.Calls("CreateResource"))
	assert.Equal(t, 1, w.fp.Calls("CreateTargetRaw"))
	assert.Equal(t, 0, w.fp.Calls("DeleteTarget"))
}

func TestTCPRouteLifecycle_IgnoresGatewayOfAnotherClass(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", "someone-else", "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)

	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	assert.Empty(t, w.fp.Resources())
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	assert.Empty(t, route.Finalizers, "no finalizer on a route that is not ours")
	assert.Empty(t, route.Status.Parents, "no status for another implementation's Gateway")
}

func TestTCPRouteLifecycle_WaitsForGatewaySite(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, ""),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)

	result, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	assert.Empty(t, w.fp.Resources())
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	accepted := condition(route.Status.Parents, 0, gatewayv1.RouteConditionAccepted)
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, "GatewayNotReady", accepted.Reason)
}

func TestTCPRouteLifecycle_SecondParentIsRejected(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parentSection("gw", "tcp"), parentSection("gw", "tcp-alt")),
	)

	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	require.Len(t, route.Status.Parents, 2, "two listeners of one Gateway keep separate status entries")
	assert.Equal(t, metav1.ConditionTrue, condition(route.Status.Parents, 0, gatewayv1.RouteConditionAccepted).Status)
	second := condition(route.Status.Parents, 1, gatewayv1.RouteConditionAccepted)
	assert.Equal(t, metav1.ConditionFalse, second.Status)
	assert.Equal(t, "MultipleParentsNotSupported", second.Reason)
	assert.Len(t, w.fp.Resources(), 1)
}

func TestTCPRouteLifecycle_RejectsNonTCPListener(t *testing.T) {
	gw := gatewayWith("gw", lifecycleClass, "42")
	gw.Spec.Listeners = []gatewayv1.Listener{{Name: "web", Port: 443, Protocol: gatewayv1.HTTPSProtocolType}}
	w := newRouteWorld(t, gw, service("db", "10.0.0.5", 5432), tcpRoute("pg", "db", parent("gw")))

	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	assert.Empty(t, w.fp.Resources())
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	assert.Equal(t, "NoMatchingListener", condition(route.Status.Parents, 0, gatewayv1.RouteConditionAccepted).Reason)
}

func TestTCPRouteLifecycle_MissingBackendIsReportedNotFatal(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		tcpRoute("pg", "does-not-exist", parent("gw")),
	)

	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	assert.Equal(t, metav1.ConditionTrue, condition(route.Status.Parents, 0, gatewayv1.RouteConditionAccepted).Status)
	resolved := condition(route.Status.Parents, 0, gatewayv1.RouteConditionResolvedRefs)
	assert.Equal(t, metav1.ConditionFalse, resolved.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonBackendNotFound), resolved.Reason)
	res, _ := w.resourceNamed("tcp-default-pg")
	assert.Empty(t, w.fp.Targets(res.ID))
}

func TestTCPRouteLifecycle_BackendRemovedDeletesItsTarget(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		service("db2", "10.0.0.6", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	route.Spec.Rules[0].BackendRefs = []gatewayv1.BackendRef{backend("db2", 5432)}
	require.NoError(t, w.k8s.Update(w.ctx, route))

	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	res, _ := w.resourceNamed("tcp-default-pg")
	assert.Equal(t, []string{"10.0.0.6:5432"}, endpoints(w.fp, res.ID))
}

func TestTCPRouteLifecycle_LostLabelAdoptsExistingResource(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	existing := w.fp.SeedResource(map[string]interface{}{"name": "tcp-default-pg", "mode": "tcp", "proxyPort": 5432})

	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	assert.Len(t, w.fp.Resources(), 1, "no duplicate resource")
	assert.Equal(t, 0, w.fp.Calls("CreateResource"))
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	assert.Equal(t, existing, route.Labels[ResourceIDLabel])
}

func TestTCPRouteLifecycle_ResourceDeletedInPangolinIsRecreated(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	first, _ := w.resourceNamed("tcp-default-pg")
	require.NoError(t, w.fp.DeleteResource(w.ctx, first.ID))

	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	second, ok := w.resourceNamed("tcp-default-pg")
	require.True(t, ok)
	assert.NotEqual(t, first.ID, second.ID)
	assert.Equal(t, []string{"10.0.0.5:5432"}, endpoints(w.fp, second.ID), "targets are restored on the new resource")
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	assert.Equal(t, second.ID, route.Labels[ResourceIDLabel])
}

func TestTCPRouteLifecycle_DetachedRouteStopsForwarding(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	route.Spec.ParentRefs = nil
	require.NoError(t, w.k8s.Update(w.ctx, route))

	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	assert.Empty(t, w.fp.Resources())
	w.get("pg", route)
	assert.Empty(t, route.Labels[ResourceIDLabel])
	assert.Empty(t, route.Status.Parents, "status for the removed parent is pruned")
}

func TestTCPRouteLifecycle_DeleteReleasesResourceThenFinalizer(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	require.NoError(t, w.k8s.Delete(w.ctx, route))

	t.Run("finalizer stays while Pangolin cleanup fails", func(t *testing.T) {
		w.fp.FailOn("DeleteResource", &pangolin.APIError{StatusCode: 503, Message: "unavailable"})
		_, err := w.tcp.Reconcile(w.ctx, request("pg"))
		require.Error(t, err)
		w.get("pg", route)
		assert.Contains(t, route.Finalizers, FinalizerName)
		w.fp.FailOn("DeleteResource", nil)
	})

	t.Run("then the resource and the route go", func(t *testing.T) {
		_, err := w.tcp.Reconcile(w.ctx, request("pg"))
		require.NoError(t, err)
		assert.Empty(t, w.fp.Resources())
		err = w.k8s.Get(w.ctx, types.NamespacedName{Name: "pg", Namespace: lifecycleNS}, &gatewayv1.TCPRoute{})
		assert.True(t, apierrors.IsNotFound(err), "route is gone once the finalizer is removed")
	})
}

func TestTCPRouteLifecycle_DeleteToleratesResourceAlreadyGone(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	res, _ := w.resourceNamed("tcp-default-pg")
	require.NoError(t, w.fp.DeleteResource(w.ctx, res.ID))
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	require.NoError(t, w.k8s.Delete(w.ctx, route))

	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	err = w.k8s.Get(w.ctx, types.NamespacedName{Name: "pg", Namespace: lifecycleNS}, &gatewayv1.TCPRoute{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestTCPRouteLifecycle_SiteGoneInvalidatesGatewaySite(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	w.fp.FailOn("CreateTargetRaw", &pangolin.APIError{StatusCode: 404, Message: "Site with ID 42 not found"})

	result, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	gw := &gatewayv1.Gateway{}
	w.get("gw", gw)
	assert.Empty(t, gw.Labels[SiteIDLabel], "clearing the site ID makes the Gateway reconciler recreate the site")
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	assert.Equal(t, "SiteGone", condition(route.Status.Parents, 0, gatewayv1.RouteConditionAccepted).Reason)
}

// --- HTTPRoute -----------------------------------------------------------------

func TestHTTPRouteLifecycle_IgnoresGatewayOfAnotherClass(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", "someone-else", "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/", "web", parent("gw")),
	)

	result, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	assert.Empty(t, w.fp.Resources())
	route := &gatewayv1.HTTPRoute{}
	w.get("site", route)
	assert.Empty(t, route.Status.Parents)
}

func TestHTTPRouteLifecycle_RoutesShareAHostnameAndDeleteIndependently(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		service("api", "10.0.0.2", 80),
		httpRoute("site", "app.example.com", "/", "web", parent("gw")),
		httpRoute("api", "app.example.com", "/api", "api", parent("gw")),
	)
	for _, name := range []string{"site", "api"} {
		_, err := w.http.Reconcile(w.ctx, request(name))
		require.NoError(t, err)
	}

	res, ok := w.resourceNamed("app.example.com")
	require.True(t, ok)
	assert.Len(t, w.fp.Resources(), 1, "one resource per hostname, shared by both routes")
	assert.Equal(t, []string{"10.0.0.1:80 /", "10.0.0.2:80 /api"}, endpoints(w.fp, res.ID))

	site := &gatewayv1.HTTPRoute{}
	w.get("site", site)
	accepted := condition(site.Status.Parents, 0, gatewayv1.RouteConditionAccepted)
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Nil(t, condition(site.Status.Parents, 0, gatewayv1.RouteConditionResolvedRefs),
		"HTTPRoute reports Accepted only")

	// Delete the first route: the second route's target and the resource stay.
	require.NoError(t, w.k8s.Delete(w.ctx, site))
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.2:80 /api"}, endpoints(w.fp, res.ID))
	assert.True(t, w.fp.HasResource(res.ID))

	// Delete the second: nothing is left on the hostname, so the resource goes.
	api := &gatewayv1.HTTPRoute{}
	w.get("api", api)
	require.NoError(t, w.k8s.Delete(w.ctx, api))
	_, err = w.http.Reconcile(w.ctx, request("api"))
	require.NoError(t, err)
	assert.False(t, w.fp.HasResource(res.ID))
}

func TestHTTPRouteLifecycle_StatusUpdateKeepsOtherControllersEntries(t *testing.T) {
	route := httpRoute("site", "app.example.com", "/", "web", parent("gw"))
	route.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef:      parent("gw"),
		ControllerName: "example.com/other-controller",
		Conditions:     []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", LastTransitionTime: metav1.Now()}},
	}}
	w := newRouteWorld(t, gatewayWith("gw", lifecycleClass, "42"), service("web", "10.0.0.1", 80), route)

	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	got := &gatewayv1.HTTPRoute{}
	w.get("site", got)
	require.Len(t, got.Status.Parents, 2, "another controller's entry for the same Gateway is not overwritten")
	assert.Equal(t, "example.com/other-controller", string(got.Status.Parents[0].ControllerName))
	assert.Equal(t, ControllerName, string(got.Status.Parents[1].ControllerName))
}

// --- GRPCRoute -----------------------------------------------------------------

func TestGRPCRouteLifecycle_ProgramsAndCleansUp(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("svc", "10.0.0.9", 9000),
		service("svc2", "10.0.0.10", 9000),
		grpcRoute("rpc", "svc", parent("gw")),
	)

	_, err := w.grpc.Reconcile(w.ctx, request("rpc"))
	require.NoError(t, err)
	res, ok := w.resourceNamed("default-rpc")
	require.True(t, ok)
	assert.Equal(t, []string{"10.0.0.9:9000"}, endpoints(w.fp, res.ID))

	// Swap the backend: the old target must not linger.
	route := &gatewayv1.GRPCRoute{}
	w.get("rpc", route)
	route.Spec.Rules[0].BackendRefs = []gatewayv1.GRPCBackendRef{{BackendRef: backend("svc2", 9000)}}
	require.NoError(t, w.k8s.Update(w.ctx, route))
	_, err = w.grpc.Reconcile(w.ctx, request("rpc"))
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.10:9000"}, endpoints(w.fp, res.ID))

	// Delete: resource and route go.
	w.get("rpc", route)
	require.NoError(t, w.k8s.Delete(w.ctx, route))
	_, err = w.grpc.Reconcile(w.ctx, request("rpc"))
	require.NoError(t, err)
	assert.Empty(t, w.fp.Resources())
}

func TestGRPCRouteLifecycle_LostLabelAdoptsExistingResource(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("svc", "10.0.0.9", 9000),
		grpcRoute("rpc", "svc", parent("gw")),
	)
	existing := w.fp.SeedResource(map[string]interface{}{"name": "default-rpc", "mode": "tcp"})

	_, err := w.grpc.Reconcile(w.ctx, request("rpc"))
	require.NoError(t, err)

	assert.Len(t, w.fp.Resources(), 1, "no duplicate resource")
	route := &gatewayv1.GRPCRoute{}
	w.get("rpc", route)
	assert.Equal(t, existing, route.Labels[ResourceIDLabel])
}

func TestGRPCRouteLifecycle_IgnoresGatewayOfAnotherClass(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", "someone-else", "42"),
		service("svc", "10.0.0.9", 9000),
		grpcRoute("rpc", "svc", parent("gw")),
	)

	_, err := w.grpc.Reconcile(w.ctx, request("rpc"))
	require.NoError(t, err)
	assert.Empty(t, w.fp.Resources())
}
