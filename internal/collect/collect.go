package collect

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/datum-cloud/scorecard/internal/mcp"
	"github.com/datum-cloud/scorecard/internal/measure"
)

type Config struct {
	Grafana              *mcp.Client
	BillingTable         string
	BillingDatasourceUID string
}

var (
	edgePlatformSuccessDef = measure.Definition{
		Key: "edge_platform_success", Name: "Edge platform success", Unit: "%",
		Goal: 99.9, HasGoal: true, Direction: measure.HigherIsBetter,
	}
	apiAvailabilityDef = measure.Definition{
		Key: "api_availability", Name: "API availability", Unit: "%",
		Goal: 99.9, HasGoal: true, Direction: measure.HigherIsBetter,
	}
	signinSuccessDef = measure.Definition{
		Key: "signin_success", Name: "Sign-in success", Unit: "%",
		Goal: 99.5, HasGoal: true, Direction: measure.HigherIsBetter,
	}
	edgeP95Def = measure.Definition{
		Key: "edge_p95_ms", Name: "Edge p95 latency", Unit: "ms",
		Direction: measure.LowerIsBetter,
	}
	costPerMillionDef = measure.Definition{
		Key: "cost_per_million_requests", Name: "GCP cost per million edge requests", Unit: "USD",
		Direction: measure.LowerIsBetter,
	}
)

func Definitions() []measure.Definition {
	return []measure.Definition{
		edgePlatformSuccessDef,
		apiAvailabilityDef,
		signinSuccessDef,
		edgeP95Def,
		costPerMillionDef,
	}
}

func All(metrics *mcp.Client, cfg Config) []measure.Collector {
	return []measure.Collector{
		edgePlatformSuccess{metrics: metrics},
		apiAvailability{metrics: metrics},
		signinSuccess{metrics: metrics},
		edgeP95{metrics: metrics},
		costPerMillion{metrics: metrics, cfg: cfg},
	}
}

func weekWindow(weekStart time.Time) (time.Time, time.Time, error) {
	if !weekStart.Equal(measure.WeekStart(weekStart)) {
		return time.Time{}, time.Time{}, fmt.Errorf("week start %s is not a Monday 00:00 UTC", weekStart.Format("2006-01-02"))
	}
	return weekStart, measure.WeekEnd(weekStart), nil
}

func joinQueries(queries ...string) string {
	return strings.Join(queries, "\n")
}

func percentResult(def measure.Definition, weekStart time.Time, good, total float64, query string, pulledAt time.Time) (measure.Result, error) {
	if total <= 0 {
		return measure.Result{}, fmt.Errorf("%s: no traffic in week %s", def.Key, weekStart.Format("2006-01-02"))
	}
	return measure.Result{
		Key:          def.Key,
		WeekStart:    weekStart,
		Value:        100 * good / total,
		Numerator:    good,
		Denominator:  total,
		Query:        query,
		QueryVersion: 1,
		PulledAt:     pulledAt,
	}, nil
}

var billingTablePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

const (
	edgeRequestsQuery = `sum(increase(envoy_http_downstream_rq_xx{environment="edge",envoy_http_conn_manager_prefix=~"http-80|https-443"}[7d]))`

	edgePlatformErrorsQuery = `(sum(increase(envoy_http_no_cluster{environment="edge",envoy_http_conn_manager_prefix=~"http-80|https-443"}[7d])) or vector(0)) + (sum(increase(envoy_cluster_upstream_rq_pending_overflow{environment="edge"}[7d])) or vector(0)) + (sum(increase(envoy_cluster_upstream_rq_xx{environment="edge",envoy_response_code_class="5",envoy_cluster_name!~"httproute/ns-.*"}[7d])) or vector(0))`

	apiTotalQuery = `sum(increase(apiserver_request_total{job="milo-apiserver",verb!~"WATCH|CONNECT"}[7d]))`
	apiBadQuery   = `sum(increase(apiserver_request_total{job="milo-apiserver",verb!~"WATCH|CONNECT",code=~"5.."}[7d]))`

	signinRoute      = `envoy_cluster_name=~"httproute/datum-iam-system/(zitadel|auth-ui|zitadel-auth-ui)/rule/0"`
	signinTotalQuery = `sum(increase(envoy_cluster_upstream_rq_xx{job="envoy-gateway-system/envoy-proxies",` + signinRoute + `}[7d]))`
	signinBadQuery   = `sum(increase(envoy_cluster_upstream_rq_xx{job="envoy-gateway-system/envoy-proxies",` + signinRoute + `,envoy_response_code_class="5"}[7d]))`

	edgeP95Query = `histogram_quantile(0.95, sum by (le) (increase(envoy_http_downstream_rq_time_bucket{environment="edge",envoy_http_conn_manager_prefix=~"http-80|https-443"}[7d])))`
)

type edgePlatformSuccess struct{ metrics *mcp.Client }

func (edgePlatformSuccess) Definition() measure.Definition { return edgePlatformSuccessDef }

