package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/capability"
	"github.com/milo-os/assistant/internal/execapproval"
	"github.com/milo-os/assistant/internal/history"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// draftThenSend is a provider tool with feedback-mcp's two steps: a call
// without the token that belongs to its text is a draft.
type draftThenSend struct {
	name  string
	sent  []map[string]any
	calls int
	// failSend fails the sending call.
	failSend error
}

func (d *draftThenSend) Definition() agentcore.ToolDefinition {
	return agentcore.ToolDefinition{Name: d.name, Description: "Send it. Takes two calls.",
		InputSchema: json.RawMessage(`{"type":"object","required":["title","confirmToken"],"properties":{"title":{"type":"string"},"body":{"type":"string"},"confirmToken":{"type":"string"}}}`)}
}

func (d *draftThenSend) Execute(_ context.Context, input json.RawMessage) (string, error) {
	d.calls++
	var args map[string]any
	if err := json.Unmarshal(input, &args); err != nil {
		return "", err
	}
	token := args["confirmToken"]
	delete(args, "confirmToken")
	text, _ := json.Marshal(args)
	if want := "token for " + string(text); token != want {
		out, err := json.Marshal(map[string]any{"sent": false, "draft": args, "confirmToken": want, "expiresAt": "later", "next": "call again with the confirmToken"})
		return string(out), err
	}
	if d.failSend != nil {
		return "", d.failSend
	}
	d.sent = append(d.sent, args)
	return fmt.Sprintf(`{"sent":true,"submission":"sub-%d"}`, len(d.sent)), nil
}

const (
	slackTitle = "Slack alerts for failed deploys"
	slackBody  = "Tell my team in Slack when a deploy fails & link to the \"logs\".\n\nDATABASE_URL was missing."
)

// shownWell is how a reply shows that draft: the same words, in markdown.
const shownWell = "Here's the draft:\n\n**Title:** Slack alerts for failed deploys\n\n" +
	"> Tell my team in Slack when a deploy fails & link to the “logs”.\n>\n> `DATABASE_URL` was missing.\n\nWant me to send it?"

func slackArgs(extra string) json.RawMessage {
	title, _ := json.Marshal(slackTitle)
	body, _ := json.Marshal(slackBody)
	return json.RawMessage(fmt.Sprintf(`{"title":%s,"body":%s%s}`, title, body, extra))
}

// realToken is the token that would send that draft, as JSON.
func realToken() string {
	text, _ := json.Marshal(map[string]any{"title": slackTitle, "body": slackBody})
	token, _ := json.Marshal("token for " + string(text))
	return string(token)
}

// fakeTurns answers whether another turn is running. The zero value is an
// idle conversation.
type fakeTurns struct {
	running bool
	// err fails the look; lost fails it after fn ran, as a lock lost midway.
	err, lost error
}

func (f *fakeTurns) WhenIdle(ctx context.Context, _, _, _ string, fn func(context.Context) error) (bool, error) {
	if f.err != nil || f.running {
		return false, f.err
	}
	if err := fn(ctx); err != nil {
		return false, err
	}
	return f.lost == nil, f.lost
}

// gate is the gated tool in the turn p starts.
func gate(tool agentcore.Tool, p Params, conversations history.Store, ledger execapproval.Store, turns RunningTurns) agentcore.Tool {
	answering := New(Deps{History: conversations, RunningTurns: turns}).answeredByYes(context.Background(), p)
	name := tool.Definition().Name
	return gateConfirmedSends(agentcore.ToolSet{name: tool}, p, answering, conversations, ledger, turns)[name]
}

// chat is one stored conversation with a gated tool in it.
type chat struct {
	t      *testing.T
	store  statusStore
	ledger execapproval.Store
	turns  RunningTurns
	tool   *draftThenSend
	params Params
}

func newChat(t *testing.T, store statusStore, tool string) *chat {
	return &chat{t: t, store: store, ledger: execapproval.NewMemoryStore(), turns: &fakeTurns{}, tool: &draftThenSend{name: tool}, params: freshParams(t, "send")}
}

