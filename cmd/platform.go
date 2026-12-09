package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/datum-cloud/scorecard/internal/collect"
	"github.com/datum-cloud/scorecard/internal/mcp"
	"github.com/datum-cloud/scorecard/internal/measure"
	"github.com/spf13/cobra"
)

var platformCmd = &cobra.Command{
	Use:   "platform [measurable|all]",
	Short: "Platform KPIs from the Datum MCP gateways",
	Long: `Collect weekly platform KPIs through the read-only Datum MCP gateways.

Pass a measurable key (for example edge_platform_success) to collect one KPI,
or "all" (the default) to collect every KPI. Weeks are Monday-Sunday UTC and
must be completed; the default is the most recent completed week.

Required environment:
  SCORECARD_MCP_URL              metrics gateway (VictoriaMetrics tools)
  SCORECARD_MCP_GRAFANA_URL      Grafana gateway (BigQuery via /api/ds/query)
  SCORECARD_MCP_API_KEY          gateway API key
  SCORECARD_BILLING_TABLE        billing export table, project.dataset.table
  SCORECARD_BILLING_DATASOURCE_UID  Grafana BigQuery datasource UID`,
	Args:         cobra.MaximumNArgs(1),
	SilenceUsage: true,
	RunE:         runPlatform,
}

func init() {
	rootCmd.AddCommand(platformCmd)
	platformCmd.Flags().String("week", "", "Week start (Monday, YYYY-MM-DD), the last week shown")
	platformCmd.Flags().Int("weeks", 1, "Number of completed weeks to show, ending at --week")
	platformCmd.Flags().Bool("json", false, "Output in JSON format")
}

type platformRow struct {
	Key          string    `json:"key"`
	Name         string    `json:"name"`
	Unit         string    `json:"unit"`
	WeekStart    string    `json:"week_start"`
	Value        float64   `json:"value"`
	Numerator    float64   `json:"numerator"`
	Denominator  float64   `json:"denominator"`
	Partial      bool      `json:"partial"`
	Note         string    `json:"note,omitempty"`
	Query        string    `json:"query"`
	QueryVersion int       `json:"query_version"`
	PulledAt     time.Time `json:"pulled_at"`
}

func runPlatform(cmd *cobra.Command, args []string) error {
	selector := "all"
	if len(args) == 1 {
		selector = args[0]
	}
	outputJSON, _ := cmd.Flags().GetBool("json")
	weeks, _ := cmd.Flags().GetInt("weeks")
	if weeks < 1 {
		return fmt.Errorf("--weeks must be at least 1")
	}
	weekStarts, err := platformWeeks(cmd, weeks, time.Now().UTC())
	if err != nil {
		return err
	}
	definitions, err := selectDefinitions(selector)
	if err != nil {
		return err
	}

	metricsURL := os.Getenv("SCORECARD_MCP_URL")
	grafanaURL := os.Getenv("SCORECARD_MCP_GRAFANA_URL")
	apiKey := os.Getenv("SCORECARD_MCP_API_KEY")
	if metricsURL == "" || grafanaURL == "" || apiKey == "" {
		return fmt.Errorf("SCORECARD_MCP_URL, SCORECARD_MCP_GRAFANA_URL and SCORECARD_MCP_API_KEY must be set")
	}
	metrics := mcp.New(metricsURL, apiKey, []string{mcp.VictoriaMetricsQueryTool})
	grafana := mcp.New(grafanaURL, apiKey, []string{mcp.GrafanaAPIRequestTool})
	cfg := collect.Config{
		Grafana:              grafana,
		BillingTable:         os.Getenv("SCORECARD_BILLING_TABLE"),
		BillingDatasourceUID: os.Getenv("SCORECARD_BILLING_DATASOURCE_UID"),
	}

	var rows []platformRow
	results := make(map[string]map[string]measure.Result)
	ctx := cmd.Context()
	for _, collector := range collect.All(metrics, cfg) {
		def := collector.Definition()
		if !selected(definitions, def.Key) {
			continue
		}
		results[def.Key] = make(map[string]measure.Result)
		for _, week := range weekStarts {
			fmt.Fprintf(os.Stderr, "Collecting %s for week %s\n", def.Key, week.Format("2006-01-02"))
			result, err := collector.Collect(ctx, week)
			if err != nil {
				return fmt.Errorf("%s %s: %w", def.Key, week.Format("2006-01-02"), err)
			}
			results[def.Key][week.Format("2006-01-02")] = result
			rows = append(rows, platformRow{
				Key: def.Key, Name: def.Name, Unit: def.Unit,
				WeekStart: week.Format("2006-01-02"), Value: result.Value,
				Numerator: result.Numerator, Denominator: result.Denominator,
				Partial: result.Partial, Note: result.Note, Query: result.Query,
				QueryVersion: result.QueryVersion, PulledAt: result.PulledAt,
			})
		}
	}
	if len(rows) == 0 {
		return fmt.Errorf("no KPI matched %q", selector)
	}

	if outputJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(rows)
	}
	printPlatformTable(definitions, results, weekStarts)
	return nil
}

