// Package openaicompat adapts the official openai/openai-go v3 client,
// speaking the Chat Completions API, into an [agentcore.Model]. It targets
// an OpenAI-compatible endpoint — in this service, the Envoy AI Gateway
// (MODEL_MODE=gateway).
//
// In gateway mode the service holds no MODEL credential: the gateway injects
// it. The adapter therefore sends no Authorization header when neither an API
// key nor a token file is configured, and forwards whatever per-request
// attribution headers the loop supplies.
//
// A token file is a separate concern from the model credential: it proves who
// is calling the gateway, not who may call the model. On the Datum platform the
// gateway requires a JWT from an in-cluster workload, so the service presents
// its own projected ServiceAccount token while still holding no model key.
package openaicompat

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

	"github.com/milo-os/assistant/agentcore"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/shared"
)

const (
	providerName    = "openai-compatible"
	requestIDHeader = "X-Request-Id"
	streamSummary   = "OpenAI API error while streaming"
)

// Options configures a [Model]. ModelID and BaseURL are required. APIKey is
// optional: when empty (the gateway posture) no Authorization header is
// sent.
type Options struct {
	// ModelID is the model name sent on each request.
	ModelID string
	// BaseURL is the OpenAI-compatible endpoint base URL (the gateway).
	BaseURL string
	// APIKey is an optional bearer credential. Empty means no Authorization
	// header (the gateway injects the upstream key).
	APIKey string
	// TokenFile names a file holding a bearer token to present to the
	// gateway. It is read on every request, not once here: a projected
	// ServiceAccount token is rewritten in place by the kubelet, so a value
	// captured at startup works until the first rotation and then 401s for
	// good. Ignored when APIKey is set.
	TokenFile string
	// AllowInsecureCredentialForwarding is the dev-only escape hatch: it allows
	// TokenFile's credential to be sent to a plaintext http BaseURL. False (the
	// default) refuses the request before the Authorization header is set.
	AllowInsecureCredentialForwarding bool
	// HTTPClient overrides the HTTP client (custom CA, TLS settings). Nil
	// uses the default.
	HTTPClient *http.Client
}

// Model is an [agentcore.Model] backed by the Chat Completions API.
type Model struct {
	client  openai.Client
	modelID string
}

// New constructs a [Model] from opts.
func New(opts Options) *Model {
	// Disable the SDK's own retry loop: retry policy is owned by the agentcore
	// loop, which classifies failures, honors Retry-After, applies our backoff,
	// and is bounded by the per-turn deadline. Leaving the SDK's default (2)
	// enabled would compound with ours and multiply the attempt count.
	reqOpts := []option.RequestOption{option.WithBaseURL(opts.BaseURL), option.WithMaxRetries(0)}
	switch {
	case opts.APIKey != "":
		reqOpts = append(reqOpts, option.WithAPIKey(opts.APIKey))
	case opts.TokenFile != "":
		// Still no environment-derived key, and still no statically set
		// header — the middleware below sets Authorization per request from
		// the file, which is what keeps a rotated token working.
		reqOpts = append(reqOpts,
			option.WithAPIKey(""),
			option.WithHeaderDel("Authorization"),
			option.WithMiddleware(bearerFromFile(opts.TokenFile, opts.AllowInsecureCredentialForwarding)))
	default:
		// Gateway posture: clear any environment-derived key and strip the
		// Authorization header outright so the service sends no upstream
		// credential.
		reqOpts = append(reqOpts, option.WithAPIKey(""), option.WithHeaderDel("Authorization"))
	}
	if opts.HTTPClient != nil {
		reqOpts = append(reqOpts, option.WithHTTPClient(opts.HTTPClient))
	} else if opts.TokenFile != "" && !opts.AllowInsecureCredentialForwarding {
		// http.Client follows redirects itself; a credential-bearing request
		// must not be redirected down to plaintext.
		reqOpts = append(reqOpts, option.WithHTTPClient(&http.Client{CheckRedirect: httpsOnlyRedirect}))
	}
	return &Model{client: openai.NewClient(reqOpts...), modelID: opts.ModelID}
}

// bearerFromFile returns middleware that sets Authorization from path on every
// request.
//
// Re-reading per request is the point. The file is a projected ServiceAccount
// token, which the kubelet rewrites in place well before expiry; a token read
// once at construction would authenticate until the first rotation and then
// fail permanently, with nothing in this process changing to explain it.
//
// A read failure is returned rather than sent as an empty header, so the cause
// appears as a missing token instead of a bare 401 from the gateway. A plaintext
// destination is refused before the header is set unless the dev escape hatch is
// on, so the credential never travels over http by accident.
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

// ModelID implements [agentcore.Model].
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

