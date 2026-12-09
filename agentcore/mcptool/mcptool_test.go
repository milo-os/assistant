package mcptool

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newTestServer builds an in-process MCP server exposing two tools over a
// stateless Streamable HTTP handler, and returns its URL.
func newTestServer(t *testing.T, calls *[]string) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "fake-streamco", Version: "1.0.0"}, nil)

	server.AddTool(
		&mcp.Tool{
			Name:        "streams_list",
			Description: "List streams",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `["s-1"]`}}}, nil
		},
	)
	server.AddTool(
		&mcp.Tool{
			Name:        "pipeline_diagnose",
			Description: "Diagnose a pipeline",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"id": map[string]any{"type": "string"}},
				"required":   []any{"id"},
			},
		},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params.Arguments, &args)
			*calls = append(*calls, args.ID)
			out, _ := json.Marshal(map[string]any{"id": args.ID, "findings": []string{"CONSUMER_LAG"}})
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil
		},
	)

	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestSessionListsAndCallsTools(t *testing.T) {
	var calls []string
	url := newTestServer(t, &calls)

	sess, err := Connect(context.Background(), Options{Endpoint: url})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer sess.Close()

	tools, err := sess.Tools(context.Background())
	if err != nil {
		t.Fatalf("tools: %v", err)
	}

	var names []string
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != "pipeline_diagnose" || names[1] != "streams_list" {
		t.Fatalf("tool names = %v", names)
	}

	diagnose := tools["pipeline_diagnose"]
	def := diagnose.Definition()
	if def.Name != "pipeline_diagnose" || def.Description != "Diagnose a pipeline" {
		t.Fatalf("definition = %+v", def)
	}
	if len(def.InputSchema) == 0 {
		t.Fatal("input schema not preserved")
	}

	out, err := diagnose.Execute(context.Background(), json.RawMessage(`{"id":"p-1"}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var result struct {
		ID       string   `json:"id"`
		Findings []string `json:"findings"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("result not json: %q (%v)", out, err)
	}
	if result.ID != "p-1" || len(result.Findings) != 1 || result.Findings[0] != "CONSUMER_LAG" {
		t.Fatalf("result = %+v", result)
	}
	// The un-namespaced tool name and args reached the wire.
	if len(calls) != 1 || calls[0] != "p-1" {
		t.Fatalf("server calls = %v", calls)
	}
}

// The server sees who is calling twice: in the HTTP User-Agent on every
// request, and in the clientInfo of the MCP initialize.
func TestConnectIdentifiesTheClient(t *testing.T) {
	var (
		mu         sync.Mutex
		userAgents = map[string]bool{}
		clientInfo *mcp.Implementation
	)
	server := mcp.NewServer(&mcp.Implementation{Name: "fake-streamco", Version: "1.0.0"}, &mcp.ServerOptions{
		InitializedHandler: func(_ context.Context, req *mcp.InitializedRequest) {
			mu.Lock()
			defer mu.Unlock()
			clientInfo = req.Session.InitializeParams().ClientInfo
		},
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		userAgents[r.Header.Get("User-Agent")] = true
		mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	const userAgent = "datum-assistant/v1.2.3 (linux/amd64)"
	sess, err := Connect(context.Background(), Options{
		Endpoint:      srv.URL,
		ClientVersion: "v1.2.3",
		UserAgent:     userAgent,
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := sess.Tools(context.Background()); err != nil {
		t.Fatalf("tools: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(userAgents) != 1 || !userAgents[userAgent] {
		t.Fatalf("User-Agents seen = %v, want only %q", userAgents, userAgent)
	}
	if clientInfo == nil || clientInfo.Name != "datum-assistant" || clientInfo.Version != "v1.2.3" {
		t.Fatalf("clientInfo = %+v, want datum-assistant v1.2.3", clientInfo)
	}
}

// The last mile: even a redirect that downgrades to http must not receive the
// session's credential headers unless the dev escape hatch is on.
func TestHeaderRoundTripperRefusesPlaintext(t *testing.T) {
	called := false
	rt := &headerRoundTripper{
		next:    roundTripFunc(func(*http.Request) (*http.Response, error) { called = true; return nil, nil }),
		host:    "gateway.example",
		headers: map[string]string{"Authorization": "Bearer secret"},
	}

	req := httptest.NewRequest(http.MethodPost, "http://gateway.example/mcp", nil)
	if _, err := rt.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("plaintext request should be refused, got %v", err)
	}
	if called {
		t.Fatal("refused request reached the transport")
	}

	req = httptest.NewRequest(http.MethodPost, "https://gateway.example/mcp", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("https request should be allowed: %v", err)
	}
	if !called {
		t.Fatal("https request did not reach the transport")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
