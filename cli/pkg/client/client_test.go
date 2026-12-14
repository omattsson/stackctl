package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omattsson/stackctl/cli/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew(t *testing.T) {
	t.Parallel()
	c := New("http://localhost:8081/")
	assert.Equal(t, "http://localhost:8081", c.BaseURL, "trailing slash should be trimmed")
	assert.NotNil(t, c.HTTPClient)
}

func TestAuthHeaders_JWT(t *testing.T) {
	t.Parallel()
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{})
	}))
	defer server.Close()

	c := New(server.URL)
	c.Token = "jwt-token-123"

	var result map[string]string
	err := c.Get("/test", &result)
	require.NoError(t, err)
	assert.Equal(t, "Bearer jwt-token-123", gotAuth)
}

func TestAuthHeaders_APIKey(t *testing.T) {
	t.Parallel()
	var gotAPIKey, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-API-Key")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{})
	}))
	defer server.Close()

	c := New(server.URL)
	c.APIKey = "sk_test_key"

	var result map[string]string
	err := c.Get("/test", &result)
	require.NoError(t, err)
	assert.Equal(t, "sk_test_key", gotAPIKey)
	assert.Empty(t, gotAuth, "JWT auth should not be set when API key is present")
}

func TestAuthHeaders_APIKeyTakesPrecedence(t *testing.T) {
	t.Parallel()
	var gotAPIKey, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-API-Key")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{})
	}))
	defer server.Close()

	c := New(server.URL)
	c.Token = "jwt-token-123"
	c.APIKey = "sk_test_key"

	var result map[string]string
	err := c.Get("/test", &result)
	require.NoError(t, err)
	assert.Equal(t, "sk_test_key", gotAPIKey)
	assert.Empty(t, gotAuth, "JWT should not be set when API key takes precedence")
}

func TestAuthHeaders_NoAuth(t *testing.T) {
	t.Parallel()
	var gotAPIKey, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-API-Key")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{})
	}))
	defer server.Close()

	c := New(server.URL)

	var result map[string]string
	err := c.Get("/test", &result)
	require.NoError(t, err)
	assert.Empty(t, gotAPIKey)
	assert.Empty(t, gotAuth)
}

func TestGet(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/test", r.URL.Path)
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"key": "value"})
	}))
	defer server.Close()

	c := New(server.URL)
	var result map[string]string
	err := c.Get("/api/v1/test", &result)
	require.NoError(t, err)
	assert.Equal(t, "value", result["key"])
}

func TestPost(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req map[string]string
		require.NoError(t, json.Unmarshal(body, &req))
		assert.Equal(t, "test", req["name"])

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]uint{"id": 42})
	}))
	defer server.Close()

	c := New(server.URL)
	var result map[string]uint
	err := c.Post("/test", map[string]string{"name": "test"}, &result)
	require.NoError(t, err)
	assert.Equal(t, uint(42), result["id"])
}

func TestPut(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"status": "updated"})
	}))
	defer server.Close()

	c := New(server.URL)
	var result map[string]string
	err := c.Put("/test/1", map[string]string{"name": "updated"}, &result)
	require.NoError(t, err)
	assert.Equal(t, "updated", result["status"])
}

func TestDelete(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/items/5", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.Delete("/api/v1/items/5")
	require.NoError(t, err)
}

func TestErrorHandling(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantMsg    string
	}{
		{
			name:       "401 unauthorized",
			statusCode: http.StatusUnauthorized,
			body:       `{"error": "invalid token"}`,
			wantMsg:    "invalid token",
		},
		{
			name:       "403 forbidden",
			statusCode: http.StatusForbidden,
			body:       `{"error": "access denied"}`,
			wantMsg:    "access denied",
		},
		{
			name:       "404 not found",
			statusCode: http.StatusNotFound,
			body:       `{"error": "instance not found"}`,
			wantMsg:    "instance not found",
		},
		{
			name:       "409 conflict",
			statusCode: http.StatusConflict,
			body:       `{"error": "version mismatch"}`,
			wantMsg:    "version mismatch",
		},
		{
			name:       "429 rate limited",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error": "rate limit exceeded"}`,
			wantMsg:    "rate limit exceeded",
		},
		{
			name:       "500 server error",
			statusCode: http.StatusInternalServerError,
			body:       `{"error": "Internal server error"}`,
			wantMsg:    "Internal server error",
		},
		{
			name:       "error with invalid JSON body",
			statusCode: http.StatusBadGateway,
			body:       `not json`,
			wantMsg:    "Bad Gateway",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
				w.Write([]byte(tt.body))
			}))
			defer server.Close()

			c := New(server.URL)
			var result map[string]string
			err := c.Get("/test", &result)
			require.Error(t, err)

			apiErr, ok := err.(*APIError)
			require.True(t, ok, "expected *APIError, got %T", err)
			assert.Equal(t, tt.statusCode, apiErr.StatusCode)
			assert.Equal(t, tt.wantMsg, apiErr.Message)
		})
	}
}

func TestAPIError_UserFacingError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusCode int
		message    string
		want       string
	}{
		{name: "401", statusCode: 401, message: "invalid", want: "Not authenticated. Run 'stackctl login' first. (server: invalid)"},
		{name: "403", statusCode: 403, message: "denied", want: "Permission denied. (server: denied)"},
		{name: "404", statusCode: 404, message: "not found", want: "Resource not found: not found"},
		{name: "409", statusCode: 409, message: "version mismatch", want: "Conflict: version mismatch"},
		{name: "429", statusCode: 429, message: "slow down", want: "Rate limited. Try again later. (server: slow down)"},
		{name: "500", statusCode: 500, message: "oops", want: "Server error. Check backend logs. (server: oops)"},
		{name: "502", statusCode: 502, message: "oops", want: "Server error. Check backend logs. (server: oops)"},
		{name: "400", statusCode: 400, message: "bad input", want: "bad input"},
		{name: "401 with newlines", statusCode: 401, message: "token\nexpired", want: "Not authenticated. Run 'stackctl login' first. (server: token expired)"},
		{name: "404 empty message", statusCode: 404, message: "", want: "Resource not found: unknown resource"},
		{name: "409 empty message", statusCode: 409, message: "", want: "Conflict: unknown conflict"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := &APIError{StatusCode: tt.statusCode, Message: tt.message}
			assert.Equal(t, tt.want, err.UserFacingError())
		})
	}
}

func TestSanitizeServerMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: ""},
		{name: "whitespace only", input: "   ", want: ""},
		{name: "simple", input: "not found", want: "not found"},
		{name: "newlines", input: "line1\nline2\nline3", want: "line1 line2 line3"},
		{name: "tabs and carriage returns", input: "error\t\rstuff", want: "error stuff"},
		{name: "long message truncated", input: strings.Repeat("a", 300), want: strings.Repeat("a", 256) + "..."},
		{name: "leading/trailing whitespace", input: "  hello  ", want: "hello"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, sanitizeServerMessage(tt.input))
		})
	}
}

func TestGetWithQuery(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "running", r.URL.Query().Get("status"))
		assert.Equal(t, "admin", r.URL.Query().Get("owner"))
		assert.Empty(t, r.URL.Query().Get("empty"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]string{})
	}))
	defer server.Close()

	c := New(server.URL)
	var result []string
	err := c.GetWithQuery("/test", map[string]string{
		"status": "running",
		"owner":  "admin",
		"empty":  "",
	}, &result)
	require.NoError(t, err)
}

func TestGetWithQuery_NoParams(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.URL.RawQuery)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]string{})
	}))
	defer server.Close()

	c := New(server.URL)
	var result []string
	err := c.GetWithQuery("/test", nil, &result)
	require.NoError(t, err)
}

func TestLogin(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/auth/login", r.URL.Path)

		var req types.LoginRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "admin", req.Username)
		assert.Equal(t, "secret", req.Password)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.LoginResponse{Token: "jwt-token-abc"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.Login("admin", "secret")
	require.NoError(t, err)
	assert.Equal(t, "jwt-token-abc", resp.Token)
	assert.Equal(t, "jwt-token-abc", c.Token, "client token should be set after login")
}

func TestLogin_Failure(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "invalid credentials"})
	}))
	defer server.Close()

	c := New(server.URL)
	_, err := c.Login("bad", "creds")
	require.Error(t, err)
	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
}

func TestWhoami(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/auth/me", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.User{
			Base:     types.Base{ID: "1"},
			Username: "admin",
			Role:     "admin",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	c.Token = "valid-token"
	user, err := c.Whoami()
	require.NoError(t, err)
	assert.Equal(t, "1", user.ID)
	assert.Equal(t, "admin", user.Username)
	assert.Equal(t, "admin", user.Role)
}

func TestConnectionError(t *testing.T) {
	t.Parallel()
	c := New("http://127.0.0.1:1") // port 1 should refuse connections
	var result map[string]string
	err := c.Get("/test", &result)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "making request")
}

func TestLogin_VerifiesRequestBody(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req types.LoginRequest
		require.NoError(t, json.Unmarshal(body, &req))
		assert.Equal(t, "user1", req.Username)
		assert.Equal(t, "pass1", req.Password)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.LoginResponse{
			Token:     "tok",
			ExpiresAt: "2099-01-01T00:00:00Z",
			User:      types.User{Username: "user1", Role: "viewer"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.Login("user1", "pass1")
	require.NoError(t, err)
	assert.Equal(t, "tok", resp.Token)
	assert.Equal(t, "user1", resp.User.Username)
	assert.Equal(t, "viewer", resp.User.Role)
}

func TestLogin_SetsClientToken(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.LoginResponse{Token: "new-token"})
	}))
	defer server.Close()

	c := New(server.URL)
	assert.Empty(t, c.Token)

	_, err := c.Login("u", "p")
	require.NoError(t, err)
	assert.Equal(t, "new-token", c.Token)
}

func TestLogin_InvalidCredentials(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "invalid credentials"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.Login("bad", "creds")
	require.Error(t, err)
	assert.Nil(t, resp)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
	assert.Equal(t, "invalid credentials", apiErr.Message)
}

func TestLogin_ServerError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "db down"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.Login("u", "p")
	require.Error(t, err)
	assert.Nil(t, resp)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
}

func TestWhoami_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/auth/me", r.URL.Path)
		assert.Equal(t, "Bearer my-jwt", r.Header.Get("Authorization"))

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.User{
			Base:     types.Base{ID: "5"},
			Username: "testuser",
			Role:     "operator",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	c.Token = "my-jwt"
	user, err := c.Whoami()
	require.NoError(t, err)
	assert.Equal(t, "5", user.ID)
	assert.Equal(t, "testuser", user.Username)
	assert.Equal(t, "operator", user.Role)
}

func TestWhoami_Unauthorized(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "token expired"})
	}))
	defer server.Close()

	c := New(server.URL)
	user, err := c.Whoami()
	require.Error(t, err)
	assert.Nil(t, user)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
	assert.Equal(t, "Not authenticated. Run 'stackctl login' first. (server: token expired)", apiErr.UserFacingError())
}

func TestWhoami_WithAPIKey(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "sk_key_123", r.Header.Get("X-API-Key"))
		assert.Empty(t, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.User{Username: "apiuser", Role: "admin"})
	}))
	defer server.Close()

	c := New(server.URL)
	c.APIKey = "sk_key_123"
	user, err := c.Whoami()
	require.NoError(t, err)
	assert.Equal(t, "apiuser", user.Username)
}

// ---------- Stack Instance client methods ----------

func TestListStacks_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ListResponse[types.StackInstance]{
			Data:       []types.StackInstance{{Base: types.Base{ID: "1"}, Name: "stack-1"}},
			Total:      1,
			Page:       1,
			PageSize:   20,
			TotalPages: 1,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ListStacks(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resp.Total)
	assert.Len(t, resp.Data, 1)
	assert.Equal(t, "stack-1", resp.Data[0].Name)
}

func TestListStacks_WithFilters(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "running", r.URL.Query().Get("status"))
		assert.Equal(t, "me", r.URL.Query().Get("owner"))
		assert.Equal(t, "2", r.URL.Query().Get("cluster_id"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ListResponse[types.StackInstance]{})
	}))
	defer server.Close()

	c := New(server.URL)
	_, err := c.ListStacks(map[string]string{
		"status":     "running",
		"owner":      "me",
		"cluster_id": "2",
	})
	require.NoError(t, err)
}

func TestGetStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.StackInstance{
			Base:   types.Base{ID: "42"},
			Name:   "my-stack",
			Status: "running",
			Owner:  "admin",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	stack, err := c.GetStack("42")
	require.NoError(t, err)
	assert.Equal(t, "42", stack.ID)
	assert.Equal(t, "my-stack", stack.Name)
	assert.Equal(t, "running", stack.Status)
}

func TestGetStack_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "instance not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	stack, err := c.GetStack("999")
	require.Error(t, err)
	assert.Nil(t, stack)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestCreateStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances", r.URL.Path)

		var body types.CreateStackRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "new-stack", body.Name)
		assert.Equal(t, "3", body.StackDefinitionID)

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.StackInstance{
			Base:              types.Base{ID: "50"},
			Name:              "new-stack",
			StackDefinitionID: "3",
			Status:            "draft",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	stack, err := c.CreateStack(&types.CreateStackRequest{
		Name:              "new-stack",
		StackDefinitionID: "3",
	})
	require.NoError(t, err)
	assert.Equal(t, "50", stack.ID)
	assert.Equal(t, "new-stack", stack.Name)
	assert.Equal(t, "draft", stack.Status)
}

func TestDeleteStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteStack("42")
	require.NoError(t, err)
}

