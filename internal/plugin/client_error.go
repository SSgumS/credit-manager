package plugin

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/yuluo688/credit-manager/internal/service"
	"github.com/yuluo688/credit-manager/internal/store"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// clientRejection is a customer-facing refusal. Its Error text is the JSON body
// CPA forwards unchanged, and StatusCode is the HTTP status it must answer
// with. Both the executor envelope and the stream-close detail carry them.
type clientRejection struct {
	status  int
	errType string
	code    string
	message string
	// rawBody is a provider's own JSON error body, forwarded unchanged.
	rawBody string
}

func (r *clientRejection) Error() string {
	if r.rawBody != "" {
		return r.rawBody
	}
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": r.message, "type": r.errType, "code": r.code},
	})
	return string(body)
}

func (r *clientRejection) StatusCode() int { return r.status }

func newClientRejection(status int, code, message string) *clientRejection {
	errType := code
	switch status {
	case http.StatusUnauthorized:
		errType = "authentication_error"
	case http.StatusInternalServerError:
		errType = "server_error"
	}
	return &clientRejection{status: status, errType: errType, code: code, message: message}
}

func invalidAPIKeyRejection() *clientRejection {
	return newClientRejection(http.StatusUnauthorized, "invalid_api_key", "Invalid API key")
}

// internalRejection hides server details from the client; the cause is logged.
func internalRejection(operation string, cause error) *clientRejection {
	log.Printf("credit-manager: %s: %v", operation, cause)
	return newClientRejection(http.StatusInternalServerError, "internal_server_error", "internal server error")
}

// upstreamStatusRejection answers a nested host call that failed with a genuine
// HTTP status. A provider's JSON error body passes through unchanged; anything
// unstructured (transport errors such as `Post "http://127.0.0.1:1/v1": EOF`)
// is logged and replaced by a generic body, because it names internal hosts.
func upstreamStatusRejection(status int, message string) *clientRejection {
	message = strings.TrimSpace(message)
	if isJSONObject(message) {
		return &clientRejection{status: status, errType: "upstream_error", code: "upstream_error", message: message, rawBody: message}
	}
	if status >= http.StatusInternalServerError {
		if message != "" {
			log.Printf("credit-manager: upstream status %d: %s", status, message)
		}
		if status == http.StatusInternalServerError {
			return newClientRejection(status, "internal_server_error", "internal server error")
		}
		return newClientRejection(status, "upstream_error", "upstream request failed")
	}
	if len([]rune(message)) > 512 {
		message = string([]rune(message)[:512])
	}
	if message == "" {
		message = http.StatusText(status)
	}
	return newClientRejection(status, "upstream_error", message)
}

// requestTooLargeRejection answers a nested 413. A provider's JSON error body
// passes through unchanged, as upstreamStatusRejection does; any other message
// is typed as request_too_large.
func requestTooLargeRejection(message string) *clientRejection {
	message = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(message), "host_call_failed:"))
	if isJSONObject(message) {
		return upstreamStatusRejection(http.StatusRequestEntityTooLarge, message)
	}
	return newClientRejection(http.StatusRequestEntityTooLarge, "request_too_large", message)
}

// hostErrorJSONBody extracts a provider's structured JSON error from a nested
// host failure that carries no HTTP status (the host prefixes it with
// "host_call_failed: ").
func hostErrorJSONBody(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	message := strings.TrimSpace(terminatedRequestMessage(err))
	message = strings.TrimSpace(strings.TrimPrefix(message, "host_call_failed:"))
	if isJSONObject(message) {
		return message, true
	}
	return "", false
}

func isJSONObject(text string) bool {
	return strings.HasPrefix(text, "{") && json.Valid([]byte(text))
}

func concurrencyRejection(cause error) *clientRejection {
	message := "maximum concurrent requests reached"
	if cause != nil {
		message = cause.Error()
	}
	return newClientRejection(http.StatusTooManyRequests, "concurrency_limit_exceeded", message)
}

