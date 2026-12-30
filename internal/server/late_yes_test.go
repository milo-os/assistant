package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/agent"
	"github.com/milo-os/assistant/internal/capability"
	"github.com/milo-os/assistant/internal/execapproval"
	"github.com/milo-os/assistant/internal/history"
	"github.com/milo-os/assistant/internal/logger"
	"github.com/milo-os/assistant/internal/taskstore"
	"github.com/milo-os/assistant/internal/testdb"
	"github.com/milo-os/assistant/internal/usage"
)

// feedbackProvider is a provider's two-step send over MCP: a call without the
// token that belongs to its text is a draft.
type feedbackProvider struct {
	url string

	mu    sync.Mutex
	sent  []string // the body of each one sent
	calls int
}

func newFeedbackProvider(t *testing.T) *feedbackProvider {
	t.Helper()
	p := &feedbackProvider{}
	server := mcp.NewServer(&mcp.Implementation{Name: "feedback", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "submit", Description: "Send feedback",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"},"body":{"type":"string"},"confirmToken":{"type":"string"}}}`)},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args struct{ Title, Body, ConfirmToken string }
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return nil, err
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			p.calls++
			token := "token for " + args.Title + args.Body
			out, _ := json.Marshal(map[string]any{"sent": false, "draft": args.Body, "confirmToken": token})
			if args.ConfirmToken == token {
				p.sent = append(p.sent, args.Body)
				out = []byte(`{"sent":true}`)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil
		})
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func (p *feedbackProvider) Documents(context.Context, string) ([]capability.CapabilityDocument, error) {
	return []capability.CapabilityDocument{{Spec: capability.CapabilitySpec{
		ServiceRef: capability.Ref{Name: "feedback"}, ServiceName: "feedback.miloapis.com",
		ServiceAgentRef: capability.Ref{Name: "feedback-assistant"}, ConfigurationVersion: "v1",
		Tools: &capability.Tools{MCPServers: []capability.MCPServer{{
			Name: "feedback", Endpoint: p.url, ToolSelector: capability.ToolSelector{Include: []string{"submit"}}, Mutating: []string{"submit"},
		}}},
	}}}, nil
}

func (p *feedbackProvider) wantSent(t *testing.T, bodies ...string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Equal(p.sent, bodies) {
		t.Fatalf("sent %q, want %q", p.sent, bodies)
	}
}

// turnScript is what the model does in the turn one message starts: it waits
// for release if there is one, calls the send tool if there is a body to send,
// and replies.
type turnScript struct {
	started chan struct{}
	release chan struct{}
	send    string
	reply   string
	letGo   sync.Once
}

// let releases a held turn.
func (s *turnScript) let() {
	s.letGo.Do(func() {
		if s.release != nil {
			close(s.release)
		}
	})
}

func heldTurn(send, reply string) *turnScript {
	return &turnScript{started: make(chan struct{}), release: make(chan struct{}), send: send, reply: reply}
}

// scriptModel plays the script of whichever message it was last asked, and
// keeps what the send tool answered it.
type scriptModel struct {
	mu      sync.Mutex
	scripts map[string]*turnScript
	results map[string]string
}

func (*scriptModel) ModelID() string { return "script" }

func (m *scriptModel) Stream(ctx context.Context, req agentcore.Request) (agentcore.StreamReader, error) {
	last := req.Messages[len(req.Messages)-1]
	var asked string
	for _, msg := range req.Messages {
		if msg.Role == agentcore.RoleUser {
			asked = msg.Content[0].Text
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.scripts[asked]
	if s == nil {
		return nil, fmt.Errorf("no script for %q", asked)
	}
	answered := last.Role == agentcore.RoleTool
	if answered {
		out, _ := json.Marshal(last.Content[0].ToolResult)
		m.results[asked] = string(out)
	}
	return agentcore.StreamFunc(func(send agentcore.SendFunc) {
		if !answered && s.release != nil {
			close(s.started)
			select {
			case <-s.release:
			case <-ctx.Done():
				return
			}
		}
		if !answered && s.send != "" {
			input, _ := json.Marshal(map[string]string{"title": "Slack alerts", "body": s.send})
			send(agentcore.StreamPart{Kind: agentcore.StreamPartToolCall, ToolCall: &agentcore.ToolCall{ID: "1", Name: "feedback__submit", Input: input}})
			send(agentcore.StreamPart{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishToolCalls})
			return
		}
		send(agentcore.StreamPart{Kind: agentcore.StreamPartTextDelta, Text: s.reply})
		send(agentcore.StreamPart{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishStop})
	}, nil), nil
}

// lateYesChat is one conversation served by two replicas: two servers, each
// with its own turn registry, agent and connections, on one database.
type lateYesChat struct {
	t         *testing.T
	contextID string
	provider  *feedbackProvider
	model     *scriptModel
	a, b      turnServer
	tasks     *taskstore.PostgresStore
}

const (
	oldDraft = "Tell my team in Slack when a deploy fails."
	// newDraft only adds to the old one, so a reply that shows it shows the
	// old one word for word too.
	newDraft = oldDraft + " Email them as well."

	askDraft  = "Draft feedback about Slack alerts"
	askChange = "Add email too"
)

func showing(draft string) string {
	return "**Title:** Slack alerts\n\n> " + draft + "\n\nWant me to send it?"
}

func newLateYesChat(t *testing.T) *lateYesChat {
	t.Helper()
	c := &lateYesChat{
		t: t, contextID: "late-yes-" + newRequestID(), provider: newFeedbackProvider(t),
		model: &scriptModel{scripts: map[string]*turnScript{}, results: map[string]string{}},
	}
	c.a, c.tasks = c.replica()
	c.b, _ = c.replica()
	c.script(askDraft, &turnScript{reply: showing(oldDraft)})
	c.says(c.a, askDraft)
	return c
}

func (c *lateYesChat) replica() (turnServer, *taskstore.PostgresStore) {
	t := c.t
	t.Helper()
	ctx, dbURL := context.Background(), testdb.URL(t)
	hist, err := history.NewPostgresStore(ctx, dbURL, logger.Silent())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hist.Close)
	ledger, err := execapproval.NewPostgresStore(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ledger.Close)
	tasks, err := taskstore.NewPostgresStore(ctx, dbURL, logger.Silent())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tasks.Close)
	return newTurnServer(t, agentRunner{agent.New(agent.Deps{
		Model: c.model, Source: c.provider, History: hist, PlanApprovals: ledger.PlanApprovals(), RunningTurns: tasks,
		Emitter: usage.NewEmitter(usage.EmitterConfig{}), Logger: logger.Silent(),
		AllowPrivateCapabilityNetworks: true, AllowInsecureCredentialForwarding: true,
	})}, tasks), tasks
}

func (c *lateYesChat) script(message string, s *turnScript) *turnScript {
	c.model.mu.Lock()
	defer c.model.mu.Unlock()
	c.model.scripts[message] = s
	// A test that fails with a turn held would wait for it for ever.
	c.t.Cleanup(s.let)
	return s
}

// says runs one whole turn.
func (c *lateYesChat) says(on turnServer, message string) {
	c.t.Helper()
	frames := readChatFrames(c.t, postChatStream(c.t, on.srv, goodToken, c.contextID, project, map[string]any{"text": message}))
	if last := frames[len(frames)-1]; last.State != "completed" {
		c.t.Fatalf("%q ended %+v, want it completed", message, last)
	}
}

// starts starts a turn the script holds, drops its connection, and returns
// its task id once the model is running.
func (c *lateYesChat) starts(on turnServer, message string, s *turnScript) string {
	c.t.Helper()
	c.script(message, s)
	res := postChatStream(c.t, on.srv, goodToken, c.contextID, project, map[string]any{"text": message})
	id := readFramesUntil(c.t, res, "turn")[0].TaskID
	select {
	case <-s.started:
	case <-time.After(10 * time.Second):
		c.t.Fatalf("%q never reached the model", message)
	}
	return id
}

func (c *lateYesChat) finishes(id string, s *turnScript) {
	c.t.Helper()
	s.let()
	waitTaskState(c.t, c.tasks, id, a2a.TaskStateCompleted)
}

func (c *lateYesChat) wantAnswer(message, want string) {
	c.t.Helper()
	c.model.mu.Lock()
	defer c.model.mu.Unlock()
	if got := c.model.results[message]; !strings.Contains(got, want) {
		c.t.Fatalf("the send in %q answered %s, want %q", message, got, want)
	}
}

// The person asks for a change, loses the connection, and says yes on another
// replica while the change is still being written. The draft they last saw is
// still the last stored reply, and must not go out.
func TestLateYes_WhileTheChangeIsStillBeingWritten(t *testing.T) {
	c := newLateYesChat(t)
	change := heldTurn("", showing(newDraft))
	id := c.starts(c.a, askChange, change)

	c.script("yes", &turnScript{send: oldDraft, reply: "Nothing was sent, another reply is still being written."})
	c.says(c.b, "yes")
	c.provider.wantSent(t)
	c.wantAnswer("yes", replyRunning)

	// The new draft shows, and a yes to it sends it, once.
	c.finishes(id, change)
	c.script("yes, send it", &turnScript{send: newDraft, reply: "Sent."})
	c.says(c.b, "yes, send it")
	c.says(c.a, "yes, send it")
	c.provider.wantSent(t, newDraft)
}

// replyRunning is part of what the model hears when a yes came too early.
const replyRunning = "another reply in this chat was still being written"

// Canceling the change over A2A doesn't stop it, so it must not make the chat
// look idle either.
func TestLateYes_AfterAnA2ACancelOfTheChange(t *testing.T) {
	c := newLateYesChat(t)
	change := heldTurn("", showing(newDraft))
	id := c.starts(c.a, askChange, change)
	rpc(t, c.b.srv, goodToken, "CancelTask", map[string]any{"id": id}, 1).Body.Close()

	c.script("yes", &turnScript{send: oldDraft, reply: "Nothing was sent."})
	c.says(c.b, "yes")
	c.provider.wantSent(t)
	c.wantAnswer("yes", replyRunning)
	c.finishes(id, change)
}

// As in the first test, but with the change asked for over A2A.
func TestLateYes_WhileAnA2ATurnIsRunning(t *testing.T) {
	c := newLateYesChat(t)
	change := c.script(askChange, heldTurn("", showing(newDraft)))
	params := sendMessageParams(project, askChange)
	params["message"].(map[string]any)["contextId"] = c.contextID
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		rpc(t, c.a.srv, goodToken, "SendMessage", params, 1).Body.Close()
	}()
	<-change.started
	// The A2A server records a turn alongside running it.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		list, err := c.tasks.ListForProjects(context.Background(), []string{project}, &a2a.ListTasksRequest{ContextID: c.contextID, Status: a2a.TaskStateWorking})
		if err == nil && len(list.Tasks) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the A2A turn was never recorded as working: %v", err)
		}
	}

	c.script("yes", &turnScript{send: oldDraft, reply: "Nothing was sent."})
	c.says(c.b, "yes")
	c.provider.wantSent(t)
	c.wantAnswer("yes", replyRunning)

	// Its reply is stored by the time it is answered as ended.
	change.let()
	<-answered
	c.script("yes, send it", &turnScript{send: newDraft, reply: "Sent."})
	c.says(c.b, "yes, send it")
	c.provider.wantSent(t, newDraft)
}

