package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// ProgrammedAnnotation records, on an HTTPRoute, the hostnames and rule paths
// the controller has programmed in Pangolin for it, as JSON
// ({"app.example.com":["/","/api"]}).
//
// Pangolin targets carry no labels, so the route itself has to remember what it
// programmed. Without the record, a path or hostname edited out of the spec
// would leave its targets (and resource) behind in Pangolin.
const ProgrammedAnnotation = "gateway.pangolin.net/programmed"

// programmedState maps a hostname to the rule paths programmed on its resource.
type programmedState map[string][]string

// recordedProgram reads the route's record of what was programmed. A missing
// or unreadable annotation is an empty record: the route then owns its current
// spec only, which is how routes behaved before the record existed.
func recordedProgram(route *gatewayv1.HTTPRoute, log logr.Logger) programmedState {
	raw, ok := route.Annotations[ProgrammedAnnotation]
	if !ok || raw == "" {
		return programmedState{}
	}
	state := programmedState{}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		log.Info("Ignoring unreadable programmed-state annotation", "annotation", ProgrammedAnnotation, "error", err.Error())
		return programmedState{}
	}
	return state
}

// specProgram is what the route's current spec asks for: every hostname with
// every rule path.
func specProgram(route *gatewayv1.HTTPRoute) programmedState {
	paths := httpRulePaths(route)
	state := make(programmedState, len(route.Spec.Hostnames))
	for _, hostname := range route.Spec.Hostnames {
		state[string(hostname)] = paths
	}
	return state
}

// httpRulePaths returns the route's distinct rule paths, sorted.
func httpRulePaths(route *gatewayv1.HTTPRoute) []string {
	seen := map[string]bool{}
	for _, rule := range route.Spec.Rules {
		p, _ := httpRulePath(rule)
		seen[p] = true
	}
	return sortedKeys(seen)
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// merged returns the union of two states.
func (s programmedState) merged(other programmedState) programmedState {
	out := programmedState{}
	for _, state := range []programmedState{s, other} {
		for hostname, paths := range state {
			set := map[string]bool{}
			for _, p := range append(append([]string{}, out[hostname]...), paths...) {
				set[p] = true
			}
			out[hostname] = sortedKeys(set)
		}
	}
	return out
}

// recordProgram writes the state to the route's annotation, if it differs
// from what is recorded.
func recordProgram(ctx context.Context, c client.Client, route *gatewayv1.HTTPRoute, state programmedState, log logr.Logger) error {
	if reflect.DeepEqual(map[string][]string(recordedProgram(route, log)), map[string][]string(state)) {
		return nil
	}
	original := route.DeepCopy()
	if len(state) == 0 {
		delete(route.Annotations, ProgrammedAnnotation)
	} else {
		raw, err := json.Marshal(state) // map keys are marshalled sorted
		if err != nil {
			return err
		}
		if route.Annotations == nil {
			route.Annotations = map[string]string{}
		}
		route.Annotations[ProgrammedAnnotation] = string(raw)
	}
	if err := c.Patch(ctx, route, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("failed to record programmed state: %w", err)
	}
	return nil
}

// ownedPaths returns the paths whose targets the route owns on a hostname's
// resource: its current rule paths (when it still lists the hostname), plus
// paths it programmed earlier and no longer lists. An earlier path that
// another HTTPRoute now declares for the same hostname has changed hands and
// is not owned.
func (r *HTTPRouteReconciler) ownedPaths(ctx context.Context, route *gatewayv1.HTTPRoute, hostname string, recorded programmedState) ([]string, error) {
	owned := map[string]bool{}
	for _, h := range route.Spec.Hostnames {
		if string(h) == hostname {
			for _, p := range httpRulePaths(route) {
				owned[p] = true
			}
			break
		}
	}

	var stale []string
	for _, p := range recorded[hostname] {
		if !owned[p] {
			stale = append(stale, p)
		}
	}
	if len(stale) == 0 {
		return sortedKeys(owned), nil
	}

	claimed, err := r.pathsClaimedByOthers(ctx, route, hostname)
	if err != nil {
		return nil, err
	}
	for _, p := range stale {
		if !claimed[p] {
			owned[p] = true
		}
	}
	return sortedKeys(owned), nil
}

// pathsClaimedByOthers returns the rule paths other live HTTPRoutes declare
// for the hostname.
func (r *HTTPRouteReconciler) pathsClaimedByOthers(ctx context.Context, route *gatewayv1.HTTPRoute, hostname string) (map[string]bool, error) {
	var routes gatewayv1.HTTPRouteList
	if err := r.List(ctx, &routes); err != nil {
		return nil, fmt.Errorf("failed to list HTTPRoutes sharing hostname %s: %w", hostname, err)
	}
	claimed := map[string]bool{}
	for i := range routes.Items {
		other := &routes.Items[i]
		if other.Namespace == route.Namespace && other.Name == route.Name {
			continue
		}
		if !other.DeletionTimestamp.IsZero() {
			continue
		}
		for _, h := range other.Spec.Hostnames {
			if string(h) == hostname {
				for _, p := range httpRulePaths(other) {
					claimed[p] = true
				}
				break
			}
		}
	}
	return claimed, nil
}