func TestDeleteStack_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteStack("999")
	require.Error(t, err)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestDeployStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/deploy", r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(types.DeployResponse{
			LogID:   "100",
			Message: "Deployment started",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.DeployStack("42")
	require.NoError(t, err)
	assert.Equal(t, "100", resp.LogID)
	assert.Equal(t, "Deployment started", resp.Message)
}

func TestStopStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/stop", r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(types.DeployResponse{
			LogID:   "101",
			Message: "Stop started",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.StopStack("42")
	require.NoError(t, err)
	assert.Equal(t, "101", resp.LogID)
}

func TestCleanStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/clean", r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(types.DeployResponse{
			LogID:   "102",
			Message: "Clean started",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.CleanStack("42")
	require.NoError(t, err)
	assert.Equal(t, "102", resp.LogID)
}

func TestGetStackStatus_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/status", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		// Recorded shape of k8s.NamespaceStatus: pods are nested per chart.
		_, _ = w.Write([]byte(recordedStatusJSON))
	}))
	defer server.Close()

	c := New(server.URL)
	status, err := c.GetStackStatus("42")
	require.NoError(t, err)
	assert.Equal(t, "healthy", status.Status)
	assert.Equal(t, "stack-my-stack-dev1", status.Namespace)
	require.Len(t, status.Charts, 2)
	assert.Equal(t, "my-api", status.Charts[0].ChartName)
	require.Len(t, status.Charts[0].Pods, 1)
	pod := status.Charts[0].Pods[0]
	assert.Equal(t, "my-api-7d9f8b6c5-abcde", pod.Name)
	assert.Equal(t, "Running", pod.Phase)
	assert.True(t, pod.Ready)
	assert.Equal(t, int32(2), pod.RestartCount)
	require.NotNil(t, pod.StartTime)
	assert.Equal(t, "registry.example.com/my-api:1.2.3", pod.Image)
	require.Len(t, pod.ContainerStates, 1)
	assert.Equal(t, "running", pod.ContainerStates[0].State)
	assert.Empty(t, status.Charts[1].Pods)
	assert.Equal(t, "stopped", status.Charts[1].Status)
	require.Len(t, status.Ingresses, 1)
	assert.Equal(t, "https://my-stack.example.com/", status.Ingresses[0].URL)
}

// recordedStatusJSON is a GET /stack-instances/:id/status response in the
// shape of the backend k8s.NamespaceStatus.
const recordedStatusJSON = `{
  "last_checked": "2026-10-01T12:00:00Z",
  "namespace": "stack-my-stack-dev1",
  "status": "healthy",
  "charts": [
    {
      "release_name": "my-api",
      "chart_name": "my-api",
      "status": "healthy",
      "deployments": [{"name": "my-api", "ready_replicas": 1, "desired_replicas": 1, "updated_replicas": 1, "available": true}],
      "pods": [
        {
          "start_time": "2026-10-01T10:00:00Z",
          "container_states": [{"name": "api", "state": "running", "image": "registry.example.com/my-api:1.2.3", "restart_count": 2, "ready": true}],
          "conditions": [{"type": "Ready", "status": "True"}],
          "name": "my-api-7d9f8b6c5-abcde",
          "phase": "Running",
          "image": "registry.example.com/my-api:1.2.3",
          "node_name": "node-1",
          "restart_count": 2,
          "ready": true
        }
      ],
      "services": [{"name": "my-api", "type": "ClusterIP", "cluster_ip": "10.0.0.10", "ports": ["80/TCP"]}]
    },
    {
      "release_name": "my-db",
      "chart_name": "my-db",
      "status": "stopped",
      "deployments": [],
      "pods": [],
      "services": []
    }
  ],
  "ingresses": [{"name": "my-api", "host": "my-stack.example.com", "path": "/", "url": "https://my-stack.example.com/", "tls": true}]
}`

// TestGetStackStatus_PassThrough checks that decoding and re-encoding the
// recorded status keeps every field (stackctl -o json passes it through).
func TestGetStackStatus_PassThrough(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(recordedStatusJSON))
	}))
	defer server.Close()

	c := New(server.URL)
	status, err := c.GetStackStatus("42")
	require.NoError(t, err)

	encoded, err := json.Marshal(status)
	require.NoError(t, err)
	var got, want interface{}
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.NoError(t, json.Unmarshal([]byte(recordedStatusJSON), &want))
	assert.Equal(t, want, got)
}

func TestGetStackLogs_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/deploy-log", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.DeploymentLogResult{
			Data: []types.DeploymentLog{{
				ID:         "200",
				InstanceID: "42",
				Action:     "deploy",
				Status:     "completed",
				Output:     "All charts installed successfully.",
			}},
			Total: 1,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	log, err := c.GetStackLogs("42")
	require.NoError(t, err)
	assert.Equal(t, "200", log.ID)
	assert.Equal(t, "deploy", log.Action)
	assert.Equal(t, "completed", log.Status)
	assert.Contains(t, log.Output, "All charts installed")
}

func TestCloneStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/clone", r.URL.Path)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.StackInstance{
			Base:   types.Base{ID: "55"},
			Name:   "my-stack-clone",
			Status: "draft",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	clone, err := c.CloneStack("42")
	require.NoError(t, err)
	assert.Equal(t, "55", clone.ID)
	assert.Equal(t, "my-stack-clone", clone.Name)
	assert.Equal(t, "draft", clone.Status)
}

func TestExtendStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/extend", r.URL.Path)

		var body map[string]int
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]int{"minutes": 60}, body)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.StackInstance{
			Base:       types.Base{ID: "42"},
			Name:       "my-stack",
			TTLMinutes: 120,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	stack, err := c.ExtendStack("42", 60)
	require.NoError(t, err)
	assert.Equal(t, "42", stack.ID)
	assert.Equal(t, 120, stack.TTLMinutes)
}

// ---------- Template client methods ----------

func TestListTemplates_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/templates", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ListResponse[types.StackTemplate]{
			Data:       []types.StackTemplate{{Base: types.Base{ID: "1"}, Name: "tmpl-1", Published: true}},
			Total:      1,
			Page:       1,
			PageSize:   20,
			TotalPages: 1,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ListTemplates(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resp.Total)
	assert.Len(t, resp.Data, 1)
	assert.Equal(t, "tmpl-1", resp.Data[0].Name)
	assert.True(t, resp.Data[0].Published)
}

func TestListTemplates_WithQueryParams(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "true", r.URL.Query().Get("published"))
		assert.Equal(t, "2", r.URL.Query().Get("page"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ListResponse[types.StackTemplate]{})
	}))
	defer server.Close()

	c := New(server.URL)
	_, err := c.ListTemplates(map[string]string{
		"published": "true",
		"page":      "2",
	})
	require.NoError(t, err)
}

func TestGetTemplate_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/templates/10", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.StackTemplate{
			Base:        types.Base{ID: "10"},
			Name:        "web-template",
			Description: "A web app template",
			Published:   true,
			Owner:       "admin",
			Charts: []types.ChartConfig{
				{Name: "frontend", RepoURL: "https://charts.example.com", ChartVersion: "1.0.0"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	tmpl, err := c.GetTemplate("10")
	require.NoError(t, err)
	assert.Equal(t, "10", tmpl.ID)
	assert.Equal(t, "web-template", tmpl.Name)
	assert.True(t, tmpl.Published)
	assert.Len(t, tmpl.Charts, 1)
	assert.Equal(t, "frontend", tmpl.Charts[0].Name)
}

func TestGetTemplate_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "template not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	tmpl, err := c.GetTemplate("999")
	require.Error(t, err)
	assert.Nil(t, tmpl)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestInstantiateTemplate_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/templates/10/instantiate", r.URL.Path)

		var body types.InstantiateTemplateRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "my-instance", body.Name)
		assert.Equal(t, "feature/xyz", body.Branch)
		assert.Equal(t, "2", body.ClusterID)

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.StackDefinition{
			Base:  types.Base{ID: "50"},
			Name:  "my-instance",
			Owner: "uid-1",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	def, err := c.InstantiateTemplate("10", &types.InstantiateTemplateRequest{
		Name:      "my-instance",
		Branch:    "feature/xyz",
		ClusterID: "2",
	})
	require.NoError(t, err)
	assert.Equal(t, "50", def.ID)
	assert.Equal(t, "my-instance", def.Name)
}

func TestQuickDeployTemplate_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/templates/10/quick-deploy", r.URL.Path)

		var body types.QuickDeployRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "quick-stack", body.Name)

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.StackInstance{
			Base:   types.Base{ID: "60"},
			Name:   "quick-stack",
			Status: "deploying",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	instance, err := c.QuickDeployTemplate("10", &types.QuickDeployRequest{
		Name: "quick-stack",
	})
	require.NoError(t, err)
	assert.Equal(t, "60", instance.ID)
	assert.Equal(t, "quick-stack", instance.Name)
	assert.Equal(t, "deploying", instance.Status)
}

// ---------- Definition client methods ----------

func TestListDefinitions_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-definitions", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ListResponse[types.StackDefinition]{
			Data:       []types.StackDefinition{{Base: types.Base{ID: "1"}, Name: "def-1", Owner: "admin"}},
			Total:      1,
			Page:       1,
			PageSize:   20,
			TotalPages: 1,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ListDefinitions(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, resp.Total)
	assert.Len(t, resp.Data, 1)
	assert.Equal(t, "def-1", resp.Data[0].Name)
}

func TestListDefinitions_WithQueryParams(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "me", r.URL.Query().Get("owner"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ListResponse[types.StackDefinition]{})
	}))
	defer server.Close()

	c := New(server.URL)
	_, err := c.ListDefinitions(map[string]string{"owner": "me"})
	require.NoError(t, err)
}

func TestGetDefinition_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-definitions/5", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.StackDefinition{
			Base:          types.Base{ID: "5"},
			Name:          "api-service",
			Description:   "API stack",
			DefaultBranch: "main",
			Owner:         "admin",
			Charts: []types.ChartConfig{
				{Name: "api", RepoURL: "https://charts.example.com", ChartVersion: "2.0.0"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	def, err := c.GetDefinition("5")
	require.NoError(t, err)
	assert.Equal(t, "5", def.ID)
	assert.Equal(t, "api-service", def.Name)
	assert.Equal(t, "main", def.DefaultBranch)
	assert.Len(t, def.Charts, 1)
}

func TestGetDefinition_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "definition not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	def, err := c.GetDefinition("999")
	require.Error(t, err)
	assert.Nil(t, def)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestCreateDefinition_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-definitions", r.URL.Path)

		var body types.CreateDefinitionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "new-def", body.Name)
		assert.Equal(t, "A new definition", body.Description)

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.StackDefinition{
			Base:        types.Base{ID: "20"},
			Name:        "new-def",
			Description: "A new definition",
			Owner:       "admin",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	def, err := c.CreateDefinition(&types.CreateDefinitionRequest{
		Name:        "new-def",
		Description: "A new definition",
	})
	require.NoError(t, err)
	assert.Equal(t, "20", def.ID)
	assert.Equal(t, "new-def", def.Name)
}

func TestUpdateDefinition_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/stack-definitions/5", r.URL.Path)

		var body types.UpdateDefinitionRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "updated-name", body.Name)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.StackDefinition{
			Base: types.Base{ID: "5"},
			Name: "updated-name",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	def, err := c.UpdateDefinition("5", &types.UpdateDefinitionRequest{
		Name: "updated-name",
	})
	require.NoError(t, err)
	assert.Equal(t, "5", def.ID)
	assert.Equal(t, "updated-name", def.Name)
}

func TestDeleteDefinition_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/stack-definitions/5", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteDefinition("5")
	require.NoError(t, err)
}

func TestDeleteDefinition_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "definition not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteDefinition("999")
	require.Error(t, err)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestExportDefinition_Success(t *testing.T) {
	t.Parallel()
	exportJSON := `{"name":"exported-def","description":"test export","charts":[]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-definitions/5/export", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(exportJSON))
	}))
	defer server.Close()

	c := New(server.URL)
	data, err := c.ExportDefinition("5")
	require.NoError(t, err)
	assert.Equal(t, exportJSON, string(data))
}

func TestExportDefinition_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "definition not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	data, err := c.ExportDefinition("999")
	require.Error(t, err)
	assert.Nil(t, data)
}

func TestImportDefinition_Success(t *testing.T) {
	t.Parallel()
	importJSON := []byte(`{"name":"imported-def","description":"test import","charts":[]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-definitions/import", r.URL.Path)

		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.Contains(t, string(body), "imported-def")

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.StackDefinition{
			Base:        types.Base{ID: "50"},
			Name:        "imported-def",
			Description: "test import",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	def, err := c.ImportDefinition(importJSON)
	require.NoError(t, err)
	assert.Equal(t, "50", def.ID)
	assert.Equal(t, "imported-def", def.Name)
}

func TestImportDefinition_ServerError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "definition already exists"})
	}))
	defer server.Close()

	c := New(server.URL)
	def, err := c.ImportDefinition([]byte(`{"name":"dup"}`))
	require.Error(t, err)
	assert.Nil(t, def)
}

// ---------- Value Override client methods ----------

func TestListValueOverrides_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/overrides", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.ValueOverride{
			{ID: "1", StackInstanceID: "42", ChartConfigID: "1", Values: `{"replicas":3}`},
			{ID: "2", StackInstanceID: "42", ChartConfigID: "2", Values: `{"debug":true}`},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	overrides, err := c.ListValueOverrides("42")
	require.NoError(t, err)
	assert.Len(t, overrides, 2)
	assert.Equal(t, "1", overrides[0].ChartConfigID)
	assert.Equal(t, "2", overrides[1].ChartConfigID)
}

func TestListValueOverrides_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "instance not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	overrides, err := c.ListValueOverrides("999")
	require.Error(t, err)
	assert.Nil(t, overrides)
}