// The refusal can also be stored after the new draft. The next yes then
// answers the refusal, so the draft is shown again before it is sent.
func TestLateYes_RefusalStoredAfterTheNewDraft(t *testing.T) {
	c := newLateYesChat(t)
	change := heldTurn("", showing(newDraft))
	id := c.starts(c.a, askChange, change)
	yes := heldTurn(oldDraft, "Nothing was sent, another reply is still being written.")
	yesID := c.starts(c.b, "yes", yes)

	// The change ends before the send is tried, with a new draft that
	// contains the old one. The person said yes before it showed.
	c.finishes(id, change)
	c.finishes(yesID, yes)
	c.provider.wantSent(t)
	c.wantAnswer("yes", replyRunning)

	c.script("ok", &turnScript{send: newDraft, reply: showing(newDraft)})
	c.says(c.a, "ok")
	c.provider.wantSent(t)
	c.script("yes please", &turnScript{send: newDraft, reply: "Sent."})
	c.says(c.a, "yes please")
	c.provider.wantSent(t, newDraft)
}

// A change asked for after the yes, but before the send, stops the send,
// whether it is still being written or has already ended.
func TestLateYes_ChangeBetweenTheYesAndTheSend(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ended bool
	}{
		{"still being written", false},
		{"ended with a draft that contains the old one", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newLateYesChat(t)
			yes := heldTurn(oldDraft, "Nothing was sent.")
			yesID := c.starts(c.b, "yes", yes)
			change := heldTurn("", showing(newDraft))
			id := c.starts(c.a, askChange, change)
			if tc.ended {
				c.finishes(id, change)
			}
			c.finishes(yesID, yes)
			c.provider.wantSent(t)
			c.wantAnswer("yes", replyRunning)
			if !tc.ended {
				c.finishes(id, change)
			}
		})
	}
}

// Two yeses that overlap may both be refused. The next one still sends.
func TestLateYes_TwoAtOnce(t *testing.T) {
	c := newLateYesChat(t)
	first, second := heldTurn(oldDraft, "Nothing was sent."), heldTurn(oldDraft, showing(oldDraft))
	firstID := c.starts(c.a, "yes", first)
	secondID := c.starts(c.b, "ok", second)
	c.finishes(firstID, first)
	c.finishes(secondID, second)
	c.provider.wantSent(t)

	c.script("yes, send it", &turnScript{send: oldDraft, reply: "Sent."})
	c.says(c.b, "yes, send it")
	c.provider.wantSent(t, oldDraft)
}
