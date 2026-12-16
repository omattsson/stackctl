package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/omattsson/stackctl/cli/pkg/client"
	"github.com/omattsson/stackctl/cli/pkg/output"
	"github.com/omattsson/stackctl/cli/pkg/types"
	"github.com/spf13/cobra"
)

const (
	flagFromFile     = "from-file"
	msgPathTraversal = "file path must not contain '..' segments"
)

var definitionCmd = &cobra.Command{
	Use:   "definition",
	Short: "Manage stack definitions",
	Long:  "Create, update, delete, export, and import stack definitions.",
}

var definitionListCmd = &cobra.Command{
	Use:   "list",
	Short: "List stack definitions",
	Long: `List stack definitions with optional filtering.

The server returns one page (default 25 items, --page-size up to 100).
When it has more items, the command writes "Showing X of TOTAL" to stderr.
-q without --page prints the IDs of all pages.

Examples:
  stackctl definition list
  stackctl definition list --mine
  stackctl definition list -o json
  stackctl definition list -q | xargs -I{} stackctl definition get {}`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}

		params := map[string]string{}

		if mine, _ := cmd.Flags().GetBool("mine"); mine {
			params["owner"] = "me"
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
			return printAllIDs(params, c.ListDefinitions, func(item types.StackDefinition) string { return item.ID })
		}

		resp, err := c.ListDefinitions(params)
		if err != nil {
			return err
		}
		defer printListFooter(cmd, len(resp.Data), resp.Total)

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
			headers := []string{"ID", "NAME", "DESCRIPTION", "OWNER"}
			rows := make([][]string, len(resp.Data))
			for i, d := range resp.Data {
				rows[i] = []string{
					d.ID,
					d.Name,
					d.Description,
					displayName(d.OwnerUsername, d.Owner),
				}
			}
			return printer.PrintTable(headers, rows)
		}
	},
}

var definitionGetCmd = &cobra.Command{
	Use:   "get <name|id>",
	Short: "Show stack definition details",
	Long: `Show detailed information about a stack definition, including the
ID of each chart (for override and update-chart commands).

Examples:
  stackctl definition get example-dev
  stackctl definition get e9af3b10-4633-436b-a131-975a3b598e3e -o json`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveDefinitionID(c, args[0])
		if err != nil {
			return err
		}

		def, err := c.GetDefinition(id)
		if err != nil {
			return err
		}

		return printDefinition(def)
	},
}

var definitionCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new stack definition",
	Long: `Create a new stack definition from flags or a JSON file.

Examples:
  stackctl definition create --name my-def --description "My definition"
  stackctl definition create --from-file definition.json`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		fromFile, _ := cmd.Flags().GetString(flagFromFile)

		var req types.CreateDefinitionRequest
		if fromFile != "" {
			for _, segment := range strings.Split(filepath.ToSlash(fromFile), "/") {
				if segment == ".." {
					return errors.New(msgPathTraversal)
				}
			}
			fromFile = filepath.Clean(fromFile)
			data, err := os.ReadFile(fromFile)
			if err != nil {
				return readFileErr(fromFile, err)
			}
			if err := json.Unmarshal(data, &req); err != nil {
				return fmt.Errorf("invalid JSON in file %s: %w", fromFile, err)
			}
			if req.Name == "" {
				return fmt.Errorf("'name' field is required in the definition file")
			}
		} else {
			name, _ := cmd.Flags().GetString("name")
			if name == "" {
				return fmt.Errorf("--name is required (or use --from-file)")
			}
			description, _ := cmd.Flags().GetString("description")
			req = types.CreateDefinitionRequest{
				Name:        name,
				Description: description,
			}
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		def, err := c.CreateDefinition(&req)
		if err != nil {
			return err
		}

		return printDefinition(def)
	},
}

var definitionUpdateCmd = &cobra.Command{
	Use:   "update <name|id>",
	Short: "Update a stack definition",
	Long: `Update an existing stack definition from flags or a JSON file.

Examples:
  stackctl definition update example-dev --name new-name
  stackctl definition update example-dev --branch develop
  stackctl definition update e9af3b10-4633-436b-a131-975a3b598e3e --from-file definition.json`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(args[0]) == "" {
			return fmt.Errorf("definition name or ID must not be empty")
		}

		fromFile, _ := cmd.Flags().GetString(flagFromFile)
		name, _ := cmd.Flags().GetString("name")
		description, _ := cmd.Flags().GetString("description")
		branch, _ := cmd.Flags().GetString("branch")

		if fromFile == "" && name == "" && description == "" && branch == "" {
			return fmt.Errorf("at least one of --name, --description, --branch, or --from-file must be specified")
		}

		var req types.UpdateDefinitionRequest
		if fromFile != "" {
			for _, segment := range strings.Split(filepath.ToSlash(fromFile), "/") {
				if segment == ".." {
					return errors.New(msgPathTraversal)
				}
			}
			fromFile = filepath.Clean(fromFile)
			data, err := os.ReadFile(fromFile)
			if err != nil {
				return readFileErr(fromFile, err)
			}
			if err := json.Unmarshal(data, &req); err != nil {
				return fmt.Errorf("invalid JSON in file %s: %w", fromFile, err)
			}
		} else {
			if name != "" {
				req.Name = name
			}
			if description != "" {
				req.Description = description
			}
			if branch != "" {
				req.DefaultBranch = branch
			}
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveDefinitionID(c, args[0])
		if err != nil {
			return err
		}

		def, err := c.UpdateDefinition(id, &req)
		if err != nil {
			return err
		}

		return printDefinition(def)
	},
}

