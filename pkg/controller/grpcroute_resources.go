package controller

import (
	"context"
	"fmt"

	"github.com/dxas90/pangolin-gateway-controller/pkg/pangolin"

	"github.com/go-logr/logr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// grpcResourceName is the name of a GRPCRoute's Pangolin resource.
func grpcResourceName(route *gatewayv1.GRPCRoute) string {
	return fmt.Sprintf("%s-%s", route.Namespace, route.Name)
}

// routeResource describes the Pangolin resource a GRPCRoute keeps.
func (r *GRPCRouteReconciler) routeResource(route *gatewayv1.GRPCRoute, log logr.Logger) routeResource {
	return routeResource{
		Name: grpcResourceName(route),
		Create: func(ctx context.Context) (string, error) {
			return r.createPangolinResource(ctx, route, log)
		},
	}
}

// createPangolinResource creates a new resource in Pangolin for the GRPCRoute (TCP/UDP)
func (r *GRPCRouteReconciler) createPangolinResource(ctx context.Context, route *gatewayv1.GRPCRoute, log logr.Logger) (string, error) {
	// Get organization domains
	domains, err := r.PangolinClient.ListDomains(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to list organization domains: %w", err)
	}

	// Get the first hostname from the GRPCRoute
	subdomain := grpcResourceName(route)
	domainID := "domain1" // Default fallback
	protocol := "tcp"     // Default to TCP for gRPC

	if len(route.Spec.Hostnames) > 0 {
		hostname := string(route.Spec.Hostnames[0])

		// Use the shared extractSubdomainFromDomains helper with baseDomain field
		sub, id, err := extractSubdomainFromDomains(hostname, domains)
		if err == nil {
			subdomain = sub
			domainID = id
			log.Info("Matched hostname to domain", "hostname", hostname, "subdomain", subdomain, "domainID", domainID)
		} else if len(domains) > 0 {
			// ListDomains succeeded but no domain matches this hostname
			return "", fmt.Errorf("hostname %s does not match any configured Pangolin domain: %w", hostname, err)
		}
		// If domains is empty, keep the default fallback (subdomain=namespace-name, domainID="domain1")
	}

	// Check annotations for protocol override (tcp or udp)
	if proto, ok := route.Annotations["gateway.pangolin.net/protocol"]; ok {
		if proto == "tcp" || proto == "udp" {
			protocol = proto
		}
	}

	// Create resource via Integration API
	// Endpoint: PUT /org/{orgId}/resource
	// Pangolin 1.19.2: use canonical `mode` ("tcp"/"udp") instead of deprecated `http`+`protocol`.
	// `protocol` is constrained to "tcp"/"udp" above, which are valid `mode` values for raw resources.
	resourceData := map[string]interface{}{
		"name":          grpcResourceName(route),
		"subdomain":     subdomain,
		"mode":          protocol,
		"domainId":      domainID,
		"stickySession": false,
	}

	resourceID, adopted, err := pangolin.CreateOrAdoptResource(ctx, r.PangolinClient, resourceData)
	if err != nil {
		return "", err
	}
	if adopted {
		log.Info("Adopted existing resource after creation conflict", "resourceID", resourceID)
	}

	log.Info("Created Pangolin resource", "resourceID", resourceID, "subdomain", subdomain, "protocol", protocol)
	return resourceID, nil
}
