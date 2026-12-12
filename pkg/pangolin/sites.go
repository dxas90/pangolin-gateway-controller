package pangolin

import (
	"context"
	"fmt"

	"github.com/dxas90/pangolin-gateway-controller/pkg/metrics"
)

// This file is the site side of the Pangolin seam the controllers use. It owns
// two quirks of the Integration API: a site's newt credentials are handed out
// once, by PickSiteDefaults, and are never returned again; and a site that is
// already gone answers 404.

// EnsureSite returns the newt site with the given name, creating it if it does
// not exist.
//
// created reports whether this call created the site. Only then does the
// returned site carry newt credentials (NewtID, Secret): for a site that
// already existed they cannot be read back, and whoever created it holds them.
func EnsureSite(ctx context.Context, c ClientInterface, name string) (site *Site, created bool, err error) {
	sites, err := c.ListSites(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("failed to list sites: %w", err)
	}
	metrics.PangolinSites.WithLabelValues("all").Set(float64(len(sites)))

	for _, existing := range sites {
		if existing.Name == name {
			return &Site{ID: existing.ID, Name: existing.Name}, false, nil
		}
	}

	// PickSiteDefaults allocates the subnet, exit node and credentials.
	defaults, err := c.PickSiteDefaults(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get site defaults: %w", err)
	}
	createdSite, err := c.CreateSite(ctx, &Site{
		Name:       name,
		Type:       "newt",
		Subnet:     defaults.Subnet,
		Address:    defaults.ClientAddress,
		ExitNodeID: defaults.ExitNodeID,
		Secret:     defaults.NewtSecret,
		NewtID:     defaults.NewtID,
	})
	if err != nil {
		return nil, false, fmt.Errorf("failed to create site: %w", err)
	}

	// CreateSite does not echo the credentials; carry them over.
	createdSite.NewtID = defaults.NewtID
	createdSite.Secret = defaults.NewtSecret
	return createdSite, true, nil
}

// FindSite looks a site up by ID. A site that does not exist is reported
// through found, not as an error.
func FindSite(ctx context.Context, c ClientInterface, siteID string) (site *Site, found bool, err error) {
	site, err = c.GetSite(ctx, siteID)
	if err != nil {
		if apiErr, ok := AsAPIError(err); ok && apiErr.IsNotFound() {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("failed to get site %s: %w", siteID, err)
	}
	return site, true, nil
}

// DeleteSiteIfExists deletes a site. A site that is already gone is not an
// error.
func DeleteSiteIfExists(ctx context.Context, c ClientInterface, siteID int) error {
	err := c.DeleteSite(ctx, siteID)
	if apiErr, ok := AsAPIError(err); ok && apiErr.IsNotFound() {
		return nil
	}
	return err
}
