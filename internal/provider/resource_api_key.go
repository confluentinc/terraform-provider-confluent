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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/customdiff"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/validation"

	apikeysv2 "github.com/confluentinc/ccloud-sdk-go-v2/apikeys/v2"
)

var acceptedOwnerKinds = []string{serviceAccountKind, userKind}
var acceptedResourceKinds = []string{clusterKind, regionKind, tableflowKind, globalKind}

var acceptedOwnerApiVersions = []string{iamApiVersion}
var acceptedResourceApiVersions = []string{cmkApiVersion, srcmV2ApiVersion, srcmV3ApiVersion, ksqldbcmApiVersion, fcpmApiVersion, tableflowApiVersion, globalApiVersion}

func apiKeyResource() *schema.Resource {
	return &schema.Resource{
		CreateContext: apiKeyCreate,
		ReadContext:   apiKeyRead,
		UpdateContext: apiKeyUpdate,
		DeleteContext: apiKeyDelete,
		Importer: &schema.ResourceImporter{
			StateContext: apiKeyImport,
		},
		Schema: map[string]*schema.Schema{
			paramDisplayName: {
				Type:         schema.TypeString,
				Optional:     true,
				Description:  "A human-readable name for the API key.",
				ValidateFunc: validation.StringIsNotEmpty,
			},
			paramDescription: {
				Type:         schema.TypeString,
				Optional:     true,
				Description:  "A free-form description of the API key.",
				ValidateFunc: validation.StringIsNotEmpty,
			},
			paramExpiresAt: {
				Type:         schema.TypeString,
				Optional:     true,
				Computed:     true,
				Description:  "The date on which this API key expires, as an ISO 8601 UTC date (for example, \"2026-12-31\"). The key remains valid through the end of this date. If not set, the API key never expires, unless the organization sets a maximum API key expiration, in which case the key expires at that maximum.",
				ValidateFunc: validateApiKeyExpiresAt,
			},
			paramOwner: apiKeyOwnerSchema(),
			// The API Key resource represents Cloud API Key if paramResource is not set
			paramResource: apiKeyResourceSchema(),
			paramSecret: {
				Type:        schema.TypeString,
				Computed:    true,
				Sensitive:   true,
				Description: "The API Key Secret.",
			},
			paramDisableWaitForReady: {
				Type:     schema.TypeBool,
				Optional: true,
				Default:  false,
			},
		},
		// TODO: APIT-2820
		// Temporarily disabling this as a stopgap solution. For more details, see:
		// https://github.com/confluentinc/terraform-provider-confluent/pull/538
		// CustomizeDiff: customdiff.Sequence(resourceApiKeyManagedResourceDiff),
		CustomizeDiff: customdiff.Sequence(resourceApiKeyExpiresAtDiff),
	}
}

// validateApiKeyExpiresAt checks that expires_at is a UTC date in YYYY-MM-DD format. The API enforces the allowed
// range (and any organization maximum) on create.
func validateApiKeyExpiresAt(i interface{}, k string) ([]string, []error) {
	v, ok := i.(string)
	if !ok {
		return nil, []error{fmt.Errorf("expected type of %q to be string", k)}
	}
	if _, err := time.Parse("2006-01-02", v); err != nil {
		return nil, []error{fmt.Errorf("%q must be a UTC date in YYYY-MM-DD format (for example, \"2026-12-31\"), got: %q", k, v)}
	}
	return nil, nil
}

// apiKeyNow is the clock used to decide whether an API key in state has expired. Tests override it.
var apiKeyNow = time.Now

