// Copyright 2021 Confluent Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package provider

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

// The number of egress routes on a PNI access point is a quota enforced by the API, so the provider
// must not limit it at plan time. The provider used to cap `routes` at 10 (MaxItems), which blocked
// users after the API quota was raised to 20.

// accessPointWithRoutes returns a valid aws_private_network_interface access point config
// that has exactly routeCount routes. Everything except the routes is fixed.
func accessPointWithRoutes(routeCount int) *terraform.ResourceConfig {
	routes := make([]interface{}, routeCount)
	for i := range routes {
		routes[i] = fmt.Sprintf("10.%d.0.0/16", i) // 10.0.0.0/16, 10.1.0.0/16, ...
	}

	return terraform.NewResourceConfigRaw(map[string]interface{}{
		"display_name": "pni-access-point",
		"environment":  []interface{}{map[string]interface{}{"id": "env-abc123"}},
		"gateway":      []interface{}{map[string]interface{}{"id": "gw-abc123"}},
		"aws_private_network_interface": []interface{}{map[string]interface{}{
			"network_interfaces": []interface{}{"eni-1", "eni-2", "eni-3", "eni-4", "eni-5", "eni-6"},
			"account":            "123456789012",
			"routes":             routes,
		}},
	})
}

// Plan-time validation only: no API calls. This fails if MaxItems is added back to `routes`.
func TestAccessPointRoutesAreNotLimitedAtPlanTime(t *testing.T) {
	tests := []struct {
		name       string
		routeCount int
	}{
		{"one route", 1},
		{"10 routes (the old provider limit)", 10},
		{"11 routes (just over the old limit)", 11},
		{"20 routes (the current API quota)", 20},
		{"50 routes (well over any quota)", 50},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			diags := accessPointResource().Validate(accessPointWithRoutes(tc.routeCount))
			if diags.HasError() {
				t.Errorf("expected %d routes to pass plan-time validation, got: %v", tc.routeCount, diags)
			}
		})
	}
}
