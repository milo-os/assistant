// Package anthropic adapts the official anthropics/anthropic-sdk-go into an
// [agentcore.Model]. It targets the Anthropic Messages API directly
// (MODEL_MODE=anthropic).
//
// The adapter owns no policy: it forwards whatever per-request headers the
// loop supplies and sends an Authorization header only when an API key is
// configured. Attribution headers and credential isolation are decided by
// the caller, keeping this adapter provider-faithful and reusable.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/milo-os/assistant/agentcore"
)

// DefaultMaxTokens is the max_tokens sent when a request does not specify
// one (the Anthropic API requires the field).
const DefaultMaxTokens = 4096

const (
	providerName    = "anthropic"
	requestIDHeader = "Request-Id"
	streamSummary   = "Anthropic API error while streaming"

	// responseHeaderTimeout matches the SDK's default client.
	responseHeaderTimeout = 10 * time.Minute
)

// Options configures a [Model]. ModelID is required. APIKey enables the
// standard Anthropic endpoint; leave it empty (and set BaseURL) to route
// through a gateway that injects the upstream credential itself, in which
// case no model credential is sent. TokenFile then optionally proves which
// workload is calling that gateway.
type Options struct {
	// ModelID is the Anthropic model id (e.g. "claude-sonnet-4-6").
	ModelID string
	// APIKey is the Anthropic API key. Empty means no Authorization header.
	APIKey string
	// BaseURL overrides the API base URL. Empty uses the SDK default.
	BaseURL string
	// TokenFile names a file holding a bearer token to present to the
	// gateway, re-read on every request so a rotated projected
	// ServiceAccount token keeps working. Ignored when APIKey is set.
	TokenFile string
	// AllowInsecureCredentialForwarding is the dev-only escape hatch: it allows
	// TokenFile's credential to be sent to a plaintext http BaseURL. False (the
	// default) refuses the request before the Authorization header is set.
	AllowInsecureCredentialForwarding bool
	// CachePrompts marks the tools, the system prompt and the conversation so
	// far as cacheable. Cache writes cost more than plain input, so it is off
	// by default.
	CachePrompts bool
	// FullToolSchemas sends each tool's input schema whole. Off, only its
	// properties and required keys are sent, so a schema that uses $defs
	// arrives with references that point nowhere.
	FullToolSchemas bool
	// HTTPClient overrides the HTTP client (custom CA, TLS settings). Nil
	// uses the SDK default.
	HTTPClient *http.Client
}

// Model is an [agentcore.Model] backed by the Anthropic Messages API.
type Model struct {
	client          anthropic.Client
	modelID         string
	cachePrompts    bool
	fullToolSchemas bool
}

// New constructs a [Model] from opts.
func New(opts Options) *Model {
	// Disable the SDK's own retry loop: retry policy is owned by the agentcore
	// loop, which classifies failures, honors Retry-After, applies our backoff,
	// and is bounded by the per-turn deadline. Leaving the SDK's default (2)
	// enabled would compound with ours and multiply the attempt count.
	reqOpts := []option.RequestOption{option.WithMaxRetries(0)}
	switch {
	case opts.APIKey != "":
		reqOpts = append(reqOpts, option.WithAPIKey(opts.APIKey))
	case opts.TokenFile != "":
		reqOpts = append(reqOpts, option.WithMiddleware(bearerFromFile(opts.TokenFile, opts.AllowInsecureCredentialForwarding)))
	}
	if opts.APIKey == "" {
		// Gateway posture: the gateway injects the model credential, so none may
		// come from here. The SDK would otherwise pick one up from
		// ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN, a profile or federation.
		reqOpts = append(reqOpts, option.WithoutEnvironmentDefaults())
	}
	if opts.BaseURL != "" {
		reqOpts = append(reqOpts, option.WithBaseURL(opts.BaseURL))
	}
	if opts.HTTPClient != nil {
		reqOpts = append(reqOpts, option.WithHTTPClient(opts.HTTPClient))
	} else if opts.APIKey == "" {
		// WithoutEnvironmentDefaults also drops the SDK's default client.
		client := gatewayClient()
		if opts.TokenFile != "" && !opts.AllowInsecureCredentialForwarding {
			// http.Client follows redirects itself; a credential-bearing
			// request must not be redirected down to plaintext.
			client.CheckRedirect = httpsOnlyRedirect
		}
		reqOpts = append(reqOpts, option.WithHTTPClient(client))
	}
	return &Model{
		client:          anthropic.NewClient(reqOpts...),
		modelID:         opts.ModelID,
		cachePrompts:    opts.CachePrompts,
		fullToolSchemas: opts.FullToolSchemas,
	}
}