// resourceApiKeyExpiresAtDiff handles a change to expires_at on an existing API key during `terraform plan`.
// expires_at is Optional + Computed (an organization's maximum may be applied by the server when it is omitted)
// and not ForceNew in the schema, because the API can't change an expiration after creation.
//   - If the key in state has not expired, the change is rejected. Replacing it would issue a new key ID and
//     secret and delete the old key while consumers may still be using it. To change the expiration, create a
//     new confluent_api_key resource, move consumers to it, then remove the old one.
//   - If the key in state has already expired, it can no longer authenticate, so the change forces a
//     replacement: the old key is deleted and a new one is created with the new expires_at. This lets a key
//     that expired but hasn't been cleaned up yet be rotated by editing the date.
func resourceApiKeyExpiresAtDiff(_ context.Context, diff *schema.ResourceDiff, _ interface{}) error {
	if diff.Id() == "" || !diff.HasChange(paramExpiresAt) {
		return nil
	}
	oldExpiresAt, _ := diff.GetChange(paramExpiresAt)
	if apiKeyExpired(oldExpiresAt.(string), apiKeyNow()) {
		return diff.ForceNew(paramExpiresAt)
	}
	return fmt.Errorf("error updating API Key %q: %q cannot be changed after the API Key is created; create a new API Key instead", diff.Id(), paramExpiresAt)
}

// apiKeyExpired reports whether an API key with expiration date expiresAt (YYYY-MM-DD) has expired at now.
// A key is valid through the end of its expiration date in UTC, so it has expired once now reaches the start
// of the next UTC day. An empty or unparsable date (a key without an expiration) never counts as expired.
func apiKeyExpired(expiresAt string, now time.Time) bool {
	date, err := time.Parse("2006-01-02", expiresAt)
	if err != nil {
		return false
	}
	return !now.UTC().Before(date.AddDate(0, 0, 1))
}

func apiKeyCreate(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	c := meta.(*Client)

	displayName := d.Get(paramDisplayName).(string)
	description := d.Get(paramDescription).(string)
	skipSync := d.Get(paramDisableWaitForReady).(bool)

	ownerId := extractStringValueFromBlock(d, paramOwner, paramId)
	ownerKind := extractStringValueFromBlock(d, paramOwner, paramKind)

	spec := apikeysv2.NewIamV2ApiKeySpec()
	spec.SetDisplayName(displayName)
	spec.SetDescription(description)
	if expiration, ok := d.GetOk(paramExpiresAt); ok {
		spec.SetExpiresAt(expiration.(string))
	}
	spec.SetOwner(apikeysv2.TypedGlobalObjectReference{Id: ownerId, Kind: &ownerKind})

	// If paramResource block is present, then the API Key is a resource-specific API key (Kafka, Schema Registry, Flink, ksqlDB, Tableflow, and Global).
	// https://docs.confluent.io/cloud/current/access-management/authenticate/api-keys/api-keys.html#resource-specific-api-keys
	// Otherwise, it's Cloud API Key.
	isResourceSpecificApiKey := len(d.Get(paramResource).([]interface{})) > 0

	// Will be set to "" if not found (e.g., for Cloud API Key)
	environmentId := extractStringValueFromNestedBlock(d, paramResource, paramEnvironment, paramId)
	if isResourceSpecificApiKey {
		resourceId := extractStringValueFromBlock(d, paramResource, paramId)
		resourceKind := extractStringValueFromBlock(d, paramResource, paramKind)
		apiVersion := extractStringValueFromBlock(d, paramResource, paramApiVersion)
		resource := apikeysv2.TypedEnvScopedObjectReference{Id: resourceId, Kind: &resourceKind}

		if apiVersion == fcpmApiVersion {
			resource.SetApiVersion(fcpmApiVersion)
		}
		if apiVersion == tableflowApiVersion {
			resource.SetApiVersion(tableflowApiVersion)
		}
		if apiVersion == globalApiVersion {
			resource.SetApiVersion(globalApiVersion)
		}
		spec.SetResource(resource)

		if isFlinkApiKey(apikeysv2.IamV2ApiKey{Spec: spec}) {
			resource.SetId(resourceId)
			resource.SetEnvironment(environmentId)
			spec.SetResource(resource)
		}
	}

	createApiKeyRequest := apikeysv2.IamV2ApiKey{Spec: spec}
	createApiKeyRequestJson, err := json.Marshal(createApiKeyRequest)
	if err != nil {
		return diag.Errorf("error creating API Key: error marshaling %#v to json: %s", createApiKeyRequest, createDescriptiveError(err))
	}
	tflog.Debug(ctx, fmt.Sprintf("Creating new API Key: %s", createApiKeyRequestJson))

	createdApiKey, resp, err := executeApiKeysCreate(c.apiKeysV2ApiContext(ctx), c, &createApiKeyRequest)
	if err != nil {
		return diag.Errorf("error creating API Key %q: %s", createdApiKey.GetId(), createDescriptiveError(err, resp))
	}
	if err := validateApiKey(createdApiKey); err != nil {
		return diag.Errorf("Created API Key is malformed: %s", err)
	}

	if !skipSync {
		// Wait until the API Key is synced and is ready to use
		tflog.Debug(ctx, fmt.Sprintf("Waiting for API Key %q to sync", createdApiKey.GetId()), map[string]interface{}{apiKeyLoggingKey: createdApiKey.GetId()})
		if err := waitForApiKeyToSync(ctx, c, createdApiKey, isResourceSpecificApiKey, environmentId, d.Timeout(schema.TimeoutCreate)); err != nil {
			return diag.FromErr(createDescriptiveError(err, resp))
		}
	}

	// Save the API Key Secret
	if err := d.Set(paramSecret, createdApiKey.Spec.GetSecret()); err != nil {
		return diag.FromErr(createDescriptiveError(err))
	}

	d.SetId(createdApiKey.GetId())

	// Set the API Key Secret (sensitive value) to an empty string
	createdApiKey.Spec.SetSecret("")
	createdApiKeyJson, err := json.Marshal(createdApiKey)
	if err != nil {
		return diag.Errorf("error creating API Key %q: error marshaling %#v to json: %s", d.Id(), createdApiKey, createDescriptiveError(err))
	}
	tflog.Debug(ctx, fmt.Sprintf("Finished creating API Key %q: %s", d.Id(), createdApiKeyJson), map[string]interface{}{apiKeyLoggingKey: d.Id()})

	return apiKeyRead(ctx, d, meta)
}

