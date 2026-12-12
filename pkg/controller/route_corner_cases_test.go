package controller

import (
	"strconv"
	"testing"

	"github.com/dxas90/pangolin-gateway-controller/pkg/pangolin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"
)

// Corner cases of the route lifecycle, driven through Reconcile like the
// tests in route_lifecycle_test.go: partial failures and retries, backends
// that cannot be used, and state that changed behind the controller's back.

func weighted(ref gatewayv1.BackendRef, weight int32) gatewayv1.BackendRef {
	ref.Weight = &weight
	return ref
}

func (w *routeWorld) tcpResolvedRefs(name string) *metav1.Condition {
	w.t.Helper()
	route := &gatewayv1.TCPRoute{}
	w.get(name, route)
	return condition(route.Status.Parents, 0, gatewayv1.RouteConditionResolvedRefs)
}

func TestRouteCorners_UnknownRouteIsANoOp(t *testing.T) {
	w := newRouteWorld(t)

	for name, reconcile := range map[string]func() error{
		"http": func() error { _, err := w.http.Reconcile(w.ctx, request("nope")); return err },
		"grpc": func() error { _, err := w.grpc.Reconcile(w.ctx, request("nope")); return err },
		"tcp":  func() error { _, err := w.tcp.Reconcile(w.ctx, request("nope")); return err },
	} {
		require.NoError(t, reconcile(), name)
	}
	assert.Zero(t, w.fp.Calls("ListResources")+w.fp.Calls("CreateResource"))
}

// --- partial failure and retry ------------------------------------------------

func TestRouteCorners_TCPTargetFailureIsRetriedWithoutDuplicates(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	w.fp.FailOn("CreateTargetRaw", &pangolin.APIError{StatusCode: 500, Message: "boom"})
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.Error(t, err)

	w.fp.FailOn("CreateTargetRaw", nil)
	for i := 0; i < 2; i++ {
		_, err = w.tcp.Reconcile(w.ctx, request("pg"))
		require.NoError(t, err)
	}

	assert.Len(t, w.fp.Resources(), 1, "the resource made before the failure is reused")
	res, _ := w.resourceNamed("tcp-default-pg")
	assert.Equal(t, []string{"10.0.0.5:5432"}, endpoints(w.fp, res.ID))
}

func TestRouteCorners_TCPResourceFailureIsRetried(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	w.fp.FailOn("CreateResource", &pangolin.APIError{StatusCode: 500, Message: "boom"})
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.Error(t, err)
	assert.Empty(t, w.fp.Resources())
	route := &gatewayv1.TCPRoute{}
	w.get("pg", route)
	assert.Equal(t, metav1.ConditionFalse, condition(route.Status.Parents, 0, gatewayv1.RouteConditionAccepted).Status)

	w.fp.FailOn("CreateResource", nil)
	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	w.get("pg", route)
	assert.Equal(t, metav1.ConditionTrue, condition(route.Status.Parents, 0, gatewayv1.RouteConditionAccepted).Status)
	assert.Len(t, w.fp.Resources(), 1)
}

func TestRouteCorners_TCPListFailureDoesNotCreateADuplicateResource(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	w.fp.FailOn("ListResources", &pangolin.APIError{StatusCode: 502, Message: "bad gateway"})
	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.Error(t, err, "an unverifiable resource is an error, not a reason to recreate")
	w.fp.FailOn("ListResources", nil)

	assert.Len(t, w.fp.Resources(), 1)
}

