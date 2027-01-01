package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/config"
)

// aigwConfig is the least configuration that routes claude-* to an
// Anthropic-schema backend with a gateway-held key. It leaves the endpoint
// prefixes alone, so the gateway serves its default paths. Without the
// headerMutation the gateway passes the caller's own token on to Anthropic.
const aigwConfig = `apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata: {name: aigw-run}
spec: {controllerName: gateway.envoyproxy.io/gatewayclass-controller}
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: aigw-run, namespace: default}
spec:
  gatewayClassName: aigw-run
  listeners: [{name: http, protocol: HTTP, port: %d}]
---
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: AIGatewayRoute
metadata: {name: aigw-run, namespace: default}
spec:
  parentRefs: [{name: aigw-run, kind: Gateway, group: gateway.networking.k8s.io}]
  rules:
    - matches: [{headers: [{type: RegularExpression, name: x-ai-eg-model, value: "claude-.*"}]}]
      backendRefs: [{name: anthropic}]
---
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: AIServiceBackend
metadata: {name: anthropic, namespace: default}
spec:
  schema: {name: Anthropic}
  headerMutation: {remove: [authorization]}
  backendRef: {name: anthropic, kind: Backend, group: gateway.envoyproxy.io}
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata: {name: anthropic, namespace: default}
spec:
  endpoints: [{ip: {address: 127.0.0.1, port: %d}}]
---
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: BackendSecurityPolicy
metadata: {name: anthropic, namespace: default}
spec:
  targetRefs: [{group: aigateway.envoyproxy.io, kind: AIServiceBackend, name: anthropic}]
  type: AnthropicAPIKey
  anthropicAPIKey: {secretRef: {name: anthropic}}
---
apiVersion: v1
kind: Secret
metadata: {name: anthropic, namespace: default}
type: Opaque
stringData: {apiKey: key-held-by-the-gateway}
`

const upstreamSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5","content":[],"stop_reason":null,"usage":{"input_tokens":7,"cache_read_input_tokens":20,"cache_creation_input_tokens":15,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`

// TestAIGateway runs the documented GATEWAY_SCHEMA=anthropic settings against a
// real Envoy AI Gateway with a stand-in for Anthropic behind it. AIGW_BIN names
// the gateway's standalone binary and AIGW_DATA_HOME the directory holding its
// Envoy; .github/scripts/install-aigw.sh fetches both.
//
// The standalone gateway takes its endpoint prefixes from the same code as the
// one a cluster runs, but not from the Helm chart, so this does not prove how
// any particular cluster is configured. It has no TLS and checks no token.
func TestAIGateway(t *testing.T) {
	bin := os.Getenv("AIGW_BIN")
	if bin == "" {
		if os.Getenv("AIGW_REQUIRED") != "" {
			t.Fatal("AIGW_BIN not set but AIGW_REQUIRED is: the workflow must install the gateway")
		}
		t.Skip("AIGW_BIN not set — skipping the real-gateway test")
	}

	var (
		mu       sync.Mutex
		requests []*http.Request
		bodies   []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests, bodies = append(requests, r), append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, upstreamSSE)
	}))
	defer upstream.Close()

	gateway := startAIGateway(t, bin, upstream.Listener.Addr().(*net.TCPAddr).Port)

	t.Run("documented settings reach Anthropic", func(t *testing.T) {
		text, used, err := askThroughGateway(t, gateway, nil)
		if err != nil {
			t.Fatalf("turn failed: %v", err)
		}
		if text != "hello" {
			t.Errorf("text = %q", text)
		}
		if want := (agentcore.Usage{Input: 27, Output: 3, CacheRead: 20, CacheWrite: 15}); used != want {
			t.Errorf("usage = %+v, want %+v", used, want)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != 1 {
			t.Fatalf("Anthropic got %d requests, want 1", len(requests))
		}
		if got := requests[0].URL.Path; got != "/v1/messages" {
			t.Errorf("upstream path = %q", got)
		}
		if got := requests[0].Header.Get("x-api-key"); got != "key-held-by-the-gateway" {
			t.Errorf("x-api-key = %q, want the gateway's", got)
		}
		if got := requests[0].Header.Get("Authorization"); got != "" {
			t.Errorf("Authorization = %q reached Anthropic, want none", got)
		}
		// The tool, the system prompt and the message.
		if got := strings.Count(bodies[0], `"cache_control":{"type":"ephemeral"}`); got != 3 {
			t.Errorf("%d cache marks reached Anthropic, want 3: %s", got, bodies[0])
		}
	})

	t.Run("without the prefix the gateway answers 404", func(t *testing.T) {
		_, _, err := askThroughGateway(t, gateway, map[string]string{"GATEWAY_ANTHROPIC_PREFIX": "/"})
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("err = %v, want a 404", err)
		}
	})
}

