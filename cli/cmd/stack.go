package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/omattsson/stackctl/cli/pkg/client"
	"github.com/omattsson/stackctl/cli/pkg/output"
	"github.com/omattsson/stackctl/cli/pkg/types"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// Operations that --follow waits for. followOpLogs is `stack logs -f`: it
// starts no operation.
const (
	followOpDeploy   = "deploy"
	followOpStop     = "stop"
	followOpClean    = "clean"
	followOpRollback = "rollback"
	followOpLogs     = ""
)

// followLogs streams deployment logs via WebSocket until a terminal status is
// received. Returns an error if the operation ended in a failed status
// (error, partial).
//
// Installs an os.Interrupt signal handler for Ctrl-C; writes log lines to
// out and warnings to warn. Test code should call followLogsCtx directly to
// inject a context.
func followLogs(c *client.Client, instanceID, op string, out, warn io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return followLogsCtx(ctx, c, instanceID, op, out, warn)
}

// followLogWriter returns the writer for the log lines of --follow: stdout
// in the table format; stderr in machine-readable modes (-o json|yaml, -q),
// where stdout holds only data.
func followLogWriter(cmd *cobra.Command) io.Writer {
	if printer.MachineReadable() {
		return cmd.ErrOrStderr()
	}
	return cmd.OutOrStdout()
}

// printOperation ends deploy, stop, clean and rollback once the server has
// accepted the operation (HTTP 202). With --follow it waits for the final
// status (followOperation). Else -q prints the log ID, -o json|yaml prints
// resp and the table format prints message.
func printOperation(cmd *cobra.Command, c *client.Client, id, op, logID string, resp any, message string) error {
	if follow, _ := cmd.Flags().GetBool("follow"); follow {
		return followOperation(cmd, c, id, op, logID)
	}
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, logID)
		return nil
	}
	switch printer.Format {
	case output.FormatJSON:
		return printer.PrintJSON(resp)
	case output.FormatYAML:
		return printer.PrintYAML(resp)
	default:
		printer.PrintMessage("%s", message)
		return nil
	}
}

// followOperation follows an operation to its final status. The table
// format streams the log to stdout. In machine-readable modes the log goes
// to stderr, so stdout holds only data: -q prints the log ID, other formats
// print the instance as read after the operation (also after a failed
// one; the exit code shows the result).
func followOperation(cmd *cobra.Command, c *client.Client, id, op, logID string) error {
	followErr := followLogs(c, id, op, followLogWriter(cmd), cmd.ErrOrStderr())
	if !printer.MachineReadable() {
		return followErr
	}
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, logID)
		return followErr
	}
	inst, err := c.GetStack(id)
	if err != nil {
		if followErr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not read stack %s: %v\n", id, err)
			return followErr
		}
		return fmt.Errorf("reading stack %s after the %s: %w", id, op, err)
	}
	if err := printInstance(inst); err != nil {
		return err
	}
	return followErr
}

// followLogsCtx is the testable core of followLogs. It does NOT install a
// signal handler — the caller owns ctx and is responsible for cancelling
// it on shutdown. op is the operation that the command started (deploy,
// stop, clean, rollback), or followOpLogs. Returns nil when:
//   - the operation reaches a terminal non-error status (running,
//     stopped, draft); after a normal server close it reads the instance
//     for the status;
//   - ctx is cancelled before any other error surfaces (Ctrl-C path).
//
// For an operation, it reads the instance right after the first connect:
// the server sets the in-progress status (deploying, stopping, cleaning)
// before it answers 202, so a terminal status there means that the
// operation ended before the subscribe.
//
// When the server closes the connection with "token expired", it renews
// the session and connects again like `stack watch`, then reads the
// instance so a terminal status during the gap counts.
//
// Returns an error for a failed terminal status (error, partial), or when
// the stream ends early. The error for an early end says that the
// operation continues on the server and how to see the result.
func followLogsCtx(ctx context.Context, c *client.Client, instanceID, op string, out, warn io.Writer) error {
	var lastReconnect time.Time
	catchUp := client.StreamOptions{
		AfterSubscribe: func(ctx context.Context) (*types.StreamResult, error) {
			return followCatchUp(ctx, c, instanceID, warn), nil
		},
	}
	opts := client.StreamOptions{}
	if op != followOpLogs {
		opts = catchUp
	}
	for {
		result, err := c.StreamDeploymentLogsWithOptions(ctx, instanceID, out, warn, opts)
		if err != nil {
			if ctx.Err() != nil {
				// Ctrl-C / parent cancellation — surface as clean exit so
				// the operator's intentional interrupt doesn't look like a
				// command failure.
				return nil
			}
			var closeErr *client.WSClosedError
			if !errors.As(err, &closeErr) {
				return followStoppedError(err, instanceID, op)
			}
			outcome, rerr := renewAfterClose(ctx, c, closeErr, &lastReconnect, warn)
			switch outcome {
			case renewReconnect:
				// Events during the renew and dial gap are lost: read the
				// instance after the reconnect.
				opts = catchUp
				continue
			case renewCancelled:
				return nil
			default:
				return followStoppedError(followCloseError(closeErr, outcome, rerr), instanceID, op)
			}
		}
		return followEndError(ctx, c, instanceID, op, result, warn)
	}
}

// followEndError returns the error for the end of a stream. A normal close
// (code 1000, for example a server restart) ends the stream without a
// final status: then it reads the instance and fails when the status is not
// final, so the exit code never claims a result that stackctl did not see.
func followEndError(ctx context.Context, c *client.Client, instanceID, op string, result *types.StreamResult, warn io.Writer) error {
	if result == nil || client.IsTerminalStatus(result.Status) {
		return followResultError(instanceID, op, result)
	}
	if final := followCatchUp(ctx, c, instanceID, warn); final != nil {
		return followResultError(instanceID, op, final)
	}
	if ctx.Err() != nil {
		return nil
	}
	return followStoppedError(errors.New("the server closed the connection before the operation ended"), instanceID, op)
}

// followCloseError returns the message for a server close that ends
// --follow. It does not tell the user to run the command again: the
// operation continues on the server.
func followCloseError(closeErr *client.WSClosedError, outcome renewOutcome, rerr error) error {
	if !closeErr.TokenExpired() {
		return closeErr
	}
	reason := "the server closed the renewed connection again"
	switch outcome {
	case renewNoRefreshToken:
		reason = "the login has no refresh token, for example an SSO login"
	case renewFailed:
		reason = fmt.Sprintf("session renewal failed: %v", rerr)
	}
	return fmt.Errorf("connection closed by the server: token expired; stackctl could not renew the session (%s)", reason)
}

// followStoppedError adds to err that the operation continues on the server
// and how to see its result. It never suggests starting the operation
// again.
func followStoppedError(err error, instanceID, op string) error {
	what := "The operation"
	if op != followOpLogs {
		what = "The " + op
	}
	return fmt.Errorf("%w\n%s continues on the server. Do not start it again. Run 'stackctl login' if necessary, then 'stackctl stack watch --id %s' or 'stackctl stack status %s' to see the result",
		err, what, instanceID, instanceID)
}

// followCatchUp reads the instance (GET /api/v1/stack-instances/:id) and
// returns its status as a stream result when the status is terminal, else
// nil. A failed read writes a warning to warn and returns nil.
func followCatchUp(ctx context.Context, c *client.Client, instanceID string, warn io.Writer) *types.StreamResult {
	if ctx.Err() != nil {
		return nil
	}
	inst, err := c.GetStack(instanceID)
	if err != nil {
		fmt.Fprintf(warn, "Warning: could not read the status of instance %s: %v\n", instanceID, err)
		return nil
	}
	if !client.IsTerminalStatus(inst.Status) {
		return nil
	}
	return &types.StreamResult{Status: inst.Status, ErrorMessage: inst.ErrorMessage}
}

// followResultError returns an error for a failed terminal status of a
// followed operation, else nil. The message names the operation.
func followResultError(instanceID, op string, result *types.StreamResult) error {
	if result == nil || !client.IsFailedStatus(result.Status) {
		return nil
	}
	name := op
	if name == followOpLogs {
		name = "operation"
	}
	detail := client.SanitizeServerText(result.ErrorMessage)
	if result.Status == "partial" {
		msg := name + " partially failed (status partial): some charts did not deploy"
		if detail != "" {
			msg += ": " + detail
		}
		return fmt.Errorf("%s. Run 'stackctl stack status %s' to see the charts", msg, instanceID)
	}
	if detail != "" {
		return fmt.Errorf("%s failed (status %s): %s", name, result.Status, detail)
	}
	return fmt.Errorf("%s failed (status %s)", name, result.Status)
}

// renewOutcome is the result of renewAfterClose.
type renewOutcome int

const (
	// renewReconnect: the session is renewed; connect again.
	renewReconnect renewOutcome = iota
	// renewCancelled: Ctrl-C during the renewal (clean exit).
	renewCancelled
	// renewNotExpired: the close reason is not "token expired" (for
	// example "session revoked"). A renewal does not help.
	renewNotExpired
	// renewTooSoon: a second "token expired" within stackWatchMinReconnect.
	renewTooSoon
	// renewNoRefreshToken: the session has no refresh token (SSO login).
	renewNoRefreshToken
	// renewFailed: the renewal failed; the error has the reason.
	renewFailed
)

