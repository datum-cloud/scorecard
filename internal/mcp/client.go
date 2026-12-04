package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ProtocolVersion   = "2025-06-18"
	maxResponseBytes  = 16 << 20
	maxErrorBodyBytes = 4 << 10
)

type Client struct {
	endpoint    string
	apiKey      string
	allowed     map[string]struct{}
	http        *http.Client
	nextID      atomic.Int64
	initMu      sync.Mutex
	initialized bool
	mu          sync.Mutex
	sessionID   string
}

func New(baseURL, apiKey string, allowed []string) *Client {
	set := make(map[string]struct{}, len(allowed))
	for _, tool := range allowed {
		set[tool] = struct{}{}
	}
	return &Client{
		endpoint: baseURL,
		apiKey:   apiKey,
		allowed:  set,
		http:     &http.Client{Timeout: 3 * time.Minute},
	}
}

func (c *Client) Call(ctx context.Context, tool string, args map[string]any) (string, error) {
	if _, ok := c.allowed[tool]; !ok {
		return "", fmt.Errorf("mcp: tool %q is not on this client's allowlist", tool)
	}
	if err := c.initialize(ctx); err != nil {
		return "", err
	}
	var result toolResult
	if err := c.request(ctx, "tools/call", map[string]any{"name": tool, "arguments": args}, &result); err != nil {
		return "", fmt.Errorf("mcp: tools/call %s: %w", tool, err)
	}
	var text strings.Builder
	for _, part := range result.Content {
		if part.Type == "text" {
			text.WriteString(part.Text)
		}
	}
	if result.IsError {
		return "", fmt.Errorf("mcp: tool %s reported an error: %s", tool, text.String())
	}
	return text.String(), nil
}

type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func (c *Client) initialize(ctx context.Context) error {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	if c.initialized {
		return nil
	}
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "scorecard", "version": "0.1.0"},
	}
	if err := c.request(ctx, "initialize", params, &json.RawMessage{}); err != nil {
		return fmt.Errorf("mcp: initialize: %w", err)
	}
	if err := c.notify(ctx, "notifications/initialized"); err != nil {
		return fmt.Errorf("mcp: notifications/initialized: %w", err)
	}
	c.initialized = true
	return nil
}

func (c *Client) request(ctx context.Context, method string, params any, result any) error {
	id := c.nextID.Add(1)
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	resp, err := c.post(ctx, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	raw, err := c.responseEnvelope(resp, id)
	if err != nil {
		return err
	}
	return decodeEnvelope(raw, id, result)
}

func (c *Client) notify(ctx context.Context, method string) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	if err != nil {
		return err
	}
	resp, err := c.post(ctx, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	return nil
}

func (c *Client) post(ctx context.Context, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	if session := c.session(); session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if sessionID := resp.Header.Get("Mcp-Session-Id"); sessionID != "" {
		c.setSession(sessionID)
	}
	return resp, nil
}

func (c *Client) session() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

func (c *Client) setSession(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionID = id
}

func (c *Client) responseEnvelope(resp *http.Response, id int64) ([]byte, error) {
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return sseMessage(resp.Body, id)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
}

func sseMessage(r io.Reader, id int64) ([]byte, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), maxResponseBytes)
	var data []string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if msg, ok := matchingMessage(data, id); ok {
				return msg, nil
			}
			data = data[:0]
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if msg, ok := matchingMessage(data, id); ok {
		return msg, nil
	}
	return nil, errors.New("no JSON-RPC response in event stream")
}

func matchingMessage(data []string, id int64) ([]byte, bool) {
	if len(data) == 0 {
		return nil, false
	}
	msg := []byte(strings.Join(data, "\n"))
	var envelope struct {
		ID *int64 `json:"id"`
	}
	if json.Unmarshal(msg, &envelope) != nil || envelope.ID == nil || *envelope.ID != id {
		return nil, false
	}
	return msg, true
}

type rpcEnvelope struct {
	ID     *int64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeEnvelope(raw []byte, id int64, result any) error {
	var envelope rpcEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("decode JSON-RPC response: %w", err)
	}
	if envelope.ID == nil || *envelope.ID != id {
		return fmt.Errorf("JSON-RPC response id does not match request %d", id)
	}
	if envelope.Error != nil {
		return fmt.Errorf("JSON-RPC error %d: %s", envelope.Error.Code, envelope.Error.Message)
	}
	if result == nil || len(envelope.Result) == 0 {
		return nil
	}
	if err := json.Unmarshal(envelope.Result, result); err != nil {
		return fmt.Errorf("decode result: %w", err)
	}
	return nil
}
