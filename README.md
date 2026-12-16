# Datum Scorecard

Assortment of automation that feeds our KPI collection.

## Usage

```
$ export ASHBY_API_KEY=abcdef123...
$ export GITHUB_TOKEN=ghp_....
$ export GRAFANA_TOKEN=glsa_....   # platform commands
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
  platform    Platform scorecard metrics: ghost revenue, cost per GB, API latency, health
...
```

### Platform scorecard rows

```
$ datumctl login                      # as your staff account, once
$ export GRAFANA_TOKEN=glsa_....      # Grafana service account, Viewer role
$ ./scorecard platform report --since 2026-10-05 \
    --session you@datum.net@api.datum.net \
    --prices-session you@datum.net@api.staging.env.datum.net   # prod has no usage price list yet
```