// renewAfterClose handles a close with code 1008 of a WebSocket stream
// (`stack watch`, `--follow`). After "token expired" it renews the session,
// at most once per stackWatchMinReconnect. The error is set only for
// renewFailed.
func renewAfterClose(ctx context.Context, c *client.Client, closeErr *client.WSClosedError, lastReconnect *time.Time, warn io.Writer) (renewOutcome, error) {
	if !closeErr.TokenExpired() {
		return renewNotExpired, nil
	}
	if time.Since(*lastReconnect) < stackWatchMinReconnect {
		return renewTooSoon, nil
	}
	renewed, rerr := c.RenewSession()
	if ctx.Err() != nil {
		return renewCancelled, nil
	}
	if rerr != nil {
		return renewFailed, rerr
	}
	if !renewed {
		return renewNoRefreshToken, nil
	}
	*lastReconnect = time.Now()
	fmt.Fprintln(warn, "Note: the access token expired. Reconnecting with a renewed token.")
	return renewReconnect, nil
}

// renewForReconnect is renewAfterClose for `stack watch`: true means connect
// again. False with a nil error means Ctrl-C during the renewal. Else the
// error is the close error (a new watch can renew the session), with the
// renewal error when the renewal failed.
func renewForReconnect(ctx context.Context, c *client.Client, closeErr *client.WSClosedError, lastReconnect *time.Time, warn io.Writer) (bool, error) {
	outcome, rerr := renewAfterClose(ctx, c, closeErr, lastReconnect, warn)
	switch outcome {
	case renewReconnect:
		return true, nil
	case renewCancelled:
		return false, nil
	case renewFailed:
		return false, fmt.Errorf("%w (session renewal failed: %v)", closeErr, rerr)
	default:
		return false, closeErr
	}
}

const flagPageSize = "page-size"

// followHelp describes the --follow result and the session handling. It is
// part of the help of every command with --follow that waits for a status.
const followHelp = `With --follow, the exit code shows the result of the operation:
  - running, stopped or draft: exit code 0.
  - error or failed: exit code 1. The operation failed.
  - partial: exit code 1. Some charts deployed and others failed.
  - Ctrl-C (SIGINT): exit code 0; the operation continues on the server.
The command reads the instance status after it connects, so an operation
that ends before the connection is complete counts.
When the access token expires during a long operation (server close
"token expired"), the command renews the session, connects again and reads
the instance status, so a status change during the reconnect is not lost.
The command stops with exit code 1 when it cannot follow the operation to
the end: the server ends the session ("session revoked"), the login has no
refresh token (SSO login), the renewal fails, the connection is lost, or
the server closes the connection normally (for example on a restart) while
the status is not final. The operation continues on the server. Do not start it again. Run
'stackctl stack watch --id <id>' or 'stackctl stack status <id>' to see
the result (after 'stackctl login' if necessary).
--follow works with an API key from k8s-stack-manager v0.8.0. An older
server refuses an API key for live updates: use a login session, or run
the command without --follow and use 'stackctl stack status <id>'.
Without --follow, -o json|yaml prints the response of the server (log_id,
message) and -q the log ID. With --follow in these modes the log goes to
stderr; stdout gets the instance after the operation (-q: the log ID).`

var stackCmd = &cobra.Command{
	Use:   "stack",
	Short: "Manage stack instances",
	Long: `Create, deploy, monitor, and manage stack instances.

Most commands accept a stack name or UUID as the argument. Purely numeric
values (e.g. "42") are always treated as IDs, not names.`,
}

var stackListCmd = &cobra.Command{
	Use:   "list",
	Short: "List stack instances",
	Long: `List stack instances with optional filtering.

The --definition flag accepts either a definition name or ID.

The --team flag accepts a team name (without case), a team ID or "mine"
(the teams you belong to). It needs a k8s-stack-manager release with
teams; an older server would ignore the filter, so the command stops with
an error when the server has no teams route.

The server returns one page (default 25 items, --page-size up to 100).
When it has more items, the command writes "Showing X of TOTAL" to stderr.
-q without --page prints the IDs of all pages.

Examples:
  stackctl stack list
  stackctl stack list --mine
  stackctl stack list --team platform
  stackctl stack list --team mine
  stackctl stack list --status running --cluster 5b6c7d8e-9f0a-4b1c-8d2e-3f4a5b6c7d8e
  stackctl stack list --definition example-dev
  stackctl stack list -o json
  stackctl stack list -q | xargs -I{} stackctl stack deploy {}`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}

		params := map[string]string{}

		mine, _ := cmd.Flags().GetBool("mine")
		if mine {
			params["owner"] = "me"
		}
		if owner, _ := cmd.Flags().GetString("owner"); owner != "" {
			params["owner"] = owner
		}
		if status, _ := cmd.Flags().GetString("status"); status != "" {
			params["status"] = status
		}
		if cluster, _ := cmd.Flags().GetString("cluster"); cluster != "" {
			params["cluster_id"] = cluster
		}
		if def, _ := cmd.Flags().GetString("definition"); def != "" {
			defID, err := resolveDefinitionID(c, def)
			if err != nil {
				return err
			}
			params["definition_id"] = defID
		}
		if cmd.Flags().Changed("team") {
			team, _ := cmd.Flags().GetString("team")
			teamFilter, err := resolveTeamFilter(c, team)
			if err != nil {
				return err
			}
			params["team"] = teamFilter
		}
		if cmd.Flags().Changed("page") {
			page, _ := cmd.Flags().GetInt("page")
			if page > 0 {
				params["page"] = strconv.Itoa(page)
			}
		}
		if cmd.Flags().Changed(flagPageSize) {
			pageSize, _ := cmd.Flags().GetInt(flagPageSize)
			if pageSize > 0 {
				params["pageSize"] = strconv.Itoa(pageSize)
			}
		}

		if quietAllPages(cmd) {
			return printAllIDs(params, c.ListStacks, func(item types.StackInstance) string { return item.ID })
		}

		resp, err := c.ListStacks(params)
		if err != nil {
			return err
		}
		defer printListFooter(cmd, len(resp.Data), resp.Total)

		if printer.Quiet {
			ids := make([]string, len(resp.Data))
			for i, s := range resp.Data {
				ids[i] = s.ID
			}
			printer.PrintIDs(ids)
			return nil
		}

		switch printer.Format {
		case output.FormatJSON:
			return printer.PrintJSON(resp)
		case output.FormatYAML:
			return printer.PrintYAML(resp)
		default:
			return printStackTable(resp.Data)
		}
	},
}

// printStackTable prints stack instances as the table of "stack list".
func printStackTable(items []types.StackInstance) error {
	headers := []string{"ID", "NAME", "STATUS", "OWNER", "TEAM", "BRANCH", "CLUSTER", "DEPLOYED AT", "EXPIRES"}
	rows := make([][]string, len(items))
	for i, s := range items {
		cluster := s.ClusterName
		if cluster == "" && s.ClusterID != nil {
			cluster = *s.ClusterID
		}
		rows[i] = []string{
			s.ID,
			s.Name,
			printer.StatusColor(s.Status),
			displayName(s.OwnerUsername, s.Owner),
			client.SanitizeServerText(displayName(s.TeamName, s.TeamID)),
			s.Branch,
			cluster,
			formatTime(s.DeployedAt),
			expiryText(s.TTLMinutes, s.ExpiresAt),
		}
	}
	return printer.PrintTable(headers, rows)
}

var stackGetCmd = &cobra.Command{
	Use:   "get <name|id>",
	Short: "Show stack instance details",
	Long: `Show detailed information about a stack instance.

The table output shows the expiry time and, for a running stack, the
access URLs (from the stack status). The owner, cluster and definition
show the name and the ID when the server sends the name (k8s-stack-manager
v0.7.0 or later), else the ID.

After a rollback the running values can differ from the stored overrides
(values_drift). The command then writes a warning to stderr: the next
deploy applies the stored overrides again. -o json and -o yaml include
values_drift and warning.

Examples:
  stackctl stack get my-stack
  stackctl stack get 550e8400-e29b-41d4-a716-446655440000
  stackctl stack get my-stack -o json`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		instance, err := c.GetStack(id)
		if err != nil {
			return err
		}
		if instance.ValuesDrift && strings.TrimSpace(instance.Warning) == "" {
			instance.Warning = types.ValuesDriftWarning
		}

		// Access URLs come from the status endpoint. Only a running stack
		// has them; the call is best-effort: one request, no retry, a short
		// timeout, and any error omits the URLs.
		var urls []string
		if printer.Format == output.FormatTable && !printer.Quiet && strings.EqualFold(instance.Status, "running") {
			if status, statusErr := bestEffortClient(c).GetStackStatus(id); statusErr == nil {
				urls = ingressURLs(status)
			}
		}

		if err := printInstanceWithURLs(instance, urls); err != nil {
			return err
		}
		if instance.ValuesDrift {
			printServerWarning(cmd, instance.Warning)
		}
		return nil
	},
}

var stackCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new stack instance",
	Long: `Create a new stack instance from a definition.

The --definition flag accepts either a definition name or ID.

Examples:
  stackctl stack create --name my-stack --definition example-dev
  stackctl stack create --name my-stack --definition e9af3b10-4633-436b-a131-975a3b598e3e
  stackctl stack create --name my-stack --definition example-dev --branch feature/xyz --cluster 5b6c7d8e-9f0a-4b1c-8d2e-3f4a5b6c7d8e --ttl 120
  stackctl stack create --name my-stack --definition example-dev --stop-at "2026-10-17 18:00"
  stackctl stack create --name my-stack --definition example-dev --team platform

` + expiryFlagsHelp,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		name, _ := cmd.Flags().GetString("name")
		defNameOrID, _ := cmd.Flags().GetString("definition")
		branch, _ := cmd.Flags().GetString("branch")
		clusterID, _ := cmd.Flags().GetString("cluster")
		expiry, err := readExpiryFlags(cmd)
		if err != nil {
			return err
		}

		c, err := newClient()
		if err != nil {
			return err
		}
		if err := checkExpiryLimit(c, expiry); err != nil {
			return err
		}

		defID, err := resolveDefinitionID(c, defNameOrID)
		if err != nil {
			return err
		}
		teamID, err := readTeamFlag(cmd, c)
		if err != nil {
			return err
		}

		req := &types.CreateStackRequest{
			Name:              name,
			StackDefinitionID: defID,
			Branch:            branch,
			ClusterID:         clusterID,
			TTLMinutes:        expiry.ttl,
			ExpiresAt:         expiry.stopAt,
			TeamID:            teamID,
		}

		created, err := c.CreateStack(req)
		if err != nil {
			return err
		}

		if err := printInstance(created); err != nil {
			return err
		}
		return errors.Join(checkStopApplied("stop-at", expiry.stopAt, created), checkTeamApplied(teamID, created.TeamID))
	},
}

var stackUpdateCmd = &cobra.Command{
	Use:   "update <name|id>",
	Short: "Rename a stack instance, or change its branch, TTL or stop time",
	Long: `Change the name, the branch, the TTL or the fixed stop time of a stack
instance (a partial update: the command sends only the flags you give).

--name renames the stack. The name must be a DNS label (lowercase a-z, 0-9
and '-', start and end with a letter or digit, at most 50 characters). The
namespace does not change. When the server refuses the name (another stack
on the cluster has it), the command prints the message and the free names.

--ttl sets a new TTL from now. --ttl 0 clears the expiry. --stop-at sets a
fixed stop time.

A new branch applies at the next deploy.

Examples:
  stackctl stack update my-stack --name my-stack-2
  stackctl stack update my-stack --branch feature/xyz
  stackctl stack update my-stack --ttl 0
  stackctl stack update my-stack --stop-at 2026-10-17T18:00:00+02:00

` + expiryFlagsHelp,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		expiry, err := readExpiryFlags(cmd)
		if err != nil {
			return err
		}
		req := &types.UpdateStackRequest{TTLMinutes: expiry.ttl, ExpiresAt: expiry.stopAt}
		if cmd.Flags().Changed("name") {
			name, _ := cmd.Flags().GetString("name")
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("--name cannot be empty")
			}
			req.Name = &name
		}
		if cmd.Flags().Changed("branch") {
			branch, _ := cmd.Flags().GetString("branch")
			if strings.TrimSpace(branch) == "" {
				return fmt.Errorf("--branch cannot be empty")
			}
			req.Branch = &branch
		}
		if req.Name == nil && req.Branch == nil && req.TTLMinutes == nil && req.ExpiresAt == nil {
			return fmt.Errorf("nothing to update: set --name, --branch, --ttl or --stop-at")
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}
		if err := checkExpiryLimit(c, expiry); err != nil {
			return err
		}

		updated, err := c.UpdateStack(id, req)
		if err != nil {
			return err
		}
		if err := printInstance(updated); err != nil {
			return err
		}
		return checkStopApplied("stop-at", expiry.stopAt, updated)
	},
}

var stackDeployCmd = &cobra.Command{
	Use:   "deploy <name|id>",
	Short: "Deploy a stack instance",
	Long: `Trigger a deployment for a stack instance.

Use --follow to stream deployment logs in real-time until completion.

` + followHelp + `

Examples:
  stackctl stack deploy my-stack
  stackctl stack deploy my-stack --follow
  stackctl stack deploy 550e8400-e29b-41d4-a716-446655440000`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDryRun(cmd, "Would deploy stack %s", args[0]) {
			return nil
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		resp, err := c.DeployStack(id)
		if err != nil {
			return err
		}

		return printOperation(cmd, c, id, followOpDeploy, resp.LogID, resp,
			fmt.Sprintf("Deploying stack %s... (log ID: %s)", id, resp.LogID))
	},
}

var stackStopCmd = &cobra.Command{
	Use:   "stop <name|id>",
	Short: "Stop a stack instance",
	Long: `Stop a running stack instance.

Use --follow to stream logs in real-time until completion.

` + followHelp + `

Examples:
  stackctl stack stop my-stack
  stackctl stack stop my-stack --follow`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDryRun(cmd, "Would stop stack %s", args[0]) {
			return nil
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		resp, err := c.StopStack(id)
		if err != nil {
			return err
		}

		return printOperation(cmd, c, id, followOpStop, resp.LogID, resp,
			fmt.Sprintf("Stopping stack %s... (log ID: %s)", id, resp.LogID))
	},
}

var stackCleanCmd = &cobra.Command{
	Use:   "clean <name|id>",
	Short: "Undeploy and remove namespace for a stack instance",
	Long: `Undeploy a stack instance and remove its namespace.

This is a destructive operation. You will be prompted for confirmation
unless --yes is specified. Use --follow to stream logs in real-time.

` + followHelp + `

Examples:
  stackctl stack clean my-stack
  stackctl stack clean my-stack --yes
  stackctl stack clean my-stack --yes --follow`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDryRun(cmd, "Would clean stack %s (undeploy + remove namespace)", args[0]) {
			return nil
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		if err := confirmAction(cmd, fmt.Sprintf("This will undeploy and remove the namespace for stack %s. Continue? (y/n): ", id)); err != nil {
			return err
		}

		resp, err := c.CleanStack(id)
		if err != nil {
			return err
		}

		return printOperation(cmd, c, id, followOpClean, resp.LogID, resp,
			fmt.Sprintf("Cleaning stack %s... (log ID: %s)", id, resp.LogID))
	},
}

var stackDeleteCmd = &cobra.Command{
	Use:   "delete <name|id>",
	Short: "Delete a stack instance",
	Long: `Permanently delete a stack instance.

This is a destructive operation. You will be prompted for confirmation
unless --yes is specified.

Examples:
  stackctl stack delete my-stack
  stackctl stack delete my-stack --yes`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return deleteByID(cmd, args,
			"This will permanently delete stack %s. Continue? (y/n): ",
			resolveStackID,
			func(c *client.Client, id string) error { return c.DeleteStack(id) },
			"Deleted stack %s",
		)
	},
}

var stackStatusCmd = &cobra.Command{
	Use:   "status <name|id>",
	Short: "Show pod status for a stack instance",
	Long: `Show the current status and the pods of a stack instance, per chart.

The table shows one row per pod. A chart without pods (for example a
stopped chart) shows one row with the chart status. Access URLs are listed
below the table. -o json and -o yaml print the full API response.

Examples:
  stackctl stack status my-stack
  stackctl stack status my-stack -o json`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		status, err := c.GetStackStatus(id)
		if err != nil {
			return err
		}

		if printer.Quiet {
			fmt.Fprintln(printer.Writer, id)
			return nil
		}

		switch printer.Format {
		case output.FormatJSON:
			return printer.PrintJSON(status)
		case output.FormatYAML:
			return printer.PrintYAML(status)
		default:
			return printStatusTable(status)
		}
	},
}

// nowFunc returns the current time. Tests replace it for stable output.
var nowFunc = time.Now

// bestEffortTimeout is the timeout of optional extra calls (see
// bestEffortClient). A variable so tests can shorten it.
var bestEffortTimeout = 5 * time.Second

// bestEffortClient returns a client for an optional extra call: same server
// and credentials as c, one attempt (no retry), no session renewal, and a
// timeout of bestEffortTimeout.
func bestEffortClient(c *client.Client) *client.Client {
	q := client.New(c.BaseURL)
	q.APIKey = c.APIKey
	q.Token = c.Token
	q.Debug = c.Debug
	q.DebugWriter = c.DebugWriter
	q.WarnWriter = c.WarnWriter
	q.RetryBackoff = []time.Duration{} // non-nil and empty: no retry
	q.HTTPClient = &http.Client{Timeout: bestEffortTimeout}
	if c.HTTPClient != nil {
		q.HTTPClient.Transport = c.HTTPClient.Transport
	}
	return q
}

// publicBestEffortClient is bestEffortClient without credentials, for an
// optional call of a public route (for example GET /api/v1/ui-config).
func publicBestEffortClient(c *client.Client) *client.Client {
	q := bestEffortClient(c)
	q.APIKey = ""
	q.Token = ""
	return q
}

// bestEffortCtx runs call (an optional extra call) and returns its result.
// ok is false when the call fails or ctx ends first; the call then ends on
// its own within its timeout.
func bestEffortCtx[T any](ctx context.Context, call func() (T, error)) (res T, ok bool) {
	type result struct {
		val T
		err error
	}
	done := make(chan result, 1)
	go func() {
		val, err := call()
		done <- result{val, err}
	}()
	select {
	case r := <-done:
		return r.val, r.err == nil
	case <-ctx.Done():
		return res, false
	}
}

