// Copyright 2022 Confluent Inc. All Rights Reserved.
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
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/samber/lo"

	connectv1 "github.com/confluentinc/ccloud-sdk-go-v2/connect/v1"
)

var connectorConfigFullAttributeName = fmt.Sprintf("%s.name", paramNonSensitiveConfig)
var ignoredConnectorConfigs = []string{
	"cloud.environment",
	"cloud.provider",
	"connector.crn",
	"kafka.endpoint",
	"kafka.max.partition.validation.disable",
	"kafka.region",
	"kafka.dedicated",
	"schema.registry.url",
	"valid.kafka.api.key",
	"confluent.custom.plugin.type",
	"confluent.resource.connector.tier",
}
var kafkaAuthConnectorConfigs = []string{
	"kafka.auth.mode",
	"kafka.api.key",
	"kafka.api.secret",
	"kafka.service.account.id",
	"kafka.service.account.api.key",
	"kafka.service.account.api.secret",
}

var twoStarsOrMoreRegExp = regexp.MustCompile(twoStarsOrMorePattern)

func connectorResource() *schema.Resource {
	return &schema.Resource{
		CreateContext: connectorCreate,
		ReadContext:   connectorRead,
		UpdateContext: connectorUpdate,
		DeleteContext: connectorDelete,
		Importer: &schema.ResourceImporter{
			StateContext: connectorImport,
		},
		Schema: map[string]*schema.Schema{
			paramEnvironment:  environmentSchema(),
			paramKafkaCluster: requiredKafkaClusterBlockSchema(),
			paramStatus: {
				Type:     schema.TypeString,
				Optional: true,
				Computed: true,
			},
			paramNonSensitiveConfig: {
				Type: schema.TypeMap,
				Elem: &schema.Schema{
					Type: schema.TypeString,
				},
				Required:    true,
				Description: "The nonsensitive configuration settings to set (e.g., `\"time.interval\" = \"DAILY\"`).",
			},
			paramSensitiveConfig: {
				Type: schema.TypeMap,
				Elem: &schema.Schema{
					Type: schema.TypeString,
				},
				Sensitive:   true,
				Optional:    true,
				Computed:    true,
				ForceNew:    false,
				Description: "The sensitive configuration settings to set (e.g., `\"gcs.credentials.config\" = \"**REDACTED***\"`). Should not be set for an import operation.",
			},
			paramOffsetsConfig: offsetsSchema(),
		},
		Timeouts: &schema.ResourceTimeout{
			Create: schema.DefaultTimeout(connectAPICreateTimeout),
			Update: schema.DefaultTimeout(connectAPIUpdateTimeout),
		},
	}
}

func offsetsSchema() *schema.Schema {
	return &schema.Schema{
		Type: schema.TypeSet,
		Elem: &schema.Resource{
			Schema: map[string]*schema.Schema{
				paramPartition: {
					Type: schema.TypeMap,
					Elem: &schema.Schema{
						Type: schema.TypeString,
					},
					Required:    true,
					Description: "Connector partitions information.",
				},
				paramOffset: {
					Type: schema.TypeMap,
					Elem: &schema.Schema{
						Type: schema.TypeString,
					},
					Required:    true,
					Description: "Connector offsets information for the partition.",
				},
			},
		},
		Optional:    true,
		Computed:    false,
		ForceNew:    false,
		Description: "Connector partitions with offsets",
	}
}