func executeApiKeysCreate(ctx context.Context, c *Client, apiKey *apikeysv2.IamV2ApiKey) (apikeysv2.IamV2ApiKey, *http.Response, error) {
	req := c.apiKeysV2Client.APIKeysIamV2Api.CreateIamV2ApiKey(c.apiKeysV2ApiContext(ctx)).IamV2ApiKey(*apiKey)
	return req.Execute()
}

func apiKeyUpdate(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	if d.HasChangesExcept(paramDisplayName, paramDescription, paramDisableWaitForReady) {
		return diag.Errorf("error updating API Key %q: only %s, %s, %s attributes can be updated for an API Key", d.Id(), paramDisplayName, paramDescription, paramDisableWaitForReady)
	}

	// When updating the paramDisableWaitForReady, the PATCH API request should be skipped.
	if d.HasChanges(paramDisplayName, paramDescription) {
		updateApiKeyRequest := apikeysv2.NewIamV2ApiKeyUpdate()
		updateSpec := apikeysv2.NewIamV2ApiKeySpecUpdate()

		if d.HasChange(paramDisplayName) {
			displayName := d.Get(paramDisplayName).(string)
			updateSpec.SetDisplayName(displayName)
		}

		if d.HasChange(paramDescription) {
			description := d.Get(paramDescription).(string)
			updateSpec.SetDescription(description)
		}

		updateApiKeyRequest.SetSpec(*updateSpec)

		updateApiKeyRequestJson, err := json.Marshal(updateApiKeyRequest)
		if err != nil {
			return diag.Errorf("error updating API Key %q: error marshaling %#v to json: %s", d.Id(), updateApiKeyRequest, createDescriptiveError(err))
		}
		tflog.Debug(ctx, fmt.Sprintf("Updating API Key %q: %s", d.Id(), updateApiKeyRequestJson), map[string]interface{}{apiKeyLoggingKey: d.Id()})

		c := meta.(*Client)
		updatedApiKey, resp, err := c.apiKeysV2Client.APIKeysIamV2Api.UpdateIamV2ApiKey(c.apiKeysV2ApiContext(ctx), d.Id()).IamV2ApiKeyUpdate(*updateApiKeyRequest).Execute()

		if err != nil {
			return diag.Errorf("error updating API Key %q: %s", d.Id(), createDescriptiveError(err, resp))
		}

		updatedApiKeyJson, err := json.Marshal(updatedApiKey)
		if err != nil {
			return diag.Errorf("error updating API Key %q: error marshaling %#v to json: %s", d.Id(), updatedApiKey, createDescriptiveError(err))
		}
		tflog.Debug(ctx, fmt.Sprintf("Finished updating API Key %q: %s", d.Id(), updatedApiKeyJson), map[string]interface{}{apiKeyLoggingKey: d.Id()})
	}

	return apiKeyRead(ctx, d, meta)
}