// printStatusTable prints the per-chart pod table of a stack status.
func printStatusTable(status *types.InstanceStatus) error {
	printer.PrintMessage("Status: %s", printer.StatusColor(status.Status))
	podCount := 0
	for _, ch := range status.Charts {
		podCount += len(ch.Pods)
	}
	if podCount == 0 {
		printer.PrintMessage("No pods found.")
	} else {
		headers := []string{"CHART", "POD", "PHASE", "READY", "RESTARTS", "AGE", "IMAGE"}
		var rows [][]string
		now := nowFunc()
		for _, ch := range status.Charts {
			if len(ch.Pods) == 0 {
				rows = append(rows, []string{ch.ChartName, "-", printer.StatusColor(ch.Status), "-", "-", "-", "-"})
				continue
			}
			for _, p := range ch.Pods {
				rows = append(rows, []string{
					ch.ChartName,
					p.Name,
					printer.StatusColor(p.Phase),
					strconv.FormatBool(p.Ready),
					strconv.Itoa(int(p.RestartCount)),
					formatAge(p.StartTime, now),
					p.Image,
				})
			}
		}
		if err := printer.PrintTable(headers, rows); err != nil {
			return err
		}
	}
	if urls := ingressURLs(status); len(urls) > 0 {
		printer.PrintMessage("URLs:")
		for _, u := range urls {
			printer.PrintMessage("  %s", u)
		}
	}
	return nil
}

// ingressURLs returns the unique access URLs of a stack status, in API order.
func ingressURLs(status *types.InstanceStatus) []string {
	if status == nil {
		return nil
	}
	seen := map[string]bool{}
	var urls []string
	for _, ing := range status.Ingresses {
		if ing.URL == "" || seen[ing.URL] {
			continue
		}
		seen[ing.URL] = true
		urls = append(urls, ing.URL)
	}
	return urls
}

// formatAge returns the age of start relative to now in kubectl style
// (45s, 12m, 3h, 2d), or "-" when start is unknown.
func formatAge(start *time.Time, now time.Time) string {
	if start == nil || start.IsZero() {
		return "-"
	}
	d := now.Sub(*start)
	switch {
	case d < 0:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

var stackLogsCmd = &cobra.Command{
	Use:   "logs <name|id>",
	Short: "Show latest deployment log for a stack instance",
	Long: `Show the latest deployment log for a stack instance.

Use --follow to stream logs from an active deployment in real-time.

Examples:
  stackctl stack logs my-stack
  stackctl stack logs my-stack --follow
  stackctl stack logs my-stack -o json`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		follow, _ := cmd.Flags().GetBool("follow")
		if follow {
			followErr := followLogs(c, id, followOpLogs, followLogWriter(cmd), cmd.ErrOrStderr())
			if followErr != nil || !printer.MachineReadable() {
				return followErr
			}
			// -o json|yaml and -q: the stream went to stderr; stdout
			// gets the log as without --follow.
		}

		log, err := c.GetStackLogs(id)
		if err != nil {
			return err
		}

		if printer.Quiet {
			fmt.Fprintln(printer.Writer, log.ID)
			return nil
		}

		switch printer.Format {
		case output.FormatJSON:
			return printer.PrintJSON(log)
		case output.FormatYAML:
			return printer.PrintYAML(log)
		default:
			fields := []output.KeyValue{
				{Key: "Log ID", Value: log.ID},
				{Key: "Action", Value: log.Action},
				{Key: "Status", Value: printer.StatusColor(log.Status)},
				{Key: "Output", Value: log.Output},
			}
			return printer.PrintSingle(log, fields)
		}
	},
}

var stackCloneCmd = &cobra.Command{
	Use:   "clone <name|id>",
	Short: "Clone a stack instance",
	Long: `Clone a stack instance, creating a new instance with the same configuration.

The clone gets the quota override of the source only when you can change
the source (owner, admin or devops) and the override is within the cluster
quota (admin and devops can copy a higher override). When the server does
not copy the quota override, the command writes its warning to stderr
(k8s-stack-manager v0.7.0 or later).

Without --ttl and --stop-at the clone gets the TTL of the source, or its
fixed stop time when that is in the future.

Examples:
  stackctl stack clone my-stack
  stackctl stack clone my-stack --ttl 240
  stackctl stack clone my-stack --stop-at "2026-10-17 18:00"
  stackctl stack clone my-stack -q

` + expiryFlagsHelp,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		expiry, err := readExpiryFlags(cmd)
		if err != nil {
			return err
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}
		if err := checkExpiryLimit(c, expiry); err != nil {
			return err
		}

		teamID, err := readTeamFlag(cmd, c)
		if err != nil {
			return err
		}

		var req *types.CloneStackRequest
		if expiry.ttl != nil || expiry.stopAt != nil || teamID != nil {
			req = &types.CloneStackRequest{TTLMinutes: expiry.ttl, ExpiresAt: expiry.stopAt, TeamID: teamID}
		}
		instance, err := c.CloneStackWith(id, req)
		if err != nil {
			return err
		}
		printServerWarning(cmd, instance.Warning)

		// Table: a short message. Quiet, JSON, YAML and custom formats:
		// the instance, as stack create prints it.
		if printer.Format == output.FormatTable && !printer.Quiet {
			printer.PrintMessage("Cloned stack %s → new stack %s", id, instance.ID)
		} else if err := printInstance(instance); err != nil {
			return err
		}
		return errors.Join(checkStopApplied("stop-at", expiry.stopAt, instance), checkTeamApplied(teamID, instance.TeamID))
	},
}

var stackExtendCmd = &cobra.Command{
	Use:   "extend <name|id>",
	Short: "Add N minutes to the expiry of a stack instance, or extend it until a time",
	Long: `Add N minutes to the stack's expiry (never shortens it), or set the expiry
to a later time.

--minutes N adds N minutes to the current expiry of the stack, or to now
when the stack has already expired. The server never makes the expiry
earlier, does not change the TTL of the stack, and caps the new expiry at
the TTL limit of the server (30 days by default) from now. The output
shows the old and the new expiry.

--until TIME sets the expiry to TIME (` + stopAtHelp + `).
TIME must be after the current expiry and at most the TTL limit of the
server from now. It works for a TTL and for a fixed stop time and does not
change the TTL. It needs k8s-stack-manager v0.12.0 or later.

--reset-ttl M is deprecated. It uses the old behaviour of the API: the TTL
of the stack becomes M minutes and the expiry becomes now + M minutes. This
can make the expiry earlier. The server answers with a deprecation warning,
which the command writes to stderr.

--yes is accepted for compatibility with older scripts and has no effect.

Examples:
  stackctl stack extend my-stack --minutes 60
  stackctl stack extend my-stack --minutes 120 -o json
  stackctl stack extend my-stack --until "2026-10-17 18:00"`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		minutes, _ := cmd.Flags().GetInt("minutes")
		resetTTL, _ := cmd.Flags().GetInt("reset-ttl")
		useMinutes := cmd.Flags().Changed("minutes")
		useReset := cmd.Flags().Changed("reset-ttl")
		useUntil := cmd.Flags().Changed("until")
		var until time.Time
		if useUntil {
			raw, _ := cmd.Flags().GetString("until")
			var err error
			if until, err = parseStopAt("until", raw); err != nil {
				return err
			}
		}
		switch {
		case useUntil && useMinutes:
			return fmt.Errorf("--until and --minutes cannot be used together")
		case useUntil && useReset:
			return fmt.Errorf("--until and --reset-ttl cannot be used together")
		case useMinutes && useReset:
			return fmt.Errorf("--minutes and --reset-ttl cannot be used together")
		case !useMinutes && !useReset && !useUntil:
			return fmt.Errorf("--minutes or --until is required")
		case useUntil && !until.After(nowFunc()):
			return fmt.Errorf("--until %s is in the past", until.Format(time.RFC3339))
		case useMinutes && minutes <= 0:
			return fmt.Errorf("--minutes must be a positive integer")
		case useReset && resetTTL <= 0:
			return fmt.Errorf("--reset-ttl must be a positive integer")
		}

		c, err := newClient()
		if err != nil {
			return err
		}
		c.WarnWriter = cmd.ErrOrStderr()

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		current, err := c.GetStack(id)
		if err != nil {
			return err
		}
		oldExpiry := current.ExpiresAt

		if useUntil {
			if oldExpiry != nil && !until.After(*oldExpiry) {
				return fmt.Errorf("--until %s is not after the current expiry %s; stack extend never makes the expiry earlier",
					until.Format(time.RFC3339), formatTime(oldExpiry))
			}
			if maxMinutes, ok := serverMaxTTLMinutes(c); ok {
				if err := checkStopLimit("until", until, maxMinutes); err != nil {
					return err
				}
			}
			updated, err := c.ExtendStackUntil(id, until)
			if err != nil {
				return err
			}
			if err := printExtendUntilResult(id, updated, oldExpiry); err != nil {
				return err
			}
			return checkStopApplied("until", &until, updated)
		}

		var updated *types.StackInstance
		if useReset {
			updated, err = c.ResetStackTTL(id, resetTTL)
		} else {
			updated, err = c.ExtendStack(id, minutes)
		}
		if err != nil {
			return err
		}

		// A server without support for "minutes" (before v0.6.0) ignores
		// the field and resets the expiry to now + TTL. Detect that after
		// the output, so the result is still shown, and exit non-zero.
		// The 30-day default cap applies first; only when that check fails,
		// the command reads the TTL limit of the server (a lower limit caps
		// the expiry earlier) and checks again.
		var notAdded error
		if !useReset {
			notAdded = checkMinutesAdded(minutes, oldExpiry, updated, defaultMaxTTLDays*24*60)
			if notAdded != nil {
				if maxMinutes, ok := serverMaxTTLMinutes(c); ok && maxMinutes != defaultMaxTTLDays*24*60 {
					notAdded = checkMinutesAdded(minutes, oldExpiry, updated, maxMinutes)
				}
			}
		}

		if err := printExtendResult(id, updated, oldExpiry, useReset, minutes, resetTTL); err != nil {
			return err
		}
		return notAdded
	},
}

