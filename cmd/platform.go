package cmd

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var platformCmd = &cobra.Command{
	Use:   "platform",
	Short: "Platform scorecard metrics: ghost revenue, cost per GB, API latency, health",
	Long: `Weekly platform metrics for the company scorecard.

Sources:
  ghost-revenue  Billing usage priced at list, before discounts (datumctl, staff session)
  cost-per-gb    GCP billing export + hosting invoices, divided by edge egress (Grafana)
  api-latency    p95 of the platform API servers (Grafana → VictoriaMetrics)
  health         Composite of latency and error budget (Grafana → VictoriaMetrics)
  report         All four, as the scorecard rows

Grafana commands need GRAFANA_TOKEN (a service account token with the Viewer
role). GRAFANA_URL defaults to ` + defaultGrafanaURL + `, and
GRAFANA_PROM_DATASOURCE picks the VictoriaMetrics datasource when Grafana has
no default Prometheus datasource.

Weeks run Monday 00:00 UTC to Sunday 23:59 UTC and only completed weeks are
reported. Columns are labelled with the week's dates ("Dec 7-13").`,
}

func init() {
	rootCmd.AddCommand(platformCmd)

	pf := platformCmd.PersistentFlags()
	pf.String("since", "", "First week to report, as a date in that week (e.g. 2026-10-05 for all of Q4)")
	pf.Int("weeks", 4, "Number of completed weeks to report when --since is not given")
	pf.Bool("json", false, "Output in JSON format")
	pf.Bool("debug", false, "Print every query to stderr")

	// Metric selectors. The defaults are a starting point: run
	// 'scorecard platform discover' to see what the label values are.
	pf.String("api-selector", `job="milo-apiserver",verb!~"WATCH|CONNECT"`, "PromQL matchers for apiserver_request_* (the platform API)")
	pf.String("edge-selector", defaultEdgeSelector, "PromQL matchers for envoy_http_downstream_* (the edge)")
	pf.Float64("latency-target", 180, "p95 API latency target in milliseconds")
	pf.Float64("slo", 0.999, "Availability SLO used for the error budget")
}

// week is a Monday-to-Monday window. End is exclusive.
type week struct {
	Start time.Time
	End   time.Time
}

func (w week) key() string { return w.Start.Format("2006-01-02") }

// label renders "Dec 7-13", or "Nov 30-Dec 6" across a month boundary.
func (w week) label() string {
	last := w.End.AddDate(0, 0, -1)
	if last.Month() == w.Start.Month() {
		return fmt.Sprintf("%s %d-%d", w.Start.Format("Jan"), w.Start.Day(), last.Day())
	}
	return fmt.Sprintf("%s %d-%s %d", w.Start.Format("Jan"), w.Start.Day(), last.Format("Jan"), last.Day())
}

// platformWeeks returns the completed weeks selected by --since or --weeks,
// oldest first.
func platformWeeks(cmd *cobra.Command) ([]week, error) {
	since, _ := cmd.Flags().GetString("since")
	n, _ := cmd.Flags().GetInt("weeks")

	var starts []string
	if since != "" {
		t, err := time.Parse("2006-01-02", since)
		if err != nil {
			return nil, fmt.Errorf("--since must be YYYY-MM-DD: %w", err)
		}
		last, _ := time.Parse("2006-01-02", getLastCompletedWeekStart())
		for s, _ := time.Parse("2006-01-02", getWeekStart(t)); !s.After(last); s = s.AddDate(0, 0, 7) {
			starts = append(starts, s.Format("2006-01-02"))
		}
		if len(starts) == 0 {
			return nil, fmt.Errorf("--since %s: that week has not finished yet", since)
		}
	} else {
		if n < 1 {
			return nil, fmt.Errorf("--weeks must be at least 1")
		}
		starts = getLastNWeeks(n)
	}

	weeks := make([]week, len(starts))
	for i, s := range starts {
		t, _ := time.Parse("2006-01-02", s)
		weeks[i] = week{Start: t, End: t.AddDate(0, 0, 7)}
	}
	return weeks, nil
}

// metricRow is one row of a weekly table: a value per week key. A missing
// key means no data for that week.
type metricRow struct {
	Label  string             `json:"label"`
	Values map[string]float64 `json:"values"`
	format func(float64) string
}

// printMetricTable prints rows with one column per week.
func printMetricTable(title string, weeks []week, rows []metricRow) {
	labelWidth := len(title)
	for _, r := range rows {
		labelWidth = max(labelWidth, len(r.Label))
	}
	labelWidth += 2
	colWidth := 10
	for _, w := range weeks {
		colWidth = max(colWidth, len(w.label())+2)
	}
	for _, r := range rows {
		for _, v := range r.Values {
			colWidth = max(colWidth, len(r.format(v))+2)
		}
	}

	fmt.Printf("%-*s", labelWidth, title)
	for _, w := range weeks {
		fmt.Printf("%*s", colWidth, w.label())
	}
	fmt.Println()
	fmt.Println(strings.Repeat("-", labelWidth+colWidth*len(weeks)))
	for _, r := range rows {
		fmt.Printf("%-*s", labelWidth, r.Label)
		for _, w := range weeks {
			v, ok := r.Values[w.key()]
			cell := "-"
			if ok {
				cell = r.format(v)
			}
			fmt.Printf("%*s", colWidth, cell)
		}
		fmt.Println()
	}
}

// printMetricJSON prints rows as {"weeks": [...], "rows": [...]}.
func printMetricJSON(weeks []week, rows []metricRow, extra map[string]any) error {
	type weekOut struct {
		Start string `json:"start"`
		End   string `json:"end"`
		Label string `json:"label"`
	}
	out := map[string]any{}
	ws := make([]weekOut, len(weeks))
	for i, w := range weeks {
		ws[i] = weekOut{Start: w.key(), End: w.End.AddDate(0, 0, -1).Format("2006-01-02"), Label: w.label()}
	}
	out["weeks"] = ws
	out["rows"] = rows
	for k, v := range extra {
		out[k] = v
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// weekOverWeek returns the percentage change of each week against the one
// before it.
func weekOverWeek(weeks []week, values map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for i := 1; i < len(weeks); i++ {
		prev, okPrev := values[weeks[i-1].key()]
		cur, okCur := values[weeks[i].key()]
		if okPrev && okCur && prev != 0 {
			out[weeks[i].key()] = (cur - prev) / prev * 100
		}
	}
	return out
}

func fmtDollars(v float64) string {
	switch {
	case math.Abs(v) >= 1000:
		return "$" + commaInt(int64(math.Round(v)))
	default:
		return fmt.Sprintf("$%.2f", v)
	}
}

// fmtCents prints dollars to the cent: $2.90.
func fmtCents(v float64) string {
	if v == 0 {
		return "$0"
	}
	return fmt.Sprintf("$%.2f", v)
}

func fmtPercentChange(v float64) string { return fmt.Sprintf("%+.1f%%", v) }
func fmtPercent(v float64) string       { return fmt.Sprintf("%.1f%%", v) }
func fmtMillis(v float64) string        { return fmt.Sprintf("%.0fms", v) }
func fmtScore(v float64) string         { return fmt.Sprintf("%.0f", v) }
func fmtGB(v float64) string            { return commaInt(int64(math.Round(v))) + " GB" }

func commaInt(n int64) string {
	s := fmt.Sprintf("%d", n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func clamp01(v float64) float64 { return math.Max(0, math.Min(1, v)) }