func TestGetValueOverride_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/overrides/1", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ValueOverride{
			ID: "1", StackInstanceID: "42", ChartConfigID: "1", Values: `{"replicas":3}`,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	override, err := c.GetValueOverride("42", "1")
	require.NoError(t, err)
	assert.Equal(t, "1", override.ChartConfigID)
	assert.Equal(t, "42", override.StackInstanceID)
	assert.Contains(t, override.Values, "replicas")
}

func TestGetValueOverride_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "override not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	override, err := c.GetValueOverride("42", "99")
	require.Error(t, err)
	assert.Nil(t, override)
}

func TestSetValueOverride_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/overrides/1", r.URL.Path)

		var body types.SetValueOverrideRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Contains(t, body.Values, "replicas")

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ValueOverride{
			ID: "1", StackInstanceID: "42", ChartConfigID: "1", Values: `replicas: 5`,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	override, err := c.SetValueOverride("42", "1", &types.SetValueOverrideRequest{
		Values: "replicas: 5\n",
	})
	require.NoError(t, err)
	assert.Equal(t, "1", override.ChartConfigID)
}

func TestSetValueOverride_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "set failed"})
	}))
	defer server.Close()

	c := New(server.URL)
	override, err := c.SetValueOverride("42", "1", &types.SetValueOverrideRequest{
		Values: "key: val\n",
	})
	require.Error(t, err)
	assert.Nil(t, override)
}

func TestDeleteValueOverride_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/overrides/1", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteValueOverride("42", "1")
	require.NoError(t, err)
}

func TestDeleteValueOverride_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "override not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteValueOverride("42", "99")
	require.Error(t, err)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

// ---------- Branch Override client methods ----------

func TestListBranchOverrides_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/branches", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.BranchOverride{
			{ID: "1", StackInstanceID: "42", ChartConfigID: "1", Branch: "feature/xyz"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	overrides, err := c.ListBranchOverrides("42")
	require.NoError(t, err)
	assert.Len(t, overrides, 1)
	assert.Equal(t, "feature/xyz", overrides[0].Branch)
}

func TestListBranchOverrides_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "instance not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	overrides, err := c.ListBranchOverrides("999")
	require.Error(t, err)
	assert.Nil(t, overrides)
}

func TestSetBranchOverride_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/branches/1", r.URL.Path)

		var body types.SetBranchOverrideRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "feature/new", body.Branch)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.BranchOverride{
			ID: "1", StackInstanceID: "42", ChartConfigID: "1", Branch: "feature/new",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	override, err := c.SetBranchOverride("42", "1", &types.SetBranchOverrideRequest{Branch: "feature/new"})
	require.NoError(t, err)
	assert.Equal(t, "feature/new", override.Branch)
}

func TestSetBranchOverride_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "set branch failed"})
	}))
	defer server.Close()

	c := New(server.URL)
	override, err := c.SetBranchOverride("42", "1", &types.SetBranchOverrideRequest{Branch: "main"})
	require.Error(t, err)
	assert.Nil(t, override)
}

func TestDeleteBranchOverride_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/branches/1", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteBranchOverride("42", "1")
	require.NoError(t, err)
}

func TestDeleteBranchOverride_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "branch override not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteBranchOverride("42", "99")
	require.Error(t, err)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

// ---------- Quota Override client methods ----------

func TestGetQuotaOverride_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/quota-overrides", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.QuotaOverride{
			StackInstanceID: "42", CPURequest: "100m", CPULimit: "500m",
			MemRequest: "128Mi", MemLimit: "512Mi",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	quota, err := c.GetQuotaOverride("42")
	require.NoError(t, err)
	assert.Equal(t, "42", quota.StackInstanceID)
	assert.Equal(t, "100m", quota.CPURequest)
	assert.Equal(t, "500m", quota.CPULimit)
	assert.Equal(t, "128Mi", quota.MemRequest)
	assert.Equal(t, "512Mi", quota.MemLimit)
}

func TestGetQuotaOverride_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "quota not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	quota, err := c.GetQuotaOverride("999")
	require.Error(t, err)
	assert.Nil(t, quota)
}

func TestSetQuotaOverride_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/quota-overrides", r.URL.Path)

		var body types.SetQuotaOverrideRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "200m", body.CPURequest)
		assert.Equal(t, "1Gi", body.MemLimit)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.QuotaOverride{
			StackInstanceID: "42", CPURequest: "200m", MemLimit: "1Gi",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	quota, err := c.SetQuotaOverride("42", &types.SetQuotaOverrideRequest{
		CPURequest: "200m", MemLimit: "1Gi",
	})
	require.NoError(t, err)
	assert.Equal(t, "200m", quota.CPURequest)
	assert.Equal(t, "1Gi", quota.MemLimit)
}

func TestSetQuotaOverride_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "set quota failed"})
	}))
	defer server.Close()

	c := New(server.URL)
	quota, err := c.SetQuotaOverride("42", &types.SetQuotaOverrideRequest{CPURequest: "100m"})
	require.Error(t, err)
	assert.Nil(t, quota)
}

func TestDeleteQuotaOverride_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/quota-overrides", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteQuotaOverride("42")
	require.NoError(t, err)
}

func TestDeleteQuotaOverride_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "quota not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteQuotaOverride("999")
	require.Error(t, err)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

// ---------- Values export and CompareInstances client methods ----------

func TestGetChartValues_Success(t *testing.T) {
	t.Parallel()
	const recorded = "replicaCount: 2\nimage:\n  tag: develop\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/values/3f2b8c1e-5a4d-4e6f-9a7b-1c2d3e4f5a6b", r.URL.Path)
		w.Header().Set("Content-Type", "application/x-yaml")
		w.Header().Set("Content-Disposition", `attachment; filename="my-stack-my-api-values.yaml"`)
		_, _ = w.Write([]byte(recorded))
	}))
	defer server.Close()

	c := New(server.URL)
	data, err := c.GetChartValues("42", "3f2b8c1e-5a4d-4e6f-9a7b-1c2d3e4f5a6b")
	require.NoError(t, err)
	assert.Equal(t, recorded, string(data))
}

func TestGetChartValues_ChartNotInDefinition(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"Chart not found in this stack definition"}`))
	}))
	defer server.Close()

	c := New(server.URL)
	data, err := c.GetChartValues("42", "99")
	require.Error(t, err)
	assert.Nil(t, data)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
	assert.Equal(t, "Chart not found in this stack definition", apiErr.Message)
}

func TestExportValues_ReturnsZipUnchanged(t *testing.T) {
	t.Parallel()
	zipBytes := []byte("PK\x03\x04 recorded zip payload \x00\x01")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/values", r.URL.Path)
		assert.Empty(t, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="my-stack-values.zip"; filename*=UTF-8''my-stack-values.zip`)
		_, _ = w.Write(zipBytes)
	}))
	defer server.Close()

	c := New(server.URL)
	data, filename, err := c.ExportValues("42")
	require.NoError(t, err)
	assert.Equal(t, zipBytes, data)
	assert.Equal(t, "my-stack-values.zip", filename)
}

func TestExportValues_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "Stack instance not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	data, _, err := c.ExportValues("999")
	require.Error(t, err)
	assert.Nil(t, data)
}

func TestCompareInstances_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/compare", r.URL.Path)
		assert.Equal(t, "42", r.URL.Query().Get("left"))
		assert.Equal(t, "43", r.URL.Query().Get("right"))
		w.WriteHeader(http.StatusOK)
		// Recorded shape of handlers.CompareInstancesResponse.
		_, _ = w.Write([]byte(`{
  "left": {"id": "42", "name": "stack-a", "definition_name": "example-dev", "branch": "main", "owner": "dev1"},
  "right": {"id": "43", "name": "stack-b", "definition_name": "example-dev", "branch": "feature/x", "owner": "dev2"},
  "charts": [
    {"chart_name": "my-api", "left_values": "replicaCount: 1\n", "right_values": "replicaCount: 2\n", "has_differences": true},
    {"chart_name": "my-db", "left_values": "a: 1\n", "right_values": "a: 1\n", "has_differences": false},
    {"chart_name": "my-extra", "left_values": null, "right_values": "b: 2\n", "has_differences": true}
  ]
}`))
	}))
	defer server.Close()

	c := New(server.URL)
	result, err := c.CompareInstances("42", "43")
	require.NoError(t, err)
	assert.Equal(t, "42", result.Left.ID)
	assert.Equal(t, "dev2", result.Right.Owner)
	require.Len(t, result.Charts, 3)
	assert.True(t, result.Charts[0].HasDifferences)
	require.NotNil(t, result.Charts[0].RightValues)
	assert.Equal(t, "replicaCount: 2\n", *result.Charts[0].RightValues)
	assert.False(t, result.Charts[1].HasDifferences)
	assert.Nil(t, result.Charts[2].LeftValues)
}

func TestCompareInstances_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "compare failed"})
	}))
	defer server.Close()

	c := New(server.URL)
	result, err := c.CompareInstances("42", "43")
	require.Error(t, err)
	assert.Nil(t, result)
}

// ---------- Bulk operations ----------

func TestBulkDeploy_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/bulk/deploy", r.URL.Path)
		// Backend's stack-instance bulk endpoints require `instance_ids` —
		// stubs decode into the matching wire type so the contract is
		// locked here, not just in live tests.
		var body types.BulkInstancesRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, []string{"1", "2", "3"}, body.InstanceIDs)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.BulkResponse{
			Results: []types.BulkOperationResult{
				{InstanceID: "1", Status: "success"},
				{InstanceID: "2", Status: "success"},
				{InstanceID: "3", Status: "error", Error: "not found"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkDeploy([]string{"1", "2", "3"})
	require.NoError(t, err)
	assert.Len(t, resp.Results, 3)
	assert.True(t, resp.Results[0].Success())
	assert.False(t, resp.Results[2].Success())
	assert.Equal(t, "not found", resp.Results[2].Error)
}

func TestBulkDeploy_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "unauthorized"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkDeploy([]string{"1", "2"})
	require.Error(t, err)
	assert.Nil(t, resp)
}

func TestBulkStop_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/bulk/stop", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.BulkResponse{
			Results: []types.BulkOperationResult{
				{InstanceID: "1", Status: "success"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkStop([]string{"1"})
	require.NoError(t, err)
	assert.Len(t, resp.Results, 1)
	assert.True(t, resp.Results[0].Success())
}

func TestBulkStop_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "server error"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkStop([]string{"1"})
	require.Error(t, err)
	assert.Nil(t, resp)
}

func TestBulkClean_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/bulk/clean", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.BulkResponse{
			Results: []types.BulkOperationResult{
				{InstanceID: "5", Status: "success"},
				{InstanceID: "6", Status: "success"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkClean([]string{"5", "6"})
	require.NoError(t, err)
	assert.Len(t, resp.Results, 2)
}

func TestBulkClean_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "forbidden"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkClean([]string{"5", "6"})
	require.Error(t, err)
	assert.Nil(t, resp)
}

func TestBulkDelete_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/bulk/delete", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.BulkResponse{
			Results: []types.BulkOperationResult{
				{InstanceID: "10", Status: "success"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkDelete([]string{"10"})
	require.NoError(t, err)
	assert.Len(t, resp.Results, 1)
	assert.True(t, resp.Results[0].Success())
}

func TestBulkDelete_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkDelete([]string{"999"})
	require.Error(t, err)
	assert.Nil(t, resp)
}

// ---------- Git operations ----------

func TestListGitBranches_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/git/branches", r.URL.Path)
		assert.Equal(t, "https://github.com/org/repo", r.URL.Query().Get("repo"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.GitBranch{
			{Name: "main", IsDefault: true},
			{Name: "develop", IsDefault: false},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	branches, err := c.ListGitBranches("https://github.com/org/repo")
	require.NoError(t, err)
	assert.Len(t, branches, 2)
	assert.Equal(t, "main", branches[0].Name)
	assert.True(t, branches[0].IsDefault)
}

func TestListGitBranches_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "repository not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	branches, err := c.ListGitBranches("https://github.com/org/nonexistent")
	require.Error(t, err)
	assert.Nil(t, branches)
}

func TestListGitBranches_Empty(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.GitBranch{})
	}))
	defer server.Close()

	c := New(server.URL)
	branches, err := c.ListGitBranches("https://github.com/org/empty")
	require.NoError(t, err)
	assert.Empty(t, branches)
}