func connectorCreate(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	c := meta.(*Client)

	environmentId := extractStringValueFromBlock(d, paramEnvironment, paramId)
	clusterId := extractStringValueFromBlock(d, paramKafkaCluster, paramId)

	mergedConfig, sensitiveConfig, nonsensitiveConfig := extractConnectorConfigs(d)
	offsets := extractConnectorOffsets(d)
	displayName := d.Get(connectorConfigFullAttributeName).(string)
	if displayName == "" {
		return diag.Errorf("error creating Connector: %q attribute is missing in %q block", connectorConfigAttributeName, paramNonSensitiveConfig)
	}
	createConnectorRequest := connectv1.NewInlineObject()
	createConnectorRequest.SetName(displayName)
	createConnectorRequest.SetConfig(mergedConfig)
	if len(offsets) > 0 {
		createConnectorRequest.SetOffsets(offsets)
		offsetsJson, err := json.Marshal(offsets)
		if err != nil {
			return diag.Errorf("error creating Connector: error marshaling offset %#v to json: %s", offsets, createDescriptiveError(err))
		}
		tflog.Debug(ctx, fmt.Sprintf("Creating new Connector with custom offsets: %s", offsetsJson))
	}

	nonsensitiveConfigJson, err := json.Marshal(nonsensitiveConfig)
	if err != nil {
		return diag.Errorf("error creating Connector: error marshaling config %#v to json: %s", nonsensitiveConfig, createDescriptiveError(err))
	}
	tflog.Debug(ctx, fmt.Sprintf("Creating new Connector: %s", nonsensitiveConfigJson))
	err = validateConnectorConfig(c.connectV1ApiContext(ctx), c, mergedConfig, environmentId, clusterId)
	if err != nil {
		return diag.Errorf("error creating Connector: %s", createDescriptiveError(err))
	}

	createdConnector, resp, err := executeConnectorCreate(c.connectV1ApiContext(ctx), c, environmentId, clusterId, createConnectorRequest)
	if err != nil {
		return diag.Errorf("error creating Connector %q: %s", displayName, createDescriptiveError(err, resp))
	}
	SleepIfNotTestMode(connectAPIWaitAfterCreate, meta.(*Client).isAcceptanceTestMode, meta.(*Client).isLiveProductionTestMode)
	createdConnectorId, resp, err := readConnectorId(c.connectV1ApiContext(ctx), c, displayName, environmentId, clusterId)
	if err != nil {
		return diag.Errorf("error creating Connector %q: error reading created Connector: %s", displayName, createDescriptiveError(err, resp))
	}
	d.SetId(createdConnectorId)

	if err := waitForConnectorToProvision(c.connectV1ApiContext(ctx), c, displayName, environmentId, clusterId, d.Timeout(schema.TimeoutCreate)); err != nil {
		return diag.Errorf("error waiting for Connector %q to provision: %s", displayName, createDescriptiveError(err, resp))
	}

	_, err = json.Marshal(createdConnector)
	if err != nil {
		return diag.Errorf("error creating Connector %q: error marshaling %#v to json: %s", d.Id(), createdConnector, createDescriptiveError(err))
	}

	// Save sensitive configs
	if err := d.Set(paramSensitiveConfig, sensitiveConfig); err != nil {
		return diag.FromErr(createDescriptiveError(err))
	}

	tflog.Debug(ctx, fmt.Sprintf("Finished creating Connector %q", displayName))

	// We don't save offsets in connectorRead because the backend can arbitrarily change them.
	// You can create a connector without offsets—initially, initially the backend returns "offsets": [],
	// but after some time, it may return a non-empty list of offsets.
	return connectorRead(ctx, d, meta)
}

func validateConnectorConfig(ctx context.Context, c *Client, config map[string]string, environmentId, clusterId string) error {
	// defaults to MANAGED
	connectorType := config[connectorConfigAttributeType]

	if connectorType == "" || connectorType == connectorTypeManaged {
		// connectorConfigAttributeClass is required for managed connectors
		connectorClass := config[connectorConfigAttributeClass]
		if connectorClass == "" {
			return fmt.Errorf("error validating Connector config: %q attribute is missing in %q block", connectorConfigAttributeClass, paramNonSensitiveConfig)
		}
		tflog.Debug(ctx, "Validating new Connector's config")
		validationResponse, resp, err := c.connectV1Client.ManagedConnectorPluginsConnectV1Api.ValidateConnectv1ConnectorPlugin(c.connectV1ApiContext(ctx), connectorClass, environmentId, clusterId).RequestBody(config).Execute()
		if err != nil {
			return fmt.Errorf("error creating Connector: error sending validation request: %s", createDescriptiveError(err, resp))
		}
		if validationResponse.GetErrorCount() > 0 {
			return fmt.Errorf("error creating Connector %q: error validating config: %s", connectorClass, createDescriptiveError(createConfigValidationError(validationResponse)))
		}
	} else if connectorType == connectorTypeCustom {
		// connectorConfigAttributePlugin is required for custom connectors
		if _, ok := config[connectorConfigAttributePlugin]; !ok {
			return fmt.Errorf("error validating Connector config: %q attribute is missing in %q block", connectorConfigAttributePlugin, paramNonSensitiveConfig)
		}
	} else {
		return fmt.Errorf("error validating Connector config: unexpected value for %s: %s", connectorConfigAttributeType, connectorType)
	}
	return nil
}

