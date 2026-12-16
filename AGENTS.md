# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**Datum Scorecard** is a Go CLI tool for collecting KPI metrics from various external APIs (GitHub, Ashby, Datum Cloud). It aggregates data into weekly reports with consistent tabular output formats.

**Purpose**: Automate the collection of key performance indicators for business metrics reporting.

## Build and Run

### Using Go
```bash
go build              # Build the binary
./scorecard           # Run the CLI
go build && ./scorecard <command>  # Build and run

# Run a specific command
./scorecard datum active-users
./scorecard github stars datum-cloud
```

### Using Nix
```bash
nix build             # Build via Nix flake
./result/bin/scorecard  # Run the built binary

# Or enter dev shell
nix develop
go build && ./scorecard
```

**Build Environment**: Go 1.23, uses Cobra for CLI framework.

## Required Environment Variables

- `GITHUB_TOKEN` - GitHub personal access token (for `github` and `incidents` commands)
- `ASHBY_API_KEY` - Ashby HQ API key (for `ashby` commands)
- No env vars needed for `datum` commands (uses `datumctl` authentication)
- `GRAFANA_TOKEN` - Grafana service account token, Viewer role (for `platform cost-per-gb`, `api-latency`, `health`, `discover`, `report`)
- `GRAFANA_URL` - optional, defaults to `https://grafana.prod.env.datum.net`
- `GRAFANA_PROM_DATASOURCE` - optional UID of the VictoriaMetrics datasource, when Grafana has no default Prometheus datasource

## External Dependencies

- **`datumctl`** - Datum Cloud CLI, must be installed and authenticated via `datumctl auth login`
  - Used by `datum` commands to query audit logs and user data
  - Can be in `~/bin/datumctl` or on PATH
  - Commands shell out to `datumctl activity query` and `datumctl get users`

## Architecture

### Command Structure

All commands are defined in `cmd/` directory using Cobra:

```
scorecard
├── ashby                   # Ashby HQ recruiting metrics (cmd/ashby.go)
│   ├── applicants-by-week  # Weekly applicant counts with histogram
│   └── applicant-map       # Candidate data with geo information
├── datum                   # Datum Cloud metrics (cmd/datum.go)
│   ├── active-users        # Count active users by week from audit logs
│   └── signups             # Count new user signups by week
├── github                  # GitHub metrics (cmd/github.go)
│   └── stars <org>         # Repository star counts for an org/user
├── incidents <org/repo>    # GitHub incident tracking (cmd/incidents.go)
└── platform                # Platform scorecard rows (cmd/platform*.go, ghost.go, grafana.go)
    ├── ghost-revenue       # Usage priced before discounts (datumctl UsageQuery, staff session)
    ├── cost-per-gb         # GCP + hosting spend / edge egress GB (Grafana)
    ├── api-latency         # Weekly p95 of apiserver_request_duration_seconds (Grafana)
    ├── health              # 0-100 composite: latency 40%, error budget 60% (Grafana)
    ├── discover            # Label values behind the metrics, to tune selectors
    └── report              # All four rows, one column per week
```

**Entry Point**: `cmd/root.go` defines root command and calls `Execute()`

### Shared Utilities

- **`cmd/weeks.go`** - Week boundary calculations (Monday-Sunday UTC)
  - `getWeekStart(t)` - Get Monday of week containing time t
  - `getLast4Weeks()` - Return last 4 completed weeks
  - `getCurrentWeekStart()` - Get Monday of current in-progress week
  - Reports show only **completed weeks** (current week shown separately)

- **`cmd/table.go`** - `weeklyTable` struct for consistent tabular output
  - `newWeeklyTable(labelWidth, weekWidth, weeks)` - Create table
  - `printHeader(label, currentWeek)` - Print header with week ending dates
  - `printRow(label, weekValues, currentWeek)` - Print data row
  - `printSeparator(currentWeek)` - Print horizontal separator

### Key Patterns and Conventions