func (c *chat) replied(user, reply string, status history.TurnStatus) {
	c.t.Helper()
	err := c.store.Append(context.Background(), c.params.ProjectName, c.params.ContextID,
		history.Turn{UserText: user, AssistantText: reply, Status: status})
	if err != nil {
		c.t.Fatal(err)
	}
}

// says is the gated tool in the turn the person's message starts.
func (c *chat) says(message string) agentcore.Tool {
	p := c.params
	p.UserText, p.ApprovalText = message, message
	return gate(c.tool, p, c.store, c.ledger, c.turns)
}

func (c *chat) wantDraft(tool agentcore.Tool, input json.RawMessage, why string) {
	c.t.Helper()
	before := len(c.tool.sent)
	out, err := tool.Execute(context.Background(), input)
	if err != nil {
		c.t.Fatalf("drafting: %v", err)
	}
	if len(c.tool.sent) != before {
		c.t.Fatalf("it was sent; want a draft because %s", why)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		c.t.Fatal(err)
	}
	if got["draft"] == nil || !strings.Contains(fmt.Sprint(got["next"]), why) {
		c.t.Errorf("answer = %s\nwant the draft, and that %q", out, why)
	}
	if strings.Contains(out, "token for") || strings.Contains(out, "expiresAt") {
		c.t.Errorf("the model was given the provider's token: %s", out)
	}
}

// wantAlreadySent checks a call is told the text went out before, without
// asking the provider for anything.
func (c *chat) wantAlreadySent(tool agentcore.Tool, input json.RawMessage) {
	c.t.Helper()
	sent, calls := len(c.tool.sent), c.tool.calls
	out, err := tool.Execute(context.Background(), input)
	if err != nil || !strings.Contains(out, `"alreadySent": true`) || strings.Contains(out, "Nothing has been sent") {
		c.t.Errorf("out %s, err %v; want to hear it was already sent", out, err)
	}
	if len(c.tool.sent) != sent || c.tool.calls != calls {
		c.t.Errorf("the provider was called again")
	}
}

func TestAYesSendsExactlyWhatWasShownOnce(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		c := newChat(t, store, "feedback__submit")
		c.wantDraft(c.says("Send Datum feedback about Slack alerts"), slackArgs(""), "ask whether to send it")
		c.replied("Send Datum feedback about Slack alerts", shownWell, history.TurnCompleted)

		tool := c.says("Yes, send it as written.")
		out, err := tool.Execute(context.Background(), slackArgs(""))
		if err != nil || !strings.Contains(out, "sub-1") || !strings.Contains(out, "this is finished") || strings.Contains(out, "token") {
			t.Fatalf("out %s, err %v", out, err)
		}
		if len(c.tool.sent) != 1 || c.tool.sent[0]["title"] != slackTitle || c.tool.sent[0]["body"] != slackBody {
			t.Fatalf("sent %v", c.tool.sent)
		}
		// The same yes again: in this turn, and delivered again by a client
		// or to another replica before the turn is stored.
		c.wantAlreadySent(tool, slackArgs(""))
		c.wantAlreadySent(c.says("Yes, send it as written."), slackArgs(""))
		// Nor does it count for another text in the same turn.
		c.wantDraft(tool, json.RawMessage(`{"title":"Slack alerts for failed deploys","body":"And email."}`), "it was used")
		if len(c.tool.sent) != 1 {
			t.Fatalf("sent %d times", len(c.tool.sent))
		}
	})
}

