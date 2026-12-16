package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const defaultGrafanaURL = "https://grafana.prod.env.datum.net"

// grafanaClient reads from the datasources behind Grafana: the Prometheus
// API of VictoriaMetrics through the datasource proxy, and SQL datasources
// (BigQuery) through /api/ds/query. One service account token covers both,
// and the numbers match what the dashboards show.
type grafanaClient struct {
	baseURL string
	token   string
	promUID string
	debug   bool
	http    *http.Client
}

func newGrafanaClient(debug bool) (*grafanaClient, error) {
	token := os.Getenv("GRAFANA_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("GRAFANA_TOKEN is not set: create a Grafana service account token with the Viewer role " +
			"(Administration → Users and access → Service accounts) and export it as GRAFANA_TOKEN")
	}
	base := os.Getenv("GRAFANA_URL")
	if base == "" {
		base = defaultGrafanaURL
	}
	return &grafanaClient{
		baseURL: strings.TrimRight(base, "/"),
		token:   token,
		promUID: os.Getenv("GRAFANA_PROM_DATASOURCE"),
		debug:   debug,
		http:    &http.Client{Timeout: 2 * time.Minute},
	}, nil
}

func (g *grafanaClient) do(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	u := g.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("grafana request failed: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("authentication error from Grafana (%s): check that GRAFANA_TOKEN is a valid service account token with at least the Viewer role", resp.Status)
	case resp.StatusCode >= 300:
		return fmt.Errorf("grafana %s %s: %s: %s", method, path, resp.Status, truncate(string(respBody), 500))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("parsing grafana response from %s: %w", path, err)
	}
	return nil
}

// promDatasourceUID returns the Prometheus-type datasource to query:
// GRAFANA_PROM_DATASOURCE when set, else the default Prometheus datasource,
// else the only one.
func (g *grafanaClient) promDatasourceUID(ctx context.Context) (string, error) {
	if g.promUID != "" {
		return g.promUID, nil
	}
	var sources []struct {
		UID       string `json:"uid"`
		Name      string `json:"name"`
		Type      string `json:"type"`
		IsDefault bool   `json:"isDefault"`
	}
	if err := g.do(ctx, http.MethodGet, "/api/datasources", nil, nil, &sources); err != nil {
		return "", fmt.Errorf("listing Grafana datasources (set GRAFANA_PROM_DATASOURCE to skip this): %w", err)
	}
	var proms []string
	for _, s := range sources {
		if s.Type != "prometheus" {
			continue
		}
		if s.IsDefault {
			g.promUID = s.UID
			return s.UID, nil
		}
		proms = append(proms, fmt.Sprintf("%s (%s)", s.UID, s.Name))
	}
	if len(proms) == 1 {
		g.promUID = strings.SplitN(proms[0], " ", 2)[0]
		return g.promUID, nil
	}
	return "", fmt.Errorf("no default Prometheus datasource in Grafana; set GRAFANA_PROM_DATASOURCE to one of: %s", strings.Join(proms, ", "))
}

type promSample struct {
	Labels map[string]string
	Value  float64
}