func executeConnectorCreate(ctx context.Context, c *Client, environmentId, clusterId string, spec *connectv1.InlineObject) (connectv1.ConnectV1ConnectorWithOffsets, *http.Response, error) {
	req := c.connectV1Client.ConnectorsConnectV1Api.CreateConnectv1Connector(c.connectV1ApiContext(ctx), environmentId, clusterId).InlineObject(*spec)
	return req.Execute()
}

func executeConnectorStatusCreate(ctx context.Context, c *Client, displayName, environmentId, clusterId string) (connectv1.InlineResponse2001, *http.Response, error) {
	req := c.connectV1Client.StatusConnectV1Api.ReadConnectv1ConnectorStatus(c.connectV1ApiContext(ctx), displayName, environmentId, clusterId)
	return req.Execute()
}

// executeConnectorRead finds a connector, together with its ID, by paging through the connector list.
func executeConnectorRead(ctx context.Context, c *Client, displayName, environmentId, clusterId string) (connectv1.ConnectV1ConnectorExpansion, *http.Response, error) {
	pageToken := ""
	seenTokens := map[string]bool{}
	for {
		req := c.connectV1Client.ConnectorsConnectV1Api.ListConnectv1ConnectorsWithExpansions(c.connectV1ApiContext(ctx), environmentId, clusterId).PageSize(listConnectorsPageSize)
		if pageToken != "" {
			req = req.PageToken(pageToken)
		}
		connectors, resp, err := req.Execute()
		if err == nil && ResponseHasExpectedStatusCode(resp, http.StatusForbidden) {
			err = fmt.Errorf("listing connectors: %s", resp.Status)
		}
		if err != nil {
			return *connectv1.NewConnectV1ConnectorExpansionWithDefaults(), resp, createDescriptiveError(err, resp)
		}
		// Find the target connector in a page of connectors by its name
		if connector, ok := connectors[displayName]; ok {
			return connector, resp, nil
		}
		if pageToken, err = nextConnectorsPageToken(resp, seenTokens); err != nil {
			return *connectv1.NewConnectV1ConnectorExpansionWithDefaults(), resp, err
		}
		if pageToken == "" {
			break
		}
	}

	return *connectv1.NewConnectV1ConnectorExpansionWithDefaults(), &http.Response{StatusCode: http.StatusNotFound}, fmt.Errorf("connector %q was not found", displayName)
}

// nextConnectorsPageToken returns the token for the next page of a connector list, or "" after the last page.
// A repeated token is an error.
func nextConnectorsPageToken(resp *http.Response, seenTokens map[string]bool) (string, error) {
	nextToken := resp.Header.Get(listConnectorsNextPageTokenHeader)
	if nextToken == "" {
		return "", nil
	}
	if seenTokens[nextToken] {
		return "", fmt.Errorf("connector list returned the page token %q twice", nextToken)
	}
	seenTokens[nextToken] = true
	return nextToken, nil
}

func getConnector(ctx context.Context, c *Client, displayName, environmentId, clusterId string) (connectv1.ConnectV1Connector, *http.Response, error) {
	connector, resp, err := c.connectV1Client.ConnectorsConnectV1Api.ReadConnectv1Connector(c.connectV1ApiContext(ctx), displayName, environmentId, clusterId).Execute()
	if err == nil && ResponseHasExpectedStatusCode(resp, http.StatusForbidden) {
		err = fmt.Errorf("connector %q: %s", displayName, resp.Status)
	}
	if err != nil {
		return connectv1.ConnectV1Connector{}, resp, createDescriptiveError(err, resp)
	}
	return connector, resp, nil
}

// readConnectorId returns a connector's ID from the single-connector GET or, if it has none, from the connector list.
func readConnectorId(ctx context.Context, c *Client, displayName, environmentId, clusterId string) (string, *http.Response, error) {
	connector, resp, err := getConnector(ctx, c, displayName, environmentId, clusterId)
	if err != nil {
		return "", resp, err
	}
	if id := connector.GetId(); id != "" {
		return id, resp, nil
	}
	listed, resp, err := executeConnectorRead(ctx, c, displayName, environmentId, clusterId)
	if err != nil {
		return "", resp, err
	}
	if listed.Id.GetId() == "" {
		return "", resp, fmt.Errorf("connector %q has no id", displayName)
	}
	return listed.Id.GetId(), resp, nil
}

