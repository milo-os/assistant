package config

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

// load supplies the control-plane endpoint every deployment needs, so
// individual tests only set what they are actually about.
func load(t *testing.T, env map[string]string) (*Config, error) {
	t.Helper()
	full := map[string]string{
		"AUTHN_TOKENREVIEW_API_URL": "https://control-plane.test",
		"AUTHZ_SAR_API_URL":         "https://control-plane.test",
	}
	for k, v := range env {
		full[k] = v
	}
	return Load(MapGetenv(full))
}

// loadRaw loads exactly the given env, for the tests that assert what the
// loader demands when nothing is supplied.
func loadRaw(t *testing.T, env map[string]string) (*Config, error) {
	t.Helper()
	return Load(MapGetenv(env))
}

func TestLoad_Defaults(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Port != DefaultPort {
		t.Errorf("port = %d, want %d", cfg.Port, DefaultPort)
	}
	if cfg.Host != "0.0.0.0" {
		t.Errorf("host = %q", cfg.Host)
	}
	if cfg.PublicBaseURL != "http://localhost:7820" {
		t.Errorf("publicBaseURL = %q", cfg.PublicBaseURL)
	}
	if cfg.Model.Mode != ModelModeMock {
		t.Errorf("model mode = %q, want mock (no anthropic key)", cfg.Model.Mode)
	}
	if cfg.Model.AnthropicModel != DefaultAnthropicModel {
		t.Errorf("anthropic model = %q", cfg.Model.AnthropicModel)
	}
}