func TestValidateGitBranch_Valid(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/git/validate-branch", r.URL.Path)
		assert.Equal(t, "https://github.com/org/repo", r.URL.Query().Get("repo"))
		assert.Equal(t, "main", r.URL.Query().Get("branch"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.GitValidateResponse{
			Valid:  true,
			Branch: "main",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ValidateGitBranch("https://github.com/org/repo", "main")
	require.NoError(t, err)
	assert.True(t, resp.Valid)
	assert.Equal(t, "main", resp.Branch)
}

func TestValidateGitBranch_Invalid(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"valid":false,"branch":"nonexistent"}`))
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ValidateGitBranch("https://github.com/org/repo", "nonexistent")
	require.NoError(t, err)
	assert.False(t, resp.Valid)
	assert.Equal(t, "nonexistent", resp.Branch)
}

func TestValidateGitBranch_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "internal error"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ValidateGitBranch("https://github.com/org/repo", "main")
	require.Error(t, err)
	assert.Nil(t, resp)
}

// ---------- Cluster operations ----------

func TestListClusters_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/clusters", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.Cluster{
			{ID: "1", Name: "dev-cluster", Status: "online"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ListClusters()
	require.NoError(t, err)
	assert.Len(t, resp, 1)
	assert.Equal(t, "dev-cluster", resp[0].Name)
}

func TestListClusters_Empty(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.Cluster{})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ListClusters()
	require.NoError(t, err)
	assert.Empty(t, resp)
}

func TestListClusters_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "unauthorized"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ListClusters()
	require.Error(t, err)
	assert.Nil(t, resp)
}

func TestGetCluster_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/clusters/1", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.Cluster{
			ID:        "1",
			Name:      "dev-cluster",
			Status:    "online",
			IsDefault: true,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	cluster, err := c.GetCluster("1")
	require.NoError(t, err)
	assert.Equal(t, "1", cluster.ID)
	assert.Equal(t, "dev-cluster", cluster.Name)
	assert.True(t, cluster.IsDefault)
}

func TestGetCluster_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "cluster not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	cluster, err := c.GetCluster("999")
	require.Error(t, err)
	assert.Nil(t, cluster)
}

func TestGetClusterHealth_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/health/summary", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ClusterHealthSummary{
			NodeCount:         3,
			ReadyNodeCount:    3,
			TotalCPU:          "8",
			TotalMemory:       "16Gi",
			AllocatableCPU:    "7",
			AllocatableMemory: "14Gi",
			NamespaceCount:    12,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	health, err := c.GetClusterHealth("1")
	require.NoError(t, err)
	assert.Equal(t, 3, health.NodeCount)
	assert.Equal(t, 3, health.ReadyNodeCount)
	assert.Equal(t, "7", health.AllocatableCPU)
	assert.Equal(t, "16Gi", health.TotalMemory)
	assert.Equal(t, 12, health.NamespaceCount)
}

func TestGetClusterHealth_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "cluster unreachable"})
	}))
	defer server.Close()

	c := New(server.URL)
	health, err := c.GetClusterHealth("1")
	require.Error(t, err)
	assert.Nil(t, health)
}

// ---------- cluster health (additional verbs) ----------

func TestTestClusterConnection_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/test", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ClusterTestConnectionResult{
			Status: "success", Message: "Connection successful", ServerVersion: "v1.29.4",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	result, err := c.TestClusterConnection("1")
	require.NoError(t, err)
	assert.Equal(t, "success", result.Status)
	assert.Equal(t, "v1.29.4", result.ServerVersion)
}

func TestTestClusterConnection_Unreachable(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Real backend wire shape for POST /clusters/:id/test on a 502:
		// {"status":"error","message":"..."} — NOT the generic {"error":"..."}
		// envelope. The client decoder must fall back to `message` so the
		// backend-provided context surfaces in the APIError.
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "error",
			"message": "Cluster is unreachable",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	result, err := c.TestClusterConnection("1")
	require.Error(t, err)
	assert.Nil(t, result)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Equal(t, "Cluster is unreachable", apiErr.Message,
		"client decoder must surface the backend `message` field, not the generic 'Bad Gateway' fallback")
	face := apiErr.UserFacingError()
	assert.Contains(t, face, "Server error")
	assert.Contains(t, face, "Cluster is unreachable")
}

func TestGetClusterNodes_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/health/nodes", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.ClusterNodeStatus{
			{
				Name:        "node-a",
				Status:      "Ready",
				PodCount:    14,
				Capacity:    types.ClusterResourceQuantity{CPU: "4", Memory: "8Gi", Pods: "110"},
				Allocatable: types.ClusterResourceQuantity{CPU: "3800m", Memory: "7Gi"},
				Conditions:  []types.ClusterNodeCondition{{Type: "Ready", Status: "True"}},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	nodes, err := c.GetClusterNodes("1")
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "node-a", nodes[0].Name)
	assert.Equal(t, "Ready", nodes[0].Status)
	assert.Equal(t, 14, nodes[0].PodCount)
	assert.Equal(t, "3800m", nodes[0].Allocatable.CPU)
}

func TestGetClusterNodes_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "cluster not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	nodes, err := c.GetClusterNodes("missing")
	require.Error(t, err)
	assert.Nil(t, nodes)
}

func TestGetClusterNamespaces_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/namespaces", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.ClusterNamespace{
			{Name: "stack-prod-web", Phase: "Active"},
			{Name: "stack-dev-api", Phase: "Active"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	ns, err := c.GetClusterNamespaces("1")
	require.NoError(t, err)
	require.Len(t, ns, 2)
	assert.Equal(t, "stack-prod-web", ns[0].Name)
}

func TestGetClusterUtilization_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/utilization", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ClusterUtilization{
			ClusterID: "1",
			Namespaces: []types.NamespaceResourceUsage{
				{Namespace: "stack-prod", CPUUsed: "1500m", CPULimit: "4", MemoryUsed: "2Gi", MemoryLimit: "8Gi", PodCount: 10, PodLimit: 50},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	util, err := c.GetClusterUtilization("1")
	require.NoError(t, err)
	require.NotNil(t, util)
	assert.Equal(t, "1", util.ClusterID)
	require.Len(t, util.Namespaces, 1)
	assert.Equal(t, "stack-prod", util.Namespaces[0].Namespace)
	assert.Equal(t, 10, util.Namespaces[0].PodCount)
}

// ---------- cluster quota ----------

func TestGetClusterQuota_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/quotas", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ClusterQuota{
			Base:      types.Base{ID: "q1"},
			ClusterID: "1",
			CPULimit:  "4", MemoryLimit: "16Gi", PodLimit: 50,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	quota, err := c.GetClusterQuota("1")
	require.NoError(t, err)
	assert.Equal(t, "q1", quota.ID)
	assert.Equal(t, "1", quota.ClusterID)
	assert.Equal(t, "4", quota.CPULimit)
	assert.Equal(t, 50, quota.PodLimit)
}

func TestGetClusterQuota_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "resource quota config not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	quota, err := c.GetClusterQuota("1")
	require.Error(t, err)
	assert.Nil(t, quota)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestSetClusterQuota_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/quotas", r.URL.Path)
		// Verify body shape — `pod_limit` must serialize even when 0 (backend
		// treats 0 as "no limit", not "field absent").
		var got types.SetClusterQuotaRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, "4", got.CPULimit)
		assert.Equal(t, 50, got.PodLimit)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.ClusterQuota{
			Base:      types.Base{ID: "q1"},
			ClusterID: "1",
			CPULimit:  got.CPULimit, PodLimit: got.PodLimit,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	quota, err := c.SetClusterQuota("1", &types.SetClusterQuotaRequest{
		CPULimit: "4", PodLimit: 50,
	})
	require.NoError(t, err)
	assert.Equal(t, "q1", quota.ID)
	assert.Equal(t, "4", quota.CPULimit)
	assert.Equal(t, 50, quota.PodLimit)
}

func TestSetClusterQuota_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "admin role required"})
	}))
	defer server.Close()

	c := New(server.URL)
	quota, err := c.SetClusterQuota("1", &types.SetClusterQuotaRequest{CPULimit: "4"})
	require.Error(t, err)
	assert.Nil(t, quota)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.Contains(t, apiErr.UserFacingError(), "Permission denied")
}

func TestDeleteClusterQuota_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/quotas", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.DeleteClusterQuota("1"))
}

func TestDeleteClusterQuota_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "admin role required"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteClusterQuota("1")
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

// ---------- cleanup policies ----------

func TestListCleanupPolicies_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/admin/cleanup-policies", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.CleanupPolicy{
			{Base: types.Base{ID: "1"}, Name: "p1", Action: "stop", Condition: "idle_days:7", Schedule: "0 2 * * *", ClusterID: "all", Enabled: true},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	policies, err := c.ListCleanupPolicies()
	require.NoError(t, err)
	require.Len(t, policies, 1)
	assert.Equal(t, "p1", policies[0].Name)
}

func TestListCleanupPolicies_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "admin role required"})
	}))
	defer server.Close()

	c := New(server.URL)
	policies, err := c.ListCleanupPolicies()
	require.Error(t, err)
	assert.Nil(t, policies)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestCreateCleanupPolicy_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/admin/cleanup-policies", r.URL.Path)
		var got types.CreateCleanupPolicyRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, "p1", got.Name)
		assert.Equal(t, "all", got.ClusterID)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(types.CleanupPolicy{
			Base:      types.Base{ID: "99"},
			Name:      got.Name,
			ClusterID: got.ClusterID,
			Action:    got.Action,
			Condition: got.Condition,
			Schedule:  got.Schedule,
			Enabled:   got.Enabled,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.CreateCleanupPolicy(&types.CreateCleanupPolicyRequest{
		Name: "p1", ClusterID: "all", Action: "stop",
		Condition: "idle_days:7", Schedule: "0 2 * * *", Enabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, "99", got.ID)
	assert.Equal(t, "p1", got.Name)
}

func TestUpdateCleanupPolicy_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/admin/cleanup-policies/1", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.CleanupPolicy{
			Base:      types.Base{ID: "1"},
			Name:      "p1-updated",
			ClusterID: "all",
			Action:    "stop",
			Condition: "idle_days:14",
			Schedule:  "0 4 * * *",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.UpdateCleanupPolicy("1", &types.UpdateCleanupPolicyRequest{
		Name: "p1-updated", ClusterID: "all", Action: "stop",
		Condition: "idle_days:14", Schedule: "0 4 * * *",
	})
	require.NoError(t, err)
	assert.Equal(t, "p1-updated", got.Name)
}

func TestDeleteCleanupPolicy_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/admin/cleanup-policies/1", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.DeleteCleanupPolicy("1"))
}

func TestRunCleanupPolicy_DryRun(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/admin/cleanup-policies/1/run", r.URL.Path)
		assert.Equal(t, "true", r.URL.Query().Get("dry_run"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.CleanupResult{
			{InstanceID: "i1", Action: "stop", Status: "dry_run"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	results, err := c.RunCleanupPolicy("1", true)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "dry_run", results[0].Status)
}

func TestRunCleanupPolicy_RealRun(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.URL.Query().Get("dry_run"), "real run must omit dry_run query param")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.CleanupResult{
			{InstanceID: "i1", Action: "stop", Status: "success"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	results, err := c.RunCleanupPolicy("1", false)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "success", results[0].Status)
}

func TestRunCleanupPolicy_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "admin role required"})
	}))
	defer server.Close()

	c := New(server.URL)
	results, err := c.RunCleanupPolicy("1", false)
	require.Error(t, err)
	assert.Nil(t, results)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestDeleteCleanupPolicy_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "cleanup policy not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteCleanupPolicy("missing")
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

// ---------- users + auth register ----------

func TestRegister_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/auth/register", r.URL.Path)
		var got types.RegisterRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, "alice", got.Username)
		assert.Equal(t, "strongpass!", got.Password)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(types.User{
			Base: types.Base{ID: "new-id"}, Username: got.Username, Role: "user",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	user, err := c.Register(&types.RegisterRequest{Username: "alice", Password: "strongpass!"})
	require.NoError(t, err)
	assert.Equal(t, "new-id", user.ID)
}

func TestRegister_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "Registration is disabled"})
	}))
	defer server.Close()

	c := New(server.URL)
	user, err := c.Register(&types.RegisterRequest{Username: "alice", Password: "strongpass!"})
	require.Error(t, err)
	assert.Nil(t, user)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestListUsers_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/users", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.User{
			{Base: types.Base{ID: "u1"}, Username: "alice", Role: "admin"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	users, err := c.ListUsers()
	require.NoError(t, err)
	require.Len(t, users, 1)
	assert.Equal(t, "alice", users[0].Username)
}

func TestListUsers_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "admin role required"})
	}))
	defer server.Close()

	c := New(server.URL)
	users, err := c.ListUsers()
	require.Error(t, err)
	assert.Nil(t, users)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestDeleteUser_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/users/u1", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.DeleteUser("u1"))
}

func TestDeleteUser_SelfRejected(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "Cannot delete your own account"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteUser("self-id")
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
}

func TestDisableUser_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/users/u1/disable", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "ok"})
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.DisableUser("u1"))
}

func TestEnableUser_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/users/u1/enable", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "ok"})
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.EnableUser("u1"))
}

func TestResetUserPassword_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/users/u1/password", r.URL.Path)
		var got types.ResetPasswordRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, "strongpass!", got.Password)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "ok"})
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.ResetUserPassword("u1", "strongpass!"))
}

func TestResetUserPassword_NonLocalRejected(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "Cannot reset password for non-local user"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.ResetUserPassword("u1", "strongpass!")
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
}

func TestChangeUserRole_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/users/u1/role", r.URL.Path)
		var got types.ChangeRoleRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, "devops", got.Role)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.ChangeRoleResponse{ID: "u1", OldRole: "user", NewRole: "devops", Changed: true, Message: "Role changed"})
	}))
	defer server.Close()

	resp, err := New(server.URL).ChangeUserRole("u1", "devops")
	require.NoError(t, err)
	assert.Equal(t, &types.ChangeRoleResponse{ID: "u1", OldRole: "user", NewRole: "devops", Changed: true, Message: "Role changed"}, resp)
}

func TestChangeUserRole_ServerRules(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		status  int
		message string
		want    string
	}{
		{"own role", http.StatusForbidden, "Cannot change your own role", "Permission denied. (server: Cannot change your own role)"},
		{"sso user", http.StatusConflict, "Role is managed by the identity provider", "Conflict: Role is managed by the identity provider"},
		{"last admin", http.StatusConflict, "The last enabled admin cannot be demoted, disabled or deleted", "Conflict: The last enabled admin cannot be demoted, disabled or deleted"},
		{"invalid role", http.StatusBadRequest, "Role must be one of: user, devops, admin", "Role must be one of: user, devops, admin"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: tt.message})
			}))
			defer server.Close()

			_, err := New(server.URL).ChangeUserRole("u1", "admin")
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tt.status, apiErr.StatusCode)
			assert.Equal(t, tt.want, err.Error())
		})
	}
}

// TestUserAuthClient_APIErrorMatrix asserts every new user/auth client
// method surfaces 401/404/500 as a *APIError with the right StatusCode.
// Genuinely homogeneous error-mapping cases — table-driven is the right
// fit per tests.instructions.md.
func TestUserAuthClient_APIErrorMatrix(t *testing.T) {
	t.Parallel()
	statuses := []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError}
	calls := []struct {
		name string
		call func(c *Client) error
	}{
		{"Register", func(c *Client) error {
			_, err := c.Register(&types.RegisterRequest{Username: "x", Password: "strongpass!"})
			return err
		}},
		{"ListUsers", func(c *Client) error {
			_, err := c.ListUsers()
			return err
		}},
		{"DeleteUser", func(c *Client) error { return c.DeleteUser("u1") }},
		{"DisableUser", func(c *Client) error { return c.DisableUser("u1") }},
		{"EnableUser", func(c *Client) error { return c.EnableUser("u1") }},
		{"ResetUserPassword", func(c *Client) error { return c.ResetUserPassword("u1", "strongpass!") }},
		{"ChangeUserRole", func(c *Client) error {
			_, err := c.ChangeUserRole("u1", "devops")
			return err
		}},
	}

	for _, call := range calls {
		call := call
		for _, status := range statuses {
			status := status
			name := fmt.Sprintf("%s_%d", call.name, status)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "x"})
				}))
				defer server.Close()

				c := New(server.URL)
				err := call.call(c)
				require.Error(t, err, "%s: expected non-nil error for status %d", name, status)
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr, "%s: error must wrap *APIError", name)
				assert.Equal(t, status, apiErr.StatusCode, "%s: status code mismatch", name)
			})
		}
	}
}

// ---------- api keys ----------

func TestListAPIKeys_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/users/u1/api-keys", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.APIKey{
			{ID: "k1", UserID: "u1", Name: "ci", Prefix: "0123456789abcdef"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	keys, err := c.ListAPIKeys("u1")
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "ci", keys[0].Name)
	assert.Equal(t, "0123456789abcdef", keys[0].Prefix)
}

func TestCreateAPIKey_ReturnsRawKeyOnce(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/users/u1/api-keys", r.URL.Path)
		var got types.CreateAPIKeyRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, "ci", got.Name)
		require.NotNil(t, got.ExpiresInDays)
		assert.Equal(t, 90, *got.ExpiresInDays)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(types.CreateAPIKeyResponse{
			ID:     "new-id",
			Name:   got.Name,
			Prefix: "abcdef0123456789",
			RawKey: "sk_deadbeefcafebabe",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	days := 90
	resp, err := c.CreateAPIKey("u1", &types.CreateAPIKeyRequest{Name: "ci", ExpiresInDays: &days})
	require.NoError(t, err)
	assert.Equal(t, "new-id", resp.ID)
	assert.Equal(t, "sk_deadbeefcafebabe", resp.RawKey, "raw key must be surfaced on create")
}

func TestCreateAPIKey_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "Forbidden"})
	}))
	defer server.Close()

	c := New(server.URL)
	days := 30
	resp, err := c.CreateAPIKey("other-user", &types.CreateAPIKeyRequest{Name: "x", ExpiresInDays: &days})
	require.Error(t, err)
	assert.Nil(t, resp)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestDeleteAPIKey_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/users/u1/api-keys/k1", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.DeleteAPIKey("u1", "k1"))
}

func TestDeleteAPIKey_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "API key not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteAPIKey("u1", "missing")
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

// TestAPIKeyClient_DoesNotLogRawKey asserts the documented security contract:
// the debug writer never sees the raw API key, even when the create response
// includes it in the body. The current do() implementation logs only the
// request line + a small set of headers (with masking), never the body.
func TestAPIKeyClient_DoesNotLogRawKey(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(types.CreateAPIKeyResponse{
			ID: "id", Name: "n", Prefix: "p", RawKey: "sk_secret-should-never-leak",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	var dbg strings.Builder
	c.Debug = true
	c.DebugWriter = &dbg

	days := 30
	resp, err := c.CreateAPIKey("u1", &types.CreateAPIKeyRequest{Name: "n", ExpiresInDays: &days})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.NotContains(t, dbg.String(), "sk_secret-should-never-leak",
		"debug log must NEVER contain the raw API key")
	assert.NotContains(t, dbg.String(), "secret-should-never-leak",
		"debug log must not contain any part of the raw key")
}

func TestAPIKeyClient_APIErrorMatrix(t *testing.T) {
	t.Parallel()
	statuses := []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError}
	days := 30
	calls := []struct {
		name string
		call func(c *Client) error
	}{
		{"List", func(c *Client) error { _, err := c.ListAPIKeys("u1"); return err }},
		{"Create", func(c *Client) error {
			_, err := c.CreateAPIKey("u1", &types.CreateAPIKeyRequest{Name: "x", ExpiresInDays: &days})
			return err
		}},
		{"Delete", func(c *Client) error { return c.DeleteAPIKey("u1", "k1") }},
	}
	for _, call := range calls {
		call := call
		for _, status := range statuses {
			status := status
			t.Run(fmt.Sprintf("%s_%d", call.name, status), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "x"})
				}))
				defer server.Close()
				c := New(server.URL)
				err := call.call(c)
				require.Error(t, err)
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, status, apiErr.StatusCode)
			})
		}
	}
}

// ---------- analytics ----------

func TestGetAnalyticsOverview_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/analytics/overview", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.AnalyticsOverview{
			RunningInstances: 3, TotalDefinitions: 5, TotalDeploys: 42,
			TotalInstances: 10, TotalTemplates: 7, TotalUsers: 4,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.GetAnalyticsOverview()
	require.NoError(t, err)
	assert.Equal(t, 42, got.TotalDeploys)
	assert.Equal(t, 7, got.TotalTemplates)
}

func TestGetAnalyticsOverview_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "devops role required"})
	}))
	defer server.Close()

	c := New(server.URL)
	overview, err := c.GetAnalyticsOverview()
	require.Error(t, err)
	assert.Nil(t, overview)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestGetAnalyticsTemplates_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/analytics/templates", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.TemplateStats{
			{TemplateID: "t1", TemplateName: "nginx", DeployCount: 8, SuccessCount: 7, SuccessRate: 87.5},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	stats, err := c.GetAnalyticsTemplates()
	require.NoError(t, err)
	require.Len(t, stats, 1)
	assert.Equal(t, "nginx", stats[0].TemplateName)
	assert.InDelta(t, 87.5, stats[0].SuccessRate, 0.001)
}

func TestGetAnalyticsUsers_AdminForbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/analytics/users", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "admin role required"})
	}))
	defer server.Close()

	c := New(server.URL)
	stats, err := c.GetAnalyticsUsers()
	require.Error(t, err)
	assert.Nil(t, stats)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestGetAnalyticsUsers_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/analytics/users", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.UserStats{
			{UserID: "u1", Username: "alice", InstanceCount: 3, DeployCount: 12},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	stats, err := c.GetAnalyticsUsers()
	require.NoError(t, err)
	require.Len(t, stats, 1)
	assert.Equal(t, "alice", stats[0].Username)
}

func TestAnalyticsClient_APIErrorMatrix(t *testing.T) {
	t.Parallel()
	statuses := []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError}
	calls := []struct {
		name string
		call func(c *Client) error
	}{
		{"Overview", func(c *Client) error { _, err := c.GetAnalyticsOverview(); return err }},
		{"Templates", func(c *Client) error { _, err := c.GetAnalyticsTemplates(); return err }},
		{"Users", func(c *Client) error { _, err := c.GetAnalyticsUsers(); return err }},
	}
	for _, call := range calls {
		call := call
		for _, status := range statuses {
			status := status
			t.Run(fmt.Sprintf("%s_%d", call.name, status), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "x"})
				}))
				defer server.Close()
				c := New(server.URL)
				err := call.call(c)
				require.Error(t, err)
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, status, apiErr.StatusCode)
			})
		}
	}
}

// ---------- audit logs ----------

func TestListAuditLogs_NoFilters(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/audit-logs", r.URL.Path)
		assert.Empty(t, r.URL.RawQuery, "no filters → no query string")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.PaginatedAuditLogs{
			Data:  []types.AuditLogEntry{{ID: "a1", Action: "stack.deploy"}},
			Total: 1, Limit: 25,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.ListAuditLogs(types.AuditLogListParams{})
	require.NoError(t, err)
	require.Len(t, got.Data, 1)
	assert.Equal(t, "a1", got.Data[0].ID)
}

func TestListAuditLogs_ForwardsFilters(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "u-1", q.Get("user_id"))
		assert.Equal(t, "stack.deploy", q.Get("action"))
		assert.Equal(t, "stack", q.Get("entity_type"))
		assert.Equal(t, "s-9", q.Get("entity_id"))
		assert.Equal(t, "cur-x", q.Get("cursor"))
		assert.Equal(t, "100", q.Get("limit"))
		assert.Equal(t, "50", q.Get("offset"))
		assert.Equal(t, start.Format(time.RFC3339), q.Get("start_date"))
		assert.Equal(t, end.Format(time.RFC3339), q.Get("end_date"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	c := New(server.URL)
	_, err := c.ListAuditLogs(types.AuditLogListParams{
		UserID: "u-1", Action: "stack.deploy", EntityType: "stack", EntityID: "s-9",
		Cursor: "cur-x", Limit: 100, Offset: 50,
		StartDate: &start, EndDate: &end,
	})
	require.NoError(t, err)
}

// username and api_key_id are filters of k8s-stack-manager v0.18.0; list and
// export build their query with the same function.
func TestAuditLogs_ForwardsUsernameAndAPIKeyID(t *testing.T) {
	t.Parallel()
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		q := r.URL.Query()
		assert.Equal(t, "alice", q.Get("username"))
		assert.Equal(t, "k-9", q.Get("api_key_id"))
		assert.Empty(t, q.Get("user_id"), "an unset filter is not sent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	c := New(server.URL)
	p := types.AuditLogListParams{Username: "alice", APIKeyID: "k-9"}
	_, err := c.ListAuditLogs(p)
	require.NoError(t, err)
	_, err = c.ExportAuditLogs("json", p)
	require.NoError(t, err)
	assert.Equal(t, []string{"/api/v1/audit-logs", "/api/v1/audit-logs/export"}, paths)
}

func TestExportAuditLogs_CSVStreamsRawBody(t *testing.T) {
	t.Parallel()
	// Build a CSV that exercises the standard CSV quoting tokens: embedded
	// commas, embedded newlines, embedded double quotes. The client must
	// return the body byte-for-byte so the on-disk CSV remains valid.
	csv := "ID,Details\r\n" +
		"a1,\"value,with,commas\"\r\n" +
		"a2,\"line1\nline2\"\r\n" +
		"a3,\"quote\"\"inside\"\r\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/audit-logs/export", r.URL.Path)
		assert.Equal(t, "csv", r.URL.Query().Get("format"))
		w.Header().Set("Content-Type", "text/csv")
		_, _ = w.Write([]byte(csv))
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.ExportAuditLogs("csv", types.AuditLogListParams{})
	require.NoError(t, err)
	assert.Equal(t, csv, string(got), "client must stream raw bytes — no re-encoding")
}

func TestExportAuditLogs_JSONStreamsRawBody(t *testing.T) {
	t.Parallel()
	body := []byte(`[{"id":"a1","action":"stack.deploy"},{"id":"a2","action":"stack.stop"}]`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "json", r.URL.Query().Get("format"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.ExportAuditLogs("json", types.AuditLogListParams{})
	require.NoError(t, err)
	assert.Equal(t, body, got)
}

func TestExportAuditLogs_Forbidden(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "csv", r.URL.Query().Get("format"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "admin role required"})
	}))
	defer server.Close()

	c := New(server.URL)
	data, err := c.ExportAuditLogs("csv", types.AuditLogListParams{})
	require.Error(t, err)
	assert.Nil(t, data)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestAuditLogsClient_APIErrorMatrix(t *testing.T) {
	t.Parallel()
	statuses := []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError}
	calls := []struct {
		name string
		call func(c *Client) error
	}{
		{"List", func(c *Client) error { _, err := c.ListAuditLogs(types.AuditLogListParams{}); return err }},
		{"ExportJSON", func(c *Client) error { _, err := c.ExportAuditLogs("json", types.AuditLogListParams{}); return err }},
		{"ExportCSV", func(c *Client) error { _, err := c.ExportAuditLogs("csv", types.AuditLogListParams{}); return err }},
	}
	for _, call := range calls {
		call := call
		for _, status := range statuses {
			status := status
			t.Run(fmt.Sprintf("%s_%d", call.name, status), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "x"})
				}))
				defer server.Close()
				c := New(server.URL)
				err := call.call(c)
				require.Error(t, err)
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, status, apiErr.StatusCode)
			})
		}
	}
}

// ---------- notifications ----------

func TestListNotifications_NoFilters(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/notifications", r.URL.Path)
		assert.Empty(t, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.PaginatedNotifications{
			Notifications: []types.Notification{{ID: "n1", Type: "deployment.error"}},
			Total:         1, UnreadCount: 1,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.ListNotifications(NotificationListParams{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.UnreadCount)
	require.Len(t, got.Notifications, 1)
	assert.Equal(t, "n1", got.Notifications[0].ID)
}

func TestListNotifications_ForwardsFilters(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "true", q.Get("unread_only"))
		assert.Equal(t, "50", q.Get("limit"))
		assert.Equal(t, "10", q.Get("offset"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	c := New(server.URL)
	_, err := c.ListNotifications(NotificationListParams{UnreadOnly: true, Limit: 50, Offset: 10})
	require.NoError(t, err)
}

func TestCountUnreadNotifications_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/notifications/count", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"unread_count":42}`))
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.CountUnreadNotifications()
	require.NoError(t, err)
	assert.Equal(t, int64(42), got)
}