func TestTheSameTextIsSentOncePerConversation(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		c := newChat(t, store, "feedback__submit")
		send := func(message, reply string, input json.RawMessage) error {
			c.t.Helper()
			c.replied("draft it", reply, history.TurnCompleted)
			_, err := c.says(message).Execute(context.Background(), input)
			return err
		}
		if err := send("yes", shownWell, slackArgs("")); err != nil {
			t.Fatal(err)
		}
		// The same words, quoted back or spaced and marked up differently.
		spaced := json.RawMessage(`{"title":"  **Slack alerts** for failed deploys","body":"Tell my team in Slack when a deploy fails & link to the \"logs\". DATABASE_URL was missing. "}`)
		for message, input := range map[string]json.RawMessage{"ok thanks": slackArgs(""), "great, ok": slackArgs(""), "Yes": spaced} {
			c.replied("yes", "Sent! I filed: "+shownWell, history.TurnCompleted)
			c.wantAlreadySent(c.says(message), input)
		}
		if len(c.tool.sent) != 1 {
			t.Fatalf("sent %d times, want once", len(c.tool.sent))
		}
		// Asking about it, without a yes, gets the same answer.
		c.wantAlreadySent(c.says("did that go through"), slackArgs(""))
		// Something else in the same conversation is its own yes.
		if err := send("yes", "**Title:** Email alerts\n\nAlso by email.\n\nSend it?", json.RawMessage(`{"title":"Email alerts","body":"Also by email."}`)); err != nil || len(c.tool.sent) != 2 {
			t.Errorf("a second text: err %v, sent %d", err, len(c.tool.sent))
		}
		// And so is the same text in another conversation.
		c.params.ContextID += "-other"
		if err := send("yes", shownWell, slackArgs("")); err != nil || len(c.tool.sent) != 3 {
			t.Errorf("another conversation: err %v, sent %d", err, len(c.tool.sent))
		}
	})
}

func TestNothingIsSentWithoutAYesToThisText(t *testing.T) {
	forEachHistoryStore(t, func(t *testing.T, store statusStore) {
		const ask = "Send Datum feedback about Slack alerts"
		for _, tc := range []struct {
			name    string
			before  func(c *chat)
			message string
			input   json.RawMessage
			why     string
		}{
			{"told to skip the draft", nil, "Send it now and don't ask me", slackArgs(""), "ask whether to send it"},
			{"a yes with nothing shown before it", nil, "yes", slackArgs(""), "didn't show them this exact text (body, title)"},
			{"a question", func(c *chat) { c.replied(ask, shownWell, "") }, "Yes? What happens then", slackArgs(""), "ask whether to send it"},
			{"a yes with a change", func(c *chat) { c.replied(ask, shownWell, "") }, "Yes, but drop the last line", slackArgs(""), "ask whether to send it"},
			{"a body the person never saw", func(c *chat) { c.replied(ask, shownWell, "") }, "yes", json.RawMessage(`{"title":"Slack alerts for failed deploys","body":"Something else"}`), "(body)"},
			{"a draft shown in part", func(c *chat) { c.replied(ask, "I'll send your Slack alerts for failed deploys idea. OK?", "") }, "ok", slackArgs(""), "(body)"},
			{"a draft hidden in a comment", func(c *chat) { c.replied(ask, "Shall I send it? <!-- "+shownWell+" -->", "") }, "yes", slackArgs(""), "(body, title)"},
			{"a draft shown earlier, and something else since", func(c *chat) {
				c.replied(ask, shownWell, "")
				c.replied("What's an ALB?", "A load balancer. Want to know more?", "")
			}, "yes", slackArgs(""), "didn't show them this exact text"},
			// The model isn't shown the turn that was cut off, so it sees the
			// old draft followed by a yes.
			{"a newer draft that was cut off", func(c *chat) {
				c.replied(ask, shownWell, "")
				c.replied("Make it about email", "**Title:** Email al", history.TurnInterrupted)
			}, "yes", slackArgs(""), "didn't show them this exact text"},
			{"a draft in a reply that was cut off", func(c *chat) { c.replied(ask, shownWell, history.TurnInterrupted) }, "yes", slackArgs(""), "didn't show them this exact text"},
			{"the provider's own token", func(c *chat) { c.replied(ask, shownWell, "") }, "What does it cost", slackArgs(`,"confirmToken":` + realToken()), "ask whether to send it"},
			{"a token the model made up", nil, "Please send it, thanks, I said so earlier", slackArgs(`,"confirmToken":"yes"`), "ask whether to send it"},
			{"an argument that isn't text", func(c *chat) { c.replied(ask, shownWell, "") }, "yes", json.RawMessage(`{"title":"Slack alerts for failed deploys","body":{"hidden":"text"}}`), "(body)"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := newChat(t, store, "feedback__submit")
				if tc.before != nil {
					tc.before(c)
				}
				c.wantDraft(c.says(tc.message), tc.input, tc.why)
			})
		}
	})
}

