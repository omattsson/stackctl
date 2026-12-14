package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/omattsson/stackctl/cli/pkg/config"
	"github.com/omattsson/stackctl/cli/pkg/types"
)

const defaultTimeout = 30 * time.Second
const maxServerMessageLen = 256

const (
	pathDefinition      = "/api/v1/stack-definitions/%s"
	pathDefinitionChart = "/api/v1/stack-definitions/%s/charts/%s"
	pathTemplate        = "/api/v1/templates/%s"
	pathOverride        = "/api/v1/stack-instances/%s/overrides/%s"
	pathBranchOverride  = "/api/v1/stack-instances/%s/branches/%s"
	pathQuotaOverride   = "/api/v1/stack-instances/%s/quota-overrides"
	pathSharedValues    = "/api/v1/clusters/%s/shared-values"
	pathSharedValuesID  = "/api/v1/clusters/%s/shared-values/%s"
)

// Client is the HTTP client for the k8s-stack-manager API.
// TLS configuration (insecure mode) is handled by the caller setting
// HTTPClient.Transport before making requests.
type Client struct {
	BaseURL      string
	Token        string
	APIKey       string
	HTTPClient   *http.Client
	Debug        bool
	DebugWriter  io.Writer
	RetryBackoff []time.Duration
	Sleeper      func(time.Duration) // injectable for tests; defaults to time.Sleep

	// Tokens enables automatic renewal of a username/password login
	// session. When it is set and APIKey is empty, the client renews the
	// access token before it expires and after a 401 (see auth.go).
	Tokens TokenStore
	// WarnWriter receives session renewal warnings and server Warning headers;
	// nil means os.Stderr.
	WarnWriter io.Writer

	tokenMu sync.Mutex          // guards Token and unsaved
	warnMu  sync.Mutex          // guards warned
	warned  map[string]bool     // Warning header texts already written
	renewMu sync.Mutex          // serializes renewals inside one process
	unsaved *config.StoredToken // renewed session that could not be saved
}

// New creates a new API client.
func New(baseURL string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTPClient: &http.Client{
			Timeout: defaultTimeout,
		},
	}
}

// APIError represents an error response from the API.
type APIError struct {
	StatusCode int
	Message    string
	// Detail is the "message" field of a body that also has "error" (for
	// example the 409 of a name conflict). Message keeps "error".
	Detail string
	// Suggestions are the free names of a 409 name or namespace conflict.
	Suggestions []string
	retryAfter  time.Duration
}

func (e *APIError) Error() string {
	return e.UserFacingError()
}

// RetryAfter returns the Retry-After of the response (0 when not set).
func (e *APIError) RetryAfter() time.Duration {
	return e.retryAfter
}

// UserFacingError returns a user-friendly error message based on the status code.
// When the server provides a message, it is appended for context.
func (e *APIError) UserFacingError() string {
	switch e.StatusCode {
	case http.StatusUnauthorized:
		return e.withServerMsg("Not authenticated. Run 'stackctl login' first.")
	case http.StatusForbidden:
		return e.withServerMsg("Permission denied.")
	case http.StatusNotFound:
		msg := sanitizeServerMessage(e.Message)
		if msg == "" {
			msg = "unknown resource"
		}
		return fmt.Sprintf("Resource not found: %s", msg)
	case http.StatusConflict:
		msg := sanitizeServerMessage(e.Detail)
		if msg == "" {
			msg = sanitizeServerMessage(e.Message)
		}
		if msg == "" {
			msg = "unknown conflict"
		}
		if names := sanitizeSuggestions(e.Suggestions); len(names) > 0 {
			msg += ". Free names: " + strings.Join(names, ", ")
		}
		return fmt.Sprintf("Conflict: %s", msg)
	case http.StatusTooManyRequests:
		return e.withServerMsg("Rate limited. Try again later.")
	default:
		if e.StatusCode >= 500 {
			return e.withServerMsg("Server error. Check backend logs.")
		}
		return e.Message
	}
}

// maxSuggestions is the number of name suggestions that a 409 message shows.
const maxSuggestions = 5

