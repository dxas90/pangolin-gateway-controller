package pangolin

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubResources is a minimal ClientInterface for the resource functions: only
// the three resource methods they call are implemented.
type stubResources struct {
	ClientInterface
	list      []map[string]interface{}
	listErr   error
	createErr error
	created   map[string]interface{}
	deleteErr error
	deleted   []string
}

func (s *stubResources) ListResources(context.Context) ([]map[string]interface{}, error) {
	return s.list, s.listErr
}

func (s *stubResources) CreateResource(_ context.Context, _ map[string]interface{}) (map[string]interface{}, error) {
	return s.created, s.createErr
}

func (s *stubResources) DeleteResource(_ context.Context, id string) error {
	s.deleted = append(s.deleted, id)
	return s.deleteErr
}

func TestFetchResources(t *testing.T) {
	ctx := context.Background()

	t.Run("finds by name and by ID", func(t *testing.T) {
		c := &stubResources{list: []map[string]interface{}{
			{"name": "app.example.com", "resourceId": float64(42), "sso": true, "proxyPort": float64(5432)},
			{"name": "other.example.com", "resourceId": "res-7", "headers": []interface{}{}},
		}}
		resources, err := FetchResources(ctx, c)
		require.NoError(t, err)

		app, ok := resources.ByName("app.example.com")
		require.True(t, ok)
		assert.Equal(t, "42", app.ID)
		assert.True(t, app.SSOEnabled())
		assert.False(t, app.HasHeaders())
		port, hasPort := app.ProxyPort()
		assert.True(t, hasPort)
		assert.Equal(t, 5432, port)

		other, ok := resources.ByID("res-7")
		require.True(t, ok)
		assert.Equal(t, "other.example.com", other.Name)
		assert.True(t, other.HasHeaders())

		_, ok = resources.ByName("missing.example.com")
		assert.False(t, ok)
	})

	t.Run("large numeric IDs are not rendered in exponent form", func(t *testing.T) {
		c := &stubResources{list: []map[string]interface{}{{"name": "big", "resourceId": float64(12345678)}}}
		resources, err := FetchResources(ctx, c)
		require.NoError(t, err)
		big, _ := resources.ByName("big")
		assert.Equal(t, "12345678", big.ID)
	})

	t.Run("entries without an ID are dropped", func(t *testing.T) {
		c := &stubResources{list: []map[string]interface{}{{"name": "no-id", "resourceId": nil}, {"name": "empty-id", "resourceId": ""}}}
		resources, err := FetchResources(ctx, c)
		require.NoError(t, err)
		assert.Empty(t, resources)
	})

	t.Run("list error propagates", func(t *testing.T) {
		_, err := FetchResources(ctx, &stubResources{listErr: errors.New("boom")})
		require.Error(t, err)
	})

	t.Run("lookups on an empty snapshot find nothing", func(t *testing.T) {
		var none Resources
		_, ok := none.ByName("anything")
		assert.False(t, ok)
	})
}

func TestCreateOrAdoptResource(t *testing.T) {
	ctx := context.Background()
	spec := map[string]interface{}{"name": "app.example.com", "mode": "http"}

	t.Run("creates", func(t *testing.T) {
		c := &stubResources{created: map[string]interface{}{"resourceId": float64(9)}}
		id, adopted, err := CreateOrAdoptResource(ctx, c, spec)
		require.NoError(t, err)
		assert.Equal(t, "9", id)
		assert.False(t, adopted)
	})

	t.Run("response without an ID is an error", func(t *testing.T) {
		_, _, err := CreateOrAdoptResource(ctx, &stubResources{created: map[string]interface{}{}}, spec)
		require.ErrorContains(t, err, "no resourceId in response")
	})

	t.Run("adopts the existing resource on conflict", func(t *testing.T) {
		c := &stubResources{
			createErr: &APIError{StatusCode: 409, Message: "exists"},
			list:      []map[string]interface{}{{"name": "app.example.com", "resourceId": float64(5)}},
		}
		id, adopted, err := CreateOrAdoptResource(ctx, c, spec)
		require.NoError(t, err)
		assert.Equal(t, "5", id)
		assert.True(t, adopted)
	})

	t.Run("conflict with nothing to adopt is an error", func(t *testing.T) {
		c := &stubResources{createErr: &APIError{StatusCode: 409, Message: "exists"}}
		_, _, err := CreateOrAdoptResource(ctx, c, spec)
		apiErr, ok := AsAPIError(err)
		require.True(t, ok, "the API error stays reachable for callers")
		assert.True(t, apiErr.IsConflict())
	})

	t.Run("other errors are not adopted", func(t *testing.T) {
		c := &stubResources{
			createErr: &APIError{StatusCode: 500, Message: "down"},
			list:      []map[string]interface{}{{"name": "app.example.com", "resourceId": float64(5)}},
		}
		_, _, err := CreateOrAdoptResource(ctx, c, spec)
		require.Error(t, err)
	})
}

