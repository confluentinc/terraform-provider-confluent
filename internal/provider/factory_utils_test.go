package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	orgv2 "github.com/confluentinc/ccloud-sdk-go-v2/org/v2"
)

// newMockResponse builds an *http.Response with the given status code, a no-op
// body, and a request stub so that customErrorHandler can safely dereference
// resp.Request.URL and resp.Request.Method.
func newMockResponse(statusCode int) *http.Response {
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/test", nil)
	return &http.Response{
		StatusCode: statusCode,
		Status:     strings.TrimSpace(fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode))),
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}
}

// ---------------------------------------------------------------------------
// customErrorHandler
// ---------------------------------------------------------------------------

func TestCustomErrorHandler(t *testing.T) {
	tests := []struct {
		name        string
		resp        *http.Response
		inputErr    error
		retries     int
		wantErr     bool
		errContains string
		wantNilResp bool
		wantStatus  int // expected StatusCode on returned resp (ignored when wantNilResp)
		// expected Status text on returned resp, when set
		statusAfter string
	}{
		{
			name:        "429 Too Many Requests is returned with the attempt count",
			resp:        newMockResponse(429),
			inputErr:    nil,
			retries:     3,
			wantErr:     false,
			wantStatus:  429,
			statusAfter: `Get "https://example.com/test": request failed after 3 attempts: 429 Too Many Requests`,
		},
		{
			name:        "500 Internal Server Error is returned with the attempt count",
			resp:        newMockResponse(500),
			inputErr:    nil,
			retries:     2,
			wantErr:     false,
			wantStatus:  500,
			statusAfter: `Get "https://example.com/test": request failed after 2 attempts: 500 Internal Server Error`,
		},
		{
			name:        "501 Not Implemented after one attempt is returned as is",
			resp:        newMockResponse(501),
			inputErr:    nil,
			retries:     1,
			wantErr:     false,
			wantStatus:  501,
			statusAfter: "501 Not Implemented",
		},
		{
			name:        "502 Bad Gateway is returned as is",
			resp:        newMockResponse(502),
			inputErr:    nil,
			retries:     0,
			wantErr:     false,
			wantStatus:  502,
			statusAfter: "502 Bad Gateway",
		},
		{
			name:        "503 Service Unavailable is returned with the attempt count",
			resp:        newMockResponse(503),
			inputErr:    nil,
			retries:     4,
			wantErr:     false,
			wantStatus:  503,
			statusAfter: `Get "https://example.com/test": request failed after 4 attempts: 503 Service Unavailable`,
		},
		{
			name:        "504 Gateway Timeout after one attempt is returned as is",
			resp:        newMockResponse(504),
			inputErr:    nil,
			retries:     1,
			wantErr:     false,
			wantStatus:  504,
			statusAfter: "504 Gateway Timeout",
		},
		{
			name:        "505 HTTP Version Not Supported after one attempt is returned as is",
			resp:        newMockResponse(505),
			inputErr:    nil,
			retries:     1,
			wantErr:     false,
			wantStatus:  505,
			statusAfter: "505 HTTP Version Not Supported",
		},
		{
			name:        "506 after one attempt is returned as is",
			resp:        newMockResponse(506),
			inputErr:    nil,
			retries:     1,
			wantErr:     false,
			wantStatus:  506,
			statusAfter: "506 Variant Also Negotiates",
		},
		{
			name:        "599 after one attempt is returned as is",
			resp:        newMockResponse(599),
			inputErr:    nil,
			retries:     1,
			wantErr:     false,
			wantStatus:  599,
			statusAfter: "599",
		},
		{
			name:       "200 OK passes through without error",
			resp:       newMockResponse(200),
			inputErr:   nil,
			retries:    0,
			wantErr:    false,
			wantStatus: 200,
		},
		{
			name:       "201 Created passes through without error",
			resp:       newMockResponse(201),
			inputErr:   nil,
			retries:    0,
			wantErr:    false,
			wantStatus: 201,
		},
		{
			name:       "404 Not Found passes through without error",
			resp:       newMockResponse(404),
			inputErr:   nil,
			retries:    0,
			wantErr:    false,
			wantStatus: 404,
		},
		{
			name:       "400 Bad Request passes through without error",
			resp:       newMockResponse(400),
			inputErr:   nil,
			retries:    0,
			wantErr:    false,
			wantStatus: 400,
		},
		{
			name:        "nil response returns nil resp and the error with the attempt count",
			resp:        nil,
			inputErr:    errors.New("connection refused"),
			retries:     2,
			wantErr:     true,
			errContains: "request failed after 2 attempts: connection refused",
			wantNilResp: true,
		},
		{
			name:        "nil response after one attempt returns the original error",
			resp:        nil,
			inputErr:    errors.New("x509: certificate signed by unknown authority"),
			retries:     1,
			wantErr:     true,
			errContains: "x509: certificate signed by unknown authority",
			wantNilResp: true,
		},
		{
			name:        "nil response drops the inner client's duplicate method and URL",
			resp:        nil,
			inputErr:    &url.Error{Op: "Get", URL: "https://example.com/test", Err: errors.New("connection refused")},
			retries:     7,
			wantErr:     true,
			errContains: "request failed after 7 attempts: connection refused",
			wantNilResp: true,
		},
		{
			name:        "nil response and nil error returns both nil",
			resp:        nil,
			inputErr:    nil,
			retries:     0,
			wantErr:     false,
			wantNilResp: true,
		},
		{
			name:        "429 with existing error returns nil resp and the error with the attempt count",
			resp:        newMockResponse(429),
			inputErr:    errors.New("upstream timeout"),
			retries:     5,
			wantErr:     true,
			errContains: "request failed after 5 attempts: upstream timeout",
			wantNilResp: true,
		},
		{
			name:        "500 status text includes the attempt count",
			resp:        newMockResponse(500),
			inputErr:    nil,
			retries:     7,
			wantErr:     false,
			wantStatus:  500,
			statusAfter: `Get "https://example.com/test": request failed after 7 attempts: 500 Internal Server Error`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotResp, gotErr := customErrorHandler(tt.resp, tt.inputErr, tt.retries)

			if tt.wantNilResp {
				if gotResp != nil {
					t.Errorf("expected nil response, got status %d", gotResp.StatusCode)
				}
			} else {
				if gotResp == nil {
					t.Fatal("expected non-nil response, got nil")
				}
				if gotResp.StatusCode != tt.wantStatus {
					t.Errorf("expected status %d, got %d", tt.wantStatus, gotResp.StatusCode)
				}
				if tt.statusAfter != "" && gotResp.Status != tt.statusAfter {
					t.Errorf("expected status text %q, got %q", tt.statusAfter, gotResp.Status)
				}
			}

			if tt.wantErr {
				if gotErr == nil {
					t.Fatal("expected error, got nil")
				}
				if !strings.Contains(gotErr.Error(), tt.errContains) {
					t.Errorf("expected error to contain %q, got %q", tt.errContains, gotErr.Error())
				}
			} else {
				if gotErr != nil {
					t.Errorf("expected no error, got %v", gotErr)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// customErrorHandler with a response and an error
// ---------------------------------------------------------------------------

// closeTracker is a response body that records whether it was closed.
type closeTracker struct {
	io.Reader
	closed bool
}

func (c *closeTracker) Close() error {
	c.closed = true
	return nil
}

func TestCustomErrorHandlerClosesAResponseThatComesWithAnError(t *testing.T) {
	// e.g. the operation's timeout ended the retries after a 429: net/http would drop the response unclosed.
	body := &closeTracker{Reader: strings.NewReader("")}
	resp := newMockResponse(429)
	resp.Body = body

	_, gotErr := customErrorHandler(resp, context.DeadlineExceeded, 5)
	if !errors.Is(gotErr, context.DeadlineExceeded) {
		t.Errorf("expected the error to wrap context.DeadlineExceeded, got %v", gotErr)
	}
	if !body.closed {
		t.Error("expected the response body to be closed")
	}
}

// ---------------------------------------------------------------------------
// additionalFields
// ---------------------------------------------------------------------------

func TestAdditionalFields(t *testing.T) {
	logger := retryClientLogger{ctx: context.Background()}

	tests := []struct {
		name          string
		keysAndValues []interface{}
		wantLen       int
		wantPairs     map[string]interface{}
	}{
		{
			name:          "empty list",
			keysAndValues: []interface{}{},
			wantLen:       0,
			wantPairs:     map[string]interface{}{},
		},
		{
			name:          "single pair",
			keysAndValues: []interface{}{"key1", "value1"},
			wantLen:       1,
			wantPairs:     map[string]interface{}{"key1": "value1"},
		},
		{
			name:          "multiple pairs",
			keysAndValues: []interface{}{"a", 1, "b", 2, "c", 3},
			wantLen:       3,
			wantPairs:     map[string]interface{}{"a": 1, "b": 2, "c": 3},
		},
		{
			name:          "odd number of elements drops trailing key",
			keysAndValues: []interface{}{"key1", "value1", "orphan"},
			wantLen:       1,
			wantPairs:     map[string]interface{}{"key1": "value1"},
		},
		{
			name:          "non-string key is converted via Sprint",
			keysAndValues: []interface{}{42, "numeric-key", true, "bool-key"},
			wantLen:       2,
			wantPairs:     map[string]interface{}{"42": "numeric-key", "true": "bool-key"},
		},
		{
			name:          "nil value is preserved",
			keysAndValues: []interface{}{"key", nil},
			wantLen:       1,
			wantPairs:     map[string]interface{}{"key": nil},
		},
		{
			name:          "single element (odd) produces empty map",
			keysAndValues: []interface{}{"lonely"},
			wantLen:       0,
			wantPairs:     map[string]interface{}{},
		},
		{
			name:          "duplicate keys - later value wins",
			keysAndValues: []interface{}{"key", "first", "key", "second"},
			wantLen:       1,
			wantPairs:     map[string]interface{}{"key": "second"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := logger.additionalFields(tt.keysAndValues)

			if len(got) != tt.wantLen {
				t.Errorf("expected map length %d, got %d", tt.wantLen, len(got))
			}
			for k, v := range tt.wantPairs {
				gotVal, ok := got[k]
				if !ok {
					t.Errorf("expected key %q to be present", k)
					continue
				}
				if fmt.Sprint(gotVal) != fmt.Sprint(v) {
					t.Errorf("key %q: expected %v, got %v", k, v, gotVal)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// WithMaxRetries
// ---------------------------------------------------------------------------

func TestWithMaxRetries(t *testing.T) {
	tests := []struct {
		name       string
		maxRetries int
	}{
		{name: "zero retries", maxRetries: 0},
		{name: "positive retries", maxRetries: 5},
		{name: "large retries", maxRetries: 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opt := WithMaxRetries(tt.maxRetries)
			factory := &RetryableClientFactory{}
			opt(factory)

			if factory.maxRetries == nil {
				t.Fatal("expected maxRetries to be set, got nil")
			}
			if *factory.maxRetries != tt.maxRetries {
				t.Errorf("expected maxRetries %d, got %d", tt.maxRetries, *factory.maxRetries)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// NewRetryableClientFactory
// ---------------------------------------------------------------------------

func TestNewRetryableClientFactory(t *testing.T) {
	t.Run("without options", func(t *testing.T) {
		ctx := context.Background()
		factory := NewRetryableClientFactory(ctx)

		if factory == nil {
			t.Fatal("expected non-nil factory")
		}
		if factory.ctx != ctx {
			t.Error("expected context to be set")
		}
		if factory.maxRetries != nil {
			t.Errorf("expected maxRetries to be nil, got %d", *factory.maxRetries)
		}
	})

	t.Run("with WithMaxRetries option", func(t *testing.T) {
		ctx := context.Background()
		factory := NewRetryableClientFactory(ctx, WithMaxRetries(10))

		if factory == nil {
			t.Fatal("expected non-nil factory")
		}
		if factory.ctx != ctx {
			t.Error("expected context to be set")
		}
		if factory.maxRetries == nil {
			t.Fatal("expected maxRetries to be set")
		}
		if *factory.maxRetries != 10 {
			t.Errorf("expected maxRetries 10, got %d", *factory.maxRetries)
		}
	})

	t.Run("last option wins for maxRetries", func(t *testing.T) {
		ctx := context.Background()
		factory := NewRetryableClientFactory(ctx, WithMaxRetries(3), WithMaxRetries(7))

		if factory.maxRetries == nil {
			t.Fatal("expected maxRetries to be set")
		}
		if *factory.maxRetries != 7 {
			t.Errorf("expected maxRetries 7 (last option wins), got %d", *factory.maxRetries)
		}
	})
}

func TestCreateRetryableClientReusesConnections(t *testing.T) {
	var newConns atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	for i := 0; i < 3; i++ {
		client := NewRetryableClientFactory(context.Background()).CreateRetryableClient()
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	if got := newConns.Load(); got != 1 {
		t.Errorf("expected the clients to share one connection, got %d", got)
	}
}

// ---------------------------------------------------------------------------
// customErrorHandler with POST method
// ---------------------------------------------------------------------------

func TestCustomErrorHandlerWithPostMethod(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://api.confluent.cloud/resource", nil)
	resp := &http.Response{
		StatusCode: 503,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}

	resp.Status = "503 Service Unavailable"
	gotResp, gotErr := customErrorHandler(resp, nil, 4)
	if gotErr != nil {
		t.Fatalf("expected no error, got %v", gotErr)
	}
	if gotResp != resp || gotResp.Status != `Post "https://api.confluent.cloud/resource": request failed after 4 attempts: 503 Service Unavailable` {
		t.Errorf("expected the response named with the method, URL and attempt count, got %q", gotResp.Status)
	}
}

// ---------------------------------------------------------------------------
// Edge case: status code 600 should not trigger 5xx handler
// ---------------------------------------------------------------------------

func TestCustomErrorHandlerStatusCode600(t *testing.T) {
	resp := newMockResponse(600)
	gotResp, gotErr := customErrorHandler(resp, nil, 0)

	if gotErr != nil {
		t.Errorf("expected no error for status 600, got %v", gotErr)
	}
	if gotResp == nil {
		t.Fatal("expected non-nil response")
	}
	if gotResp.StatusCode != 600 {
		t.Errorf("expected status 600, got %d", gotResp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Errors after the last retry, through the retryable client, the SDK and createDescriptiveError
// ---------------------------------------------------------------------------

// orgClientWithFastRetries is a helper Org API client on the provider's retryable client, against url, with millisecond waits.
func orgClientWithFastRetries(t *testing.T, url string, maxRetries int) *orgv2.APIClient {
	t.Helper()
	cfg := orgv2.NewConfiguration()
	cfg.Servers = orgv2.ServerConfigurations{{URL: url}}
	cfg.HTTPClient = NewRetryableClientFactory(context.Background(), WithMaxRetries(maxRetries)).CreateRetryableClient()
	retryClient := retryClientOf(t, "Org", cfg.HTTPClient)
	retryClient.RetryWaitMin, retryClient.RetryWaitMax = time.Millisecond, 2*time.Millisecond
	return orgv2.NewAPIClient(cfg)
}

// A 429 after the last retry shows the request, the attempt count, the status, the API's detail and the rate-limit
// hint, whether or not the caller passes the response to createDescriptiveError.
func TestRateLimitedErrorShowsTheStatusRetriesAndAPIDetail(t *testing.T) {
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"errors":[{"status":"429","detail":"Too many requests for this organization."}]}`)
	}))
	defer server.Close()

	// The org v2 SDK doesn't parse a 429 body into its error model, so the detail comes from the raw body.
	endpoint := server.URL + "/org/v2/environments/env-123"
	want := fmt.Sprintf("Get %q: request failed after 3 attempts: 429 Too Many Requests: Too many requests for this organization. ", endpoint) + rateLimitedErrorHint
	_, resp, err := orgClientWithFastRetries(t, server.URL, 2).EnvironmentsOrgV2Api.GetOrgV2Environment(context.Background(), "env-123").Execute()
	if got := createDescriptiveError(err, resp); got == nil || got.Error() != want {
		t.Errorf("with the response:\n  want: %s\n  got:  %v", want, got)
	}
	if got := atomic.LoadInt32(&requests); got != 3 {
		t.Errorf("expected 3 requests (2 retries), got %d", got)
	}
	_, _, err = orgClientWithFastRetries(t, server.URL, 2).EnvironmentsOrgV2Api.GetOrgV2Environment(context.Background(), "env-123").Execute()
	if got := createDescriptiveError(err); got == nil || got.Error() != want {
		t.Errorf("without the response:\n  want: %s\n  got:  %v", want, got)
	}
}

// A 503 after the last retry shows the request, the attempt count, the status and the API's detail.
func TestServerErrorShowsTheStatusRetriesAndAPIDetail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"errors":[{"status":"503","detail":"The service is temporarily unavailable."}]}`)
	}))
	defer server.Close()

	endpoint := server.URL + "/org/v2/environments/env-123"
	want := fmt.Sprintf("Get %q: request failed after 3 attempts: 503 Service Unavailable: The service is temporarily unavailable.", endpoint)
	_, resp, err := orgClientWithFastRetries(t, server.URL, 2).EnvironmentsOrgV2Api.GetOrgV2Environment(context.Background(), "env-123").Execute()
	if got := createDescriptiveError(err, resp); got == nil || got.Error() != want {
		t.Errorf("\n  want: %s\n  got:  %v", want, got)
	}
}

// A refused connection after the last retry shows the request once and the attempt count, and still wraps ECONNREFUSED.
func TestConnectionErrorShowsTheRetries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	endpoint := server.URL + "/org/v2/environments/env-123"
	serverURL := server.URL
	server.Close() // nothing listens on the port any more, so every attempt is refused

	_, _, err := orgClientWithFastRetries(t, serverURL, 2).EnvironmentsOrgV2Api.GetOrgV2Environment(context.Background(), "env-123").Execute()
	// The method and URL appear once, before the attempt count.
	wantPrefix := fmt.Sprintf("Get %q: request failed after 3 attempts: dial tcp ", endpoint)
	if err == nil || !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Errorf("want the error to start with %q, got %v", wantPrefix, err)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("expected the error to wrap ECONNREFUSED, got %v", err)
	}
}