// printExtendResult prints the result of stack extend in the output format.
func printExtendResult(id string, updated *types.StackInstance, oldExpiry *time.Time, useReset bool, minutes, resetTTL int) error {
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, id)
		return nil
	}

	switch printer.Format {
	case output.FormatJSON:
		return printer.PrintJSON(updated)
	case output.FormatYAML:
		return printer.PrintYAML(updated)
	default:
		if useReset {
			printer.PrintMessage("Reset the TTL of stack %s to %d minutes", id, resetTTL)
		} else {
			printer.PrintMessage("Extended stack %s by %d minutes", id, minutes)
		}
		printer.PrintMessage("Old expiry: %s", formatTime(oldExpiry))
		printer.PrintMessage("New expiry: %s", formatTime(updated.ExpiresAt))
		return nil
	}
}

// printExtendUntilResult prints the result of stack extend --until.
func printExtendUntilResult(id string, updated *types.StackInstance, oldExpiry *time.Time) error {
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, id)
		return nil
	}

	switch printer.Format {
	case output.FormatJSON:
		return printer.PrintJSON(updated)
	case output.FormatYAML:
		return printer.PrintYAML(updated)
	default:
		printer.PrintMessage("Extended stack %s", id)
		printer.PrintMessage("Old expiry: %s", formatTime(oldExpiry))
		printer.PrintMessage("New expiry: %s", formatTime(updated.ExpiresAt))
		return nil
	}
}

// extendTolerance covers the time between the GET of the old expiry and
// the extend call, and rounding on the server.
const extendTolerance = 2 * time.Minute

// checkMinutesAdded returns an error when the server did not add minutes
// to the expiry: the new expiry is earlier than max(old expiry, server
// time) + minutes (minus extendTolerance) and is not at the cap of the
// server (now + capMinutes). The server time is updated_at of the response
// (the server sets it on extend), else the local clock.
func checkMinutesAdded(minutes int, oldExpiry *time.Time, updated *types.StackInstance, capMinutes int) error {
	serverNow := updated.UpdatedAt
	if serverNow.IsZero() {
		serverNow = nowFunc()
	}
	base := serverNow
	if oldExpiry != nil && oldExpiry.After(base) {
		base = *oldExpiry
	}
	expected := base.Add(time.Duration(minutes) * time.Minute)
	capAt := serverNow.Add(time.Duration(capMinutes) * time.Minute)

	newExpiry := updated.ExpiresAt
	if newExpiry != nil && (!newExpiry.Before(expected.Add(-extendTolerance)) || !newExpiry.Before(capAt.Add(-extendTolerance))) {
		return nil
	}
	return fmt.Errorf("the server did not add %d minutes (new expiry %s, expected about %s). "+
		"The server does not support --minutes; upgrade k8s-stack-manager to v0.6.0 or later",
		minutes, formatTime(newExpiry), formatTime(&expected))
}

var stackValuesCmd = &cobra.Command{
	Use:   "values <name|id>",
	Short: "Show merged Helm values for a stack instance",
	Long: `Show the merged Helm values of a stack instance, as deploy uses them.

Without --chart the command prints the values.yaml of every chart of the
stack's definition. Each chart starts with a "# chart: <name>" header.
--chart takes a chart name or ID and prints the YAML of that chart only.

--output-file writes the values to a new file instead of stdout. Without
--chart the file is the ZIP archive from the API (one values.yaml per
chart). With --chart the file is the YAML of that chart. The file gets mode
0600 (values can hold secrets). An existing file is not overwritten unless
--force is given; --force replaces the file (a symlink is replaced, not
followed).

-o json and -o yaml print a map of chart name to values.

Examples:
  stackctl stack values my-stack
  stackctl stack values my-stack --chart my-chart
  stackctl stack values my-stack --chart 3f2b8c1e-5a4d-4e6f-9a7b-1c2d3e4f5a6b
  stackctl stack values my-stack --output-file my-stack-values.zip
  stackctl stack values my-stack --chart my-chart --output-file my-chart.yaml --force
  stackctl stack values my-stack -o json`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		chart, _ := cmd.Flags().GetString("chart")
		outputFile, _ := cmd.Flags().GetString("output-file")
		force, _ := cmd.Flags().GetBool("force")
		if outputFile != "" {
			if err := checkNoPathTraversal(outputFile); err != nil {
				return err
			}
			outputFile = filepath.Clean(outputFile)
			// Check before the API calls; writeFileAtomic checks again.
			if err := checkOutputFile(outputFile, force); err != nil {
				return err
			}
		} else if force {
			return fmt.Errorf("--force needs --output-file")
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		if outputFile != "" && chart == "" {
			data, _, err := c.ExportValues(id)
			if err != nil {
				return err
			}
			return writeValuesFile(id, outputFile, data, force)
		}

		charts, err := stackCharts(c, id)
		if err != nil {
			return err
		}
		if chart != "" {
			ch, err := matchChart(charts, strings.TrimSpace(chart), "the definition of stack "+id)
			if err != nil {
				return err
			}
			charts = []types.ChartConfig{*ch}
		}

		docs := make([]chartValuesDoc, 0, len(charts))
		for _, ch := range charts {
			data, err := c.GetChartValues(id, ch.ID)
			if err != nil {
				return fmt.Errorf("reading values of chart %s: %w", ch.ChartName, err)
			}
			docs = append(docs, chartValuesDoc{Name: ch.ChartName, YAML: data})
		}

		if outputFile != "" {
			return writeValuesFile(id, outputFile, docs[0].YAML, force)
		}

		if printer.Quiet {
			fmt.Fprintln(printer.Writer, id)
			return nil
		}

		switch printer.Format {
		case output.FormatJSON, output.FormatYAML:
			byChart := make(map[string]interface{}, len(docs))
			for _, d := range docs {
				var v interface{}
				if err := yaml.Unmarshal(d.YAML, &v); err != nil {
					return fmt.Errorf("parsing values of chart %s: %w", d.Name, err)
				}
				byChart[d.Name] = normalizeYAML(v)
			}
			if printer.Format == output.FormatJSON {
				return printer.PrintJSON(byChart)
			}
			return printer.PrintYAML(byChart)
		default:
			if len(docs) == 0 {
				printer.PrintMessage("Stack %s has no charts.", id)
				return nil
			}
			if chart != "" {
				return writeYAMLDoc(docs[0].YAML)
			}
			for i, d := range docs {
				if i > 0 {
					fmt.Fprintln(printer.Writer, "---")
				}
				fmt.Fprintf(printer.Writer, "# chart: %s\n", d.Name)
				if err := writeYAMLDoc(d.YAML); err != nil {
					return err
				}
			}
			return nil
		}
	},
}

// checkOutputFile refuses an existing path unless force is set. It does not
// follow a symlink (Lstat).
func checkOutputFile(path string, force bool) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.IsDir():
		return fmt.Errorf("%s is a directory", path)
	case err == nil && !force:
		return fmt.Errorf("%s already exists; use --force to replace it", path)
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("checking %s: %w", path, err)
	}
	return nil
}

// writeFileAtomic writes data to a new temp file with mode 0600 in the
// directory of path, then renames it to path. The rename replaces path
// itself: the mode of an existing file is not kept and a symlink is
// replaced, not followed. An existing path is refused unless force is set.
func writeFileAtomic(path string, data []byte, force bool) error {
	if err := checkOutputFile(path, force); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("writing file %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return fmt.Errorf("writing file %s: %w", path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing file %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing file %s: %w", path, err)
	}
	if !force {
		// Link fails when path appeared since the check: no overwrite.
		if err := os.Link(tmpName, path); err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("%s already exists; use --force to replace it", path)
			}
			// The file system has no hard links: check again and rename.
			if err := checkOutputFile(path, false); err != nil {
				return err
			}
		} else {
			return nil
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("writing file %s: %w", path, err)
	}
	return nil
}

// chartValuesDoc is the merged values.yaml of one chart.
type chartValuesDoc struct {
	Name string
	YAML []byte
}

// writeYAMLDoc writes a YAML document to the printer, ending with a newline.
func writeYAMLDoc(data []byte) error {
	if _, err := printer.Writer.Write(data); err != nil {
		return err
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		_, err := fmt.Fprintln(printer.Writer)
		return err
	}
	return nil
}

