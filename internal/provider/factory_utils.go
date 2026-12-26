package provider

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/go-cleanhttp"
	"github.com/hashicorp/go-retryablehttp"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	datacatalogv1 "github.com/confluentinc/ccloud-sdk-go-v2/data-catalog/v1"
	flinkgatewayv1 "github.com/confluentinc/ccloud-sdk-go-v2/flink-gateway/v1"
	kafkarestv3 "github.com/confluentinc/ccloud-sdk-go-v2/kafkarest/v3"
	schemaregistryv1 "github.com/confluentinc/ccloud-sdk-go-v2/schema-registry/v1"
	tableflowv1 "github.com/confluentinc/ccloud-sdk-go-v2/tableflow/v1"
)

type FlinkRestClientFactory struct {
	ctx        context.Context
	userAgent  string
	maxRetries *int
}

func (f FlinkRestClientFactory) CreateFlinkRestClient(restEndpoint, organizationId, environmentId, computePoolId, principalId, flinkApiKey, flinkApiSecret string, isMetadataSetInProviderBlock bool, token *OAuthToken) *FlinkRestClient {
	var opts []RetryableClientFactoryOption = []RetryableClientFactoryOption{}
	config := flinkgatewayv1.NewConfiguration()

	if f.maxRetries != nil {
		opts = append(opts, WithMaxRetries(*f.maxRetries))
	}

	config.UserAgent = f.userAgent
	config.Servers[0].URL = restEndpoint

	baseFactory := NewRetryableClientFactory(f.ctx, opts...)

	config.HTTPClient = baseFactory.CreateRetryableClient()
	if token != nil {
		config.DefaultHeader = map[string]string{"confluent-identity-pool-id": token.IdentityPoolId}
	}

	return &FlinkRestClient{
		apiClient:                    flinkgatewayv1.NewAPIClient(config),
		externalAccessToken:          token,
		organizationId:               organizationId,
		environmentId:                environmentId,
		computePoolId:                computePoolId,
		principalId:                  principalId,
		flinkApiKey:                  flinkApiKey,
		flinkApiSecret:               flinkApiSecret,
		restEndpoint:                 restEndpoint,
		isMetadataSetInProviderBlock: isMetadataSetInProviderBlock,
	}
}

type SchemaRegistryRestClientFactory struct {
	ctx        context.Context
	userAgent  string
	maxRetries *int
}

func (f SchemaRegistryRestClientFactory) CreateSchemaRegistryRestClient(restEndpoint, clusterId, clusterApiKey, clusterApiSecret string, isMetadataSetInProviderBlock bool, token *OAuthToken) *SchemaRegistryRestClient {
	var opts []RetryableClientFactoryOption = []RetryableClientFactoryOption{}

	// Setup SR API Client
	config := schemaregistryv1.NewConfiguration()
	if f.maxRetries != nil {
		opts = append(opts, WithMaxRetries(*f.maxRetries))
	}

	config.UserAgent = f.userAgent
	config.Servers[0].URL = restEndpoint
	config.HTTPClient = NewRetryableClientFactory(f.ctx, opts...).CreateRetryableClient()
	if token != nil {
		config.DefaultHeader = map[string]string{"confluent-identity-pool-id": token.IdentityPoolId, "target-sr-cluster": clusterId}
	}

	return &SchemaRegistryRestClient{
		apiClient:                    schemaregistryv1.NewAPIClient(config),
		externalAccessToken:          token,
		clusterId:                    clusterId,
		clusterApiKey:                clusterApiKey,
		clusterApiSecret:             clusterApiSecret,
		restEndpoint:                 restEndpoint,
		isMetadataSetInProviderBlock: isMetadataSetInProviderBlock,
	}
}

type CatalogRestClientFactory struct {
	ctx        context.Context
	userAgent  string
	maxRetries *int
}

func (f CatalogRestClientFactory) CreateCatalogRestClient(restEndpoint, clusterId, clusterApiKey, clusterApiSecret string, isMetadataSetInProviderBlock bool, token *OAuthToken) *CatalogRestClient {
	var opts []RetryableClientFactoryOption = []RetryableClientFactoryOption{}

	// Setup DC API Client
	dataCatalogConfig := datacatalogv1.NewConfiguration()
	if f.maxRetries != nil {
		opts = append(opts, WithMaxRetries(*f.maxRetries))
	}

	dataCatalogConfig.UserAgent = f.userAgent
	dataCatalogConfig.Servers[0].URL = restEndpoint
	dataCatalogConfig.HTTPClient = NewRetryableClientFactory(f.ctx, opts...).CreateRetryableClient()
	if token != nil {
		dataCatalogConfig.DefaultHeader = map[string]string{"confluent-identity-pool-id": token.IdentityPoolId, "target-sr-cluster": clusterId}
	}

	return &CatalogRestClient{
		apiClient:                    datacatalogv1.NewAPIClient(dataCatalogConfig),
		externalAccessToken:          token,
		clusterId:                    clusterId,
		clusterApiKey:                clusterApiKey,
		clusterApiSecret:             clusterApiSecret,
		restEndpoint:                 restEndpoint,
		isMetadataSetInProviderBlock: isMetadataSetInProviderBlock,
	}
}

