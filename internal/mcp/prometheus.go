package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
)

const VictoriaMetricsQueryTool = "victoria-metrics-mcp-server__query"

var ErrNoData = errors.New("mcp: query returned no series")

type promResponse struct {
	Status    string `json:"status"`
	Error     string `json:"error"`
	ErrorType string `json:"errorType"`
	Data      struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Value []json.RawMessage `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

func (c *Client) PromInstant(ctx context.Context, promql string, at time.Time) (float64, error) {
	text, err := c.Call(ctx, VictoriaMetricsQueryTool, map[string]any{
		"query": promql,
		"time":  at.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return 0, err
	}
	return parsePromInstant(text)
}

func (c *Client) PromInstantOrZero(ctx context.Context, promql string, at time.Time) (float64, error) {
	value, err := c.PromInstant(ctx, promql, at)
	if errors.Is(err, ErrNoData) {
		return 0, nil
	}
	return value, err
}

func parsePromInstant(text string) (float64, error) {
	var resp promResponse
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		return 0, fmt.Errorf("mcp: decode prometheus response: %w", err)
	}
	if resp.Status != "success" {
		return 0, fmt.Errorf("mcp: prometheus query failed: %s %s", resp.ErrorType, resp.Error)
	}
	switch len(resp.Data.Result) {
	case 0:
		return 0, ErrNoData
	case 1:
	default:
		return 0, fmt.Errorf("mcp: prometheus query returned %d series, want 1", len(resp.Data.Result))
	}
	value := resp.Data.Result[0].Value
	if len(value) != 2 {
		return 0, fmt.Errorf("mcp: prometheus sample has %d elements, want 2", len(value))
	}
	var raw string
	if err := json.Unmarshal(value[1], &raw); err != nil {
		return 0, fmt.Errorf("mcp: decode prometheus sample: %w", err)
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("mcp: parse prometheus sample %q: %w", raw, err)
	}
	if math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, fmt.Errorf("mcp: prometheus sample is not finite: %q", raw)
	}
	return parsed, nil
}