var definitionDeleteCmd = &cobra.Command{
	Use:   "delete <name|id>",
	Short: "Delete a stack definition",
	Long: `Permanently delete a stack definition.

This is a destructive operation. You will be prompted for confirmation
unless --yes is specified.

Examples:
  stackctl definition delete example-dev
  stackctl definition delete e9af3b10-4633-436b-a131-975a3b598e3e --yes`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return deleteByID(cmd, args,
			"This will permanently delete definition %s. Continue? (y/n): ",
			resolveDefinitionID,
			func(c *client.Client, id string) error { return c.DeleteDefinition(id) },
			"Deleted definition %s",
		)
	},
}

var definitionExportCmd = &cobra.Command{
	Use:   "export <name|id>",
	Short: "Export a stack definition as JSON",
	Long: `Export a stack definition as a JSON bundle.

By default, the JSON is written to stdout. Use --output-file to write to a file.

Examples:
  stackctl definition export example-dev
  stackctl definition export e9af3b10-4633-436b-a131-975a3b598e3e --output-file definition.json`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient()
		if err != nil {
			return err
		}

		id, err := resolveDefinitionID(c, args[0])
		if err != nil {
			return err
		}

		data, err := c.ExportDefinition(id)
		if err != nil {
			return err
		}

		outputFile, _ := cmd.Flags().GetString("output-file")
		if outputFile != "" {
			for _, segment := range strings.Split(filepath.ToSlash(outputFile), "/") {
				if segment == ".." {
					return fmt.Errorf("output file path must not contain '..' segments")
				}
			}
			outputFile = filepath.Clean(outputFile)
			if err := os.WriteFile(outputFile, data, 0600); err != nil {
				return fmt.Errorf("writing file %s: %w", outputFile, err)
			}
			if printer.Quiet {
				fmt.Fprintln(printer.Writer, id)
			} else {
				printer.PrintMessage("Exported definition %s to %s", id, outputFile)
			}
			return nil
		}

		if printer.Quiet {
			_, err = fmt.Fprintln(printer.Writer, id)
			return err
		}

		_, err = fmt.Fprint(printer.Writer, string(data))
		return err
	},
}

var definitionImportCmd = &cobra.Command{
	Use:   "import",
	Short: "Import a stack definition from a JSON file",
	Long: `Import a stack definition from a JSON file.

Examples:
  stackctl definition import --file definition.json`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		file, _ := cmd.Flags().GetString("file")
		if file == "" {
			return fmt.Errorf("--file is required")
		}

		for _, segment := range strings.Split(filepath.ToSlash(file), "/") {
			if segment == ".." {
				return errors.New(msgPathTraversal)
			}
		}
		file = filepath.Clean(file)

		data, err := os.ReadFile(file)
		if err != nil {
			return readFileErr(file, err)
		}

		if !json.Valid(data) {
			return fmt.Errorf("file %s contains invalid JSON", file)
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		def, err := c.ImportDefinition(data)
		if err != nil {
			return err
		}

		return printDefinition(def)
	},
}