func apiKeyDelete(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	tflog.Debug(ctx, fmt.Sprintf("Deleting API Key %q", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})
	c := meta.(*Client)

	req := c.apiKeysV2Client.APIKeysIamV2Api.DeleteIamV2ApiKey(c.apiKeysV2ApiContext(ctx), d.Id())
	resp, err := req.Execute()

	if err != nil {
		return diag.Errorf("error deleting API Key %q: %s", d.Id(), createDescriptiveError(err, resp))
	}

	tflog.Debug(ctx, fmt.Sprintf("Finished deleting API Key %q", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})

	return nil
}

func apiKeyRead(ctx context.Context, d *schema.ResourceData, meta interface{}) diag.Diagnostics {
	tflog.Debug(ctx, fmt.Sprintf("Reading API Key %q", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})
	c := meta.(*Client)
	apiKey, resp, err := executeApiKeysRead(c.apiKeysV2ApiContext(ctx), c, d.Id())
	if err != nil {
		tflog.Warn(ctx, fmt.Sprintf("Error reading API Key %q: %s", d.Id(), createDescriptiveError(err, resp)), map[string]interface{}{apiKeyLoggingKey: d.Id()})

		isResourceNotFound := isNonKafkaRestApiResourceNotFound(resp)
		if isResourceNotFound && !d.IsNewResource() {
			tflog.Warn(ctx, fmt.Sprintf("Removing API Key %q in TF state because API Key could not be found on the server", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})
			d.SetId("")
			return nil
		}

		return diag.FromErr(createDescriptiveError(err, resp))
	}
	apiKeyJson, err := json.Marshal(apiKey)
	if err != nil {
		return diag.Errorf("error reading API Key %q: error marshaling %#v to json: %s", d.Id(), apiKey, createDescriptiveError(err))
	}
	tflog.Debug(ctx, fmt.Sprintf("Fetched API Key %q: %s", d.Id(), apiKeyJson), map[string]interface{}{apiKeyLoggingKey: d.Id()})

	if _, err := setApiKeyAttributes(d, apiKey); err != nil {
		return diag.FromErr(createDescriptiveError(err))
	}

	tflog.Debug(ctx, fmt.Sprintf("Finished reading API Key %q", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})

	return nil
}

func setApiKeyAttributes(d *schema.ResourceData, apiKey apikeysv2.IamV2ApiKey) (*schema.ResourceData, error) {
	if err := d.Set(paramDisplayName, apiKey.Spec.GetDisplayName()); err != nil {
		return nil, createDescriptiveError(err)
	}
	if err := d.Set(paramDescription, apiKey.Spec.GetDescription()); err != nil {
		return nil, createDescriptiveError(err)
	}
	if err := d.Set(paramExpiresAt, apiKey.Spec.GetExpiresAt()); err != nil {
		return nil, createDescriptiveError(err)
	}
	if err := setOwner(apiKey, d); err != nil {
		return nil, createDescriptiveError(err)
	}
	// Check whether the API Key is a resource-specific API key (Kafka, Schema Registry, ksqlDB, Tableflow, and Global).
	// https://docs.confluent.io/cloud/current/access-management/authenticate/api-keys/api-keys.html#resource-specific-api-keys
	// Otherwise, it's Cloud API Key.
	resourceKind := strings.ToLower(apiKey.Spec.Resource.Get().GetKind())
	isResourceSpecificApiKey := resourceKind != cloudKindInLowercase
	if isResourceSpecificApiKey {
		environmentId := extractStringValueFromNestedBlock(d, paramResource, paramEnvironment, paramId)
		if err := setManagedResource(apiKey, environmentId, d); err != nil {
			return nil, createDescriptiveError(err)
		}
	}
	// Explicitly set paramDisableWaitForReady to the default value if unset
	if _, ok := d.GetOk(paramDisableWaitForReady); !ok {
		if err := d.Set(paramDisableWaitForReady, d.Get(paramDisableWaitForReady)); err != nil {
			return nil, createDescriptiveError(err)
		}
	}
	d.SetId(apiKey.GetId())
	return d, nil
}