// executeConnectorGet reads a connector and its state. It calls /status only when the GET has no state.
func executeConnectorGet(ctx context.Context, c *Client, displayName, environmentId, clusterId string) (connectv1.ConnectV1Connector, string, *http.Response, error) {
	connector, resp, err := getConnector(ctx, c, displayName, environmentId, clusterId)
	if err != nil {
		return connectv1.ConnectV1Connector{}, "", resp, err
	}
	if connector.Status != nil && connector.Status.Connector.State != "" {
		return connector, connector.Status.Connector.State, resp, nil
	}
	status, resp, err := executeConnectorStatusCreate(ctx, c, displayName, environmentId, clusterId)
	if err == nil && ResponseHasExpectedStatusCode(resp, http.StatusForbidden) {
		err = fmt.Errorf("connector %q status: %s", displayName, resp.Status)
	}
	if err != nil {
		return connectv1.ConnectV1Connector{}, "", resp, createDescriptiveError(err, resp)
	}
	return connector, status.Connector.State, resp, nil
}

// withoutUnsetKafkaAuthConfigs drops the Kafka auth configs the single-connector GET returns unmasked, unless the user set them in config_nonsensitive.
func withoutUnsetKafkaAuthConfigs(config map[string]string, userNonsensitiveConfig map[string]interface{}) map[string]string {
	filtered := make(map[string]string, len(config))
	for name, value := range config {
		if _, isUserSet := userNonsensitiveConfig[name]; !isUserSet && stringInSlice(name, kafkaAuthConnectorConfigs, false) {
			continue
		}
		filtered[name] = value
	}
	return filtered
}

func connectorRead(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	displayName := d.Get(connectorConfigFullAttributeName).(string)
	if displayName == "" {
		return diag.Errorf("error reading Connector: %q attribute is missing in %q block", connectorConfigAttributeName, paramNonSensitiveConfig)
	}
	environmentId := extractStringValueFromBlock(d, paramEnvironment, paramId)
	clusterId := extractStringValueFromBlock(d, paramKafkaCluster, paramId)

	tflog.Debug(ctx, fmt.Sprintf("Reading Connector %q", displayName))

	if _, err := readConnectorAndSetAttributes(ctx, d, meta, displayName, environmentId, clusterId); err != nil {
		return diag.FromErr(fmt.Errorf("error reading Connector %q: %s", displayName, createDescriptiveError(err)))
	}

	return nil
}

func readConnectorAndSetAttributes(ctx context.Context, d *schema.ResourceData, meta interface{}, displayName, environmentId, clusterId string) ([]*schema.ResourceData, error) {
	c := meta.(*Client)

	connectorId, config, state, resp, err := fetchConnector(ctx, c, d, displayName, environmentId, clusterId)
	if err != nil {
		tflog.Warn(ctx, fmt.Sprintf("Error reading Connector %q: %s", d.Id(), createDescriptiveError(err, resp)))
		isResourceNotFound := isNonKafkaRestApiResourceNotFound(resp)
		if isResourceNotFound && !d.IsNewResource() {
			tflog.Warn(ctx, fmt.Sprintf("Removing Connector %q in TF state because Connector could not be found on the server", d.Id()))
			d.SetId("")
			return nil, nil
		}

		return nil, err
	}
	configJson, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("error reading Connector %q: error marshaling %#v to json: %s", displayName, config, createDescriptiveError(err))
	}
	tflog.Debug(ctx, fmt.Sprintf("Fetched Connector %q with status %q: %s", displayName, state, configJson))

	if _, err := setConnectorAttributes(d, connectorId, config, state, environmentId, clusterId); err != nil {
		return nil, createDescriptiveError(err)
	}

	tflog.Debug(ctx, fmt.Sprintf("Finished reading Connector %q", d.Id()), map[string]interface{}{connectorLoggingKey: d.Id()})

	return []*schema.ResourceData{d}, nil
}

// fetchConnector returns the connector's ID, config and state. The ID comes from the GET, then from state, then from the connector list.
func fetchConnector(ctx context.Context, c *Client, d *schema.ResourceData, displayName, environmentId, clusterId string) (string, map[string]string, string, *http.Response, error) {
	connector, state, resp, err := executeConnectorGet(ctx, c, displayName, environmentId, clusterId)
	if err != nil {
		return "", nil, "", resp, err
	}
	connectorId := connector.GetId()
	if connectorId == "" {
		if idInState := d.Id(); idInState != "" && !strings.Contains(idInState, "/") {
			connectorId = idInState
		} else {
			listed, listResp, err := executeConnectorRead(ctx, c, displayName, environmentId, clusterId)
			if err != nil {
				return "", nil, "", listResp, err
			}
			connectorId = listed.Id.GetId()
		}
	}
	userNonsensitiveConfig, _ := d.Get(paramNonSensitiveConfig).(map[string]interface{})
	return connectorId, withoutUnsetKafkaAuthConfigs(connector.GetConfig(), userNonsensitiveConfig), state, resp, nil
}