1. **Output Formatting**
   - Progress/status messages → `stderr` (via `fmt.Fprintln(os.Stderr, ...)`)
   - Data output → `stdout` (via `fmt.Println()`)
   - Most commands support `--json` flag for JSON output
   - Zero values in tables displayed as "-" instead of "0"

2. **Week Boundaries**
   - Monday 00:00:00 UTC to Sunday 23:59:59 UTC
   - Reports show completed weeks only; current week shown in separate column
   - All time parsing uses RFC3339 format

3. **Pagination**
   - All API fetching functions handle pagination internally
   - Use `--all-pages` with datumctl for complete data
   - `--limit` flag available for testing/debugging

4. **Error Handling**
   - Auth errors detected via string matching (oauth2, token, credentials)
   - Return user-friendly error messages with remediation steps
   - Example: "authentication error: please run 'datumctl auth login' and try again"

5. **JSON Structures**
   - Use anonymous structs for API responses when possible
   - Use named structs only when reused across functions
   - Example: `auditEvent`, `auditQueryResult`, `userInfo` in datum.go

## Important Implementation Details

### Datum Commands (`cmd/datum.go`)

**Active Users**: Counts unique users who performed create/update/patch operations
- Query: `datumctl activity query --platform-wide --filter "verb in ['create', 'update', 'patch'] && user.username.contains('system:') == false && user.uid != '' && objectRef.apiGroup in ['activity.miloapis.com'] == false"`
- Excludes system accounts and activity API operations
- Supports `--list` flag to print user details (UID, Name, Email, Last Activity)
- User list sorted by last activity time, oldest first

**Signups**: Counts new user signups by tracking PATCH operations
- **Critical**: User signups are tracked as `verb == 'patch'` on `objectRef.resource == 'users'` by `user.username == 'zitadel-actions-server'`
- NOT tracked as CREATE operations (this was discovered via debugging)
- Query: `datumctl activity query --platform-wide --filter "verb == 'patch' && objectRef.resource == 'users' && user.username == 'zitadel-actions-server'"`
- Supports `--debug` flag for troubleshooting filters
- Supports `--week YYYY-MM-DD` flag for debugging specific weeks

### GitHub Commands (`cmd/github.go`)

- Requires `GITHUB_TOKEN` environment variable
- Uses GitHub REST API v3
- Handles pagination via Link headers
- Stars command supports `-s` flag for alphabetical sorting (default is by star count)

### Ashby Commands (`cmd/ashby.go`)

- Requires `ASHBY_API_KEY` environment variable
- `applicants-by-week`: Shows weekly applicant counts
  - `--histo` flag displays 6-month histogram
- `applicant-map`: Shows candidate data with geo information
  - `--debug` flag shows candidate and application structures

### Platform Commands (`cmd/platform.go`, `cmd/platform_metrics.go`, `cmd/ghost.go`, `cmd/grafana.go`)

These fill the platform rows of the company scorecard. `scorecard platform report --since 2026-10-05`
prints all four for every completed week of Q4. Columns are labelled with the week's dates ("Dec 7-13").

- **Ghost revenue**: metered usage priced at the public PriceList, before its discounts.
  - Prod has no usage prices (no PriceList; plans price no meters), and the ghost billing run never
    reached prod, so `spend` from UsageQuery is always empty there. Prices are read from a PriceList
    (`--price-list public`) through `--prices-session`, which can point at staging
    (`you@datum.net@api.staging.env.datum.net`) until prod has one.
  - Usage: one platform UsageQuery per 50 billing accounts over the whole range, `granularity: Day`,
    grouped by `project_name` (and by any dimension a rate matches on, e.g. `model`). Projects map to
    billing accounts through active BillingAccountBindings.
  - Pricing mirrors an invoice: per billing account and calendar month, so tiers and free allowances
    (egress: 200 GB free) carry over; queries start at the first of the first week's month for that.
    Meter units (UCUM: `By`, `By.s`, `{millicore}.s`, `s`) are converted to pricing units in
    `unitFactor`; add a row there when a new price unit appears.
  - Usage with no price, conversion or matching rate is listed on stderr as "not counted".
  - Needs staff sessions (`--session`, `--prices-session` as email@api-host).
  - `datumctl create` needs `--validate=false`: client-side validation lists CRDs, which users can't.