// writeValuesFile writes exported values to path (see writeFileAtomic)
// and prints a confirmation.
func writeValuesFile(id, path string, data []byte, force bool) error {
	if err := writeFileAtomic(path, data, force); err != nil {
		return err
	}
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, id)
		return nil
	}
	printer.PrintMessage("Wrote values of stack %s to %s", id, path)
	return nil
}

var stackCompareCmd = &cobra.Command{
	Use:   "compare <name|id> <name|id>",
	Short: "Compare two stack instances",
	Long: `Compare the merged Helm values of two stack instances, per chart.

The table shows for each chart whether the merged values differ. -o json
and -o yaml print the full API response, with the merged values of both
sides.

Examples:
  stackctl stack compare my-stack other-stack
  stackctl stack compare my-stack other-stack -o json`,
	Args:         cobra.ExactArgs(2),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}

		leftID, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}
		rightID, err := resolveStackID(c, args[1])
		if err != nil {
			return err
		}

		if leftID == rightID {
			return fmt.Errorf("cannot compare an instance with itself (both IDs are %s)", leftID)
		}

		result, err := c.CompareInstances(leftID, rightID)
		if err != nil {
			return err
		}

		if printer.Quiet {
			fmt.Fprintln(printer.Writer, leftID)
			fmt.Fprintln(printer.Writer, rightID)
			return nil
		}

		switch printer.Format {
		case output.FormatJSON:
			return printer.PrintJSON(result)
		case output.FormatYAML:
			return printer.PrintYAML(result)
		default:
			return printCompareTable(result)
		}
	},
}

// printCompareTable prints one row per chart: "differs", "identical", or
// the side the chart is missing from.
func printCompareTable(result *types.CompareResult) error {
	printer.PrintMessage("Left:  %s (%s, branch %s, owner %s)", result.Left.Name, result.Left.ID, result.Left.Branch, result.Left.Owner)
	printer.PrintMessage("Right: %s (%s, branch %s, owner %s)", result.Right.Name, result.Right.ID, result.Right.Branch, result.Right.Owner)
	if len(result.Charts) == 0 {
		printer.PrintMessage("No charts to compare.")
		return nil
	}
	headers := []string{"CHART", "RESULT"}
	rows := make([][]string, len(result.Charts))
	differing := 0
	for i, ch := range result.Charts {
		res := "identical"
		switch {
		case ch.LeftValues == nil && ch.RightValues != nil:
			res = "only in right"
		case ch.LeftValues != nil && ch.RightValues == nil:
			res = "only in left"
		case ch.HasDifferences:
			res = "differs"
		}
		if ch.HasDifferences || res != "identical" {
			differing++
		}
		rows[i] = []string{ch.ChartName, res}
	}
	if err := printer.PrintTable(headers, rows); err != nil {
		return err
	}
	if differing == 0 {
		printer.PrintMessage("No differences found.")
	} else {
		printer.PrintMessage("%d of %d charts differ. Use -o json or -o yaml to see the merged values of both sides.", differing, len(result.Charts))
	}
	return nil
}

var stackHistoryCmd = &cobra.Command{
	Use:   "history <name|id>",
	Short: "Show deployment history for a stack instance",
	Long: `Show the deployment history for a stack instance.

Examples:
  stackctl stack history my-stack
  stackctl stack history my-stack --limit 20
  stackctl stack history my-stack -o json`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		limit, _ := cmd.Flags().GetInt("limit")

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		params := map[string]string{}
		if limit > 0 {
			params["limit"] = strconv.Itoa(limit)
		}

		resp, err := c.GetDeploymentHistory(id, params)
		if err != nil {
			return err
		}

		if printer.Quiet {
			ids := make([]string, len(resp.Data))
			for i, d := range resp.Data {
				ids[i] = d.ID
			}
			printer.PrintIDs(ids)
			return nil
		}

		switch printer.Format {
		case output.FormatJSON:
			return printer.PrintJSON(resp)
		case output.FormatYAML:
			return printer.PrintYAML(resp)
		default:
			if len(resp.Data) == 0 {
				printer.PrintMessage("No deployment history for stack %s", id)
				return nil
			}
			headers := []string{"LOG ID", "ACTION", "STATUS", "STARTED", "COMPLETED"}
			rows := make([][]string, len(resp.Data))
			for i, d := range resp.Data {
				rows[i] = []string{
					d.ID,
					d.Action,
					printer.StatusColor(d.Status),
					formatTime(d.StartedAt),
					formatTime(d.CompletedAt),
				}
			}
			return printer.PrintTable(headers, rows)
		}
	},
}

var stackRollbackCmd = &cobra.Command{
	Use:   "rollback <name|id>",
	Short: "Rollback a stack instance to the previous deployment",
	Long: `Rollback all Helm releases in a stack instance to their previous revision.

This is a potentially disruptive operation. You will be prompted for
confirmation unless --yes is specified. Use --follow to stream logs in real-time.

Optionally specify --target-log to rollback to a specific past deployment.
The rollback does not change the stored overrides. When the stored
overrides produce other values than the target deploy, the command writes
a warning to stderr: the next deploy applies the stored overrides again.
-o json and -o yaml print the response (log_id, message, target_log_id,
values_drift, warning).

` + followHelp + `

Examples:
  stackctl stack rollback my-stack
  stackctl stack rollback my-stack --yes --follow
  stackctl stack rollback my-stack --target-log abc-123`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDryRun(cmd, "Would rollback stack %s", args[0]) {
			return nil
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		if err := confirmAction(cmd, fmt.Sprintf("This will rollback stack %s. Continue? (y/n): ", id)); err != nil {
			return err
		}

		targetLog, _ := cmd.Flags().GetString("target-log")
		req := &types.RollbackRequest{TargetLogID: targetLog}

		resp, err := c.RollbackStack(id, req)
		if err != nil {
			return err
		}
		warning := resp.Warning
		if resp.ValuesDrift != nil && *resp.ValuesDrift && strings.TrimSpace(warning) == "" {
			warning = types.ValuesDriftWarning
		}
		printServerWarning(cmd, warning)

		return printOperation(cmd, c, id, followOpRollback, resp.LogID, resp,
			fmt.Sprintf("Rollback started for stack %s (log ID: %s)", id, resp.LogID))
	},
}

var stackHistoryValuesCmd = &cobra.Command{
	Use:   "history-values <name|id> <log-id>",
	Short: "Show values used in a past deployment",
	Long: `Show the merged Helm values that were used in a specific deployment.

Examples:
  stackctl stack history-values my-stack abc-123
  stackctl stack history-values my-stack abc-123 -o yaml`,
	Args:         cobra.ExactArgs(2),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		logID, err := parseID(args[1])
		if err != nil {
			return err
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		instanceID, err := resolveStackID(c, args[0])
		if err != nil {
			return err
		}

		resp, err := c.GetDeployLogValues(instanceID, logID)
		if err != nil {
			return err
		}

		if printer.Quiet {
			fmt.Fprintln(printer.Writer, resp.LogID)
			return nil
		}

		switch printer.Format {
		case output.FormatJSON:
			return printer.PrintJSON(resp)
		case output.FormatYAML:
			return printer.PrintYAML(resp)
		default:
			return printer.PrintJSON(resp)
		}
	},
}