// Stream implements [agentcore.Model]. It opens a streaming Chat Completions
// request (with usage reporting enabled), emits text deltas as they arrive,
// then emits one tool call per requested function call and a terminal
// step-finish carrying normalized usage.
func (m *Model) Stream(ctx context.Context, req agentcore.Request) (agentcore.StreamReader, error) {
	params := buildParams(m.modelID, req)

	reqOpts := make([]option.RequestOption, 0, len(req.Headers)+1)
	for k, v := range req.Headers {
		reqOpts = append(reqOpts, option.WithHeader(k, v))
	}
	// Capture the raw response: a misrouted request (e.g. a gateway 404 with a
	// text/plain body) yields an SSE parser that finds no events and ends
	// cleanly — which would otherwise masquerade as a completed, empty,
	// zero-token turn. Empty answers must be errors, not silent successes.
	var httpRes *http.Response
	reqOpts = append(reqOpts, option.WithResponseInto(&httpRes))

	stream := m.client.Chat.Completions.NewStreaming(ctx, params, reqOpts...)

	return agentcore.StreamFunc(func(send agentcore.SendFunc) {
		acc := openai.ChatCompletionAccumulator{}
		sawChunk := false
		finish := ""
		for stream.Next() {
			sawChunk = true
			chunk := stream.Current()
			acc.AddChunk(chunk)
			for _, choice := range chunk.Choices {
				if choice.Index == 0 && choice.FinishReason != "" {
					finish = choice.FinishReason
				}
			}
			if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
				if !send(agentcore.StreamPart{Kind: agentcore.StreamPartTextDelta, Text: chunk.Choices[0].Delta.Content}) {
					return
				}
			}
		}
		if err := stream.Err(); err != nil {
			send(agentcore.StreamPart{Kind: agentcore.StreamPartError, FinishReason: agentcore.FinishError, Err: classify(err, httpRes)})
			return
		}
		if !sawChunk {
			status := "unknown"
			if httpRes != nil {
				status = httpRes.Status
			}
			send(agentcore.StreamPart{
				Kind:         agentcore.StreamPartError,
				FinishReason: agentcore.FinishError,
				Err:          fmt.Errorf("openaicompat: upstream returned no stream events (HTTP %s) — check the base URL routes /chat/completions", status),
			})
			return
		}

		if len(acc.Choices) > 0 {
			for _, tc := range acc.Choices[0].Message.ToolCalls {
				// The accumulator fills the union's fields directly (no raw
				// JSON), so read Function off the union rather than AsFunction().
				if !send(agentcore.StreamPart{
					Kind:     agentcore.StreamPartToolCall,
					ToolCall: &agentcore.ToolCall{ID: tc.ID, Name: tc.Function.Name, Input: json.RawMessage(tc.Function.Arguments)},
				}) {
					return
				}
			}
		}

		send(agentcore.StreamPart{
			Kind:         agentcore.StreamPartStepFinish,
			Usage:        mapUsage(acc.Usage),
			FinishReason: mapFinishReason(finish),
		})
	}, func() { _ = stream.Close() }), nil
}

// classify turns a raw OpenAI-compatible SDK / transport error into an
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
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		return rejected(apiErr.Response, agentcore.ReadErrorBody(apiErr.Response))
	}
	var streamErr *ssestream.StreamError
	if errors.As(err, &streamErr) {
		failure, tooLong := agentcore.ReadProviderFailure(providerName, http.StatusOK, headerOf(res).Get(requestIDHeader), streamErr.Event.Data)
		switch {
		case tooLong:
			return agentcore.NewProviderError(agentcore.ErrClassContextLength, nil, "openaicompat: request exceeds the model context window — trim the conversation history: "+streamSummary, failure)
		case isTransientNetwork(err):
			return agentcore.NewProviderError(agentcore.ErrClassTransient, nil, streamSummary, failure)
		default:
			return agentcore.NewProviderError(agentcore.ErrClassUpstream, nil, streamSummary, failure)
		}
	}
	if res != nil && res.StatusCode >= http.StatusBadRequest {
		if body := agentcore.ReadErrorBody(res); len(body) > 0 {
			return rejected(res, body)
		}
	}
	class := agentcore.ErrClassUpstream
	if isTransientNetwork(err) {
		class = agentcore.ErrClassTransient
	}
	if res != nil && res.StatusCode < http.StatusBadRequest {
		err = errors.New(streamSummary)
	}
	return agentcore.NewModelError(class, 0, err)
}

