package controller

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/dxas90/pangolin-gateway-controller/pkg/testutil"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSite = 42

// httpTarget is a target as an HTTPRoute would have created it.
func httpTarget(ip string, port int, path string, priority int) map[string]interface{} {
	return map[string]interface{}{
		"siteId": testSite, "ip": ip, "port": port, "enabled": true,
		"method": "http", "path": path, "pathMatchType": "prefix", "priority": priority,
	}
}

// l4Target is a target as a TCPRoute or GRPCRoute would have created it.
func l4Target(ip string, port int) map[string]interface{} {
	return map[string]interface{}{"siteId": testSite, "ip": ip, "port": port, "enabled": true}
}

func wantHTTP(ip string, port int, path string, priority int) desiredTarget {
	return desiredTarget{IP: ip, Port: port, Routing: &targetRouting{
		Path: path, PathMatchType: "prefix", Method: "http", Priority: priority,
	}}
}

// endpoints summarises the targets Pangolin holds for a resource as sorted
// "ip:port path" strings.
func endpoints(fp *testutil.FakePangolin, resourceID string) []string {
	var out []string
	for _, t := range fp.Targets(resourceID) {
		s := t["ip"].(string) + ":" + numericToString(t["port"])
		if p, ok := t["path"].(string); ok {
			s += " " + p
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func TestSyncTargets(t *testing.T) {
	ctx := context.Background()
	log := logr.Discard()

	t.Run("creates missing targets", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "app.example.com"})

		result, err := syncTargets(ctx, fp, res, testSite,
			[]desiredTarget{wantHTTP("10.0.0.1", 80, "/", 110), wantHTTP("10.0.0.2", 80, "/api", 210)},
			ownsPaths("/", "/api"), log)

		require.NoError(t, err)
		assert.Len(t, result.Created, 2)
		assert.Equal(t, 2, result.Remaining)
		assert.Equal(t, []string{"10.0.0.1:80 /", "10.0.0.2:80 /api"}, endpoints(fp, res))
	})

	t.Run("is idempotent", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "app.example.com"})
		desired := []desiredTarget{wantHTTP("10.0.0.1", 80, "/", 110)}

		_, err := syncTargets(ctx, fp, res, testSite, desired, ownsPaths("/"), log)
		require.NoError(t, err)
		result, err := syncTargets(ctx, fp, res, testSite, desired, ownsPaths("/"), log)
		require.NoError(t, err)

		assert.Empty(t, result.Created)
		assert.Empty(t, result.Deleted)
		assert.Equal(t, 1, fp.Calls("CreateTargetRaw"))
		assert.Equal(t, 0, fp.Calls("DeleteTarget"))
	})

	t.Run("duplicate desired endpoints create one target", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "grpc"})

		_, err := syncTargets(ctx, fp, res, testSite,
			[]desiredTarget{{IP: "10.0.0.1", Port: 9000}, {IP: "10.0.0.1", Port: 9000}},
			ownsWholeResource(), log)

		require.NoError(t, err)
		assert.Equal(t, []string{"10.0.0.1:9000"}, endpoints(fp, res))
	})

	t.Run("replaces a drifted target", func(t *testing.T) {
		for name, drifted := range map[string]map[string]interface{}{
			"priority": httpTarget("10.0.0.1", 80, "/", 999),
			"pathMatchType": func() map[string]interface{} {
				m := httpTarget("10.0.0.1", 80, "/", 110)
				m["pathMatchType"] = "exact"
				return m
			}(),
			"method": func() map[string]interface{} {
				m := httpTarget("10.0.0.1", 80, "/", 110)
				m["method"] = "https"
				return m
			}(),
			"disabled": func() map[string]interface{} {
				m := httpTarget("10.0.0.1", 80, "/", 110)
				m["enabled"] = false
				return m
			}(),
		} {
			t.Run(name, func(t *testing.T) {
				fp := testutil.NewFakePangolin()
				res := fp.SeedResource(map[string]interface{}{"name": "app.example.com"})
				stale := fp.SeedTarget(res, drifted)

				result, err := syncTargets(ctx, fp, res, testSite,
					[]desiredTarget{wantHTTP("10.0.0.1", 80, "/", 110)}, ownsPaths("/"), log)

				require.NoError(t, err)
				assert.Equal(t, []string{stale}, result.Deleted)
				require.Len(t, fp.Targets(res), 1)
				got := fp.Targets(res)[0]
				assert.Equal(t, "110", numericToString(got["priority"]))
				assert.Equal(t, "prefix", got["pathMatchType"])
				assert.Equal(t, "http", got["method"])
				assert.Equal(t, true, got["enabled"])
			})
		}
	})

	t.Run("target on another site is not reused", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "tcp"})
		other := l4Target("10.0.0.1", 5432)
		other["siteId"] = 7
		fp.SeedTarget(res, other)

		result, err := syncTargets(ctx, fp, res, testSite,
			[]desiredTarget{{IP: "10.0.0.1", Port: 5432}}, ownsWholeResource(), log)

		require.NoError(t, err)
		assert.Len(t, result.Created, 1)
		require.Len(t, fp.Targets(res), 1, "the other site's target is orphaned on a route-owned resource")
		assert.Equal(t, "42", numericToString(fp.Targets(res)[0]["siteId"]))
	})

	t.Run("route owning the whole resource removes every orphan", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "grpc"})
		fp.SeedTarget(res, l4Target("10.0.0.1", 9000))
		fp.SeedTarget(res, l4Target("10.0.0.9", 9000)) // backend since removed from the route

		result, err := syncTargets(ctx, fp, res, testSite,
			[]desiredTarget{{IP: "10.0.0.1", Port: 9000}}, ownsWholeResource(), log)

		require.NoError(t, err)
		assert.Len(t, result.Deleted, 1)
		assert.Equal(t, []string{"10.0.0.1:9000"}, endpoints(fp, res))
	})

	t.Run("route sharing a resource leaves other routes' paths alone", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "shared.example.com"})
		fp.SeedTarget(res, httpTarget("10.0.0.1", 80, "/", 110))    // ours, still wanted
		fp.SeedTarget(res, httpTarget("10.0.0.5", 80, "/", 120))    // ours, backend removed
		fp.SeedTarget(res, httpTarget("10.0.0.7", 80, "/api", 110)) // another HTTPRoute's
		fp.SeedTarget(res, l4Target("10.0.0.8", 80))                // no path: not ours

		result, err := syncTargets(ctx, fp, res, testSite,
			[]desiredTarget{wantHTTP("10.0.0.1", 80, "/", 110)}, ownsPaths("/"), log)

		require.NoError(t, err)
		assert.Len(t, result.Deleted, 1)
		assert.Equal(t, 3, result.Remaining)
		assert.Equal(t, []string{"10.0.0.1:80 /", "10.0.0.7:80 /api", "10.0.0.8:80"}, endpoints(fp, res))
	})

	t.Run("list failure aborts", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "app"})
		fp.FailOn("ListTargetsRaw", errors.New("boom"))

		_, err := syncTargets(ctx, fp, res, testSite,
			[]desiredTarget{{IP: "10.0.0.1", Port: 80}}, ownsWholeResource(), log)

		require.ErrorContains(t, err, "failed to list existing targets")
		assert.Equal(t, 0, fp.Calls("CreateTargetRaw"))
	})

	t.Run("create failure aborts", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "app"})
		fp.FailOn("CreateTargetRaw", errors.New("boom"))

		_, err := syncTargets(ctx, fp, res, testSite,
			[]desiredTarget{{IP: "10.0.0.1", Port: 80}}, ownsWholeResource(), log)

		require.ErrorContains(t, err, "failed to create target 10.0.0.1:80")
	})

	t.Run("delete failures are reported once and do not stop creates", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "app.example.com"})
		fp.SeedTarget(res, httpTarget("10.0.0.1", 80, "/", 999)) // drifted
		fp.FailOn("DeleteTarget", errors.New("timeout"))

		result, err := syncTargets(ctx, fp, res, testSite,
			[]desiredTarget{wantHTTP("10.0.0.1", 80, "/", 110)}, ownsPaths("/"), log)

		require.NoError(t, err)
		assert.Len(t, result.Created, 1)
		assert.Len(t, result.DeleteFailures, 1)
		assert.Equal(t, 1, fp.Calls("DeleteTarget"), "a failed delete is not retried within one sync")
		assert.Equal(t, 2, result.Remaining)
	})

	t.Run("cancelled context aborts before touching Pangolin", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "app"})
		cancelled, cancel := context.WithCancel(ctx)
		cancel()

		_, err := syncTargets(cancelled, fp, res, testSite, nil, ownsWholeResource(), log)

		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 0, fp.Calls("ListTargetsRaw"))
	})
}