func init() {
	// stack list flags
	stackListCmd.Flags().Bool("mine", false, "Show only my stacks")
	stackListCmd.Flags().String("owner", "", "Filter by owner")
	stackListCmd.Flags().String("status", "", "Filter by status")
	stackListCmd.Flags().String("cluster", "", "Filter by cluster ID")
	stackListCmd.Flags().String("definition", "", "Filter by definition name or ID")
	stackListCmd.Flags().String("team", "", `Filter by team name or ID, or "mine" for the teams you belong to`)
	stackListCmd.Flags().Int("page", 0, "Page number")
	stackListCmd.Flags().Int(flagPageSize, 0, "Page size")
	stackListCmd.MarkFlagsMutuallyExclusive("mine", "owner")

	// stack create flags
	stackCreateCmd.Flags().String("name", "", "Stack instance name (required)")
	stackCreateCmd.Flags().String("definition", "", "Stack definition name or ID (required)")
	stackCreateCmd.Flags().String("branch", "", "Git branch")
	stackCreateCmd.Flags().String("cluster", "", "Target cluster ID")
	stackCreateCmd.Flags().Int("ttl", 0, "Time to live in minutes (0 means no expiry; default: the server default)")
	stackCreateCmd.Flags().String("stop-at", "", stopAtFlagUsage)
	stackCreateCmd.Flags().String("team", "", teamFlagUsage+" (default: the team of the definition, else your only team)")

	// stack clone flags
	stackCloneCmd.Flags().Int("ttl", 0, "Time to live of the clone in minutes (0 means no expiry; default: the TTL of the source)")
	stackCloneCmd.Flags().String("stop-at", "", stopAtFlagUsage)
	stackCloneCmd.Flags().String("team", "", teamFlagUsage+" (default: the team of the source)")

	// stack update flags
	stackUpdateCmd.Flags().String("name", "", "New name (a DNS label: lowercase a-z, 0-9 and '-', at most 50 characters)")
	stackUpdateCmd.Flags().String("branch", "", "New branch of the stack")
	stackUpdateCmd.Flags().Int("ttl", 0, "New TTL in minutes from now (0 clears the expiry)")
	stackUpdateCmd.Flags().String("stop-at", "", stopAtFlagUsage)
	_ = stackCreateCmd.MarkFlagRequired("name")
	_ = stackCreateCmd.MarkFlagRequired("definition")

	// --follow flags
	stackDeployCmd.Flags().BoolP("follow", "f", false, "Stream deployment logs until completion")
	stackStopCmd.Flags().BoolP("follow", "f", false, "Stream logs until completion")
	stackCleanCmd.Flags().BoolP("follow", "f", false, "Stream logs until completion")
	stackLogsCmd.Flags().BoolP("follow", "f", false, "Stream logs from active deployment")
	stackRollbackCmd.Flags().BoolP("follow", "f", false, "Stream logs until completion")

	// --dry-run flags
	stackDeployCmd.Flags().Bool("dry-run", false, "Show what would happen without executing")
	stackStopCmd.Flags().Bool("dry-run", false, "Show what would happen without executing")
	stackCleanCmd.Flags().Bool("dry-run", false, "Show what would happen without executing")
	stackDeleteCmd.Flags().Bool("dry-run", false, "Show what would happen without executing")
	stackRollbackCmd.Flags().Bool("dry-run", false, "Show what would happen without executing")

	// stack clean flags
	stackCleanCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")

	// stack delete flags
	stackDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")

	// stack extend flags
	stackExtendCmd.Flags().Int("minutes", 0, "Add N minutes to the stack's expiry (never shortens it)")
	stackExtendCmd.Flags().String("until", "", "Set the expiry to this time: "+stopAtHelp)
	stackExtendCmd.Flags().Int("reset-ttl", 0, "Deprecated: set the TTL to M minutes and the expiry to now + M (can shorten the expiry)")
	// --yes had a confirmation to skip in older versions; it has no effect now.
	stackExtendCmd.Flags().BoolP("yes", "y", false, "No effect; kept for compatibility with older scripts")
	_ = stackExtendCmd.Flags().MarkHidden("yes")

	// stack values flags
	stackValuesCmd.Flags().String("chart", "", "Chart name or ID (default: all charts)")
	stackValuesCmd.Flags().String("output-file", "", "Write the values to a new file (mode 0600): the ZIP export of all charts, or the YAML of --chart")
	stackValuesCmd.Flags().Bool("force", false, "Replace an existing --output-file")

	// stack history flags
	stackHistoryCmd.Flags().Int("limit", 20, "Maximum number of entries to show")

	// stack rollback flags
	stackRollbackCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	stackRollbackCmd.Flags().String("target-log", "", "Target deployment log ID to rollback to")

	// Wire up subcommands
	stackCmd.AddCommand(stackListCmd)
	stackCmd.AddCommand(stackGetCmd)
	stackCmd.AddCommand(stackCreateCmd)
	stackCmd.AddCommand(stackUpdateCmd)
	stackCmd.AddCommand(stackDeployCmd)
	stackCmd.AddCommand(stackStopCmd)
	stackCmd.AddCommand(stackCleanCmd)
	stackCmd.AddCommand(stackDeleteCmd)
	stackCmd.AddCommand(stackStatusCmd)
	stackCmd.AddCommand(stackLogsCmd)
	stackCmd.AddCommand(stackCloneCmd)
	stackCmd.AddCommand(stackExtendCmd)
	stackCmd.AddCommand(stackValuesCmd)
	stackCmd.AddCommand(stackCompareCmd)
	stackCmd.AddCommand(stackHistoryCmd)
	stackCmd.AddCommand(stackRollbackCmd)
	stackCmd.AddCommand(stackHistoryValuesCmd)
	stackCmd.AddCommand(stackWatchCmd)

	// stack watch flags
	// Plain String (not StringSlice): pflag's StringSlice.Set APPENDS after
	// the first call rather than replacing, so test-cleanup `Set("")` is a
	// silent no-op and flag values leak across in-process invocations.
	// Manual splitting in RunE keeps the test-reset story clean.
	stackWatchCmd.Flags().String("id", "", "Filter to one or more instance IDs (comma-separated); exits when all listed IDs reach a terminal status (running, stopped, draft, error or partial)")
	stackWatchCmd.Flags().String("owner", "", "Filter to a single owner — NOT YET SUPPORTED (the /ws payload does not carry owner_id; see stackctl#75 follow-up)")
	stackWatchCmd.Flags().String("status", "", "Filter to a single status value (e.g. running, deploying, failed); streams until Ctrl-C")

	rootCmd.AddCommand(stackCmd)
}

var stackWatchCmd = &cobra.Command{
	Use:   "watch",
	Short: "Watch stack lifecycle events over WebSocket",
	Long: `Subscribe to /ws and render deploy/stop/clean/status events as they
arrive.

  --id <id1,id2,...>   Wait for the listed instance IDs to reach a
                       terminal status (running/stopped/draft → exit 0;
                       error/partial/failed → exit 1). Exits as soon as
                       every listed ID has reported terminal. "partial"
                       means that some charts deployed and others failed.
  --status <state>     Filter to events with the given status; streams
                       until Ctrl-C.
  --owner <user>       NOT YET SUPPORTED — the /ws status payload does
                       not carry owner_id, so a per-event REST lookup
                       would be required. Returns an explicit error.

--id takes precedence over --status: if both are set, --status is
ignored (with a stderr warning) so the watch sees every status
transition for the listed instances and can detect opposite-terminal
states like "error" / "partial" reliably.

Authentication: reuses the HTTP client auth chain. JWT goes via the
Authorization: Bearer header; if the WS upgrade is rejected with HTTP
401 (e.g. a reverse proxy stripped the Authorization header), the
dialer transparently retries with ?token=<jwt> in the query string,
which the backend WS handler also accepts. API keys are sent as
X-API-Key. k8s-stack-manager v0.8.0 or later accepts API keys for live
updates (stack watch, --follow). An older server refuses them with
"This server does not accept API keys for live updates; use a login
session or upgrade the server."
When the server refuses the connection, the error shows the HTTP status
and the server message, for example "WebSocket refused by the server
(HTTP 401): Invalid or expired token".

Session end: when the server closes the connection with close code 1008,
the watch stops with a message on stderr and a non-zero exit code.
  - "session revoked": the server ended the session after a delete, a
    disable, a password reset or a role change of the user, or after a
    logout or logout-all. Log in again.
  - "token expired": the access token expired. With a username and
    password login (refresh token), the watch renews the token and
    connects again, at most once in 30 seconds. With --id it then reads
    the status of each pending instance, so a terminal status during the
    reconnect is not lost. An SSO login has no refresh token: the watch
    stops.
A long watch can end at the idle limit of the session (server setting
SESSION_IDLE_TIMEOUT, 30 minutes by default): WebSocket traffic and token
renewal do not count as activity. Then the renewal fails and the watch
stops.

Connection loss: with --id, when the connection ends for another reason
before every listed instance reports a terminal status, the watch stops
with "connection lost before all instances reached a terminal status" and
a non-zero exit code. It does not reconnect: events during the gap would
be lost, and a missed terminal event would make the watch wait forever.
Run 'stackctl stack status' to see the current status. Without --id, a
lost connection writes a note to stderr and the exit code is 0.

Ctrl-C exits cleanly with no orphan goroutines.

Examples:
  stackctl stack deploy 6a1d2c3b-4e5f-4a6b-8c7d-9e0f1a2b3c4d && stackctl stack watch --id 6a1d2c3b-4e5f-4a6b-8c7d-9e0f1a2b3c4d
  stackctl stack watch --id 6a1d2c3b-4e5f-4a6b-8c7d-9e0f1a2b3c4d,7b2e3d4c-5f6a-4b7c-9d8e-0f1a2b3c4d5e   # exits when both reach terminal
  stackctl stack watch --status deploying
  stackctl stack watch -o json         # one JSON object per event`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		idsRaw, _ := cmd.Flags().GetString("id")
		owner, _ := cmd.Flags().GetString("owner")
		statusFilter, _ := cmd.Flags().GetString("status")

		if owner != "" {
			return fmt.Errorf("--owner is not yet supported; see stackctl#75 follow-up")
		}

		// Split + normalise --id values (trim whitespace, drop empties).
		var normIDs []string
		for _, raw := range strings.Split(idsRaw, ",") {
			id := strings.TrimSpace(raw)
			if id != "" {
				normIDs = append(normIDs, id)
			}
		}
		idMode := len(normIDs) > 0

		// In --id mode the watch needs to see EVERY status transition for
		// the listed instances so the terminal-status detector can drain
		// `pending`. A --status filter (even one matching a terminal value
		// like "running") would drop the opposite-terminal events
		// (error/failed) and the watch would hang forever. Drop the
		// filter and warn — surprising the user is better than hanging.
		if idMode && statusFilter != "" {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"Warning: ignoring --status %q because --id is set; --id mode shows every status transition so the watch can detect terminal states reliably\n",
				statusFilter)
			statusFilter = ""
		}

		pending := map[string]bool{}
		for _, id := range normIDs {
			pending[id] = true
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		// cmd.Context() returns nil when RunE is invoked directly (e.g. in
		// unit tests that bypass Execute()). Fall back to Background so the
		// signal-trap context is always rooted in a valid parent.
		parentCtx := cmd.Context()
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		ctx, stop := signal.NotifyContext(parentCtx, os.Interrupt)
		defer stop()

		filter := client.WatchFilter{
			InstanceIDs: normIDs,
			Status:      statusFilter,
		}
		var failedIDs []string
		// handle prints one event and records the terminal status of a
		// pending instance. It returns true when no instance is pending.
		handle := func(ev types.WatchEvent) (bool, error) {
			if err := printWatchEvent(ev); err != nil {
				return false, err
			}
			if !idMode || !pending[ev.InstanceID] || !client.IsTerminalStatus(ev.Status) {
				return false, nil
			}
			if client.IsFailedStatus(ev.Status) {
				failedIDs = append(failedIDs, fmt.Sprintf("%s (%s)", ev.InstanceID, ev.Status))
			}
			delete(pending, ev.InstanceID)
			return len(pending) == 0, nil
		}

		var lastReconnect time.Time
		reconnected := false
	watch:
		for {
			stream, err := c.Watch(ctx, filter)
			if err != nil {
				if ctx.Err() != nil {
					break // Ctrl-C
				}
				return err
			}

			// Events during the renew and dial gap are lost: read the
			// status of each pending instance after the reconnect.
			if reconnected && idMode {
				done, err := watchCatchUp(ctx, c, pending, handle, cmd.ErrOrStderr())
				if err != nil || done {
					stop()
					drainWatchEvents(stream.Events)
					if err != nil {
						return err
					}
					break watch
				}
			}

			for ev := range stream.Events {
				done, err := handle(ev)
				if err != nil || done {
					stop()
					drainWatchEvents(stream.Events)
					if err != nil {
						return err
					}
					break watch
				}
			}
			if ctx.Err() != nil {
				break // Ctrl-C
			}

			// The server closed the connection with close code 1008.
			var closeErr *client.WSClosedError
			if !errors.As(stream.Err(), &closeErr) {
				// Any other end of the stream. A lost connection with
				// pending instances is an error: a reconnect could miss the
				// terminal event and wait forever.
				if idMode && len(pending) > 0 {
					return fmt.Errorf("connection lost before all instances reached a terminal status (pending: %s)", strings.Join(sortedKeys(pending), ", "))
				}
				if !idMode {
					fmt.Fprintln(cmd.ErrOrStderr(), "Note: the connection to the server ended.")
				}
				break
			}
			reconnect, rerr := renewForReconnect(ctx, c, closeErr, &lastReconnect, cmd.ErrOrStderr())
			if !reconnect {
				if rerr != nil {
					return rerr
				}
				break // Ctrl-C during the renewal
			}
			reconnected = true
		}

		if len(failedIDs) > 0 {
			return fmt.Errorf("instances reached a failed terminal status: %s. Run 'stackctl stack status <id>' for details", strings.Join(failedIDs, ", "))
		}
		return nil
	},
}

