package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/config"
)

// sentRequest streams one fixed request through the model cfg resolves to and
// returns the path and body that reached the server. point aims cfg at it.
func sentRequest(t *testing.T, cfg config.ModelConfig, point func(*config.ModelConfig, string)) (path, body string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.URL.Path, string(b)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	point(&cfg, srv.URL)

	m, err := ResolveModel(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := m.Stream(context.Background(), agentcore.Request{
		System: "sys",
		Tools: []agentcore.ToolDefinition{
			{Name: "lookup", Description: "Look up", InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"$ref":"#/$defs/id"}},"$defs":{"id":{"type":"string"}}}`)},
		},
		Messages:        []agentcore.Message{agentcore.UserMessage("hi")},
		MaxOutputTokens: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := s.Recv(); err != nil {
			break
		}
	}
	_ = s.Close()
	return path, body
}

// Without GATEWAY_SCHEMA the bytes sent must not change, in either mode that
// calls a real model. These bodies were recorded before the setting existed.
func TestResolveModel_UnsetSchemaSendsTheSameRequest(t *testing.T) {
	path, body := sentRequest(t, config.ModelConfig{Mode: config.ModelModeGateway, GatewayModel: "gw-model"},
		func(cfg *config.ModelConfig, url string) { cfg.GatewayURL = url + "/v1" })
	if path != "/v1/chat/completions" {
		t.Errorf("gateway path = %q", path)
	}
	if want := `{"messages":[{"content":"sys","role":"system"},{"content":"hi","role":"user"}],"model":"gw-model","max_tokens":4096,"stream_options":{"include_usage":true},"tools":[{"function":{"name":"lookup","description":"Look up","parameters":{"$defs":{"id":{"type":"string"}},"properties":{"id":{"$ref":"#/$defs/id"}},"type":"object"}},"type":"function"}],"stream":true}`; body != want {
		t.Errorf("gateway body changed:\n got %s\nwant %s", body, want)
	}

	path, body = sentRequest(t, config.ModelConfig{Mode: config.ModelModeAnthropic, AnthropicModel: "claude-x", AnthropicAPIKey: "sk"},
		func(_ *config.ModelConfig, url string) { t.Setenv("ANTHROPIC_BASE_URL", url) })
	if path != "/v1/messages" {
		t.Errorf("anthropic path = %q", path)
	}
	if want := `{"max_tokens":4096,"messages":[{"content":[{"text":"hi","type":"text"}],"role":"user"}],"model":"claude-x","system":[{"text":"sys","type":"text"}],"tools":[{"input_schema":{"properties":{"id":{"$ref":"#/$defs/id"}},"type":"object"},"name":"lookup","description":"Look up"}],"stream":true}`; body != want {
		t.Errorf("anthropic body changed:\n got %s\nwant %s", body, want)
	}
}

func TestResolveModel_AnthropicSchemaSendsAWholeCacheableRequest(t *testing.T) {
	path, body := sentRequest(t, config.ModelConfig{
		Mode: config.ModelModeGateway, GatewaySchema: config.GatewaySchemaAnthropic, GatewayModel: "claude-x",
	}, func(cfg *config.ModelConfig, url string) { cfg.GatewayURL = url + "/v1" })
	if path != "/v1/messages" {
		t.Errorf("path = %q", path)
	}
	want := `{"max_tokens":4096,"messages":[{"content":[{"text":"hi","cache_control":{"type":"ephemeral"},"type":"text"}],"role":"user"}],"model":"claude-x","system":[{"text":"sys","cache_control":{"type":"ephemeral"},"type":"text"}],"tools":[{"input_schema":{"properties":{"id":{"$ref":"#/$defs/id"}},"type":"object","$defs":{"id":{"type":"string"}}},"name":"lookup","description":"Look up","cache_control":{"type":"ephemeral"}}],"stream":true}`
	var got, wanted any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wanted); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, wanted) {
		t.Errorf("body:\n got %s\nwant %s", body, want)
	}
}
