package cmd

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	defaultGCPBillingTable     = "datum-cloud-prod.billing_export.gcp_billing_export_v1_01DA12_C7F108_17C825"
	defaultBigQueryDatasource  = "gcp-billing"
	bytesPerGB                 = 1e9
	healthWeightLatency        = 0.4
	healthWeightErrorBudget    = 0.6
	weeklyShareOfMonthlyBudget = 7.0 / 30.0

	// defaultEdgeSelector picks customer traffic on the customer-facing edge.
	// The same Envoy metrics also come from telemetry shipping
	// (telemetry-system) and the infrastructure control plane's own ingress
	// (envoy-gateway-system), which serve no customer traffic. On the edge
	// proxies themselves, the admin, eg-stats-http and eg-ready-http listeners
	// serve Prometheus scrapes and readiness probes: the scrapes alone send
	// about 15 times the customer bytes, and the probes are 40% of requests.
	defaultEdgeSelector = `job="datum-downstream-gateway/envoy-proxies",envoy_http_conn_manager_prefix!~"admin|eg-.*"`
)

var costPerGBCmd = &cobra.Command{
	Use:   "cost-per-gb",
	Short: "Infrastructure spend per GB served at the edge, per week",
	Long: `Cost per GB: the week's infrastructure spend divided by the gigabytes (10^9
bytes, as egress is billed) the edge served to clients (Envoy downstream bytes sent by the customer-facing
datum-downstream-gateway proxies; see --edge-selector).

Spend is what the "Spend overview" Grafana dashboard counts:
  - Google Cloud, gross before credits (cost_type = 'regular'), from the
    BigQuery billing export, by usage time.
  - NetActuate and Servers.com, from the monthly hosting invoices
    (hosting_invoice_line_amount_usd), spread evenly over the days of the
    month. A month whose invoice is not loaded yet uses the provider's latest
    invoice, and the week is marked as estimated.
  - --fixed-monthly for anything else with a flat monthly bill (for example
    Unikraft), spread the same way.

The GCP export runs a day or two behind, so the most recent week can still
grow for a couple of days after it ends.`,
	RunE: runCostPerGB,
}

var apiLatencyCmd = &cobra.Command{
	Use:   "api-latency",
	Short: "p95 platform API latency, per week",
	Long: `p95 API latency: the 95th percentile of request duration on the platform API
(milo-apiserver, which serves api.datum.net) over each whole week, from
apiserver_request_duration_seconds. Requests Milo passes to aggregated API
servers (activity, usage, search, IPAM) are included, as Milo times them end
to end. The edge clusters' and Karmada's own API servers are not platform
endpoints and are left out, as are long-running verbs (WATCH, CONNECT); see
--api-selector.

The week's histogram is fetched one bucket at a time, because the whole
histogram over a week selects more samples than VictoriaMetrics allows in one
query. The percentile is read off the week's histogram, so it is exact for the
week, not an average of shorter windows.
The scorecard target is under 180ms.`,
	RunE: runAPILatency,
}

var healthCmd = &cobra.Command{
	Use:   "health",
	Short: "Platform & network health index (0-100), per week",
	Long: `Platform & network health index, a 0-100 composite of two parts:

  Latency (40%)       100 when API p95 is at or under --latency-target,
                      falling linearly to 0 at twice the target.
  Error budget (60%)  The share of the month's error budget (from --slo) that
                      the week burned, for the platform API and for the edge;
                      the worse of the two counts. 100 while the week burns no
                      more than its own share (7/30 of the month), falling
                      linearly to 0 when it burns the whole month's budget.
                      Edge errors are the 5xx the edge answered, less the 5xx
                      customer backends returned: a customer's failing backend
                      is not the platform's error.

Traffic growth is not part of it: the ghost revenue and cost per GB rows
cover growth, and a customer ending a test is not a health problem.

The scorecard target is over 80.`,
	RunE: runHealth,
}

var discoverCmd = &cobra.Command{
	Use:   "discover",
	Short: "List the label values behind the platform metrics, to tune selectors",
	RunE:  runDiscover,
}

var platformReportCmd = &cobra.Command{
	Use:   "report",
	Short: "All four platform scorecard rows",
	Long: `The four platform rows of the company scorecard, one column per week:
Usage Ghost Revenue, Cost per GB, p95 API latency and the health index.

A source that fails is reported on stderr and its row is left as "-", so one
missing credential does not hide the others.`,
	RunE: runPlatformReport,
}