func TestUnreadNotificationCount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want types.UnreadCountResponse
	}{
		{name: "exact", body: `{"unread_count":42,"unread_count_capped":false}`, want: types.UnreadCountResponse{UnreadCount: 42}},
		{name: "capped", body: `{"unread_count":1000,"unread_count_capped":true}`, want: types.UnreadCountResponse{UnreadCount: 1000, UnreadCountCapped: true}},
		{name: "older server without the flag", body: `{"unread_count":5}`, want: types.UnreadCountResponse{UnreadCount: 5}},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/notifications/count", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			got, err := New(server.URL).UnreadNotificationCount()
			require.NoError(t, err)
			assert.Equal(t, tt.want, *got)
		})
	}
}

func TestMarkNotificationAsRead_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/notifications/n1/read", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.MarkNotificationAsRead("n1"))
}

func TestMarkAllNotificationsAsRead_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/notifications/read-all", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.MarkAllNotificationsAsRead())
}

func TestGetNotificationPreferences_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/notifications/preferences", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.NotificationPreference{
			{EventType: "deployment.error", Enabled: true, Channel: "in_app"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.GetNotificationPreferences()
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "deployment.error", got[0].EventType)
}

func TestUpdateNotificationPreferences_RoundTrip(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/notifications/preferences", r.URL.Path)
		var got []types.NotificationPreference
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		require.Len(t, got, 1)
		assert.Equal(t, "deployment.error", got[0].EventType)
		assert.True(t, got[0].Enabled)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(got)
	}))
	defer server.Close()

	c := New(server.URL)
	updated, err := c.UpdateNotificationPreferences([]types.NotificationPreference{
		{EventType: "deployment.error", Enabled: true, Channel: "in_app"},
	})
	require.NoError(t, err)
	require.Len(t, updated, 1)
}