// stackWatchMinReconnect is the minimum time between two reconnects of
// `stack watch` after a "token expired" close. A second close within this
// time ends the watch, so a server that rejects the renewed token cannot
// cause a reconnect loop.
var stackWatchMinReconnect = 30 * time.Second

// watchCatchUp reads the status of each pending instance (GET
// /api/v1/stack-instances/:id) and passes a terminal status to handle as an
// event. A failed read writes a warning to warn and the instance stays
// pending. It returns true when no instance is pending.
func watchCatchUp(ctx context.Context, c *client.Client, pending map[string]bool, handle func(types.WatchEvent) (bool, error), warn io.Writer) (bool, error) {
	for _, id := range sortedKeys(pending) {
		if ctx.Err() != nil {
			return false, nil
		}
		inst, err := c.GetStack(id)
		if err != nil {
			fmt.Fprintf(warn, "Warning: could not read the status of instance %s: %v\n", id, err)
			continue
		}
		if !client.IsTerminalStatus(inst.Status) {
			continue
		}
		done, err := handle(types.WatchEvent{
			Type:         "deployment.status",
			InstanceID:   id,
			Status:       inst.Status,
			ErrorMessage: inst.ErrorMessage,
			Timestamp:    time.Now().UTC(),
		})
		if err != nil || done {
			return done, err
		}
	}
	return false, nil
}

// sortedKeys returns the keys of m in sorted order.
func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// drainWatchEvents reads the event channel until it closes, so the reader
// goroutine of the stream can exit after the context is cancelled.
func drainWatchEvents(events <-chan types.WatchEvent) {
	for range events {
	}
}

// printWatchEvent renders one event in the operator's chosen output mode.
// For table mode each event is one line ("[TIMESTAMP] INSTANCE STATUS …");
// JSON/YAML emit one structured object per event (no array wrapper, so
// the stream is grep- and jq-friendly).
func printWatchEvent(ev types.WatchEvent) error {
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, ev.InstanceID)
		return nil
	}
	switch printer.Format {
	case output.FormatJSON:
		return printer.PrintJSON(ev)
	case output.FormatYAML:
		return printer.PrintYAML(ev)
	default:
		msg := fmt.Sprintf("[%s] %s %s", ev.Timestamp.UTC().Format(time.RFC3339), ev.InstanceID, ev.Status)
		if ev.ErrorMessage != "" {
			msg += " — " + ev.ErrorMessage
		}
		fmt.Fprintln(printer.Writer, msg)
		return nil
	}
}

// parseID trims a string ID argument and rejects an empty one. It does no
// numeric parsing: IDs are strings (UUIDs).
func parseID(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("invalid ID: must not be empty")
	}
	return s, nil
}

// formatTime formats a *time.Time as RFC3339 or returns "-" if nil.
func formatTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format(time.RFC3339)
}

// printInstance prints a stack instance in the configured output format.
func printInstance(instance *types.StackInstance) error {
	return printInstanceWithURLs(instance, nil)
}

// printInstanceWithURLs prints a stack instance; the table output adds
// one "URL" line per access URL.
func printInstanceWithURLs(instance *types.StackInstance, urls []string) error {
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, instance.ID)
		return nil
	}

	switch printer.Format {
	case output.FormatJSON:
		return printer.PrintJSON(instance)
	case output.FormatYAML:
		return printer.PrintYAML(instance)
	default:
		clusterID := ""
		if instance.ClusterID != nil {
			clusterID = *instance.ClusterID
		}
		fields := []output.KeyValue{
			{Key: "ID", Value: instance.ID},
			{Key: "Name", Value: instance.Name},
			{Key: "Status", Value: printer.StatusColor(instance.Status)},
			{Key: "Owner", Value: displayNameWithID(instance.OwnerUsername, instance.Owner)},
		}
		fields = appendTeamRow(fields, instance.TeamName, instance.TeamID)
		fields = append(fields, []output.KeyValue{
			{Key: "Branch", Value: instance.Branch},
			{Key: "Namespace", Value: instance.Namespace},
			{Key: "Cluster", Value: displayNameWithID(instance.ClusterName, clusterID)},
			{Key: "Definition", Value: displayNameWithID(instance.DefinitionName, instance.StackDefinitionID)},
		}...)
		if instance.Following != nil {
			fields = append(fields, output.KeyValue{Key: "Following", Value: yesNo(*instance.Following)})
		}
		if instance.FollowerCount != nil {
			fields = append(fields, output.KeyValue{Key: "Followers", Value: strconv.FormatInt(*instance.FollowerCount, 10)})
		}
		fields = append(fields, []output.KeyValue{
			{Key: "TTL", Value: ttlText(instance.TTLMinutes, instance.ExpiresAt)},
			{Key: "Expires At", Value: expiryText(instance.TTLMinutes, instance.ExpiresAt)},
			{Key: "Deployed At", Value: formatTime(instance.DeployedAt)},
			{Key: "Created At", Value: instance.CreatedAt.Format(time.RFC3339)},
		}...)
		if instance.ErrorMessage != "" {
			fields = append(fields, output.KeyValue{Key: "Error", Value: instance.ErrorMessage})
		}
		for _, u := range urls {
			fields = append(fields, output.KeyValue{Key: "URL", Value: u})
		}
		return printer.PrintSingle(instance, fields)
	}
}

// displayName returns name when it is set, else id. Servers that do not
// send display names (owner_username, cluster_name, definition_name) get
// the ID.
func displayName(name, id string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return id
}

// appendTeamRow adds the Team row of a get command. It adds nothing without a team (#120).
func appendTeamRow(fields []output.KeyValue, name, id string) []output.KeyValue {
	name, id = client.SanitizeServerText(name), client.SanitizeServerText(id)
	if strings.TrimSpace(name) == "" && id == "" {
		return fields
	}
	return append(fields, output.KeyValue{Key: "Team", Value: displayNameWithID(name, id)})
}

// displayNameWithID returns "name (id)" when both are set, the one that is
// set otherwise, and "-" when both are empty.
func displayNameWithID(name, id string) string {
	name = strings.TrimSpace(name)
	switch {
	case name != "" && id != "" && name != id:
		return name + " (" + id + ")"
	case name != "":
		return name
	case id != "":
		return id
	default:
		return "-"
	}
}

// printServerWarning writes a warning text of a server response to stderr
// as "Warning: <text>". It sanitizes the text and writes nothing for an
// empty text. Warnings go to stderr in all output modes, so stdout stays
// valid JSON, YAML or ID output.
func printServerWarning(cmd *cobra.Command, text string) {
	if text = client.SanitizeServerText(text); text != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", text)
	}
}
