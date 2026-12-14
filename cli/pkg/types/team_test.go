package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestTeamFields_EntitiesRoundTrip(t *testing.T) {
	t.Parallel()
	var inst StackInstance
	require.NoError(t, json.Unmarshal([]byte(`{"id":"1","name":"a","team_id":"t-1","team_name":"Alpha"}`), &inst))
	assert.Equal(t, "t-1", inst.TeamID)
	assert.Equal(t, "Alpha", inst.TeamName)

	var def StackDefinition
	require.NoError(t, json.Unmarshal([]byte(`{"id":"1","team_id":"t-1","team_name":"Alpha"}`), &def))
	assert.Equal(t, "t-1", def.TeamID)
	assert.Equal(t, "Alpha", def.TeamName)

	var tmpl StackTemplate
	require.NoError(t, json.Unmarshal([]byte(`{"id":"1","team_id":"t-1","team_name":"Alpha"}`), &tmpl))
	assert.Equal(t, "t-1", tmpl.TeamID)
	assert.Equal(t, "Alpha", tmpl.TeamName)

	out, err := yaml.Marshal(inst)
	require.NoError(t, err)
	assert.Contains(t, string(out), "team_id: t-1")
	assert.Contains(t, string(out), "team_name: Alpha")
}

func TestTeamFields_OmittedWhenEmpty(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(StackInstance{Name: "a"})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "team_")
}

func TestTeamRequests_NilOmitsEmptyStringSends(t *testing.T) {
	t.Parallel()
	empty := ""
	id := "t-1"
	reqs := map[string]func(*string) any{
		"create":      func(p *string) any { return CreateStackRequest{Name: "a", TeamID: p} },
		"clone":       func(p *string) any { return CloneStackRequest{TeamID: p} },
		"instantiate": func(p *string) any { return InstantiateTemplateRequest{Name: "a", TeamID: p} },
		"quickdeploy": func(p *string) any { return QuickDeployRequest{Name: "a", TeamID: p} },
		"tmplclone":   func(p *string) any { return CloneTemplateRequest{Name: "a", TeamID: p} },
	}
	for name, mk := range reqs {
		b, err := json.Marshal(mk(nil))
		require.NoError(t, err, name)
		assert.NotContains(t, string(b), "team_id", name)

		b, err = json.Marshal(mk(&empty))
		require.NoError(t, err, name)
		assert.Contains(t, string(b), `"team_id":""`, name)

		b, err = json.Marshal(mk(&id))
		require.NoError(t, err, name)
		assert.Contains(t, string(b), `"team_id":"t-1"`, name)
	}
}