func TestRouteCorners_GRPCDeleteKeepsFinalizerWhilePangolinFails(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("svc", "10.0.0.9", 9000),
		grpcRoute("rpc", "svc", parent("gw")),
	)
	_, err := w.grpc.Reconcile(w.ctx, request("rpc"))
	require.NoError(t, err)
	route := &gatewayv1.GRPCRoute{}
	w.get("rpc", route)
	require.NoError(t, w.k8s.Delete(w.ctx, route))

	w.fp.FailOn("DeleteResource", &pangolin.APIError{StatusCode: 503, Message: "unavailable"})
	_, err = w.grpc.Reconcile(w.ctx, request("rpc"))
	require.Error(t, err)
	w.get("rpc", route)
	assert.Contains(t, route.Finalizers, FinalizerName)

	w.fp.FailOn("DeleteResource", nil)
	_, err = w.grpc.Reconcile(w.ctx, request("rpc"))
	require.NoError(t, err)
	assert.Empty(t, w.fp.Resources())
	err = w.k8s.Get(w.ctx, types.NamespacedName{Name: "rpc", Namespace: lifecycleNS}, &gatewayv1.GRPCRoute{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestRouteCorners_HTTPDeleteToleratesResourceAlreadyGone(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	res, ok := w.resourceNamed("app.example.com")
	require.True(t, ok)
	require.NoError(t, w.fp.DeleteResource(w.ctx, res.ID))

	route := &gatewayv1.HTTPRoute{}
	w.get("site", route)
	require.NoError(t, w.k8s.Delete(w.ctx, route))
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	err = w.k8s.Get(w.ctx, types.NamespacedName{Name: "site", Namespace: lifecycleNS}, &gatewayv1.HTTPRoute{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestRouteCorners_DeleteBeforeFirstReconcileLeavesNothingBehind(t *testing.T) {
	// A route that never got a Pangolin resource (its Gateway had no site)
	// must still be deletable.
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, ""),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)

	route := &gatewayv1.TCPRoute{}
	if err := w.k8s.Get(w.ctx, types.NamespacedName{Name: "pg", Namespace: lifecycleNS}, route); err == nil {
		require.NoError(t, w.k8s.Delete(w.ctx, route))
		_, err = w.tcp.Reconcile(w.ctx, request("pg"))
		require.NoError(t, err)
	}
	err = w.k8s.Get(w.ctx, types.NamespacedName{Name: "pg", Namespace: lifecycleNS}, &gatewayv1.TCPRoute{})
	assert.True(t, apierrors.IsNotFound(err))
	assert.Empty(t, w.fp.Resources())
}

// --- backends that cannot be used ----------------------------------------------

func TestRouteCorners_TCPCrossNamespaceBackendNeedsReferenceGrant(t *testing.T) {
	other := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "data"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "10.0.9.9",
			Ports:     []corev1.ServicePort{{Port: 5432, Protocol: corev1.ProtocolTCP}},
		},
	}
	route := tcpRoute("pg", "db", parent("gw"))
	ns := gatewayv1.Namespace("data")
	route.Spec.Rules[0].BackendRefs[0].Namespace = &ns
	w := newRouteWorld(t, gatewayWith("gw", lifecycleClass, "42"), other, route)

	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	res, _ := w.resourceNamed("tcp-default-pg")
	assert.Empty(t, w.fp.Targets(res.ID), "no grant, no target")
	resolved := w.tcpResolvedRefs("pg")
	assert.Equal(t, metav1.ConditionFalse, resolved.Status)
	assert.Equal(t, string(gatewayv1.RouteReasonRefNotPermitted), resolved.Reason)

	grant := &gatewayv1beta1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-default", Namespace: "data"},
		Spec: gatewayv1beta1.ReferenceGrantSpec{
			From: []gatewayv1beta1.ReferenceGrantFrom{{Group: gatewayv1.GroupName, Kind: "TCPRoute", Namespace: lifecycleNS}},
			To:   []gatewayv1beta1.ReferenceGrantTo{{Group: "", Kind: "Service"}},
		},
	}
	require.NoError(t, w.k8s.Create(w.ctx, grant))
	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.9.9:5432"}, endpoints(w.fp, res.ID))
	assert.Equal(t, metav1.ConditionTrue, w.tcpResolvedRefs("pg").Status)

	// Revoking the grant takes the target away again.
	require.NoError(t, w.k8s.Delete(w.ctx, grant))
	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	assert.Empty(t, w.fp.Targets(res.ID))
}

