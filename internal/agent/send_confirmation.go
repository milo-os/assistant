package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/milo-os/assistant/agentcore"
	"github.com/milo-os/assistant/internal/execapproval"
	"github.com/milo-os/assistant/internal/history"
)

// confirmTokenField is the argument that turns a draft into a send, and the
// field of the draft's result that carries its value.
const confirmTokenField = "confirmToken"

// confirmedSend describes a provider tool that sends what a person wrote to
// somebody else, and so needs their yes: called without a confirm token it
// returns a draft and sends nothing, and called with the draft's token it
// sends.
type confirmedSend struct {
	// shown are the text arguments that must have been in front of the person
	// word for word. An argument that isn't here is checked only when
	// mustMention names it.
	shown []string
	// mustMention are yes/no arguments that change what happens to the person,
	// with a word the reply has to contain when one is true.
	mustMention map[string]string
	// same are the arguments that make two sends the same one. They leave out
	// the optional ones, so dropping or adding a detail isn't a way to send
	// something twice.
	same []string
}

// confirmedSends are the provider tools this runtime holds to a person's yes.
// Both send something in the person's name that can't be taken back.
var confirmedSends = map[string]confirmedSend{
	"feedback__submit": {
		shown: []string{"title", "body"},
		same:  []string{"title", "body"},
	},
	"security__report": {
		shown:       []string{"title", "description", "affected", "stepsToReproduce", "impact", "creditName", "creditURL"},
		mustMention: map[string]string{"creditPublicly": "credit"},
		same:        []string{"title", "description"},
	},
}

// gateConfirmedSends makes each tool in [confirmedSends] send only what the
// person was shown and said yes to. A provider's confirm token proves that a
// draft was made, never that a person agreed, and the model could make the
// draft and send it in one turn. So the model never gets a token: it can
// draft freely, and a call sends only when, checked here against what this
// service itself stored and received,
//
//   - the person's current message is a plain yes and nothing else,
//   - the reply just before it, which is what they answered, contains every
//     text in the draft word for word, and
//   - no other reply in the conversation was being written when the yes came,
//     or is now: it could be a new draft the person asked for.
//
// Anything else is a draft again, and one text is sent once in a conversation.
// Without a stored conversation to look in, a ledger to record that in and a
// way to see other turns, these tools only draft.
//
// answering is what [Conversation.answeredByYes] found when the message came.
func gateConfirmedSends(tools agentcore.ToolSet, params Params, answering answeredYes, conversations history.Store, store execapproval.Store, turns RunningTurns) agentcore.ToolSet {
	var gated agentcore.ToolSet
	for name, send := range confirmedSends {
		inner, ok := tools[name]
		if !ok {
			continue
		}
		if gated == nil {
			gated = make(agentcore.ToolSet, len(tools))
			for n, t := range tools {
				gated[n] = t
			}
		}
		gated[name] = &confirmedSendTool{
			inner:         inner,
			send:          send,
			params:        params,
			conversations: conversations,
			store:         store,
			turns:         turns,
			saidYes:       saidPlainYes(params),
			answering:     answering,
		}
	}
	if gated == nil {
		return tools
	}
	return gated
}

// saidPlainYes is whether the person's current message is a plain yes, in
// their own words.
func saidPlainYes(params Params) bool {
	return params.ApprovalText == params.UserText && isPlainYes(params.ApprovalText)
}

// RunningTurns sees the turns running in a conversation on every replica.
type RunningTurns interface {
	// WhenIdle runs fn if no turn but ownTaskID is running in the
	// conversation, and reports whether it did. No turn can be recorded there
	// until fn returns. After an error, what fn did can't be relied on.
	WhenIdle(ctx context.Context, project, contextID, ownTaskID string, fn func(context.Context) error) (bool, error)
}

// answeredYes is what a plain yes answers, as it was when the yes came.
type answeredYes struct {
	reply string
	// err is why the yes can send nothing: errReplyRunning, or whatever kept
	// this from being read.
	err error
}

