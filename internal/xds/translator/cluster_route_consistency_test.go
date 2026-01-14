// Copyright Envoy Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"testing"

	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/gateway/internal/ir"
)

// TestRouteClusterConsistency verifies that routes are only added to the virtual host
// if their corresponding cluster is successfully created.
//
// This test addresses a bug where routes were added BEFORE cluster creation,
// and if cluster creation failed, the route remained pointing to a non-existent cluster.
// This results in "cluster_not_found" (NC) errors in Envoy.
//
// Bug location: internal/xds/translator/translator.go:551-618
// - Line 577: vHost.Routes = append(vHost.Routes, xdsRoute) - Route added BEFORE cluster
// - Line 607-618: processXdsCluster() - Cluster created AFTER route is added
// - If cluster creation fails, error is collected but route is NOT removed
func TestRouteClusterConsistency(t *testing.T) {
	// Test case: route with destination that has empty host should NOT be in routes
	// because cluster creation will fail for empty endpoints
	testCases := []struct {
		name           string
		irInput        *ir.Xds
		expectRoutes   []string // route names that should be in output
		expectClusters []string // cluster names that should be in output
	}{
		{
			name: "valid_route_with_valid_destination",
			irInput: &ir.Xds{
				HTTP: []*ir.HTTPListener{
					{
						CoreListenerDetails: ir.CoreListenerDetails{
							Name:    "test-listener",
							Address: "::",
							Port:    8080,
						},
						Hostnames: []string{"*"},
						Routes: []*ir.HTTPRoute{
							{
								Name:     "valid-route",
								Hostname: "*",
								Destination: &ir.RouteDestination{
									Name: "valid-cluster",
									Settings: []*ir.DestinationSetting{
										{
											Endpoints: []*ir.DestinationEndpoint{
												{Host: "1.2.3.4", Port: 8080},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expectRoutes:   []string{"valid-route"},
			expectClusters: []string{"valid-cluster"},
		},
		{
			name: "route_with_empty_endpoint_host_should_not_be_added",
			irInput: &ir.Xds{
				HTTP: []*ir.HTTPListener{
					{
						CoreListenerDetails: ir.CoreListenerDetails{
							Name:    "test-listener",
							Address: "::",
							Port:    8080,
						},
						Hostnames: []string{"*"},
						Routes: []*ir.HTTPRoute{
							{
								Name:     "valid-route",
								Hostname: "*",
								Destination: &ir.RouteDestination{
									Name: "valid-cluster",
									Settings: []*ir.DestinationSetting{
										{
											Endpoints: []*ir.DestinationEndpoint{
												{Host: "1.2.3.4", Port: 8080},
											},
										},
									},
								},
							},
							{
								Name:     "invalid-route",
								Hostname: "*",
								Destination: &ir.RouteDestination{
									Name: "invalid-cluster",
									Settings: []*ir.DestinationSetting{
										{
											Endpoints: []*ir.DestinationEndpoint{
												{Host: "", Port: 8080}, // Empty host causes cluster creation to fail
											},
										},
									},
								},
							},
						},
					},
				},
			},
			// BUG: Currently both routes are added, but invalid-cluster is NOT created
			// EXPECTED: Only valid-route should be added because invalid-cluster creation fails
			expectRoutes:   []string{"valid-route"},       // Should NOT include "invalid-route"
			expectClusters: []string{"valid-cluster"},     // Should NOT include "invalid-cluster"
		},
		{
			name: "mixed_valid_invalid_routes_only_valid_should_be_added",
			irInput: &ir.Xds{
				HTTP: []*ir.HTTPListener{
					{
						CoreListenerDetails: ir.CoreListenerDetails{
							Name:    "test-listener",
							Address: "::",
							Port:    8080,
						},
						Hostnames: []string{"*"},
						Routes: []*ir.HTTPRoute{
							{
								Name:     "route-1-valid",
								Hostname: "*",
								Destination: &ir.RouteDestination{
									Name: "cluster-1",
									Settings: []*ir.DestinationSetting{
										{
											Endpoints: []*ir.DestinationEndpoint{
												{Host: "10.0.0.1", Port: 8080},
											},
										},
									},
								},
							},
							{
								Name:     "route-2-invalid",
								Hostname: "*",
								Destination: &ir.RouteDestination{
									Name: "cluster-2",
									Settings: []*ir.DestinationSetting{
										{
											Endpoints: []*ir.DestinationEndpoint{
												{Host: "", Port: 8080}, // Invalid - empty host
											},
										},
									},
								},
							},
							{
								Name:     "route-3-valid",
								Hostname: "*",
								Destination: &ir.RouteDestination{
									Name: "cluster-3",
									Settings: []*ir.DestinationSetting{
										{
											Endpoints: []*ir.DestinationEndpoint{
												{Host: "10.0.0.3", Port: 8080},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			// Only routes with successfully created clusters should be in the output
			expectRoutes:   []string{"route-1-valid", "route-3-valid"},
			expectClusters: []string{"cluster-1", "cluster-3"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &Translator{}
			tCtx, err := tr.Translate(tc.irInput)

			// Translation may return error for partial failures, but should still produce output
			if len(tc.expectRoutes) > 0 || len(tc.expectClusters) > 0 {
				require.NotNil(t, tCtx)
			}

			// Get routes from translation result
			var actualRouteNames []string
			if routes, ok := tCtx.XdsResources[resourcev3.RouteType]; ok {
				for _, r := range routes {
					rc := r.(*routev3.RouteConfiguration)
					for _, vHost := range rc.VirtualHosts {
						for _, route := range vHost.Routes {
							actualRouteNames = append(actualRouteNames, route.Name)
						}
					}
				}
			}

			// Get clusters from translation result
			var actualClusterNames []string
			if clusters, ok := tCtx.XdsResources[resourcev3.ClusterType]; ok {
				for _, c := range clusters {
					// Type assertion to get cluster name
					if cluster, ok := c.(interface{ GetName() string }); ok {
						actualClusterNames = append(actualClusterNames, cluster.GetName())
					}
				}
			}

			// CRITICAL ASSERTION: Every route in the output should have a corresponding cluster
			// This is the core of the bug - routes should NOT reference non-existent clusters
			for _, routeName := range actualRouteNames {
				// Find the cluster name this route references
				for _, r := range tCtx.XdsResources[resourcev3.RouteType] {
					rc := r.(*routev3.RouteConfiguration)
					for _, vHost := range rc.VirtualHosts {
						for _, route := range vHost.Routes {
							if route.Name == routeName {
								if routeAction := route.GetRoute(); routeAction != nil {
									clusterName := routeAction.GetCluster()
									if clusterName != "" {
										// Verify this cluster exists
										found := false
										for _, c := range actualClusterNames {
											if c == clusterName {
												found = true
												break
											}
										}
										require.True(t, found,
											"Route %q references cluster %q which does not exist in the xDS output. "+
												"This would cause 'cluster_not_found' (NC) errors in Envoy. "+
												"Routes should only be added if their cluster is successfully created.",
											routeName, clusterName)
									}
								}
							}
						}
					}
				}
			}

			// Also verify expected routes and clusters match
			require.ElementsMatch(t, tc.expectRoutes, actualRouteNames,
				"Routes mismatch: expected %v, got %v", tc.expectRoutes, actualRouteNames)
			require.ElementsMatch(t, tc.expectClusters, actualClusterNames,
				"Clusters mismatch: expected %v, got %v", tc.expectClusters, actualClusterNames)

			// Log error if present (partial failures are expected for invalid routes)
			if err != nil {
				t.Logf("Translation returned error (expected for partial failures): %v", err)
			}
		})
	}
}