// bearerFromFile returns middleware that sets Authorization from path on every
// request. A read failure is returned rather than sent as an empty header, so
// the cause appears as a missing token instead of a bare 401 from the gateway.
// A plaintext destination is refused before the header is set unless the dev
// escape hatch is on.
func bearerFromFile(path string, allowInsecure bool) option.Middleware {
	return func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		token, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading gateway token %s: %w", path, err)
		}
		trimmed := strings.TrimSpace(string(token))
		if trimmed == "" {
			return nil, fmt.Errorf("gateway token %s is empty", path)
		}
		if !allowInsecure && !strings.EqualFold(req.URL.Scheme, "https") {
			scheme := req.URL.Scheme
			if scheme == "" {
				scheme = "no scheme"
			}
			return nil, fmt.Errorf("refusing to send the gateway token to %s over %s: credentials require https",
				req.URL.Hostname(), scheme)
		}
		req.Header.Set("Authorization", "Bearer "+trimmed)
		return next(req)
	}
}

// gatewayClient is the client for gateway requests. It keeps the
// response-header timeout of the SDK's default client, which it replaces.
func gatewayClient() *http.Client {
	client := &http.Client{}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t = t.Clone()
		t.ResponseHeaderTimeout = responseHeaderTimeout
		client.Transport = t
	}
	return client
}

// httpsOnlyRedirect refuses a credential-bearing redirect that downgrades to
// plaintext, preserving Go's default ten-hop cap.
func httpsOnlyRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("refusing to follow a credential-bearing redirect to %s over %s",
			req.URL.Hostname(), req.URL.Scheme)
	}
	return nil
}

// ModelID implements [agentcore.Model].
func (m *Model) ModelID() string { return m.modelID }

