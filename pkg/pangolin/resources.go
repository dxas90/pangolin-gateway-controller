package pangolin

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// This file is the resource side of the Pangolin seam the controllers use.
// The raw client methods speak in untyped maps and leave idempotency to the
// caller; the functions here own those details once: reading IDs out of
// responses, finding a resource by name or ID, adopting a resource that
// already exists, tolerating a resource that is already gone, and recognising
// a deleted site.

// Resource is a Pangolin resource as the controllers see it.
type Resource struct {
	ID   string
	Name string
	raw  map[string]interface{}
}

// SSOEnabled reports whether SSO is enabled on the resource.
func (r Resource) SSOEnabled() bool {
	sso, _ := r.raw["sso"].(bool)
	return sso
}

// HasHeaders reports whether the resource has any custom headers configured.
func (r Resource) HasHeaders() bool {
	return r.raw["headers"] != nil
}

// ProxyPort returns the resource's proxy port, if it has one.
func (r Resource) ProxyPort() (int, bool) {
	port, ok := r.raw["proxyPort"].(float64)
	return int(port), ok
}

// Resources is a snapshot of an organisation's resources.
type Resources []Resource

// ByName returns the resource with the given name.
func (rs Resources) ByName(name string) (Resource, bool) {
	for _, r := range rs {
		if r.Name == name {
			return r, true
		}
	}
	return Resource{}, false
}

// ByID returns the resource with the given ID.
func (rs Resources) ByID(id string) (Resource, bool) {
	for _, r := range rs {
		if r.ID == id {
			return r, true
		}
	}
	return Resource{}, false
}

// FetchResources lists the organisation's resources. Entries Pangolin returned
// without a resource ID are dropped: nothing can be done with them.
func FetchResources(ctx context.Context, c ClientInterface) (Resources, error) {
	raw, err := c.ListResources(ctx)
	if err != nil {
		return nil, err
	}
	return ResourcesFromRaw(raw), nil
}

// ResourcesFromRaw builds a snapshot from an already-decoded resource list.
func ResourcesFromRaw(raw []map[string]interface{}) Resources {
	out := make(Resources, 0, len(raw))
	for _, r := range raw {
		id, ok := idFrom(r, "resourceId")
		if !ok {
			continue
		}
		name, _ := r["name"].(string)
		out = append(out, Resource{ID: id, Name: name, raw: r})
	}
	return out
}

// CreateOrAdoptResource creates a resource from spec and returns its ID. When
// Pangolin answers 409 because a resource of that name was created
// concurrently, the existing resource is adopted instead; adopted reports
// which happened. spec must carry a "name".
func CreateOrAdoptResource(ctx context.Context, c ClientInterface, spec map[string]interface{}) (id string, adopted bool, err error) {
	created, createErr := c.CreateResource(ctx, spec)
	if createErr == nil {
		id, ok := idFrom(created, "resourceId")
		if !ok {
			return "", false, fmt.Errorf("no resourceId in response")
		}
		return id, false, nil
	}

	if apiErr, ok := AsAPIError(createErr); ok && apiErr.IsConflict() {
		if name, _ := spec["name"].(string); name != "" {
			if existing, listErr := FetchResources(ctx, c); listErr == nil {
				if res, found := existing.ByName(name); found {
					return res.ID, true, nil
				}
			}
		}
	}
	return "", false, fmt.Errorf("failed to create resource: %w", createErr)
}

// DeleteResourceIfExists deletes a resource (and with it, its targets). A
// resource that is already gone is not an error.
func DeleteResourceIfExists(ctx context.Context, c ClientInterface, resourceID string) error {
	err := c.DeleteResource(ctx, resourceID)
	if apiErr, ok := AsAPIError(err); ok && apiErr.IsNotFound() {
		return nil
	}
	return err
}

// IsSiteGone reports whether err says the Pangolin site a target refers to no
// longer exists (404 "Site with ID N not found"). This happens when a site is
// deleted directly in Pangolin after its Gateway was last reconciled.
func IsSiteGone(err error) bool {
	if err == nil {
		return false
	}
	apiErr, ok := AsAPIError(err)
	return ok && apiErr.IsNotFound() && strings.Contains(apiErr.Message, "Site")
}

// idFrom reads an identifier out of a decoded API response. JSON numbers
// arrive as float64 and must not be rendered in exponent form.
func idFrom(m map[string]interface{}, key string) (string, bool) {
	var id string
	switch v := m[key].(type) {
	case nil:
		return "", false
	case float64:
		id = strconv.FormatFloat(v, 'f', 0, 64)
	case string:
		id = v
	default:
		id = fmt.Sprintf("%v", v)
	}
	return id, id != ""
}
