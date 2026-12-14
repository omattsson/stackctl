package cmd

import (
	"fmt"
	"strings"

	"github.com/omattsson/stackctl/cli/pkg/client"
	"github.com/spf13/cobra"
)

// teamFlagUsage is the usage text of --team on a command that creates an item.
const teamFlagUsage = `Team name or ID; "" means no team`

// readTeamFlag returns the team_id for a request: nil when --team is not
// given (the server default applies), a pointer to "" for --team "" (no
// team), else a pointer to the ID of the named team. A server without
// teams ignores team_id, so an ID first reads /teams to stop before the
// request changes anything.
func readTeamFlag(cmd *cobra.Command, c *client.Client) (*string, error) {
	if !cmd.Flags().Changed("team") {
		return nil, nil
	}
	value, _ := cmd.Flags().GetString("team")
	if value == "" {
		return &value, nil
	}
	value = strings.TrimSpace(value)
	if uuidRegex.MatchString(value) {
		if _, err := listTeams(c, "me"); err != nil {
			return nil, err
		}
		return &value, nil
	}
	id, err := resolveTeamID(c, value)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// checkTeamApplied returns an error when the result does not have the
// requested team: a server without teams ignores team_id and answers 2xx.
// The command shows the result first, then exits non-zero. A nil want means
// no team was requested.
func checkTeamApplied(want *string, gotID string) error {
	if want == nil || strings.EqualFold(*want, gotID) {
		return nil
	}
	have := "none"
	if gotID != "" {
		have = client.SanitizeServerText(gotID)
	}
	return fmt.Errorf("the server did not apply --team (team of the result: %s). "+
		"The server does not support this team field (teams, or for template instantiate and clone the change of k8s-stack-manager#879); upgrade k8s-stack-manager", have)
}