func rejected(res *http.Response, body []byte) error {
	failure, tooLong := agentcore.ReadProviderFailure(providerName, res.StatusCode, res.Header.Get(requestIDHeader), body)
	class := agentcore.ClassifyStatus(res.StatusCode, tooLong)
	summary := strings.TrimSpace(fmt.Sprintf("OpenAI API error: %d %s", res.StatusCode, http.StatusText(res.StatusCode)))
	if class == agentcore.ErrClassContextLength {
		summary = fmt.Sprintf("openaicompat: request exceeds the model context window (HTTP %d) — trim the conversation history: %s", res.StatusCode, summary)
	}
	return agentcore.NewProviderError(class, res.Header, summary, failure)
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

// mapUsage normalizes Chat Completions usage into [agentcore.Usage].
// prompt_tokens already includes cached tokens, so Input maps to it
// directly; the prompt-token cache breakdown supplies CacheRead/CacheWrite.
func mapUsage(u openai.CompletionUsage) agentcore.Usage {
	return agentcore.Usage{
		Input:      u.PromptTokens,
		Output:     u.CompletionTokens,
		CacheRead:  u.PromptTokensDetails.CachedTokens,
		CacheWrite: u.PromptTokensDetails.CacheWriteTokens,
	}
}

// mapFinishReason maps a Chat Completions finish_reason to a unified reason.
// Envoy AI Gateway sends "context_window_exceeded" for a full context window.
// Another provider can report that as "length", so "length" may mean either.
func mapFinishReason(reason string) agentcore.FinishReason {
	switch reason {
	case "tool_calls", "function_call":
		return agentcore.FinishToolCalls
	case "length":
		return agentcore.FinishLength
	case "context_window_exceeded", "model_context_window_exceeded":
		return agentcore.FinishContextLength
	case "stop":
		return agentcore.FinishStop
	default:
		return agentcore.FinishUnknown
	}
}

func buildParams(modelID string, req agentcore.Request) openai.ChatCompletionNewParams {
	params := openai.ChatCompletionNewParams{
		Model:         shared.ChatModel(modelID),
		StreamOptions: openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)},
	}
	if req.MaxOutputTokens > 0 {
		params.MaxTokens = openai.Int(int64(req.MaxOutputTokens))
	}
	if req.System != "" {
		params.Messages = append(params.Messages, openai.SystemMessage(req.System))
	}
	for _, def := range req.Tools {
		params.Tools = append(params.Tools, toolParam(def))
	}
	for _, msg := range req.Messages {
		params.Messages = append(params.Messages, messageParams(msg)...)
	}
	return params
}

// messageParams converts one [agentcore.Message] into one or more Chat
// Completions message params. A tool-results message expands to one tool
// message per result (Chat Completions requires a message per tool_call_id).
func messageParams(msg agentcore.Message) []openai.ChatCompletionMessageParamUnion {
	switch msg.Role {
	case agentcore.RoleAssistant:
		return []openai.ChatCompletionMessageParamUnion{assistantMessage(msg.Content)}
	case agentcore.RoleTool:
		var out []openai.ChatCompletionMessageParamUnion
		for _, part := range msg.Content {
			if part.Kind == agentcore.ContentToolResult && part.ToolResult != nil {
				out = append(out, openai.ToolMessage(part.ToolResult.Content, part.ToolResult.ToolCallID))
			}
		}
		return out
	default: // RoleUser
		return []openai.ChatCompletionMessageParamUnion{openai.UserMessage(textOf(msg.Content))}
	}
}

// assistantMessage builds an assistant message, attaching any tool calls.
func assistantMessage(content []agentcore.ContentPart) openai.ChatCompletionMessageParamUnion {
	var toolCalls []openai.ChatCompletionMessageToolCallUnionParam
	for _, part := range content {
		if part.Kind == agentcore.ContentToolCall && part.ToolCall != nil {
			toolCalls = append(toolCalls, openai.ChatCompletionMessageToolCallUnionParam{
				OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
					ID: part.ToolCall.ID,
					Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
						Name:      part.ToolCall.Name,
						Arguments: string(part.ToolCall.Input),
					},
				},
			})
		}
	}
	if len(toolCalls) == 0 {
		return openai.AssistantMessage(textOf(content))
	}
	assistant := openai.ChatCompletionAssistantMessageParam{ToolCalls: toolCalls}
	if text := textOf(content); text != "" {
		assistant.Content.OfString = openai.String(text)
	}
	return openai.ChatCompletionMessageParamUnion{OfAssistant: &assistant}
}

func textOf(content []agentcore.ContentPart) string {
	var s string
	for _, part := range content {
		if part.Kind == agentcore.ContentText {
			if s != "" {
				s += " "
			}
			s += part.Text
		}
	}
	return s
}

// toolParam converts a tool definition into a Chat Completions function
// tool, using the raw JSON schema as the function parameters.
func toolParam(def agentcore.ToolDefinition) openai.ChatCompletionToolUnionParam {
	var params shared.FunctionParameters
	if len(def.InputSchema) > 0 {
		_ = json.Unmarshal(def.InputSchema, &params)
	}
	fn := shared.FunctionDefinitionParam{Name: def.Name, Parameters: params}
	if def.Description != "" {
		fn.Description = openai.String(def.Description)
	}
	return openai.ChatCompletionFunctionTool(fn)
}