func init() {
	platformCmd.AddCommand(costPerGBCmd, apiLatencyCmd, healthCmd, discoverCmd, platformReportCmd)

	for _, c := range []*cobra.Command{costPerGBCmd, platformReportCmd} {
		c.Flags().String("gcp-table", defaultGCPBillingTable, "BigQuery table holding the GCP billing export")
		c.Flags().String("bigquery-datasource", defaultBigQueryDatasource, "UID of the Grafana BigQuery datasource")
		c.Flags().Float64("fixed-monthly", 0, "Other monthly spend in USD to spread over the days (e.g. Unikraft)")
	}
	addGhostFlags(platformReportCmd)
}

// --- queries ---------------------------------------------------------------

const apiLatencyMetric = "apiserver_request_duration_seconds_bucket"

// apiLatencyBucketQuery returns a week of one histogram bucket, by verb. The
// whole histogram over a week selects more raw samples than VictoriaMetrics
// allows in one query (about 70,000 series scraped every 15s), so it is
// fetched one bucket at a time.
func apiLatencyBucketQuery(cmd *cobra.Command, le string) string {
	sel, _ := cmd.Flags().GetString("api-selector")
	return fmt.Sprintf("sum by (verb) (increase(%s%s[7d]))", apiLatencyMetric, labelSelector(sel, fmt.Sprintf("le=%q", le)))
}

func apiErrorRatioQuery(cmd *cobra.Command) string {
	sel, _ := cmd.Flags().GetString("api-selector")
	return fmt.Sprintf("sum(increase(apiserver_request_total%s[7d])) / sum(increase(apiserver_request_total%s[7d]))",
		labelSelector(sel, `code=~"5.."`), labelSelector(sel))
}

// edgeErrorRatioQuery returns the share of the edge's requests that failed
// through the platform's fault: the 5xx it answered, less the 5xx customer
// backends returned on request paths (envoy_cluster_external_*). Backend
// counts are per attempt, so the difference is floored at zero.
func edgeErrorRatioQuery(cmd *cobra.Command) string {
	sel, _ := cmd.Flags().GetString("edge-selector")
	return fmt.Sprintf("clamp_min(sum(increase(envoy_http_downstream_rq_xx%s[7d])) - sum(increase(envoy_cluster_external_upstream_rq_xx%s[7d])), 0) / sum(increase(envoy_http_downstream_rq_total%s[7d]))",
		labelSelector(sel, `envoy_response_code_class="5"`), labelSelector(sel, `envoy_response_code_class="5"`), labelSelector(sel))
}

func edgeBytesQuery(cmd *cobra.Command, direction string) string {
	sel, _ := cmd.Flags().GetString("edge-selector")
	return fmt.Sprintf("sum(increase(envoy_http_downstream_cx_%s_bytes_total%s[7d]))", direction, labelSelector(sel))
}

// weeklyProm evaluates expr at the end of each week. Weeks with no data are
// left out of the result.
func weeklyProm(ctx context.Context, g *grafanaClient, weeks []week, expr string) (map[string]float64, error) {
	out := map[string]float64{}
	for _, w := range weeks {
		v, ok, err := g.promScalar(ctx, expr, w.End)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", w.label(), err)
		}
		if ok {
			out[w.key()] = v
		}
	}
	return out, nil
}

// weekBefore returns the week before the first one, so week-over-week
// comparisons have a baseline for the first column.
func weekBefore(weeks []week) week {
	return week{Start: weeks[0].Start.AddDate(0, 0, -7), End: weeks[0].Start}
}

// --- cost per GB ---------------------------------------------------------------

type costWeek struct {
	GCP       float64            `json:"gcp"`
	Hosting   float64            `json:"hosting"`
	Providers map[string]float64 `json:"hostingByProvider,omitempty"`
	// Invoices names the invoice month each provider's share came from, per
	// month the week touches ("2026-12" -> provider -> "2026-11" when estimated).
	Invoices  map[string]map[string]string `json:"invoiceUsed,omitempty"`
	Fixed     float64                      `json:"fixed"`
	Total     float64                      `json:"total"`
	EgressGB  float64                      `json:"egressGB"`
	PerGB     float64                      `json:"costPerGB"`
	Estimated []string                     `json:"estimated,omitempty"`
	// RoutedGB is what all customer routes received from their backends;
	// TopTalkers are the routes that received the most.
	RoutedGB   float64       `json:"routedGB"`
	TopTalkers []routeTalker `json:"topTalkers,omitempty"`
}

// routeTalker is one customer route's traffic in a week.
type routeTalker struct {
	Project string  `json:"project"`
	Route   string  `json:"route"`
	GB      float64 `json:"gb"`
}

const topTalkerCount = 5

// costResult is the cost-per-GB JSON detail: the weeks plus the inputs they
// were built from, so a reader can redo the arithmetic.
type costResult struct {
	Weeks        map[string]*costWeek          `json:"weeks"`
	Invoices     map[string]map[string]float64 `json:"invoices"` // provider -> "YYYY-MM" -> USD
	FixedMonthly float64                       `json:"fixedMonthly"`
	GCPTable     string                        `json:"gcpTable"`
	EgressQuery  string                        `json:"egressQuery"`
	RouteQuery   string                        `json:"routeQuery"`
}

