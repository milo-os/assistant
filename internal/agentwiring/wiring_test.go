package agentwiring

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	assistanta2a "github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/agent"
	"github.com/milo-os/assistant/internal/config"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
	"github.com/milo-os/assistant/internal/taskstore"
	"github.com/milo-os/assistant/internal/testdb"
)

func TestResolveExecApprovalKeyRejectsResourcePlanKey(t *testing.T) {
	planKey := []byte(strings.Repeat("p", 32))
	encoded := base64.StdEncoding.EncodeToString(planKey)
	if _, err := resolveExecApprovalKey(encoded, planKey); err == nil {
		t.Fatal("same key accepted for resource plans and assistant exec")
	}
	if _, err := resolveExecApprovalKey("not-base64", planKey); err == nil {
		t.Fatal("invalid key encoding accepted")
	}
	other := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("e", 32)))
	key, err := resolveExecApprovalKey(other, planKey)
	if err != nil || string(key) != strings.Repeat("e", 32) {
		t.Fatalf("independent exec key rejected: %v", err)
	}
}

func loadTestConfig(t *testing.T, extra map[string]string) *config.Config {
	t.Helper()
	env := map[string]string{
		"AUTHN_TOKENREVIEW_API_URL": "https://control-plane.test",
		"AUTHZ_SAR_API_URL":         "https://control-plane.test",
	}
	maps.Copy(env, extra)
	cfg, err := config.Load(config.MapGetenv(env))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func TestNewRunner_PersonaPromptFileMissing(t *testing.T) {
	cfg := loadTestConfig(t, map[string]string{"PERSONA_PROMPT_FILE": filepath.Join(t.TempDir(), "missing.md")})
	_, _, _, err := NewRunner(context.Background(), cfg, slog.New(slog.DiscardHandler), appmetrics.New())
	if err == nil {
		t.Fatal("want error for missing persona prompt file, got nil")
	}
}

func TestNewRunner_PersonaPromptFileRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "persona.md")
	if err := os.WriteFile(path, []byte("You are Acme's helper.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := loadTestConfig(t, map[string]string{"PERSONA_PROMPT_FILE": path})
	_, _, cleanup, err := NewRunner(context.Background(), cfg, slog.New(slog.DiscardHandler), appmetrics.New())
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	cleanup()
}

// CAPABILITY_SOURCE=crd must construct a runner without a live control plane:
// the source is built from the SAR coordinates, and every read failure degrades
// rather than failing boot. cleanup() is what stops the status writer's worker,
// so this also covers the goroutine both binaries depend on being stopped.
func TestNewRunner_CRDSourceBoots(t *testing.T) {
	cfg := loadTestConfig(t, map[string]string{"CAPABILITY_SOURCE": "crd"})
	if cfg.CapabilitySource != config.CapabilitySourceCRD {
		t.Fatalf("capability source = %q", cfg.CapabilitySource)
	}
	_, _, cleanup, err := NewRunner(context.Background(), cfg, slog.New(slog.DiscardHandler), appmetrics.New())
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	cleanup()
}

// Without a durable approval store, applying plans is switched off, and boot
// says so and why, rather than falling back to a ledger one restart forgets.
func TestNewRunner_WarnsThatAppliesAreOffWithoutAStore(t *testing.T) {
	cfg := loadTestConfig(t, nil)
	if cfg.ConversationStoreURL != "" || cfg.PlatformAPIURL == "" {
		t.Fatalf("want a platform API and no store: store=%q api=%q", cfg.ConversationStoreURL, cfg.PlatformAPIURL)
	}
	var logs bytes.Buffer
	_, _, cleanup, err := NewRunner(context.Background(), cfg,
		slog.New(slog.NewTextHandler(&logs, nil)), appmetrics.New())
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	cleanup()
	out := logs.String()
	if !strings.Contains(out, "level=WARN msg=plan_approvals.disabled") ||
		!strings.Contains(out, "tool=resources_apply") || !strings.Contains(out, "CONVERSATION_STORE_URL not set") {
		t.Fatalf("boot did not warn that applies are disabled:\n%s", out)
	}
	if !strings.Contains(out, "level=WARN msg=confirmed_sends.disabled") {
		t.Fatalf("boot did not warn that sending feedback is disabled:\n%s", out)
	}
}

// With a store, the runner sees the turns other replicas recorded in it: a yes
// said while one is running is refused.
func TestNewRunner_SeesTurnsOnOtherReplicas(t *testing.T) {
	dbURL := testdb.URL(t)
	ctx := context.Background()
	tasks, err := taskstore.NewPostgresStore(ctx, dbURL, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tasks.Close)
	id := fmt.Sprintf("wiring-%d", time.Now().UnixNano())
	if _, err := tasks.Create(ctx, &a2a.Task{
		ID: a2a.TaskID(id), ContextID: id, Status: a2a.TaskStatus{State: a2a.TaskStateWorking},
		Metadata: map[string]any{"projectName": "demo"},
	}); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	cfg := loadTestConfig(t, map[string]string{"MODEL_MODE": "mock", "CONVERSATION_STORE_URL": dbURL})
	runner, _, cleanup, err := NewRunner(ctx, cfg, slog.New(slog.NewTextHandler(&logs, nil)), appmetrics.New())
	if err != nil {
		t.Fatal(err)
	}
	runner.Run(ctx, assistanta2a.RunRequest{UserText: "yes", ApprovalText: "yes", ProjectName: "demo", ContextID: id, TaskID: id + "-yes"}, &recordingSink{})
	cleanup()
	if !strings.Contains(logs.String(), "msg=agent.send.yes_not_accepted") {
		t.Fatalf("the running turn was not seen:\n%s", logs.String())
	}
}

// recordingSink captures the tool lifecycle callbacks the runner makes.
type recordingSink struct {
	text    []string
	started []assistanta2a.ToolActivity
	done    []assistanta2a.ToolActivity
	choices []assistanta2a.Choices
}

func (s *recordingSink) OnTextDelta(t string)                     { s.text = append(s.text, t) }
func (s *recordingSink) OnToolStart(a assistanta2a.ToolActivity)  { s.started = append(s.started, a) }
func (s *recordingSink) OnToolFinish(a assistanta2a.ToolActivity) { s.done = append(s.done, a) }
func (s *recordingSink) OnChoices(c assistanta2a.Choices)         { s.choices = append(s.choices, c) }
func (s *recordingSink) OnPlan(assistanta2a.Plan)                 {}
func (s *recordingSink) OnPlanResult(assistanta2a.PlanResult)     {}

func TestToolActivityTracker_PairsCallsWithResults(t *testing.T) {
	sink := &recordingSink{}
	tr := newToolActivityTracker()

	tr.forward(agent.Event{
		Kind: agent.EventToolCall, ToolName: "list_workloads", ToolCallID: "call-1",
		ToolInput: json.RawMessage(`{"project":"demo","token":"sk-secret"}`),
	}, sink)
	tr.forward(agent.Event{
		Kind: agent.EventToolResult, ToolName: "list_workloads", ToolCallID: "call-1",
	}, sink)

	if len(sink.started) != 1 || sink.started[0].Name != "list_workloads" {
		t.Fatalf("started = %+v", sink.started)
	}
	if sink.started[0].Summary != "project=demo, token=[redacted]" {
		t.Errorf("summary = %q, want the redacted argument line", sink.started[0].Summary)
	}
	if len(sink.done) != 1 || !sink.done[0].OK {
		t.Fatalf("finished = %+v, want one successful call", sink.done)
	}
	if sink.done[0].Elapsed <= 0 {
		t.Errorf("elapsed = %s, want the measured gap between call and result", sink.done[0].Elapsed)
	}
}

func TestToolActivityTracker_FailedResultAndMissingID(t *testing.T) {
	sink := &recordingSink{}
	tr := newToolActivityTracker()

	// No provider tool-call id: the tool's name is what pairs the two halves.
	tr.forward(agent.Event{Kind: agent.EventToolCall, ToolName: "load_skill"}, sink)
	tr.forward(agent.Event{Kind: agent.EventToolResult, ToolName: "load_skill", ToolFailed: true}, sink)

	if len(sink.done) != 1 {
		t.Fatalf("finished = %+v, want one call", sink.done)
	}
	if sink.done[0].OK {
		t.Error("a failed tool result must report OK=false")
	}
	if sink.done[0].Name != "load_skill" {
		t.Errorf("name = %q", sink.done[0].Name)
	}
}

// A result whose event carries no name still names the tool, from the call.
func TestToolActivityTracker_RemembersNameForResult(t *testing.T) {
	sink := &recordingSink{}
	tr := newToolActivityTracker()
	tr.forward(agent.Event{Kind: agent.EventToolCall, ToolName: "diagnose", ToolCallID: "c1"}, sink)
	tr.forward(agent.Event{Kind: agent.EventToolResult, ToolCallID: "c1"}, sink)
	if len(sink.done) != 1 || sink.done[0].Name != "diagnose" {
		t.Fatalf("finished = %+v, want the name carried over from the call", sink.done)
	}
}