type KafkaRestClientFactory struct {
	ctx        context.Context
	userAgent  string
	maxRetries *int
}

func (f KafkaRestClientFactory) CreateKafkaRestClient(restEndpoint, clusterId, clusterApiKey, clusterApiSecret string, isClusterIdSetInProviderBlock, isMetadataSetInProviderBlock bool, token *OAuthToken) *KafkaRestClient {
	var opts []RetryableClientFactoryOption = []RetryableClientFactoryOption{}
	config := kafkarestv3.NewConfiguration()

	if f.maxRetries != nil {
		opts = append(opts, WithMaxRetries(*f.maxRetries))
	}

	config.UserAgent = f.userAgent
	config.Servers[0].URL = restEndpoint

	baseFactory := NewRetryableClientFactory(f.ctx, opts...)

	config.HTTPClient = baseFactory.CreateRetryableClient()
	if token != nil {
		config.DefaultHeader = map[string]string{"confluent-identity-pool-id": token.IdentityPoolId}
	}

	return &KafkaRestClient{
		apiClient:                     kafkarestv3.NewAPIClient(config),
		externalAccessToken:           token,
		clusterId:                     clusterId,
		clusterApiKey:                 clusterApiKey,
		clusterApiSecret:              clusterApiSecret,
		restEndpoint:                  restEndpoint,
		isMetadataSetInProviderBlock:  isMetadataSetInProviderBlock,
		isClusterIdSetInProviderBlock: isClusterIdSetInProviderBlock,
	}
}

type TableflowRestClientFactory struct {
	ctx        context.Context
	userAgent  string
	maxRetries *int
	endpoint   string
}

func (f TableflowRestClientFactory) CreateTableflowRestClient(tableflowApiKey, tableflowApiSecret string, isMetadataSetInProviderBlock bool, externalToken *OAuthToken, stsToken *STSToken) *TableflowRestClient {
	var opts []RetryableClientFactoryOption = []RetryableClientFactoryOption{}
	config := tableflowv1.NewConfiguration()

	if f.maxRetries != nil {
		opts = append(opts, WithMaxRetries(*f.maxRetries))
	}

	config.UserAgent = f.userAgent
	config.Servers[0].URL = f.endpoint
	config.HTTPClient = NewRetryableClientFactory(f.ctx, opts...).CreateRetryableClient()
	if externalToken != nil {
		config.DefaultHeader = map[string]string{"confluent-identity-pool-id": externalToken.IdentityPoolId}
	}

	return &TableflowRestClient{
		apiClient:                    tableflowv1.NewAPIClient(config),
		oauthToken:                   externalToken,
		stsToken:                     stsToken,
		tableflowApiKey:              tableflowApiKey,
		tableflowApiSecret:           tableflowApiSecret,
		isMetadataSetInProviderBlock: isMetadataSetInProviderBlock,
	}
}

type RetryableClientFactoryOption = func(c *RetryableClientFactory)

type RetryableClientFactory struct {
	ctx        context.Context
	maxRetries *int
}

func WithMaxRetries(maxRetries int) RetryableClientFactoryOption {
	return func(c *RetryableClientFactory) {
		c.maxRetries = &maxRetries
	}
}

// maxRetriesWithFloor returns max_retries, but at least floor, for clients that need more retries than the default:
// API keys, IAM, RBAC, Org, and Connect, which large configurations most often rate-limit.
// A lower max_retries doesn't lower their retries.
func maxRetriesWithFloor(configuredMaxRetries, floor int) int {
	return max(configuredMaxRetries, floor)
}

// sharedRetryableTransport holds the connection pool for every client built by
// CreateRetryableClient. Each data-plane operation builds its own client with
// its own retry policy, but the connection pool lives in the transport: a new
// transport per client means every operation opens a new TCP/TLS connection
// and leaves it idle until it times out. Sharing one pooled transport lets all
// of them to the same endpoint reuse connections.
var sharedRetryableTransport = cleanhttp.DefaultPooledTransport()