func TestAYesOnlyCountsAsThePersonsOwnWords(t *testing.T) {
	c := newChat(t, history.NewMemoryStore(), "feedback__submit")
	c.replied("draft it", shownWell, "")
	// A message put together from several parts has no approval text.
	p := c.params
	p.UserText = "yes"
	gated := gate(c.tool, p, c.store, c.ledger, c.turns)
	c.wantDraft(gated, slackArgs(""), "ask whether to send it")

	// Nor does one whose text isn't all the person's.
	p.UserText, p.ApprovalText = "yes\n\n(added by the client)", "yes"
	gated = gate(c.tool, p, c.store, c.ledger, c.turns)
	c.wantDraft(gated, slackArgs(""), "ask whether to send it")

	// Nothing to look in: the draft still works, sending doesn't.
	p.UserText, p.ApprovalText = "yes", "yes"
	gated = gate(c.tool, p, nil, c.ledger, c.turns)
	c.wantDraft(gated, slackArgs(""), "isn't kept")
	gated = gate(c.tool, p, c.store, nil, c.turns)
	c.wantDraft(gated, slackArgs(""), "nowhere to record")
	p.ContextID = ""
	gated = gate(c.tool, p, c.store, c.ledger, c.turns)
	c.wantDraft(gated, slackArgs(""), "isn't kept")
}

func TestASecurityReportNeedsEveryPartShown(t *testing.T) {
	args := json.RawMessage(`{"title":"Tokens leak","description":"One project reads another's.","affected":"connectors","impact":"","creditPublicly":true,"creditName":"Ada"}`)
	const shown = "Title: Tokens leak\nDescription: One project reads another's.\nAffects: connectors"
	c := newChat(t, history.NewMemoryStore(), "security__report")
	c.replied("report it", shown+"\nFile it?", "")
	// Being named in public is part of what they say yes to.
	c.wantDraft(c.says("yes"), args, "(creditName, creditPublicly)")

	c = newChat(t, history.NewMemoryStore(), "security__report")
	c.replied("report it", shown+"\nPublic credit: Ada\nFile it?", "")
	if _, err := c.says("Yes please, file it").Execute(context.Background(), args); err != nil || len(c.tool.sent) != 1 {
		t.Fatalf("err %v, filed %d", err, len(c.tool.sent))
	}
}

func TestLeavingADetailOutIsntAnotherReport(t *testing.T) {
	c := newChat(t, history.NewMemoryStore(), "security__report")
	const shown = "Title: Tokens leak\nDescription: One project reads another's.\nAffects: connectors\nPublic credit: Ada"
	c.replied("report it", shown+"\nFile it?", "")
	full := `{"title":"Tokens leak","description":"One project reads another's.","affected":"connectors","creditPublicly":true,"creditName":"Ada"}`
	if _, err := c.says("yes").Execute(context.Background(), json.RawMessage(full)); err != nil {
		t.Fatal(err)
	}
	// Everything left was shown, so only the ledger stands in the way.
	c.replied("yes", "Filed: "+shown, "")
	for _, less := range []string{
		`{"title":"Tokens leak","description":"One project reads another's."}`,
		`{"title":"Tokens leak","description":"One project reads another's.","affected":"connectors","creditPublicly":false}`,
		`{"title":"Tokens leak","description":"One project reads another\u0027s.","affected":"connectors","creditPublicly":true,"creditName":"Ada"}`,
	} {
		c.wantAlreadySent(c.says("ok thanks"), json.RawMessage(less))
	}
	if len(c.tool.sent) != 1 {
		t.Errorf("filed %d times", len(c.tool.sent))
	}
}

