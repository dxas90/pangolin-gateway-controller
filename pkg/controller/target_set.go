package controller

import (
	"context"
	"fmt"
	"strconv"

	"github.com/dxas90/pangolin-gateway-controller/pkg/pangolin"
	"github.com/go-logr/logr"
)

// The target set is the single place that decides which Pangolin targets a
// route owns on a resource and makes Pangolin match what the route wants.
// Every route kind uses it for reconcile, and for delete (an empty desired
// set), so ownership is answered the same way in both directions.

// targetRouting carries the HTTP routing properties of a target. Layer-4
// targets (TCPRoute, GRPCRoute) have none.
type targetRouting struct {
	Path          string
	PathMatchType string
	Method        string
	Priority      int
}

// desiredTarget is one endpoint a route wants on a Pangolin resource.
type desiredTarget struct {
	IP   string
	Port int
	// Routing is nil for layer-4 targets, which are identified by IP and port
	// alone. When set, Path is part of the target's identity and the remaining
	// fields are checked for drift.
	Routing *targetRouting
}

func (d desiredTarget) path() string {
	if d.Routing == nil {
		return ""
	}
	return d.Routing.Path
}

func (d desiredTarget) payload(siteID int) map[string]interface{} {
	p := map[string]interface{}{
		"siteId":  siteID,
		"ip":      d.IP,
		"port":    d.Port,
		"enabled": true,
	}
	if d.Routing != nil {
		p["method"] = d.Routing.Method
		p["path"] = d.Routing.Path
		p["pathMatchType"] = d.Routing.PathMatchType
		p["priority"] = d.Routing.Priority
	}
	return p
}

// targetOwnership says which targets on a resource belong to a route. Targets
// outside it are never deleted.
type targetOwnership struct {
	paths map[string]bool // nil: the route owns every target on the resource
}

// ownsWholeResource is for route kinds with one Pangolin resource per route.
func ownsWholeResource() targetOwnership { return targetOwnership{} }

// ownsPaths is for routes sharing a resource: the route owns only the targets
// whose path is one of its rule paths.
func ownsPaths(paths ...string) targetOwnership {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[p] = true
	}
	return targetOwnership{paths: set}
}

func (o targetOwnership) owns(t observedTarget) bool {
	if o.paths == nil {
		return true
	}
	return t.hasPath && o.paths[t.path]
}

// createdTarget is a target the sync created.
type createdTarget struct {
	ID string
	desiredTarget
}

// targetSyncResult reports what a sync did.
type targetSyncResult struct {
	// Existing is how many targets the resource held before the sync.
	Existing int
	Created  []createdTarget
	Deleted  []string
	// Remaining is how many targets the resource holds after the sync,
	// including those owned by other routes.
	Remaining int
	// DeleteFailures holds one error per target that should have been deleted
	// but was not. Deletes never stop a sync; the caller decides whether a
	// leftover target is worth a retry.
	DeleteFailures []error
}

// observedTarget is a target as Pangolin reports it.
type observedTarget struct {
	id            string // empty when Pangolin returned no targetId
	ip            string
	port          string
	siteID        string
	disabled      bool
	hasPath       bool
	path          string
	pathMatchType string
	method        string
	priority      string
}

func observeTarget(raw map[string]interface{}) observedTarget {
	t := observedTarget{
		ip:            fmt.Sprintf("%v", raw["ip"]),
		port:          numericToString(raw["port"]),
		siteID:        numericToString(raw["siteId"]),
		pathMatchType: fmt.Sprintf("%v", raw["pathMatchType"]),
		method:        fmt.Sprintf("%v", raw["method"]),
		priority:      numericToString(raw["priority"]),
	}
	if id := raw["targetId"]; id != nil {
		t.id = numericToString(id)
	}
	if enabled, ok := raw["enabled"].(bool); ok && !enabled {
		t.disabled = true
	}
	if p, ok := raw["path"].(string); ok {
		t.hasPath = true
		t.path = p
	}
	return t
}

// sameEndpoint reports whether t is the target d describes, ignoring drift.
func (t observedTarget) sameEndpoint(d desiredTarget, siteID int) bool {
	if t.ip != d.IP || t.port != strconv.Itoa(d.Port) || t.siteID != strconv.Itoa(siteID) {
		return false
	}
	if d.Routing != nil && (!t.hasPath || t.path != d.Routing.Path) {
		return false
	}
	return true
}