// routeBytesQuery returns a week of bytes each customer route received from
// its backends. The downstream byte counters the egress total comes from
// carry no route, so this is the closest per-route measure: it leaves out
// headers and TLS framing the edge adds on the way to the client.
func routeBytesQuery(cmd *cobra.Command) string {
	sel, _ := cmd.Flags().GetString("edge-selector")
	return fmt.Sprintf("sum by (httproute_namespace, httproute_name) (increase(envoy_cluster_upstream_cx_rx_bytes_total%s[7d]))",
		labelSelector(sel, `httproute_name!=""`))
}

// edgeProjects maps the edge's ns-<uuid> namespaces to Datum project names,
// from the upstream-cluster label kube-state-metrics exports for each.
func edgeProjects(ctx context.Context, g *grafanaClient, at time.Time) (map[string]string, error) {
	samples, err := g.promInstant(ctx, `max by (namespace, label_meta_datumapis_com_upstream_cluster_name) (last_over_time(kube_namespace_labels{namespace=~"ns-.*",label_meta_datumapis_com_upstream_cluster_name!=""}[7d]))`, at)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, s := range samples {
		name := strings.TrimPrefix(strings.TrimPrefix(s.Labels["label_meta_datumapis_com_upstream_cluster_name"], "cluster-"), "_")
		if name != "" {
			out[s.Labels["namespace"]] = name
		}
	}
	return out, nil
}

// fetchTopTalkers returns each week's busiest customer routes and the total
// over all routes.
func fetchTopTalkers(ctx context.Context, g *grafanaClient, weeks []week, expr string) (map[string][]routeTalker, map[string]float64, error) {
	top, totals := map[string][]routeTalker{}, map[string]float64{}
	for _, w := range weeks {
		samples, err := g.promInstant(ctx, expr, w.End)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", w.label(), err)
		}
		projects, err := edgeProjects(ctx, g, w.End)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: projects: %w", w.label(), err)
		}
		var routes []routeTalker
		for _, s := range samples {
			if s.Value <= 0 {
				continue
			}
			ns := s.Labels["httproute_namespace"]
			project := projects[ns]
			if project == "" {
				project = ns
			}
			routes = append(routes, routeTalker{Project: project, Route: s.Labels["httproute_name"], GB: s.Value / bytesPerGB})
			totals[w.key()] += s.Value / bytesPerGB
		}
		sort.Slice(routes, func(i, j int) bool { return routes[i].GB > routes[j].GB })
		if len(routes) > topTalkerCount {
			routes = routes[:topTalkerCount]
		}
		top[w.key()] = routes
	}
	return top, totals, nil
}