func setOwner(apiKey apikeysv2.IamV2ApiKey, d *schema.ResourceData) error {
	return d.Set(paramOwner, []interface{}{map[string]interface{}{
		paramId:         apiKey.Spec.Owner.GetId(),
		paramKind:       apiKey.Spec.Owner.GetKind(),
		paramApiVersion: apiKey.Spec.Owner.GetApiVersion(),
	}})
}

func setManagedResource(apiKey apikeysv2.IamV2ApiKey, environmentId string, d *schema.ResourceData) error {
	resource := apiKey.Spec.GetResource()
	// Have to be careful here in case Schema Registry and ksqlDB don't use paramEnvironment
	kind := resource.GetKind()
	// Hack for API Key Mgmt API that temporarily returns schemaRegistryKind / ksqlDbKind instead of clusterKind
	if kind == schemaRegistryKind || kind == ksqlDbKind {
		resource.SetKind(clusterKind)
	}

	if isFlinkApiKey(apiKey) {
		// Override Flink API Key's resource ID to be "<cloud>.<region>" and not "<envID>.<cloud>.<region>"
		cloud, regionName, err := extractCloudAndRegionName(resource.GetId())
		if err != nil {
			return fmt.Errorf("error parsing Flink API Key %q attribute in %q block: %s", paramId, paramResource, createDescriptiveError(err))
		}
		resource.SetId(fmt.Sprintf("%s.%s", cloud, regionName))
	}
	if environmentId != "" {
		return d.Set(paramResource, []interface{}{map[string]interface{}{
			paramId:         resource.GetId(),
			paramKind:       resource.GetKind(),
			paramApiVersion: resource.GetApiVersion(),
			paramEnvironment: []interface{}{map[string]interface{}{
				paramId: environmentId,
			}},
		}})
	} else {
		return d.Set(paramResource, []interface{}{map[string]interface{}{
			paramId:         resource.GetId(),
			paramKind:       resource.GetKind(),
			paramApiVersion: resource.GetApiVersion(),
		}})
	}
}

func executeApiKeysRead(ctx context.Context, c *Client, apiKeyId string) (apikeysv2.IamV2ApiKey, *http.Response, error) {
	req := c.apiKeysV2Client.APIKeysIamV2Api.GetIamV2ApiKey(c.apiKeysV2ApiContext(ctx), apiKeyId)
	return req.Execute()
}

func apiKeyOwnerSchema() *schema.Schema {
	return &schema.Schema{
		Type:        schema.TypeList,
		MinItems:    1,
		MaxItems:    1,
		Required:    true,
		ForceNew:    true,
		Description: "The owner to which the API Key belongs. The owner can be one of 'iam.v2.User', 'iam.v2.ServiceAccount'.",
		Elem: &schema.Resource{
			Schema: map[string]*schema.Schema{
				paramId: {
					Type:         schema.TypeString,
					Required:     true,
					ForceNew:     true,
					Description:  "The unique identifier for the referred owner.",
					ValidateFunc: validation.StringMatch(regexp.MustCompile("^(u-|sa-)"), "the owner ID must be of the form 'u-' or 'sa-'"),
				},
				paramKind: {
					Type:         schema.TypeString,
					Required:     true,
					ForceNew:     true,
					Description:  "The kind of the referred owner.",
					ValidateFunc: validation.StringInSlice(acceptedOwnerKinds, false),
				},
				paramApiVersion: {
					Type:         schema.TypeString,
					Required:     true,
					ForceNew:     true,
					Description:  "The API version of the referred owner.",
					ValidateFunc: validation.StringInSlice(acceptedOwnerApiVersions, false),
				},
			},
		},
	}
}

