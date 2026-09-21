package openai

import (
	"encoding/json"
	"net/http"
)

// Error type strings as OpenAI emits them.
const (
	ErrTypeInvalidRequest = "invalid_request_error"
	ErrTypeNotFound       = "not_found_error"
	ErrTypeRateLimit      = "rate_limit_error"
	ErrTypeAPI            = "api_error"
	ErrTypeTimeout        = "timeout_error"
	ErrTypeAuthentication = "authentication_error"
)

// ErrorBody is the OpenAI error envelope: {"error": {...}}.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is the inner error object.
type ErrorDetail struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
}

// WriteError writes an OpenAI-shaped error with the given status.
func WriteError(w http.ResponseWriter, status int, typ, msg string, param, code string) {
	body := ErrorBody{Error: ErrorDetail{Message: msg, Type: typ}}
	if param != "" {
		body.Error.Param = &param
	}
	if code != "" {
		body.Error.Code = &code
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
