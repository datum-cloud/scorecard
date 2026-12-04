package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const testKey = "test-key"

type fakeGateway struct {
	t            *testing.T
	requests     atomic.Int32
	toolRequests atomic.Int32
	texts        map[string]string
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.requests.Add(1)
	if r.Header.Get("x-api-key") != testKey {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		g.t.Errorf("Accept header = %q, want event-stream support", r.Header.Get("Accept"))
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     *int64         `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		g.t.Fatalf("decode request: %v", err)
	}
	switch req.Method {
	case "initialize":
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sess-1")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":%q}}`, *req.ID, ProtocolVersion)
	case "notifications/initialized":
		if r.Header.Get("Mcp-Session-Id") != "sess-1" {
			g.t.Errorf("notification session = %q, want sess-1", r.Header.Get("Mcp-Session-Id"))
		}
		w.WriteHeader(http.StatusAccepted)
	case "tools/call":
		g.toolRequests.Add(1)
		if r.Header.Get("Mcp-Session-Id") != "sess-1" {
			g.t.Errorf("tools/call session = %q, want sess-1", r.Header.Get("Mcp-Session-Id"))
		}
		g.serveToolCall(w, *req.ID, req.Params)
	default:
		http.Error(w, "unexpected method "+req.Method, http.StatusBadRequest)
	}
}

func (g *fakeGateway) serveToolCall(w http.ResponseWriter, id int64, params map[string]any) {
	name, _ := params["name"].(string)
	switch name {
	case "json-tool":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"he"},{"type":"text","text":"llo"}],"isError":false}}`, id)
	case "sse-tool":
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"sse body\"}]}}\n\n", id)
	case "error-tool":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"no such metric"}],"isError":true}}`, id)
	default:
		text, ok := g.texts[name]
		if !ok {
			http.Error(w, "unknown tool", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		payload, _ := json.Marshal(text)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":%s}],"isError":false}}`, id, payload)
	}
}

func newTestClient(t *testing.T, allowed ...string) (*Client, *fakeGateway) {
	t.Helper()
	gateway := &fakeGateway{t: t, texts: map[string]string{}}
	server := httptest.NewServer(gateway)
	t.Cleanup(server.Close)
	return New(server.URL, testKey, allowed), gateway
}

func TestCallReturnsConcatenatedJSONText(t *testing.T) {
	client, _ := newTestClient(t, "json-tool")
	got, err := client.Call(context.Background(), "json-tool", nil)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if got != "hello" {
		t.Fatalf("Call = %q, want %q", got, "hello")
	}
}

func TestCallParsesEventStreamResponse(t *testing.T) {
	client, _ := newTestClient(t, "sse-tool")
	got, err := client.Call(context.Background(), "sse-tool", nil)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if got != "sse body" {
		t.Fatalf("Call = %q, want %q", got, "sse body")
	}
}

func TestCallReturnsErrorWhenResultIsError(t *testing.T) {
	client, _ := newTestClient(t, "error-tool")
	_, err := client.Call(context.Background(), "error-tool", nil)
	if err == nil || !strings.Contains(err.Error(), "no such metric") {
		t.Fatalf("Call error = %v, want tool error text", err)
	}
}

func TestCallRefusesToolOutsideAllowlist(t *testing.T) {
	client, gateway := newTestClient(t, "json-tool")
	_, err := client.Call(context.Background(), "error-tool", nil)
	if err == nil {
		t.Fatal("Call of non-allowlisted tool succeeded")
	}
	if n := gateway.requests.Load(); n != 0 {
		t.Fatalf("gateway saw %d requests for a refused tool, want 0", n)
	}
}

func TestCallWithEmptyAllowlistMakesNoRequests(t *testing.T) {
	client, gateway := newTestClient(t)
	if _, err := client.Call(context.Background(), "json-tool", nil); err == nil {
		t.Fatal("Call succeeded with empty allowlist")
	}
	if n := gateway.requests.Load(); n != 0 {
		t.Fatalf("gateway saw %d requests, want 0", n)
	}
}

func TestCallReusesSessionAndInitializesOnce(t *testing.T) {
	client, gateway := newTestClient(t, "json-tool", "sse-tool")
	for _, tool := range []string{"json-tool", "sse-tool", "json-tool"} {
		if _, err := client.Call(context.Background(), tool, nil); err != nil {
			t.Fatalf("Call %s: %v", tool, err)
		}
	}
	if n := gateway.toolRequests.Load(); n != 3 {
		t.Fatalf("tools/call requests = %d, want 3", n)
	}
	if n := gateway.requests.Load(); n != 5 {
		t.Fatalf("total requests = %d, want 5 (initialize, initialized, three calls)", n)
	}
}

func TestCallSurfacesHTTPErrorWithoutKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	client := New(server.URL, testKey, []string{"json-tool"})
	_, err := client.Call(context.Background(), "json-tool", nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("Call error = %v, want HTTP 403", err)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatal("error message leaks the API key")
	}
}