// errReplyRunning: another reply was still being written. errNotChecked: that
// couldn't be told.
var (
	errReplyRunning = errors.New("another reply in this conversation is still being written")
	errNotChecked   = errors.New("whether another reply is still being written couldn't be checked")
)

// answeredByYes looks up what the person's yes answers, before the turn does
// anything else. A turn still running now rules this yes out for good, even if
// it ends a moment later: a new draft that only adds text still contains the
// old one word for word, so it would pass for a draft the person has seen.
// That turn stores its reply before it is marked as ended, so when nothing
// runs, the last stored reply is the latest there is.
func (c *Conversation) answeredByYes(ctx context.Context, params Params) (a answeredYes) {
	if c.deps.RunningTurns == nil || !saidPlainYes(params) {
		return a
	}
	idle, err := c.deps.RunningTurns.WhenIdle(ctx, params.ProjectName, params.ContextID, params.TaskID, func(ctx context.Context) (err error) {
		a.reply, err = answeredReply(ctx, c.deps.History, params)
		return err
	})
	a.err = err
	if err == nil && !idle {
		a.err = errReplyRunning
	}
	if a.err != nil {
		c.logger.Info("agent.send.yes_not_accepted", "taskId", params.TaskID,
			"projectName", params.ProjectName, "contextId", params.ContextID, "reason", a.err.Error())
	}
	return a
}

// answeredReply is the reply the person's current message answers: the last
// thing in the stored conversation, if it is a reply that finished. It is
// read from what the person sees and not from the turns the model is shown,
// which leave out one that was cut off: a "yes" after that isn't an answer to
// the draft before it. A digest of older turns was never shown to anyone.
func answeredReply(ctx context.Context, conversations history.Store, params Params) (string, error) {
	reader, ok := conversations.(history.Reader)
	if !ok || params.ContextID == "" {
		return "", errNotKept
	}
	messages, err := reader.Messages(ctx, params.ProjectName, params.ContextID)
	if err != nil {
		return "", err
	}
	if len(messages) == 0 {
		return "", nil
	}
	last := messages[len(messages)-1]
	if last.Role != string(agentcore.RoleAssistant) || last.Status != history.TurnCompleted {
		return "", nil
	}
	return last.Content, nil
}

// errNotKept: the conversation isn't stored, so nothing can show what the
// person saw.
var errNotKept = errors.New("this conversation isn't kept")

type confirmedSendTool struct {
	inner         agentcore.Tool
	send          confirmedSend
	params        Params
	conversations history.Store
	store         execapproval.Store
	turns         RunningTurns
	// saidYes is whether the person's current message is a plain yes, and
	// answering what it answers.
	saidYes   bool
	answering answeredYes

	mu   sync.Mutex
	sent bool
}

// confirmationNote replaces the provider's own account of the two calls,
// which tells the model to hand back a token it is never given here.
const confirmationNote = "\n\nHow sending works in this conversation: calling this returns a draft and sends nothing. " +
	"Call it for every draft, and again whenever the text changes, instead of writing a draft yourself: its answer can " +
	"hold more the person should see, such as posts that already ask for the same thing. " +
	"Show the person every part of the draft word for word, ask whether to send it, and stop. When their next " +
	"message is a plain yes, such as \"Yes, send it\", call this again with exactly the same text and it is sent. " +
	"You are never given a confirmToken, and nothing you pass can stand in for the person's yes. " +
	"Once it is sent it is finished: \"ok\" or \"thanks\" after that isn't a request to send it again."

// alreadySentNote answers a call with a text this conversation has sent. A
// conversation keeps no tool results, so without it the model can decide it
// only claimed to send something, and tell the person so.
const alreadySentNote = "This exact text was already sent from this conversation, so nothing was sent just now and nothing is pending. " +
	"If the person asks, tell them it was sent. Don't draft it or ask about it again. Only if you told them that sending failed: " +
	"it may still have arrived, so they should check what they have sent before sending it from a new conversation."