func TestRouteCorners_TCPBackendWeights(t *testing.T) {
	newWorld := func(refs ...gatewayv1.BackendRef) *routeWorld {
		route := tcpRoute("pg", "db", parent("gw"))
		route.Spec.Rules[0].BackendRefs = refs
		return newRouteWorld(t,
			gatewayWith("gw", lifecycleClass, "42"),
			service("db", "10.0.0.5", 5432),
			service("db2", "10.0.0.6", 5432),
			route,
		)
	}

	t.Run("unequal weights are rejected", func(t *testing.T) {
		w := newWorld(weighted(backend("db", 5432), 80), weighted(backend("db2", 5432), 20))
		_, err := w.tcp.Reconcile(w.ctx, request("pg"))
		require.NoError(t, err)
		res, _ := w.resourceNamed("tcp-default-pg")
		assert.Empty(t, w.fp.Targets(res.ID))
		assert.Equal(t, "UnsupportedValue", w.tcpResolvedRefs("pg").Reason)
	})

	t.Run("equal weights serve both backends", func(t *testing.T) {
		w := newWorld(weighted(backend("db", 5432), 50), weighted(backend("db2", 5432), 50))
		_, err := w.tcp.Reconcile(w.ctx, request("pg"))
		require.NoError(t, err)
		res, _ := w.resourceNamed("tcp-default-pg")
		assert.Equal(t, []string{"10.0.0.5:5432", "10.0.0.6:5432"}, endpoints(w.fp, res.ID))
		assert.Equal(t, metav1.ConditionTrue, w.tcpResolvedRefs("pg").Status)
	})

	t.Run("a zero-weight backend gets no target", func(t *testing.T) {
		w := newWorld(weighted(backend("db", 5432), 1), weighted(backend("db2", 5432), 0))
		_, err := w.tcp.Reconcile(w.ctx, request("pg"))
		require.NoError(t, err)
		res, _ := w.resourceNamed("tcp-default-pg")
		assert.Equal(t, []string{"10.0.0.5:5432"}, endpoints(w.fp, res.ID))
	})
}

func TestRouteCorners_TCPBackendThatCannotCarryTraffic(t *testing.T) {
	cases := map[string]struct {
		svc    *corev1.Service
		reason string
	}{
		"headless Service": {
			svc:    service("db", corev1.ClusterIPNone, 5432),
			reason: string(gatewayv1.RouteReasonBackendNotFound),
		},
		"Service without the port": {
			svc:    service("db", "10.0.0.5", 9999),
			reason: string(gatewayv1.RouteReasonBackendNotFound),
		},
		"UDP-only port": {
			svc: func() *corev1.Service {
				s := service("db", "10.0.0.5", 5432)
				s.Spec.Ports[0].Protocol = corev1.ProtocolUDP
				return s
			}(),
			reason: string(gatewayv1.RouteReasonBackendNotFound),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := newRouteWorld(t, gatewayWith("gw", lifecycleClass, "42"), tc.svc, tcpRoute("pg", "db", parent("gw")))
			_, err := w.tcp.Reconcile(w.ctx, request("pg"))
			require.NoError(t, err)
			res, ok := w.resourceNamed("tcp-default-pg")
			require.True(t, ok)
			assert.Empty(t, w.fp.Targets(res.ID))
			resolved := w.tcpResolvedRefs("pg")
			assert.Equal(t, metav1.ConditionFalse, resolved.Status)
			assert.Equal(t, tc.reason, resolved.Reason)
		})
	}
}

func TestRouteCorners_TCPOneBadBackendDoesNotBlockTheOthers(t *testing.T) {
	route := tcpRoute("pg", "db", parent("gw"))
	route.Spec.Rules[0].BackendRefs = append(route.Spec.Rules[0].BackendRefs, backend("missing", 5432))
	w := newRouteWorld(t, gatewayWith("gw", lifecycleClass, "42"), service("db", "10.0.0.5", 5432), route)

	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	res, _ := w.resourceNamed("tcp-default-pg")
	assert.Equal(t, []string{"10.0.0.5:5432"}, endpoints(w.fp, res.ID))
	assert.Equal(t, metav1.ConditionFalse, w.tcpResolvedRefs("pg").Status)
}

// --- state changed behind the controller's back ----------------------------------

func TestRouteCorners_TCPDisabledAndForeignTargetsAreCorrected(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		tcpRoute("pg", "db", parent("gw")),
	)
	_, err := w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	res, _ := w.resourceNamed("tcp-default-pg")

	// Someone disables our target and adds one by hand.
	for _, tgt := range w.fp.Targets(res.ID) {
		require.NoError(t, w.fp.DeleteTarget(w.ctx, numericToString(tgt["targetId"])))
	}
	w.fp.SeedTarget(res.ID, map[string]interface{}{"ip": "10.0.0.5", "port": 5432, "siteId": 42, "enabled": false})
	w.fp.SeedTarget(res.ID, map[string]interface{}{"ip": "192.168.1.1", "port": 22, "siteId": 42, "enabled": true})

	_, err = w.tcp.Reconcile(w.ctx, request("pg"))
	require.NoError(t, err)
	targets := w.fp.Targets(res.ID)
	require.Len(t, targets, 1)
	assert.Equal(t, "10.0.0.5", targets[0]["ip"])
	assert.NotEqual(t, false, targets[0]["enabled"])
}