func TestLoad_PublicBaseURLTrimsTrailingSlash(t *testing.T) {
	cfg, err := load(t, map[string]string{"PUBLIC_BASE_URL": "http://svc.test/"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublicBaseURL != "http://svc.test" {
		t.Errorf("publicBaseURL = %q", cfg.PublicBaseURL)
	}
}

func TestLoad_ModelModeDefaultsToAnthropicWhenKeyPresent(t *testing.T) {
	cfg, err := load(t, map[string]string{"ANTHROPIC_API_KEY": "sk-x"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Mode != ModelModeAnthropic {
		t.Errorf("model mode = %q, want anthropic", cfg.Model.Mode)
	}
}

func TestLoad_ExplicitModelModeWins(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"ANTHROPIC_API_KEY": "sk-x", "MODEL_MODE": "mock",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Mode != ModelModeMock {
		t.Errorf("explicit MODEL_MODE=mock should win, got %q", cfg.Model.Mode)
	}
}

func TestLoad_CapabilityDocsFixtureRename(t *testing.T) {
	cfg, err := load(t, map[string]string{"CAPABILITY_DOCS_FIXTURE": "/tmp/caps.json"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CapabilityDocsFixture != "/tmp/caps.json" {
		t.Errorf("capability docs fixture = %q", cfg.CapabilityDocsFixture)
	}
}

func TestLoad_CapabilityProviderURL(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"CAPABILITY_PROVIDER_URL": "http://capability-adapter/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CapabilityProviderURL != "http://capability-adapter" {
		t.Errorf("capability provider url = %q (trailing slash not trimmed?)", cfg.CapabilityProviderURL)
	}
	if cfg.CapabilityDocsFixture != "" {
		t.Errorf("fixture should be empty, got %q", cfg.CapabilityDocsFixture)
	}
}

func TestLoad_PersonaPromptFile(t *testing.T) {
	cfg, err := load(t, map[string]string{"PERSONA_PROMPT_FILE": "/config/persona.md"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PersonaPromptFile != "/config/persona.md" {
		t.Errorf("persona prompt file = %q", cfg.PersonaPromptFile)
	}
}

func TestLoad_PersonaPromptFileDefaultsEmpty(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PersonaPromptFile != "" {
		t.Errorf("persona prompt file = %q, want empty", cfg.PersonaPromptFile)
	}
}

// Both companions set with no explicit mode is still refused — and the error
// now names CAPABILITY_SOURCE, because declaring the mode is the fix.
func TestLoad_CapabilitySourcesAmbiguousWithoutMode(t *testing.T) {
	_, err := load(t, map[string]string{
		"CAPABILITY_DOCS_FIXTURE": "/tmp/caps.json",
		"CAPABILITY_PROVIDER_URL": "http://capability-adapter",
	})
	var cfgErr *Error
	if !errors.As(err, &cfgErr) {
		t.Fatalf("want *config.Error, got %v", err)
	}
	if !hasField(cfgErr, "CAPABILITY_SOURCE") {
		t.Fatalf("expected a CAPABILITY_SOURCE error, got %+v", cfgErr.Errors)
	}
}

func hasField(e *Error, field string) bool {
	for _, fe := range e.Errors {
		if fe.Field == field {
			return true
		}
	}
	return false
}

func TestLoad_CapabilitySourceExplicitModes(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want CapabilitySourceMode
	}{
		{"fixture", map[string]string{"CAPABILITY_SOURCE": "fixture", "CAPABILITY_DOCS_FIXTURE": "/tmp/caps.json"}, CapabilitySourceFixture},
		{"http", map[string]string{"CAPABILITY_SOURCE": "http", "CAPABILITY_PROVIDER_URL": "http://adapter"}, CapabilitySourceHTTP},
		// crd takes no companion: it reads the control plane AUTHZ_SAR_* names.
		{"crd", map[string]string{"CAPABILITY_SOURCE": "crd"}, CapabilitySourceCRD},
		{"unset", nil, CapabilitySourceNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := load(t, tc.env)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.CapabilitySource != tc.want {
				t.Errorf("capability source = %q, want %q", cfg.CapabilitySource, tc.want)
			}
			if len(cfg.Warnings) != 0 {
				t.Errorf("explicit configuration should warn about nothing, got %v", cfg.Warnings)
			}
		})
	}
}

func TestLoad_CapabilitySourceUnknownValue(t *testing.T) {
	_, err := load(t, map[string]string{"CAPABILITY_SOURCE": "informer"})
	var cfgErr *Error
	if !errors.As(err, &cfgErr) || !hasField(cfgErr, "CAPABILITY_SOURCE") {
		t.Fatalf("want a CAPABILITY_SOURCE enum error, got %v", err)
	}
}

// Per-mode validation: the companion a mode needs, and none it does not.
func TestLoad_CapabilitySourcePerModeValidation(t *testing.T) {
	cases := []struct {
		name  string
		env   map[string]string
		field string
	}{
		{"fixture without path", map[string]string{"CAPABILITY_SOURCE": "fixture"}, "CAPABILITY_DOCS_FIXTURE"},
		{"http without url", map[string]string{"CAPABILITY_SOURCE": "http"}, "CAPABILITY_PROVIDER_URL"},
		{"fixture with provider url", map[string]string{"CAPABILITY_SOURCE": "fixture", "CAPABILITY_DOCS_FIXTURE": "/x", "CAPABILITY_PROVIDER_URL": "http://a"}, "CAPABILITY_PROVIDER_URL"},
		{"http with fixture", map[string]string{"CAPABILITY_SOURCE": "http", "CAPABILITY_PROVIDER_URL": "http://a", "CAPABILITY_DOCS_FIXTURE": "/x"}, "CAPABILITY_DOCS_FIXTURE"},
		{"crd with fixture", map[string]string{"CAPABILITY_SOURCE": "crd", "CAPABILITY_DOCS_FIXTURE": "/x"}, "CAPABILITY_DOCS_FIXTURE"},
		{"crd with provider url", map[string]string{"CAPABILITY_SOURCE": "crd", "CAPABILITY_PROVIDER_URL": "http://a"}, "CAPABILITY_PROVIDER_URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(t, tc.env)
			var cfgErr *Error
			if !errors.As(err, &cfgErr) || !hasField(cfgErr, tc.field) {
				t.Fatalf("want a %s error, got %v", tc.field, err)
			}
		})
	}
}

// The one-release shim: existing overlays that only set a companion variable
// keep working, and say so.
func TestLoad_CapabilitySourceInferenceShim(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want CapabilitySourceMode
	}{
		{"fixture", map[string]string{"CAPABILITY_DOCS_FIXTURE": "/tmp/caps.json"}, CapabilitySourceFixture},
		{"http", map[string]string{"CAPABILITY_PROVIDER_URL": "http://adapter"}, CapabilitySourceHTTP},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := load(t, tc.env)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.CapabilitySource != tc.want {
				t.Errorf("inferred source = %q, want %q", cfg.CapabilitySource, tc.want)
			}
			if len(cfg.Warnings) == 0 {
				t.Error("inference must warn — a shim nobody is told about is a shim nobody removes")
			}
		})
	}
}

func TestLoad_CapabilityMCPEndpointHosts(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"CAPABILITY_MCP_ENDPOINT_HOSTS": " gateway.svc.cluster.local , ,mcp.datum.test ",
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := []string{"gateway.svc.cluster.local", "mcp.datum.test"}
	if len(cfg.CapabilityMCPEndpointHosts) != len(want) {
		t.Fatalf("hosts = %v, want %v", cfg.CapabilityMCPEndpointHosts, want)
	}
	for i, h := range want {
		if cfg.CapabilityMCPEndpointHosts[i] != h {
			t.Errorf("hosts[%d] = %q, want %q", i, cfg.CapabilityMCPEndpointHosts[i], h)
		}
	}
}

// Empty means the dial-site check is disabled, which is what keeps the fixture,
// e2e, and dev overlays working unchanged.
func TestLoad_CapabilityMCPEndpointHostsDefaultEmpty(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.CapabilityMCPEndpointHosts) != 0 {
		t.Errorf("hosts = %v, want empty", cfg.CapabilityMCPEndpointHosts)
	}
}