func NewRetryableClientFactory(ctx context.Context, opts ...RetryableClientFactoryOption) *RetryableClientFactory {
	c := &RetryableClientFactory{
		ctx: ctx,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// CreateRetryableClient creates retryable HTTP client that performs automatic retries with exponential backoff for 429
// and 5** (except 501) errors. Otherwise, the response is returned and left to the caller to interpret.
func (f RetryableClientFactory) CreateRetryableClient() *http.Client {
	// max_retries defaults to 6, so by default a single HTTP call spends about 26 seconds retrying a 5xx or a connection
	// error in total: 1 + 1.6 + 2.56 + 4.096 + 6.55 + 10.49
	// API keys, IAM, RBAC and Connect clients retry at least 12 times, and Org at least 9.
	// An exponential backoff equation (retryBackoff):
	// retryWaitMax = math.Pow(retryExponentialBackoffFactor, float64(attemptNum)) * float64(retryWaitMin)
	// defaultRetryWaitMin = 1 * time.Second
	// defaultRetryWaitMax = 30 * time.Second
	// A Retry-After longer than retryAfterWaitMax, or longer than the time before timeout, is returned without a retry (providerRetryPolicy)

	retryClient := retryablehttp.NewClient()
	retryClient.HTTPClient.Transport = sharedRetryableTransport
	logger := retryClientLogger{f.ctx}

	if f.maxRetries != nil {
		retryClient.RetryMax = *f.maxRetries
	}

	retryClient.ErrorHandler = customErrorHandler
	// Note each attempt's outcome for client analytics; the decision is providerRetryPolicy's.
	retryClient.CheckRetry = recordingRetryPolicy(providerRetryPolicy)
	retryClient.Backoff = rateLimitBackoff

	// Create a logger for retryablehttp
	// This logger will be used to send retryablehttp's internal logs to tflog
	retryClient.Logger = logger

	standardClient := retryClient.StandardClient()

	standardClient.Transport = &loggingTransport{
		transport: standardClient.Transport,
		ctx:       f.ctx,
		retryMax:  retryClient.RetryMax,
	}

	return standardClient
}

// retryBackoff honors the Retry-After header of a 429 or 503 response.
// If the response has no Retry-After header, it backs off exponentially:
// minWait * retryExponentialBackoffFactor^attemptNum, capped at maxWait.
// Clients reach it only through jitteredBackoff, for responses other than 429/503 (rateLimitBackoff handles those).
func retryBackoff(minWait, maxWait time.Duration, attemptNum int, resp *http.Response) time.Duration {
	if retryAfter, ok := parseRetryAfter(resp); ok {
		return retryAfter
	}
	wait := float64(minWait) * math.Pow(retryExponentialBackoffFactor, float64(attemptNum))
	if wait >= float64(maxWait) {
		return maxWait
	}
	return time.Duration(wait)
}

// parseRetryAfter reads the Retry-After header of a 429 or 503 response, which can be a number of seconds or an HTTP
// date. It returns the wait and true, or 0 and false when the header is missing or invalid, or the response isn't a
// 429 or 503.
func parseRetryAfter(resp *http.Response) (time.Duration, bool) {
	if resp == nil || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
		return 0, false
	}

	// DefaultBackoff returns the parsed Retry-After (0 or more) when the header is valid, and otherwise its exponential wait.
	// a negative result means the header was missing or invalid.
	retryAfter := retryablehttp.DefaultBackoff(-1, -1, 0, resp)
	return retryAfter, retryAfter >= 0
}

// providerRetryPolicy decides whether to retry a request. It wraps DefaultRetryPolicy, with extra rules for Retry-after.
func providerRetryPolicy(ctx context.Context, resp *http.Response, err error) (bool, error) {
	retry, checkErr := retryablehttp.DefaultRetryPolicy(ctx, resp, err)
	retryAfter, ok := parseRetryAfter(resp)
	if !retry || checkErr != nil || !ok {
		return retry, checkErr
	}
	longestWait := retryAfterWaitMax
	// Stop any retry if it asks to wait longer than retryAfterWaitMax or than the time left before ctx's deadline.
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		longestWait = min(longestWait, time.Until(deadline))
	}
	return retryAfter <= longestWait, nil
}

// jitteredBackoff adds up to 20% to retryBackoff's wait.
func jitteredBackoff(minWait, maxWait time.Duration, attemptNum int, resp *http.Response) time.Duration {
	return withJitter(retryBackoff(minWait, maxWait, attemptNum, resp))
}

// withJitter adds a random 0-20% to wait. Zero, negative and near-overflow waits are returned unchanged.
func withJitter(wait time.Duration) time.Duration {
	spread := wait / retryWaitJitterDivisor
	if spread <= 0 || wait > math.MaxInt64-spread {
		return wait
	}
	return wait + rand.N(spread+1)
}

