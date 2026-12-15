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

// The number of egress routes on a PNI access point is a quota enforced by the API (10, then raised
// to 20), so the provider must not cap it client-side. These tests run plan-time validation only
// (no API calls) and fail if a MaxItems on routes is reintroduced.
func pniAccessPointConfig(routeCount int) *terraform.ResourceConfig {
	routes := make([]interface{}, routeCount)
	for i := range routes {
		routes[i] = fmt.Sprintf("10.%d.0.0/16", i)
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

func TestAccessPointPNIRoutesHasNoClientSideMaxItems(t *testing.T) {
	// 10 was the old client-side cap, 20 is the current API quota, 50 proves there is no cap at all.
	for _, n := range []int{1, 10, 11, 20, 50} {
		if diags := accessPointResource().Validate(pniAccessPointConfig(n)); diags.HasError() {
			t.Errorf("%d routes must pass plan-time validation, got: %v", n, diags)
		}
	}
}