func fetchCostPerGB(ctx context.Context, cmd *cobra.Command, g *grafanaClient, weeks []week) (*costResult, error) {
	table, _ := cmd.Flags().GetString("gcp-table")
	bqUID, _ := cmd.Flags().GetString("bigquery-datasource")
	fixedMonthly, _ := cmd.Flags().GetFloat64("fixed-monthly")

	start := weeks[0].Start
	end := weeks[len(weeks)-1].End

	// Google Cloud, gross before credits, by usage week. _PARTITIONTIME is
	// the export time, which trails usage, so the lower bound is loose.
	fmt.Fprintln(os.Stderr, "Querying GCP billing export...")
	sql := fmt.Sprintf(`SELECT FORMAT_TIMESTAMP('%%Y-%%m-%%d', TIMESTAMP_TRUNC(usage_start_time, WEEK(MONDAY), 'UTC'), 'UTC') AS week,
  SUM(IF(cost_type = 'regular', cost, 0)) AS gcp
FROM `+"`%s`"+`
WHERE _PARTITIONTIME >= TIMESTAMP_SUB(TIMESTAMP('%s'), INTERVAL 2 DAY)
  AND usage_start_time >= TIMESTAMP('%s')
  AND usage_start_time < TIMESTAMP('%s')
GROUP BY week
ORDER BY week`, table, start.Format(time.RFC3339), start.Format(time.RFC3339), end.Format(time.RFC3339))
	rows, err := g.bigQuery(ctx, bqUID, sql)
	if err != nil {
		return nil, fmt.Errorf("GCP spend: %w", err)
	}
	gcp := map[string]float64{}
	for _, r := range rows {
		wk, _ := r["week"].(string)
		gcp[wk] = toFloat(r["gcp"])
	}

	// Hosting invoices: one series per provider and month.
	fmt.Fprintln(os.Stderr, "Querying hosting invoices...")
	samples, err := g.promInstant(ctx, "sum by (provider, period) (last_over_time(hosting_invoice_line_amount_usd[2d]))", time.Now())
	if err != nil {
		return nil, fmt.Errorf("hosting spend: %w", err)
	}
	invoices := map[string]map[string]float64{} // provider -> "YYYY-MM" -> USD
	for _, s := range samples {
		p, period := s.Labels["provider"], s.Labels["period"]
		if invoices[p] == nil {
			invoices[p] = map[string]float64{}
		}
		invoices[p][period] = s.Value
	}
	if len(invoices) == 0 {
		fmt.Fprintln(os.Stderr, "warning: no hosting invoices found; cost per GB covers Google Cloud only")
	}

	// Edge egress.
	fmt.Fprintln(os.Stderr, "Querying edge egress...")
	egressQuery := edgeBytesQuery(cmd, "tx")
	egress, err := weeklyProm(ctx, g, weeks, egressQuery)
	if err != nil {
		return nil, fmt.Errorf("edge egress: %w", err)
	}

	fmt.Fprintln(os.Stderr, "Querying top talkers...")
	routeQuery := routeBytesQuery(cmd)
	talkers, routed, err := fetchTopTalkers(ctx, g, weeks, routeQuery)
	if err != nil {
		return nil, fmt.Errorf("top talkers: %w", err)
	}

	out := map[string]*costWeek{}
	for _, w := range weeks {
		cw := &costWeek{GCP: gcp[w.key()], Providers: map[string]float64{}, Invoices: map[string]map[string]string{},
			RoutedGB: routed[w.key()], TopTalkers: talkers[w.key()]}
		estimated := map[string]bool{}
		for d := w.Start; d.Before(w.End); d = d.AddDate(0, 0, 1) {
			period := d.Format("2006-01")
			days := float64(daysIn(d))
			for provider, byPeriod := range invoices {
				amount, ok := byPeriod[period]
				used := period
				if !ok {
					used, amount, ok = latestInvoiceBefore(byPeriod, period)
					if !ok {
						continue
					}
					estimated[provider] = true
				}
				if cw.Invoices[period] == nil {
					cw.Invoices[period] = map[string]string{}
				}
				cw.Invoices[period][provider] = used
				cw.Providers[provider] += amount / days
				cw.Hosting += amount / days
			}
			cw.Fixed += fixedMonthly / days
		}
		cw.Estimated = sortedKeys(estimated)
		cw.Total = cw.GCP + cw.Hosting + cw.Fixed
		if bytes, ok := egress[w.key()]; ok && bytes > 0 {
			cw.EgressGB = bytes / bytesPerGB
			cw.PerGB = cw.Total / cw.EgressGB
		}
		out[w.key()] = cw
	}
	return &costResult{Weeks: out, Invoices: invoices, FixedMonthly: fixedMonthly, GCPTable: table, EgressQuery: egressQuery, RouteQuery: routeQuery}, nil
}

// latestInvoiceBefore returns the provider's most recent invoice month before
// period, and its amount.
func latestInvoiceBefore(byPeriod map[string]float64, period string) (string, float64, bool) {
	var best string
	for p := range byPeriod {
		if p <= period && p > best {
			best = p
		}
	}
	if best == "" {
		return "", 0, false
	}
	return best, byPeriod[best], true
}

func daysIn(t time.Time) int {
	return time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	case int64:
		return float64(x)
	}
	return 0
}

func costRows(weeks []week, results map[string]*costWeek, detail bool) []metricRow {
	pick := func(f func(*costWeek) float64, onlyIf func(*costWeek) bool) map[string]float64 {
		m := map[string]float64{}
		for _, w := range weeks {
			if cw, ok := results[w.key()]; ok && (onlyIf == nil || onlyIf(cw)) {
				m[w.key()] = f(cw)
			}
		}
		return m
	}
	hasEgress := func(cw *costWeek) bool { return cw.EgressGB > 0 }
	perGB := metricRow{Label: "Cost per GB", Values: pick(func(c *costWeek) float64 { return c.PerGB }, hasEgress), format: fmtCents}
	if !detail {
		return []metricRow{perGB}
	}
	return []metricRow{
		{Label: "Google Cloud (gross)", Values: pick(func(c *costWeek) float64 { return c.GCP }, nil), format: fmtDollars},
		{Label: "Hosting (prorated)", Values: pick(func(c *costWeek) float64 { return c.Hosting }, nil), format: fmtDollars},
		{Label: "Other fixed", Values: pick(func(c *costWeek) float64 { return c.Fixed }, func(c *costWeek) bool { return c.Fixed > 0 }), format: fmtDollars},
		{Label: "Total spend", Values: pick(func(c *costWeek) float64 { return c.Total }, nil), format: fmtDollars},
		{Label: "Edge egress", Values: pick(func(c *costWeek) float64 { return c.EgressGB }, hasEgress), format: fmtGB},
		perGB,
	}
}