func setConnectorAttributes(d *schema.ResourceData, connectorId string, config map[string]string, state, environmentId, clusterId string) (*schema.ResourceData, error) {
	// paramSensitiveConfig is set in connectorCreate()
	if err := d.Set(paramNonSensitiveConfig, extractNonsensitiveConfigs(config)); err != nil {
		return nil, err
	}
	if err := setStringAttributeInListBlockOfSizeOne(paramEnvironment, paramId, environmentId, d); err != nil {
		return nil, err
	}
	if err := setStringAttributeInListBlockOfSizeOne(paramKafkaCluster, paramId, clusterId, d); err != nil {
		return nil, err
	}
	if err := d.Set(paramStatus, state); err != nil {
		return nil, err
	}
	d.SetId(connectorId)
	return d, nil
}

func connectorUpdate(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	if d.HasChangesExcept(paramNonSensitiveConfig, paramSensitiveConfig, paramOffsetsConfig, paramStatus) {
		return diag.Errorf("error updating Connector %q: only %q attribute, %q, %q and %q blocks can be updated for Connector", d.Id(), paramStatus, paramOffsetsConfig, paramNonSensitiveConfig, paramSensitiveConfig)
	}
	c := meta.(*Client)
	if d.HasChange(connectorConfigFullAttributeName) {
		oldValue, _ := d.GetChange(connectorConfigFullAttributeName)
		// Reset the name in TF state to avoid accidental creation during the next 'terraform plan' run
		_, _, nonsensitiveUpdatedConfig := extractConnectorConfigs(d)
		nonsensitiveUpdatedConfig[connectorConfigAttributeName] = oldValue.(string)
		_ = d.Set(paramNonSensitiveConfig, nonsensitiveUpdatedConfig)
		return diag.Errorf("error updating Connector %q: %q attribute cannot be updated", d.Id(), connectorConfigAttributeName)
	}
	displayName := d.Get(connectorConfigFullAttributeName).(string)
	if displayName == "" {
		return diag.Errorf("error updating Connector %q: %q attribute is missing in %q block", d.Id(), connectorConfigAttributeName, paramNonSensitiveConfig)
	}
	environmentId := extractStringValueFromBlock(d, paramEnvironment, paramId)
	clusterId := extractStringValueFromBlock(d, paramKafkaCluster, paramId)
	if d.HasChange(paramStatus) {
		oldValue, newValue := d.GetChange(paramStatus)
		oldStatus := oldValue.(string)
		newStatus := newValue.(string)
		shouldPauseConnector := (oldStatus == stateRunning) && (newStatus == statePaused)
		shouldResumeConnector := (oldStatus == statePaused) && (newStatus == stateRunning)
		if shouldPauseConnector {
			tflog.Debug(ctx, fmt.Sprintf("Pausing Connector %q", d.Id()), map[string]interface{}{connectorLoggingKey: d.Id()})

			req := c.connectV1Client.LifecycleConnectV1Api.PauseConnectv1Connector(c.connectV1ApiContext(ctx), displayName, environmentId, clusterId)
			resp, err := req.Execute()
			if err != nil {
				return diag.Errorf("error updating Connector %q: %s", d.Id(), createDescriptiveError(err, resp))
			}
			if err := waitForConnectorToChangeStatus(c.connectV1ApiContext(ctx), c, displayName, environmentId, clusterId, stateRunning, statePaused, d.Timeout(schema.TimeoutUpdate)); err != nil {
				return diag.Errorf("error waiting for Connector %q to be updated: %s", d.Id(), createDescriptiveError(err, resp))
			}
		} else if shouldResumeConnector {
			tflog.Debug(ctx, fmt.Sprintf("Resuming Connector %q", d.Id()), map[string]interface{}{connectorLoggingKey: d.Id()})

			req := c.connectV1Client.LifecycleConnectV1Api.ResumeConnectv1Connector(c.connectV1ApiContext(ctx), displayName, environmentId, clusterId)
			resp, err := req.Execute()
			if err != nil {
				return diag.Errorf("error updating Connector %q: %s", d.Id(), createDescriptiveError(err, resp))
			}
			if err := waitForConnectorToChangeStatus(c.connectV1ApiContext(ctx), c, displayName, environmentId, clusterId, statePaused, stateRunning, d.Timeout(schema.TimeoutUpdate)); err != nil {
				return diag.Errorf("error waiting for Connector %q to be updated: %s", d.Id(), createDescriptiveError(err, resp))
			}
		} else {
			return diag.Errorf("error updating Connector %q: only %q->%q or %q->%q transitions are supported but %q->%q was attempted", d.Id(), statePaused, stateRunning, stateRunning, statePaused, oldStatus, newStatus)
		}
		tflog.Debug(ctx, fmt.Sprintf("Finished updating Connector %q", d.Id()), map[string]interface{}{connectorLoggingKey: d.Id()})
	}
	if d.HasChanges(paramNonSensitiveConfig, paramSensitiveConfig) {
		// Update doesn't require secret topic configuration values to be set
		updatedConfig, _, nonsensitiveUpdatedConfig := extractConnectorConfigs(d)

		debugUpdatedConfigJson, err := json.Marshal(nonsensitiveUpdatedConfig)
		if err != nil {
			return diag.Errorf("error updating Connector: error marshaling config %#v to json: %s", nonsensitiveUpdatedConfig, createDescriptiveError(err))
		}
		tflog.Debug(ctx, fmt.Sprintf("Updating Connector: %s", debugUpdatedConfigJson))

		req := c.connectV1Client.ConnectorsConnectV1Api.CreateOrUpdateConnectv1ConnectorConfig(c.connectV1ApiContext(ctx), displayName, environmentId, clusterId).RequestBody(updatedConfig)
		updatedConnector, resp, err := req.Execute()

		// Delete once APIF-2634 is resolved
		if resp != nil && resp.StatusCode != http.StatusOK {
			return diag.Errorf("error updating Connector %q: %s", d.Id(), resp.Status)
		}
		if err != nil {
			return diag.Errorf("error updating Connector %q: %s", d.Id(), createDescriptiveError(err, resp))
		}

		updatedConnectorJson, err := json.Marshal(updatedConnector)
		if err != nil {
			return diag.Errorf("error updating Connector %q: error marshaling %#v to json: %s", d.Id(), updatedConnector, createDescriptiveError(err))
		}
		tflog.Debug(ctx, fmt.Sprintf("Finished updating Connector %q: %s", d.Id(), updatedConnectorJson), map[string]interface{}{connectorLoggingKey: d.Id()})
	}
	if d.HasChanges(paramOffsetsConfig) {
		oldValue, newValue := d.GetChange(paramOffsetsConfig)
		tflog.Debug(ctx, fmt.Sprintf("Updating Connector %q offsets from %#v to %#v", d.Id(), oldValue, newValue))
		newOffsets := extractConnectorOffsets(d)
		var connectV1AlterOffsetRequest connectv1.ConnectV1AlterOffsetRequest
		if len(newOffsets) == 0 {
			tflog.Debug(ctx, fmt.Sprintf("Resetting offsets for Connector %q", d.Id()))
			connectV1AlterOffsetRequest.SetType(connectv1.DELETE)
		} else {
			connectV1AlterOffsetRequest.SetType(connectv1.PATCH)
			connectV1AlterOffsetRequest.SetOffsets(newOffsets)
			debugUpdatedOffsetsJson, err := json.Marshal(newOffsets)
			if err != nil {
				return diag.Errorf("error updating Connector %q: error marshaling offsets %#v to json: %s", d.Id(), newOffsets, createDescriptiveError(err))
			}
			tflog.Debug(ctx, fmt.Sprintf("Updating Connector %q offsets: %s", d.Id(), debugUpdatedOffsetsJson))
		}

		req := c.connectV1Client.OffsetsConnectV1Api.AlterConnectv1ConnectorOffsetsRequest(c.connectV1ApiContext(ctx), displayName, environmentId, clusterId).ConnectV1AlterOffsetRequest(connectV1AlterOffsetRequest)
		updatedConnectorOffsets, resp, err := req.Execute()
		if err != nil {
			return diag.Errorf("error updating Connector %q offsets: %s", d.Id(), createDescriptiveError(err, resp))
		}
		if err := waitForConnectorOffsetsUpdateToComplete(c.connectV1ApiContext(ctx), c, environmentId, clusterId, displayName, d.Timeout(schema.TimeoutUpdate)); err != nil {
			return diag.Errorf("error waiting for Connector %q offsets update to complete: %s", d.Id(), createDescriptiveError(err, resp))
		}

		updatedConnectorOffsetsJson, err := json.Marshal(updatedConnectorOffsets)
		if err != nil {
			return diag.Errorf("error updating Connector %q offsets: error marshaling %#v to json: %s", d.Id(), updatedConnectorOffsets, createDescriptiveError(err))
		}
		tflog.Debug(ctx, fmt.Sprintf("Finished updating Connector %q offsets : %s", d.Id(), updatedConnectorOffsetsJson), map[string]interface{}{connectorLoggingKey: d.Id()})
	}

	return connectorRead(ctx, d, meta)
}

