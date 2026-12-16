package cmd

import (
	"strings"

	"encoding/json"
	"github.com/omattsson/stackctl/cli/pkg/output"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetCmds_TeamRow checks the Team row of stack, definition and template get (#120).
func TestGetCmds_TeamRow(t *testing.T) {
	stack := sampleStack()
	stack.Status = "draft" // no access URL lookup
	def := sampleDefinition()
	tmpl := sampleTemplate()

	set := func(withTeam bool) {
		name, id := "", ""
		if withTeam {
			name, id = "Platform", "team-1"
		}
		stack.TeamName, stack.TeamID = name, id
		def.TeamName, def.TeamID = name, id
		tmpl.TeamName, tmpl.TeamID = name, id
	}
	cmds := []struct {
		name string
		path string
		body func() any
		run  func() error
	}{
		{"stack", "/api/v1/stack-instances/42", func() any { return stack }, func() error { return stackGetCmd.RunE(stackGetCmd, []string{"42"}) }},
		{"definition", "/api/v1/stack-definitions/5", func() any { return def }, func() error { return definitionGetCmd.RunE(definitionGetCmd, []string{"5"}) }},
		{"template", "/api/v1/templates/10", func() any { return tmpl }, func() error { return templateGetCmd.RunE(templateGetCmd, []string{"10"}) }},
	}
	for _, c := range cmds {
		for _, withTeam := range []bool{true, false} {
			name := c.name + " without team"
			if withTeam {
				name = c.name + " with team"
			}
			t.Run(name, func(t *testing.T) {
				set(withTeam)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != c.path {
						http.NotFound(w, r)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(c.body())
				}))
				defer srv.Close()
				buf := setupStackTestCmd(t, srv.URL)

				require.NoError(t, c.run())
				if withTeam {
					assert.Regexp(t, `Team:\s+Platform \(team-1\)`, buf.String())
				} else {
					assert.NotContains(t, buf.String(), "Team:")
				}
			})
		}
	}
}

// A server can send control characters in a team name (#120).
func TestStackGetCmd_TeamRowIsSanitized(t *testing.T) {
	stack := sampleStack()
	stack.Status = "draft"
	stack.TeamName, stack.TeamID = "Ev\x1b[31mil", "team-1"
	data, err := json.Marshal(stack)
	require.NoError(t, err)
	srv, _ := routeServer(t, map[string]route{"GET /api/v1/stack-instances/42": {body: string(data)}})
	buf := setupStackTestCmd(t, srv.URL)

	require.NoError(t, stackGetCmd.RunE(stackGetCmd, []string{"42"}))
	assert.NotContains(t, buf.String(), "\x1b")
}

func TestAppendTeamRow(t *testing.T) {
	long := strings.Repeat("n", 300)
	tests := []struct {
		name, teamName, id string
		want               []output.KeyValue
	}{
		{"no team", "", "", nil},
		{"blank name and no ID", "  ", "", nil},
		{"ID only", "", "team-1", []output.KeyValue{{Key: "Team", Value: "team-1"}}},
		{"name only", "Platform", "", []output.KeyValue{{Key: "Team", Value: "Platform"}}},
		{"long name keeps the ID", long, "team-1", nil}, // checked below
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appendTeamRow(nil, tt.teamName, tt.id)
			if tt.name == "long name keeps the ID" {
				require.Len(t, got, 1)
				assert.Contains(t, got[0].Value, "(team-1)")
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