// replyRunningNote and notCheckedNote answer a yes that can't be acted on
// because of another reply. They come without the draft: a reply that repeats
// the old text could be stored after the new draft, and the next yes would
// then send the old one.
const (
	replyRunningNote = "Nothing has been sent: another reply in this chat was still being written, and it may change what the person is " +
		"about to send. Tell them that, and that they can say yes again once the new draft shows. Don't repeat the draft, and stop."
	notCheckedNote = "Nothing has been sent: whether another reply in this chat is still being written, and what the person was shown, " +
		"couldn't be checked just now. Tell them that and ask them to say yes again shortly. Don't repeat the draft, and stop."
)

// Definition is the provider's, without the confirm token argument.
func (t *confirmedSendTool) Definition() agentcore.ToolDefinition {
	def := t.inner.Definition()
	def.Description += confirmationNote
	var schema map[string]json.RawMessage
	if json.Unmarshal(def.InputSchema, &schema) != nil {
		return def
	}
	var properties map[string]json.RawMessage
	if json.Unmarshal(schema["properties"], &properties) != nil {
		return def
	}
	delete(properties, confirmTokenField)
	trimmed, err := json.Marshal(properties)
	if err != nil {
		return def
	}
	schema["properties"] = trimmed
	var required []string
	if json.Unmarshal(schema["required"], &required) == nil && slices.Contains(required, confirmTokenField) {
		required = slices.DeleteFunc(required, func(name string) bool { return name == confirmTokenField })
		if schema["required"], err = json.Marshal(required); err != nil {
			return def
		}
	}
	if out, err := json.Marshal(schema); err == nil {
		def.InputSchema = out
	}
	return def
}

func (t *confirmedSendTool) Execute(ctx context.Context, input json.RawMessage) (string, error) {
	args := map[string]json.RawMessage{}
	if len(input) > 0 {
		if err := json.Unmarshal(input, &args); err != nil || args == nil {
			return "", errors.New("invalid arguments: nothing was sent")
		}
	}
	// Whatever the model passes here didn't come from this service.
	delete(args, confirmTokenField)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.store != nil {
		// Only to say so: a lookup that fails leaves it to Consume below.
		if sent, err := t.store.Consumed(ctx, t.params.ProjectName, t.confirmationKey(args)); err == nil && sent {
			return encodeResult(map[string]any{"alreadySent": true, "next": alreadySentNote})
		}
	}
	if t.saidYes && t.answering.err != nil && !errors.Is(t.answering.err, errNotKept) {
		return notSent(t.answering.err)
	}
	draft, err := t.call(ctx, args)
	if err != nil {
		return "", err
	}
	token, _ := draft[confirmTokenField].(string)
	if problem := t.notConfirmed(args); problem != "" {
		return encodeDraft(draft, problem)
	}
	if token == "" {
		return "", errors.New("nothing was sent: the service returned no draft to confirm")
	}

	fresh, err := t.confirm(ctx, t.confirmationKey(args))
	if errors.Is(err, errReplyRunning) || errors.Is(err, errNotChecked) {
		// For good, like a reply that was running when the yes came.
		t.answering.err = err
		return notSent(err)
	}
	if err != nil {
		return "", err
	}
	if !fresh {
		return "", errors.New("nothing more was sent: this exact text was already sent, or tried, in this conversation. " +
			"Check what the person has already sent. If it didn't arrive, they can send it from a new conversation")
	}
	t.sent = true
	args[confirmTokenField], _ = json.Marshal(token)
	result, err := t.call(ctx, args)
	if err != nil {
		// It may have arrived: the person checks before another is sent, so
		// the confirmation stays used.
		return "", fmt.Errorf("sending failed, and it may or may not have arrived. Check what the person has already sent before drafting again: %w", err)
	}
	delete(result, confirmTokenField)
	result["next"] = "It is sent, and this is finished. Tell the person so, with its name."
	return encodeResult(result)
}