func TestLoad_GatewaySchema(t *testing.T) {
	cases := map[string]GatewaySchema{
		"":          GatewaySchemaOpenAI,
		"openai":    GatewaySchemaOpenAI,
		"anthropic": GatewaySchemaAnthropic,
	}
	for raw, want := range cases {
		cfg, err := load(t, map[string]string{
			"MODEL_MODE": "gateway", "GATEWAY_URL": "https://gw", "GATEWAY_SCHEMA": raw,
		})
		if err != nil {
			t.Fatalf("GATEWAY_SCHEMA=%q: %v", raw, err)
		}
		if cfg.Model.GatewaySchema != want {
			t.Errorf("GATEWAY_SCHEMA=%q: got %q, want %q", raw, cfg.Model.GatewaySchema, want)
		}
	}
}

func TestLoad_GatewayAnthropicPrefix(t *testing.T) {
	base := map[string]string{"MODEL_MODE": "gateway", "GATEWAY_URL": "https://gw", "GATEWAY_SCHEMA": "anthropic"}
	for raw, want := range map[string]string{"": "/anthropic", "/": "/", "/claude": "/claude"} {
		base["GATEWAY_ANTHROPIC_PREFIX"] = raw
		cfg, err := load(t, base)
		if err != nil {
			t.Fatalf("GATEWAY_ANTHROPIC_PREFIX=%q: %v", raw, err)
		}
		if got := cfg.Model.GatewayAnthropicPrefix; got != want {
			t.Errorf("GATEWAY_ANTHROPIC_PREFIX=%q: got %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{"anthropic", "https://gw/anthropic", "/a?b", "/a#b"} {
		base["GATEWAY_ANTHROPIC_PREFIX"] = raw
		if _, err := load(t, base); !hasFieldError(t, err, "GATEWAY_ANTHROPIC_PREFIX") {
			t.Errorf("GATEWAY_ANTHROPIC_PREFIX=%q must be refused, got %v", raw, err)
		}
	}
	base["GATEWAY_ANTHROPIC_PREFIX"], base["GATEWAY_SCHEMA"] = "/anthropic", "openai"
	if _, err := load(t, base); !hasFieldError(t, err, "GATEWAY_ANTHROPIC_PREFIX") {
		t.Errorf("the prefix without GATEWAY_SCHEMA=anthropic must be refused, got %v", err)
	}
}

func TestLoad_GatewaySchemaOutsideGatewayModeIsAnError(t *testing.T) {
	_, err := load(t, map[string]string{"MODEL_MODE": "mock", "GATEWAY_SCHEMA": "anthropic"})
	if !hasFieldError(t, err, "GATEWAY_SCHEMA") {
		t.Fatalf("GATEWAY_SCHEMA without MODEL_MODE=gateway must be refused, got %v", err)
	}
}

func TestLoad_Errors(t *testing.T) {
	cases := map[string]map[string]string{
		"anthropic mode requires key": {"MODEL_MODE": "anthropic"},
		"gateway mode requires url":   {"MODEL_MODE": "gateway"},
		"invalid model mode":          {"MODEL_MODE": "bogus"},
		"invalid gateway schema":      {"MODEL_MODE": "gateway", "GATEWAY_URL": "https://gw", "GATEWAY_SCHEMA": "bedrock"},
		"invalid port":                {"PORT": "99999"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, env)
			var cfgErr *Error
			if !errors.As(err, &cfgErr) {
				t.Fatalf("want *config.Error, got %v", err)
			}
			if len(cfgErr.Errors) == 0 {
				t.Error("expected at least one field error")
			}
		})
	}
}