var definitionUpdateChartCmd = &cobra.Command{
	Use:   "update-chart <definition> <chart>",
	Short: "Update a chart config within a definition",
	Long: `Update a chart configuration's settings within a stack definition.

<definition> is a definition name or ID. <chart> is a chart name or ID of
that definition ("stackctl definition get" shows the chart IDs).

The command fetches the current chart config and merges your changes,
so unspecified fields are preserved.

Examples:
  stackctl definition update-chart example-dev my-chart --chart-version 0.3.0
  stackctl definition update-chart example-dev my-chart --chart-path /charts/app-core
  stackctl definition update-chart example-dev my-chart --deploy-order 6
  stackctl definition update-chart example-dev my-chart --source-repo-url https://dev.azure.com/org/project/_git/repo
  stackctl definition update-chart example-dev my-chart --repository-url oci://acr.example.com/helm
  stackctl definition update-chart example-dev my-chart --build-pipeline-id 42
  stackctl definition update-chart e9af3b10-4633-436b-a131-975a3b598e3e 3f2b8c1e-5a4d-4e6f-9a7b-1c2d3e4f5a6b --file values.yaml`,
	Args:         cobra.ExactArgs(2),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := parseID(args[0]); err != nil {
			return fmt.Errorf("invalid definition: %w", err)
		}
		if _, err := parseID(args[1]); err != nil {
			return fmt.Errorf("invalid chart: %w", err)
		}

		chartPath, _ := cmd.Flags().GetString("chart-path")
		chartVersion, _ := cmd.Flags().GetString("chart-version")
		sourceRepoURL, _ := cmd.Flags().GetString("source-repo-url")
		repositoryURL, _ := cmd.Flags().GetString("repository-url")
		buildPipelineID, _ := cmd.Flags().GetString("build-pipeline-id")
		deployOrder, _ := cmd.Flags().GetInt("deploy-order")
		valuesFile, _ := cmd.Flags().GetString("file")

		if chartPath == "" && chartVersion == "" && sourceRepoURL == "" && repositoryURL == "" && buildPipelineID == "" && deployOrder < 0 && valuesFile == "" {
			return fmt.Errorf("at least one of --chart-path, --chart-version, --source-repo-url, --repository-url, --build-pipeline-id, --deploy-order, or --file must be specified")
		}

		if err := validateChartRepositoryURL(repositoryURL); err != nil {
			return err
		}
		if err := checkNoPathTraversal(valuesFile); err != nil {
			return err
		}

		c, err := newClient()
		if err != nil {
			return err
		}

		defID, err := resolveDefinitionID(c, args[0])
		if err != nil {
			return err
		}
		chartID, err := resolveDefinitionChartID(c, defID, args[1])
		if err != nil {
			return err
		}

		current, err := c.GetDefinitionChart(defID, chartID)
		if err != nil {
			return fmt.Errorf("fetching current chart config: %w", err)
		}

		// Seed every field from the current record before PUT so backends
		// that treat the payload as a full replacement do not wipe values
		// the user didn't intend to change.
		req := types.UpdateChartConfigRequest{
			ChartName:       current.ChartName,
			RepositoryURL:   current.RepoURL,
			ChartPath:       current.ChartPath,
			ChartVersion:    current.ChartVersion,
			SourceRepoURL:   current.SourceRepoURL,
			BuildPipelineID: current.BuildPipelineID,
			DeployOrder:     &current.DeployOrder,
			DefaultValues:   current.DefaultValues,
		}

		if chartPath != "" {
			req.ChartPath = chartPath
		}
		if chartVersion != "" {
			req.ChartVersion = chartVersion
		}
		if sourceRepoURL != "" {
			req.SourceRepoURL = sourceRepoURL
		}
		if repositoryURL != "" {
			req.RepositoryURL = repositoryURL
		}
		if buildPipelineID != "" {
			req.BuildPipelineID = buildPipelineID
		}
		if deployOrder >= 0 {
			req.DeployOrder = &deployOrder
		}
		if valuesFile != "" {
			valuesFile = filepath.Clean(valuesFile)
			data, err := os.ReadFile(valuesFile)
			if err != nil {
				return readFileErr(valuesFile, err)
			}
			req.DefaultValues = string(data)
		}

		updated, err := c.UpdateDefinitionChart(defID, chartID, &req)
		if err != nil {
			return err
		}

		return printChartConfig(updated)
	},
}

// validateChartRepositoryURL accepts an empty value or an oci, http or https
// URL with a host.
func validateChartRepositoryURL(repositoryURL string) error {
	if repositoryURL == "" {
		return nil
	}
	u, err := url.Parse(repositoryURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("--repository-url %q is not a valid URL", repositoryURL)
	}
	switch u.Scheme {
	case "oci", "http", "https":
		return nil
	default:
		return fmt.Errorf("--repository-url scheme %q is not supported (use oci, http, or https)", u.Scheme)
	}
}

// checkNoPathTraversal rejects a file path with a ".." segment.
func checkNoPathTraversal(path string) error {
	for _, segment := range strings.Split(filepath.ToSlash(path), "/") {
		if segment == ".." {
			return errors.New(msgPathTraversal)
		}
	}
	return nil
}