func (c edgePlatformSuccess) Collect(ctx context.Context, weekStart time.Time) (measure.Result, error) {
	_, end, err := weekWindow(weekStart)
	if err != nil {
		return measure.Result{}, err
	}
	requests, err := c.metrics.PromInstant(ctx, edgeRequestsQuery, end)
	if err != nil {
		return measure.Result{}, err
	}
	platform, err := c.metrics.PromInstant(ctx, edgePlatformErrorsQuery, end)
	if err != nil {
		return measure.Result{}, err
	}
	return percentResult(edgePlatformSuccessDef, weekStart, requests-platform, requests,
		joinQueries(edgeRequestsQuery, edgePlatformErrorsQuery), time.Now().UTC())
}

type apiAvailability struct{ metrics *mcp.Client }

func (apiAvailability) Definition() measure.Definition { return apiAvailabilityDef }

func (c apiAvailability) Collect(ctx context.Context, weekStart time.Time) (measure.Result, error) {
	_, end, err := weekWindow(weekStart)
	if err != nil {
		return measure.Result{}, err
	}
	bad, err := c.metrics.PromInstantOrZero(ctx, apiBadQuery, end)
	if err != nil {
		return measure.Result{}, err
	}
	total, err := c.metrics.PromInstant(ctx, apiTotalQuery, end)
	if err != nil {
		return measure.Result{}, err
	}
	return percentResult(apiAvailabilityDef, weekStart, total-bad, total,
		joinQueries(apiBadQuery, apiTotalQuery), time.Now().UTC())
}

type signinSuccess struct{ metrics *mcp.Client }

func (signinSuccess) Definition() measure.Definition { return signinSuccessDef }

func (c signinSuccess) Collect(ctx context.Context, weekStart time.Time) (measure.Result, error) {
	_, end, err := weekWindow(weekStart)
	if err != nil {
		return measure.Result{}, err
	}
	bad, err := c.metrics.PromInstantOrZero(ctx, signinBadQuery, end)
	if err != nil {
		return measure.Result{}, err
	}
	total, err := c.metrics.PromInstant(ctx, signinTotalQuery, end)
	if err != nil {
		return measure.Result{}, err
	}
	return percentResult(signinSuccessDef, weekStart, total-bad, total,
		joinQueries(signinBadQuery, signinTotalQuery), time.Now().UTC())
}

type edgeP95 struct{ metrics *mcp.Client }

func (edgeP95) Definition() measure.Definition { return edgeP95Def }

func (c edgeP95) Collect(ctx context.Context, weekStart time.Time) (measure.Result, error) {
	_, end, err := weekWindow(weekStart)
	if err != nil {
		return measure.Result{}, err
	}
	p95, err := c.metrics.PromInstant(ctx, edgeP95Query, end)
	if err != nil {
		return measure.Result{}, err
	}
	return measure.Result{
		Key:          edgeP95Def.Key,
		WeekStart:    weekStart,
		Value:        p95,
		Query:        edgeP95Query,
		QueryVersion: 1,
		PulledAt:     time.Now().UTC(),
	}, nil
}

type costPerMillion struct {
	metrics *mcp.Client
	cfg     Config
}

func (costPerMillion) Definition() measure.Definition { return costPerMillionDef }

func (c costPerMillion) Collect(ctx context.Context, weekStart time.Time) (measure.Result, error) {
	start, end, err := weekWindow(weekStart)
	if err != nil {
		return measure.Result{}, err
	}
	if !billingTablePattern.MatchString(c.cfg.BillingTable) {
		return measure.Result{}, fmt.Errorf("SCORECARD_BILLING_TABLE must be set to a project.dataset.table name")
	}
	if c.cfg.BillingDatasourceUID == "" || c.cfg.Grafana == nil {
		return measure.Result{}, fmt.Errorf("SCORECARD_BILLING_DATASOURCE_UID and the Grafana MCP client are required")
	}
	sql := billingCostSQL(c.cfg.BillingTable, start, end)
	cost, err := c.cfg.Grafana.BigQuerySQL(ctx, c.cfg.BillingDatasourceUID, sql, start, end)
	if err != nil {
		return measure.Result{}, err
	}
	requests, err := c.metrics.PromInstant(ctx, edgeRequestsQuery, end)
	if err != nil {
		return measure.Result{}, err
	}
	if requests <= 0 {
		return measure.Result{}, fmt.Errorf("%s: no edge requests in week %s", costPerMillionDef.Key, weekStart.Format("2006-01-02"))
	}
	return measure.Result{
		Key:          costPerMillionDef.Key,
		WeekStart:    weekStart,
		Value:        cost / (requests / 1e6),
		Numerator:    cost,
		Denominator:  requests,
		Partial:      true,
		Note:         "GCP only",
		Query:        joinQueries(sql, edgeRequestsQuery),
		QueryVersion: 1,
		PulledAt:     time.Now().UTC(),
	}, nil
}

func billingCostSQL(table string, start, end time.Time) string {
	return fmt.Sprintf(
		"SELECT SUM(cost) + SUM(IFNULL((SELECT SUM(c.amount) FROM UNNEST(credits) c), 0)) FROM `%s` WHERE usage_start_time >= TIMESTAMP('%s') AND usage_start_time < TIMESTAMP('%s')",
		table, start.Format(time.RFC3339), end.Format(time.RFC3339),
	)
}