func TestRouteCorners_HTTPServiceIPChangeReplacesTheTarget(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	// The Service is recreated and gets a new ClusterIP.
	svc := &corev1.Service{}
	w.get("web", svc)
	require.NoError(t, w.k8s.Delete(w.ctx, svc))
	require.NoError(t, w.k8s.Create(w.ctx, service("web", "10.0.0.77", 80)))

	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	res, _ := w.resourceNamed("app.example.com")
	assert.Equal(t, []string{"10.0.0.77:80 /"}, endpoints(w.fp, res.ID))
}

func TestRouteCorners_HTTPHostnameOutsidePangolinDomainsIsNotProgrammed(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.not-ours.org", "/", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	assert.Empty(t, w.fp.Resources())
}

func TestRouteCorners_HTTPMixedHostnamesProgramOnlyTheValidOnes(t *testing.T) {
	route := httpRoute("site", "app.example.com", "/", "web", parent("gw"))
	route.Spec.Hostnames = append(route.Spec.Hostnames, "app.not-ours.org")
	w := newRouteWorld(t, gatewayWith("gw", lifecycleClass, "42"), service("web", "10.0.0.1", 80), route)

	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	require.Len(t, w.fp.Resources(), 1)
	_, ok := w.resourceNamed("app.example.com")
	assert.True(t, ok)
}

func TestRouteCorners_HTTPPathChangeMovesTheTarget(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/old", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	route := &gatewayv1.HTTPRoute{}
	w.get("site", route)
	newPath := "/new"
	route.Spec.Rules[0].Matches[0].Path.Value = &newPath
	require.NoError(t, w.k8s.Update(w.ctx, route))
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	res, _ := w.resourceNamed("app.example.com")
	assert.Equal(t, []string{"10.0.0.1:80 /new"}, endpoints(w.fp, res.ID))
}

func TestRouteCorners_GRPCAndTCPRoutesOfTheSameNameDoNotCollide(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("db", "10.0.0.5", 5432),
		service("svc", "10.0.0.9", 9000),
		tcpRoute("same", "db", parent("gw")),
	)
	require.NoError(t, w.k8s.Create(w.ctx, grpcRoute("same", "svc", parent("gw"))))

	_, err := w.tcp.Reconcile(w.ctx, request("same"))
	require.NoError(t, err)
	_, err = w.grpc.Reconcile(w.ctx, request("same"))
	require.NoError(t, err)
	assert.Len(t, w.fp.Resources(), 2)

	// Deleting one leaves the other's resource alone.
	tcp := &gatewayv1.TCPRoute{}
	w.get("same", tcp)
	require.NoError(t, w.k8s.Delete(w.ctx, tcp))
	_, err = w.tcp.Reconcile(w.ctx, request("same"))
	require.NoError(t, err)
	_, ok := w.resourceNamed("default-same")
	assert.True(t, ok, "the GRPCRoute's resource survives")
	assert.Len(t, w.fp.Resources(), 1)
}

func TestRouteCorners_HTTPHostnameRemovedReleasesItsResource(t *testing.T) {
	route := httpRoute("site", "app.example.com", "/", "web", parent("gw"))
	route.Spec.Hostnames = append(route.Spec.Hostnames, "old.example.com")
	w := newRouteWorld(t, gatewayWith("gw", lifecycleClass, "42"), service("web", "10.0.0.1", 80), route)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	require.Len(t, w.fp.Resources(), 2)

	live := &gatewayv1.HTTPRoute{}
	w.get("site", live)
	live.Spec.Hostnames = []gatewayv1.Hostname{"app.example.com"}
	require.NoError(t, w.k8s.Update(w.ctx, live))
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	_, ok := w.resourceNamed("old.example.com")
	assert.False(t, ok)
}

func TestHTTPTargetPriority(t *testing.T) {
	w := func(v int32) *int32 { return &v }
	cases := []struct {
		name          string
		rule, backend int
		weight        *int32
		want          int
	}{
		{"first rule, first backend", 0, 0, nil, 110},
		{"ninth rule, tenth backend is the last unclamped position", 8, 9, nil, 1000},
		{"tenth rule is capped", 9, 0, nil, 1000},
		{"sixteenth rule, sixteenth backend is capped", 15, 15, nil, 1000},
		{"weight replaces position", 3, 2, w(50), 50},
		{"weight above the range is capped", 0, 0, w(1000000), 1000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, httpTargetPriority(tc.rule, tc.backend, tc.weight))
		})
	}
}