// ── production-posture invariants (G) ──────────────────────────

// hasFieldError reports whether err is a *config.Error carrying a FieldError for
// field.
func hasFieldError(t *testing.T, err error, field string) bool {
	t.Helper()
	var cfgErr *Error
	if !errors.As(err, &cfgErr) {
		t.Fatalf("want *config.Error, got %v", err)
	}
	for _, fe := range cfgErr.Errors {
		if fe.Field == field {
			return true
		}
	}
	return false
}

func TestLoad_RefusesPlaintextGateway(t *testing.T) {
	// Any http gateway carries credentials (caller identity to the gateway's
	// MCP route, and the service's own gateway token), so none of these may
	// boot without the explicit escape hatch — internal or not.
	for _, gw := range []string{
		"http://gateway.public.example.com/v1",
		"http://patch-ai-gateway.envoy-gateway-system.svc.cluster.local:80/v1",
		"http://localhost:1975/v1",
	} {
		_, err := load(t, map[string]string{
			"MODEL_MODE": "gateway", "GATEWAY_URL": gw,
		})
		if !hasFieldError(t, err, "GATEWAY_URL") {
			t.Fatalf("plaintext gateway %q must be refused, got %v", gw, err)
		}
	}
}

func TestLoad_AllowsPlaintextGatewayOnlyWithTheEscapeHatch(t *testing.T) {
	const gw = "http://localhost:1975/v1"
	cfg, err := load(t, map[string]string{
		"MODEL_MODE": "gateway", "GATEWAY_URL": gw,
		"ALLOW_INSECURE_CREDENTIAL_FORWARDING": "true",
	})
	if err != nil {
		t.Fatalf("escape hatch must allow the dev gateway: %v", err)
	}
	if cfg.Model.GatewayURL != gw {
		t.Errorf("gateway url = %q", cfg.Model.GatewayURL)
	}
	if !cfg.AllowInsecureCredentialForwarding {
		t.Error("escape hatch should be recorded on the config")
	}
}

func TestLoad_RefusesPlaintextCredentialEndpoints(t *testing.T) {
	cases := []struct {
		name  string
		field string
		env   map[string]string
	}{
		{"platform api", "PLATFORM_API_URL", map[string]string{"PLATFORM_API_URL": "http://platform.test"}},
		{"token review", "AUTHN_TOKENREVIEW_API_URL", map[string]string{"AUTHN_TOKENREVIEW_API_URL": "http://control-plane.test"}},
		{"subject access review", "AUTHZ_SAR_API_URL", map[string]string{"AUTHZ_SAR_API_URL": "http://control-plane.test"}},
		{"usage with api key", "USAGE_GATEWAY_URL", map[string]string{
			"USAGE_GATEWAY_URL": "http://collector.test", "USAGE_GATEWAY_API_KEY": "secret",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(t, tc.env)
			if err == nil {
				t.Fatal("plaintext credential endpoint must be refused")
			}
			var cfgErr *Error
			if !errors.As(err, &cfgErr) {
				t.Fatalf("want *config.Error, got %v", err)
			}
			if len(cfgErr.Errors) == 0 {
				t.Fatal("expected a field error naming the variable")
			}
			if !hasFieldError(t, err, tc.field) {
				t.Fatalf("error should name %s: %v", tc.field, err)
			}
		})
	}
}

