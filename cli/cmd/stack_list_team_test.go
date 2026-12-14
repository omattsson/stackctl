package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/omattsson/stackctl/cli/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// teamListServer answers /teams with teams (or 404 when teams is nil) and
// the stack list with the given stacks. It records the team filter and the
// number of calls to each route.
type teamListServer struct {
	*httptest.Server
	teamCalls, listCalls atomic.Int32
	member, teamFilter   atomic.Value
}

func newTeamListServer(t *testing.T, teams []types.Team, stacks []types.StackInstance) *teamListServer {
	t.Helper()
	s := &teamListServer{}
	s.member.Store("")
	s.teamFilter.Store("")
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/teams":
			s.teamCalls.Add(1)
			s.member.Store(r.URL.Query().Get("member"))
			if teams == nil {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte("404 page not found"))
				return
			}
			json.NewEncoder(w).Encode(teams)
		case "/api/v1/stack-instances":
			s.listCalls.Add(1)
			s.teamFilter.Store(r.URL.Query().Get("team"))
			json.NewEncoder(w).Encode(types.ListResponse[types.StackInstance]{Data: stacks, Total: len(stacks), Page: 1, PageSize: 25, TotalPages: 1})
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func setTeamFlag(t *testing.T, value string) {
	t.Helper()
	require.NoError(t, stackListCmd.Flags().Set("team", value))
	t.Cleanup(func() {
		f := stackListCmd.Flags().Lookup("team")
		_ = f.Value.Set("")
		f.Changed = false
	})
}

func TestStackListCmd_TeamByName(t *testing.T) {
	srv := newTeamListServer(t, []types.Team{{ID: "t-1", Name: "Alpha"}}, nil)
	setupStackTestCmd(t, srv.URL)
	setTeamFlag(t, "alpha")

	require.NoError(t, stackListCmd.RunE(stackListCmd, nil))
	assert.Equal(t, "t-1", srv.teamFilter.Load())
}

func TestStackListCmd_TeamMine(t *testing.T) {
	srv := newTeamListServer(t, []types.Team{}, nil)
	setupStackTestCmd(t, srv.URL)
	setTeamFlag(t, "mine")

	require.NoError(t, stackListCmd.RunE(stackListCmd, nil))
	assert.Equal(t, "mine", srv.teamFilter.Load())
	assert.Equal(t, "me", srv.member.Load())
	assert.EqualValues(t, 1, srv.teamCalls.Load())
}

func TestStackListCmd_TeamMineWithoutCase(t *testing.T) {
	srv := newTeamListServer(t, []types.Team{}, nil)
	setupStackTestCmd(t, srv.URL)
	setTeamFlag(t, "Mine")

	require.NoError(t, stackListCmd.RunE(stackListCmd, nil))
	assert.Equal(t, "mine", srv.teamFilter.Load())
}

func TestStackListCmd_TeamIDStillProbesServer(t *testing.T) {
	srv := newTeamListServer(t, []types.Team{}, nil)
	setupStackTestCmd(t, srv.URL)
	setTeamFlag(t, "550e8400-e29b-41d4-a716-446655440000")

	require.NoError(t, stackListCmd.RunE(stackListCmd, nil))
	assert.Equal(t, "550e8400-e29b-41d4-a716-446655440000", srv.teamFilter.Load())
	assert.EqualValues(t, 1, srv.teamCalls.Load())
}

func TestStackListCmd_TeamOldServerFailsBeforeList(t *testing.T) {
	for _, value := range []string{"mine", "alpha", "550e8400-e29b-41d4-a716-446655440000"} {
		srv := newTeamListServer(t, nil, nil)
		setupStackTestCmd(t, srv.URL)
		setTeamFlag(t, value)

		err := stackListCmd.RunE(stackListCmd, nil)
		require.Error(t, err, value)
		assert.Contains(t, err.Error(), "does not support teams", value)
		assert.EqualValues(t, 0, srv.listCalls.Load(), value)
	}
}

func TestStackListCmd_TeamEmptyIsAnError(t *testing.T) {
	srv := newTeamListServer(t, []types.Team{}, nil)
	setupStackTestCmd(t, srv.URL)
	setTeamFlag(t, "")

	err := stackListCmd.RunE(stackListCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be empty")
	assert.EqualValues(t, 0, srv.listCalls.Load())
}

func TestStackListCmd_TeamColumnAndJSON(t *testing.T) {
	stack := sampleStack()
	stack.TeamID, stack.TeamName = "t-1", "Alpha"
	srv := newTeamListServer(t, []types.Team{}, []types.StackInstance{stack})

	buf := setupStackTestCmd(t, srv.URL)
	require.NoError(t, stackListCmd.RunE(stackListCmd, nil))
	assert.Contains(t, buf.String(), "TEAM")
	assert.Contains(t, buf.String(), "Alpha")

	buf = setupStackTestCmd(t, srv.URL)
	printer.Format = "json"
	require.NoError(t, stackListCmd.RunE(stackListCmd, nil))
	assert.Contains(t, buf.String(), `"team_id": "t-1"`)
	assert.Contains(t, buf.String(), `"team_name": "Alpha"`)
}

func TestStackListCmd_NumericTeamNameResolvesToID(t *testing.T) {
	const id = "550e8400-e29b-41d4-a716-446655440000"
	srv := newTeamListServer(t, []types.Team{{ID: id, Name: "123"}}, nil)
	setTeamFlag(t, "123")
	setupStackTestCmd(t, srv.URL)
	require.NoError(t, stackListCmd.RunE(stackListCmd, nil))
	assert.Equal(t, id, srv.teamFilter.Load())
}

func TestStackListCmd_TeamColumnSanitizesName(t *testing.T) {
	stack := sampleStack()
	stack.TeamID, stack.TeamName = "t-1", "Al\x1b[31mpha"
	srv := newTeamListServer(t, []types.Team{}, []types.StackInstance{stack})
	buf := setupStackTestCmd(t, srv.URL)
	require.NoError(t, stackListCmd.RunE(stackListCmd, nil))
	assert.NotContains(t, buf.String(), "\x1b")
}