// confirm records the person's yes under key. It fails with errReplyRunning
// if another reply has been started or stored since they gave it, and with
// errNotChecked if that can't be told. fresh is false when this text was
// confirmed before: one text is sent once in a conversation, across replicas
// and a client that retries.
//
// The recorded yes is the decision to send. A turn that starts after it comes
// too late to stop this one, so the provider is called with no lock held: a
// slow one would otherwise keep new turns in the conversation from starting.
func (t *confirmedSendTool) confirm(ctx context.Context, key string) (fresh bool, err error) {
	var changed bool
	var recordErr error
	idle, err := t.turns.WhenIdle(ctx, t.params.ProjectName, t.params.ContextID, t.params.TaskID, func(ctx context.Context) error {
		answered, err := answeredReply(ctx, t.conversations, t.params)
		if err != nil {
			return err
		}
		if changed = answered != t.answering.reply; changed {
			return nil
		}
		fresh, recordErr = t.store.Consume(ctx, t.params.ProjectName, key)
		return recordErr
	})
	switch {
	case recordErr != nil:
		return false, fmt.Errorf("nothing was sent: the confirmation could not be recorded: %w", recordErr)
	case err != nil:
		if fresh {
			// Recorded, but a turn may have started first. Nothing is sent,
			// so the yes is given back.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
			defer cancel()
			if err := t.store.Release(ctx, t.params.ProjectName, key); err != nil {
				return false, fmt.Errorf("nothing was sent, but this text can't be sent from this conversation any more: %w", err)
			}
		}
		return false, fmt.Errorf("%w: %w", errNotChecked, err)
	case !idle || changed:
		return false, errReplyRunning
	}
	return fresh, nil
}

// releaseTimeout bounds giving a recorded yes back.
const releaseTimeout = 5 * time.Second

// call runs the provider's tool and decodes its answer.
func (t *confirmedSendTool) call(ctx context.Context, args map[string]json.RawMessage) (map[string]any, error) {
	input, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	out, err := t.inner.Execute(ctx, input)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(out), &result); err != nil || result == nil {
		return nil, errors.New("the service's answer could not be read")
	}
	return result, nil
}

// notConfirmed is "" when the person was shown this text and said yes to it.
// Otherwise it says why this call is a draft and not a send, and what to do
// next.
func (t *confirmedSendTool) notConfirmed(args map[string]json.RawMessage) string {
	if t.sent {
		return "Nothing more has been sent: the person's yes was for one message, and it was used."
	}
	if !t.saidYes {
		return "Nothing has been sent. Show the person every part of this draft word for word, ask whether to send it, and stop. " +
			"It is sent once their next message is a plain yes, such as \"Yes, send it\". If they want changes, call this with the new text."
	}
	if t.store == nil {
		return "Nothing has been sent, and it can't be from here: there is nowhere to record the person's yes, so it could be used twice."
	}
	if t.turns == nil {
		return "Nothing has been sent, and it can't be from here: there is no way to know whether another reply is still being written."
	}
	if t.answering.err != nil {
		return "Nothing has been sent, and it can't be from here: this conversation isn't kept, so there is no way to know the person was shown a draft."
	}
	reply := comparable(t.answering.reply)
	var missing []string
	for _, field := range t.send.shown {
		var value string
		if raw, ok := args[field]; !ok || json.Unmarshal(raw, &value) != nil {
			if ok && string(raw) != "null" {
				missing = append(missing, field)
			}
			continue
		}
		if text := comparable(value); text != "" && !strings.Contains(reply, text) {
			missing = append(missing, field)
		}
	}
	for field, word := range t.send.mustMention {
		if raw, ok := args[field]; ok && string(raw) != "false" && string(raw) != "null" && !strings.Contains(strings.ToLower(reply), word) {
			missing = append(missing, field)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Sprintf("Nothing has been sent: the person said yes, but your last message didn't show them this exact text (%s). "+
			"Show them every part of this draft word for word, ask whether to send it, and stop.", strings.Join(missing, ", "))
	}
	return ""
}

// confirmationKey names this text in this conversation in the approvals
// ledger. The reply it was shown in isn't part of it: the reply to a send can
// quote what was sent, and "ok thanks" to that reads as a yes. The words are
// taken as they are compared, so the same text spaced, escaped or marked up
// differently is still the same text.
func (t *confirmedSendTool) confirmationKey(args map[string]json.RawMessage) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00", t.params.ContextID)
	for _, field := range t.send.same {
		var value string
		_ = json.Unmarshal(args[field], &value)
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", field, comparable(value))
	}
	return "confirmed_send\x00" + t.inner.Definition().Name + "\x00" + hex.EncodeToString(h.Sum(nil))
}

