package httpx

import (
	"encoding/json"
	"net/http"
)

const problemBaseURI = "https://familyfinance.local/errors/"

// Stable machine-readable error codes emitted in RFC 7807 Problem responses.
const (
	CodeBadRequest           = "BAD_REQUEST"
	CodeValidationError      = "VALIDATION_ERROR"
	CodeUnknownField         = "UNKNOWN_FIELD"
	CodeTrailingData         = "TRAILING_DATA"
	CodeDuplicateKey         = "DUPLICATE_KEY"
	CodeInvalidUUID          = "INVALID_UUID"
	CodeInvalidCursor        = "INVALID_CURSOR"
	CodeInvalidPagination    = "INVALID_PAGINATION"
	CodeInvalidFilter        = "INVALID_FILTER"
	CodeUnauthorized         = "UNAUTHORIZED"
	CodeForbidden            = "FORBIDDEN"
	CodeNotFound             = "NOT_FOUND"
	CodeMethodNotAllowed     = "METHOD_NOT_ALLOWED"
	CodeConflict             = "CONFLICT"
	CodePayloadTooLarge      = "PAYLOAD_TOO_LARGE"
	CodeUnsupportedMediaType = "UNSUPPORTED_MEDIA_TYPE"
	CodeUnprocessableEntity  = "UNPROCESSABLE_ENTITY"
	CodeRateLimited          = "RATE_LIMITED"
	CodeInternalError        = "INTERNAL_ERROR"
	CodeNotImplemented       = "NOT_IMPLEMENTED"
	CodeServiceUnavailable   = "SERVICE_UNAVAILABLE"
)

// FieldError describes a single validation failure on a request parameter or JSON field.
type FieldError struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Problem represents an RFC 7807 application/problem+json HTTP error response.
type Problem struct {
	Type          string       `json:"type"`
	Title         string       `json:"title"`
	Status        int          `json:"status"`
	Code          string       `json:"code"`
	Detail        string       `json:"detail,omitempty"`
	Instance      string       `json:"instance,omitempty"`
	RequestID     string       `json:"request_id,omitempty"`
	InvalidParams []FieldError `json:"invalid_params,omitempty"`
}

// APIError is a typed HTTP-layer error that carries a safe RFC 7807 Problem payload.
type APIError struct {
	Problem Problem
}

func (e *APIError) Error() string {
	if e.Problem.Detail != "" {
		return e.Problem.Detail
	}
	return e.Problem.Title
}

func newProblem(status int, slug, code, title, detail string, fields ...FieldError) Problem {
	return Problem{
		Type:          problemBaseURI + slug,
		Title:         title,
		Status:        status,
		Code:          code,
		Detail:        detail,
		InvalidParams: fields,
	}
}

// BadRequest builds a 400 Bad Request APIError.
func BadRequest(code, detail string, fields ...FieldError) *APIError {
	if code == "" {
		code = CodeBadRequest
	}
	return &APIError{Problem: newProblem(http.StatusBadRequest, "bad-request", code, "Bad Request", detail, fields...)}
}

// Unauthorized builds a 401 Unauthorized APIError.
func Unauthorized(detail string) *APIError {
	if detail == "" {
		detail = "authentication required"
	}
	return &APIError{Problem: newProblem(http.StatusUnauthorized, "unauthorized", CodeUnauthorized, "Unauthorized", detail)}
}

// Forbidden builds a 403 Forbidden APIError.
func Forbidden(detail string) *APIError {
	if detail == "" {
		detail = "access to this resource or action is forbidden"
	}
	return &APIError{Problem: newProblem(http.StatusForbidden, "forbidden", CodeForbidden, "Forbidden", detail)}
}

// NotFound builds a 404 Not Found APIError.
func NotFound(detail string) *APIError {
	if detail == "" {
		detail = "requested resource was not found"
	}
	return &APIError{Problem: newProblem(http.StatusNotFound, "not-found", CodeNotFound, "Not Found", detail)}
}