func platformWeeks(cmd *cobra.Command, weeks int, now time.Time) ([]time.Time, error) {
	lastCompleted := measure.WeekStart(now).AddDate(0, 0, -7)
	last := lastCompleted
	if weekArg, _ := cmd.Flags().GetString("week"); weekArg != "" {
		parsed, err := time.Parse("2006-01-02", weekArg)
		if err != nil {
			return nil, fmt.Errorf("--week must be YYYY-MM-DD: %w", err)
		}
		if !parsed.Equal(measure.WeekStart(parsed)) {
			return nil, fmt.Errorf("--week %s is not a Monday", weekArg)
		}
		if !measure.Completed(parsed, now) {
			return nil, fmt.Errorf("--week %s is not a completed week", weekArg)
		}
		last = parsed
	}
	first := last.AddDate(0, 0, -7*(weeks-1))
	return measure.QuarterWeeks(first, weeks), nil
}

func selectDefinitions(selector string) ([]measure.Definition, error) {
	all := collect.Definitions()
	if selector == "all" {
		return all, nil
	}
	for _, def := range all {
		if def.Key == selector {
			return []measure.Definition{def}, nil
		}
	}
	keys := make([]string, 0, len(all))
	for _, def := range all {
		keys = append(keys, def.Key)
	}
	return nil, fmt.Errorf("unknown measurable %q (use all or one of: %s)", selector, strings.Join(keys, ", "))
}

func selected(definitions []measure.Definition, key string) bool {
	for _, def := range definitions {
		if def.Key == key {
			return true
		}
	}
	return false
}

func printPlatformTable(definitions []measure.Definition, results map[string]map[string]measure.Result, weekStarts []time.Time) {
	const labelWidth, weekWidth = 44, 12
	fmt.Printf("%-*s", labelWidth, "Measure")
	for _, week := range weekStarts {
		fmt.Printf("%*s", weekWidth, week.AddDate(0, 0, 6).Format("Jan 02"))
	}
	fmt.Println()
	fmt.Println(strings.Repeat("-", labelWidth+weekWidth*len(weekStarts)))
	var notes []string
	for _, def := range definitions {
		byWeek, ok := results[def.Key]
		if !ok {
			continue
		}
		fmt.Printf("%-*s", labelWidth, def.Name+" ("+def.Unit+")")
		for _, week := range weekStarts {
			result, ok := byWeek[week.Format("2006-01-02")]
			if !ok {
				fmt.Printf("%*s", weekWidth, "-")
				continue
			}
			cell := formatValue(result.Value, def.Unit)
			if result.Partial {
				cell += "*"
				notes = append(notes, fmt.Sprintf("* %s: %s", def.Name, result.Note))
			}
			fmt.Printf("%*s", weekWidth, cell)
		}
		fmt.Println()
	}
	for _, note := range uniqueStrings(notes) {
		fmt.Println(note)
	}
}

func formatValue(value float64, unit string) string {
	switch unit {
	case "%":
		return fmt.Sprintf("%.3f%%", value)
	case "USD":
		return fmt.Sprintf("$%.2f", value)
	case "ms":
		return fmt.Sprintf("%.1f", value)
	default:
		return fmt.Sprintf("%g", value)
	}
}

func uniqueStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	var out []string
	for _, item := range items {
		if !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}