func TestNotificationsClient_APIErrorMatrix(t *testing.T) {
	t.Parallel()
	statuses := []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError}
	calls := []struct {
		name string
		call func(c *Client) error
	}{
		{"List", func(c *Client) error { _, err := c.ListNotifications(NotificationListParams{}); return err }},
		{"Count", func(c *Client) error { _, err := c.CountUnreadNotifications(); return err }},
		{"MarkAsRead", func(c *Client) error { return c.MarkNotificationAsRead("n1") }},
		{"MarkAllAsRead", func(c *Client) error { return c.MarkAllNotificationsAsRead() }},
		{"GetPrefs", func(c *Client) error { _, err := c.GetNotificationPreferences(); return err }},
		{"UpdatePrefs", func(c *Client) error {
			_, err := c.UpdateNotificationPreferences([]types.NotificationPreference{{EventType: "x", Enabled: true}})
			return err
		}},
	}
	for _, call := range calls {
		call := call
		for _, status := range statuses {
			status := status
			t.Run(fmt.Sprintf("%s_%d", call.name, status), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "x"})
				}))
				defer server.Close()
				c := New(server.URL)
				err := call.call(c)
				require.Error(t, err)
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, status, apiErr.StatusCode)
			})
		}
	}
}

// ---------- favorites ----------

func TestListFavorites_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/favorites", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.Favorite{
			{ID: "f1", EntityType: "definition", EntityID: "42"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.ListFavorites()
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "definition", got[0].EntityType)
}

func TestAddFavorite_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/favorites", r.URL.Path)
		var req types.AddFavoriteRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "definition", req.EntityType)
		assert.Equal(t, "42", req.EntityID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(types.Favorite{ID: "f1", EntityType: req.EntityType, EntityID: req.EntityID})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.AddFavorite(types.AddFavoriteRequest{EntityType: "definition", EntityID: "42"})
	require.NoError(t, err)
	assert.Equal(t, "f1", got.ID)
}

// TestAddFavorite_IdempotentReAdd locks in the acceptance criterion: the
// backend returns 201 + existing row for a duplicate add (no 409/500),
// and the client surfaces that as nil error.
func TestAddFavorite_IdempotentReAdd(t *testing.T) {
	t.Parallel()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(types.Favorite{ID: "f1", EntityType: "definition", EntityID: "42"})
	}))
	defer server.Close()

	c := New(server.URL)
	for i := 0; i < 3; i++ {
		_, err := c.AddFavorite(types.AddFavoriteRequest{EntityType: "definition", EntityID: "42"})
		require.NoError(t, err)
	}
	assert.Equal(t, int32(3), atomic.LoadInt32(&calls))
}

func TestRemoveFavorite_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/favorites/definition/42", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.RemoveFavorite("definition", "42"))
}

// TestRemoveFavorite_IdempotentMissing covers the backend's documented
// behaviour of returning 204 even when the row doesn't exist.
func TestRemoveFavorite_IdempotentMissing(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	require.NoError(t, c.RemoveFavorite("definition", "missing"))
}

func TestFavoritesClient_APIErrorMatrix(t *testing.T) {
	t.Parallel()
	statuses := []int{http.StatusUnauthorized, http.StatusBadRequest, http.StatusInternalServerError}
	calls := []struct {
		name string
		call func(c *Client) error
	}{
		{"List", func(c *Client) error { _, err := c.ListFavorites(); return err }},
		{"Add", func(c *Client) error {
			_, err := c.AddFavorite(types.AddFavoriteRequest{EntityType: "definition", EntityID: "1"})
			return err
		}},
		{"Remove", func(c *Client) error { return c.RemoveFavorite("definition", "1") }},
	}
	for _, call := range calls {
		call := call
		for _, status := range statuses {
			status := status
			t.Run(fmt.Sprintf("%s_%d", call.name, status), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(types.ErrorResponse{Error: "x"})
				}))
				defer server.Close()
				c := New(server.URL)
				err := call.call(c)
				require.Error(t, err)
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, status, apiErr.StatusCode)
			})
		}
	}
}

// ---------- git providers ----------

func TestListGitProviders_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/git/providers", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.GitProvider{
			{Type: "azure_devops", Available: true},
			{Type: "gitlab", Available: false},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	got, err := c.ListGitProviders()
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "azure_devops", got[0].Type)
	assert.True(t, got[0].Available)
	assert.False(t, got[1].Available)
}