func TestRouteCorners_HTTPRouteWithManyRulesAndOddWeightsIsProgrammed(t *testing.T) {
	// Pangolin rejects priorities outside 1..1000, so the tenth rule and
	// out-of-range weights used to fail the whole route.
	route := httpRoute("site", "app.example.com", "/r0", "web", parent("gw"))
	pathType := gatewayv1.PathMatchPathPrefix
	for i := 1; i < 12; i++ {
		path := "/r" + strconv.Itoa(i)
		route.Spec.Rules = append(route.Spec.Rules, gatewayv1.HTTPRouteRule{
			Matches:     []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Type: &pathType, Value: &path}}},
			BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: backend("web", 80)}},
		})
	}
	route.Spec.Rules[0].BackendRefs = []gatewayv1.HTTPBackendRef{
		{BackendRef: weighted(backend("web", 80), 5000)},
		{BackendRef: weighted(backend("off", 80), 0)},
	}
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		service("off", "10.0.0.2", 80),
		route,
	)

	for i := 0; i < 2; i++ {
		_, err := w.http.Reconcile(w.ctx, request("site"))
		require.NoError(t, err)
	}

	res, _ := w.resourceNamed("app.example.com")
	targets := w.fp.Targets(res.ID)
	assert.Len(t, targets, 12, "one target per rule; the zero-weight backend gets none; reconcile is stable")
	for _, tgt := range targets {
		assert.NotEqual(t, "10.0.0.2", tgt["ip"])
		p, _ := strconv.Atoi(numericToString(tgt["priority"]))
		assert.GreaterOrEqual(t, p, 1)
		assert.LessOrEqual(t, p, 1000)
	}
}

// --- what an HTTPRoute remembers having programmed --------------------------------

func programmed(t *testing.T, w *routeWorld, name string) string {
	t.Helper()
	route := &gatewayv1.HTTPRoute{}
	w.get(name, route)
	return route.Annotations[ProgrammedAnnotation]
}

func setPath(t *testing.T, w *routeWorld, name, path string) {
	t.Helper()
	route := &gatewayv1.HTTPRoute{}
	w.get(name, route)
	route.Spec.Rules[0].Matches[0].Path.Value = &path
	require.NoError(t, w.k8s.Update(w.ctx, route))
}