func connectorDelete(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	tflog.Debug(ctx, fmt.Sprintf("Deleting Connector %q", d.Id()), map[string]interface{}{connectorLoggingKey: d.Id()})
	displayName := d.Get(connectorConfigFullAttributeName).(string)
	if displayName == "" {
		return diag.Errorf("error deleting Connector %q: %q attribute is missing in %q block", d.Id(), connectorConfigAttributeName, paramNonSensitiveConfig)
	}
	environmentId := extractStringValueFromBlock(d, paramEnvironment, paramId)
	clusterId := extractStringValueFromBlock(d, paramKafkaCluster, paramId)
	c := meta.(*Client)

	req := c.connectV1Client.ConnectorsConnectV1Api.DeleteConnectv1Connector(c.connectV1ApiContext(ctx), displayName, environmentId, clusterId)
	deletionError, resp, err := req.Execute()

	if err != nil {
		return diag.Errorf("error deleting Connector %q: %s", d.Id(), createDescriptiveError(err, resp))
	}
	if deletionError.Error != nil {
		return diag.Errorf("error deleting Connector %q: %q", d.Id(), deletionError.GetError())
	}

	tflog.Debug(ctx, fmt.Sprintf("Finished deleting Connector %q", d.Id()), map[string]interface{}{connectorLoggingKey: d.Id()})

	return nil
}

