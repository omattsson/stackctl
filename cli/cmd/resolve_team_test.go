package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omattsson/stackctl/cli/pkg/client"
	"github.com/omattsson/stackctl/cli/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func teamServer(t *testing.T, teams []types.Team) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/teams", r.URL.Path)
		json.NewEncoder(w).Encode(teams)
	}))
}

func TestResolveTeamID_ID(t *testing.T) {
	t.Parallel()
	c := client.New("http://should-not-be-called")
	id, err := resolveTeamID(c, "550e8400-e29b-41d4-a716-446655440000")
	require.NoError(t, err)
	assert.Equal(t, "550e8400-e29b-41d4-a716-446655440000", id)
}

func TestResolveTeamID_Empty(t *testing.T) {
	t.Parallel()
	c := client.New("http://should-not-be-called")
	_, err := resolveTeamID(c, "  ")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be empty")
}

func TestResolveTeamID_NameCaseInsensitive(t *testing.T) {
	t.Parallel()
	srv := teamServer(t, []types.Team{{ID: "t-1", Name: "Alpha"}, {ID: "t-2", Name: "Beta"}})
	defer srv.Close()
	id, err := resolveTeamID(client.New(srv.URL), "beta")
	require.NoError(t, err)
	assert.Equal(t, "t-2", id)
}

func TestResolveTeamID_Unknown(t *testing.T) {
	t.Parallel()
	srv := teamServer(t, []types.Team{{ID: "t-1", Name: "Alpha"}})
	defer srv.Close()
	_, err := resolveTeamID(client.New(srv.URL), "nope")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no team found with name "nope"`)
	assert.Contains(t, err.Error(), "Alpha")
}

func TestResolveTeamID_Duplicate(t *testing.T) {
	t.Parallel()
	srv := teamServer(t, []types.Team{{ID: "t-1", Name: "Alpha"}, {ID: "t-2", Name: "alpha"}})
	defer srv.Close()
	_, err := resolveTeamID(client.New(srv.URL), "Alpha")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "multiple teams")
	assert.Contains(t, err.Error(), "t-1")
	assert.Contains(t, err.Error(), "t-2")
}

func TestResolveTeamID_OldServer(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("404 page not found"))
	}))
	defer srv.Close()
	_, err := resolveTeamID(client.New(srv.URL), "Alpha")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support teams")
}

func TestResolveTeamID_NoTeams(t *testing.T) {
	t.Parallel()
	srv := teamServer(t, []types.Team{})
	defer srv.Close()
	_, err := resolveTeamID(client.New(srv.URL), "Alpha")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the server has no teams")
}

func TestResolveTeamID_SanitizesNames(t *testing.T) {
	t.Parallel()
	srv := teamServer(t, []types.Team{{ID: "t-1", Name: "Al\x1b[31mpha"}})
	defer srv.Close()
	_, err := resolveTeamID(client.New(srv.URL), "nope")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "\x1b")
}

func TestResolveTeamID_NumericNameIsAName(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	srv := teamServer(t, []types.Team{{ID: id, Name: "123"}})
	defer srv.Close()
	got, err := resolveTeamID(client.New(srv.URL), "123")
	require.NoError(t, err)
	assert.Equal(t, id, got)
}