// classifyIdentityError maps a failed key resolution. Only a key the caller
// can fix is a 401; storage failures stay internal.
func classifyIdentityError(err error) *clientRejection {
	switch {
	case errors.Is(err, store.ErrPluginKeyNotFound), errors.Is(err, store.ErrPluginKeyDisabled),
		errors.Is(err, store.ErrPluginKeyRevoked), errors.Is(err, store.ErrPluginKeyExpired),
		errors.Is(err, store.ErrCallerNotFound), errors.Is(err, store.ErrCallerDisabled),
		errors.Is(err, store.ErrInvalidArgument):
		return invalidAPIKeyRejection()
	default:
		return internalRejection("resolve identity", err)
	}
}

// classifyAdmissionError maps a refused reservation or auth admission.
func classifyAdmissionError(err error) *clientRejection {
	switch {
	case errors.Is(err, store.ErrModelNotAllowed):
		return newClientRejection(http.StatusForbidden, "model_not_allowed", err.Error())
	case errors.Is(err, store.ErrModelDisabled):
		return newClientRejection(http.StatusForbidden, "model_disabled", err.Error())
	case errors.Is(err, store.ErrInsufficientQuota):
		return newClientRejection(http.StatusTooManyRequests, "insufficient_quota", err.Error())
	case errors.Is(err, store.ErrDailyQuotaExceeded), errors.Is(err, store.ErrWeeklyQuotaExceeded), errors.Is(err, store.ErrMonthlyQuotaExceeded):
		return newClientRejection(http.StatusTooManyRequests, "quota_exceeded", err.Error())
	case errors.Is(err, store.ErrDailyTokenLimitExceeded), errors.Is(err, store.ErrWeeklyTokenLimitExceeded),
		errors.Is(err, store.ErrMonthlyTokenLimitExceeded), errors.Is(err, store.ErrTotalTokenLimitExceeded):
		return newClientRejection(http.StatusTooManyRequests, "token_limit_exceeded", err.Error())
	case errors.Is(err, store.ErrConcurrentLimit):
		return concurrencyRejection(err)
	case errors.Is(err, store.ErrPluginKeyNotFound), errors.Is(err, store.ErrPluginKeyDisabled),
		errors.Is(err, store.ErrPluginKeyRevoked), errors.Is(err, store.ErrPluginKeyExpired):
		return invalidAPIKeyRejection()
	default:
		return internalRejection("admission", err)
	}
}

// rejectionEnvelope answers an executor call. The request_scoped code keeps
// CPA from treating one customer's refusal as a credential failure.
func rejectionEnvelope(r *clientRejection) []byte {
	return errorEnvelopeWithStatus(requestScopedErrorCode, r.Error(), r.status)
}

// rejectionInterceptResponse terminates an intercepted request with the same body.
func rejectionInterceptResponse(r *clientRejection) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{
		Terminate:    true,
		StatusCode:   r.status,
		ResponseBody: []byte(r.Error()),
	}
}

// rejectedSummaryPrefix keeps the ledger categories the management lookup
// already understands for rows written when a reservation is refused.
func rejectedSummaryPrefix(err error) string {
	if errors.Is(err, store.ErrModelNotAllowed) {
		return "model_not_allowed"
	}
	return "limit_rejected"
}

// classifyPlanError maps a failed reserve-plan build. Only conditions the
// caller can act on get a client status; the rest is a generic 500.
func classifyPlanError(err error) *clientRejection {
	switch {
	case errors.Is(err, store.ErrModelDisabled):
		return newClientRejection(http.StatusForbidden, "model_disabled", err.Error())
	case errors.Is(err, service.ErrModelUnpriced):
		return newClientRejection(http.StatusForbidden, "model_not_allowed", "model is not available")
	case errors.Is(err, service.ErrInvalidRequest):
		return newClientRejection(http.StatusBadRequest, "invalid_request_error", "invalid request")
	case errors.Is(err, service.ErrRequestTooLarge):
		return newClientRejection(http.StatusRequestEntityTooLarge, "request_too_large", "request token estimate exceeds the configured maximum")
	default:
		return internalRejection("build reserve plan", err)
	}
}

// planRejectedSummary keeps the ledger categories the management lookup knows.
func planRejectedSummary(err error) string {
	if errors.Is(err, store.ErrModelDisabled) {
		return "model_disabled"
	}
	return "reserve_rejected"
}