// MethodNotAllowed builds a 405 Method Not Allowed APIError.
func MethodNotAllowed(detail string) *APIError {
	if detail == "" {
		detail = "HTTP method is not allowed for this endpoint"
	}
	return &APIError{Problem: newProblem(http.StatusMethodNotAllowed, "method-not-allowed", CodeMethodNotAllowed, "Method Not Allowed", detail)}
}

// Conflict builds a 409 Conflict APIError.
func Conflict(detail string) *APIError {
	if detail == "" {
		detail = "request conflicts with current resource state"
	}
	return &APIError{Problem: newProblem(http.StatusConflict, "conflict", CodeConflict, "Conflict", detail)}
}

// PayloadTooLarge builds a 413 Payload Too Large APIError.
func PayloadTooLarge(detail string) *APIError {
	if detail == "" {
		detail = "request body exceeds maximum allowed size"
	}
	return &APIError{Problem: newProblem(http.StatusRequestEntityTooLarge, "payload-too-large", CodePayloadTooLarge, "Payload Too Large", detail)}
}

// UnsupportedMediaType builds a 415 Unsupported Media Type APIError.
func UnsupportedMediaType(detail string) *APIError {
	if detail == "" {
		detail = "Content-Type must be application/json"
	}
	return &APIError{Problem: newProblem(http.StatusUnsupportedMediaType, "unsupported-media-type", CodeUnsupportedMediaType, "Unsupported Media Type", detail)}
}

// UnprocessableEntity builds a 422 Unprocessable Entity APIError.
func UnprocessableEntity(detail string, fields ...FieldError) *APIError {
	if detail == "" {
		detail = "request failed semantic validation"
	}
	return &APIError{Problem: newProblem(http.StatusUnprocessableEntity, "unprocessable-entity", CodeUnprocessableEntity, "Unprocessable Entity", detail, fields...)}
}

// TooManyRequests builds a 429 Too Many Requests APIError.
func TooManyRequests(detail string) *APIError {
	if detail == "" {
		detail = "rate limit exceeded; please retry later"
	}
	return &APIError{Problem: newProblem(http.StatusTooManyRequests, "rate-limited", CodeRateLimited, "Too Many Requests", detail)}
}

// InternalError builds a generic 500 Internal Server Error APIError without leaking internal state.
func InternalError() *APIError {
	return &APIError{Problem: newProblem(http.StatusInternalServerError, "internal-error", CodeInternalError, "Internal Server Error", "an unexpected internal error occurred")}
}

// NotImplemented builds a 501 Not Implemented APIError.
func NotImplemented(detail string) *APIError {
	if detail == "" {
		detail = "requested capability is not implemented"
	}
	return &APIError{Problem: newProblem(http.StatusNotImplemented, "not-implemented", CodeNotImplemented, "Not Implemented", detail)}
}

// ServiceUnavailable builds a 503 Service Unavailable APIError.
func ServiceUnavailable(detail string) *APIError {
	if detail == "" {
		detail = "service dependency is temporarily unavailable"
	}
	return &APIError{Problem: newProblem(http.StatusServiceUnavailable, "service-unavailable", CodeServiceUnavailable, "Service Unavailable", detail)}
}

// WriteProblem serializes an RFC 7807 Problem response with Content-Type application/problem+json.
func WriteProblem(w http.ResponseWriter, r *http.Request, p Problem) {
	if p.Status == 0 {
		p.Status = http.StatusInternalServerError
	}
	if p.Type == "" {
		p.Type = problemBaseURI + "internal-error"
	}
	if p.Code == "" {
		p.Code = CodeInternalError
	}
	if r != nil {
		if p.Instance == "" && r.URL != nil {
			p.Instance = r.URL.Path
		}
		if p.RequestID == "" {
			p.RequestID = RequestIDFromContext(r.Context())
		}
	}
	w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}

// WriteAPIError writes an *APIError as an RFC 7807 Problem response.
func WriteAPIError(w http.ResponseWriter, r *http.Request, err *APIError) {
	if err == nil {
		WriteProblem(w, r, InternalError().Problem)
		return
	}
	WriteProblem(w, r, err.Problem)
}

// WriteJSON writes a JSON response with UTF-8 content type.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if payload != nil {
		_ = json.NewEncoder(w).Encode(payload)
	}
}
