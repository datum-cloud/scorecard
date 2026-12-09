package mcp

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestParsePromInstant(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		want    float64
		wantErr error
		isErr   bool
	}{
		{name: "scalar sample", text: `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1795996800,"159708391"]}]}}`, want: 159708391},
		{name: "empty result", text: `{"status":"success","data":{"resultType":"vector","result":[]}}`, wantErr: ErrNoData, isErr: true},
		{name: "prometheus error", text: `{"status":"error","errorType":"bad_data","error":"parse error"}`, isErr: true},
		{name: "two series", text: `{"status":"success","data":{"result":[{"value":[1,"1"]},{"value":[1,"2"]}]}}`, isErr: true},
		{name: "NaN sample", text: `{"status":"success","data":{"result":[{"value":[1,"NaN"]}]}}`, isErr: true},
		{name: "not json", text: `oops`, isErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePromInstant(tc.text)
			if tc.isErr != (err != nil) {
				t.Fatalf("error = %v, want error %v", err, tc.isErr)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Fatalf("value = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPromInstantOrZeroTreatsEmptyAsZero(t *testing.T) {
	client, gateway := newTestClient(t, VictoriaMetricsQueryTool)
	gateway.texts[VictoriaMetricsQueryTool] = `{"status":"success","data":{"resultType":"vector","result":[]}}`
	at := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

	if _, err := client.PromInstant(context.Background(), "x", at); !errors.Is(err, ErrNoData) {
		t.Fatalf("PromInstant error = %v, want ErrNoData", err)
	}
	got, err := client.PromInstantOrZero(context.Background(), "x", at)
	if err != nil || got != 0 {
		t.Fatalf("PromInstantOrZero = %v, %v; want 0, nil", got, err)
	}
}

func TestPromInstantReturnsValue(t *testing.T) {
	client, gateway := newTestClient(t, VictoriaMetricsQueryTool)
	gateway.texts[VictoriaMetricsQueryTool] = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1795996800,"1840498"]}]}}`
	got, err := client.PromInstant(context.Background(), "x", time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC))
	if err != nil || got != 1840498 {
		t.Fatalf("PromInstant = %v, %v; want 1840498", got, err)
	}
}

func TestBigQuerySQLReturnsSingleCell(t *testing.T) {
	client, gateway := newTestClient(t, GrafanaAPIRequestTool)
	gateway.texts[GrafanaAPIRequestTool] = `{"status":200,"headers":{},"data":{"results":{"A":{"frames":[{"data":{"values":[[6639.93]]}}]}}}}`
	from := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	got, err := client.BigQuerySQL(context.Background(), "gcp-billing", "SELECT 1", from, from.AddDate(0, 0, 7))
	if err != nil || got != 6639.93 {
		t.Fatalf("BigQuerySQL = %v, %v; want 6639.93", got, err)
	}
}

func TestGrafanaAPIRefusesEveryOtherRequest(t *testing.T) {
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/ds/query"},
		{http.MethodPost, "/api/dashboards/db"},
		{http.MethodPost, "/api/ds/query/extra"},
		{http.MethodDelete, "/api/ds/query"},
		{http.MethodPut, "/api/datasources/uid/x"},
	}
	for _, tc := range cases {
		client, gateway := newTestClient(t, GrafanaAPIRequestTool)
		if _, err := client.grafanaAPI(context.Background(), tc.method, tc.path, nil); err == nil {
			t.Fatalf("%s %s was permitted", tc.method, tc.path)
		}
		if n := gateway.requests.Load(); n != 0 {
			t.Fatalf("%s %s reached the gateway (%d requests)", tc.method, tc.path, n)
		}
	}
}

func TestParseDSQueryScalar(t *testing.T) {
	ok := `{"status":200,"headers":{},"data":{"results":{"A":{"frames":[{"data":{"values":[[6639.93]]}}]}}}}`
	got, err := parseDSQueryScalar(ok)
	if err != nil || got != 6639.93 {
		t.Fatalf("parseDSQueryScalar = %v, %v; want 6639.93", got, err)
	}
	bad := map[string]string{
		"non-200":    `{"status":500,"data":{}}`,
		"no refId A": `{"status":200,"data":{"results":{"B":{}}}}`,
		"query err":  `{"status":200,"data":{"results":{"A":{"error":"denied"}}}}`,
		"no rows":    `{"status":200,"data":{"results":{"A":{"frames":[{"data":{"values":[[]]}}]}}}}`,
		"null cell":  `{"status":200,"data":{"results":{"A":{"frames":[{"data":{"values":[[null]]}}]}}}}`,
		"two cells":  `{"status":200,"data":{"results":{"A":{"frames":[{"data":{"values":[[1,2]]}}]}}}}`,
	}
	for name, text := range bad {
		if _, err := parseDSQueryScalar(text); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestCheckReadOnlySQL(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		ok   bool
	}{
		{name: "select", sql: "SELECT 1", ok: true},
		{name: "lowercase select", sql: "select sum(cost) from t", ok: true},
		{name: "leading whitespace", sql: "  \n\tSELECT 1  \n", ok: true},
		{name: "with cte", sql: "WITH a AS (SELECT 1) SELECT * FROM a", ok: true},
		{name: "mixed case with", sql: "With a AS (SELECT 1) SELECT * FROM a", ok: true},
		{name: "select paren", sql: "SELECT(1)", ok: true},
		{name: "empty", sql: "", ok: false},
		{name: "whitespace only", sql: "   ", ok: false},
		{name: "delete", sql: "DELETE FROM t", ok: false},
		{name: "drop", sql: "DROP TABLE t", ok: false},
		{name: "select prefix word", sql: "SELECTED_ROWS FROM t", ok: false},
		{name: "with prefix word", sql: "WITHDRAW FROM t", ok: false},
		{name: "union of selects", sql: "SELECT 1 FROM t UNION ALL SELECT 2", ok: true},
		{name: "comment before select", sql: "-- x\nSELECT 1", ok: false},
		{name: "semicolon trailing", sql: "SELECT 1;", ok: false},
		{name: "semicolon stacked", sql: "SELECT 1; DROP TABLE t", ok: false},
		{name: "semicolon in literal", sql: "SELECT 'a;b'", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkReadOnlySQL(tc.sql)
			if tc.ok && err != nil {
				t.Fatalf("checkReadOnlySQL(%q) = %v, want nil", tc.sql, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("checkReadOnlySQL(%q) = nil, want error", tc.sql)
			}
		})
	}
}

func TestBigQuerySQLRefusesBeforeRequest(t *testing.T) {
	client, gateway := newTestClient(t, GrafanaAPIRequestTool)
	from := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	for _, sql := range []string{"DELETE FROM t", "SELECT 1; SELECT 2", ""} {
		if _, err := client.BigQuerySQL(context.Background(), "gcp-billing", sql, from, from.AddDate(0, 0, 7)); err == nil {
			t.Fatalf("BigQuerySQL(%q) was permitted", sql)
		}
	}
	if n := gateway.requests.Load(); n != 0 {
		t.Fatalf("refused SQL reached the gateway (%d requests)", n)
	}
}