func TestListGitProviders_APIError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"db down"}`))
	}))
	defer server.Close()

	c := New(server.URL)
	_, err := c.ListGitProviders()
	require.Error(t, err)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
}

// ---------- shared values ----------

func TestListSharedValues_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/shared-values", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]types.SharedValues{
			{Base: types.Base{ID: "5"}, ClusterID: "1", Name: "defaults", Values: "key: val\n"},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	sv, err := c.ListSharedValues("1")
	require.NoError(t, err)
	require.Len(t, sv, 1)
	assert.Equal(t, "defaults", sv[0].Name)
}

func TestListSharedValues_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "cluster not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	sv, err := c.ListSharedValues("999")
	require.Error(t, err)
	assert.Nil(t, sv)
}

func TestSetSharedValues_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/shared-values", r.URL.Path)

		var body types.SetSharedValuesRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "defaults", body.Name)
		assert.Contains(t, body.Values, "storageClass")

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.SharedValues{
			Base: types.Base{ID: "5"}, ClusterID: "1", Name: "defaults",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	sv, err := c.SetSharedValues("1", &types.SetSharedValuesRequest{
		Name:   "defaults",
		Values: "persistence:\n  storageClass: local-path\n",
	})
	require.NoError(t, err)
	assert.Equal(t, "5", sv.ID)
}

func TestSetSharedValues_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "set failed"})
	}))
	defer server.Close()

	c := New(server.URL)
	sv, err := c.SetSharedValues("1", &types.SetSharedValuesRequest{
		Name: "test", Values: "key: val\n",
	})
	require.Error(t, err)
	assert.Nil(t, sv)
}

func TestDeleteSharedValues_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/clusters/1/shared-values/5", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteSharedValues("1", "5")
	require.NoError(t, err)
}

func TestDeleteSharedValues_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteSharedValues("1", "999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// ---------- malformed / empty response body ----------

func TestClient_MalformedJSON(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`not json at all`))
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.ListStacks(nil)
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "decoding response")
}

func TestClient_EmptyResponseBody(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// Write nothing — empty body
	}))
	defer server.Close()

	c := New(server.URL)
	stack, err := c.GetStack("1")
	require.Error(t, err)
	assert.Nil(t, stack)
	assert.Contains(t, err.Error(), "unexpected empty response body")
}

// ---------- Deployment history, rollback, and history-values client methods ----------

func TestGetDeploymentHistory_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/deploy-log", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.DeploymentLogResult{
			Data: []types.DeploymentLog{
				{ID: "300", InstanceID: "42", Action: "deploy", Status: "completed"},
				{ID: "299", InstanceID: "42", Action: "rollback", Status: "completed"},
			},
			Total:      2,
			NextCursor: "",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	result, err := c.GetDeploymentHistory("42", nil)
	require.NoError(t, err)
	assert.Len(t, result.Data, 2)
	assert.Equal(t, int64(2), result.Total)
	assert.Equal(t, "300", result.Data[0].ID)
	assert.Equal(t, "rollback", result.Data[1].Action)
}

func TestGetDeploymentHistory_WithParams(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/stack-instances/42/deploy-log", r.URL.Path)
		assert.Equal(t, "10", r.URL.Query().Get("limit"))
		assert.Equal(t, "cursor-abc", r.URL.Query().Get("cursor"))
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.DeploymentLogResult{
			Data:       []types.DeploymentLog{{ID: "301", Action: "deploy", Status: "started"}},
			Total:      1,
			NextCursor: "cursor-def",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	result, err := c.GetDeploymentHistory("42", map[string]string{
		"limit":  "10",
		"cursor": "cursor-abc",
	})
	require.NoError(t, err)
	assert.Len(t, result.Data, 1)
	assert.Equal(t, "cursor-def", result.NextCursor)
}

func TestRollbackStack_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/rollback", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.RollbackResponse{
			LogID:   "400",
			Message: "Rollback started",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.RollbackStack("42", &types.RollbackRequest{})
	require.NoError(t, err)
	assert.Equal(t, "400", resp.LogID)
	assert.Equal(t, "Rollback started", resp.Message)
}

func TestRollbackStack_WithTargetLog(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/rollback", r.URL.Path)

		var body types.RollbackRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "prev-log-123", body.TargetLogID)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.RollbackResponse{
			LogID:   "401",
			Message: "Rollback to prev-log-123 started",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.RollbackStack("42", &types.RollbackRequest{TargetLogID: "prev-log-123"})
	require.NoError(t, err)
	assert.Equal(t, "401", resp.LogID)
}

func TestGetDeployLogValues_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/stack-instances/42/deploy-log/300/values", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.DeployLogValuesResponse{
			LogID: "300",
			Values: map[string]interface{}{
				"frontend": map[string]interface{}{"replicas": float64(3)},
				"backend":  map[string]interface{}{"replicas": float64(1)},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.GetDeployLogValues("42", "300")
	require.NoError(t, err)
	assert.Equal(t, "300", resp.LogID)
	assert.Contains(t, resp.Values, "frontend")
	assert.Contains(t, resp.Values, "backend")
}

func TestGetDeployLogValues_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/stack-instances/42/deploy-log/999/values", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "log entry not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.GetDeployLogValues("42", "999")
	require.Error(t, err)
	assert.Nil(t, resp)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
	assert.Equal(t, "log entry not found", apiErr.Message)
}

// ---------- Debug logging ----------

func TestDebug_LogsRequestAndResponse(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{})
	}))
	defer server.Close()

	var debugBuf strings.Builder
	c := New(server.URL)
	c.Debug = true
	c.DebugWriter = &debugBuf

	var result map[string]string
	err := c.Get("/test", &result)
	require.NoError(t, err)

	output := debugBuf.String()
	assert.Contains(t, output, "→ GET")
	assert.Contains(t, output, "/test")
	assert.Contains(t, output, "← 200 OK")
}

func TestDebug_LogsConnectionError(t *testing.T) {
	t.Parallel()
	var debugBuf strings.Builder
	c := New("http://127.0.0.1:1")
	c.Debug = true
	c.DebugWriter = &debugBuf

	var result map[string]string
	_ = c.Get("/test", &result)

	output := debugBuf.String()
	assert.Contains(t, output, "→ GET")
	assert.Contains(t, output, "✗")
}

// ---------- Retry logic ----------

func TestRetry_RetriesOnTransientError(t *testing.T) {
	t.Parallel()
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(types.ErrorResponse{Error: "temporarily down"})
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"ok": "true"})
	}))
	defer server.Close()

	c := New(server.URL)
	c.RetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	var result map[string]string
	err := c.Get("/test", &result)
	require.NoError(t, err)
	assert.Equal(t, 3, attempts)
	assert.Equal(t, "true", result["ok"])
}

func TestRetry_NoRetryOnPost(t *testing.T) {
	t.Parallel()
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "down"})
	}))
	defer server.Close()

	c := New(server.URL)
	c.RetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	var result map[string]string
	err := c.Post("/test", nil, &result)
	require.Error(t, err)
	assert.Equal(t, 1, attempts)
}

func TestRetry_NoRetryOnNonRetryableStatus(t *testing.T) {
	t.Parallel()
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	c.RetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	var result map[string]string
	err := c.Get("/test", &result)
	require.Error(t, err)
	assert.Equal(t, 1, attempts)
}

func TestRetry_RespectsRetryAfterHeader(t *testing.T) {
	t.Parallel()
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(types.ErrorResponse{Error: "rate limited"})
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"ok": "true"})
	}))
	defer server.Close()

	c := New(server.URL)
	c.RetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	var sleptFor time.Duration
	c.Sleeper = func(d time.Duration) { sleptFor = d }
	var result map[string]string
	err := c.Get("/test", &result)
	require.NoError(t, err)
	assert.Equal(t, 2, attempts)
	assert.Equal(t, time.Second, sleptFor, "should respect Retry-After: 1")
}

func TestRetry_CapsRetryAfterAt30s(t *testing.T) {
	t.Parallel()
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(types.ErrorResponse{Error: "rate limited"})
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"ok": "true"})
	}))
	defer server.Close()

	c := New(server.URL)
	c.RetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	var sleptFor time.Duration
	c.Sleeper = func(d time.Duration) { sleptFor = d }
	var result map[string]string
	err := c.Get("/test", &result)
	require.NoError(t, err)
	assert.Equal(t, 2, attempts)
	assert.Equal(t, 30*time.Second, sleptFor, "Retry-After: 3600 should be capped to 30s")
}

func TestDebug_DisabledByDefault(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{})
	}))
	defer server.Close()

	var debugBuf strings.Builder
	c := New(server.URL)
	c.DebugWriter = &debugBuf

	var result map[string]string
	_ = c.Get("/test", &result)

	assert.Empty(t, debugBuf.String())
}

func TestGetOIDCConfig(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/auth/oidc/config", r.URL.Path)
		assert.Equal(t, http.MethodGet, r.Method)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.OIDCConfig{
			Enabled:          true,
			ProviderName:     "azure-ad",
			LocalAuthEnabled: true,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	cfg, err := c.GetOIDCConfig()
	require.NoError(t, err)
	assert.True(t, cfg.Enabled)
	assert.Equal(t, "azure-ad", cfg.ProviderName)
	assert.True(t, cfg.LocalAuthEnabled)
}

func TestCLIAuth(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/auth/oidc/cli-auth", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.CLIAuthResponse{
			SessionID: "sess-123",
			LoginURL:  "https://login.example.com/auth?session=sess-123",
			ExpiresIn: 300,
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.CLIAuth()
	require.NoError(t, err)
	assert.Equal(t, "sess-123", resp.SessionID)
	assert.Equal(t, "https://login.example.com/auth?session=sess-123", resp.LoginURL)
	assert.Equal(t, 300, resp.ExpiresIn)
}

func TestCLIToken_Pending(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/auth/oidc/cli-token", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)

		var req types.CLITokenRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "sess-123", req.SessionID)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.CLITokenResponse{
			Status: "pending",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.CLIToken("sess-123")
	require.NoError(t, err)
	assert.Equal(t, "pending", resp.Status)
	assert.Empty(t, resp.Token)
}

func TestCLIToken_Completed(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/auth/oidc/cli-token", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)

		var req types.CLITokenRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "sess-456", req.SessionID)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.CLITokenResponse{
			Status:   "completed",
			Token:    "jwt-sso-token",
			Username: "sso-user",
			UserID:   "42",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.CLIToken("sess-456")
	require.NoError(t, err)
	assert.Equal(t, "completed", resp.Status)
	assert.Equal(t, "jwt-sso-token", resp.Token)
	assert.Equal(t, "sso-user", resp.Username)
	assert.Equal(t, "42", resp.UserID)
}

func TestCreateTemplate_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/templates", r.URL.Path)

		var body types.CreateTemplateRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "new-template", body.Name)
		assert.Equal(t, "My new template", body.Description)

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.StackTemplate{
			Base:        types.Base{ID: "55"},
			Name:        "new-template",
			Description: "My new template",
			Owner:       "admin",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	tmpl, err := c.CreateTemplate(&types.CreateTemplateRequest{
		Name:        "new-template",
		Description: "My new template",
	})
	require.NoError(t, err)
	assert.Equal(t, "55", tmpl.ID)
	assert.Equal(t, "new-template", tmpl.Name)
}

func TestCreateTemplate_ServerError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "internal server error"})
	}))
	defer server.Close()

	c := New(server.URL)
	tmpl, err := c.CreateTemplate(&types.CreateTemplateRequest{Name: "x"})
	require.Error(t, err)
	assert.Nil(t, tmpl)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
}

func TestUpdateTemplate_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/templates/10", r.URL.Path)

		var body types.UpdateTemplateRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "updated-name", body.Name)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.StackTemplate{
			Base:  types.Base{ID: "10"},
			Name:  "updated-name",
			Owner: "admin",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	tmpl, err := c.UpdateTemplate("10", &types.UpdateTemplateRequest{Name: "updated-name"})
	require.NoError(t, err)
	assert.Equal(t, "10", tmpl.ID)
	assert.Equal(t, "updated-name", tmpl.Name)
}

func TestUpdateTemplate_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "template not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	tmpl, err := c.UpdateTemplate("999", &types.UpdateTemplateRequest{Name: "x"})
	require.Error(t, err)
	assert.Nil(t, tmpl)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestCloneTemplate_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/templates/10/clone", r.URL.Path)

		var body types.CloneTemplateRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "cloned-template", body.Name)

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.StackTemplate{
			Base:  types.Base{ID: "20"},
			Name:  "cloned-template",
			Owner: "admin",
		})
	}))
	defer server.Close()

	c := New(server.URL)
	tmpl, err := c.CloneTemplate("10", &types.CloneTemplateRequest{Name: "cloned-template"})
	require.NoError(t, err)
	assert.Equal(t, "20", tmpl.ID)
	assert.Equal(t, "cloned-template", tmpl.Name)
}

func TestCloneTemplate_NotFound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "template not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	tmpl, err := c.CloneTemplate("999", &types.CloneTemplateRequest{Name: "x"})
	require.Error(t, err)
	assert.Nil(t, tmpl)

	apiErr, ok := err.(*APIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestPublishTemplate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusCode int
		body       interface{}
		wantErr    bool
		wantStatus int
	}{
		{
			name:       "Success",
			statusCode: http.StatusOK,
			body:       types.StackTemplate{Base: types.Base{ID: "1"}, Name: "web-app", Published: true},
			wantErr:    false,
		},
		{
			name:       "Forbidden",
			statusCode: http.StatusForbidden,
			body:       types.ErrorResponse{Error: "Permission denied"},
			wantErr:    true,
			wantStatus: http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/templates/1/publish", r.URL.Path)
				w.WriteHeader(tt.statusCode)
				json.NewEncoder(w).Encode(tt.body)
			}))
			defer server.Close()

			c := New(server.URL)
			tmpl, err := c.PublishTemplate("1")
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, tmpl)
				apiErr, ok := err.(*APIError)
				require.True(t, ok)
				assert.Equal(t, tt.wantStatus, apiErr.StatusCode)
			} else {
				require.NoError(t, err)
				require.NotNil(t, tmpl)
				assert.Equal(t, "1", tmpl.ID)
				assert.True(t, tmpl.Published)
			}
		})
	}
}

func TestUnpublishTemplate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusCode int
		body       interface{}
		wantErr    bool
		wantStatus int
	}{
		{
			name:       "Success",
			statusCode: http.StatusOK,
			body:       types.StackTemplate{Base: types.Base{ID: "1"}, Name: "web-app", Published: false},
			wantErr:    false,
		},
		{
			name:       "Forbidden",
			statusCode: http.StatusForbidden,
			body:       types.ErrorResponse{Error: "Permission denied"},
			wantErr:    true,
			wantStatus: http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/templates/1/unpublish", r.URL.Path)
				w.WriteHeader(tt.statusCode)
				json.NewEncoder(w).Encode(tt.body)
			}))
			defer server.Close()

			c := New(server.URL)
			tmpl, err := c.UnpublishTemplate("1")
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, tmpl)
				apiErr, ok := err.(*APIError)
				require.True(t, ok)
				assert.Equal(t, tt.wantStatus, apiErr.StatusCode)
			} else {
				require.NoError(t, err)
				require.NotNil(t, tmpl)
				assert.Equal(t, "1", tmpl.ID)
				assert.False(t, tmpl.Published)
			}
		})
	}
}

func TestListTemplateVersions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusCode int
		body       interface{}
		wantErr    bool
		wantStatus int
	}{
		{
			name:       "Success",
			statusCode: http.StatusOK,
			body:       []types.TemplateVersion{{ID: "1", TemplateID: "1", Version: "v1", ChangeSummary: "Initial", CreatedBy: "admin"}},
			wantErr:    false,
		},
		{
			name:       "NotFound",
			statusCode: http.StatusNotFound,
			body:       types.ErrorResponse{Error: "not found"},
			wantErr:    true,
			wantStatus: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/v1/templates/1/versions", r.URL.Path)
				w.WriteHeader(tt.statusCode)
				json.NewEncoder(w).Encode(tt.body)
			}))
			defer server.Close()

			c := New(server.URL)
			versions, err := c.ListTemplateVersions("1")
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, versions)
				apiErr, ok := err.(*APIError)
				require.True(t, ok)
				assert.Equal(t, tt.wantStatus, apiErr.StatusCode)
			} else {
				require.NoError(t, err)
				require.Len(t, versions, 1)
				assert.Equal(t, "1", versions[0].ID)
				assert.Equal(t, "v1", versions[0].Version)
			}
		})
	}
}

func TestGetTemplateVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusCode int
		body       interface{}
		wantErr    bool
		wantStatus int
	}{
		{
			name:       "Success",
			statusCode: http.StatusOK,
			body: types.TemplateVersionDetail{
				TemplateVersion: types.TemplateVersion{ID: "1", Version: "v1"},
				Snapshot: types.TemplateSnapshot{
					Template: types.TemplateSnapshotData{Name: "web-app"},
					Charts:   []types.TemplateChartSnapshotData{{ChartName: "frontend"}},
				},
			},
			wantErr: false,
		},
		{
			name:       "NotFound",
			statusCode: http.StatusNotFound,
			body:       types.ErrorResponse{Error: "not found"},
			wantErr:    true,
			wantStatus: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/v1/templates/1/versions/v1", r.URL.Path)
				w.WriteHeader(tt.statusCode)
				json.NewEncoder(w).Encode(tt.body)
			}))
			defer server.Close()

			c := New(server.URL)
			v, err := c.GetTemplateVersion("1", "v1")
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, v)
				apiErr, ok := err.(*APIError)
				require.True(t, ok)
				assert.Equal(t, tt.wantStatus, apiErr.StatusCode)
			} else {
				require.NoError(t, err)
				require.NotNil(t, v)
				assert.Equal(t, "1", v.ID)
				assert.Equal(t, "v1", v.Version)
				assert.Equal(t, "web-app", v.Snapshot.Template.Name)
			}
		})
	}
}

func TestDiffTemplateVersions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusCode int
		body       interface{}
		wantErr    bool
		wantStatus int
	}{
		{
			name:       "Success",
			statusCode: http.StatusOK,
			body: types.TemplateVersionDiff{
				Left:  types.TemplateVersionSide{Version: "v1"},
				Right: types.TemplateVersionSide{Version: "v2"},
				ChartDiffs: []types.ChartDiffEntry{
					{ChartName: "frontend", ChangeType: "modified", HasDifferences: true},
				},
			},
			wantErr: false,
		},
		{
			name:       "NotFound",
			statusCode: http.StatusNotFound,
			body:       types.ErrorResponse{Error: "not found"},
			wantErr:    true,
			wantStatus: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/v1/templates/1/versions/diff", r.URL.Path)
				assert.Equal(t, "v1", r.URL.Query().Get("left"))
				assert.Equal(t, "v2", r.URL.Query().Get("right"))
				w.WriteHeader(tt.statusCode)
				json.NewEncoder(w).Encode(tt.body)
			}))
			defer server.Close()

			c := New(server.URL)
			diff, err := c.DiffTemplateVersions("1", "v1", "v2")
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, diff)
				apiErr, ok := err.(*APIError)
				require.True(t, ok)
				assert.Equal(t, tt.wantStatus, apiErr.StatusCode)
			} else {
				require.NoError(t, err)
				require.NotNil(t, diff)
				assert.Equal(t, "v1", diff.Left.Version)
				assert.Equal(t, "v2", diff.Right.Version)
				require.Len(t, diff.ChartDiffs, 1)
				assert.Equal(t, "frontend", diff.ChartDiffs[0].ChartName)
				assert.Equal(t, "modified", diff.ChartDiffs[0].ChangeType)
				assert.True(t, diff.ChartDiffs[0].HasDifferences)
			}
		})
	}
}

// ---------- bulk template operations ----------

func TestPublishTemplateRelease(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		req      *types.PublishTemplateRequest
		wantBody string
	}{
		{name: "NoBody", req: nil, wantBody: ""},
		{name: "VersionAndSummary", req: &types.PublishTemplateRequest{Version: "1.2.0", ChangeSummary: "bump"}, wantBody: `{"version":"1.2.0","change_summary":"bump"}`},
		{name: "SummaryOnly", req: &types.PublishTemplateRequest{ChangeSummary: "bump"}, wantBody: `{"change_summary":"bump"}`},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/templates/1/publish", r.URL.Path)
				body, _ := io.ReadAll(r.Body)
				if tt.wantBody == "" {
					assert.Empty(t, strings.TrimSpace(string(body)))
				} else {
					assert.JSONEq(t, tt.wantBody, string(body))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"1","name":"web-app","version":"1.2.0","is_published":true,"published_version":"1.2.0","published_version_id":"v-9","snapshot_created":true,"has_unpublished_changes":false}`))
			}))
			defer server.Close()

			c := New(server.URL)
			resp, err := c.PublishTemplateRelease("1", tt.req)
			require.NoError(t, err)
			require.NotNil(t, resp.PublishedVersion)
			assert.Equal(t, "1.2.0", *resp.PublishedVersion)
			require.NotNil(t, resp.PublishedVersionID)
			assert.Equal(t, "v-9", *resp.PublishedVersionID)
			require.NotNil(t, resp.SnapshotCreated)
			assert.True(t, *resp.SnapshotCreated)
			require.NotNil(t, resp.HasUnpublishedChanges)
			assert.False(t, *resp.HasUnpublishedChanges)
			assert.Equal(t, "1.2.0", resp.Version)
		})
	}
}

