package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// teamCreateServer answers /teams with Alpha (t-1), resp for the create-like
// POST routes, and keeps the last POST body.
type teamCreateServer struct {
	*httptest.Server
	body    map[string]any
	posts   int
	noTeams bool
}

func newTeamCreateServer(t *testing.T, status int, resp string) *teamCreateServer {
	t.Helper()
	s := &teamCreateServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/teams" {
			if s.noTeams {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte("404 page not found"))
				return
			}
			w.Write([]byte(`[{"id":"t-1","name":"Alpha"}]`))
			return
		}
		s.posts++
		raw, _ := io.ReadAll(r.Body)
		s.body = nil
		_ = json.Unmarshal(raw, &s.body)
		w.WriteHeader(status)
		w.Write([]byte(resp))
	}))
	t.Cleanup(s.Close)
	return s
}

type teamFlagCase struct {
	name  string
	cmd   *cobra.Command
	args  []string
	flags map[string]string
	ok    int
	resp  func(team string) string
}

func teamFlagCases() []teamFlagCase {
	inst := func(team string) string {
		if team == "" {
			return `{"id":"55","name":"s"}`
		}
		return `{"id":"55","name":"s","team_id":"` + team + `"}`
	}
	item := func(team string) string {
		if team == "" {
			return `{"id":"9","name":"d"}`
		}
		return `{"id":"9","name":"d","team_id":"` + team + `"}`
	}
	return []teamFlagCase{
		{"template instantiate", templateInstantiateCmd, []string{"10"}, map[string]string{"name": "d"}, http.StatusCreated, item},
		{"template clone", templateCloneCmd, []string{"10"}, map[string]string{"name": "d"}, http.StatusCreated, item},
		{"stack create", stackCreateCmd, nil, map[string]string{"name": "s", "definition": "5"}, http.StatusCreated, inst},
		{"stack clone", stackCloneCmd, []string{"42"}, nil, http.StatusCreated, inst},
		{"template quick-deploy", templateQuickDeployCmd, []string{"10"}, map[string]string{"name": "s"}, http.StatusAccepted,
			func(team string) string {
				return `{"instance":` + inst(team) + `,"definition":{"id":"9"},"log_id":"l1"}`
			}},
	}
}

func TestTeamFlag_BodyAndResponseCheck(t *testing.T) {
	for _, tc := range teamFlagCases() {
		tests := []struct {
			name, team string
			set        bool
			respTeam   string
			want       any // body team_id; nil = key absent
			wantErr    string
		}{
			{"no flag sends nothing", "", false, "", nil, ""},
			{"name is resolved", "alpha", true, "t-1", "t-1", ""},
			{"empty means no team", "", true, "", "", ""},
			{"server ignored the team", "alpha", true, "", "t-1", "did not apply --team"},
			{"server set another team", "alpha", true, "t-2", "t-1", "did not apply --team"},
		}
		for _, tt := range tests {
			t.Run(tc.name+": "+tt.name, func(t *testing.T) {
				srv := newTeamCreateServer(t, tc.ok, tc.resp(tt.respTeam))
				setupStackTestCmd(t, srv.URL)
				resetCmdFlags(t, tc.cmd, "team")
				for k, v := range tc.flags {
					require.NoError(t, tc.cmd.Flags().Set(k, v))
				}
				if tt.set {
					require.NoError(t, tc.cmd.Flags().Set("team", tt.team))
				}

				err := tc.cmd.RunE(tc.cmd, tc.args)
				if tt.wantErr == "" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tt.wantErr)
				}
				got, present := srv.body["team_id"]
				if tt.want == nil {
					assert.False(t, present, "team_id must be absent")
				} else {
					assert.Equal(t, tt.want, got)
				}
			})
		}
	}
}

func TestTeamFlag_OldServerFailsBeforeTheWrite(t *testing.T) {
	for _, tc := range teamFlagCases() {
		for _, value := range []string{"alpha", "550e8400-e29b-41d4-a716-446655440000"} {
			t.Run(tc.name+": "+value, func(t *testing.T) {
				srv := newTeamCreateServer(t, tc.ok, tc.resp(""))
				srv.noTeams = true
				setupStackTestCmd(t, srv.URL)
				resetCmdFlags(t, tc.cmd, "team")
				for k, v := range tc.flags {
					require.NoError(t, tc.cmd.Flags().Set(k, v))
				}
				require.NoError(t, tc.cmd.Flags().Set("team", value))

				err := tc.cmd.RunE(tc.cmd, tc.args)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "does not support teams")
				assert.Zero(t, srv.posts, "no request may change the server")
			})
		}
	}
}

func TestTeamFlag_WhitespaceIsNotNoTeam(t *testing.T) {
	tc := teamFlagCases()[0]
	srv := newTeamCreateServer(t, tc.ok, tc.resp(""))
	setupStackTestCmd(t, srv.URL)
	resetCmdFlags(t, tc.cmd, "team")
	for k, v := range tc.flags {
		require.NoError(t, tc.cmd.Flags().Set(k, v))
	}
	require.NoError(t, tc.cmd.Flags().Set("team", "  "))

	err := tc.cmd.RunE(tc.cmd, tc.args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be empty")
	assert.Zero(t, srv.posts)
}