- **Cost per GB**: weekly spend / edge egress in GB of 10^9 bytes, the unit egress is billed in
  (`envoy_http_downstream_cx_tx_bytes_total`).
  Spend matches the "Spend overview" Grafana dashboard (datum-cloud/infra
  `infrastructure/monitoring/dashboards/base/spend-overview`): GCP gross before credits from the
  BigQuery billing export via the `gcp-billing` Grafana datasource, plus NetActuate and Servers.com
  monthly invoices (`hosting_invoice_line_amount_usd{provider,period}`) spread evenly over each month's
  days. A month without an invoice yet uses the provider's latest one and is flagged as estimated.
- **p95 API latency**: the platform API only, `job="milo-apiserver"` (api.datum.net), without WATCH and
  CONNECT. Milo's timing includes the aggregated API servers it proxies to; the edge clusters' and
  Karmada's API servers are internal and left out. The whole histogram over a week is ~70k series
  scraped every 15s, over VictoriaMetrics' 1e9-samples-per-query limit, so `fetchAPILatency` queries
  `increase(...[7d])` one `le` bucket at a time (24 queries a week, ~3s each) and computes the
  percentile in Go (`histogramQuantile`, which matches PromQL's; see `platform_metrics_test.go`).
  Listing `le` values over more than an hour times out, so it lists them per week.
- **Health**: latency 40% (p95 against `--latency-target`) and error budget 60% (the worse of the API's and
  the edge's 5xx against `--slo`), PromQL over `[7d]` evaluated at the end of each week. Edge errors leave out
  the 5xx customer backends returned: a customer's failing backend isn't the platform's error. Traffic
  growth was dropped from it; the other rows cover growth. About 65k edge 5xx a week (Dec 2026) are answered
  by the edge without reaching a backend and are still counted; whose they are needs the edge's access logs.
  Selectors are flags (`--api-selector`, `--edge-selector`); run `platform discover` to see the jobs.
- `--debug` prints every PromQL, SQL and UsageQuery.
- **Reaching prod Grafana**: `grafana.prod.env.datum.net` is behind a Google sign-in gateway that
  redirects API calls, so a service-account token can't get through it (staging has a token path,
  infra#11040; prod doesn't yet). Port-forward instead, with credentials in a separate kubeconfig
  (run it with bash, not `sh`):
  `~/src/datum-cloud/infra/bin/use_gke --kubeconfig /tmp/kube-prod prod`, then
  `KUBECONFIG=/tmp/kube-prod kubectl -n telemetry-system port-forward svc/grafana-service 13000:3000` and
  `GRAFANA_URL=http://127.0.0.1:13000`. Set `GRAFANA_PROM_DATASOURCE=9947151d-6925-4758-bf85-73327a9296cf`
  ("Service Metrics"): Grafana's replicas disagree about which Prometheus datasource is the default.
- **Edge selector**: `--edge-selector` defaults to customer traffic on the customer-facing edge,
  `job="datum-downstream-gateway/envoy-proxies",envoy_http_conn_manager_prefix!~"admin|eg-.*"`. The same
  Envoy metrics come from telemetry shipping and the infrastructure control plane's ingress, which once
  doubled a week's egress. On the edge proxies, the `admin` and `eg-stats-http` listeners answer Prometheus
  scrapes (about 15 times the customer bytes) and `eg-ready-http` answers readiness probes (about 40% of
  requests); counting them once put Q4's cost per GB 30 times too low.
- **Explainer site** (`site/`): a static page showing how ghost revenue and cost per GB are built, week by week. It
  runs on Datum Compute as workload `scorecard` in project `datum-cloud`, network `scorecard`
  (`nginxinc/nginx-unprivileged`, general-purpose, us-central-1). The page and its `ghost.json` and
  `cost.json` snapshots are mounted from ConfigMap `scorecard-site`; `site/nginx.conf` (ConfigMap `scorecard-nginx`)
  makes nginx listen on IPv6, which Datum networks require. Refresh it with
  `task site:publish SESSION=you@datum.net@api.datum.net PRICES_SESSION=you@datum.net@api.staging.env.datum.net`.
  With `GRAFANA_TOKEN` set it also refreshes cost per GB; without it the published cost data is kept.
  It names no billing accounts; the cost section lists each week's top talkers (project and route, from
  `envoy_cluster_upstream_cx_rx_bytes_total` by route, with projects from the edge's `kube_namespace_labels`). Goals (the doc's Target column) are constants in
  `site/index.html`: `COST_GOAL` ($/GB) and `LAT_TARGET` (ms); keep them in step with the doc.

### Incidents Command (`cmd/incidents.go`)

- Tracks GitHub issues as incidents for a specific repository
- Uses GitHub API with pagination
- Groups incidents by week of creation

## Adding New Commands

1. Create or edit file in `cmd/` directory
2. Define Cobra command with `&cobra.Command{}`
3. Add to parent command in `init()` function
4. Implement `RunE` function
5. Follow patterns:
   - Use `cmd.Flags().Get*()` to retrieve flag values
   - Output progress to stderr, data to stdout
   - Support `--json` flag for structured output
   - Use `weeklyTable` for tabular weekly data
   - Handle auth errors with clear messages

**Example Structure**:
```go
var myCmd = &cobra.Command{
    Use:   "mycommand",
    Short: "Brief description",
    Long:  "Longer description with requirements",
    RunE:  runMyCommand,
}

func init() {
    rootCmd.AddCommand(myCmd)
    myCmd.Flags().Bool("json", false, "Output in JSON format")
}

func runMyCommand(cmd *cobra.Command, args []string) error {
    outputJSON, _ := cmd.Flags().GetBool("json")
    // Implementation
}
```

## Debugging Approaches

### When datum commands return unexpected results:

1. **Add `--debug` flag support** (like in signups command)
   - Show raw event counts and resource types
   - Print sample events to understand data structure
   - Count events by resource and verb

2. **Use `--week YYYY-MM-DD` flag** to focus on specific week
   - Reduces data volume for investigation
   - Shows all events in that time range
   - Helps identify correct filters

3. **Check audit event filters**
   - Verb (create, update, patch, get, delete)
   - Resource type (users, platforminvitations, etc.)
   - User (real users vs system accounts like zitadel-actions-server)
   - API group (exclude activity.miloapis.com operations)

4. **Verify week boundaries**
   - Monday 00:00:00 UTC to Sunday 23:59:59 UTC
   - Use `getWeekStart()` to check date calculations
   - Ensure timestamps parsed as RFC3339

### When building fails:

- Check `go.mod` is up to date: `go mod tidy`
- For Nix builds, run `task nix-update-hash` to update `vendorHash` in `flake.nix` if dependencies change (CI does this on pushed branches)
- Ensure Go 1.23+ is available

## Git Workflow

Based on commit history:
- Feature commits: `feat: description`
- Bug fixes: `fix: description` or `fix(scope): description`
- Documentation: `chore(docs):` or `fix(docs):`
- Use conventional commits style
- PRs merged to main branch

## Testing

- `cmd/platform_metrics_test.go` covers the histogram percentile math; run `go test ./cmd`
- Manual testing via building and running commands
- Use `--limit` flag to test with smaller data sets
- Use `--debug` flags for troubleshooting

## Common Issues and Solutions

1. **"datumctl not found"**: Ensure datumctl is in ~/bin or PATH, and authenticated
2. **Auth errors with datum**: Run `datumctl auth login`
3. **Zero counts in datum signups**: Check if using correct filter (PATCH by zitadel-actions-server, not CREATE)
4. **Missing user details in --list**: fetchAllUsers may timeout; falls back to audit event data
5. **Week boundaries seem off**: All times are UTC; verify timezone conversions

## Future Considerations

When adding features:
- Maintain consistency with `--json` output format
- Use `weeklyTable` for weekly reports
- Add `--limit` flags for large data sets
- Consider adding `--debug` flags for complex queries
- Document any non-obvious API behavior (like the signups PATCH pattern)