// A keyless collector over http is not a credential and must keep working (dev
// points it at a plaintext in-cluster sink).
func TestLoad_AllowsPlaintextUsageCollectorWithoutAPIKey(t *testing.T) {
	cfg, err := load(t, map[string]string{"USAGE_GATEWAY_URL": "http://sink.test"})
	if err != nil {
		t.Fatalf("keyless http collector must boot: %v", err)
	}
	if cfg.Usage.GatewayURL != "http://sink.test" {
		t.Errorf("usage gateway = %q", cfg.Usage.GatewayURL)
	}
}

func TestLoad_AllowInsecureDefaultsOffAndWarnsWhenOn(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AllowInsecureCredentialForwarding {
		t.Error("escape hatch must default off")
	}

	cfg, err = load(t, map[string]string{"ALLOW_INSECURE_CREDENTIAL_FORWARDING": "true"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "ALLOW_INSECURE_CREDENTIAL_FORWARDING") {
			found = true
		}
	}
	if !found {
		t.Fatalf("startup warning missing; warnings=%v", cfg.Warnings)
	}
}

// ── control-plane endpoints ────────────────────────────────────

// In-cluster, a pod needs to configure nothing: both endpoints derive from the
// service env the kubelet injects.
func TestLoad_DerivesInClusterEndpoints(t *testing.T) {
	cfg, err := loadRaw(t, map[string]string{
		"KUBERNETES_SERVICE_HOST": "10.96.0.1", "KUBERNETES_SERVICE_PORT": "443",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.SARAPIURL != "https://10.96.0.1:443" {
		t.Errorf("SAR api url = %q, want derived https endpoint", cfg.Auth.SARAPIURL)
	}
	if cfg.Auth.TokenReviewAPIURL != "https://10.96.0.1:443" {
		t.Errorf("TokenReview api url = %q, want derived https endpoint", cfg.Auth.TokenReviewAPIURL)
	}
	if cfg.Auth.SARTokenPath != defaultSARTokenPath {
		t.Errorf("SAR token path = %q", cfg.Auth.SARTokenPath)
	}
}

// With no explicit endpoint and no in-cluster env there is nothing to fall back
// to — the service cannot decide identity or access, so it must refuse to boot
// rather than start in a state where every request is undecidable.
func TestLoad_RequiresControlPlaneEndpoint(t *testing.T) {
	_, err := loadRaw(t, map[string]string{})
	if !hasFieldError(t, err, "AUTHZ_SAR_API_URL") {
		t.Errorf("missing SAR endpoint must be refused, got %v", err)
	}
	if !hasFieldError(t, err, "AUTHN_TOKENREVIEW_API_URL") {
		t.Errorf("missing TokenReview endpoint must be refused, got %v", err)
	}
}

func TestLoad_ExplicitSAREndpoint(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"AUTHZ_SAR_API_URL": "https://kubernetes.default.svc/",
		"AUTHZ_SAR_VERB":    "get",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.SARAPIURL != "https://kubernetes.default.svc" {
		t.Errorf("SAR api url = %q (trailing slash not trimmed?)", cfg.Auth.SARAPIURL)
	}
	if cfg.Auth.SARVerb != "get" {
		t.Errorf("SAR verb = %q", cfg.Auth.SARVerb)
	}
}

func TestLoad_CapabilityIdentityForwardHosts(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"CAPABILITY_IDENTITY_FORWARD_HOSTS": " gateway.svc.cluster.local , ,mcp.datum.test ",
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := []string{"gateway.svc.cluster.local", "mcp.datum.test"}
	if len(cfg.CapabilityIdentityForwardHosts) != len(want) {
		t.Fatalf("hosts = %v, want %v", cfg.CapabilityIdentityForwardHosts, want)
	}
	for i, h := range want {
		if cfg.CapabilityIdentityForwardHosts[i] != h {
			t.Errorf("hosts[%d] = %q, want %q", i, cfg.CapabilityIdentityForwardHosts[i], h)
		}
	}
}

// Unset forwards the caller's credential to nobody — the safe default for a
// list that decides who may receive it.
func TestLoad_CapabilityIdentityForwardHostsDefaultEmpty(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.CapabilityIdentityForwardHosts) != 0 {
		t.Fatalf("hosts = %v, want none", cfg.CapabilityIdentityForwardHosts)
	}
}

// ── platform API (the base tools' read/write path) ─────────────

// The platform that decides whether a caller may act on a project is the same
// one that serves that project's resources, so a deployment that named one has
// already named the other and configures nothing extra.
func TestLoad_PlatformAPIDefaultsToTheAuthorizationEndpoint(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PlatformAPIURL != cfg.Auth.SARAPIURL {
		t.Errorf("platform api url = %q, want the SAR endpoint %q", cfg.PlatformAPIURL, cfg.Auth.SARAPIURL)
	}
}

func TestLoad_PlatformAPICanBeNamedSeparately(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PLATFORM_API_URL": "https://api.datum.test/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PlatformAPIURL != "https://api.datum.test" {
		t.Errorf("platform api url = %q, want the trailing slash trimmed", cfg.PlatformAPIURL)
	}
}