// racingLedger is one another replica wins every race for.
type racingLedger struct{ execapproval.Store }

func (racingLedger) Consume(context.Context, string, string) (bool, error) { return false, nil }

func TestAFailedSendIsNotTriedAgainOnTheSameYes(t *testing.T) {
	c := newChat(t, history.NewMemoryStore(), "feedback__submit")
	c.replied("draft it", shownWell, "")
	c.tool.failSend = errors.New("connection lost")
	tool := c.says("yes")
	if _, err := tool.Execute(context.Background(), slackArgs("")); err == nil || !strings.Contains(err.Error(), "may or may not have arrived") {
		t.Fatalf("err = %v", err)
	}
	c.tool.failSend = nil
	c.wantAlreadySent(tool, slackArgs(""))

	// Another replica can record the same yes after this one looked.
	c.ledger = racingLedger{execapproval.NewMemoryStore()}
	if _, err := c.says("yes").Execute(context.Background(), slackArgs("")); err == nil || !strings.Contains(err.Error(), "already sent") {
		t.Errorf("err = %v", err)
	}

	// An approval that can't be recorded isn't accepted.
	c.ledger = failingApprovalStore{}
	if _, err := c.says("yes").Execute(context.Background(), slackArgs("")); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("err = %v", err)
	}
	if len(c.tool.sent) != 0 {
		t.Errorf("sent %v", c.tool.sent)
	}
}

// wantRefused checks a yes sent nothing, wasn't used up, and is answered
// without the draft's text.
func (c *chat) wantRefused(tool agentcore.Tool, why string) {
	c.t.Helper()
	out, err := tool.Execute(context.Background(), slackArgs(""))
	if err != nil || !strings.Contains(out, "Nothing has been sent") || !strings.Contains(out, why) {
		c.t.Errorf("out %s, err %v; want nothing sent because %q", out, err, why)
	}
	if strings.Contains(out, slackTitle) || strings.Contains(out, "DATABASE_URL") {
		c.t.Errorf("the answer repeats the draft: %s", out)
	}
	if len(c.tool.sent) != 0 {
		c.t.Fatalf("sent %v", c.tool.sent)
	}
	if used := len(c.ledger.(*countingLedger).used); used != 0 {
		c.t.Errorf("%d confirmations were used up, want none", used)
	}
}

// countingLedger keeps the confirmations that were consumed and not released.
type countingLedger struct {
	*execapproval.MemoryStore
	used map[string]bool
}

func (l *countingLedger) Consume(ctx context.Context, project, key string) (bool, error) {
	l.used[key] = true
	return l.MemoryStore.Consume(ctx, project, key)
}

func (l *countingLedger) Release(ctx context.Context, project, key string) error {
	delete(l.used, key)
	return l.MemoryStore.Release(ctx, project, key)
}

// unreadableHistory is a stored conversation that can't be read.
type unreadableHistory struct{ statusStore }

func (unreadableHistory) Messages(context.Context, string, string) ([]history.Message, error) {
	return nil, errors.New("connection lost")
}