func apiKeyResourceSchema() *schema.Schema {
	return &schema.Schema{
		Type:     schema.TypeList,
		MinItems: 1,
		MaxItems: 1,
		// If the resource is not specified, then Cloud API Key gets created
		Optional:    true,
		ForceNew:    true,
		Description: "The resource associated with this object. The only resource that is supported is 'cmk.v2.Cluster', 'srcm.v2.Cluster', 'srcm.v3.Cluster'.",
		Elem: &schema.Resource{
			Schema: map[string]*schema.Schema{
				paramId: {
					Type:         schema.TypeString,
					Required:     true,
					ForceNew:     true,
					Description:  "The unique identifier for the referred resource.",
					ValidateFunc: validation.StringIsNotEmpty,
				},
				paramKind: {
					Type:         schema.TypeString,
					Required:     true,
					ForceNew:     true,
					Description:  "The kind of the referred resource.",
					ValidateFunc: validation.StringInSlice(acceptedResourceKinds, false),
				},
				paramApiVersion: {
					Type:         schema.TypeString,
					Required:     true,
					ForceNew:     true,
					Description:  "The API version of the referred owner.",
					ValidateFunc: validation.StringInSlice(acceptedResourceApiVersions, false),
					DiffSuppressFunc: func(k, old, new string, d *schema.ResourceData) bool {
						// suppress diff if the API group name is the same
						// i.e. srcm/v2 -> srcm/v3 is OK but srcm/v2 -> cmk/v2 should trigger a drift
						olds := strings.Split(old, "/")
						news := strings.Split(new, "/")
						return olds[0] == news[0] && stringInSlice(new, acceptedResourceApiVersions, false)
					},
				},
				paramEnvironment: optionalApiKeyEnvironmentIdBlockSchema(),
			},
		},
	}
}

// extractStringValueFromBlock() returns the string for the given key, or "" if the key doesn't exist in the configuration.
// Schema definition's required:true property guarantees that all required resource attributes are set
// hence extractStringValueFromBlock() doesn't return errors (similar to d.Get())
func extractStringValueFromBlock(d *schema.ResourceData, blockName string, attribute string) string {
	// d.Get() will return "" if the key is not present
	value, ok := d.GetOk(fmt.Sprintf("%s.0.%s", blockName, attribute))
	if !ok || value == nil {
		return ""
	}
	return value.(string)
}

func extractStringValueFromNestedBlock(d *schema.ResourceData, outerBlockName string, innerBlockName string, attribute string) string {
	// d.Get() will return "" if the key is not present
	return d.Get(fmt.Sprintf("%s.0.%s.0.%s", outerBlockName, innerBlockName, attribute)).(string)
}

func validateApiKey(apiKey apikeysv2.IamV2ApiKey) error {
	id, ok := apiKey.GetIdOk()
	if !ok || id == nil || *id == "" {
		return fmt.Errorf("API Key ID is either empty or nil")
	}
	secret, ok := apiKey.Spec.GetSecretOk()
	if !ok || secret == nil || *secret == "" {
		return fmt.Errorf("API Key Secret is either empty or nil")
	}
	return nil
}

// Send a GetCluster request to CMK API to find out rest_endpoint for a given (environmentId, clusterId) pair
func fetchHttpEndpointOfKafkaCluster(ctx context.Context, c *Client, environmentId, clusterId string) (string, error) {
	cluster, resp, err := executeKafkaRead(c.cmkV2ApiContext(ctx), c, environmentId, clusterId)
	if err != nil {
		return "", fmt.Errorf("error reading Kafka Cluster %q: %s", clusterId, createDescriptiveError(err, resp))
	}
	if restEndpoint := cluster.Spec.GetHttpEndpoint(); len(restEndpoint) > 0 {
		return restEndpoint, nil
	} else {
		return "", fmt.Errorf("rest_endpoint is nil or empty for Kafka Cluster %q", clusterId)
	}
}

func isKafkaApiKey(apiKey apikeysv2.IamV2ApiKey) bool {
	return apiKey.Spec.Resource.Get().GetKind() == clusterKind && apiKey.Spec.Resource.Get().GetApiVersion() == cmkApiVersion
}