// Stream implements [agentcore.Model]. It opens a streaming Messages
// request, emits text deltas as they arrive, then emits one tool call per
// tool_use block and a terminal step-finish carrying normalized usage.
func (m *Model) Stream(ctx context.Context, req agentcore.Request) (agentcore.StreamReader, error) {
	params, err := buildParams(m.modelID, req, m.fullToolSchemas)
	if err != nil {
		return nil, err
	}
	if m.cachePrompts {
		splitTurnNotes(&params, req)
		markCacheBreakpoints(&params, req.OneOff)
	}

	reqOpts := make([]option.RequestOption, 0, len(req.Headers)+1)
	for k, v := range req.Headers {
		reqOpts = append(reqOpts, option.WithHeader(k, v))
	}
	// Capture the raw response: a misrouted request (e.g. a proxy that serves
	// HTML or ignores stream:true and returns a JSON object with HTTP 200)
	// yields an SSE parser that finds no events and ends cleanly — which would
	// otherwise masquerade as a completed, empty, zero-token turn. Empty
	// answers must be errors, not silent successes.
	var httpRes *http.Response
	reqOpts = append(reqOpts, option.WithResponseInto(&httpRes))

	stream := m.client.Messages.NewStreaming(ctx, params, reqOpts...)

	return agentcore.StreamFunc(func(send agentcore.SendFunc) {
		acc := anthropic.Message{}
		sawEvent := false
		for stream.Next() {
			sawEvent = true
			event := stream.Current()
			if err := acc.Accumulate(event); err != nil {
				send(agentcore.StreamPart{Kind: agentcore.StreamPartError, FinishReason: agentcore.FinishError, Err: classify(err, httpRes)})
				return
			}
			if delta, ok := textDelta(event); ok {
				if !send(agentcore.StreamPart{Kind: agentcore.StreamPartTextDelta, Text: delta}) {
					return
				}
			}
		}
		if err := stream.Err(); err != nil {
			send(agentcore.StreamPart{Kind: agentcore.StreamPartError, FinishReason: agentcore.FinishError, Err: classify(err, httpRes)})
			return
		}
		if !sawEvent {
			status := "unknown"
			if httpRes != nil {
				status = httpRes.Status
			}
			send(agentcore.StreamPart{
				Kind:         agentcore.StreamPartError,
				FinishReason: agentcore.FinishError,
				Err:          fmt.Errorf("anthropic: upstream returned no stream events (HTTP %s) — check the base URL routes /v1/messages and honors stream:true", status),
			})
			return
		}

		for _, block := range acc.Content {
			if block.Type != "tool_use" {
				continue
			}
			tu := block.AsToolUse()
			if !send(agentcore.StreamPart{
				Kind:     agentcore.StreamPartToolCall,
				ToolCall: &agentcore.ToolCall{ID: tu.ID, Name: tu.Name, Input: tu.Input},
			}) {
				return
			}
		}

		send(agentcore.StreamPart{
			Kind:         agentcore.StreamPartStepFinish,
			Usage:        mapUsage(acc.Usage),
			FinishReason: mapStopReason(acc.StopReason),
		})
	}, func() { _ = stream.Close() }), nil
}

// textDelta extracts an incremental text fragment from a stream event, if
// the event is a content_block_delta carrying text.
func textDelta(event anthropic.MessageStreamEventUnion) (string, bool) {
	cbd, ok := event.AsAny().(anthropic.ContentBlockDeltaEvent)
	if !ok {
		return "", false
	}
	if td, ok := cbd.Delta.AsAny().(anthropic.TextDelta); ok {
		return td.Text, true
	}
	return "", false
}

// mapUsage normalizes Anthropic usage into [agentcore.Usage]. Input is the
// total prompt tokens INCLUSIVE of cache reads (uncached input plus
// cache-read); cache creation is reported as CacheWrite.
func mapUsage(u anthropic.Usage) agentcore.Usage {
	return agentcore.Usage{
		Input:      u.InputTokens + u.CacheReadInputTokens,
		Output:     u.OutputTokens,
		CacheRead:  u.CacheReadInputTokens,
		CacheWrite: u.CacheCreationInputTokens,
	}
}

// classify turns a raw Anthropic SDK / transport error into an
// [agentcore.ModelError] tagged with the retry class the loop needs. A
// cancellation is returned unwrapped so the loop maps it to FinishCanceled
// rather than retrying it. An HTTP error is bucketed by status code (429/503/
// 529 retryable; 401/403 auth; 413 or a length-flavored 400 context-length;
// other 400 invalid-request); a bare transport failure (connection reset,
// timeout, unexpected EOF) is treated as transient and retryable.
//
// Nothing the provider wrote reaches the error's text. res is the response the
// client received, or nil.
func classify(err error, res *http.Response) error {
	if err == nil || isCancellation(err) {
		return err
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		return rejected(apiErr.StatusCode, headerOf(apiErr.Response), []byte(apiErr.RawJSON()))
	}
	if res != nil && res.StatusCode >= http.StatusBadRequest {
		if body := agentcore.ReadErrorBody(res); len(body) > 0 {
			return rejected(res.StatusCode, res.Header, body)
		}
	}
	class := agentcore.ErrClassUpstream
	if isTransientNetwork(err) {
		class = agentcore.ErrClassTransient
	}
	if res != nil && res.StatusCode < http.StatusBadRequest {
		if body, found := strings.CutPrefix(err.Error(), "received error while streaming: "); found {
			failure, tooLong := agentcore.ReadProviderFailure(providerName, res.StatusCode, res.Header.Get(requestIDHeader), []byte(body))
			if !tooLong {
				return agentcore.NewProviderError(class, nil, streamSummary, failure)
			}
			return rejected(res.StatusCode, res.Header, []byte(body))
		}
		err = errors.New(streamSummary)
	}
	return agentcore.NewModelError(class, 0, err)
}

