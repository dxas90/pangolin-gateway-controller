package testutil

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"

	"github.com/dxas90/pangolin-gateway-controller/pkg/pangolin"
)

// FakePangolin is a stateful in-memory Pangolin. Unlike MockPangolinClient it
// needs no per-call stubbing: tests seed state, run the code under test, and
// assert on the state Pangolin ends up holding.
//
// Values returned from the raw (map) methods have been through a JSON round
// trip, so numbers are float64 exactly as they are from the real client.
type FakePangolin struct {
	mu sync.Mutex

	nextID    int
	sites     []pangolin.Site
	resources []map[string]interface{}
	targets   map[string][]map[string]interface{} // by resource ID
	domains   []map[string]interface{}

	faults map[string]error
	calls  map[string]int
}

var _ pangolin.ClientInterface = (*FakePangolin)(nil)

// NewFakePangolin returns an empty in-memory Pangolin.
func NewFakePangolin() *FakePangolin {
	return &FakePangolin{
		nextID:  100,
		targets: map[string][]map[string]interface{}{},
		faults:  map[string]error{},
		calls:   map[string]int{},
	}
}

// --- test controls -------------------------------------------------------

// FailOn makes every call to the named ClientInterface method return err.
// Pass a nil err to clear the fault.
func (f *FakePangolin) FailOn(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.faults, method)
		return
	}
	f.faults[method] = err
}

// Calls reports how many times the named method was invoked.
func (f *FakePangolin) Calls(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// SeedResource adds a resource and returns its ID.
func (f *FakePangolin) SeedResource(data map[string]interface{}) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addResource(data)
}

// SeedTarget adds a target to a resource and returns its ID.
func (f *FakePangolin) SeedTarget(resourceID string, data map[string]interface{}) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addTarget(resourceID, data)
}

// SeedDomains replaces the organisation's domain list.
func (f *FakePangolin) SeedDomains(domains ...map[string]interface{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.domains = nil
	for _, d := range domains {
		f.domains = append(f.domains, roundTrip(d))
	}
}

// Targets returns a copy of the targets currently held for a resource.
func (f *FakePangolin) Targets(resourceID string) []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copyMaps(f.targets[resourceID])
}

// Resources returns a copy of the resources currently held.
func (f *FakePangolin) Resources() []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copyMaps(f.resources)
}

// HasResource reports whether a resource with the given ID exists.
func (f *FakePangolin) HasResource(resourceID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resourceIndex(resourceID) >= 0
}

// --- internals -----------------------------------------------------------

func (f *FakePangolin) enter(method string) error {
	f.calls[method]++
	return f.faults[method]
}

func (f *FakePangolin) newID() int {
	f.nextID++
	return f.nextID
}

func (f *FakePangolin) addResource(data map[string]interface{}) string {
	res := roundTrip(data)
	id := f.newID()
	res["resourceId"] = float64(id)
	f.resources = append(f.resources, res)
	return strconv.Itoa(id)
}

func (f *FakePangolin) addTarget(resourceID string, data map[string]interface{}) string {
	tgt := roundTrip(data)
	id := f.newID()
	tgt["targetId"] = float64(id)
	if _, ok := tgt["enabled"]; !ok {
		tgt["enabled"] = true
	}
	f.targets[resourceID] = append(f.targets[resourceID], tgt)
	return strconv.Itoa(id)
}

func (f *FakePangolin) resourceIndex(resourceID string) int {
	for i, res := range f.resources {
		if idString(res["resourceId"]) == resourceID {
			return i
		}
	}
	return -1
}

func notFound(method, endpoint string) error {
	return &pangolin.APIError{StatusCode: 404, Method: method, Endpoint: endpoint, Message: "not found"}
}

func idString(v interface{}) string {
	switch n := v.(type) {
	case float64:
		return strconv.FormatFloat(n, 'f', 0, 64)
	case int:
		return strconv.Itoa(n)
	case string:
		return n
	default:
		return fmt.Sprintf("%v", v)
	}
}

// roundTrip returns a deep copy shaped the way encoding/json decodes it.
func roundTrip(in map[string]interface{}) map[string]interface{} {
	raw, err := json.Marshal(in)
	if err != nil {
		panic(fmt.Sprintf("FakePangolin: value is not JSON-encodable: %v", err))
	}
	out := map[string]interface{}{}
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(fmt.Sprintf("FakePangolin: %v", err))
	}
	return out
}

func copyMaps(in []map[string]interface{}) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(in))
	for _, m := range in {
		out = append(out, roundTrip(m))
	}
	return out
}

// --- sites ---------------------------------------------------------------

func (f *FakePangolin) PickSiteDefaults(ctx context.Context) (*pangolin.SiteDefaults, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("PickSiteDefaults"); err != nil {
		return nil, err
	}
	id := f.newID()
	return &pangolin.SiteDefaults{
		ExitNodeID: 1,
		Address:    "100.90.128.1/24",
		Subnet:     "100.90.128.0/24",
		NewtID:     fmt.Sprintf("newt-%d", id),
		NewtSecret: fmt.Sprintf("secret-%d", id),
	}, nil
}