func isSchemaRegistryApiKey(apiKey apikeysv2.IamV2ApiKey) bool {
	// At the moment, API Key Mgmt API temporarily returns schemaRegistryKind instead of clusterKind
	// and api_version="srcm/v2"
	return (apiKey.Spec.Resource.Get().GetKind() == clusterKind || apiKey.Spec.Resource.Get().GetKind() == schemaRegistryKind) &&
		(apiKey.Spec.Resource.Get().GetApiVersion() == srcmV3ApiVersion || apiKey.Spec.Resource.Get().GetApiVersion() == srcmV2ApiVersion)
}

func isFlinkApiKey(apiKey apikeysv2.IamV2ApiKey) bool {
	return apiKey.Spec.Resource.Get().GetKind() == regionKind && apiKey.Spec.Resource.Get().GetApiVersion() == fcpmApiVersion
}

func isKsqlDbClusterApiKey(apiKey apikeysv2.IamV2ApiKey) bool {
	// At the moment, API Key Mgmt API temporarily returns ksqlDbKind instead of clusterKind
	return (apiKey.Spec.Resource.Get().GetKind() == clusterKind || apiKey.Spec.Resource.Get().GetKind() == ksqlDbKind) && apiKey.Spec.Resource.Get().GetApiVersion() == ksqldbcmApiVersion
}

func isTableflowApiKey(apiKey apikeysv2.IamV2ApiKey) bool {
	return apiKey.Spec.Resource.Get().GetKind() == tableflowKind && apiKey.Spec.Resource.Get().GetId() == tableflowKindInLowercase
}

func isGlobalApiKey(apiKey apikeysv2.IamV2ApiKey) bool {
	return apiKey.Spec.Resource.Get().GetKind() == globalKind && apiKey.Spec.Resource.Get().GetId() == globalKindInLowercase
}

func waitForApiKeyToSync(ctx context.Context, c *Client, createdApiKey apikeysv2.IamV2ApiKey, isResourceSpecificApiKey bool, environmentId string, timeout time.Duration) error {
	// For Kafka API Key use Kafka REST API's List Topics request and wait for http.StatusOK
	// For Cloud API Key use Org API's List Environments request and wait for http.StatusOK
	// For Tableflow API Key use Tableflow REST API's List Regions request and wait for http.StatusOK
	// For Global API Key use Org API's List Environments request and wait for http.StatusOK

	if isResourceSpecificApiKey {
		if isKafkaApiKey(createdApiKey) {
			clusterId := createdApiKey.Spec.Resource.Get().GetId()
			restEndpoint, err := fetchHttpEndpointOfKafkaCluster(ctx, c, environmentId, clusterId)
			if err != nil {
				return fmt.Errorf("error fetching Kafka Cluster %q's %q attribute: %s", clusterId, paramRestEndpoint, createDescriptiveError(err))
			}
			kafkaRestClient := c.kafkaRestClientFactory.CreateKafkaRestClient(restEndpoint, clusterId, createdApiKey.GetId(), createdApiKey.Spec.GetSecret(), false, false, c.oauthToken)
			if err := waitForCreatedKafkaApiKeyToSync(ctx, kafkaRestClient, c.isAcceptanceTestMode, timeout); err != nil {
				return fmt.Errorf("error waiting for Kafka API Key %q to sync: %s", createdApiKey.GetId(), createDescriptiveError(err))
			}
		} else if isSchemaRegistryApiKey(createdApiKey) || isFlinkApiKey(createdApiKey) {
			SleepIfNotTestMode(1*time.Minute, c.isAcceptanceTestMode, c.isLiveProductionTestMode)
		} else if isKsqlDbClusterApiKey(createdApiKey) {
			// Currently, there are no data plane API for ksqlDB clusters so there is no endpoint we could leverage
			// to check whether the Cluster API Key is synced which is why we're adding SleepIfNotTestMode() here.
			// TODO: SVCF-3560
			SleepIfNotTestMode(5*time.Minute, c.isAcceptanceTestMode, c.isLiveProductionTestMode)
		} else if isTableflowApiKey(createdApiKey) {
			tableflowRestClient := c.tableflowRestClientFactory.CreateTableflowRestClient(createdApiKey.GetId(), createdApiKey.Spec.GetSecret(), false, c.oauthToken, c.stsToken)
			if err := waitForCreatedTableflowApiKeyToSync(ctx, tableflowRestClient, c.isAcceptanceTestMode, timeout); err != nil {
				return fmt.Errorf("error waiting for Tableflow API Key %q to sync: %s", createdApiKey.GetId(), createDescriptiveError(err))
			}
		} else if isGlobalApiKey(createdApiKey) {
			if err := waitForCreatedGlobalApiKeyToSync(ctx, c, createdApiKey.GetId(), createdApiKey.Spec.GetSecret(), timeout); err != nil {
				return fmt.Errorf("error waiting for Global API Key %q to sync: %s", createdApiKey.GetId(), createDescriptiveError(err))
			}
		} else {
			resourceJson, err := json.Marshal(createdApiKey.Spec.GetResource())
			if err != nil {
				return fmt.Errorf("unexpected API Key %q's resource: error marshaling %#v to json: %s", createdApiKey.GetId(), createdApiKey.Spec.GetResource(), createDescriptiveError(err))
			}
			return fmt.Errorf("unexpected API Key %q's resource: %s", createdApiKey.GetId(), resourceJson)
		}
	} else {
		// Cloud API Key
		if err := waitForCreatedCloudApiKeyToSync(ctx, c, createdApiKey.GetId(), createdApiKey.Spec.GetSecret(), timeout); err != nil {
			return fmt.Errorf("error waiting for Cloud API Key %q to sync: %s", createdApiKey.GetId(), createDescriptiveError(err))
		}
	}

	return nil
}