func rejected(status int, header http.Header, body []byte) error {
	failure, tooLong := agentcore.ReadProviderFailure(providerName, status, header.Get(requestIDHeader), body)
	class := agentcore.ClassifyStatus(status, tooLong)
	summary := strings.TrimSpace(fmt.Sprintf("Anthropic API error: %d %s", status, http.StatusText(status)))
	where := fmt.Sprintf(" (HTTP %d)", status)
	if status == http.StatusOK {
		summary = streamSummary
		where = ""
		if tooLong {
			class = agentcore.ErrClassContextLength
		}
	}
	if class == agentcore.ErrClassContextLength {
		summary = fmt.Sprintf("anthropic: request exceeds the model context window%s — trim the conversation history: %s", where, summary)
	}
	return agentcore.NewProviderError(class, header, summary, failure)
}

// isCancellation reports a context cancellation or deadline expiry, which the
// loop must not retry.
func isCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// isTransientNetwork reports a transport-level failure worth retrying: a net
// timeout, a connection reset, or an unexpected EOF before any output.
func isTransientNetwork(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "connection reset") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "EOF")
}

// headerOf safely reads the header off a possibly-nil response.
func headerOf(res *http.Response) http.Header {
	if res == nil {
		return nil
	}
	return res.Header
}

// mapStopReason maps an Anthropic stop reason to a unified finish reason. A
// tool_use stop becomes tool-calls; a max_tokens stop becomes length;
// everything else (end_turn, stop_sequence, …) becomes stop.
func mapStopReason(reason anthropic.StopReason) agentcore.FinishReason {
	switch reason {
	case anthropic.StopReasonToolUse:
		return agentcore.FinishToolCalls
	case anthropic.StopReasonMaxTokens:
		return agentcore.FinishLength
	default:
		return agentcore.FinishStop
	}
}

// buildParams converts an [agentcore.Request] into Anthropic message params.
func buildParams(modelID string, req agentcore.Request, fullToolSchemas bool) (anthropic.MessageNewParams, error) {
	maxTokens := int64(req.MaxOutputTokens)
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}

	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(modelID),
		MaxTokens: maxTokens,
	}
	if system := req.SystemText(); system != "" {
		params.System = []anthropic.TextBlockParam{{Text: system}}
	}
	for _, def := range req.Tools {
		tool, err := toolParam(def, fullToolSchemas)
		if err != nil {
			return anthropic.MessageNewParams{}, err
		}
		params.Tools = append(params.Tools, anthropic.ToolUnionParam{OfTool: &tool})
	}
	for _, msg := range req.Messages {
		params.Messages = append(params.Messages, messageParam(msg))
	}
	return params, nil
}

// splitTurnNotes gives the turn's notes a system block of their own, after the
// lasting prompt. Notes that change between turns then leave the tools and
// prompt readable from the cache, if those are unchanged. The history comes
// after the notes, so it still misses.
func splitTurnNotes(params *anthropic.MessageNewParams, req agentcore.Request) {
	if req.System == "" || req.TurnNotes == "" {
		return
	}
	params.System = []anthropic.TextBlockParam{{Text: req.System}, {Text: req.TurnNotes}}
}