// encodeDraft is a draft as the model sees it: no token, and what to do next
// in this conversation.
func encodeDraft(draft map[string]any, next string) (string, error) {
	delete(draft, confirmTokenField)
	delete(draft, "expiresAt")
	draft["next"] = next
	return encodeResult(draft)
}

// notSent answers a yes that can't be acted on because of why, without the
// draft.
func notSent(why error) (string, error) {
	note := notCheckedNote
	if errors.Is(why, errReplyRunning) {
		note = replyRunningNote
	}
	return encodeResult(map[string]any{"sent": false, "next": note})
}

func encodeResult(result map[string]any) (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	// Text for the person is compared word for word, so "&" stays "&".
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(result); err != nil {
		return "", err
	}
	return strings.TrimSpace(b.String()), nil
}

var (
	htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	quoteMarker = regexp.MustCompile(`(?m)^[ \t]*(?:>[ \t]?)+`)
	// formatting is what a reply puts around text without changing a word.
	formatting = strings.NewReplacer("*", "", "_", "", "`", "", "\\", "",
		"“", `"`, "”", `"`, "‘", "'", "’", "'", " ", " ")
)

// comparable is text as it is compared between a reply and a draft: without
// the emphasis, code and quote marks a reply shows it in, and with any run of
// spaces and line breaks as one space. A comment in the markup was never in
// front of anyone, so it doesn't count as shown.
func comparable(text string) string {
	text = htmlComment.ReplaceAllString(text, " ")
	text = quoteMarker.ReplaceAllString(text, "")
	return strings.Join(strings.Fields(formatting.Replace(text)), " ")
}

// yesPhrases are the ways a person says yes, longest first so "send it now"
// isn't read as "send it" with a word left over. politePhrases can go around
// one and mean nothing alone.
var (
	yesPhrases    = longestFirst("yes", "yep", "yeah", "yup", "ok", "okay", "sure", "confirm", "confirmed", "i confirm", "go ahead", "do it", "go for it", "send", "send it", "send that", "send this", "submit", "submit it", "file", "file it", "file the report", "send the report", "send the feedback", "go ahead and send it", "go ahead and file it")
	politePhrases = longestFirst("please", "thanks", "thank you", "now", "as is", "as written", "as drafted", "like that", "looks good", "looks good to me", "that's right", "thats right", "perfect", "great")
)

func longestFirst(phrases ...string) []string {
	slices.SortFunc(phrases, func(a, b string) int { return len(b) - len(a) })
	return phrases
}

// isPlainYes reports whether a message says yes and nothing else. "Yes, but
// change the title" and "should I send it?" aren't a yes to what was shown.
// It is a fixed list on purpose: this is the one judgement the model doesn't
// get to make.
func isPlainYes(message string) bool {
	if strings.ContainsRune(message, '?') {
		return false
	}
	rest := strings.Join(strings.FieldsFunc(strings.ToLower(strings.ReplaceAll(message, "’", "'")), func(r rune) bool {
		return r != '\'' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
	yes := false
	for rest != "" {
		if next, ok := cutPhrase(rest, yesPhrases); ok {
			yes, rest = true, next
		} else if next, ok := cutPhrase(rest, politePhrases); ok {
			rest = next
		} else {
			return false
		}
	}
	return yes
}

// cutPhrase removes the first of phrases that s starts with, whole words only.
func cutPhrase(s string, phrases []string) (string, bool) {
	for _, phrase := range phrases {
		if rest, ok := strings.CutPrefix(s, phrase); ok && (rest == "" || rest[0] == ' ') {
			return strings.TrimPrefix(rest, " "), true
		}
	}
	return s, false
}