// askThroughGateway loads the service's own configuration, as an operator would
// set it, and sends one request with the model it resolves to.
func askThroughGateway(t *testing.T, gateway string, extra map[string]string) (string, agentcore.Usage, error) {
	t.Helper()
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("workload-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"AUTHN_TOKENREVIEW_API_URL": "https://control-plane.test",
		"AUTHZ_SAR_API_URL":         "https://control-plane.test",
		"MODEL_MODE":                "gateway",
		"GATEWAY_URL":               gateway + "/v1",
		"GATEWAY_SCHEMA":            "anthropic",
		"GATEWAY_MODEL":             "claude-sonnet-5",
		"GATEWAY_TOKEN_FILE":        tokenPath,
		// The test gateway is plaintext.
		"ALLOW_INSECURE_CREDENTIAL_FORWARDING": "true",
	}
	for k, v := range extra {
		env[k] = v
	}
	cfg, err := config.Load(config.MapGetenv(env))
	if err != nil {
		t.Fatal(err)
	}
	m, err := ResolveModel(cfg.Model, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := m.Stream(ctx, agentcore.Request{
		System:   "sys",
		Tools:    []agentcore.ToolDefinition{{Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Messages: []agentcore.Message{agentcore.UserMessage("hi")},
	})
	if err != nil {
		return "", agentcore.Usage{}, err
	}
	defer func() { _ = s.Close() }()

	var text strings.Builder
	var used agentcore.Usage
	for {
		part, err := s.Recv()
		if err == io.EOF {
			return text.String(), used, nil
		}
		if err != nil {
			return "", used, err
		}
		switch part.Kind {
		case agentcore.StreamPartTextDelta:
			text.WriteString(part.Text)
		case agentcore.StreamPartStepFinish:
			used = part.Usage
		case agentcore.StreamPartError:
			return "", used, part.Err
		}
	}
}

// startAIGateway runs the gateway in front of 127.0.0.1:upstreamPort until the
// test ends and returns its base URL.
func startAIGateway(t *testing.T, bin string, upstreamPort int) string {
	t.Helper()
	// Not t.TempDir: its long path would overflow a unix socket address.
	dir, err := os.MkdirTemp("", "aigw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	port, admin := freePort(t), freePort(t)
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, fmt.Appendf(nil, aigwConfig, port, upstreamPort), 0o600); err != nil {
		t.Fatal(err)
	}

	// Name the Envoy the install script fetched, or the gateway looks up the
	// newest one online at every start.
	envoys, _ := filepath.Glob(filepath.Join(os.Getenv("AIGW_DATA_HOME"), "envoy-versions", "*", "bin", "envoy"))
	if len(envoys) != 1 {
		t.Fatalf("want one Envoy under AIGW_DATA_HOME, found %v", envoys)
	}
	envoyVersion := filepath.Base(filepath.Dir(filepath.Dir(envoys[0])))
	if err := os.WriteFile(filepath.Join(dir, "envoy-version"), []byte(envoyVersion), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	cmd := exec.Command(bin, "run", cfgPath, "--admin-port", fmt.Sprint(admin))
	// A bare environment: no credential and no kubeconfig reaches the gateway.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir,
		"AIGW_CONFIG_HOME=" + dir, "AIGW_DATA_HOME=" + os.Getenv("AIGW_DATA_HOME"),
		"AIGW_STATE_HOME=" + filepath.Join(dir, "state"), "AIGW_RUNTIME_DIR=" + filepath.Join(dir, "run"),
	}
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
	})
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			t.Logf("gateway output:\n%s", out.String())
		}
	})

	// Its own model list answers once the routes are loaded.
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	last := "no answer"
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); {
		select {
		case <-exited:
			t.Fatal("the gateway exited before it was ready")
		case <-time.After(250 * time.Millisecond):
		}
		res, err := http.Get(base + "/anthropic/v1/models")
		if err != nil {
			last = err.Error()
			continue
		}
		_ = res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return base
		}
		last = res.Status
	}
	t.Fatalf("the gateway was not ready in time: %s", last)
	return ""
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}