func printCostNotes(weeks []week, results map[string]*costWeek) {
	for _, w := range weeks {
		if cw := results[w.key()]; cw != nil && len(cw.Estimated) > 0 {
			fmt.Fprintf(os.Stderr, "note: %s: no invoice yet for %s; used the latest one\n", w.label(), strings.Join(cw.Estimated, ", "))
		}
	}
	if last := weeks[len(weeks)-1]; time.Since(last.End) < 72*time.Hour {
		fmt.Fprintf(os.Stderr, "note: %s ended less than 3 days ago; the GCP export may still be filling in\n", last.label())
	}
}

func runCostPerGB(cmd *cobra.Command, args []string) error {
	outputJSON, _ := cmd.Flags().GetBool("json")
	debug, _ := cmd.Flags().GetBool("debug")
	weeks, err := platformWeeks(cmd)
	if err != nil {
		return err
	}
	g, err := newGrafanaClient(debug)
	if err != nil {
		return err
	}
	results, err := fetchCostPerGB(cmd.Context(), cmd, g, weeks)
	if err != nil {
		return err
	}
	rows := costRows(weeks, results.Weeks, true)
	if outputJSON {
		return printMetricJSON(weeks, rows, map[string]any{"detail": results})
	}
	fmt.Println()
	printMetricTable("Cost per GB", weeks, rows)
	printCostNotes(weeks, results.Weeks)
	return nil
}

// --- latency ---------------------------------------------------------------------

// histBucket is one cumulative histogram bucket: Count requests took at
// most LE seconds. LE is a string because the last bucket is "+Inf".
type histBucket struct {
	LE    string  `json:"le"`
	Count float64 `json:"count"`
}

type verbLatency struct {
	P95Ms    float64 `json:"p95Ms"`
	Requests float64 `json:"requests"`
}

// apiLatencyWeek is one week of platform API request latency.
type apiLatencyWeek struct {
	P95Ms    float64                `json:"p95Ms"`
	P50Ms    float64                `json:"p50Ms"`
	Requests float64                `json:"requests"`
	Buckets  []histBucket           `json:"buckets"`
	ByVerb   map[string]verbLatency `json:"byVerb"`
}

// fetchAPILatency builds each week's request-duration histogram, one bucket
// per query, and reads the percentiles off it the way histogram_quantile
// does. The p95 is the whole week's, not an average of shorter windows.
func fetchAPILatency(ctx context.Context, cmd *cobra.Command, g *grafanaClient, weeks []week) (map[string]*apiLatencyWeek, error) {
	sel, _ := cmd.Flags().GetString("api-selector")
	out := map[string]*apiLatencyWeek{}
	for _, w := range weeks {
		// The bucket bounds are fixed by the API server; the last hour of the
		// week is enough to list them, and a longer range times out.
		les, err := g.promLabelValues(ctx, "le", apiLatencyMetric+labelSelector(sel), w.End.Add(-time.Hour), w.End)
		if err != nil {
			return nil, fmt.Errorf("%s: listing histogram buckets: %w", w.label(), err)
		}
		if len(les) == 0 {
			fmt.Fprintf(os.Stderr, "warning: %s: no %s series match %s\n", w.label(), apiLatencyMetric, labelSelector(sel))
			continue
		}
		fmt.Fprintf(os.Stderr, "Querying API latency for %s (%d buckets)...\n", w.label(), len(les))
		byVerb := map[string]map[string]float64{} // verb -> le -> count
		total := map[string]float64{}
		for _, le := range les {
			samples, err := g.promInstant(ctx, apiLatencyBucketQuery(cmd, le), w.End)
			if err != nil {
				return nil, fmt.Errorf("%s, bucket le=%s: %w", w.label(), le, err)
			}
			for _, s := range samples {
				verb := s.Labels["verb"]
				if byVerb[verb] == nil {
					byVerb[verb] = map[string]float64{}
				}
				byVerb[verb][le] += s.Value
				total[le] += s.Value
			}
		}
		buckets := sortedBuckets(total)
		if len(buckets) == 0 || buckets[len(buckets)-1].Count == 0 {
			continue
		}
		lw := &apiLatencyWeek{
			P95Ms:    histogramQuantile(0.95, buckets) * 1000,
			P50Ms:    histogramQuantile(0.50, buckets) * 1000,
			Requests: buckets[len(buckets)-1].Count,
			Buckets:  buckets,
			ByVerb:   map[string]verbLatency{},
		}
		for verb, m := range byVerb {
			vb := sortedBuckets(m)
			if n := vb[len(vb)-1].Count; n > 0 {
				lw.ByVerb[verb] = verbLatency{P95Ms: histogramQuantile(0.95, vb) * 1000, Requests: n}
			}
		}
		out[w.key()] = lw
	}
	return out, nil
}