// The key lets a plan survive a restart and be applied by another replica.
// Unset is a supported, warned-about posture, not a boot failure.
func TestLoad_PlanTokenKeyIsOptional(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PlanTokenKey != "" {
		t.Errorf("plan token key = %q, want empty by default", cfg.PlanTokenKey)
	}

	cfg, err = load(t, map[string]string{"PLAN_TOKEN_KEY": "  a-configured-secret-that-is-long  "})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PlanTokenKey != "a-configured-secret-that-is-long" {
		t.Errorf("plan token key = %q, want it trimmed", cfg.PlanTokenKey)
	}
}

func TestLoad_AssistantExecKeyIsSeparateAndOptional(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AssistantExecKey != "" {
		t.Fatal("exec key must be absent by default")
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("e", 32)))
	cfg, err = load(t, map[string]string{"PLAN_TOKEN_KEY": "resource-plan-secret", "ASSISTANT_EXEC_KEY": "  " + encoded + "  "})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PlanTokenKey != "resource-plan-secret" || cfg.AssistantExecKey != encoded {
		t.Fatalf("keys crossed or untrimmed: plan=%q exec=%q", cfg.PlanTokenKey, cfg.AssistantExecKey)
	}
}

func TestLoad_ChatRateLimitDefaults(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChatRateLimit.Limit != DefaultChatRateLimit || cfg.ChatRateLimit.Window != DefaultChatRateLimitWindow {
		t.Errorf("chat rate limit = %+v, want %d per %v", cfg.ChatRateLimit, DefaultChatRateLimit, DefaultChatRateLimitWindow)
	}
}

func TestLoad_ChatRateLimitOverrides(t *testing.T) {
	cfg, err := load(t, map[string]string{"CHAT_RATE_LIMIT": "20", "CHAT_RATE_LIMIT_WINDOW": "5m"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChatRateLimit.Limit != 20 || cfg.ChatRateLimit.Window != 5*time.Minute {
		t.Errorf("chat rate limit = %+v, want 20 per 5m", cfg.ChatRateLimit)
	}

	cfg, err = load(t, map[string]string{"CHAT_RATE_LIMIT": "0"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChatRateLimit.Limit != 0 {
		t.Errorf("limit = %d, want 0 (disabled)", cfg.ChatRateLimit.Limit)
	}
}

func TestLoad_ChatRateLimitInvalid(t *testing.T) {
	cases := map[string]map[string]string{
		"CHAT_RATE_LIMIT":        {"CHAT_RATE_LIMIT": "-1"},
		"CHAT_RATE_LIMIT_WINDOW": {"CHAT_RATE_LIMIT_WINDOW": "500ms"},
	}
	for field, env := range cases {
		t.Run(field, func(t *testing.T) {
			_, err := load(t, env)
			if !hasFieldError(t, err, field) {
				t.Errorf("no field error for %s: %v", field, err)
			}
		})
	}
	_, err := load(t, map[string]string{"CHAT_RATE_LIMIT": "lots"})
	if !hasFieldError(t, err, "CHAT_RATE_LIMIT") {
		t.Errorf("a non-number limit was accepted: %v", err)
	}
}
