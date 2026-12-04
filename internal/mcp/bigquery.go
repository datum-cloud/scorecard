package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

const (
	GrafanaAPIRequestTool = "grafana-mcp-server__grafana_api_request"
	grafanaQueryMethod    = http.MethodPost
	grafanaQueryPath      = "/api/ds/query"
)

type dsQueryResponse struct {
	Status int `json:"status"`
	Data   struct {
		Results map[string]struct {
			Error  string `json:"error"`
			Frames []struct {
				Data struct {
					Values [][]*float64 `json:"values"`
				} `json:"data"`
			} `json:"frames"`
		} `json:"results"`
	} `json:"data"`
}

func (c *Client) BigQuerySQL(ctx context.Context, datasourceUID, sql string, from, to time.Time) (float64, error) {
	body := map[string]any{
		"queries": []map[string]any{{
			"refId":      "A",
			"datasource": map[string]any{"uid": datasourceUID},
			"rawQuery":   true,
			"editorMode": "code",
			"format":     "table",
			"sql":        sql,
			"rawSql":     sql,
		}},
		"from": strconv.FormatInt(from.UnixMilli(), 10),
		"to":   strconv.FormatInt(to.UnixMilli(), 10),
	}
	text, err := c.grafanaAPI(ctx, grafanaQueryMethod, grafanaQueryPath, body)
	if err != nil {
		return 0, err
	}
	return parseDSQueryScalar(text)
}

func (c *Client) grafanaAPI(ctx context.Context, method, path string, body any) (string, error) {
	if method != grafanaQueryMethod || path != grafanaQueryPath {
		return "", fmt.Errorf("mcp: grafana request %s %s is not permitted", method, path)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	return c.Call(ctx, GrafanaAPIRequestTool, map[string]any{
		"method":   method,
		"endpoint": path,
		"body":     string(encoded),
	})
}

func parseDSQueryScalar(text string) (float64, error) {
	var resp dsQueryResponse
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		return 0, fmt.Errorf("mcp: decode grafana response: %w", err)
	}
	result, ok := resp.Data.Results["A"]
	if !ok {
		return 0, fmt.Errorf("mcp: datasource query returned no result for refId A (status %d)", resp.Status)
	}
	if result.Error != "" {
		return 0, fmt.Errorf("mcp: datasource query failed (status %d): %s", resp.Status, result.Error)
	}
	if resp.Status != http.StatusOK {
		return 0, fmt.Errorf("mcp: grafana query returned status %d", resp.Status)
	}
	if len(result.Frames) != 1 || len(result.Frames[0].Data.Values) != 1 || len(result.Frames[0].Data.Values[0]) != 1 {
		return 0, fmt.Errorf("mcp: datasource query did not return a single cell")
	}
	cell := result.Frames[0].Data.Values[0][0]
	if cell == nil {
		return 0, fmt.Errorf("mcp: datasource query returned NULL")
	}
	return *cell, nil
}