// sortedBuckets orders buckets by upper bound and makes the counts
// cumulative-monotonic, as histogram_quantile does.
func sortedBuckets(m map[string]float64) []histBucket {
	out := make([]histBucket, 0, len(m))
	for le, c := range m {
		out = append(out, histBucket{LE: le, Count: c})
	}
	sort.Slice(out, func(i, j int) bool { return parseLE(out[i].LE) < parseLE(out[j].LE) })
	for i := 1; i < len(out); i++ {
		out[i].Count = math.Max(out[i].Count, out[i-1].Count)
	}
	return out
}

func parseLE(le string) float64 {
	if le == "+Inf" {
		return math.Inf(1)
	}
	v, err := strconv.ParseFloat(le, 64)
	if err != nil {
		return math.Inf(1)
	}
	return v
}

// histogramQuantile interpolates linearly within the bucket the rank falls
// in, like PromQL's histogram_quantile. A rank in the +Inf bucket returns the
// highest finite bound.
func histogramQuantile(q float64, buckets []histBucket) float64 {
	n := len(buckets)
	if n < 2 || !math.IsInf(parseLE(buckets[n-1].LE), 1) {
		return math.NaN()
	}
	rank := q * buckets[n-1].Count
	i := sort.Search(n, func(i int) bool { return buckets[i].Count >= rank })
	if i == n-1 {
		return parseLE(buckets[n-2].LE)
	}
	upper := parseLE(buckets[i].LE)
	lower, below := 0.0, 0.0
	if i > 0 {
		lower, below = parseLE(buckets[i-1].LE), buckets[i-1].Count
	} else if upper <= 0 {
		return upper
	}
	inBucket := buckets[i].Count - below
	if inBucket == 0 {
		return upper
	}
	return lower + (upper-lower)*(rank-below)/inBucket
}

func latencyP95s(lat map[string]*apiLatencyWeek) map[string]float64 {
	m := map[string]float64{}
	for k, lw := range lat {
		m[k] = lw.P95Ms
	}
	return m
}

func runAPILatency(cmd *cobra.Command, args []string) error {
	outputJSON, _ := cmd.Flags().GetBool("json")
	debug, _ := cmd.Flags().GetBool("debug")
	weeks, err := platformWeeks(cmd)
	if err != nil {
		return err
	}
	g, err := newGrafanaClient(debug)
	if err != nil {
		return err
	}
	lat, err := fetchAPILatency(cmd.Context(), cmd, g, weeks)
	if err != nil {
		return err
	}
	p50 := map[string]float64{}
	reqs := map[string]float64{}
	for k, lw := range lat {
		p50[k], reqs[k] = lw.P50Ms, lw.Requests/1e6
	}
	rows := []metricRow{
		{Label: "p95 API latency", Values: latencyP95s(lat), format: fmtMillis},
		{Label: "  p50", Values: p50, format: fmtMillis},
		{Label: "  requests (millions)", Values: reqs, format: func(v float64) string { return fmt.Sprintf("%.1f", v) }},
	}
	if outputJSON {
		sel, _ := cmd.Flags().GetString("api-selector")
		return printMetricJSON(weeks, rows, map[string]any{"detail": map[string]any{
			"weeks": lat, "query": apiLatencyBucketQuery(cmd, "<bucket>"), "selector": sel,
		}})
	}
	fmt.Println()
	printMetricTable("p95 API latency", weeks, rows)
	return nil
}

// --- health ------------------------------------------------------------------------

type healthWeek struct {
	P95Ms             float64 `json:"p95Ms"`
	LatencyScore      float64 `json:"latencyScore"`
	APIBudgetUsed     float64 `json:"apiErrorBudgetUsed"`
	EdgeBudgetUsed    float64 `json:"edgeErrorBudgetUsed"`
	ErrorBudgetScore  float64 `json:"errorBudgetScore"`
	Index             float64 `json:"index"`
	missingComponents []string
}