func TestDeleteResourceIfExists(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes", func(t *testing.T) {
		c := &stubResources{}
		require.NoError(t, DeleteResourceIfExists(ctx, c, "7"))
		assert.Equal(t, []string{"7"}, c.deleted)
	})

	t.Run("already gone is not an error", func(t *testing.T) {
		c := &stubResources{deleteErr: fmt.Errorf("wrapped: %w", &APIError{StatusCode: 404})}
		require.NoError(t, DeleteResourceIfExists(ctx, c, "7"))
	})

	t.Run("other failures propagate", func(t *testing.T) {
		c := &stubResources{deleteErr: &APIError{StatusCode: 500}}
		require.Error(t, DeleteResourceIfExists(ctx, c, "7"))
	})
}

func TestIsSiteGone(t *testing.T) {
	siteGone := &APIError{StatusCode: 404, Method: "GET", Endpoint: "/site/42", Message: "Site with ID 42 not found"}

	assert.False(t, IsSiteGone(nil))
	assert.False(t, IsSiteGone(errors.New("some error")))
	assert.True(t, IsSiteGone(siteGone))
	assert.True(t, IsSiteGone(fmt.Errorf("failed to create target: %w", siteGone)), "wrapped with %%w still matches")
	assert.False(t, IsSiteGone(errors.New("reconcile failed: "+siteGone.Error())), "flattened to text does not match")
	assert.False(t, IsSiteGone(&APIError{StatusCode: 404, Message: "Resource not found"}),
		"404 without 'Site' in the message is not site-gone")
	assert.False(t, IsSiteGone(&APIError{StatusCode: 500, Message: "Site with ID 42 not found"}),
		"non-404 is not site-gone")
}

// stubSites is a minimal ClientInterface for the site functions.
type stubSites struct {
	ClientInterface
	sites     []Site
	defaults  SiteDefaults
	created   *Site
	getErr    error
	deleteErr error
}

func (s *stubSites) ListSites(context.Context) ([]Site, error) { return s.sites, nil }

func (s *stubSites) PickSiteDefaults(context.Context) (*SiteDefaults, error) {
	d := s.defaults
	return &d, nil
}

func (s *stubSites) CreateSite(_ context.Context, site *Site) (*Site, error) {
	s.created = site
	// Like the real API: the response carries no credentials.
	return &Site{ID: 77, Name: site.Name}, nil
}

func (s *stubSites) GetSite(context.Context, string) (*Site, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return &Site{ID: 77, Name: "pgc-gw"}, nil
}

func (s *stubSites) DeleteSite(context.Context, int) error { return s.deleteErr }

func TestEnsureSite(t *testing.T) {
	ctx := context.Background()

	t.Run("a created site keeps the credentials PickSiteDefaults handed out", func(t *testing.T) {
		c := &stubSites{defaults: SiteDefaults{NewtID: "newt-1", NewtSecret: "s3cret", Subnet: "100.90.0.0/24", ClientAddress: "100.90.0.2", ExitNodeID: 3}}
		site, created, err := EnsureSite(ctx, c, "pgc-gw")
		require.NoError(t, err)
		assert.True(t, created)
		assert.Equal(t, 77, site.ID)
		assert.Equal(t, "newt-1", site.NewtID)
		assert.Equal(t, "s3cret", site.Secret)
		assert.Equal(t, "newt", c.created.Type)
		assert.Equal(t, "100.90.0.2", c.created.Address)
		assert.Equal(t, 3, c.created.ExitNodeID)
	})

	t.Run("an existing site is returned without credentials", func(t *testing.T) {
		c := &stubSites{sites: []Site{{ID: 5, Name: "pgc-gw", NewtID: "should-not-leak"}}}
		site, created, err := EnsureSite(ctx, c, "pgc-gw")
		require.NoError(t, err)
		assert.False(t, created)
		assert.Equal(t, 5, site.ID)
		assert.Empty(t, site.NewtID)
		assert.Nil(t, c.created)
	})
}

func TestFindSite(t *testing.T) {
	ctx := context.Background()

	_, found, err := FindSite(ctx, &stubSites{}, "77")
	require.NoError(t, err)
	assert.True(t, found)

	_, found, err = FindSite(ctx, &stubSites{getErr: &APIError{StatusCode: 404}}, "77")
	require.NoError(t, err, "a missing site is not an error")
	assert.False(t, found)

	_, _, err = FindSite(ctx, &stubSites{getErr: &APIError{StatusCode: 503}}, "77")
	require.Error(t, err, "an unreachable API is not evidence the site is gone")
}

func TestDeleteSiteIfExists(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, DeleteSiteIfExists(ctx, &stubSites{}, 77))
	require.NoError(t, DeleteSiteIfExists(ctx, &stubSites{deleteErr: &APIError{StatusCode: 404}}, 77))
	require.Error(t, DeleteSiteIfExists(ctx, &stubSites{deleteErr: &APIError{StatusCode: 500}}, 77))
}