func apiKeyImport(ctx context.Context, d *schema.ResourceData, meta interface{}) ([]*schema.ResourceData, error) {
	tflog.Debug(ctx, fmt.Sprintf("Importing API Key %q", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})

	apiKeySecret := os.Getenv("API_KEY_SECRET")
	if apiKeySecret == "" {
		return nil, fmt.Errorf("error importing API Key %q: API_KEY_SECRET environment variable is empty but it must be set", d.Id())
	}

	envIdAndClusterAPIKeyId := d.Id()
	parts := strings.Split(envIdAndClusterAPIKeyId, "/")
	if len(parts) == 1 {
		tflog.Debug(ctx, fmt.Sprintf("Importing Cloud, Tableflow, or Global API Key %q", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})

	} else if len(parts) == 2 {
		environmentId := parts[0]
		clusterApiKeyId := parts[1]

		d.SetId(clusterApiKeyId)
		// Preset environmentId when importing Cluster API Key
		if err := d.Set(paramResource, []interface{}{map[string]interface{}{
			paramEnvironment: []interface{}{map[string]interface{}{
				paramId: environmentId,
			}},
		}}); err != nil {
			return nil, createDescriptiveError(err)
		}

		tflog.Debug(ctx, fmt.Sprintf("Importing Cluster API Key %q", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})
	} else {
		return nil, fmt.Errorf("error importing API Key: invalid format: expected '<env ID>/API Key ID>' for Cluster API Key, or '<API Key ID> for Cloud, Tableflow, or Global API Key")
	}

	// Mark resource as new to avoid d.Set("") when getting 404
	d.MarkNewResource()
	if diagnostics := apiKeyRead(ctx, d, meta); len(diagnostics) > 0 {
		return nil, fmt.Errorf("error importing API Key %q: %s", d.Id(), diagnostics[0].Summary)
	}
	if err := d.Set(paramSecret, apiKeySecret); err != nil {
		return nil, createDescriptiveError(err)
	}
	tflog.Debug(ctx, fmt.Sprintf("Finished importing API Key %q", d.Id()), map[string]interface{}{apiKeyLoggingKey: d.Id()})

	return []*schema.ResourceData{d}, nil
}

func optionalApiKeyEnvironmentIdBlockSchema() *schema.Schema {
	return &schema.Schema{
		Type: schema.TypeList,
		Elem: &schema.Resource{
			Schema: map[string]*schema.Schema{
				paramId: {
					Type:         schema.TypeString,
					Required:     true,
					ForceNew:     true,
					ValidateFunc: validation.StringIsNotEmpty,
				},
			},
		},
		Optional: true,
	}
}
