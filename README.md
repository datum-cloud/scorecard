# Datum Scorecard

Assortment of automation that feeds our KPI collection.

## Usage

```
$ export ASHBY_API_KEY=abcdef123...
$ export GITHUB_TOKEN=ghp_....
$ go build      # or nix build
$ ./scorecard   # or ./result/bin/scorecard
...
Usage:
  scorecard [command]

Available Commands:
  ashby       Pull metrics from Ashby HQ API
  completion  Generate the autocompletion script for the specified shell
  datum       Datum Cloud metrics and reporting
  github      GitHub metrics and reporting
  help        Help about any command
  incidents   Display incident counts by week for a GitHub repository
...
```

## Platform KPIs

`scorecard platform [measurable|all] [--week YYYY-MM-DD] [--weeks N] [--json]`
collects weekly platform measurables through the read-only Datum MCP gateways.
Progress goes to stderr; the table or JSON goes to stdout. Weeks are
Monday-Sunday UTC and must be completed. The default is the most recent one.

All endpoints and identifiers come from the environment:

| Variable | Purpose |
| --- | --- |
| `SCORECARD_MCP_URL` | Metrics gateway; only the VictoriaMetrics `query` tool is called |
| `SCORECARD_MCP_GRAFANA_URL` | Grafana gateway; only `POST /api/ds/query` is sent |
| `SCORECARD_MCP_API_KEY` | Gateway API key, sent as `x-api-key` |
| `SCORECARD_BILLING_TABLE` | GCP billing export, `project.dataset.table` |
| `SCORECARD_BILLING_DATASOURCE_UID` | Grafana BigQuery datasource UID for billing |

## Third-party assets

- `internal/web/static/datum-ui/` - datum-ui styles, MIT; see its `LICENSE` and `VERSION`
- `internal/web/static/vendor/htmx/` - htmx, 0BSD; see its `LICENSE` and `VERSION`