// markCacheBreakpoints places up to three of the four permitted cache
// breakpoints: after the tools, after the lasting system prompt, and on the
// final block of the conversation. The agent loop resends the whole history on
// every step, so the final breakpoint lets each step read the previous step's
// prefix from the cache instead of paying full price for it again. A one-off
// request gets no final breakpoint, because nothing would read it.
func markCacheBreakpoints(params *anthropic.MessageNewParams, oneOff bool) {
	if n := len(params.Tools); n > 0 {
		if cc := params.Tools[n-1].GetCacheControl(); cc != nil {
			*cc = anthropic.NewCacheControlEphemeralParam()
		}
	}
	if len(params.System) > 0 {
		params.System[0].CacheControl = anthropic.NewCacheControlEphemeralParam()
	}
	if oneOff {
		return
	}
	for i := len(params.Messages) - 1; i >= 0; i-- {
		if n := len(params.Messages[i].Content); n > 0 {
			last := params.Messages[i].Content[n-1]
			if last.OfText != nil && last.OfText.Text == "" {
				return
			}
			if cc := last.GetCacheControl(); cc != nil {
				*cc = anthropic.NewCacheControlEphemeralParam()
			}
			return
		}
	}
}

// messageParam converts one [agentcore.Message] into an Anthropic
// MessageParam. Tool-result messages are sent, per the Anthropic wire
// format, as user-role messages carrying tool_result blocks.
func messageParam(msg agentcore.Message) anthropic.MessageParam {
	switch msg.Role {
	case agentcore.RoleAssistant:
		return anthropic.NewAssistantMessage(assistantBlocks(msg.Content)...)
	case agentcore.RoleTool:
		return anthropic.NewUserMessage(toolResultBlocks(msg.Content)...)
	default: // RoleUser
		return anthropic.NewUserMessage(userBlocks(msg.Content)...)
	}
}

func userBlocks(content []agentcore.ContentPart) []anthropic.ContentBlockParamUnion {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(content))
	for _, part := range content {
		if part.Kind == agentcore.ContentText {
			blocks = append(blocks, anthropic.NewTextBlock(part.Text))
		}
	}
	return blocks
}

func assistantBlocks(content []agentcore.ContentPart) []anthropic.ContentBlockParamUnion {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(content))
	for _, part := range content {
		switch part.Kind {
		case agentcore.ContentText:
			blocks = append(blocks, anthropic.NewTextBlock(part.Text))
		case agentcore.ContentToolCall:
			if part.ToolCall != nil {
				blocks = append(blocks, anthropic.NewToolUseBlock(part.ToolCall.ID, part.ToolCall.Input, part.ToolCall.Name))
			}
		}
	}
	return blocks
}

func toolResultBlocks(content []agentcore.ContentPart) []anthropic.ContentBlockParamUnion {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(content))
	for _, part := range content {
		if part.Kind == agentcore.ContentToolResult && part.ToolResult != nil {
			blocks = append(blocks, anthropic.NewToolResultBlock(part.ToolResult.ToolCallID, part.ToolResult.Content, part.ToolResult.IsError))
		}
	}
	return blocks
}

// toolParam converts a tool definition into an Anthropic ToolParam,
// extracting the JSON-Schema properties/required from the raw input schema. With
// fullSchema the schema's other top-level keys are sent too.
func toolParam(def agentcore.ToolDefinition, fullSchema bool) (anthropic.ToolParam, error) {
	var schema struct {
		Properties any      `json:"properties"`
		Required   []string `json:"required"`
	}
	if len(def.InputSchema) > 0 {
		if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
			return anthropic.ToolParam{}, err
		}
	}
	tool := anthropic.ToolParam{
		Name:        def.Name,
		InputSchema: anthropic.ToolInputSchemaParam{Properties: schema.Properties, Required: schema.Required},
	}
	if fullSchema && len(def.InputSchema) > 0 {
		var extra map[string]any
		if err := json.Unmarshal(def.InputSchema, &extra); err != nil {
			return anthropic.ToolParam{}, err
		}
		for _, sent := range []string{"type", "properties", "required"} {
			delete(extra, sent)
		}
		tool.InputSchema.ExtraFields = extra
	}
	if def.Description != "" {
		tool.Description = anthropic.String(def.Description)
	}
	return tool, nil
}