func fetchHealth(ctx context.Context, cmd *cobra.Command, g *grafanaClient, weeks []week) (map[string]*healthWeek, error) {
	target, _ := cmd.Flags().GetFloat64("latency-target")
	slo, _ := cmd.Flags().GetFloat64("slo")
	if slo <= 0 || slo >= 1 {
		return nil, fmt.Errorf("--slo must be between 0 and 1, e.g. 0.999")
	}

	lat, err := fetchAPILatency(ctx, cmd, g, weeks)
	if err != nil {
		return nil, err
	}
	p95 := latencyP95s(lat)
	fmt.Fprintln(os.Stderr, "Querying error rates...")
	apiErr, err := weeklyProm(ctx, g, weeks, apiErrorRatioQuery(cmd))
	if err != nil {
		return nil, fmt.Errorf("API errors: %w", err)
	}
	edgeErr, err := weeklyProm(ctx, g, weeks, edgeErrorRatioQuery(cmd))
	if err != nil {
		return nil, fmt.Errorf("edge errors: %w", err)
	}
	// A week burning errors at exactly the SLO rate uses 7/30 of the
	// month's budget, which is its share: full marks up to there.
	budgetUsed := func(ratio float64) float64 { return ratio / (1 - slo) * weeklyShareOfMonthlyBudget }
	budgetScore := func(used float64) float64 {
		return 100 * clamp01(1-(used-weeklyShareOfMonthlyBudget)/(1-weeklyShareOfMonthlyBudget))
	}

	out := map[string]*healthWeek{}
	for _, w := range weeks {
		hw := &healthWeek{}
		var weighted, weights float64

		if v, ok := p95[w.key()]; ok {
			hw.P95Ms = v
			hw.LatencyScore = 100 * clamp01(1-(v-target)/target)
			weighted += healthWeightLatency * hw.LatencyScore
			weights += healthWeightLatency
		} else {
			hw.missingComponents = append(hw.missingComponents, "latency")
		}

		apiRatio, okAPI := apiErr[w.key()]
		edgeRatio, okEdge := edgeErr[w.key()]
		if okAPI || okEdge {
			hw.APIBudgetUsed = budgetUsed(apiRatio)
			hw.EdgeBudgetUsed = budgetUsed(edgeRatio)
			hw.ErrorBudgetScore = budgetScore(math.Max(hw.APIBudgetUsed, hw.EdgeBudgetUsed))
			weighted += healthWeightErrorBudget * hw.ErrorBudgetScore
			weights += healthWeightErrorBudget
		} else {
			hw.missingComponents = append(hw.missingComponents, "error budget")
		}

		if weights > 0 {
			// Renormalise over the parts that have data.
			hw.Index = weighted / weights
			out[w.key()] = hw
		}
	}
	return out, nil
}

func healthRows(weeks []week, results map[string]*healthWeek, detail bool) []metricRow {
	pick := func(f func(*healthWeek) float64) map[string]float64 {
		m := map[string]float64{}
		for _, w := range weeks {
			if hw, ok := results[w.key()]; ok {
				m[w.key()] = f(hw)
			}
		}
		return m
	}
	index := metricRow{Label: "Health index", Values: pick(func(h *healthWeek) float64 { return h.Index }), format: fmtScore}
	if !detail {
		return []metricRow{index}
	}
	return []metricRow{
		{Label: "API p95", Values: pick(func(h *healthWeek) float64 { return h.P95Ms }), format: fmtMillis},
		{Label: "  latency score (40%)", Values: pick(func(h *healthWeek) float64 { return h.LatencyScore }), format: fmtScore},
		{Label: "API error budget used", Values: pick(func(h *healthWeek) float64 { return h.APIBudgetUsed * 100 }), format: fmtPercent},
		{Label: "Edge error budget used", Values: pick(func(h *healthWeek) float64 { return h.EdgeBudgetUsed * 100 }), format: fmtPercent},
		{Label: "  error budget score (60%)", Values: pick(func(h *healthWeek) float64 { return h.ErrorBudgetScore }), format: fmtScore},
		index,
	}
}

func printHealthNotes(weeks []week, results map[string]*healthWeek) {
	for _, w := range weeks {
		if hw := results[w.key()]; hw != nil && len(hw.missingComponents) > 0 {
			fmt.Fprintf(os.Stderr, "note: %s: no data for %s; the index is weighted over the rest\n", w.label(), strings.Join(hw.missingComponents, ", "))
		}
	}
}

func runHealth(cmd *cobra.Command, args []string) error {
	outputJSON, _ := cmd.Flags().GetBool("json")
	debug, _ := cmd.Flags().GetBool("debug")
	weeks, err := platformWeeks(cmd)
	if err != nil {
		return err
	}
	g, err := newGrafanaClient(debug)
	if err != nil {
		return err
	}
	results, err := fetchHealth(cmd.Context(), cmd, g, weeks)
	if err != nil {
		return err
	}
	rows := healthRows(weeks, results, true)
	if outputJSON {
		return printMetricJSON(weeks, rows, map[string]any{"detail": results})
	}
	fmt.Println()
	printMetricTable("Platform & network health", weeks, rows)
	printHealthNotes(weeks, results)
	return nil
}

// --- discover ----------------------------------------------------------------------