// promInstant runs an instant PromQL query evaluated at time at. NaN and
// infinite values are dropped, so an empty result means "no data".
func (g *grafanaClient) promInstant(ctx context.Context, expr string, at time.Time) ([]promSample, error) {
	uid, err := g.promDatasourceUID(ctx)
	if err != nil {
		return nil, err
	}
	if g.debug {
		fmt.Fprintf(os.Stderr, "[promql @ %s] %s\n", at.UTC().Format(time.RFC3339), expr)
	}
	q := url.Values{}
	q.Set("query", expr)
	q.Set("time", strconv.FormatInt(at.Unix(), 10))
	var resp struct {
		Status    string `json:"status"`
		Error     string `json:"error"`
		ErrorType string `json:"errorType"`
		Data      struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := g.do(ctx, http.MethodGet, "/api/datasources/proxy/uid/"+url.PathEscape(uid)+"/api/v1/query", q, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Status != "success" {
		return nil, fmt.Errorf("promql query failed (%s): %s", resp.ErrorType, resp.Error)
	}

	var samples []promSample
	switch resp.Data.ResultType {
	case "vector":
		var vec []struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		if err := json.Unmarshal(resp.Data.Result, &vec); err != nil {
			return nil, err
		}
		for _, v := range vec {
			if f, ok := promValue(v.Value[1]); ok {
				samples = append(samples, promSample{Labels: v.Metric, Value: f})
			}
		}
	case "scalar":
		var sc [2]any
		if err := json.Unmarshal(resp.Data.Result, &sc); err != nil {
			return nil, err
		}
		if f, ok := promValue(sc[1]); ok {
			samples = append(samples, promSample{Value: f})
		}
	default:
		return nil, fmt.Errorf("unexpected promql result type %q", resp.Data.ResultType)
	}
	return samples, nil
}

// promLabelValues lists the values label takes on series matching match
// between start and end.
func (g *grafanaClient) promLabelValues(ctx context.Context, label, match string, start, end time.Time) ([]string, error) {
	uid, err := g.promDatasourceUID(ctx)
	if err != nil {
		return nil, err
	}
	if g.debug {
		fmt.Fprintf(os.Stderr, "[label values %s] %s\n", label, match)
	}
	q := url.Values{}
	q.Set("match[]", match)
	q.Set("start", strconv.FormatInt(start.Unix(), 10))
	q.Set("end", strconv.FormatInt(end.Unix(), 10))
	var resp struct {
		Status string   `json:"status"`
		Error  string   `json:"error"`
		Data   []string `json:"data"`
	}
	path := "/api/datasources/proxy/uid/" + url.PathEscape(uid) + "/api/v1/label/" + url.PathEscape(label) + "/values"
	if err := g.do(ctx, http.MethodGet, path, q, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Status != "success" {
		return nil, fmt.Errorf("label values for %s failed: %s", label, resp.Error)
	}
	return resp.Data, nil
}

// promScalar runs a query expected to return one value. ok is false when
// the query returned no data.
func (g *grafanaClient) promScalar(ctx context.Context, expr string, at time.Time) (value float64, ok bool, err error) {
	samples, err := g.promInstant(ctx, expr, at)
	if err != nil || len(samples) == 0 {
		return 0, false, err
	}
	if len(samples) > 1 {
		return 0, false, fmt.Errorf("query returned %d series, expected 1: %s", len(samples), expr)
	}
	return samples[0].Value, true, nil
}

func promValue(v any) (float64, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// bigQuery runs a standard SQL query through a grafana-bigquery-datasource
// and returns the rows keyed by column name.
func (g *grafanaClient) bigQuery(ctx context.Context, datasourceUID, sql string) ([]map[string]any, error) {
	if g.debug {
		fmt.Fprintf(os.Stderr, "[bigquery %s]\n%s\n", datasourceUID, sql)
	}
	body := map[string]any{
		"from": "now-1y",
		"to":   "now",
		"queries": []map[string]any{{
			"refId":      "A",
			"datasource": map[string]string{"type": "grafana-bigquery-datasource", "uid": datasourceUID},
			"rawSql":     sql,
			"rawQuery":   true,
			"editorMode": "code",
			"format":     1, // table
			"location":   "US",
		}},
	}
	var resp struct {
		Results map[string]struct {
			Error  string `json:"error"`
			Frames []struct {
				Schema struct {
					Fields []struct {
						Name string `json:"name"`
					} `json:"fields"`
				} `json:"schema"`
				Data struct {
					Values [][]any `json:"values"`
				} `json:"data"`
			} `json:"frames"`
		} `json:"results"`
	}
	if err := g.do(ctx, http.MethodPost, "/api/ds/query", nil, body, &resp); err != nil {
		return nil, err
	}
	res, ok := resp.Results["A"]
	if !ok {
		return nil, fmt.Errorf("bigquery: no result in Grafana response")
	}
	if res.Error != "" {
		return nil, fmt.Errorf("bigquery: %s", res.Error)
	}
	var rows []map[string]any
	for _, f := range res.Frames {
		if len(f.Data.Values) == 0 {
			continue
		}
		n := len(f.Data.Values[0])
		for i := 0; i < n; i++ {
			row := map[string]any{}
			for c, field := range f.Schema.Fields {
				if c < len(f.Data.Values) && i < len(f.Data.Values[c]) {
					row[field.Name] = f.Data.Values[c][i]
				}
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// labelSelector joins non-empty matchers into a PromQL selector body.
func labelSelector(matchers ...string) string {
	var parts []string
	for _, m := range matchers {
		if m = strings.TrimSpace(m); m != "" {
			parts = append(parts, m)
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
