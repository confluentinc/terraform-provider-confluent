// Copyright 2026 Confluent Inc. All Rights Reserved.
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
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/confluentinc/terraform-provider-confluent/internal/provider/telemetry"
)

// retryTestServer answers each request with statuses[i] in turn, then 200 OK.
func retryTestServer(t *testing.T, statuses ...int) (*httptest.Server, *int32) {
	t.Helper()
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(atomic.AddInt32(&requests, 1))
		if n <= len(statuses) {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(statuses[n-1])
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

// newFastRetryClient builds a retry client with millisecond waits: these tests check what is recorded, not the wait.
func newFastRetryClient(t *testing.T, maxRetries int) *http.Client {
	t.Helper()
	client := NewRetryableClientFactory(context.Background(), WithMaxRetries(maxRetries)).CreateRetryableClient()
	retryClient := retryClientOf(t, "test", client)
	retryClient.RetryWaitMin, retryClient.RetryWaitMax = time.Millisecond, 30*time.Millisecond
	return client
}

// sendWithRetries makes one GET to server's path with the recorder in ctx.
func sendWithRetries(t *testing.T, ctx context.Context, maxRetries int, server *httptest.Server, path string) {
	t.Helper()
	client := newFastRetryClient(t, maxRetries)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

func usageFor(r *apiRetries) telemetry.Usage {
	var u telemetry.Usage
	r.apply(&u)
	return u
}

func TestRetryTelemetryThroughRetryClient(t *testing.T) {
	tests := map[string]struct {
		maxRetries   int
		statuses     []int
		wantRequests int32
		want         telemetry.Usage
	}{
		"no retries": {
			wantRequests: 1,
			maxRetries:   4,
			want:         telemetry.Usage{},
		},
		"rate limit recovered": {
			wantRequests: 3,
			maxRetries:   4,
			statuses:     []int{429, 429},
			want:         telemetry.Usage{RetryCount: 2, RetryStatusCode: 429, RetryEndpoint: "GET connect/v1/environments/{id}/clusters/{id}/connectors"},
		},
		"server error recovered": {
			wantRequests: 2,
			maxRetries:   4,
			statuses:     []int{503},
			want:         telemetry.Usage{RetryCount: 1, RetryStatusCode: 503, RetryEndpoint: "GET connect/v1/environments/{id}/clusters/{id}/connectors"},
		},
		"rate limit exhausted": {
			wantRequests: 3,
			maxRetries:   2,
			statuses:     []int{429, 429, 429},
			want:         telemetry.Usage{RetryCount: 2, RetriesExhausted: true, RetryStatusCode: 429, RetryEndpoint: "GET connect/v1/environments/{id}/clusters/{id}/connectors"},
		},
		"mixed statuses exhausted": {
			wantRequests: 3,
			maxRetries:   2,
			statuses:     []int{503, 429, 429},
			want:         telemetry.Usage{RetryCount: 2, RetriesExhausted: true, RetryStatusCode: 429, RetryEndpoint: "GET connect/v1/environments/{id}/clusters/{id}/connectors"},
		},
		"zero retries configured": {
			wantRequests: 1,
			maxRetries:   0,
			statuses:     []int{429},
			want:         telemetry.Usage{RetriesExhausted: true, RetryStatusCode: 429, RetryEndpoint: "GET connect/v1/environments/{id}/clusters/{id}/connectors"},
		},
		"non-retryable status": {
			wantRequests: 1,
			maxRetries:   4,
			statuses:     []int{404},
			want:         telemetry.Usage{},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			server, requests := retryTestServer(t, tc.statuses...)
			ctx, retries := withAPIRetries(context.Background())
			sendWithRetries(t, ctx, tc.maxRetries, server, "/connect/v1/environments/env-123/clusters/lkc-456/connectors/my-connector?expand=status")

			if got := usageFor(retries); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			if got := atomic.LoadInt32(requests); got != tc.wantRequests {
				t.Errorf("server saw %d requests, want %d", got, tc.wantRequests)
			}
		})
	}
}

func TestRetryTelemetryContextEndedDuringBackoffIsNotExhausted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	ctx, retries := withAPIRetries(context.Background())
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	sendWithRetries(t, ctx, 4, server, "/connect/v1/environments")

	if got := usageFor(retries); got.RetriesExhausted || got.RetryCount != 0 {
		t.Errorf("a request cut short mid-backoff must not count as exhausted, got %+v", got)
	}
}

func TestRetryTelemetryAggregatesRequestsAndReportsTheExhaustedOne(t *testing.T) {
	recovered, _ := retryTestServer(t, 503)
	exhausted, _ := retryTestServer(t, 429, 429)

	ctx, retries := withAPIRetries(context.Background())
	sendWithRetries(t, ctx, 4, recovered, "/iam/v2/service-accounts/sa-123")
	sendWithRetries(t, ctx, 1, exhausted, "/connect/v1/environments/env-123")

	want := telemetry.Usage{RetryCount: 2, RetriesExhausted: true, RetryStatusCode: 429, RetryEndpoint: "GET connect/v1/environments"}
	if got := usageFor(retries); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestRetryTelemetryIgnoresRequestsOutsideAnOperation(t *testing.T) {
	server, _ := retryTestServer(t, 429)
	var seen bool
	client := newFastRetryClient(t, 2)
	inner := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, seen = r.Context().Value(requestAttemptsKey{}).(*requestAttempts)
		return inner.RoundTrip(r)
	})
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if seen {
		t.Error("a request made outside a wrapped operation should not carry an attempt tracker")
	}
}