func connectorImport(ctx context.Context, d *schema.ResourceData, meta interface{}) ([]*schema.ResourceData, error) {
	tflog.Debug(ctx, fmt.Sprintf("Importing Connector %q", d.Id()))

	envIDAndClusterIDAndConnectorName := d.Id()
	parts := strings.Split(envIDAndClusterIDAndConnectorName, "/")

	if len(parts) != 3 {
		return nil, fmt.Errorf("error importing Connector: invalid format: expected '<env ID>/<Kafka cluster ID>/<connector name>'")
	}

	environmentId := parts[0]
	clusterId := parts[1]
	connectorName := parts[2]

	// Mark resource as new to avoid d.Set("") when getting 404
	d.MarkNewResource()

	if _, err := readConnectorAndSetAttributes(ctx, d, meta, connectorName, environmentId, clusterId); err != nil {
		return nil, fmt.Errorf("error importing Connector %q: %s", d.Id(), createDescriptiveError(err))
	}
	if err := d.Set(paramSensitiveConfig, make(map[string]string)); err != nil {
		return nil, createDescriptiveError(err)
	}
	tflog.Debug(ctx, fmt.Sprintf("Finished importing Connector %q", d.Id()), map[string]interface{}{connectorLoggingKey: d.Id()})
	return []*schema.ResourceData{d}, nil
}

func extractNonsensitiveConfigs(configs map[string]string) map[string]string {
	nonsensitiveConfigs := make(map[string]string)

	for configurationSettingName, configurationSettingValue := range configs {
		// Skip all sensitive config settings since we don't want to store them in TF state
		isSensitiveSetting := twoStarsOrMoreRegExp.MatchString(configurationSettingValue)
		if isSensitiveSetting {
			continue
		}

		// Skip internal configs
		isInternalSetting := stringInSlice(configurationSettingName, ignoredConnectorConfigs, false) ||
			strings.HasPrefix(configurationSettingName, connectorConfigInternalAttributePrefix)
		if isInternalSetting {
			continue
		}

		nonsensitiveConfigs[configurationSettingName] = configurationSettingValue
	}

	return nonsensitiveConfigs
}

func createConfigValidationError(validationResponse connectv1.InlineResponse2003) error {
	var configValidationErrors strings.Builder
	idx := 1
	for _, config := range validationResponse.GetConfigs() {
		if len(config.Value.GetErrors()) > 0 {
			configValidationErrors.WriteString(fmt.Sprintf("\n%d. %q : %q", idx, config.Value.GetName(), config.Value.GetErrors()))
			idx += 1
		}
	}
	if configValidationErrors.Len() > 0 {
		return errors.New(configValidationErrors.String())
	}
	return nil
}

