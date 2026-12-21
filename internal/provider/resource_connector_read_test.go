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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/stretchr/testify/require"

	connectv1 "github.com/confluentinc/ccloud-sdk-go-v2/connect/v1"
)

func TestWithoutUnsetKafkaAuthConfigs(t *testing.T) {
	config := map[string]string{
		"connector.class":                  "DatagenSource",
		"kafka.auth.mode":                  "KAFKA_API_KEY",
		"kafka.api.key":                    "key",
		"kafka.api.secret":                 "secret",
		"kafka.service.account.id":         "sa-123",
		"kafka.service.account.api.key":    "sa-key",
		"kafka.service.account.api.secret": "sa-secret",
		"kafka.topic":                      "topic",
	}

	t.Run("drops every Kafka auth config the user did not set", func(t *testing.T) {
		require.Equal(t, map[string]string{"connector.class": "DatagenSource", "kafka.topic": "topic"},
			withoutUnsetKafkaAuthConfigs(config, map[string]interface{}{"connector.class": "DatagenSource"}))
	})

	t.Run("keeps the Kafka auth configs the user set in config_nonsensitive", func(t *testing.T) {
		filtered := withoutUnsetKafkaAuthConfigs(config, map[string]interface{}{"kafka.auth.mode": "KAFKA_API_KEY", "kafka.service.account.id": "sa-123"})
		require.Equal(t, map[string]string{
			"connector.class":          "DatagenSource",
			"kafka.auth.mode":          "KAFKA_API_KEY",
			"kafka.service.account.id": "sa-123",
			"kafka.topic":              "topic",
		}, filtered)
	})

	t.Run("does not change the input", func(t *testing.T) {
		withoutUnsetKafkaAuthConfigs(config, nil)
		require.Len(t, config, 8)
	})
}

func TestNextConnectorsPageToken(t *testing.T) {
	respWithToken := func(token string) *http.Response {
		resp := &http.Response{Header: http.Header{}}
		if token != "" {
			resp.Header.Set(listConnectorsNextPageTokenHeader, token)
		}
		return resp
	}

	seen := map[string]bool{}
	token, err := nextConnectorsPageToken(respWithToken("page-2"), seen)
	require.NoError(t, err)
	require.Equal(t, "page-2", token)

	token, err = nextConnectorsPageToken(respWithToken("page-3"), seen)
	require.NoError(t, err)
	require.Equal(t, "page-3", token)

	// The header is the only end-of-list signal, so its absence ends the loop.
	token, err = nextConnectorsPageToken(respWithToken(""), seen)
	require.NoError(t, err)
	require.Empty(t, token)

	// A server that cycles through tokens, whether it repeats the last one or an earlier one, would loop forever.
	_, err = nextConnectorsPageToken(respWithToken("page-3"), seen)
	require.Error(t, err)
	_, err = nextConnectorsPageToken(respWithToken("page-2"), seen)
	require.Error(t, err)
}

// connectorsFake serves the Connect v1 routes the connector resource uses. Its connector list has the target connector on the last page.
type connectorsFake struct {
	listCalls   atomic.Int64
	getCalls    atomic.Int64
	statusCalls atomic.Int64
	mu          sync.Mutex // guards pageSizes and config, which the handlers and the test touch from different goroutines
	pageSizes   []string
	created     atomic.Bool
	config      map[string]string
	server      *httptest.Server
}

const (
	fakeEnvironmentId = "env-fake1"
	fakeClusterId     = "lkc-fake1"
	fakeConnectorId   = "lcc-fake1"
	fakeConnectorName = "page_two_connector"
)