// CreateSite mirrors the real API: the returned site carries no credentials.
func (f *FakePangolin) CreateSite(ctx context.Context, site *pangolin.Site) (*pangolin.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("CreateSite"); err != nil {
		return nil, err
	}
	created := *site
	created.ID = f.newID()
	created.Secret = ""
	created.NewtID = ""
	f.sites = append(f.sites, created)
	out := created
	return &out, nil
}

func (f *FakePangolin) GetSite(ctx context.Context, siteID string) (*pangolin.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("GetSite"); err != nil {
		return nil, err
	}
	for _, s := range f.sites {
		if strconv.Itoa(s.ID) == siteID {
			out := s
			return &out, nil
		}
	}
	return nil, notFound("GET", "/site/"+siteID)
}

func (f *FakePangolin) ListSites(ctx context.Context) ([]pangolin.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("ListSites"); err != nil {
		return nil, err
	}
	return append([]pangolin.Site(nil), f.sites...), nil
}

func (f *FakePangolin) DeleteSite(ctx context.Context, siteID int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("DeleteSite"); err != nil {
		return err
	}
	for i, s := range f.sites {
		if s.ID == siteID {
			f.sites = append(f.sites[:i], f.sites[i+1:]...)
			return nil
		}
	}
	return notFound("DELETE", fmt.Sprintf("/site/%d", siteID))
}

// --- resources -----------------------------------------------------------

func (f *FakePangolin) CreateResource(ctx context.Context, resourceData map[string]interface{}) (map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("CreateResource"); err != nil {
		return nil, err
	}
	id := f.addResource(resourceData)
	return roundTrip(f.resources[f.resourceIndex(id)]), nil
}

func (f *FakePangolin) ListResources(ctx context.Context) ([]map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("ListResources"); err != nil {
		return nil, err
	}
	return copyMaps(f.resources), nil
}

func (f *FakePangolin) UpdateResource(ctx context.Context, resourceID string, data map[string]interface{}) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("UpdateResource"); err != nil {
		return err
	}
	i := f.resourceIndex(resourceID)
	if i < 0 {
		return notFound("POST", "/public-resource/"+resourceID)
	}
	for k, v := range roundTrip(data) {
		f.resources[i][k] = v
	}
	return nil
}

// DeleteResource removes the resource and, like the real cascade, its targets.
func (f *FakePangolin) DeleteResource(ctx context.Context, resourceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("DeleteResource"); err != nil {
		return err
	}
	i := f.resourceIndex(resourceID)
	if i < 0 {
		return notFound("DELETE", "/public-resource/"+resourceID)
	}
	f.resources = append(f.resources[:i], f.resources[i+1:]...)
	delete(f.targets, resourceID)
	return nil
}

func (f *FakePangolin) DisableSSO(ctx context.Context, resourceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("DisableSSO"); err != nil {
		return err
	}
	i := f.resourceIndex(resourceID)
	if i < 0 {
		return notFound("POST", "/public-resource/"+resourceID)
	}
	f.resources[i]["sso"] = false
	return nil
}

// --- targets -------------------------------------------------------------

func (f *FakePangolin) CreateTargetRaw(ctx context.Context, resourceID string, targetData map[string]interface{}) (map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("CreateTargetRaw"); err != nil {
		return nil, err
	}
	// Pangolin validates the body: priority must be an integer in 1..1000.
	if raw, ok := roundTrip(targetData)["priority"]; ok && raw != nil {
		if p, isNum := raw.(float64); !isNum || p < 1 || p > 1000 || p != float64(int(p)) {
			return nil, &pangolin.APIError{
				StatusCode: 400,
				Endpoint:   "/public-resource/" + resourceID + "/target",
				Message:    "priority must be an integer between 1 and 1000",
			}
		}
	}
	f.addTarget(resourceID, targetData)
	list := f.targets[resourceID]
	return roundTrip(list[len(list)-1]), nil
}

func (f *FakePangolin) ListTargetsRaw(ctx context.Context, resourceID string) ([]map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("ListTargetsRaw"); err != nil {
		return nil, err
	}
	return copyMaps(f.targets[resourceID]), nil
}

func (f *FakePangolin) DeleteTarget(ctx context.Context, targetID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("DeleteTarget"); err != nil {
		return err
	}
	for resID, list := range f.targets {
		for i, tgt := range list {
			if idString(tgt["targetId"]) == targetID {
				f.targets[resID] = append(list[:i], list[i+1:]...)
				return nil
			}
		}
	}
	return notFound("DELETE", "/target/"+targetID)
}

// --- misc ----------------------------------------------------------------

func (f *FakePangolin) ListDomains(ctx context.Context) ([]map[string]interface{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("ListDomains"); err != nil {
		return nil, err
	}
	return copyMaps(f.domains), nil
}

func (f *FakePangolin) GetServerVersion(ctx context.Context, newtEndpoint, newtID, newtSecret string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.enter("GetServerVersion"); err != nil {
		return "", err
	}
	return "1.25.3", nil
}

func (f *FakePangolin) Ping(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enter("Ping")
}