// extractRequiredStringValueFromMap() returns the string for the given key, or the error key doesn't exist in the configuration.
func extractRequiredStringValueFromMap(config map[string]string, key, configName string) (string, error) {
	if value, ok := config[key]; ok {
		return value, nil
	}
	return "", fmt.Errorf("%q does not exist in %q", key, configName)
}

func extractConnectorConfigs(d *schema.ResourceData) (map[string]string, map[string]string, map[string]string) {
	sensitiveConfigs := convertToStringStringMap(d.Get(paramSensitiveConfig).(map[string]interface{}))
	nonsensitiveConfigs := convertToStringStringMap(d.Get(paramNonSensitiveConfig).(map[string]interface{}))

	// Merge both configs
	config := lo.Assign(
		nonsensitiveConfigs,
		sensitiveConfigs,
	)

	return config, sensitiveConfigs, nonsensitiveConfigs
}

// inferTypeFromString attempts to parse a string value into its appropriate type
// It tries to parse numeric strings as int64/float64 when valid, otherwise keeps the string
// for backward compatibility. Order matters: integer before boolean to ensure "0" and "1"
// are treated as numbers, not booleans.
func inferTypeFromString(value string) interface{} {
	// Try integer first (int64 to handle large numbers like LSN), then float, then boolean
	if i, err := strconv.ParseInt(value, 10, 64); err == nil {
		return i
	}

	if strings.ContainsAny(value, ".eE") {
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			return f
		}
	}

	if b, err := strconv.ParseBool(value); err == nil {
		return b
	}

	// Default to string for backward compatibility
	return value
}

// convertMapTypes converts all string values in a map to their inferred types
func convertMapTypes(input map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{})
	for key, value := range input {
		if strValue, ok := value.(string); ok {
			result[key] = inferTypeFromString(strValue)
		} else {
			result[key] = value
		}
	}
	return result
}

// extractConnectorOffsets returns an array of map with Offsets and Partitions
func extractConnectorOffsets(d *schema.ResourceData) []map[string]interface{} {
	offsets := d.Get(paramOffsetsConfig).(*schema.Set).List()
	result := make([]map[string]interface{}, 0, len(offsets))

	for _, v := range offsets {
		valueMap, ok := v.(map[string]interface{})
		if !ok {
			continue
		}

		partitionRaw := valueMap[paramPartition]
		offsetRaw := valueMap[paramOffset]

		partitionMap, _ := partitionRaw.(map[string]interface{})
		offsetMap, _ := offsetRaw.(map[string]interface{})

		// https://github.com/hashicorp/terraform-plugin-sdk/pull/1042
		// https://discuss.hashicorp.com/t/using-typeset-in-provider-always-adds-an-empty-element-on-update/18566/6
		if len(partitionMap) == 0 && len(offsetMap) == 0 {
			continue
		}

		// Convert string values to their proper types (int64, bool, string)
		convertedPartitionMap := convertMapTypes(partitionMap)
		convertedOffsetMap := convertMapTypes(offsetMap)

		result = append(result, map[string]interface{}{
			paramPartition: convertedPartitionMap,
			paramOffset:    convertedOffsetMap,
		})
	}
	return result
}

func loadConnectorsByEnvironmentIdAndKafkaClusterId(ctx context.Context, c *Client, environmentId, kafkaClusterId string) ([]string, error) {
	var connectorNames []string
	pageToken := ""
	seenTokens := map[string]bool{}
	for {
		req := c.connectV1Client.ConnectorsConnectV1Api.ListConnectv1Connectors(c.connectV1ApiContext(ctx), environmentId, kafkaClusterId).PageSize(listConnectorsPageSize)
		if pageToken != "" {
			req = req.PageToken(pageToken)
		}
		connectors, resp, err := req.Execute()
		// Somehow Connect SDK returns response.StatusCode == http.StatusForbidden but err is nil.
		if err == nil && ResponseHasExpectedStatusCode(resp, http.StatusForbidden) {
			err = fmt.Errorf("listing connectors: %s", resp.Status)
		}
		if err != nil {
			return nil, createDescriptiveError(err)
		}
		connectorNames = append(connectorNames, connectors...)
		if pageToken, err = nextConnectorsPageToken(resp, seenTokens); err != nil {
			return nil, createDescriptiveError(err)
		}
		if pageToken == "" {
			return connectorNames, nil
		}
	}
}