func newConnectorsFake(t *testing.T) *connectorsFake {
	f := &connectorsFake{}
	base := fmt.Sprintf("/connect/v1/environments/%s/clusters/%s", fakeEnvironmentId, fakeClusterId)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+base+"/connector-plugins/{class}/config/validate", func(w http.ResponseWriter, r *http.Request) {
		writeFakeJSON(w, http.StatusOK, map[string]any{"name": r.PathValue("class"), "error_count": 0, "groups": []string{}, "configs": []any{}})
	})
	mux.HandleFunc("POST "+base+"/connectors", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Config map[string]string `json:"config"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.config = req.Config
		f.mu.Unlock()
		f.created.Store(true)
		writeFakeJSON(w, http.StatusCreated, map[string]any{"name": fakeConnectorName, "type": "source", "config": req.Config})
	})
	mux.HandleFunc("GET "+base+"/connectors", func(w http.ResponseWriter, r *http.Request) {
		f.listCalls.Add(1)
		f.mu.Lock()
		f.pageSizes = append(f.pageSizes, r.URL.Query().Get("page_size"))
		f.mu.Unlock()
		if r.URL.Query().Get("page_token") == "" {
			w.Header().Set(listConnectorsNextPageTokenHeader, "page-2")
			writeFakeJSON(w, http.StatusOK, map[string]any{"decoy": f.expansion("decoy", "lcc-decoy")})
			return
		}
		writeFakeJSON(w, http.StatusOK, map[string]any{fakeConnectorName: f.expansion(fakeConnectorName, fakeConnectorId)})
	})
	mux.HandleFunc("GET "+base+"/connectors/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.getCalls.Add(1)
		if !f.created.Load() || r.PathValue("name") != fakeConnectorName {
			writeFakeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
			return
		}
		// The single-connector GET returns the Kafka auth configs unmasked, unlike the list.
		f.mu.Lock()
		config := map[string]string{}
		for k, v := range f.config {
			config[k] = v
		}
		f.mu.Unlock()
		config["kafka.auth.mode"] = "KAFKA_API_KEY"
		config["kafka.api.key"] = "unmasked-key"
		config["kafka.api.secret"] = "unmasked-secret"
		writeFakeJSON(w, http.StatusOK, map[string]any{
			"name": fakeConnectorName, "type": "source", "config": config, "id": fakeConnectorId,
			"status": map[string]any{"name": fakeConnectorName, "type": "source", "connector": map[string]string{"state": "RUNNING"}},
		})
	})
	mux.HandleFunc("GET "+base+"/connectors/{name}/status", func(w http.ResponseWriter, r *http.Request) {
		f.statusCalls.Add(1)
		writeFakeJSON(w, http.StatusOK, map[string]any{"name": fakeConnectorName, "type": "source", "connector": map[string]string{"state": "RUNNING"}})
	})
	mux.HandleFunc("DELETE "+base+"/connectors/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.created.Store(false)
		w.WriteHeader(http.StatusNoContent)
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

// expansion returns a list entry with the Kafka auth configs masked.
func (f *connectorsFake) expansion(name, id string) map[string]any {
	f.mu.Lock()
	config := map[string]string{}
	for k, v := range f.config {
		config[k] = v
	}
	f.mu.Unlock()
	config["kafka.api.key"] = "****************"
	config["kafka.api.secret"] = "****************"
	return map[string]any{
		"id":     map[string]string{"id": id, "id_type": "ID"},
		"info":   map[string]any{"name": name, "type": "source", "config": config},
		"status": map[string]any{"name": name, "connector": map[string]string{"state": "RUNNING"}},
	}
}

func writeFakeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func newFakeConnectClient(f *connectorsFake) *Client {
	cfg := connectv1.NewConfiguration()
	cfg.Servers = connectv1.ServerConfigurations{{URL: f.server.URL}}
	return &Client{connectV1Client: connectv1.NewAPIClient(cfg)}
}

func TestExecuteConnectorReadFollowsNextPageToken(t *testing.T) {
	f := newConnectorsFake(t)

	connector, _, err := executeConnectorRead(context.Background(), newFakeConnectClient(f), fakeConnectorName, fakeEnvironmentId, fakeClusterId)

	require.NoError(t, err)
	require.Equal(t, fakeConnectorId, connector.Id.GetId())
	require.Equal(t, int64(2), f.listCalls.Load())
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Equal(t, []string{"100", "100"}, f.pageSizes)
}

func TestExecuteConnectorReadNotFoundAfterLastPage(t *testing.T) {
	f := newConnectorsFake(t)

	_, resp, err := executeConnectorRead(context.Background(), newFakeConnectClient(f), "missing", fakeEnvironmentId, fakeClusterId)

	require.Error(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, int64(2), f.listCalls.Load())
}

// Create, refresh and import read the connector by name and do not list the cluster.
func TestAccConnectorRefreshReadsSingleConnector(t *testing.T) {
	f := newConnectorsFake(t)
	resourceLabel := "confluent_connector.test"
	var listCallsAfterCreate, getCallsAfterCreate, statusCallsAfterCreate int64

	resource.Test(t, resource.TestCase{
		PreCheck:          func() { testAccPreCheck(t) },
		ProviderFactories: testAccProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fakeConnectorConfig(f.server.URL),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(resourceLabel, paramId, fakeConnectorId),
					resource.TestCheckResourceAttr(resourceLabel, paramStatus, "RUNNING"),
					resource.TestCheckResourceAttr(resourceLabel, fmt.Sprintf("%s.%%", paramNonSensitiveConfig), "3"),
					resource.TestCheckNoResourceAttr(resourceLabel, fmt.Sprintf("%s.kafka.api.key", paramNonSensitiveConfig)),
					resource.TestCheckNoResourceAttr(resourceLabel, fmt.Sprintf("%s.kafka.auth.mode", paramNonSensitiveConfig)),
					func(*terraform.State) error {
						listCallsAfterCreate, getCallsAfterCreate, statusCallsAfterCreate = f.listCalls.Load(), f.getCalls.Load(), f.statusCalls.Load()
						require.Zero(t, listCallsAfterCreate, "create takes the ID from the GET, not from the list")
						return nil
					},
				),
			},
			{
				Config: fakeConnectorConfig(f.server.URL),
				Check: func(*terraform.State) error {
					require.Equal(t, listCallsAfterCreate, f.listCalls.Load(), "refresh must not list the connectors")
					require.Greater(t, f.getCalls.Load(), getCallsAfterCreate, "refresh must read the connector by name")
					require.Equal(t, statusCallsAfterCreate, f.statusCalls.Load(), "refresh takes the status from the GET, not from /status")
					return nil
				},
			},
			{
				ResourceName:            resourceLabel,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{paramSensitiveConfig, paramOffsetsConfig},
				ImportStateId:           fmt.Sprintf("%s/%s/%s", fakeEnvironmentId, fakeClusterId, fakeConnectorName),
				ImportStateCheck: func([]*terraform.InstanceState) error {
					require.Equal(t, listCallsAfterCreate, f.listCalls.Load(), "import takes the ID from the GET, not from the list")
					return nil
				},
			},
		},
	})
}

func fakeConnectorConfig(serverUrl string) string {
	return fmt.Sprintf(`
	provider "confluent" {
	  endpoint = "%s"
	}
	resource "confluent_connector" "test" {
	  environment {
	    id = "%s"
	  }
	  kafka_cluster {
	    id = "%s"
	  }
	  config_sensitive = {
	    "kafka.api.secret" = "secret"
	  }
	  config_nonsensitive = {
	    "name"            = "%s"
	    "connector.class" = "DatagenSource"
	    "kafka.topic"     = "test_topic"
	  }
	}
	`, serverUrl, fakeEnvironmentId, fakeClusterId, fakeConnectorName)
}

// pagedNamesServer serves the plain list of connector names used by bulk import. tokens maps a request's
// page_token to the next token to return and the names on that page.
func pagedNamesServer(t *testing.T, pages map[string]struct {
	next  string
	names []string
}) *Client {
	t.Helper()
	path := fmt.Sprintf("/connect/v1/environments/%s/clusters/%s/connectors", fakeEnvironmentId, fakeClusterId)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		page, ok := pages[r.URL.Query().Get("page_token")]
		if !ok {
			writeFakeJSON(w, http.StatusBadRequest, map[string]string{"message": "unknown page token"})
			return
		}
		if page.next != "" {
			w.Header().Set(listConnectorsNextPageTokenHeader, page.next)
		}
		writeFakeJSON(w, http.StatusOK, page.names)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := connectv1.NewConfiguration()
	cfg.Servers = connectv1.ServerConfigurations{{URL: server.URL}}
	return &Client{connectV1Client: connectv1.NewAPIClient(cfg)}
}

func TestLoadConnectorsFollowsNextPageToken(t *testing.T) {
	// The first page is empty and still carries a token.
	client := pagedNamesServer(t, map[string]struct {
		next  string
		names []string
	}{
		"":       {next: "page-2", names: []string{}},
		"page-2": {next: "page-3", names: []string{"a", "b"}},
		"page-3": {names: []string{"c"}},
	})

	names, err := loadConnectorsByEnvironmentIdAndKafkaClusterId(context.Background(), client, fakeEnvironmentId, fakeClusterId)

	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, names)
}

func TestLoadConnectorsRejectsCyclingPageTokens(t *testing.T) {
	client := pagedNamesServer(t, map[string]struct {
		next  string
		names []string
	}{
		"":  {next: "A", names: []string{"x"}},
		"A": {next: "B", names: []string{"y"}},
		"B": {next: "A", names: []string{"z"}},
	})

	_, err := loadConnectorsByEnvironmentIdAndKafkaClusterId(context.Background(), client, fakeEnvironmentId, fakeClusterId)

	require.Error(t, err)
}

func TestLoadConnectorsReturnsErrorOnForbidden(t *testing.T) {
	path := fmt.Sprintf("/connect/v1/environments/%s/clusters/%s/connectors", fakeEnvironmentId, fakeClusterId)
	mux := http.NewServeMux()
	calls := 0
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set(listConnectorsNextPageTokenHeader, "page-2")
			writeFakeJSON(w, http.StatusOK, []string{"a"})
			return
		}
		writeFakeJSON(w, http.StatusForbidden, map[string]string{"message": "forbidden"})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := connectv1.NewConfiguration()
	cfg.Servers = connectv1.ServerConfigurations{{URL: server.URL}}

	names, err := loadConnectorsByEnvironmentIdAndKafkaClusterId(context.Background(), &Client{connectV1Client: connectv1.NewAPIClient(cfg)}, fakeEnvironmentId, fakeClusterId)

	require.Error(t, err)
	require.Nil(t, names)
}

// connectorsListServer serves the GET and status the test gives it, plus a connector list, and counts the list calls.
func connectorsListServer(t *testing.T, get, status http.HandlerFunc, listCalls *atomic.Int64) *Client {
	t.Helper()
	base := fmt.Sprintf("/connect/v1/environments/%s/clusters/%s/connectors", fakeEnvironmentId, fakeClusterId)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		listCalls.Add(1)
		writeFakeJSON(w, http.StatusOK, map[string]any{fakeConnectorName: map[string]any{
			"id":   map[string]string{"id": "lcc-listed", "id_type": "ID"},
			"info": map[string]any{"name": fakeConnectorName, "type": "source", "config": map[string]string{"name": fakeConnectorName}},
		}})
	})
	mux.HandleFunc("GET "+base+"/{name}", get)
	mux.HandleFunc("GET "+base+"/{name}/status", status)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := connectv1.NewConfiguration()
	cfg.Servers = connectv1.ServerConfigurations{{URL: server.URL}}
	return &Client{connectV1Client: connectv1.NewAPIClient(cfg)}
}

func TestFetchConnectorListsOnlyWhenGetHasNoId(t *testing.T) {
	config := map[string]string{"name": fakeConnectorName}
	for name, c := range map[string]struct {
		getId         string
		stateId       string
		wantId        string
		wantListCalls int64
	}{
		"import, id in the GET":                    {fakeConnectorId, "", fakeConnectorId, 0},
		"import, no id in the GET":                 {"", "", "lcc-listed", 1},
		"import by path, no id in the GET":         {"", fmt.Sprintf("%s/%s/%s", fakeEnvironmentId, fakeClusterId, fakeConnectorName), "lcc-listed", 1},
		"refresh, no id in the GET keeps state id": {"", fakeConnectorId, fakeConnectorId, 0},
	} {
		t.Run(name, func(t *testing.T) {
			listCalls := atomic.Int64{}
			client := connectorsListServer(t, connectorGetWithIdAndStatus(c.getId, "RUNNING", config), runningStatus, &listCalls)
			d := schema.TestResourceDataRaw(t, connectorResource().Schema, map[string]any{})
			d.SetId(c.stateId)

			id, _, state, _, err := fetchConnector(context.Background(), client, d, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

			require.NoError(t, err)
			require.Equal(t, c.wantId, id)
			require.Equal(t, "RUNNING", state)
			require.Equal(t, c.wantListCalls, listCalls.Load())
		})
	}
}

func TestReadConnectorIdOnCreate(t *testing.T) {
	config := map[string]string{"name": fakeConnectorName}
	for name, c := range map[string]struct {
		getId         string
		wantId        string
		wantListCalls int64
	}{
		"id in the GET":    {fakeConnectorId, fakeConnectorId, 0},
		"no id in the GET": {"", "lcc-listed", 1},
	} {
		t.Run(name, func(t *testing.T) {
			listCalls := atomic.Int64{}
			client := connectorsListServer(t, connectorGetWithIdAndStatus(c.getId, "", config), runningStatus, &listCalls)

			id, _, err := readConnectorId(context.Background(), client, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

			require.NoError(t, err)
			require.Equal(t, c.wantId, id)
			require.Equal(t, c.wantListCalls, listCalls.Load())
		})
	}
}

func TestReadConnectorIdReturnsErrorWhenNoIdAnywhere(t *testing.T) {
	base := fmt.Sprintf("/connect/v1/environments/%s/clusters/%s/connectors", fakeEnvironmentId, fakeClusterId)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		writeFakeJSON(w, http.StatusOK, map[string]any{fakeConnectorName: map[string]any{
			"info": map[string]any{"name": fakeConnectorName, "type": "source", "config": map[string]string{"name": fakeConnectorName}},
		}})
	})
	mux.HandleFunc("GET "+base+"/{name}", connectorGetWithIdAndStatus("", "", map[string]string{"name": fakeConnectorName}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := connectv1.NewConfiguration()
	cfg.Servers = connectv1.ServerConfigurations{{URL: server.URL}}
	client := &Client{connectV1Client: connectv1.NewAPIClient(cfg)}

	id, _, err := readConnectorId(context.Background(), client, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

	require.Error(t, err)
	require.Empty(t, id)
}

func TestReadConnectorIdOnCreateReturnsErrorWhenGetFails(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			listCalls := atomic.Int64{}
			client := connectorsListServer(t, statusReturning(code), runningStatus, &listCalls)

			id, resp, err := readConnectorId(context.Background(), client, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

			require.Error(t, err)
			require.Empty(t, id)
			require.Equal(t, code, resp.StatusCode)
			require.Zero(t, listCalls.Load(), "a failed GET must not fall back to the list")
		})
	}
}

func TestExecuteConnectorReadReturnsErrorOnForbidden(t *testing.T) {
	path := fmt.Sprintf("/connect/v1/environments/%s/clusters/%s/connectors", fakeEnvironmentId, fakeClusterId)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		writeFakeJSON(w, http.StatusForbidden, map[string]string{"message": "forbidden"})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := connectv1.NewConfiguration()
	cfg.Servers = connectv1.ServerConfigurations{{URL: server.URL}}

	_, resp, err := executeConnectorRead(context.Background(), &Client{connectV1Client: connectv1.NewAPIClient(cfg)}, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

// singleConnectorServer serves only the single-connector GET and its status, with the handlers the test gives it.
func singleConnectorServer(t *testing.T, get, status http.HandlerFunc) *Client {
	t.Helper()
	base := fmt.Sprintf("/connect/v1/environments/%s/clusters/%s/connectors", fakeEnvironmentId, fakeClusterId)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+base+"/{name}", get)
	mux.HandleFunc("GET "+base+"/{name}/status", status)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := connectv1.NewConfiguration()
	cfg.Servers = connectv1.ServerConfigurations{{URL: server.URL}}
	return &Client{connectV1Client: connectv1.NewAPIClient(cfg)}
}

func connectorGetReturning(config map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeFakeJSON(w, http.StatusOK, map[string]any{"name": fakeConnectorName, "type": "source", "config": config})
	}
}

func runningStatus(w http.ResponseWriter, r *http.Request) {
	writeFakeJSON(w, http.StatusOK, map[string]any{"name": fakeConnectorName, "type": "source", "connector": map[string]string{"state": "RUNNING"}})
}

func statusReturning(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeFakeJSON(w, code, map[string]string{"message": http.StatusText(code)})
	}
}

// connectorInState is a connector that already exists in Terraform state, as on a refresh.
func connectorInState(t *testing.T, userNonsensitive map[string]any) *schema.ResourceData {
	t.Helper()
	d := schema.TestResourceDataRaw(t, connectorResource().Schema, map[string]any{paramNonSensitiveConfig: userNonsensitive})
	d.SetId(fakeConnectorId)
	return d
}

func TestRefreshRemovesConnectorDeletedOutsideTerraform(t *testing.T) {
	statusCalls := atomic.Int64{}
	client := singleConnectorServer(t, statusReturning(http.StatusNotFound), func(w http.ResponseWriter, r *http.Request) {
		statusCalls.Add(1)
		runningStatus(w, r)
	})
	d := connectorInState(t, map[string]any{"name": fakeConnectorName})

	got, err := readConnectorAndSetAttributes(context.Background(), d, client, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

	require.NoError(t, err)
	require.Nil(t, got)
	require.Empty(t, d.Id(), "a connector that is gone on the server must be dropped from state")
	require.Zero(t, statusCalls.Load(), "the status is not read once the connector is missing")
}

// A GET without status makes refresh read /status; a 404 or 403 there drops the connector from state.
func TestRefreshRemovesConnectorWhenStatusFallbackIsNotFoundOrForbidden(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusForbidden} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			client := singleConnectorServer(t, connectorGetWithIdAndStatus(fakeConnectorId, "", map[string]string{"name": fakeConnectorName}), statusReturning(code))
			d := connectorInState(t, map[string]any{"name": fakeConnectorName})

			got, err := readConnectorAndSetAttributes(context.Background(), d, client, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

			require.NoError(t, err)
			require.Nil(t, got)
			require.Empty(t, d.Id(), "a connector whose /status is not found must be dropped from state")
		})
	}
}

func TestRefreshKeepsConnectorWhenStatusReadFails(t *testing.T) {
	client := singleConnectorServer(t, connectorGetReturning(map[string]string{"name": fakeConnectorName}), statusReturning(http.StatusInternalServerError))
	d := connectorInState(t, map[string]any{"name": fakeConnectorName})

	got, err := readConnectorAndSetAttributes(context.Background(), d, client, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

	require.Error(t, err)
	require.Nil(t, got)
	require.Equal(t, fakeConnectorId, d.Id(), "a server error must not drop the connector from state")
}

func TestExecuteConnectorGetReportsForbidden(t *testing.T) {
	client := singleConnectorServer(t, statusReturning(http.StatusForbidden), runningStatus)

	_, _, resp, err := executeConnectorGet(context.Background(), client, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

	require.Error(t, err, "a 403 must surface as an error, not as an empty connector")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestFetchConnectorKafkaAuthConfigsOnRefresh(t *testing.T) {
	unmasked := map[string]string{
		"name":                             fakeConnectorName,
		"kafka.auth.mode":                  "KAFKA_API_KEY",
		"kafka.api.key":                    "unmasked-key",
		"kafka.api.secret":                 "unmasked-secret",
		"kafka.service.account.id":         "sa-1",
		"kafka.service.account.api.key":    "sa-key",
		"kafka.service.account.api.secret": "sa-secret",
	}
	for name, c := range map[string]struct {
		userSet map[string]any
		want    []string
	}{
		"none set by the user":           {map[string]any{"name": fakeConnectorName}, []string{"name"}},
		"user set the API key":           {map[string]any{"name": fakeConnectorName, "kafka.api.key": "unmasked-key"}, []string{"name", "kafka.api.key"}},
		"user set auth mode and account": {map[string]any{"name": fakeConnectorName, "kafka.auth.mode": "SERVICE_ACCOUNT", "kafka.service.account.id": "sa-1"}, []string{"name", "kafka.auth.mode", "kafka.service.account.id"}},
	} {
		t.Run(name, func(t *testing.T) {
			client := singleConnectorServer(t, connectorGetReturning(unmasked), runningStatus)
			d := connectorInState(t, c.userSet)

			id, config, state, _, err := fetchConnector(context.Background(), client, d, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

			require.NoError(t, err)
			require.Equal(t, fakeConnectorId, id)
			require.Equal(t, "RUNNING", state)
			got := make([]string, 0, len(config))
			for k := range config {
				got = append(got, k)
			}
			require.ElementsMatch(t, c.want, got)
		})
	}
}

func connectorGetWithIdAndStatus(id, state string, config map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"name": fakeConnectorName, "type": "source", "config": config}
		if id != "" {
			body["id"] = id
		}
		if state != "" {
			body["status"] = map[string]any{"name": fakeConnectorName, "type": "source", "connector": map[string]string{"state": state}}
		}
		writeFakeJSON(w, http.StatusOK, body)
	}
}

func TestFetchConnectorUsesIdAndStatusFromGet(t *testing.T) {
	for name, c := range map[string]struct {
		getId, getState   string
		wantId, wantState string
		wantStatusCalls   int64
	}{
		"id and status in the GET":  {fakeConnectorId, "PAUSED", fakeConnectorId, "PAUSED", 0},
		"GET id differs from state": {"lcc-recreated", "RUNNING", "lcc-recreated", "RUNNING", 0},
		"no id in the GET":          {"", "PAUSED", fakeConnectorId, "PAUSED", 0},
		"no status in the GET":      {fakeConnectorId, "", fakeConnectorId, "RUNNING", 1},
		"neither id nor status":     {"", "", fakeConnectorId, "RUNNING", 1},
	} {
		t.Run(name, func(t *testing.T) {
			statusCalls := atomic.Int64{}
			client := singleConnectorServer(t, connectorGetWithIdAndStatus(c.getId, c.getState, map[string]string{"name": fakeConnectorName}), func(w http.ResponseWriter, r *http.Request) {
				statusCalls.Add(1)
				runningStatus(w, r)
			})
			d := connectorInState(t, map[string]any{"name": fakeConnectorName})

			id, _, state, _, err := fetchConnector(context.Background(), client, d, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

			require.NoError(t, err)
			require.Equal(t, c.wantId, id)
			require.Equal(t, c.wantState, state)
			require.Equal(t, c.wantStatusCalls, statusCalls.Load())
		})
	}
}

func TestFetchConnectorReadsStatusWhenGetStatusHasNoState(t *testing.T) {
	statusCalls := atomic.Int64{}
	get := func(w http.ResponseWriter, r *http.Request) {
		writeFakeJSON(w, http.StatusOK, map[string]any{"id": fakeConnectorId, "name": fakeConnectorName, "type": "source", "config": map[string]string{"name": fakeConnectorName}, "status": map[string]any{"name": fakeConnectorName, "type": "source"}})
	}
	client := singleConnectorServer(t, get, func(w http.ResponseWriter, r *http.Request) {
		statusCalls.Add(1)
		runningStatus(w, r)
	})
	d := connectorInState(t, map[string]any{"name": fakeConnectorName})

	_, _, state, _, err := fetchConnector(context.Background(), client, d, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

	require.NoError(t, err)
	require.Equal(t, "RUNNING", state)
	require.Equal(t, int64(1), statusCalls.Load())
}

func TestRefreshAdoptsIdOfConnectorRecreatedOutsideTerraform(t *testing.T) {
	client := singleConnectorServer(t, connectorGetWithIdAndStatus("lcc-recreated", "RUNNING", map[string]string{"name": fakeConnectorName}), statusReturning(http.StatusInternalServerError))
	d := connectorInState(t, map[string]any{"name": fakeConnectorName})

	_, err := readConnectorAndSetAttributes(context.Background(), d, client, fakeConnectorName, fakeEnvironmentId, fakeClusterId)

	require.NoError(t, err)
	require.Equal(t, "lcc-recreated", d.Id())
	require.Equal(t, "RUNNING", d.Get(paramStatus))
}