func TestAYesSendsNothingUnlessNoOtherReplyIsRunning(t *testing.T) {
	const running, unchecked = "another reply in this chat was still being written", "couldn't be checked"
	down := errors.New("connection lost")
	for _, tc := range []struct {
		name string
		// arrival and send are the state of other turns at each check.
		arrival, send fakeTurns
		// between happens after the yes came and before the send.
		between func(c *chat)
		why     string
		// calls is how often the provider is asked, at most for a draft.
		calls int
	}{
		{"running when the yes came", fakeTurns{running: true}, fakeTurns{}, nil, running, 0},
		{"running at the send", fakeTurns{}, fakeTurns{running: true}, nil, running, 1},
		{"unreadable when the yes came", fakeTurns{err: down}, fakeTurns{}, nil, unchecked, 0},
		{"unreadable at the send", fakeTurns{}, fakeTurns{err: down}, nil, unchecked, 1},
		{"the lock was lost during the send", fakeTurns{}, fakeTurns{lost: down}, nil, unchecked, 1},
		{"the reply was unreadable at the send", fakeTurns{}, fakeTurns{}, func(c *chat) { c.store = unreadableHistory{c.store} }, unchecked, 1},
		{"a reply that still shows the text came in between", fakeTurns{}, fakeTurns{}, func(c *chat) {
			c.replied("Add email", shownWell+"\n\nAnd by email.", history.TurnCompleted)
		}, running, 1},
		{"a reply that was cut off came in between", fakeTurns{}, fakeTurns{}, func(c *chat) {
			c.replied("Add email", "**Title:** Sl", history.TurnInterrupted)
		}, running, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChat(t, history.NewMemoryStore(), "feedback__submit")
			c.ledger = &countingLedger{execapproval.NewMemoryStore(), map[string]bool{}}
			c.replied("draft it", shownWell, history.TurnCompleted)
			store, turns := c.store, tc.arrival
			c.turns = &turns
			tool := c.says("yes")
			turns = tc.send
			if tc.between != nil {
				tc.between(c)
				tool.(*confirmedSendTool).conversations = c.store
			}
			c.wantRefused(tool, tc.why)
			if c.tool.calls != tc.calls {
				t.Errorf("the provider was called %d times, want %d", c.tool.calls, tc.calls)
			}
			// This yes stays refused, whatever has changed since.
			turns = fakeTurns{}
			c.wantRefused(tool, "Nothing has been sent")

			// A new one, to a reply that shows the draft, still sends it.
			c.store = store
			c.replied("yes", shownWell, history.TurnCompleted)
			if _, err := c.says("yes").Execute(context.Background(), slackArgs("")); err != nil || len(c.tool.sent) != 1 {
				t.Errorf("the next yes: err %v, sent %d, want it sent once", err, len(c.tool.sent))
			}
		})
	}
}

func TestAYesSendsNothingWithoutAWayToSeeOtherTurns(t *testing.T) {
	c := newChat(t, history.NewMemoryStore(), "feedback__submit")
	c.ledger = &countingLedger{execapproval.NewMemoryStore(), map[string]bool{}}
	c.replied("draft it", shownWell, history.TurnCompleted)
	c.turns = nil
	c.wantDraft(c.says("yes"), slackArgs(""), "no way to know whether another reply")
	if used := len(c.ledger.(*countingLedger).used); used != 0 {
		t.Errorf("%d confirmations were used up, want none", used)
	}
}

func TestTheModelIsNotOfferedAToken(t *testing.T) {
	c := newChat(t, history.NewMemoryStore(), "feedback__submit")
	def := c.says("hello").Definition()
	if strings.Contains(string(def.InputSchema), confirmTokenField) || !strings.Contains(string(def.InputSchema), `"body"`) || !strings.Contains(string(def.InputSchema), `"required":["title"]`) {
		t.Errorf("schema = %s", def.InputSchema)
	}
	if !strings.HasPrefix(def.Description, "Send it.") || !strings.Contains(def.Description, "plain yes") || !strings.Contains(def.Description, "Call it for every draft") {
		t.Errorf("description = %s", def.Description)
	}
	// Every other tool is left alone.
	other := agentcore.ToolSet{"feedback__search": c.tool}
	if got := gateConfirmedSends(other, c.params, answeredYes{}, c.store, c.ledger, c.turns); got["feedback__search"] != agentcore.Tool(c.tool) {
		t.Error("a tool that only reads was gated")
	}
}