func TestRetryTelemetryTransportErrorExhausted(t *testing.T) {
	// The retry loop reports a transport error with no response.
	ctx, retries := withAPIRetries(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.confluent.cloud/iam/v2/api-keys", nil)
	req, attempts := withRequestAttempts(req)
	policy := recordingRetryPolicy(func(context.Context, *http.Response, error) (bool, error) { return true, nil })
	for i := 0; i < 3; i++ {
		_, _ = policy(req.Context(), nil, &url.Error{Op: "Post", Err: context.DeadlineExceeded})
	}
	finishRequest(req, attempts, 2)

	want := telemetry.Usage{RetryCount: 2, RetriesExhausted: true, RetryEndpoint: "POST iam/v2/api-keys"}
	if got := usageFor(retries); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestRetryEndpoint(t *testing.T) {
	tests := map[string]string{
		"/iam/v2/api-keys/ABCDEF123":                       "iam/v2/api-keys",
		"/iam/v2/service-accounts?page_size=100":           "iam/v2/service-accounts",
		"/cmk/v2/clusters/":                                "cmk/v2/clusters",
		"/dek-registry/v1/keks/my-kek":                     "dek-registry/v1/keks",
		"/sql/v1/organizations/1111aaaa-11aa/environments": "sql/v1/organizations",
		"/fcpm/v2":                      "fcpm/v2",
		"/sql/v1beta1/organizations":    "sql/v1beta1/organizations",
		"/catalog/v1/entity/type/kafka": "catalog/v1/entity",
		"/connect/v1/env-123":           "connect/v1",
		"/connect/v1/my_topic":          "connect/v1",
		// Schema Registry paths hold the subject name in the first segments, even when it looks like a version.
		"/subjects/orders-value/versions/latest":    "other",
		"/subjects/v1payroll/versions/latest":       "other",
		"/subjects/v1/versions":                     "other",
		"/config/v1payroll":                         "other",
		"/config/orders-value":                      "other",
		"/api/metadata/security/v2alpha1/authorize": "other",
		"/":                          "other",
		"/Orders/v1/environments":    "other",
		"/connect/1/environments":    "other",
		"/connect/v1payroll/things":  "other",
		"/unknown-group/v1/things":   "other",
		"/terraform-usage/v1/usages": "other",
	}
	for path, want := range tests {
		req := httptest.NewRequest(http.MethodGet, "https://api.confluent.cloud"+path, nil)
		if got := retryEndpoint(req); got != "GET "+want {
			t.Errorf("retryEndpoint(%q) = %q, want %q", path, got, "GET "+want)
		}
	}
}

// retryEndpointCase is one request the provider makes and the endpoint its retry telemetry must report.
type retryEndpointCase struct {
	name   string
	method string
	path   string
	want   string
}

// The identifiers used in the paths below. None of them may ever appear in a reported endpoint.
const (
	testClusterID     = "lkc-abc123"
	testTopicName     = "orders"
	testLinkName      = "orders-link"
	testEnvironmentID = "env-xyz789"
	testConnectorName = "orders-sink"
	testProviderID    = "op-abc123"
	testPoolID        = "pool-abc123"
)

// kafkaRestRetryEndpointCases are the Kafka REST v3 calls the provider makes, with each method and path
// as the Kafka REST SDK sends it.
var kafkaRestRetryEndpointCases = []retryEndpointCase{
	// confluent_kafka_topic, and confluent_api_key waiting for a new Kafka API key to sync.
	{"topics/create", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/topics", "POST kafka/v3/clusters/{id}/topics"},
	{"topics/list (api key sync)", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/topics", "GET kafka/v3/clusters/{id}/topics"},
	{"topics/read", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/topics/orders", "GET kafka/v3/clusters/{id}/topics"},
	{"topics/update partition count", http.MethodPatch, "/kafka/v3/clusters/lkc-abc123/topics/orders", "PATCH kafka/v3/clusters/{id}/topics"},
	{"topics/delete", http.MethodDelete, "/kafka/v3/clusters/lkc-abc123/topics/orders", "DELETE kafka/v3/clusters/{id}/topics"},
	{"topics/list configs", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/topics/orders/configs", "GET kafka/v3/clusters/{id}/topics/{id}/configs"},
	{"topics/alter configs", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/topics/orders/configs:alter", "POST kafka/v3/clusters/{id}/topics/{id}/configs:alter"},
	{"topics/name with dots", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/topics/orders.v1_eu/configs", "GET kafka/v3/clusters/{id}/topics/{id}/configs"},

	// confluent_kafka_acl: the ACL filter travels in the query string, which is never reported.
	{"acls/create", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/acls", "POST kafka/v3/clusters/{id}/acls"},
	{"acls/read", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/acls?resource_type=TOPIC&resource_name=orders&pattern_type=LITERAL&principal=User:sa-abc123&host=*&operation=READ&permission=ALLOW", "GET kafka/v3/clusters/{id}/acls"},
	{"acls/delete", http.MethodDelete, "/kafka/v3/clusters/lkc-abc123/acls?resource_type=TOPIC&resource_name=orders&principal=User:sa-abc123", "DELETE kafka/v3/clusters/{id}/acls"},

	// confluent_cluster_link.
	{"links/create", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/links?link_name=orders-link&validate_only=false", "POST kafka/v3/clusters/{id}/links"},
	{"links/read", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/links/orders-link", "GET kafka/v3/clusters/{id}/links"},
	{"links/delete", http.MethodDelete, "/kafka/v3/clusters/lkc-abc123/links/orders-link", "DELETE kafka/v3/clusters/{id}/links"},
	{"links/list configs", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/links/orders-link/configs", "GET kafka/v3/clusters/{id}/links/{id}/configs"},
	{"links/alter configs", http.MethodPut, "/kafka/v3/clusters/lkc-abc123/links/orders-link/configs:alter", "PUT kafka/v3/clusters/{id}/links/{id}/configs:alter"},

	// confluent_kafka_mirror_topic.
	{"mirrors/create", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/links/orders-link/mirrors", "POST kafka/v3/clusters/{id}/links/{id}/mirrors"},
	{"mirrors/read", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/links/orders-link/mirrors/orders", "GET kafka/v3/clusters/{id}/links/{id}/mirrors"},
	{"mirrors/promote", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/links/orders-link/mirrors:promote", "POST kafka/v3/clusters/{id}/links/{id}/mirrors:promote"},
	{"mirrors/failover", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/links/orders-link/mirrors:failover", "POST kafka/v3/clusters/{id}/links/{id}/mirrors:failover"},
	{"mirrors/pause", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/links/orders-link/mirrors:pause", "POST kafka/v3/clusters/{id}/links/{id}/mirrors:pause"},
	{"mirrors/resume", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/links/orders-link/mirrors:resume", "POST kafka/v3/clusters/{id}/links/{id}/mirrors:resume"},

	// confluent_kafka_cluster_config.
	{"broker-configs/list", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/broker-configs", "GET kafka/v3/clusters/{id}/broker-configs"},
	{"broker-configs/alter", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/broker-configs:alter", "POST kafka/v3/clusters/{id}/broker-configs:alter"},

	// Shapes that end the path early instead of guessing.
	{"cluster itself", http.MethodGet, "/kafka/v3/clusters/lkc-abc123", "GET kafka/v3/clusters"},
	{"uppercase segment ends the path", http.MethodGet, "/kafka/v3/clusters/lkc-abc123/topics/orders/Configs", "GET kafka/v3/clusters/{id}/topics"},
	{"custom method with a digit ends the path", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/topics/orders/configs:alter2", "POST kafka/v3/clusters/{id}/topics"},
	{"nothing after a custom method", http.MethodPost, "/kafka/v3/clusters/lkc-abc123/broker-configs:alter/orders/configs", "POST kafka/v3/clusters/{id}/broker-configs:alter"},
}

// connectRetryEndpointCases are confluent_connector calls.
var connectRetryEndpointCases = []retryEndpointCase{
	{"connectors/create", http.MethodPost, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors", "POST connect/v1/environments/{id}/clusters/{id}/connectors"},
	{"connectors/read", http.MethodGet, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors/orders-sink", "GET connect/v1/environments/{id}/clusters/{id}/connectors"},
	{"connectors/status", http.MethodGet, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors/orders-sink/status", "GET connect/v1/environments/{id}/clusters/{id}/connectors/{id}/status"},
	{"connectors/update config", http.MethodPut, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors/orders-sink/config", "PUT connect/v1/environments/{id}/clusters/{id}/connectors/{id}/config"},
	{"connectors/pause", http.MethodPut, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors/orders-sink/pause", "PUT connect/v1/environments/{id}/clusters/{id}/connectors/{id}/pause"},
	{"connectors/delete", http.MethodDelete, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors/orders-sink", "DELETE connect/v1/environments/{id}/clusters/{id}/connectors"},
	{"connectors/expand query", http.MethodGet, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors?expand=info,status,id", "GET connect/v1/environments/{id}/clusters/{id}/connectors"},
	// An encoded slash in a connector name stays inside the skipped identifier.
	{"connectors/encoded slash in name", http.MethodGet, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors/team%2Forders-sink/status", "GET connect/v1/environments/{id}/clusters/{id}/connectors/{id}/status"},
	{"connectors/encoded slash at the end", http.MethodGet, "/connect/v1/environments/env-xyz789/clusters/lkc-abc123/connectors/team%2Forders-sink", "GET connect/v1/environments/{id}/clusters/{id}/connectors"},
}

// identityPoolRetryEndpointCases are confluent_identity_pool calls.
var identityPoolRetryEndpointCases = []retryEndpointCase{
	{"identity-pools/create", http.MethodPost, "/iam/v2/identity-providers/op-abc123/identity-pools", "POST iam/v2/identity-providers/{id}/identity-pools"},
	{"identity-pools/read", http.MethodGet, "/iam/v2/identity-providers/op-abc123/identity-pools/pool-abc123", "GET iam/v2/identity-providers/{id}/identity-pools"},
	{"identity-pools/update", http.MethodPatch, "/iam/v2/identity-providers/op-abc123/identity-pools/pool-abc123", "PATCH iam/v2/identity-providers/{id}/identity-pools"},
	{"identity-pools/delete", http.MethodDelete, "/iam/v2/identity-providers/op-abc123/identity-pools/pool-abc123", "DELETE iam/v2/identity-providers/{id}/identity-pools"},
	{"identity-providers/read", http.MethodGet, "/iam/v2/identity-providers/op-abc123", "GET iam/v2/identity-providers"},
}

func runRetryEndpointCases(t *testing.T, cases []retryEndpointCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "https://api.confluent.cloud"+tc.path, nil)
			if got := retryEndpoint(req); got != tc.want {
				t.Errorf("retryEndpoint(%s %s)\n got: %q\nwant: %q", tc.method, tc.path, got, tc.want)
			}
		})
	}
}

func TestRetryEndpointKafkaRest(t *testing.T) {
	runRetryEndpointCases(t, kafkaRestRetryEndpointCases)
}

func TestRetryEndpointConnect(t *testing.T) {
	runRetryEndpointCases(t, connectRetryEndpointCases)
}

func TestRetryEndpointIdentityPools(t *testing.T) {
	runRetryEndpointCases(t, identityPoolRetryEndpointCases)
}

// TestRetryEndpointNeverReportsIdentifiers checks every nested case for leaks: the reported endpoint
// holds no identifier, no query string, and only collections, "{id}" and custom methods.
func TestRetryEndpointNeverReportsIdentifiers(t *testing.T) {
	identifiers := []string{
		testClusterID, testTopicName, testLinkName, testEnvironmentID, testConnectorName, testProviderID,
		testPoolID, "sa-abc123", "team", "%2F",
	}
	var cases []retryEndpointCase
	cases = append(cases, kafkaRestRetryEndpointCases...)
	cases = append(cases, connectRetryEndpointCases...)
	cases = append(cases, identityPoolRetryEndpointCases...)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := retryEndpoint(httptest.NewRequest(tc.method, "https://api.confluent.cloud"+tc.path, nil))
			method, endpoint, ok := strings.Cut(got, " ")
			if !ok || method != tc.method {
				t.Fatalf("retryEndpoint(%s %s) = %q, want it to start with %q", tc.method, tc.path, got, tc.method+" ")
			}
			for _, id := range identifiers {
				if strings.Contains(endpoint, id) {
					t.Errorf("retryEndpoint(%s %s) = %q leaks %q", tc.method, tc.path, got, id)
				}
			}
			if strings.ContainsAny(endpoint, "?&=.%") {
				t.Errorf("retryEndpoint(%s %s) = %q holds a query string or an encoded value", tc.method, tc.path, got)
			}
			// After the API group and version, segments alternate collection, "{id}", collection, ...
			segs := strings.Split(endpoint, "/")[2:]
			for i, seg := range segs {
				if i%2 == 1 && seg != "{id}" {
					t.Errorf("retryEndpoint(%s %s) = %q: segment %d is %q, want \"{id}\"", tc.method, tc.path, got, i, seg)
				}
				if i%2 == 0 && !nestedSegment.MatchString(seg) {
					t.Errorf("retryEndpoint(%s %s) = %q: segment %d is %q, want a collection name", tc.method, tc.path, got, i, seg)
				}
			}
		})
	}
}

func TestWrapperReportsRetryTelemetry(t *testing.T) {
	server, _ := retryTestServer(t, 429, 429, 429)
	client := newFastRetryClient(t, 2)

	rec := &recordingReporter{}
	r := newTestResource()
	r.ReadContext = func(ctx context.Context, _ *schema.ResourceData, _ interface{}) diag.Diagnostics {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/connect/v1/environments/env-1/clusters/lkc-1/connectors/c", nil)
		resp, err := client.Do(req)
		if err != nil {
			return diag.FromErr(err)
		}
		resp.Body.Close()
		return nil
	}
	wrapResourcesMapForTelemetry(map[string]*schema.Resource{"confluent_connector": r}, testWrapConfig(rec))

	if diags := r.ReadContext(context.Background(), nil, nil); !diags.HasError() {
		t.Fatal("expected the read to fail once retries ran out")
	}
	if rec.count() != 1 {
		t.Fatalf("expected 1 event, got %d", rec.count())
	}
	u := rec.snapshot()[0]
	if !u.Error || !u.RetriesExhausted || u.RetryCount != 2 || u.RetryStatusCode != 429 || u.RetryEndpoint != "GET connect/v1/environments/{id}/clusters/{id}/connectors" {
		t.Errorf("unexpected retry telemetry on the event: %+v", u)
	}
}