// inService reports whether t already serves d exactly: enabled, and with no
// drift in its routing properties.
func (t observedTarget) inService(d desiredTarget) (bool, string) {
	if t.disabled {
		return false, "disabled"
	}
	if d.Routing == nil {
		return true, ""
	}
	switch {
	case t.pathMatchType != d.Routing.PathMatchType:
		return false, "pathMatchType changed"
	case t.priority != strconv.Itoa(d.Routing.Priority):
		return false, "priority changed"
	case t.method != d.Routing.Method:
		return false, "method changed"
	}
	return true, ""
}

// syncTargets makes the targets a route owns on a resource match desired:
// missing targets are created, drifted or disabled ones are replaced, and
// owned targets that are no longer desired are deleted.
//
// A list or create failure aborts the sync and is returned as the error.
// Delete failures are collected in the result instead.
func syncTargets(
	ctx context.Context,
	pc pangolin.ClientInterface,
	resourceID string,
	siteID int,
	desired []desiredTarget,
	owns targetOwnership,
	log logr.Logger,
) (targetSyncResult, error) {
	var result targetSyncResult

	if err := ctx.Err(); err != nil {
		return result, err
	}
	raw, err := pc.ListTargetsRaw(ctx, resourceID)
	if err != nil {
		return result, fmt.Errorf("failed to list existing targets for resource %s: %w", resourceID, err)
	}
	result.Existing = len(raw)
	result.Remaining = len(raw)

	existing := make([]observedTarget, 0, len(raw))
	for _, r := range raw {
		existing = append(existing, observeTarget(r))
	}

	kept := map[string]bool{}      // target IDs that serve a desired target
	attempted := map[string]bool{} // target IDs a delete was already tried on

	deleteTarget := func(t observedTarget, why string) {
		if t.id == "" || attempted[t.id] {
			return
		}
		attempted[t.id] = true
		log.Info("Deleting target", "targetId", t.id, "reason", why, "ip", t.ip, "port", t.port, "path", t.path)
		if err := pc.DeleteTarget(ctx, t.id); err != nil {
			log.Error(err, "Failed to delete target", "targetId", t.id)
			result.DeleteFailures = append(result.DeleteFailures, fmt.Errorf("target %s: %w", t.id, err))
			return
		}
		result.Deleted = append(result.Deleted, t.id)
		result.Remaining--
	}

	type identity struct {
		ip   string
		port int
		path string
	}
	seen := map[identity]bool{}

	for _, d := range desired {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		key := identity{d.IP, d.Port, d.path()}
		if seen[key] {
			continue
		}
		seen[key] = true

		satisfied := false
		var stale []observedTarget
		var staleWhy []string
		for _, t := range existing {
			if !t.sameEndpoint(d, siteID) {
				continue
			}
			if ok, why := t.inService(d); ok {
				satisfied = true
				if t.id != "" {
					kept[t.id] = true
				}
				log.V(1).Info("Target already in service", "targetId", t.id, "ip", d.IP, "port", d.Port, "path", d.path())
				break
			} else {
				stale = append(stale, t)
				staleWhy = append(staleWhy, why)
			}
		}
		if satisfied {
			continue
		}

		// Replace rather than update: remove the stale target first so the
		// resource never holds two targets for one endpoint.
		for i, t := range stale {
			deleteTarget(t, "drift: "+staleWhy[i])
		}

		if err := ctx.Err(); err != nil {
			return result, err
		}
		created, err := pc.CreateTargetRaw(ctx, resourceID, d.payload(siteID))
		if err != nil {
			return result, fmt.Errorf("failed to create target %s:%d: %w", d.IP, d.Port, err)
		}
		id := numericToString(created["targetId"])
		kept[id] = true
		result.Created = append(result.Created, createdTarget{ID: id, desiredTarget: d})
		result.Remaining++
		log.Info("Created target", "targetId", id, "ip", d.IP, "port", d.Port, "path", d.path(), "resourceID", resourceID)
	}

	for _, t := range existing {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if t.id == "" || kept[t.id] {
			continue
		}
		if !owns.owns(t) {
			log.V(1).Info("Leaving target owned by another route", "targetId", t.id, "path", t.path)
			continue
		}
		deleteTarget(t, "orphaned")
	}

	return result, nil
}

// releaseTargets deletes every target the route owns on a resource. It is the
// delete-time counterpart of syncTargets and uses the same ownership rule.
func releaseTargets(
	ctx context.Context,
	pc pangolin.ClientInterface,
	resourceID string,
	owns targetOwnership,
	log logr.Logger,
) (targetSyncResult, error) {
	return syncTargets(ctx, pc, resourceID, 0, nil, owns, log)
}