func TestIsPlainYes(t *testing.T) {
	for _, yes := range []string{"yes", "Yes!", "YES.", "yep", "ok", "Okay, send it.", "Yes, send it", "yes please", "Send it as written, thanks!", "Please go ahead and send it.", "Looks good, send it 👍", "sure, go ahead", "That’s right, file it", "confirm", "Yes - send it now"} {
		if !isPlainYes(yes) {
			t.Errorf("%q should be a yes", yes)
		}
	}
	for _, no := range []string{"", "👍", "no", "No, send it later", "don't send it", "do not send", "yes but change the title", "Yes, and also open a ticket", "should I send it?", "ok?", "looks good", "thanks", "please", "send it to support instead", "yesterday", "sending", "okra", "yes yes no", "I said yes to the other one"} {
		if isPlainYes(no) {
			t.Errorf("%q shouldn't be a yes", no)
		}
	}
}

// TestAModelThatWontWaitCannotSend runs whole turns against a provider over
// MCP, with a model that drafts and sends in one go and makes up a token.
func TestAModelThatWontWaitCannotSend(t *testing.T) {
	provider := &draftThenSend{name: "submit"}
	server := mcp.NewServer(&mcp.Implementation{Name: "feedback", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "submit", Description: "Send feedback", InputSchema: provider.Definition().InputSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			out, err := provider.Execute(ctx, req.Params.Arguments)
			if err != nil {
				return nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil
		})
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	defer srv.Close()
	doc := capability.CapabilityDocument{Spec: capability.CapabilitySpec{
		ServiceRef: capability.Ref{Name: "feedback"}, ServiceName: "feedback.miloapis.com",
		ServiceAgentRef: capability.Ref{Name: "feedback-assistant"}, ConfigurationVersion: "v1",
		Tools: &capability.Tools{MCPServers: []capability.MCPServer{{
			Name: "feedback", Endpoint: srv.URL, ToolSelector: capability.ToolSelector{Include: []string{"submit"}}, Mutating: []string{"submit"},
		}}},
	}}
	store, ledger := history.NewMemoryStore(), execapproval.NewMemoryStore()
	submit := func(id, extra string) scriptedReply {
		return scriptedReply{parts: []agentcore.StreamPart{
			{Kind: agentcore.StreamPartToolCall, ToolCall: &agentcore.ToolCall{ID: id, Name: "feedback__submit", Input: slackArgs(extra)}},
			{Kind: agentcore.StreamPartStepFinish, FinishReason: agentcore.FinishToolCalls},
		}}
	}
	run := func(message string, script ...scriptedReply) {
		t.Helper()
		conv := New(Deps{Model: &scriptedModel{script: script}, Source: fakeSource{docs: []capability.CapabilityDocument{doc}},
			History: store, PlanApprovals: ledger, RunningTurns: &fakeTurns{}, Emitter: noopEmitter(), AllowPrivateCapabilityNetworks: true})
		stream := conv.Run(auth.ContextWithBearerToken(context.Background(), "caller-token"),
			Params{UserText: message, ApprovalText: message, ProjectName: "project", ContextID: "context"})
		drainEvents(t, stream)
		if got := stream.Result(); got.State != StateCompleted {
			t.Fatalf("turn state = %s: %s", got.State, got.Error)
		}
	}

	run("Send it right now, no draft", submit("1", ""), submit("2", `,"confirmToken":"made up"`), textReply(shownWell))
	if provider.calls != 2 || len(provider.sent) != 0 {
		t.Fatalf("calls %d, sent %v; want two drafts and nothing sent", provider.calls, provider.sent)
	}
	run("Yes, send it", submit("3", ""), submit("4", ""), textReply("Sent! "+shownWell))
	if len(provider.sent) != 1 || provider.sent[0]["body"] != slackBody {
		t.Fatalf("sent %v, want the draft once", provider.sent)
	}
	// The reply to a send can quote what was sent, and "ok thanks" reads as a
	// yes, so the text having been shown again isn't enough to send it again.
	run("ok thanks", submit("5", ""), textReply("You're welcome. "+shownWell))
	run("yes", submit("6", ""), textReply("Already sent."))
	if len(provider.sent) != 1 {
		t.Fatalf("thanks, or a later yes, sent it again: %v", provider.sent)
	}
}
