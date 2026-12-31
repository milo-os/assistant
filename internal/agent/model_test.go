package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/agentcore/mockmodel"
	"github.com/milo-os/assistant/internal/config"
)

func TestResolveModel_Mock(t *testing.T) {
	m, err := ResolveModel(config.ModelConfig{Mode: config.ModelModeMock}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.ModelID() != mockmodel.ModelID {
		t.Fatalf("mock model id = %q", m.ModelID())
	}
}

func TestResolveModel_Anthropic(t *testing.T) {
	m, err := ResolveModel(config.ModelConfig{Mode: config.ModelModeAnthropic, AnthropicModel: "claude-x", AnthropicAPIKey: "sk"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.ModelID() != "claude-x" {
		t.Fatalf("anthropic model id = %q", m.ModelID())
	}
}

func TestResolveModel_Gateway(t *testing.T) {
	m, err := ResolveModel(config.ModelConfig{Mode: config.ModelModeGateway, GatewayModel: "patch-stub-v1", GatewayURL: "https://gw"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.ModelID() != "patch-stub-v1" {
		t.Fatalf("gateway model id = %q", m.ModelID())
	}
}

// The gateway serves Anthropic's API under a prefix of its own and answers 404
// elsewhere. GATEWAY_URL ends in /v1 for the OpenAI client, so that part has to
// go before the prefix is added.
func TestAnthropicGatewayURL(t *testing.T) {
	for _, tc := range []struct{ url, prefix, want string }{
		{"/v1", "", "/anthropic/v1/messages"},
		{"/v1/", "", "/anthropic/v1/messages"},
		{"", "", "/anthropic/v1/messages"},
		{"/v1", "/", "/v1/messages"},
		{"/v1", "/claude/", "/claude/v1/messages"},
		{"/ai/v1", "", "/ai/anthropic/v1/messages"},
	} {
		path, _ := sentRequest(t, config.ModelConfig{}, func(cfg *config.ModelConfig, url string) {
			loaded, err := config.Load(config.MapGetenv(map[string]string{
				"AUTHN_TOKENREVIEW_API_URL": "https://control-plane.test", "AUTHZ_SAR_API_URL": "https://control-plane.test",
				"MODEL_MODE": "gateway", "GATEWAY_SCHEMA": "anthropic", "GATEWAY_MODEL": "claude-x",
				"GATEWAY_URL": url + tc.url, "GATEWAY_ANTHROPIC_PREFIX": tc.prefix,
				"ALLOW_INSECURE_CREDENTIAL_FORWARDING": "true",
			}))
			if err != nil {
				t.Fatal(err)
			}
			*cfg = loaded.Model
		})
		if path != tc.want {
			t.Errorf("GATEWAY_URL=https://gw%s GATEWAY_ANTHROPIC_PREFIX=%q sent to %q, want %q", tc.url, tc.prefix, path, tc.want)
		}
	}
}

func TestResolveModel_GatewayAnthropicSchema(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("workload-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotPath, gotAuth, gotAPIKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotAPIKey = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("x-api-key")
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	m, err := ResolveModel(config.ModelConfig{
		Mode:          config.ModelModeGateway,
		GatewaySchema: config.GatewaySchemaAnthropic,
		GatewayModel:  "claude-sonnet-5",
		GatewayURL:    srv.URL + "/v1/",

		GatewayAnthropicPrefix: config.DefaultGatewayAnthropicPrefix,
		GatewayTokenFile:       tokenPath,
		// The test server is plaintext.
		AllowInsecureCredentialForwarding: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.ModelID() != "claude-sonnet-5" {
		t.Fatalf("gateway model id = %q", m.ModelID())
	}

	s, err := m.Stream(context.Background(), agentcore.Request{Messages: []agentcore.Message{agentcore.UserMessage("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := s.Recv(); err != nil {
			break
		}
	}
	_ = s.Close()

	if gotPath != "/anthropic/v1/messages" {
		t.Errorf("path = %q, want /anthropic/v1/messages", gotPath)
	}
	if gotAuth != "Bearer workload-token" {
		t.Errorf("Authorization = %q, want the workload token", gotAuth)
	}
	if gotAPIKey != "" {
		t.Errorf("no model credential may be sent, got x-api-key=%q", gotAPIKey)
	}
}