func printChartConfig(ch *types.ChartConfig) error {
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, ch.ID)
		return nil
	}

	switch printer.Format {
	case output.FormatJSON:
		return printer.PrintJSON(ch)
	case output.FormatYAML:
		return printer.PrintYAML(ch)
	default:
		// The server sends no "name" or "release_name" for a chart: the
		// table shows the fields that it sends.
		fields := []output.KeyValue{
			{Key: "ID", Value: ch.ID},
			{Key: "Chart", Value: ch.ChartName},
			{Key: "Repository", Value: valueOrDash(ch.RepoURL)},
			{Key: "Chart Path", Value: valueOrDash(ch.ChartPath)},
			{Key: "Version", Value: valueOrDash(ch.ChartVersion)},
			{Key: "Deploy Order", Value: strconv.Itoa(ch.DeployOrder)},
		}
		if ch.Required {
			fields = append(fields, output.KeyValue{Key: "Required", Value: "yes"})
		}
		return printer.PrintSingle(ch, fields)
	}
}

// printDefinition prints a stack definition in the configured output format.
func printDefinition(def *types.StackDefinition) error {
	if printer.Quiet {
		fmt.Fprintln(printer.Writer, def.ID)
		return nil
	}

	switch printer.Format {
	case output.FormatJSON:
		return printer.PrintJSON(def)
	case output.FormatYAML:
		return printer.PrintYAML(def)
	default:
		fields := []output.KeyValue{
			{Key: "ID", Value: def.ID},
			{Key: "Name", Value: def.Name},
			{Key: "Description", Value: def.Description},
			{Key: "Owner", Value: displayNameWithID(def.OwnerUsername, def.Owner)},
		}
		fields = appendTeamRow(fields, def.TeamName, def.TeamID)
		fields = append(fields, output.KeyValue{Key: "Default Branch", Value: def.DefaultBranch})
		if err := printer.PrintSingle(def, fields); err != nil {
			return err
		}
		if len(def.Charts) == 0 || printer.Format != output.FormatTable {
			return nil
		}
		fmt.Fprintln(printer.Writer)
		headers := []string{"CHART ID", "CHART", "REPOSITORY", "VERSION", "ORDER"}
		rows := make([][]string, len(def.Charts))
		for i, ch := range def.Charts {
			rows[i] = []string{ch.ID, ch.ChartName, ch.RepoURL, ch.ChartVersion, strconv.Itoa(ch.DeployOrder)}
		}
		return printer.PrintTable(headers, rows)
	}
}

func init() {
	// definition list flags
	definitionListCmd.Flags().Bool("mine", false, "Show only my definitions")
	definitionListCmd.Flags().Int("page", 0, "Page number")
	definitionListCmd.Flags().Int(flagPageSize, 0, "Page size")

	// definition create flags
	definitionCreateCmd.Flags().String("name", "", "Definition name")
	definitionCreateCmd.Flags().String("description", "", "Definition description")
	definitionCreateCmd.Flags().String(flagFromFile, "", "Create from JSON file")

	// definition update flags
	definitionUpdateCmd.Flags().String("name", "", "New definition name")
	definitionUpdateCmd.Flags().String("description", "", "New definition description")
	definitionUpdateCmd.Flags().String("branch", "", "New default branch")
	definitionUpdateCmd.Flags().String(flagFromFile, "", "Update from JSON file")

	// definition update-chart flags
	definitionUpdateChartCmd.Flags().String("chart-path", "", "Chart path (e.g. /charts/app-core)")
	definitionUpdateChartCmd.Flags().String("chart-version", "", "Chart version")
	definitionUpdateChartCmd.Flags().String("source-repo-url", "", "Git repository URL for branch listing")
	definitionUpdateChartCmd.Flags().String("repository-url", "", "Helm chart repository URL (e.g. oci://acr.example.com/helm)")
	definitionUpdateChartCmd.Flags().String("build-pipeline-id", "", "CI pipeline ID that builds the chart's image (used by a pre-deploy CI gate)")
	definitionUpdateChartCmd.Flags().Int("deploy-order", -1, "Deploy order (0+)")
	definitionUpdateChartCmd.Flags().String("file", "", "File containing default values")

	// definition delete flags
	definitionDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	definitionDeleteCmd.Flags().Bool("dry-run", false, "Show what would happen without executing")

	// definition export flags
	definitionExportCmd.Flags().String("output-file", "", "Write export to file instead of stdout")

	// definition import flags
	definitionImportCmd.Flags().String("file", "", "JSON file to import (required)")
	_ = definitionImportCmd.MarkFlagRequired("file")

	// Wire up subcommands
	definitionCmd.AddCommand(definitionListCmd)
	definitionCmd.AddCommand(definitionGetCmd)
	definitionCmd.AddCommand(definitionCreateCmd)
	definitionCmd.AddCommand(definitionUpdateCmd)
	definitionCmd.AddCommand(definitionDeleteCmd)
	definitionCmd.AddCommand(definitionExportCmd)
	definitionCmd.AddCommand(definitionImportCmd)
	definitionCmd.AddCommand(definitionUpdateChartCmd)
	rootCmd.AddCommand(definitionCmd)
}

func readFileErr(path string, err error) error {
	return fmt.Errorf("reading file %s: %w", path, err)
}