func TestPatchTemplate_SendsOnlySetFields(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/templates/1", r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		assert.JSONEq(t, `{"description":"","version":"1.2.0"}`, string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","name":"web-app","version":"1.2.0"}`))
	}))
	defer server.Close()

	empty, version := "", "1.2.0"
	tmpl, err := New(server.URL).PatchTemplate("1", &types.PatchTemplateRequest{Description: &empty, Version: &version})
	require.NoError(t, err)
	assert.Equal(t, "1.2.0", tmpl.Version)
}

func TestPublishTemplateRelease_Conflict(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"Version 1.2.0 already exists"}`))
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.PublishTemplateRelease("1", &types.PublishTemplateRequest{Version: "1.2.0"})
	require.Error(t, err)
	assert.Nil(t, resp)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusConflict, apiErr.StatusCode)
	assert.Contains(t, apiErr.Message, "already exists")
}

func TestBulkPublishTemplates_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/templates/bulk/publish", r.URL.Path)
		// Backend's template bulk endpoints require `template_ids`.
		var body types.BulkTemplatesRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, []string{"1", "2", "3"}, body.TemplateIDs)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.BulkResponse{
			Results: []types.BulkOperationResult{
				{TemplateID: "1", Status: "success"},
				{TemplateID: "2", Status: "success"},
				{TemplateID: "3", Status: "error", Error: "not found"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkPublishTemplates([]string{"1", "2", "3"})
	require.NoError(t, err)
	assert.Len(t, resp.Results, 3)
	assert.True(t, resp.Results[0].Success())
	assert.False(t, resp.Results[2].Success())
	assert.Equal(t, "not found", resp.Results[2].Error)
}

func TestBulkPublishTemplates_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "unauthorized"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkPublishTemplates([]string{"1", "2"})
	require.Error(t, err)
	assert.Nil(t, resp)
}

func TestBulkUnpublishTemplates_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/templates/bulk/unpublish", r.URL.Path)
		var body types.BulkTemplatesRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, []string{"a", "b"}, body.TemplateIDs)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.BulkResponse{
			Results: []types.BulkOperationResult{
				{TemplateID: "a", Status: "success"},
				{TemplateID: "b", Status: "success"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkUnpublishTemplates([]string{"a", "b"})
	require.NoError(t, err)
	assert.Len(t, resp.Results, 2)
	assert.True(t, resp.Results[0].Success())
}

func TestBulkUnpublishTemplates_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "permission denied"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkUnpublishTemplates([]string{"1"})
	require.Error(t, err)
	assert.Nil(t, resp)
}

func TestBulkDeleteTemplates_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/templates/bulk/delete", r.URL.Path)
		var body types.BulkTemplatesRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, []string{"10", "20"}, body.TemplateIDs)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.BulkResponse{
			Results: []types.BulkOperationResult{
				{TemplateID: "10", Status: "success"},
				{TemplateID: "20", Status: "error", Error: "in use"},
			},
		})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkDeleteTemplates([]string{"10", "20"})
	require.NoError(t, err)
	assert.Len(t, resp.Results, 2)
	assert.True(t, resp.Results[0].Success())
	assert.False(t, resp.Results[1].Success())
	assert.Equal(t, "in use", resp.Results[1].Error)
}

func TestBulkDeleteTemplates_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "internal error"})
	}))
	defer server.Close()

	c := New(server.URL)
	resp, err := c.BulkDeleteTemplates([]string{"1"})
	require.Error(t, err)
	assert.Nil(t, resp)
}

// ---------- cluster write operations ----------

func TestCreateCluster_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/clusters", r.URL.Path)
		var body types.CreateClusterRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "prod", body.Name)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.Cluster{ID: "5", Name: "prod", Status: "online"})
	}))
	defer server.Close()

	c := New(server.URL)
	cluster, err := c.CreateCluster(&types.CreateClusterRequest{Name: "prod"})
	require.NoError(t, err)
	assert.Equal(t, "5", cluster.ID)
	assert.Equal(t, "prod", cluster.Name)
}

func TestCreateCluster_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "name is required"})
	}))
	defer server.Close()

	c := New(server.URL)
	cluster, err := c.CreateCluster(&types.CreateClusterRequest{})
	require.Error(t, err)
	assert.Nil(t, cluster)
}

func TestUpdateCluster_Success(t *testing.T) {
	t.Parallel()
	newName := "updated"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/api/v1/clusters/3", r.URL.Path)
		var body types.UpdateClusterRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.NotNil(t, body.Name)
		assert.Equal(t, "updated", *body.Name)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.Cluster{ID: "3", Name: "updated", Status: "online"})
	}))
	defer server.Close()

	c := New(server.URL)
	cluster, err := c.UpdateCluster("3", &types.UpdateClusterRequest{Name: &newName})
	require.NoError(t, err)
	assert.Equal(t, "updated", cluster.Name)
}

func TestUpdateCluster_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "cluster not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	cluster, err := c.UpdateCluster("99", &types.UpdateClusterRequest{})
	require.Error(t, err)
	assert.Nil(t, cluster)
}

// Registry credentials (URL / username / password / pull-secret) must round-trip
// intact through both CreateCluster and UpdateCluster — a cluster bootstrap with ACR
// credentials relies on stackctl carrying registry_password, which used to fall
// out of the request body because the wire types omitted it.
func TestCreateCluster_RegistryCredentialsRoundTrip(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "acr.example.io", body["registry_url"])
		assert.Equal(t, "ci-token", body["registry_username"])
		assert.Equal(t, "s3cret-pw", body["registry_password"])
		assert.Equal(t, "registry-pull-secret", body["image_pull_secret_name"])
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(types.Cluster{ID: "7", Name: "acr-cluster", Status: "online"})
	}))
	defer server.Close()

	c := New(server.URL)
	_, err := c.CreateCluster(&types.CreateClusterRequest{
		Name:                "acr-cluster",
		RegistryURL:         "acr.example.io",
		RegistryUsername:    "ci-token",
		RegistryPassword:    "s3cret-pw",
		ImagePullSecretName: "registry-pull-secret",
	})
	require.NoError(t, err)
}

func TestUpdateCluster_RegistryCredentialsRoundTrip(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "acr.example.io", body["registry_url"])
		assert.Equal(t, "ci-token", body["registry_username"])
		assert.Equal(t, "rotated-pw", body["registry_password"])
		assert.Equal(t, "registry-pull-secret", body["image_pull_secret_name"])
		// Untouched fields stay out of the request — verifies omitempty on pointers.
		_, hasName := body["name"]
		assert.False(t, hasName)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(types.Cluster{ID: "3", Name: "acr-cluster", Status: "online"})
	}))
	defer server.Close()

	url := "acr.example.io"
	user := "ci-token"
	pw := "rotated-pw"
	secret := "registry-pull-secret"

	c := New(server.URL)
	_, err := c.UpdateCluster("3", &types.UpdateClusterRequest{
		RegistryURL:         &url,
		RegistryUsername:    &user,
		RegistryPassword:    &pw,
		ImagePullSecretName: &secret,
	})
	require.NoError(t, err)
}

func TestDeleteCluster_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/api/v1/clusters/7", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteCluster("7")
	require.NoError(t, err)
}

func TestDeleteCluster_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "cluster not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.DeleteCluster("99")
	require.Error(t, err)
}

func TestSetDefaultCluster_Success(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/clusters/2/default", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.SetDefaultCluster("2")
	require.NoError(t, err)
}

func TestSetDefaultCluster_Error(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(types.ErrorResponse{Error: "cluster not found"})
	}))
	defer server.Close()

	c := New(server.URL)
	err := c.SetDefaultCluster("99")
	require.Error(t, err)
}

func TestResetStackTTL_SendsLegacyBodyAndWarns(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/stack-instances/42/extend", r.URL.Path)
		var body map[string]int
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]int{"ttl_minutes": 30}, body)
		w.Header().Set("Warning", `299 - "ttl_minutes on /extend is deprecated; send {\"minutes\": N}"`)
		_, _ = w.Write([]byte(`{"id":"42","ttl_minutes":30}`))
	}))
	defer server.Close()

	var warn bytes.Buffer
	c := New(server.URL)
	c.WarnWriter = &warn
	inst, err := c.ResetStackTTL("42", 30)
	require.NoError(t, err)
	assert.Equal(t, 30, inst.TTLMinutes)
	assert.Equal(t, "Warning: ttl_minutes on /extend is deprecated; send {\"minutes\": N}\n", warn.String())
}

// TestWarningHeader_AnyRequest: the client writes Warning headers of any
// response (also errors) once per client.
func TestWarningHeader_AnyRequest(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Warning", `299 - "first notice"`)
		w.Header().Add("Warning", `299 api "second notice" "Thu, 01 Oct 2026 12:00:00 GMT"`)
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	var warn bytes.Buffer
	c := New(server.URL)
	c.WarnWriter = &warn
	require.NoError(t, c.Get("/ok", &map[string]any{}))
	require.NoError(t, c.Get("/ok", &map[string]any{}))
	require.Error(t, c.Get("/fail", &map[string]any{}))
	assert.Equal(t, "Warning: first notice\nWarning: second notice\n", warn.String())
}

func TestWarningHeader_NoneWritesNothing(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	var warn bytes.Buffer
	c := New(server.URL)
	c.WarnWriter = &warn
	require.NoError(t, c.Get("/ok", &map[string]any{}))
	assert.Empty(t, warn.String())
}

func TestWarningTexts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{"quoted", `299 - "use minutes"`, []string{"use minutes"}},
		{"escaped quotes", `299 - "send {\"minutes\": N}"`, []string{`send {"minutes": N}`}},
		{"with date", `299 api "text" "Thu, 01 Oct 2026 12:00:00 GMT"`, []string{"text"}},
		{"two warnings on one line", `299 - "a", 299 - "b"`, []string{"a", "b"}},
		{"two warnings with dates", `299 - "a, still a" "Thu, 01 Oct 2026 12:00:00 GMT", 110 proxy "b"`, []string{"a, still a", "b"}},
		{"no quotes", "plain warning", []string{"plain warning"}},
		{"no closing quote", `299 - "open text`, []string{"open text"}},
		{"control characters", "299 - \"a\x1b[31mb\"", []string{"a [31mb"}},
		{"empty", "", nil},
		{"empty text", `299 - ""`, nil},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, warningTexts(tt.value))
		})
	}
}

func TestWarningHeader_DedupeCap(t *testing.T) {
	t.Parallel()
	var warn bytes.Buffer
	c := New("http://unused")
	c.WarnWriter = &warn
	for i := 0; i < maxWarned+10; i++ {
		c.warnOnce(fmt.Sprintf("w%d", i))
	}
	assert.Len(t, c.warned, maxWarned, "the dedupe map stops growing at the cap")
	c.warnOnce("w0")  // remembered: not written again
	c.warnOnce("w70") // over the cap: written again
	lines := strings.Split(strings.TrimSpace(warn.String()), "\n")
	assert.Len(t, lines, maxWarned+11)
	assert.Equal(t, "Warning: w70", lines[len(lines)-1])
}

func TestWarningHeader_ConcurrentLinesDoNotMix(t *testing.T) {
	t.Parallel()
	var warn bytes.Buffer
	c := New("http://unused")
	c.WarnWriter = &warn
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c.warnHeaders(http.Header{"Warning": []string{fmt.Sprintf(`299 - "notice %d"`, i)}})
		}(i)
	}
	wg.Wait()
	lines := strings.Split(strings.TrimSpace(warn.String()), "\n")
	assert.Len(t, lines, 20)
	for _, l := range lines {
		assert.Regexp(t, `^Warning: notice \d+$`, l)
	}
}

func TestSanitizeServerMessage_ControlAndBidi(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"C0", "a\x07b", "a b"},
		{"DEL", "a\x7fb", "a b"},
		{"C1", "a\u0085b\u009bc", "a b c"},
		{"bidi override", "file\u202Etxt.exe", "filetxt.exe"},
		{"bidi isolates", "\u2066a\u2067b\u2068c\u2069", "abc"},
		{"LRM RLM", "a\u200Eb\u200F", "ab"},
		{"ALM (arabic letter mark)", "a\u061Cb", "ab"},
		{"plain unicode kept", "Åre – ok", "Åre – ok"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, sanitizeServerMessage(tt.in))
		})
	}
}

func TestSanitizeServerText(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "next deploy [31m applies", SanitizeServerText(" next deploy\x1b[31m applies\n"))
	assert.Equal(t, "", SanitizeServerText("  "))
	assert.Equal(t, "abc", SanitizeServerText("a\u202eb\u2066c"))
}

func TestListTeams(t *testing.T) {
	t.Parallel()
	var gotMember string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/teams", r.URL.Path)
		gotMember = r.URL.Query().Get("member")
		json.NewEncoder(w).Encode([]types.Team{{ID: "t-1", Name: "Alpha"}})
	}))
	defer server.Close()

	c := New(server.URL)
	teams, err := c.ListTeams("")
	require.NoError(t, err)
	require.Len(t, teams, 1)
	assert.Equal(t, "Alpha", teams[0].Name)
	assert.Empty(t, gotMember)

	_, err = c.ListTeams("me")
	require.NoError(t, err)
	assert.Equal(t, "me", gotMember)
}