// sanitizeSuggestions returns the first maxSuggestions non-empty
// suggestions, sanitized like server messages.
func sanitizeSuggestions(in []string) []string {
	var out []string
	for _, s := range in {
		if len(out) == maxSuggestions {
			break
		}
		if t := sanitizeServerMessage(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// SanitizeServerText cleans up a server text (for example the warning of a
// response body) for safe display on a terminal, like server error messages.
func SanitizeServerText(msg string) string {
	return sanitizeServerMessage(msg)
}

// SanitizeLogText makes multi-line log text from a server or a webhook
// safe for a terminal. It keeps line feeds and tabs, removes carriage
// returns and bidi controls, and replaces other control characters (C0,
// DEL, C1, for example ESC) with a space. It does not trim or shorten.
func SanitizeLogText(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r' || isBidiControl(r):
		case unicode.IsControl(r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sanitizeServerMessage cleans up a server error message for safe display.
// It trims whitespace, replaces control characters, collapses runs of
// whitespace, and truncates to maxServerMessageLen runes (with "..." appended
// if truncated).
func sanitizeServerMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}

	var b strings.Builder
	b.Grow(len(msg))
	for _, r := range msg {
		switch {
		case isBidiControl(r):
			// Dropped: bidi controls can reorder the text on the terminal.
		case unicode.IsControl(r): // C0, DEL and C1
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	clean := strings.Join(strings.Fields(b.String()), " ")

	runes := []rune(clean)
	if len(runes) > maxServerMessageLen {
		clean = string(runes[:maxServerMessageLen]) + "..."
	}
	return clean
}

// isBidiControl reports whether r is a bidirectional formatting character
// (ALM, LRM, RLM, LRE..RLO, LRI..PDI).
func isBidiControl(r rune) bool {
	return r == '\u061C' || r == '\u200E' || r == '\u200F' ||
		(r >= '\u202A' && r <= '\u202E') ||
		(r >= '\u2066' && r <= '\u2069')
}

// withServerMsg appends the server message (if non-empty) to a user-facing guidance string.
func (e *APIError) withServerMsg(guidance string) string {
	if msg := sanitizeServerMessage(e.Message); msg != "" {
		return guidance + " (server: " + msg + ")"
	}
	return guidance
}

// resolveURL combines the base URL and path. We avoid url.JoinPath because
// it escapes query strings. Instead, parse and resolve properly.
func (c *Client) resolveURL(path string) (string, error) {
	base, err := url.Parse(c.BaseURL)
	if err != nil {
		return "", fmt.Errorf("parsing base URL: %w", err)
	}
	ref, err := url.Parse(path)
	if err != nil {
		return "", fmt.Errorf("parsing path: %w", err)
	}
	return base.ResolveReference(ref).String(), nil
}

// send executes one HTTP request with auth headers and error handling. It
// does not renew the session; do (auth.go) wraps it with renewal.
func (c *Client) send(method, path string, body interface{}) (*http.Response, error) {
	u, err := c.resolveURL(path)
	if err != nil {
		return nil, err
	}

	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshaling request body: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}

	req, err := http.NewRequest(method, u, reqBody)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	setUserAgent(req.Header)

	// API key takes precedence over JWT token
	if c.APIKey != "" {
		req.Header.Set("X-API-Key", c.APIKey)
	} else if token := c.currentToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	if c.Debug && c.DebugWriter != nil {
		fmt.Fprintf(c.DebugWriter, "→ %s %s\n", method, u)
		for _, h := range []string{"Authorization", "X-API-Key", "Content-Type"} {
			if v := req.Header.Get(h); v != "" {
				fmt.Fprintf(c.DebugWriter, "  %s: %s\n", h, maskCredential(h, v))
			}
		}
	}

	start := time.Now()
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		if c.Debug && c.DebugWriter != nil {
			fmt.Fprintf(c.DebugWriter, "✗ %s (%s)\n", err, time.Since(start).Truncate(time.Millisecond))
		}
		return nil, fmt.Errorf("making request: %w", err)
	}

	if c.Debug && c.DebugWriter != nil {
		fmt.Fprintf(c.DebugWriter, "← %d %s (%s)\n", resp.StatusCode, http.StatusText(resp.StatusCode), time.Since(start).Truncate(time.Millisecond))
	}

	c.warnHeaders(resp.Header)

	if resp.StatusCode >= 400 {
		return nil, decodeAPIError(resp)
	}

	return resp, nil
}

// maxWarned is the number of Warning texts warnHeaders remembers. After
// that, new texts are still written but no longer deduplicated.
const maxWarned = 64

// warnHeaders writes each warning of the Warning response headers (RFC 9111,
// for example a deprecation notice) to WarnWriter as "Warning: <text>". The
// same text is written once per client, so retries do not repeat it. The
// write happens under warnMu, so lines of concurrent requests do not mix.
func (c *Client) warnHeaders(h http.Header) {
	for _, v := range h.Values("Warning") {
		for _, text := range warningTexts(v) {
			c.warnOnce(text)
		}
	}
}

func (c *Client) warnOnce(text string) {
	c.warnMu.Lock()
	defer c.warnMu.Unlock()
	if c.warned[text] {
		return
	}
	if c.warned == nil {
		c.warned = make(map[string]bool)
	}
	if len(c.warned) < maxWarned {
		c.warned[text] = true
	}
	c.warnf("Warning: %s\n", text)
}

// warningTexts returns the warn-texts of a Warning header value. The value
// is a comma-separated list of warn-code SP warn-agent SP quoted-string
// [SP warn-date]; a quoted string right after another one is a warn-date
// and is skipped. Quotes and escapes are removed and each text is sanitized
// like a server error message. A value without a quoted string is returned
// as one text.
func warningTexts(value string) []string {
	var texts []string
	afterQuoted := false // the previous token was a quoted string
	sawQuoted := false
	for i := 0; i < len(value); {
		switch value[i] {
		case '"':
			var b []byte
			escaped := false
			j := i + 1
			for ; j < len(value); j++ {
				ch := value[j]
				if escaped {
					b = append(b, ch)
					escaped = false
				} else if ch == '\\' {
					escaped = true
				} else if ch == '"' {
					break
				} else {
					b = append(b, ch)
				}
			}
			if !afterQuoted {
				if t := sanitizeServerMessage(string(b)); t != "" {
					texts = append(texts, t)
				}
			}
			sawQuoted = true
			afterQuoted = true
			i = j + 1
		case ' ', '\t':
			i++
		case ',':
			afterQuoted = false
			i++
		default:
			afterQuoted = false
			i++
		}
	}
	if !sawQuoted {
		if t := sanitizeServerMessage(value); t != "" {
			texts = append(texts, t)
		}
	}
	return texts
}

// decodeAPIError reads an error response, closes its body and returns the
// matching *APIError.
func decodeAPIError(resp *http.Response) *APIError {
	defer resp.Body.Close()
	apiErr := &APIError{StatusCode: resp.StatusCode}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		apiErr.retryAfter = parseRetryAfter(ra)
	}
	// Most endpoints return {"error": "..."}, but a few (notably
	// POST /api/v1/clusters/:id/test on 502) return
	// {"status": "...", "message": "..."} instead. Decode both
	// shapes so the backend-provided message surfaces in the
	// user-facing APIError.
	// A 409 name or namespace conflict has both fields and suggestions
	// (NamespaceConflictResponse): "error" stays in Message, "message"
	// goes to Detail.
	var errResp struct {
		Error       string   `json:"error"`
		Message     string   `json:"message"`
		Suggestions []string `json:"suggestions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
		apiErr.Message = http.StatusText(resp.StatusCode)
		return apiErr
	}
	apiErr.Suggestions = errResp.Suggestions
	switch {
	case errResp.Error != "":
		apiErr.Message = errResp.Error
		apiErr.Detail = errResp.Message
	case errResp.Message != "":
		apiErr.Message = errResp.Message
	default:
		// Decoded successfully but both fields empty — fall back to the
		// status text so the user-facing rendering still has *some*
		// context rather than just "Server error.".
		apiErr.Message = http.StatusText(resp.StatusCode)
	}
	return apiErr
}

var retryableStatuses = map[int]bool{
	http.StatusTooManyRequests:    true,
	http.StatusBadGateway:         true,
	http.StatusServiceUnavailable: true,
	http.StatusGatewayTimeout:     true,
}

var idempotentMethods = map[string]bool{
	http.MethodGet:    true,
	http.MethodPut:    true,
	http.MethodDelete: true,
	http.MethodHead:   true,
}

const maxRetryAfter = 30 * time.Second

var defaultRetryBackoff = []time.Duration{time.Second, 3 * time.Second}

// doWithRetry wraps do with retry logic for transient failures on idempotent methods.
func (c *Client) doWithRetry(method, path string, body interface{}) (*http.Response, error) {
	if !idempotentMethods[method] {
		return c.do(method, path, body)
	}

	backoff := c.RetryBackoff
	if backoff == nil {
		backoff = defaultRetryBackoff
	}
	var lastErr error

	for attempt := 0; attempt <= len(backoff); attempt++ {
		resp, err := c.do(method, path, body)
		if err == nil {
			return resp, nil
		}

		apiErr, ok := err.(*APIError)
		if !ok || !retryableStatuses[apiErr.StatusCode] {
			return nil, err
		}
		lastErr = err

		if attempt < len(backoff) {
			wait := backoff[attempt]
			if apiErr.StatusCode == http.StatusTooManyRequests {
				if ra := apiErr.retryAfter; ra > 0 {
					if ra > maxRetryAfter {
						ra = maxRetryAfter
					}
					wait = ra
				}
			}
			if c.Debug && c.DebugWriter != nil {
				fmt.Fprintf(c.DebugWriter, "↻ retrying in %s (attempt %d/%d)\n", wait, attempt+1, len(backoff))
			}
			c.sleep(wait)
		}
	}
	return nil, lastErr
}

// doJSON executes a request and decodes the JSON response into v.
func (c *Client) doJSON(method, path string, body interface{}, v interface{}) error {
	resp, err := c.doWithRetry(method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if v != nil {
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			// Treat empty body as success only for 204 No Content
			if err == io.EOF && resp.StatusCode == http.StatusNoContent {
				return nil
			}
			if err == io.EOF {
				return fmt.Errorf("unexpected empty response body (status %d)", resp.StatusCode)
			}
			return fmt.Errorf("decoding response: %w", err)
		}
	}
	return nil
}

// Get performs a GET request and decodes the response.
func (c *Client) Get(path string, v interface{}) error {
	return c.doJSON(http.MethodGet, path, nil, v)
}

// Post performs a POST request and decodes the response.
func (c *Client) Post(path string, body interface{}, v interface{}) error {
	return c.doJSON(http.MethodPost, path, body, v)
}

// Put performs a PUT request and decodes the response.
func (c *Client) Put(path string, body interface{}, v interface{}) error {
	return c.doJSON(http.MethodPut, path, body, v)
}

func (c *Client) sleep(d time.Duration) {
	if c.Sleeper != nil {
		c.Sleeper(d)
		return
	}
	time.Sleep(d)
}

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if secs, err := strconv.Atoi(value); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func maskCredential(header, value string) string {
	switch strings.ToLower(header) {
	case "authorization":
		if i := strings.IndexByte(value, ' '); i > 0 {
			return value[:i] + " ***"
		}
		return "***"
	case "x-api-key":
		if len(value) > 4 {
			return "***" + value[len(value)-4:]
		}
		return "***"
	default:
		return value
	}
}

// Delete performs a DELETE request.
func (c *Client) Delete(path string) error {
	resp, err := c.doWithRetry(http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// GetWithQuery performs a GET request with query parameters.
func (c *Client) GetWithQuery(path string, params map[string]string, v interface{}) error {
	if len(params) > 0 {
		q := url.Values{}
		for k, v := range params {
			if v != "" {
				q.Set(k, v)
			}
		}
		if encoded := q.Encode(); encoded != "" {
			path = path + "?" + encoded
		}
	}
	return c.Get(path, v)
}

// Login authenticates with the given credentials. On success, c.Token is set
// to the returned JWT for subsequent requests.
func (c *Client) Login(username, password string) (*types.LoginResponse, error) {
	var resp types.LoginResponse
	err := c.Post("/api/v1/auth/login", types.LoginRequest{
		Username: username,
		Password: password,
	}, &resp)
	if err != nil {
		return nil, err
	}
	c.Token = resp.Token
	return &resp, nil
}

// Whoami returns the current authenticated user.
func (c *Client) Whoami() (*types.User, error) {
	var user types.User
	err := c.Get("/api/v1/auth/me", &user)
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// GetOIDCConfig fetches the OIDC configuration from the server.
func (c *Client) GetOIDCConfig() (*types.OIDCConfig, error) {
	var cfg types.OIDCConfig
	if err := c.Get("/api/v1/auth/oidc/config", &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// CLIAuth initiates a CLI SSO authentication session.
func (c *Client) CLIAuth() (*types.CLIAuthResponse, error) {
	var resp types.CLIAuthResponse
	if err := c.Post("/api/v1/auth/oidc/cli-auth", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CLIToken polls for CLI SSO authentication completion.
func (c *Client) CLIToken(sessionID string) (*types.CLITokenResponse, error) {
	var resp types.CLITokenResponse
	if err := c.Post("/api/v1/auth/oidc/cli-token", types.CLITokenRequest{SessionID: sessionID}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListStacks returns a paginated list of stack instances, filtered by query params.
func (c *Client) ListStacks(params map[string]string) (*types.ListResponse[types.StackInstance], error) {
	var resp types.ListResponse[types.StackInstance]
	err := c.GetWithQuery("/api/v1/stack-instances", params, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// pathChannels is the base path of the notification channel routes
// (devops or admin).
const pathChannels = "/api/v1/admin/notification-channels"

// ListNotificationChannels returns all notification channels with their
// subscription counts.
func (c *Client) ListNotificationChannels() ([]types.NotificationChannel, error) {
	var channels []types.NotificationChannel
	if err := c.Get(pathChannels, &channels); err != nil {
		return nil, err
	}
	return channels, nil
}

// GetNotificationChannel returns one notification channel.
func (c *Client) GetNotificationChannel(id string) (*types.NotificationChannel, error) {
	var ch types.NotificationChannel
	if err := c.Get(pathChannels+"/"+url.PathEscape(id), &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

// CreateNotificationChannel creates a notification channel.
func (c *Client) CreateNotificationChannel(req *types.CreateNotificationChannelRequest) (*types.NotificationChannel, error) {
	var ch types.NotificationChannel
	if err := c.Post(pathChannels, req, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

// UpdateNotificationChannel changes the fields of req on a channel.
func (c *Client) UpdateNotificationChannel(id string, req *types.UpdateNotificationChannelRequest) (*types.NotificationChannel, error) {
	var ch types.NotificationChannel
	if err := c.Put(pathChannels+"/"+url.PathEscape(id), req, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

// DeleteNotificationChannel deletes a channel and its subscriptions.
func (c *Client) DeleteNotificationChannel(id string) error {
	return c.Delete(pathChannels + "/" + url.PathEscape(id))
}

// ListChannelEventTypes returns the event types that a channel can
// subscribe to.
func (c *Client) ListChannelEventTypes() ([]string, error) {
	var resp struct {
		EventTypes []string `json:"event_types"`
	}
	if err := c.Get(pathChannels+"/event-types", &resp); err != nil {
		return nil, err
	}
	return resp.EventTypes, nil
}

// GetChannelSubscriptions returns the event types of a channel.
func (c *Client) GetChannelSubscriptions(id string) ([]string, error) {
	var resp struct {
		EventTypes []string `json:"event_types"`
	}
	if err := c.Get(pathChannels+"/"+url.PathEscape(id)+"/subscriptions", &resp); err != nil {
		return nil, err
	}
	return resp.EventTypes, nil
}

// SetChannelSubscriptions replaces the event types of a channel and returns
// the stored list.
func (c *Client) SetChannelSubscriptions(id string, eventTypes []string) ([]string, error) {
	if eventTypes == nil {
		eventTypes = []string{}
	}
	var resp struct {
		EventTypes []string `json:"event_types"`
	}
	if err := c.Put(pathChannels+"/"+url.PathEscape(id)+"/subscriptions", map[string][]string{"event_types": eventTypes}, &resp); err != nil {
		return nil, err
	}
	return resp.EventTypes, nil
}

// TestNotificationChannel sends a test event to the webhook of a channel
// (one attempt).
func (c *Client) TestNotificationChannel(id string) (*types.ChannelTestResult, error) {
	var res types.ChannelTestResult
	if err := c.Post(pathChannels+"/"+url.PathEscape(id)+"/test", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ListChannelDeliveryLogs returns one page of the delivery log of a
// channel, newest first.
func (c *Client) ListChannelDeliveryLogs(id string, limit, offset int) (*types.ChannelDeliveryLogs, error) {
	var page types.ChannelDeliveryLogs
	params := map[string]string{"limit": strconv.Itoa(limit), "offset": strconv.Itoa(offset)}
	if err := c.GetWithQuery(pathChannels+"/"+url.PathEscape(id)+"/delivery-logs", params, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// ListStackActions returns the custom actions that can run on a stack
// instance (GET /api/v1/stack-instances/:id/actions).
func (c *Client) ListStackActions(id string) (*types.ActionList, error) {
	var list types.ActionList
	if err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s/actions", id), &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// RunStackAction runs a custom action on a stack instance. The server
// checks the declared parameters. A 200 answer can carry a subscriber error
// (ActionResult.StatusCode >= 400).
func (c *Client) RunStackAction(id, name string, params map[string]any) (*types.ActionResult, error) {
	body := map[string]any{}
	if len(params) > 0 {
		body["parameters"] = params
	}
	var res types.ActionResult
	if err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/actions/%s", id, url.PathEscape(name)), body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// GetActionJobLog returns the job log of an action from offset (GET
// /api/v1/stack-instances/:id/actions/:name/jobs/:job_id/log).
func (c *Client) GetActionJobLog(id, name, jobID string, offset int64) (*types.ActionJobLog, error) {
	var chunk types.ActionJobLog
	path := fmt.Sprintf("/api/v1/stack-instances/%s/actions/%s/jobs/%s/log", id, url.PathEscape(name), url.PathEscape(jobID))
	if err := c.GetWithQuery(path, map[string]string{"offset": strconv.FormatInt(offset, 10)}, &chunk); err != nil {
		return nil, err
	}
	return &chunk, nil
}

// FollowStack makes the caller follow a stack instance (idempotent).
func (c *Client) FollowStack(id string) (*types.FollowState, error) {
	var state types.FollowState
	if err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/follow", id), nil, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

// UnfollowStack stops the caller from following a stack instance
// (idempotent).
func (c *Client) UnfollowStack(id string) (*types.FollowState, error) {
	var state types.FollowState
	if err := c.doJSON(http.MethodDelete, fmt.Sprintf("/api/v1/stack-instances/%s/follow", id), nil, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

// GetDeployPreview returns the merged values that the next deploy of a
// stack instance uses, for each chart, without a deploy.
func (c *Client) GetDeployPreview(id string) (*types.DeployPreview, error) {
	var preview types.DeployPreview
	if err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s/deploy-preview", id), &preview); err != nil {
		return nil, err
	}
	return &preview, nil
}

// GetStackPods returns the live pod status of a stack namespace, with the
// namespace events (GET /api/v1/stack-instances/:id/pods). Unlike
// GetStackStatus, the server reads the cluster directly. execHints sends
// ?exec_hints=true: a server that checks exec for the caller (v0.15.0 or
// later) then adds the exec fields (InstanceStatus.ExecHints,
// ChartStatus.ExecContainers); it costs extra cluster reads.
func (c *Client) GetStackPods(id string, execHints bool) (*types.InstanceStatus, error) {
	var status types.InstanceStatus
	var query map[string]string
	if execHints {
		query = map[string]string{"exec_hints": "true"}
	}
	if err := c.GetWithQuery(fmt.Sprintf("/api/v1/stack-instances/%s/pods", id), query, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// ListRecentStacks returns the 5 most recently updated stack instances of
// the caller (GET /api/v1/stack-instances/recent).
func (c *Client) ListRecentStacks() ([]types.StackInstance, error) {
	var instances []types.StackInstance
	if err := c.Get("/api/v1/stack-instances/recent", &instances); err != nil {
		return nil, err
	}
	return instances, nil
}

// GetStack returns a single stack instance by ID.
func (c *Client) GetStack(id string) (*types.StackInstance, error) {
	var instance types.StackInstance
	err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s", id), &instance)
	if err != nil {
		return nil, err
	}
	return &instance, nil
}

// CreateStack creates a new stack instance.
func (c *Client) CreateStack(req *types.CreateStackRequest) (*types.StackInstance, error) {
	var created types.StackInstance
	err := c.Post("/api/v1/stack-instances", req, &created)
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// DeleteStack deletes a stack instance by ID.
func (c *Client) DeleteStack(id string) error {
	return c.Delete(fmt.Sprintf("/api/v1/stack-instances/%s", id))
}

// DeployStack triggers a deployment for a stack instance.
func (c *Client) DeployStack(id string) (*types.DeployResponse, error) {
	var resp types.DeployResponse
	err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/deploy", id), nil, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// StopStack triggers a stop for a stack instance.
func (c *Client) StopStack(id string) (*types.DeployResponse, error) {
	var resp types.DeployResponse
	err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/stop", id), nil, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// CleanStack triggers an undeploy and namespace removal for a stack instance.
func (c *Client) CleanStack(id string) (*types.DeployResponse, error) {
	var resp types.DeployResponse
	err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/clean", id), nil, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetStackStatus returns the current status and pod states for a stack instance.
func (c *Client) GetStackStatus(id string) (*types.InstanceStatus, error) {
	var status types.InstanceStatus
	err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s/status", id), &status)
	if err != nil {
		return nil, err
	}
	return &status, nil
}

// GetStackLogs returns the latest deployment log for a stack instance.
func (c *Client) GetStackLogs(id string) (*types.DeploymentLog, error) {
	var result types.DeploymentLogResult
	err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s/deploy-log", id), &result)
	if err != nil {
		return nil, err
	}
	if len(result.Data) == 0 {
		return nil, fmt.Errorf("no deployment logs found for instance %s", id)
	}
	return &result.Data[0], nil
}

// GetDeploymentHistory returns paginated deployment history for a stack instance.
func (c *Client) GetDeploymentHistory(id string, params map[string]string) (*types.DeploymentLogResult, error) {
	var result types.DeploymentLogResult
	err := c.GetWithQuery(fmt.Sprintf("/api/v1/stack-instances/%s/deploy-log", id), params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// RollbackStack triggers a rollback for a stack instance.
func (c *Client) RollbackStack(id string, req *types.RollbackRequest) (*types.RollbackResponse, error) {
	var resp types.RollbackResponse
	err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/rollback", id), req, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetDeployLogValues returns the values snapshot for a specific deployment log entry.
func (c *Client) GetDeployLogValues(instanceID, logID string) (*types.DeployLogValuesResponse, error) {
	var resp types.DeployLogValuesResponse
	err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s/deploy-log/%s/values", instanceID, logID), &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// CloneStack clones a stack instance and returns the new instance.
func (c *Client) CloneStack(id string) (*types.StackInstance, error) {
	return c.CloneStackWith(id, nil)
}

// CloneStackWith clones a stack instance with the TTL or the fixed stop
// time of req. A nil req sends no body (the server defaults).
func (c *Client) CloneStackWith(id string, req *types.CloneStackRequest) (*types.StackInstance, error) {
	var body interface{}
	if req != nil {
		body = req
	}
	var instance types.StackInstance
	err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/clone", id), body, &instance)
	if err != nil {
		return nil, err
	}
	return &instance, nil
}

// UpdateStack changes the name, the branch, the TTL or the fixed stop time
// of a stack instance (PUT /api/v1/stack-instances/:id, a partial update).
func (c *Client) UpdateStack(id string, req *types.UpdateStackRequest) (*types.StackInstance, error) {
	var instance types.StackInstance
	err := c.Put(fmt.Sprintf("/api/v1/stack-instances/%s", id), req, &instance)
	if err != nil {
		return nil, err
	}
	return &instance, nil
}

// ExtendStack adds minutes to the expiry of a stack instance. The backend
// adds the minutes to the current expires_at (or to now when the stack has
// expired), never makes the expiry earlier and never changes ttl_minutes.
func (c *Client) ExtendStack(id string, minutes int) (*types.StackInstance, error) {
	return c.postExtend(id, map[string]int{"minutes": minutes})
}

// ResetStackTTL sets the TTL of a stack instance to ttlMinutes and the
// expiry to now + ttlMinutes with the deprecated ttl_minutes body of the
// extend endpoint. The new expiry can be earlier than the current one. The
// server answers with a Warning header (see warnHeaders).
func (c *Client) ResetStackTTL(id string, ttlMinutes int) (*types.StackInstance, error) {
	return c.postExtend(id, map[string]int{"ttl_minutes": ttlMinutes})
}

// ExtendStackUntil sets the expiry of a stack instance to until (the
// "until" body, k8s-stack-manager v0.12.0 or later). until must be after
// the current expiry and at most now plus the TTL limit of the server.
func (c *Client) ExtendStackUntil(id string, until time.Time) (*types.StackInstance, error) {
	var instance types.StackInstance
	body := map[string]string{"until": until.UTC().Format(time.RFC3339)}
	err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/extend", id), body, &instance)
	if err != nil {
		return nil, err
	}
	return &instance, nil
}

func (c *Client) postExtend(id string, body map[string]int) (*types.StackInstance, error) {
	var instance types.StackInstance
	err := c.Post(fmt.Sprintf("/api/v1/stack-instances/%s/extend", id), body, &instance)
	if err != nil {
		return nil, err
	}
	return &instance, nil
}

// ListTemplates returns a paginated list of stack templates, filtered by query params.
func (c *Client) ListTemplates(params map[string]string) (*types.ListResponse[types.StackTemplate], error) {
	var resp types.ListResponse[types.StackTemplate]
	err := c.GetWithQuery("/api/v1/templates", params, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetTemplate returns a single stack template by ID.
func (c *Client) GetTemplate(id string) (*types.StackTemplate, error) {
	var tmpl types.StackTemplate
	err := c.Get(fmt.Sprintf("/api/v1/templates/%s", id), &tmpl)
	if err != nil {
		return nil, err
	}
	return &tmpl, nil
}

// InstantiateTemplate creates a new stack definition from a template.
func (c *Client) InstantiateTemplate(id string, req *types.InstantiateTemplateRequest) (*types.StackDefinition, error) {
	var def types.StackDefinition
	err := c.Post(fmt.Sprintf("/api/v1/templates/%s/instantiate", id), req, &def)
	if err != nil {
		return nil, err
	}
	return &def, nil
}

// QuickDeployTemplate creates and deploys a stack instance from a template in one step.
// The server answers {"instance": {...}, "definition": {...}, "log_id": "..."};
// a body without "instance" is read as the instance itself.
func (c *Client) QuickDeployTemplate(id string, req *types.QuickDeployRequest) (*types.StackInstance, error) {
	instance, _, err := c.QuickDeployTemplateLog(id, req)
	return instance, err
}

// QuickDeployTemplateLog is QuickDeployTemplate that also returns the
// log_id of the response: "" when the server created the stack but did not
// start its deploy, nil when the response has no log_id (an older server
// that sends only the instance).
func (c *Client) QuickDeployTemplateLog(id string, req *types.QuickDeployRequest) (*types.StackInstance, *string, error) {
	var raw json.RawMessage
	err := c.Post(fmt.Sprintf("/api/v1/templates/%s/quick-deploy", id), req, &raw)
	if err != nil {
		return nil, nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, fmt.Errorf("decoding quick-deploy response: %w", err)
	}
	if inst, ok := fields["instance"]; ok {
		var instance *types.StackInstance
		if err := json.Unmarshal(inst, &instance); err != nil {
			return nil, nil, fmt.Errorf("decoding quick-deploy response: %w", err)
		}
		if instance == nil {
			return nil, nil, fmt.Errorf("decoding quick-deploy response: the instance is null")
		}
		var logID *string
		if rawLog, ok := fields["log_id"]; ok {
			if err := json.Unmarshal(rawLog, &logID); err != nil {
				return nil, nil, fmt.Errorf("decoding quick-deploy response: %w", err)
			}
		}
		return instance, logID, nil
	}
	var instance types.StackInstance
	if err := json.Unmarshal(raw, &instance); err != nil {
		return nil, nil, fmt.Errorf("decoding quick-deploy response: %w", err)
	}
	return &instance, nil, nil
}

// GetUIConfig returns the public UI config of the server (GET
// /api/v1/ui-config): the default TTL and the TTL limit.
func (c *Client) GetUIConfig() (*types.UIConfig, error) {
	var cfg types.UIConfig
	if err := c.Get("/api/v1/ui-config", &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Ping calls the public GET /api/v1/ping.
func (c *Client) Ping() error {
	var resp struct {
		Message string `json:"message"`
	}
	return c.Get("/api/v1/ping", &resp)
}

// DeleteTemplate deletes a stack template by ID.
func (c *Client) DeleteTemplate(id string) error {
	return c.Delete(fmt.Sprintf(pathTemplate, id))
}

// CreateTemplate creates a new stack template.
func (c *Client) CreateTemplate(req *types.CreateTemplateRequest) (*types.StackTemplate, error) {
	var tmpl types.StackTemplate
	err := c.Post("/api/v1/templates", req, &tmpl)
	if err != nil {
		return nil, err
	}
	return &tmpl, nil
}

// UpdateTemplate updates an existing stack template by ID.
func (c *Client) UpdateTemplate(id string, req *types.UpdateTemplateRequest) (*types.StackTemplate, error) {
	var tmpl types.StackTemplate
	err := c.Put(fmt.Sprintf(pathTemplate, id), req, &tmpl)
	if err != nil {
		return nil, err
	}
	return &tmpl, nil
}

// PatchTemplate changes only the template fields that req sets
// (k8s-stack-manager v0.6.0+). Older servers replace every field with the
// request values, so use UpdateTemplate with the full record for them.
func (c *Client) PatchTemplate(id string, req *types.PatchTemplateRequest) (*types.StackTemplate, error) {
	var tmpl types.StackTemplate
	err := c.Put(fmt.Sprintf(pathTemplate, id), req, &tmpl)
	if err != nil {
		return nil, err
	}
	return &tmpl, nil
}

// CloneTemplate clones a stack template by ID.
func (c *Client) CloneTemplate(id string, req *types.CloneTemplateRequest) (*types.StackTemplate, error) {
	var tmpl types.StackTemplate
	err := c.Post(fmt.Sprintf(pathTemplate+"/clone", id), req, &tmpl)
	if err != nil {
		return nil, err
	}
	return &tmpl, nil
}

// PublishTemplate publishes a stack template by ID.
func (c *Client) PublishTemplate(id string) (*types.StackTemplate, error) {
	var tmpl types.StackTemplate
	err := c.Post(fmt.Sprintf(pathTemplate+"/publish", id), nil, &tmpl)
	if err != nil {
		return nil, err
	}
	return &tmpl, nil
}

// PublishTemplateRelease publishes the working copy of a template as a new
// release (k8s-stack-manager v0.6.0+). req may be nil: the body is then empty
// and the server uses the version of the working copy. The response tells
// which version users now get and whether a new version was created. Older
// servers ignore the body and return only the template.
func (c *Client) PublishTemplateRelease(id string, req *types.PublishTemplateRequest) (*types.PublishTemplateResponse, error) {
	var resp types.PublishTemplateResponse
	var body interface{}
	if req != nil {
		body = req
	}
	err := c.Post(fmt.Sprintf(pathTemplate+"/publish", id), body, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// UnpublishTemplate unpublishes a stack template by ID.
func (c *Client) UnpublishTemplate(id string) (*types.StackTemplate, error) {
	var tmpl types.StackTemplate
	err := c.Post(fmt.Sprintf(pathTemplate+"/unpublish", id), nil, &tmpl)
	if err != nil {
		return nil, err
	}
	return &tmpl, nil
}

// ListTemplateVersions returns all version snapshots for a template.
func (c *Client) ListTemplateVersions(templateID string) ([]types.TemplateVersion, error) {
	var versions []types.TemplateVersion
	err := c.Get(fmt.Sprintf("/api/v1/templates/%s/versions", templateID), &versions)
	if err != nil {
		return nil, err
	}
	return versions, nil
}

// GetTemplateVersion returns a specific version snapshot for a template.
func (c *Client) GetTemplateVersion(templateID, versionID string) (*types.TemplateVersionDetail, error) {
	var v types.TemplateVersionDetail
	err := c.Get(fmt.Sprintf("/api/v1/templates/%s/versions/%s", templateID, versionID), &v)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// DiffTemplateVersions compares two template version snapshots.
func (c *Client) DiffTemplateVersions(templateID, leftID, rightID string) (*types.TemplateVersionDiff, error) {
	var diff types.TemplateVersionDiff
	err := c.GetWithQuery(
		fmt.Sprintf("/api/v1/templates/%s/versions/diff", templateID),
		map[string]string{"left": leftID, "right": rightID},
		&diff,
	)
	if err != nil {
		return nil, err
	}
	return &diff, nil
}

// ListOrphanedNamespaces returns the stack-* namespaces that have no matching
// stack instance (GET /api/v1/admin/orphaned-namespaces, admin only). With
// details the server adds Helm releases and resource counts (slower).
func (c *Client) ListOrphanedNamespaces(details bool) ([]types.OrphanedNamespace, error) {
	var ns []types.OrphanedNamespace
	path := "/api/v1/admin/orphaned-namespaces"
	if details {
		path += "?details=true"
	}
	err := c.Get(path, &ns)
	if err != nil {
		return nil, err
	}
	return ns, nil
}

// DeleteOrphanedNamespace uninstalls the Helm releases of an orphaned
// namespace and deletes it (DELETE /api/v1/admin/orphaned-namespaces/:ns).
// confirm is sent as ?confirm=<value> when not empty; the server requires
// the full namespace name for a namespace without the managed-by label and
// returns 409 without it.
func (c *Client) DeleteOrphanedNamespace(namespace, confirm string) error {
	path := "/api/v1/admin/orphaned-namespaces/" + url.PathEscape(namespace)
	if confirm != "" {
		path += "?confirm=" + url.QueryEscape(confirm)
	}
	return c.Delete(path)
}

// UpdateTemplateChart updates a chart config within a template. The backend
// replaces every field, so req must carry the full record.
func (c *Client) UpdateTemplateChart(templateID, chartID string, req *types.UpdateTemplateChartRequest) (*types.ChartConfig, error) {
	var chart types.ChartConfig
	err := c.Put(fmt.Sprintf(pathTemplate+"/charts/%s", templateID, chartID), req, &chart)
	if err != nil {
		return nil, err
	}
	return &chart, nil
}

// AddDefinitionChart adds a chart to a stack definition (POST
// /api/v1/stack-definitions/:id/charts; devops or admin).
func (c *Client) AddDefinitionChart(defID string, req *types.UpdateChartConfigRequest) (*types.ChartConfig, error) {
	var chart types.ChartConfig
	if err := c.Post(fmt.Sprintf("/api/v1/stack-definitions/%s/charts", defID), req, &chart); err != nil {
		return nil, err
	}
	return &chart, nil
}

// DeleteDefinitionChart removes a chart from a stack definition (devops or
// admin).
func (c *Client) DeleteDefinitionChart(defID, chartID string) error {
	return c.Delete(fmt.Sprintf("/api/v1/stack-definitions/%s/charts/%s", defID, chartID))
}

// CheckDefinitionUpgrade reports whether the source template of a
// definition has a newer published version.
func (c *Client) CheckDefinitionUpgrade(defID string) (*types.UpgradeCheck, error) {
	var check types.UpgradeCheck
	if err := c.Get(fmt.Sprintf("/api/v1/stack-definitions/%s/check-upgrade", defID), &check); err != nil {
		return nil, err
	}
	return &check, nil
}

// UpgradeDefinition upgrades a definition to the latest published version
// of its source template and returns the definition with its charts.
func (c *Client) UpgradeDefinition(defID string) (*types.StackDefinition, error) {
	var def types.StackDefinition
	if err := c.Post(fmt.Sprintf("/api/v1/stack-definitions/%s/upgrade", defID), nil, &def); err != nil {
		return nil, err
	}
	return &def, nil
}

// SetDefinitionTemplateLink links a definition to a template version, or
// removes the link when req.TemplateID is empty (devops or admin).
func (c *Client) SetDefinitionTemplateLink(defID string, req *types.TemplateLinkRequest) (*types.StackDefinition, error) {
	var def types.StackDefinition
	if err := c.Put(fmt.Sprintf("/api/v1/stack-definitions/%s/template-link", defID), req, &def); err != nil {
		return nil, err
	}
	return &def, nil
}

// AddTemplateChart adds a chart to the working copy of a template (POST
// /api/v1/templates/:id/charts; template owner or admin).
func (c *Client) AddTemplateChart(templateID string, req *types.UpdateTemplateChartRequest) (*types.ChartConfig, error) {
	var chart types.ChartConfig
	if err := c.Post(fmt.Sprintf("/api/v1/templates/%s/charts", templateID), req, &chart); err != nil {
		return nil, err
	}
	return &chart, nil
}

// DeleteTemplateChart removes a chart from the working copy of a template.
func (c *Client) DeleteTemplateChart(templateID, chartID string) error {
	return c.Delete(fmt.Sprintf("/api/v1/templates/%s/charts/%s", templateID, chartID))
}

// GetDefinitionChart returns a single chart config within a definition.
func (c *Client) GetDefinitionChart(defID, chartID string) (*types.ChartConfig, error) {
	var chart types.ChartConfig
	err := c.Get(fmt.Sprintf(pathDefinitionChart, defID, chartID), &chart)
	if err != nil {
		return nil, err
	}
	return &chart, nil
}

// UpdateDefinitionChart updates a chart config within a definition.
func (c *Client) UpdateDefinitionChart(defID, chartID string, req *types.UpdateChartConfigRequest) (*types.ChartConfig, error) {
	var chart types.ChartConfig
	err := c.Put(fmt.Sprintf(pathDefinitionChart, defID, chartID), req, &chart)
	if err != nil {
		return nil, err
	}
	return &chart, nil
}

// ListTeams returns all teams (GET /api/v1/teams). member "me" returns only
// the teams of the caller. Servers without teams answer 404.
func (c *Client) ListTeams(member string) ([]types.Team, error) {
	params := map[string]string{}
	if member != "" {
		params["member"] = member
	}
	var teams []types.Team
	if err := c.GetWithQuery("/api/v1/teams", params, &teams); err != nil {
		return nil, err
	}
	return teams, nil
}

// ListDefinitions returns a paginated list of stack definitions, filtered by query params.
func (c *Client) ListDefinitions(params map[string]string) (*types.ListResponse[types.StackDefinition], error) {
	var resp types.ListResponse[types.StackDefinition]
	err := c.GetWithQuery("/api/v1/stack-definitions", params, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetDefinition returns a single stack definition by ID.
func (c *Client) GetDefinition(id string) (*types.StackDefinition, error) {
	var def types.StackDefinition
	err := c.Get(fmt.Sprintf(pathDefinition, id), &def)
	if err != nil {
		return nil, err
	}
	return &def, nil
}

// CreateDefinition creates a new stack definition.
func (c *Client) CreateDefinition(req *types.CreateDefinitionRequest) (*types.StackDefinition, error) {
	var def types.StackDefinition
	err := c.Post("/api/v1/stack-definitions", req, &def)
	if err != nil {
		return nil, err
	}
	return &def, nil
}

// UpdateDefinition updates an existing stack definition.
func (c *Client) UpdateDefinition(id string, req *types.UpdateDefinitionRequest) (*types.StackDefinition, error) {
	var def types.StackDefinition
	err := c.Put(fmt.Sprintf(pathDefinition, id), req, &def)
	if err != nil {
		return nil, err
	}
	return &def, nil
}

// DeleteDefinition deletes a stack definition by ID.
func (c *Client) DeleteDefinition(id string) error {
	return c.Delete(fmt.Sprintf(pathDefinition, id))
}

// ExportDefinition exports a stack definition as raw JSON bytes.
func (c *Client) ExportDefinition(id string) ([]byte, error) {
	resp, err := c.doWithRetry(http.MethodGet, fmt.Sprintf("/api/v1/stack-definitions/%s/export", id), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	const maxExportSize = 10 * 1024 * 1024 // 10MB
	limitedReader := io.LimitReader(resp.Body, maxExportSize+1)
	data, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, fmt.Errorf("reading export response: %w", err)
	}
	if int64(len(data)) > maxExportSize {
		return nil, fmt.Errorf("export response exceeds maximum size of %d bytes", maxExportSize)
	}
	return data, nil
}

// ImportDefinition imports a stack definition from JSON data
func (c *Client) ImportDefinition(data []byte) (*types.StackDefinition, error) {
	var def types.StackDefinition
	// The data goes through json.Marshal via do()
	resp, err := c.do(http.MethodPost, "/api/v1/stack-definitions/import", json.RawMessage(data))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&def); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	return &def, nil
}

// ListValueOverrides returns all value overrides for a stack instance.
func (c *Client) ListValueOverrides(instanceID string) ([]types.ValueOverride, error) {
	var overrides []types.ValueOverride
	err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s/overrides", instanceID), &overrides)
	if err != nil {
		return nil, err
	}
	return overrides, nil
}

// GetValueOverride returns the value override of one chart
// (GET /api/v1/stack-instances/:id/overrides/:chartId). The backend returns
// 404 "Chart not found in this stack definition" for an unknown chart and
// 404 "Value override not found" when the chart has no override.
func (c *Client) GetValueOverride(instanceID, chartID string) (*types.ValueOverride, error) {
	var override types.ValueOverride
	err := c.Get(fmt.Sprintf(pathOverride, instanceID, chartID), &override)
	if err != nil {
		return nil, err
	}
	return &override, nil
}

// SetValueOverride replaces the value override of a chart (req.Values is a
// YAML document). Empty values make the backend remove the override and
// return 204 No Content; the returned override is then zero-valued.
func (c *Client) SetValueOverride(instanceID, chartID string, req *types.SetValueOverrideRequest) (*types.ValueOverride, error) {
	var override types.ValueOverride
	err := c.Put(fmt.Sprintf(pathOverride, instanceID, chartID), req, &override)
	if err != nil {
		return nil, err
	}
	return &override, nil
}

// DeleteValueOverride deletes the value override of one chart
// (DELETE /api/v1/stack-instances/:id/overrides/:chartId, 204). 404 messages
// are the same as for GetValueOverride.
func (c *Client) DeleteValueOverride(instanceID, chartID string) error {
	return c.Delete(fmt.Sprintf(pathOverride, instanceID, chartID))
}

// GetBranchOverride returns the branch override of one chart of a stack
// instance. A chart without an override gives a 404 "override not found".
func (c *Client) GetBranchOverride(instanceID, chartID string) (*types.BranchOverride, error) {
	var o types.BranchOverride
	if err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s/branches/%s", instanceID, chartID), &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// ListBranchOverrides returns all branch overrides for a stack instance.
func (c *Client) ListBranchOverrides(instanceID string) ([]types.BranchOverride, error) {
	var overrides []types.BranchOverride
	err := c.Get(fmt.Sprintf("/api/v1/stack-instances/%s/branches", instanceID), &overrides)
	if err != nil {
		return nil, err
	}
	return overrides, nil
}

// SetBranchOverride sets a branch override for a chart.
func (c *Client) SetBranchOverride(instanceID, chartID string, req *types.SetBranchOverrideRequest) (*types.BranchOverride, error) {
	var override types.BranchOverride
	err := c.Put(fmt.Sprintf(pathBranchOverride, instanceID, chartID), req, &override)
	if err != nil {
		return nil, err
	}
	return &override, nil
}

// DeleteBranchOverride deletes a branch override for a chart.
func (c *Client) DeleteBranchOverride(instanceID, chartID string) error {
	return c.Delete(fmt.Sprintf(pathBranchOverride, instanceID, chartID))
}

// GetQuotaOverride returns the quota override for a stack instance.
func (c *Client) GetQuotaOverride(instanceID string) (*types.QuotaOverride, error) {
	var override types.QuotaOverride
	err := c.Get(fmt.Sprintf(pathQuotaOverride, instanceID), &override)
	if err != nil {
		return nil, err
	}
	return &override, nil
}

// SetQuotaOverride sets the quota override for a stack instance.
func (c *Client) SetQuotaOverride(instanceID string, req *types.SetQuotaOverrideRequest) (*types.QuotaOverride, error) {
	var override types.QuotaOverride
	err := c.Put(fmt.Sprintf(pathQuotaOverride, instanceID), req, &override)
	if err != nil {
		return nil, err
	}
	return &override, nil
}

// DeleteQuotaOverride deletes the quota override for a stack instance.
func (c *Client) DeleteQuotaOverride(instanceID string) error {
	return c.Delete(fmt.Sprintf(pathQuotaOverride, instanceID))
}

// maxValuesDownloadSize caps the body of the values export endpoints.
const maxValuesDownloadSize = 20 * 1024 * 1024 // 20MB

// getBytes performs a GET request and returns the raw response body (for
// non-JSON endpoints such as YAML and ZIP exports), capped at limit bytes.
func (c *Client) getBytes(path string, limit int64) ([]byte, http.Header, error) {
	resp, err := c.doWithRetry(http.MethodGet, path, nil)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("reading response: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("response exceeds maximum size of %d bytes", limit)
	}
	return data, resp.Header, nil
}

// GetChartValues returns the merged values.yaml of one chart of a stack
// instance (GET /api/v1/stack-instances/:id/values/:chartId, YAML text).
// chartID must be a chart config ID of the instance's definition; the
// backend returns 404 "Chart not found in this stack definition" otherwise.
func (c *Client) GetChartValues(instanceID, chartID string) ([]byte, error) {
	data, _, err := c.getBytes(fmt.Sprintf("/api/v1/stack-instances/%s/values/%s", instanceID, chartID), maxValuesDownloadSize)
	return data, err
}

// ExportValues returns the ZIP archive of the merged values of all charts
// of a stack instance (GET /api/v1/stack-instances/:id/values) unchanged,
// and the file name from the Content-Disposition header ("" if absent).
func (c *Client) ExportValues(instanceID string) ([]byte, string, error) {
	data, header, err := c.getBytes(fmt.Sprintf("/api/v1/stack-instances/%s/values", instanceID), maxValuesDownloadSize)
	if err != nil {
		return nil, "", err
	}
	filename := ""
	if _, params, perr := mime.ParseMediaType(header.Get("Content-Disposition")); perr == nil {
		filename = params["filename"]
	}
	return data, filename, nil
}

// CompareInstances compares two stack instances.
func (c *Client) CompareInstances(leftID, rightID string) (*types.CompareResult, error) {
	var result types.CompareResult
	params := map[string]string{
		"left":  leftID,
		"right": rightID,
	}
	err := c.GetWithQuery("/api/v1/stack-instances/compare", params, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// BulkDeploy triggers deployment for multiple stack instances.
func (c *Client) BulkDeploy(ids []string) (*types.BulkResponse, error) {
	var resp types.BulkResponse
	err := c.Post("/api/v1/stack-instances/bulk/deploy", types.BulkInstancesRequest{InstanceIDs: ids}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// BulkStop stops multiple stack instances.
func (c *Client) BulkStop(ids []string) (*types.BulkResponse, error) {
	var resp types.BulkResponse
	err := c.Post("/api/v1/stack-instances/bulk/stop", types.BulkInstancesRequest{InstanceIDs: ids}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// BulkClean undeploys and removes namespaces for multiple stack instances.
func (c *Client) BulkClean(ids []string) (*types.BulkResponse, error) {
	var resp types.BulkResponse
	err := c.Post("/api/v1/stack-instances/bulk/clean", types.BulkInstancesRequest{InstanceIDs: ids}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// BulkDelete deletes multiple stack instances.
func (c *Client) BulkDelete(ids []string) (*types.BulkResponse, error) {
	var resp types.BulkResponse
	err := c.Post("/api/v1/stack-instances/bulk/delete", types.BulkInstancesRequest{InstanceIDs: ids}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// BulkDeleteTemplates deletes multiple stack templates.
func (c *Client) BulkDeleteTemplates(ids []string) (*types.BulkResponse, error) {
	var resp types.BulkResponse
	err := c.Post("/api/v1/templates/bulk/delete", types.BulkTemplatesRequest{TemplateIDs: ids}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// BulkPublishTemplates publishes multiple stack templates.
func (c *Client) BulkPublishTemplates(ids []string) (*types.BulkResponse, error) {
	var resp types.BulkResponse
	err := c.Post("/api/v1/templates/bulk/publish", types.BulkTemplatesRequest{TemplateIDs: ids}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// BulkUnpublishTemplates unpublishes multiple stack templates.
func (c *Client) BulkUnpublishTemplates(ids []string) (*types.BulkResponse, error) {
	var resp types.BulkResponse
	err := c.Post("/api/v1/templates/bulk/unpublish", types.BulkTemplatesRequest{TemplateIDs: ids}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListGitBranches returns branches for a git repository.
func (c *Client) ListGitBranches(repo string) ([]types.GitBranch, error) {
	var branches []types.GitBranch
	err := c.GetWithQuery("/api/v1/git/branches", map[string]string{"repo": repo}, &branches)
	if err != nil {
		return nil, err
	}
	return branches, nil
}

// ValidateGitBranch validates whether a branch exists in a git repository.
func (c *Client) ValidateGitBranch(repo, branch string) (*types.GitValidateResponse, error) {
	var resp types.GitValidateResponse
	err := c.GetWithQuery("/api/v1/git/validate-branch", map[string]string{"repo": repo, "branch": branch}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListClusters returns all registered clusters.
// The backend returns a plain array, not a paginated ListResponse.
func (c *Client) ListClusters() ([]types.Cluster, error) {
	var resp []types.Cluster
	err := c.Get("/api/v1/clusters", &resp)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// GetCluster returns a single cluster by ID.
func (c *Client) GetCluster(id string) (*types.Cluster, error) {
	var cluster types.Cluster
	err := c.Get(fmt.Sprintf("/api/v1/clusters/%s", id), &cluster)
	if err != nil {
		return nil, err
	}
	return &cluster, nil
}

// GetClusterHealth returns the health summary for a cluster.
//
// @see GET /api/v1/clusters/:id/health/summary
func (c *Client) GetClusterHealth(id string) (*types.ClusterHealthSummary, error) {
	var health types.ClusterHealthSummary
	err := c.Get(fmt.Sprintf("/api/v1/clusters/%s/health/summary", id), &health)
	if err != nil {
		return nil, err
	}
	return &health, nil
}

// TestClusterConnection asks the backend to verify connectivity to the
// cluster's API server. On a reachable cluster the backend responds 200 with
// status=="success"; on an unreachable cluster it returns a non-2xx response
// which surfaces here as a client.APIError.
//
// @see POST /api/v1/clusters/:id/test
func (c *Client) TestClusterConnection(id string) (*types.ClusterTestConnectionResult, error) {
	var result types.ClusterTestConnectionResult
	if err := c.Post(fmt.Sprintf("/api/v1/clusters/%s/test", id), nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetClusterNodes returns per-node status for a cluster.
//
// @see GET /api/v1/clusters/:id/health/nodes
func (c *Client) GetClusterNodes(id string) ([]types.ClusterNodeStatus, error) {
	var nodes []types.ClusterNodeStatus
	if err := c.Get(fmt.Sprintf("/api/v1/clusters/%s/health/nodes", id), &nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

// GetClusterNamespaces returns the stack-* namespaces present in the cluster.
//
// @see GET /api/v1/clusters/:id/namespaces
func (c *Client) GetClusterNamespaces(id string) ([]types.ClusterNamespace, error) {
	var namespaces []types.ClusterNamespace
	if err := c.Get(fmt.Sprintf("/api/v1/clusters/%s/namespaces", id), &namespaces); err != nil {
		return nil, err
	}
	return namespaces, nil
}

// GetClusterQuota returns the resource-quota config for a cluster.
// The backend responds 404 when no quota is configured for the cluster;
// that surfaces here as a *client.APIError with StatusCode == 404.
//
// @see GET /api/v1/clusters/:id/quotas
func (c *Client) GetClusterQuota(id string) (*types.ClusterQuota, error) {
	var quota types.ClusterQuota
	if err := c.Get(fmt.Sprintf("/api/v1/clusters/%s/quotas", id), &quota); err != nil {
		return nil, err
	}
	return &quota, nil
}

// SetClusterQuota upserts the resource-quota config for a cluster (admin only).
// The backend re-reads the saved config so the returned struct has ID and
// timestamps populated.
//
// @see PUT /api/v1/clusters/:id/quotas
func (c *Client) SetClusterQuota(id string, req *types.SetClusterQuotaRequest) (*types.ClusterQuota, error) {
	var quota types.ClusterQuota
	if err := c.Put(fmt.Sprintf("/api/v1/clusters/%s/quotas", id), req, &quota); err != nil {
		return nil, err
	}
	return &quota, nil
}

// DeleteClusterQuota removes the resource-quota config for a cluster (admin
// only). Returns nil on the 204 path; APIError on 403/404/5xx.
//
// @see DELETE /api/v1/clusters/:id/quotas
func (c *Client) DeleteClusterQuota(id string) error {
	return c.Delete(fmt.Sprintf("/api/v1/clusters/%s/quotas", id))
}

// GetClusterUtilization returns aggregated per-namespace resource utilization.
//
// @see GET /api/v1/clusters/:id/utilization
func (c *Client) GetClusterUtilization(id string) (*types.ClusterUtilization, error) {
	var util types.ClusterUtilization
	if err := c.Get(fmt.Sprintf("/api/v1/clusters/%s/utilization", id), &util); err != nil {
		return nil, err
	}
	return &util, nil
}

// ListSharedValues returns all shared values for a cluster.
func (c *Client) ListSharedValues(clusterID string) ([]types.SharedValues, error) {
	var sv []types.SharedValues
	err := c.Get(fmt.Sprintf(pathSharedValues, clusterID), &sv)
	if err != nil {
		return nil, err
	}
	return sv, nil
}

// SetSharedValues creates or updates shared values for a cluster.
func (c *Client) SetSharedValues(clusterID string, req *types.SetSharedValuesRequest) (*types.SharedValues, error) {
	var sv types.SharedValues
	err := c.Post(fmt.Sprintf(pathSharedValues, clusterID), req, &sv)
	if err != nil {
		return nil, err
	}
	return &sv, nil
}

// UpdateSharedValues replaces a shared values entry of a cluster (admin).
func (c *Client) UpdateSharedValues(clusterID, sharedValuesID string, req *types.UpdateSharedValuesRequest) (*types.SharedValues, error) {
	var sv types.SharedValues
	if err := c.Put(fmt.Sprintf(pathSharedValuesID, clusterID, sharedValuesID), req, &sv); err != nil {
		return nil, err
	}
	return &sv, nil
}

// GetDashboard returns the landing page overview (GET /api/v1/dashboard).
func (c *Client) GetDashboard() (*types.Dashboard, error) {
	var d types.Dashboard
	if err := c.Get("/api/v1/dashboard", &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// CheckFavorite reports whether an entity is a favorite of the caller.
func (c *Client) CheckFavorite(entityType, entityID string) (bool, error) {
	var resp struct {
		IsFavorite bool `json:"is_favorite"`
	}
	params := map[string]string{"entity_type": entityType, "entity_id": entityID}
	if err := c.GetWithQuery("/api/v1/favorites/check", params, &resp); err != nil {
		return false, err
	}
	return resp.IsFavorite, nil
}

// DeleteSharedValues deletes shared values from a cluster.
func (c *Client) DeleteSharedValues(clusterID, sharedValuesID string) error {
	return c.Delete(fmt.Sprintf(pathSharedValuesID, clusterID, sharedValuesID))
}

// CreateCluster registers a new Kubernetes cluster.
func (c *Client) CreateCluster(req *types.CreateClusterRequest) (*types.Cluster, error) {
	var cluster types.Cluster
	err := c.Post("/api/v1/clusters", req, &cluster)
	if err != nil {
		return nil, err
	}
	return &cluster, nil
}

// UpdateCluster updates cluster metadata and/or kubeconfig.
func (c *Client) UpdateCluster(id string, req *types.UpdateClusterRequest) (*types.Cluster, error) {
	var cluster types.Cluster
	err := c.Put(fmt.Sprintf("/api/v1/clusters/%s", id), req, &cluster)
	if err != nil {
		return nil, err
	}
	return &cluster, nil
}

// DeleteCluster permanently removes a registered cluster.
func (c *Client) DeleteCluster(id string) error {
	return c.Delete(fmt.Sprintf("/api/v1/clusters/%s", id))
}

// SetDefaultCluster marks a cluster as the default for new deployments.
func (c *Client) SetDefaultCluster(id string) error {
	return c.Post(fmt.Sprintf("/api/v1/clusters/%s/default", id), nil, nil)
}

// ListCleanupPolicies returns every cleanup policy defined on the server.
// Admin-only — non-admin callers receive APIError with status 403.
//
// @see GET /api/v1/admin/cleanup-policies
func (c *Client) ListCleanupPolicies() ([]types.CleanupPolicy, error) {
	var policies []types.CleanupPolicy
	if err := c.Get("/api/v1/admin/cleanup-policies", &policies); err != nil {
		return nil, err
	}
	return policies, nil
}

// CreateCleanupPolicy creates a new cleanup policy. Admin-only.
//
// @see POST /api/v1/admin/cleanup-policies
func (c *Client) CreateCleanupPolicy(req *types.CreateCleanupPolicyRequest) (*types.CleanupPolicy, error) {
	var policy types.CleanupPolicy
	if err := c.Post("/api/v1/admin/cleanup-policies", req, &policy); err != nil {
		return nil, err
	}
	return &policy, nil
}

// UpdateCleanupPolicy replaces an existing cleanup policy by ID. Admin-only.
// PUT is a full upsert; callers must provide every field.
//
// @see PUT /api/v1/admin/cleanup-policies/:id
func (c *Client) UpdateCleanupPolicy(id string, req *types.UpdateCleanupPolicyRequest) (*types.CleanupPolicy, error) {
	var policy types.CleanupPolicy
	if err := c.Put(fmt.Sprintf("/api/v1/admin/cleanup-policies/%s", id), req, &policy); err != nil {
		return nil, err
	}
	return &policy, nil
}

// DeleteCleanupPolicy removes a cleanup policy by ID. Admin-only.
//
// @see DELETE /api/v1/admin/cleanup-policies/:id
func (c *Client) DeleteCleanupPolicy(id string) error {
	return c.Delete(fmt.Sprintf("/api/v1/admin/cleanup-policies/%s", id))
}

// RunCleanupPolicy executes a cleanup policy immediately. When dryRun is true
// the scheduler only logs the matched instances; otherwise it applies the
// policy's action. Admin-only. The dry-run flag is sent as a query parameter,
// matching the backend handler which reads c.Query("dry_run").
//
// Returns one CleanupResult per matched instance — never nil, may be empty if
// nothing matched. A successful HTTP response can still contain results with
// Status == "error" (partial failure on a per-instance basis); callers should
// inspect each result rather than relying on the absence of an error return.
//
// @see POST /api/v1/admin/cleanup-policies/:id/run
func (c *Client) RunCleanupPolicy(id string, dryRun bool) ([]types.CleanupResult, error) {
	path := fmt.Sprintf("/api/v1/admin/cleanup-policies/%s/run", id)
	if dryRun {
		path += "?dry_run=true"
	}
	var results []types.CleanupResult
	if err := c.Post(path, nil, &results); err != nil {
		return nil, err
	}
	return results, nil
}

// Register creates a new user account. Requires an authenticated caller —
// the backend rejects with 403 when self-registration is disabled and the
// caller is not an admin. The Role and ServiceAccount fields on the request
// are silently overridden by the server unless the caller is admin.
//
// @see POST /api/v1/auth/register
func (c *Client) Register(req *types.RegisterRequest) (*types.User, error) {
	var user types.User
	if err := c.Post("/api/v1/auth/register", req, &user); err != nil {
		return nil, err
	}
	return &user, nil
}

// ListUsers returns every user account on the server. Admin-only.
//
// @see GET /api/v1/users
func (c *Client) ListUsers() ([]types.User, error) {
	var users []types.User
	if err := c.Get("/api/v1/users", &users); err != nil {
		return nil, err
	}
	return users, nil
}

// DeleteUser permanently removes a user account by ID. Admin-only. The
// backend rejects with 400 when the caller tries to delete its own account.
//
// @see DELETE /api/v1/users/:id
func (c *Client) DeleteUser(id string) error {
	return c.Delete(fmt.Sprintf("/api/v1/users/%s", id))
}

// DisableUser marks a user account as disabled. All active sessions and API
// keys are revoked server-side. Admin-only. The backend rejects with 400
// when the caller tries to disable its own account.
//
// @see PUT /api/v1/users/:id/disable
func (c *Client) DisableUser(id string) error {
	return c.Put(fmt.Sprintf("/api/v1/users/%s/disable", id), nil, nil)
}

// EnableUser re-enables a previously disabled user account. Admin-only.
//
// @see PUT /api/v1/users/:id/enable
func (c *Client) EnableUser(id string) error {
	return c.Put(fmt.Sprintf("/api/v1/users/%s/enable", id), nil, nil)
}

// ResetUserPassword sets a new password for a local user account. Admin-only.
// The backend rejects with 400 for passwords shorter than 8 characters and
// for users with a non-local AuthProvider.
//
// @see PUT /api/v1/users/:id/password
func (c *Client) ResetUserPassword(id, password string) error {
	return c.Put(fmt.Sprintf("/api/v1/users/%s/password", id), &types.ResetPasswordRequest{Password: password}, nil)
}

// ChangeUserRole sets the role of a local user account. Admin-only. Needs
// k8s-stack-manager v0.8.0 or later. The backend returns 403 for the own
// role or when the caller is no longer an enabled admin, 409 for an SSO user
// (the identity provider sets the role) or for the last enabled admin, and
// 400 for a role other than user, devops or admin. A change ends the
// sessions of the user.
//
// @see PUT /api/v1/users/:id/role
func (c *Client) ChangeUserRole(id, role string) (*types.ChangeRoleResponse, error) {
	var resp types.ChangeRoleResponse
	if err := c.Put(fmt.Sprintf("/api/v1/users/%s/role", url.PathEscape(id)), &types.ChangeRoleRequest{Role: role}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListAPIKeys returns every API key configured for the given user. Callers
// must be the target user OR have the admin role; the backend returns 403
// otherwise. The raw key value is NEVER returned by this endpoint — only
// the prefix is available for visual identification.
//
// @see GET /api/v1/users/:id/api-keys
func (c *Client) ListAPIKeys(userID string) ([]types.APIKey, error) {
	var keys []types.APIKey
	if err := c.Get(fmt.Sprintf("/api/v1/users/%s/api-keys", userID), &keys); err != nil {
		return nil, err
	}
	return keys, nil
}

// CreateAPIKey creates a new API key for the given user. Callers must be the
// target user OR have the admin role.
//
// The returned response carries the plaintext key in RawKey (prefixed with
// "sk_") — this is the ONLY time the raw key is available and it cannot be
// retrieved again. Callers must surface it immediately and must not persist
// it to config files. The client's debug logging is configured to log only
// the request line and a small set of HEADERS (with masking), never the
// request or response body, so debug-mode runs do not leak the key.
//
// @see POST /api/v1/users/:id/api-keys
func (c *Client) CreateAPIKey(userID string, req *types.CreateAPIKeyRequest) (*types.CreateAPIKeyResponse, error) {
	var resp types.CreateAPIKeyResponse
	if err := c.Post(fmt.Sprintf("/api/v1/users/%s/api-keys", userID), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteAPIKey revokes the given API key. Callers must be the target user OR
// have the admin role; the backend returns 403 otherwise.
//
// @see DELETE /api/v1/users/:id/api-keys/:keyId
func (c *Client) DeleteAPIKey(userID, keyID string) error {
	return c.Delete(fmt.Sprintf("/api/v1/users/%s/api-keys/%s", userID, keyID))
}

// GetAnalyticsOverview returns platform-wide aggregate counts. Devops-gated;
// non-devops callers receive APIError with status 403. Response is cached
// server-side for ~30s.
//
// @see GET /api/v1/analytics/overview
func (c *Client) GetAnalyticsOverview() (*types.AnalyticsOverview, error) {
	var overview types.AnalyticsOverview
	if err := c.Get("/api/v1/analytics/overview", &overview); err != nil {
		return nil, err
	}
	return &overview, nil
}

// GetAnalyticsTemplates returns per-template usage statistics. Devops-gated.
// Response is cached server-side for ~30s.
//
// @see GET /api/v1/analytics/templates
func (c *Client) GetAnalyticsTemplates() ([]types.TemplateStats, error) {
	var stats []types.TemplateStats
	if err := c.Get("/api/v1/analytics/templates", &stats); err != nil {
		return nil, err
	}
	return stats, nil
}

// GetAnalyticsUsers returns per-user usage statistics. Admin-only — non-admin
// callers (including devops) receive APIError with status 403.
//
// @see GET /api/v1/analytics/users
func (c *Client) GetAnalyticsUsers() ([]types.UserStats, error) {
	var stats []types.UserStats
	if err := c.Get("/api/v1/analytics/users", &stats); err != nil {
		return nil, err
	}
	return stats, nil
}

// auditLogParamsToQuery converts the typed filter struct into the
// backend's expected query-param shape. Empty / zero fields are omitted.
// Time fields are formatted as RFC3339 — the only format the backend accepts.
func auditLogParamsToQuery(p types.AuditLogListParams) map[string]string {
	q := map[string]string{}
	if p.UserID != "" {
		q["user_id"] = p.UserID
	}
	if p.Username != "" {
		q["username"] = p.Username
	}
	if p.APIKeyID != "" {
		q["api_key_id"] = p.APIKeyID
	}
	if p.EntityType != "" {
		q["entity_type"] = p.EntityType
	}
	if p.EntityID != "" {
		q["entity_id"] = p.EntityID
	}
	if p.Action != "" {
		q["action"] = p.Action
	}
	if p.Cursor != "" {
		q["cursor"] = p.Cursor
	}
	if p.StartDate != nil {
		q["start_date"] = p.StartDate.UTC().Format(time.RFC3339)
	}
	if p.EndDate != nil {
		q["end_date"] = p.EndDate.UTC().Format(time.RFC3339)
	}
	if p.Limit > 0 {
		q["limit"] = strconv.Itoa(p.Limit)
	}
	if p.Offset > 0 {
		q["offset"] = strconv.Itoa(p.Offset)
	}
	return q
}

// ListAuditLogs returns a page of audit log entries matching the filters.
// All filter fields are optional; an empty struct returns the default page
// (limit=25, offset=0). Backend supports cursor pagination via NextCursor.
//
// @see GET /api/v1/audit-logs
func (c *Client) ListAuditLogs(p types.AuditLogListParams) (*types.PaginatedAuditLogs, error) {
	var resp types.PaginatedAuditLogs
	if err := c.GetWithQuery("/api/v1/audit-logs", auditLogParamsToQuery(p), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ExportAuditLogs returns the raw body of the audit log export endpoint.
// Format must be "json" or "csv"; the backend rejects anything else with 400.
// Admin-gated — non-admin callers (including devops) receive APIError 403.
//
// The body is returned untouched so the CLI can stream the server's CSV
// (with its own quoting rules) directly to disk without re-encoding.
//
// @see GET /api/v1/audit-logs/export
func (c *Client) ExportAuditLogs(format string, p types.AuditLogListParams) ([]byte, error) {
	q := auditLogParamsToQuery(p)
	q["format"] = format
	path := "/api/v1/audit-logs/export"
	if encoded := encodeQueryParams(q); encoded != "" {
		path = path + "?" + encoded
	}
	resp, err := c.doWithRetry(http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Server caps the export at 10,000 rows; with realistic row sizes that
	// fits comfortably inside 25MB. Use a LimitReader as a defense against
	// a misconfigured/compromised backend streaming an unbounded body.
	const maxAuditExportSize = 25 * 1024 * 1024 // 25MB
	limited := io.LimitReader(resp.Body, maxAuditExportSize+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	if int64(len(data)) > maxAuditExportSize {
		return nil, fmt.Errorf("audit export response exceeds maximum size of %d bytes", maxAuditExportSize)
	}
	return data, nil
}

// encodeQueryParams builds a stable-ordered URL-encoded query string from a
// map of non-empty values. Identical to the body of GetWithQuery but factored
// out because ExportAuditLogs needs the raw URL (not doJSON).
func encodeQueryParams(params map[string]string) string {
	q := url.Values{}
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	return q.Encode()
}

// NotificationListParams holds the optional query parameters for
// ListNotifications. Empty / zero fields are omitted from the wire request.
type NotificationListParams struct {
	UnreadOnly bool
	Limit      int
	Offset     int
}

// ListNotifications returns a page of the authenticated user's notifications.
// Backend defaults: limit=20 (max 100), offset=0, unread_only=false.
//
// @see GET /api/v1/notifications
func (c *Client) ListNotifications(p NotificationListParams) (*types.PaginatedNotifications, error) {
	q := map[string]string{}
	if p.UnreadOnly {
		q["unread_only"] = "true"
	}
	if p.Limit > 0 {
		q["limit"] = strconv.Itoa(p.Limit)
	}
	if p.Offset > 0 {
		q["offset"] = strconv.Itoa(p.Offset)
	}
	var resp types.PaginatedNotifications
	if err := c.GetWithQuery("/api/v1/notifications", q, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CountUnreadNotifications returns the unread count for badge display. The
// server caps it at 1000; use UnreadNotificationCount to see whether it did.
//
// @see GET /api/v1/notifications/count
func (c *Client) CountUnreadNotifications() (int64, error) {
	resp, err := c.UnreadNotificationCount()
	if err != nil {
		return 0, err
	}
	return resp.UnreadCount, nil
}

// UnreadNotificationCount returns the unread count and whether the server
// capped it (UnreadCountCapped: more than UnreadCount are unread).
//
// @see GET /api/v1/notifications/count
func (c *Client) UnreadNotificationCount() (*types.UnreadCountResponse, error) {
	var resp types.UnreadCountResponse
	if err := c.Get("/api/v1/notifications/count", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// MarkNotificationAsRead marks a single notification as read. The backend
// verifies ownership and returns 404 if the notification belongs to another
// user (or does not exist).
//
// @see POST /api/v1/notifications/{id}/read
func (c *Client) MarkNotificationAsRead(id string) error {
	return c.Post(fmt.Sprintf("/api/v1/notifications/%s/read", id), nil, nil)
}

// MarkAllNotificationsAsRead marks every notification for the authenticated
// user as read in a single request.
//
// @see POST /api/v1/notifications/read-all
func (c *Client) MarkAllNotificationsAsRead() error {
	return c.Post("/api/v1/notifications/read-all", nil, nil)
}

// GetNotificationPreferences returns the user's notification preferences.
//
// @see GET /api/v1/notifications/preferences
func (c *Client) GetNotificationPreferences() ([]types.NotificationPreference, error) {
	var prefs []types.NotificationPreference
	if err := c.Get("/api/v1/notifications/preferences", &prefs); err != nil {
		return nil, err
	}
	return prefs, nil
}

// UpdateNotificationPreferences sends an array of preference updates and
// returns the full updated preference list on success. The backend rejects
// the request if any element has an empty event_type.
//
// @see PUT /api/v1/notifications/preferences
func (c *Client) UpdateNotificationPreferences(prefs []types.NotificationPreference) ([]types.NotificationPreference, error) {
	var resp []types.NotificationPreference
	if err := c.Put("/api/v1/notifications/preferences", prefs, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ListFavorites returns the authenticated user's favorited entities.
//
// @see GET /api/v1/favorites
func (c *Client) ListFavorites() ([]types.Favorite, error) {
	var favs []types.Favorite
	if err := c.Get("/api/v1/favorites", &favs); err != nil {
		return nil, err
	}
	return favs, nil
}

// AddFavorite adds an entity to the user's favorites. Idempotent on the
// backend — re-adding the same (user_id, entity_type, entity_id) tuple
// returns 201 with the existing row (no duplicate-key error).
//
// @see POST /api/v1/favorites
func (c *Client) AddFavorite(req types.AddFavoriteRequest) (*types.Favorite, error) {
	var fav types.Favorite
	if err := c.Post("/api/v1/favorites", req, &fav); err != nil {
		return nil, err
	}
	return &fav, nil
}

// RemoveFavorite removes an entity from the user's favorites. The backend
// returns 204 No Content; idempotent — removing a non-existent favorite
// also succeeds rather than returning 404.
//
// entityID is user-supplied free text; url.PathEscape guards against odd
// characters (slashes, control chars) silently splitting the path. The
// allowlisted entityType doesn't need escaping but goes through the same
// helper for consistency.
//
// @see DELETE /api/v1/favorites/{entityType}/{entityId}
func (c *Client) RemoveFavorite(entityType, entityID string) error {
	return c.Delete(fmt.Sprintf("/api/v1/favorites/%s/%s",
		url.PathEscape(entityType), url.PathEscape(entityID)))
}

// ListGitProviders returns the status of all configured Git providers
// (azure_devops, gitlab). Status reflects whether the provider was
// configured at server start; it does NOT perform a live connectivity
// check.
//
// @see GET /api/v1/git/providers
func (c *Client) ListGitProviders() ([]types.GitProvider, error) {
	var providers []types.GitProvider
	if err := c.Get("/api/v1/git/providers", &providers); err != nil {
		return nil, err
	}
	return providers, nil
}