func runDiscover(cmd *cobra.Command, args []string) error {
	debug, _ := cmd.Flags().GetBool("debug")
	g, err := newGrafanaClient(debug)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	uid, err := g.promDatasourceUID(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("Prometheus datasource: %s\n", uid)

	checks := []struct{ title, expr string }{
		{"API servers (apiserver_request_total, req/s by job)", `sum by (job) (rate(apiserver_request_total[1h]))`},
		{"Edge listeners (envoy_http_downstream_rq_total, req/s by job)", `sum by (job) (rate(envoy_http_downstream_rq_total[1h]))`},
		{"Edge 5xx (envoy_http_downstream_rq_xx, req/s by class)", `sum by (envoy_response_code_class) (rate(envoy_http_downstream_rq_xx[1h]))`},
		{"Edge egress (envoy_http_downstream_cx_tx_bytes_total, MB/s by job)", `sum by (job) (rate(envoy_http_downstream_cx_tx_bytes_total[1h])) / 1e6`},
		{"Hosting invoices (hosting_invoice_line_amount_usd, USD)", `sum by (provider, period) (last_over_time(hosting_invoice_line_amount_usd[2d]))`},
	}
	for _, c := range checks {
		fmt.Printf("\n%s\n", c.title)
		samples, err := g.promInstant(ctx, c.expr, time.Now())
		if err != nil {
			fmt.Printf("  error: %v\n", err)
			continue
		}
		if len(samples) == 0 {
			fmt.Println("  (no data)")
			continue
		}
		sort.Slice(samples, func(i, j int) bool { return samples[i].Value > samples[j].Value })
		for _, s := range samples {
			fmt.Printf("  %-70s %12.2f\n", formatLabels(s.Labels), s.Value)
		}
	}
	return nil
}

func formatLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return "{}"
	}
	var parts []string
	for _, k := range sortedKeys(labels) {
		parts = append(parts, fmt.Sprintf("%s=%q", k, labels[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// --- report ------------------------------------------------------------------------

func runPlatformReport(cmd *cobra.Command, args []string) error {
	outputJSON, _ := cmd.Flags().GetBool("json")
	debug, _ := cmd.Flags().GetBool("debug")
	weeks, err := platformWeeks(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()

	var rows []metricRow
	var failures []string
	detail := map[string]any{}

	// Ghost revenue needs the week before the first for its change.
	withPrev := append([]week{weekBefore(weeks)}, weeks...)
	if ghost, err := fetchGhostRevenue(ctx, cmd, withPrev); err != nil {
		failures = append(failures, "Usage Ghost Revenue: "+err.Error())
		rows = append(rows, metricRow{Label: "Usage Ghost Revenue", Values: map[string]float64{}, format: fmtDollars})
	} else {
		rows = append(rows, ghostRows(withPrev, ghost, false)...)
		detail["ghostRevenue"] = ghost
		defer printGhostWarnings(ghost)
	}

	g, gErr := newGrafanaClient(debug)
	if gErr != nil {
		failures = append(failures, "Cost per GB, p95 API latency, health index: "+gErr.Error())
		for _, label := range []string{"Cost per GB", "p95 API latency", "Health index"} {
			rows = append(rows, metricRow{Label: label, Values: map[string]float64{}, format: fmtScore})
		}
	} else {
		if cost, err := fetchCostPerGB(ctx, cmd, g, weeks); err != nil {
			failures = append(failures, "Cost per GB: "+err.Error())
			rows = append(rows, metricRow{Label: "Cost per GB", Values: map[string]float64{}, format: fmtCents})
		} else {
			rows = append(rows, costRows(weeks, cost.Weeks, false)...)
			detail["costPerGB"] = cost
			defer printCostNotes(weeks, cost.Weeks)
		}
		if health, err := fetchHealth(ctx, cmd, g, weeks); err != nil {
			failures = append(failures, "p95 API latency / health index: "+err.Error())
			rows = append(rows,
				metricRow{Label: "p95 API latency", Values: map[string]float64{}, format: fmtMillis},
				metricRow{Label: "Health index", Values: map[string]float64{}, format: fmtScore})
		} else {
			p95 := map[string]float64{}
			for k, hw := range health {
				if hw.P95Ms > 0 {
					p95[k] = hw.P95Ms
				}
			}
			rows = append(rows, metricRow{Label: "p95 API latency", Values: p95, format: fmtMillis})
			rows = append(rows, healthRows(weeks, health, false)...)
			detail["health"] = health
			defer printHealthNotes(weeks, health)
		}
	}

	for _, f := range failures {
		fmt.Fprintf(os.Stderr, "error: %s\n", f)
	}
	if outputJSON {
		detail["errors"] = failures
		return printMetricJSON(weeks, rows, detail)
	}
	fmt.Println()
	printMetricTable("Platform scorecard", weeks, rows)
	return nil
}