func TestRouteCorners_HTTPRecordsWhatItProgrammed(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/old", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"app.example.com":["/old"]}`, programmed(t, w, "site"))

	setPath(t, w, "site", "/new")
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"app.example.com":["/new"]}`, programmed(t, w, "site"), "the record shrinks once /old is cleaned up")
}

func TestRouteCorners_HTTPFailedCleanupIsRememberedAndRetried(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/old", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	res, _ := w.resourceNamed("app.example.com")

	setPath(t, w, "site", "/new")
	w.fp.FailOn("DeleteTarget", &pangolin.APIError{StatusCode: 503, Message: "unavailable"})
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err, "the new path is served even though the old one could not be removed")
	assert.Equal(t, []string{"10.0.0.1:80 /new", "10.0.0.1:80 /old"}, endpoints(w.fp, res.ID))
	assert.JSONEq(t, `{"app.example.com":["/new","/old"]}`, programmed(t, w, "site"))

	w.fp.FailOn("DeleteTarget", nil)
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.1:80 /new"}, endpoints(w.fp, res.ID))
	assert.JSONEq(t, `{"app.example.com":["/new"]}`, programmed(t, w, "site"))
}

func TestRouteCorners_HTTPDeleteAlsoReleasesWhatWasNeverCleanedUp(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/old", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	setPath(t, w, "site", "/new")
	w.fp.FailOn("DeleteTarget", &pangolin.APIError{StatusCode: 503, Message: "unavailable"})
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	w.fp.FailOn("DeleteTarget", nil)

	route := &gatewayv1.HTTPRoute{}
	w.get("site", route)
	require.NoError(t, w.k8s.Delete(w.ctx, route))
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)
	assert.Empty(t, w.fp.Resources(), "both the /new and the leftover /old target went, and the resource with them")
}

func TestRouteCorners_HTTPPathTakenOverByAnotherRouteIsLeftAlone(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		service("api", "10.0.0.2", 80),
		httpRoute("first", "app.example.com", "/shared", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("first"))
	require.NoError(t, err)
	res, _ := w.resourceNamed("app.example.com")

	// "first" moves off /shared and "second" takes the path over before
	// "first" is reconciled again.
	setPath(t, w, "first", "/moved")
	require.NoError(t, w.k8s.Create(w.ctx, httpRoute("second", "app.example.com", "/shared", "api", parent("gw"))))
	_, err = w.http.Reconcile(w.ctx, request("second"))
	require.NoError(t, err)
	_, err = w.http.Reconcile(w.ctx, request("first"))
	require.NoError(t, err)

	assert.Equal(t, []string{"10.0.0.1:80 /moved", "10.0.0.2:80 /shared"}, endpoints(w.fp, res.ID))
	assert.JSONEq(t, `{"app.example.com":["/moved"]}`, programmed(t, w, "first"))
}

func TestRouteCorners_HTTPDroppedHostnameStillUsedByAnotherRouteKeepsItsResource(t *testing.T) {
	both := httpRoute("both", "app.example.com", "/", "web", parent("gw"))
	both.Spec.Hostnames = append(both.Spec.Hostnames, "shared.example.com")
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		service("api", "10.0.0.2", 80),
		both,
		httpRoute("other", "shared.example.com", "/api", "api", parent("gw")),
	)
	for _, name := range []string{"both", "other"} {
		_, err := w.http.Reconcile(w.ctx, request(name))
		require.NoError(t, err)
	}
	shared, _ := w.resourceNamed("shared.example.com")
	require.Equal(t, []string{"10.0.0.1:80 /", "10.0.0.2:80 /api"}, endpoints(w.fp, shared.ID))

	live := &gatewayv1.HTTPRoute{}
	w.get("both", live)
	live.Spec.Hostnames = []gatewayv1.Hostname{"app.example.com"}
	require.NoError(t, w.k8s.Update(w.ctx, live))
	_, err := w.http.Reconcile(w.ctx, request("both"))
	require.NoError(t, err)

	assert.True(t, w.fp.HasResource(shared.ID))
	assert.Equal(t, []string{"10.0.0.2:80 /api"}, endpoints(w.fp, shared.ID))
}

func TestRouteCorners_HTTPAllHostnamesRemovedReleasesEverything(t *testing.T) {
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/", "web", parent("gw")),
	)
	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	live := &gatewayv1.HTTPRoute{}
	w.get("site", live)
	live.Spec.Hostnames = nil
	require.NoError(t, w.k8s.Update(w.ctx, live))
	_, err = w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	assert.Empty(t, w.fp.Resources())
	assert.Empty(t, programmed(t, w, "site"))
}

func TestRouteCorners_HTTPRouteFromBeforeTheRecordIsAdopted(t *testing.T) {
	// A route programmed by an older controller has targets but no record.
	w := newRouteWorld(t,
		gatewayWith("gw", lifecycleClass, "42"),
		service("web", "10.0.0.1", 80),
		httpRoute("site", "app.example.com", "/", "web", parent("gw")),
	)
	res := w.fp.SeedResource(map[string]interface{}{"name": "app.example.com"})
	w.fp.SeedTarget(res, map[string]interface{}{
		"ip": "10.0.0.1", "port": 80, "siteId": 42, "enabled": true,
		"path": "/", "pathMatchType": "prefix", "priority": 110, "method": "http",
	})
	w.fp.SeedTarget(res, map[string]interface{}{
		"ip": "10.9.9.9", "port": 80, "siteId": 42, "enabled": true,
		"path": "/someone-else", "pathMatchType": "prefix", "priority": 110, "method": "http",
	})

	_, err := w.http.Reconcile(w.ctx, request("site"))
	require.NoError(t, err)

	assert.Equal(t, []string{"10.0.0.1:80 /", "10.9.9.9:80 /someone-else"}, endpoints(w.fp, res), "nothing is replaced or removed")
	assert.Equal(t, 0, w.fp.Calls("DeleteTarget")+w.fp.Calls("CreateTargetRaw"))
	assert.JSONEq(t, `{"app.example.com":["/"]}`, programmed(t, w, "site"))
}