func TestReleaseTargets(t *testing.T) {
	ctx := context.Background()
	log := logr.Discard()

	t.Run("deleting one route on a shared hostname keeps the other route's targets", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "shared.example.com"})
		fp.SeedTarget(res, httpTarget("10.0.0.1", 80, "/", 110))
		fp.SeedTarget(res, httpTarget("10.0.0.7", 80, "/api", 110))

		result, err := releaseTargets(ctx, fp, res, ownsPaths("/"), log)

		require.NoError(t, err)
		assert.Equal(t, 1, result.Remaining, "resource must be kept: another route still uses it")
		assert.Equal(t, []string{"10.0.0.7:80 /api"}, endpoints(fp, res))
	})

	t.Run("last route on a hostname leaves nothing behind", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "app.example.com"})
		fp.SeedTarget(res, httpTarget("10.0.0.1", 80, "/", 110))
		fp.SeedTarget(res, httpTarget("10.0.0.2", 80, "/api", 210))

		result, err := releaseTargets(ctx, fp, res, ownsPaths("/", "/api"), log)

		require.NoError(t, err)
		assert.Equal(t, 0, result.Remaining)
		assert.Empty(t, fp.Targets(res))
	})

	t.Run("failed deletes count as remaining", func(t *testing.T) {
		fp := testutil.NewFakePangolin()
		res := fp.SeedResource(map[string]interface{}{"name": "app.example.com"})
		fp.SeedTarget(res, httpTarget("10.0.0.1", 80, "/", 110))
		fp.FailOn("DeleteTarget", errors.New("timeout"))

		result, err := releaseTargets(ctx, fp, res, ownsPaths("/"), log)

		require.NoError(t, err)
		assert.Len(t, result.DeleteFailures, 1)
		assert.Equal(t, 1, result.Remaining)
	})
}