// rateLimitBackoff waits a random time between the exponential wait (capped at maxWait/2) and twice that (at most
// maxWait) on 429/503, using Retry-After only as a floor; a floor at or above maxWait gets up to 20% extra instead.
// Other responses use jitteredBackoff.
func rateLimitBackoff(minWait, maxWait time.Duration, attemptNum int, resp *http.Response) time.Duration {
	if resp == nil || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
		return jitteredBackoff(minWait, maxWait, attemptNum, resp)
	}
	// The floor grows like retryBackoff, capped at maxWait/2; a valid Retry-After raises it.
	lower := min(retryBackoff(minWait, maxWait, attemptNum, nil), maxWait/2)
	if retryAfter, ok := parseRetryAfter(resp); ok {
		lower = max(lower, retryAfter)
	}
	if lower >= maxWait {
		return withJitter(lower)
	}
	upper := min(2*lower, maxWait)
	return lower + rand.N(upper-lower+1)
}

// customErrorHandler runs when a request stops retrying. If the request was retried, its error reads
// `Get "https://...": request failed after N attempts: ` followed by the response's status or the request's error.
func customErrorHandler(resp *http.Response, err error, numTries int) (*http.Response, error) {
	// When retries run out and the last attempt got a response (429/5xx) with no error (e.g. timeout),
	// return the response and let the SDK build the error with the API's detail.
	if err == nil && resp != nil {
		if resp.Request != nil && numTries > 1 {
			// Name the request's method and URL as net/http does in its errors: `Get "https://..."`.
			method := resp.Request.Method
			if method == "" {
				method = http.MethodGet
			}
			method = method[:1] + strings.ToLower(method[1:])
			resp.Status = fmt.Sprintf("%s %q: request failed after %d attempts: %s", method, resp.Request.URL.Redacted(), numTries, resp.Status)
		}
		return resp, nil
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	if numTries <= 1 {
		return nil, err
	}
	// Strip the duplicate method and URL: net/http adds `Get "https://...": ` again outside this error.
	if urlErr, ok := err.(*url.Error); ok {
		err = urlErr.Err
	}
	return nil, fmt.Errorf("request failed after %d attempts: %w", numTries, err)
}

// Logger is used to log messages from retryablehttp.Client to tflog.
type retryClientLogger struct {
	ctx context.Context
}

func (l retryClientLogger) Error(msg string, keysAndValues ...interface{}) {
	tflog.Error(l.ctx, msg, l.additionalFields(keysAndValues))
}

func (l retryClientLogger) Info(msg string, keysAndValues ...interface{}) {
	tflog.Info(l.ctx, msg, l.additionalFields(keysAndValues))
}

func (l retryClientLogger) Debug(msg string, keysAndValues ...interface{}) {
	tflog.Debug(l.ctx, msg, l.additionalFields(keysAndValues))
}

func (l retryClientLogger) Warn(msg string, keysAndValues ...interface{}) {
	tflog.Warn(l.ctx, msg, l.additionalFields(keysAndValues))
}

func (l retryClientLogger) additionalFields(keysAndValues []interface{}) map[string]interface{} {
	additionalFields := make(map[string]interface{}, len(keysAndValues))

	for i := 0; i+1 < len(keysAndValues); i += 2 {
		additionalFields[fmt.Sprint(keysAndValues[i])] = keysAndValues[i+1]
	}

	return additionalFields
}

type loggingTransport struct {
	transport http.RoundTripper
	ctx       context.Context
	// retryMax is the wrapped retry client's RetryMax, used to tell a request that ran
	// out of retries from one whose context ended mid-retry.
	retryMax int
}

func (t *loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Record the host for client analytics before sending, so failed requests count too.
	if req.URL != nil {
		recordAPIHost(req.Context(), req.URL.Hostname())
	}

	// 1. Call the original transport to do the actual HTTP work. It runs every retry,
	// so this sees one call per request and the tracker sees each attempt.
	req, attempts := withRequestAttempts(req)
	resp, err := t.transport.RoundTrip(req)
	finishRequest(req, attempts, t.retryMax)

	// 2. Add our logging logic on top to output request_id for HTTP requests
	if err == nil && resp != nil && resp.Header != nil && req.URL != nil {
		if requestID := resp.Header.Get("x-request-id"); requestID != "" {
			tflog.Debug(t.ctx, "API request completed",
				map[string]interface{}{
					"request_id": requestID,
					"method":     req.Method,
					"url":        req.URL.String(),
					"status":     resp.StatusCode,
				})
		}
	}

	// 3. Return the original response
	return resp, err
}
