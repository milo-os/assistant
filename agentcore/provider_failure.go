package agentcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

const (
	maxErrorBody = 1 << 16
	unlisted     = "other"
)

var requestIDPattern = regexp.MustCompile(`^(req_[A-Za-z0-9]{20,40}|[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12})$`)

// ProviderFailure describes a request a model provider rejected. It never
// holds the provider's own words, which can repeat the prompt or a credential:
// Type, Code and Param are values the providers document, or "other".
type ProviderFailure struct {
	Provider      string
	Status        int
	RequestID     string
	Type          string
	Code          string
	Param         string
	MessageLength int
}

// ReadProviderFailure reads a provider's error body, with or without its
// {"error": ...} envelope. tooLong reports whether the provider said the
// conversation does not fit the model's context window.
func ReadProviderFailure(provider string, status int, requestID string, body []byte) (failure *ProviderFailure, tooLong bool) {
	kind, code, param, message := errorFields(body)
	if requestID != "" && !requestIDPattern.MatchString(requestID) {
		requestID = unlisted
	}
	param, _, _ = strings.Cut(param, "[")
	param, _, _ = strings.Cut(param, ".")
	failure = &ProviderFailure{
		Provider:      provider,
		Status:        status,
		RequestID:     requestID,
		Type:          listed(kind, providerErrorTypes),
		Code:          listed(code, providerErrorCodes),
		Param:         listed(param, providerParams),
		MessageLength: len(message),
	}
	return failure, saysTooLong(kind) || saysTooLong(code) || saysTooLong(message)
}

// NewProviderError builds a [ModelError] for a request the provider rejected.
// summary is the only text it carries.
func NewProviderError(class ErrorClass, header http.Header, summary string, failure *ProviderFailure) *ModelError {
	me := NewModelError(class, RetryAfterFromHeader(header), errors.New(summary))
	me.Provider = failure
	return me
}

// ReadErrorBody returns the start of a rejected request's body, or nil when
// there is none to read.
func ReadErrorBody(res *http.Response) []byte {
	if res == nil || res.Body == nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxErrorBody))
	if err != nil {
		return nil
	}
	return body
}

func errorFields(body []byte) (kind, code, param, message string) {
	var parsed any
	if json.Unmarshal(body, &parsed) != nil {
		return "", "", "", string(body)
	}
	fields, ok := parsed.(map[string]any)
	if !ok {
		return "", "", "", fieldText(parsed)
	}
	switch inner := fields["error"].(type) {
	case nil:
	case map[string]any:
		fields = inner
	default:
		return "", "", "", fieldText(inner)
	}
	code = fieldText(fields["code"])
	if details, ok := fields["details"].(map[string]any); ok && code == "" {
		code = fieldText(details["error_code"])
	}
	return fieldText(fields["type"]), code, fieldText(fields["param"]), fieldText(fields["message"])
}

func fieldText(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func saysTooLong(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "context_length_exceeded") ||
		strings.Contains(text, "maximum context length") ||
		strings.Contains(text, "prompt is too long") ||
		strings.Contains(text, "exceed context limit") ||
		strings.Contains(text, "exceeds the maximum number of tokens allowed")
}

func listed(value string, known map[string]bool) string {
	if value == "" || known[value] {
		return value
	}
	return unlisted
}

func setOf(values ...string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return set
}

var providerErrorTypes = setOf(
	"api_error", "authentication_error", "billing_error", "conflict_error",
	"invalid_request_error", "not_found_error", "overloaded_error",
	"permission_error", "rate_limit_error", "request_too_large", "timeout_error",
	"insufficient_quota", "server_error", "service_unavailable_error",
	"AccessDeniedException", "InternalServerException", "ModelErrorException",
	"ModelNotReadyException", "ModelStreamErrorException", "ModelTimeoutException",
	"ResourceNotFoundException", "ServiceUnavailableException",
	"ThrottlingException", "ValidationException",
	"internalServerException", "modelStreamErrorException",
	"serviceUnavailableException", "throttlingException", "validationException",
)

var providerErrorCodes = setOf(
	"400", "401", "402", "403", "404", "408", "409", "413", "422", "424", "429",
	"500", "502", "503", "504", "529",
	"api_key_spend_limit_exceeded", "context_length_exceeded",
	"credit_balance_exhausted", "enforced_spend_limit_reached",
	"insufficient_quota", "invalid_api_key",
	"invalid_json_schema", "invalid_prompt", "misalignment_policy_violation",
	"model_not_found", "organization_spend_limit_exceeded",
	"organization_usage_limit_exceeded", "project_spend_limit_exceeded",
	"rate_limit_exceeded", "schema_compilation_rate_limit_exceeded",
	"server_error", "server_is_overloaded", "slow_down", "unsupported_parameter",
)

var providerParams = setOf(
	"max_completion_tokens", "max_tokens", "messages", "model", "stream",
	"stream_options", "temperature", "tool_choice", "tools", "top_p",
)
