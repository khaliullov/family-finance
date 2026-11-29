package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/khaliullov/family-finance/internal/account"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

const (
	problemBaseURI = "https://familyfinance.local/errors/"
)

// Stable machine-readable error codes emitted in RFC 7807 Problem responses.
const (
	CodeBadRequest           = "BAD_REQUEST"
	CodeValidationError      = "VALIDATION_ERROR"
	CodeUnknownField         = "UNKNOWN_FIELD"
	CodeTrailingData         = "TRAILING_DATA"
	CodeInvalidUUID          = "INVALID_UUID"
	CodeInvalidCursor        = "INVALID_CURSOR"
	CodeInvalidPagination    = "INVALID_PAGINATION"
	CodeInvalidFilter        = "INVALID_FILTER"
	CodeUnauthorized         = "UNAUTHORIZED"
	CodeForbidden            = "FORBIDDEN"
	CodeNotFound             = "NOT_FOUND"
	CodeConflict             = "CONFLICT"
	CodePayloadTooLarge      = "PAYLOAD_TOO_LARGE"
	CodeUnsupportedMediaType = "UNSUPPORTED_MEDIA_TYPE"
	CodeUnprocessableEntity  = "UNPROCESSABLE_ENTITY"
	CodeRateLimited          = "RATE_LIMITED"
	CodeInternalError        = "INTERNAL_ERROR"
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

// ServiceUnavailable builds a 503 Service Unavailable APIError.
func ServiceUnavailable(detail string) *APIError {
	if detail == "" {
		detail = "service dependency is temporarily unavailable"
	}
	return &APIError{Problem: newProblem(http.StatusServiceUnavailable, "service-unavailable", CodeServiceUnavailable, "Service Unavailable", detail)}
}

// MapDomainError translates domain, transport, and database errors into a safe RFC 7807 Problem.
// It NEVER echoes raw PostgreSQL messages, constraint names, SQL queries, or stack traces.
func MapDomainError(err error) Problem {
	if err == nil {
		return InternalError().Problem
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Problem
	}

	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return PayloadTooLarge("request body exceeds maximum allowed size").Problem
	}

	switch {
	// Authentication & tenant boundary errors
	case errors.Is(err, database.ErrNilFamilyID),
		errors.Is(err, database.ErrNilUserID),
		errors.Is(err, auth.ErrInvalidCredentials),
		errors.Is(err, auth.ErrInvalidToken),
		errors.Is(err, auth.ErrExpiredToken),
		errors.Is(err, auth.ErrUnexpectedAlg),
		errors.Is(err, auth.ErrSessionRevoked),
		errors.Is(err, auth.ErrSessionExpired),
		errors.Is(err, auth.ErrSessionReplayDetected),
		errors.Is(err, auth.ErrSessionNotFound),
		errors.Is(err, auth.ErrUserInactive):
		return Unauthorized("authentication required or session invalid").Problem

	case errors.Is(err, auth.ErrFamilyMembershipNotFound),
		errors.Is(err, account.ErrUnauthorized),
		errors.Is(err, categorizer.ErrRuleForbidden):
		return Forbidden("you do not have permission to perform this action").Problem

	case errors.Is(err, auth.ErrEmailAlreadyExists):
		return Conflict("resource already exists").Problem

	case errors.Is(err, auth.ErrInvalidEmail),
		errors.Is(err, auth.ErrPasswordTooShort),
		errors.Is(err, auth.ErrPasswordTooLong),
		errors.Is(err, auth.ErrMissingRequiredField):
		return BadRequest(CodeValidationError, err.Error()).Problem

	// Not found (intentionally indistinguishable from cross-tenant hidden resources)
	case errors.Is(err, pgx.ErrNoRows),
		errors.Is(err, account.ErrAccountNotFound),
		errors.Is(err, account.ErrCardNotFound),
		errors.Is(err, categorizer.ErrRuleNotFound),
		errors.Is(err, categorizer.ErrCategoryNotFound),
		errors.Is(err, categorizer.ErrAccountNotFound),
		errors.Is(err, categorizer.ErrEntryNotFound),
		errors.Is(err, transfermatch.ErrMatchNotFound),
		errors.Is(err, transfermatch.ErrTransactionNotFound):
		return NotFound("requested resource was not found").Problem

	// Conflicts & state-transition violations
	case errors.Is(err, account.ErrAccountArchived),
		errors.Is(err, account.ErrCardClosed),
		errors.Is(err, account.ErrHasFinancialHistory),
		errors.Is(err, categorizer.ErrManualCategoryLock),
		errors.Is(err, transfermatch.ErrTransactionAlreadyLinked),
		errors.Is(err, transfermatch.ErrInvalidMatchTransition):
		return Conflict(safeConflictMessage(err)).Problem

	// Semantic validation (422)
	case errors.Is(err, categorizer.ErrInvalidRule),
		errors.Is(err, transfermatch.ErrInvalidTransferPair),
		errors.Is(err, transfermatch.ErrInvalidRejectionReason),
		errors.Is(err, transfermatch.ErrNegativeFee),
		errors.Is(err, account.ErrInvalidAccountType),
		errors.Is(err, account.ErrInvalidPaymentSystem),
		errors.Is(err, account.ErrInvalidCardStatus),
		errors.Is(err, account.ErrInvalidMaskedPAN),
		errors.Is(err, account.ErrCrossFamilyReference),
		errors.Is(err, account.ErrInvalidOwner),
		errors.Is(err, account.ErrCurrencyMismatch),
		errors.Is(err, account.ErrInvalidAccountName),
		errors.Is(err, account.ErrInvalidCardName),
		errors.Is(err, domain.ErrInvalidCurrency),
		errors.Is(err, domain.ErrCurrencyMismatch),
		errors.Is(err, domain.ErrOverflow):
		return UnprocessableEntity(safeSemanticMessage(err)).Problem

	// Context timeouts / dependency unavailability
	case errors.Is(err, context.DeadlineExceeded):
		return ServiceUnavailable("request timed out waiting for dependency").Problem
	}

	// Safe SQLSTATE mapping without leaking internal SQL details
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation
			return Conflict("resource conflicts with an existing record").Problem
		case "40001", "40P01": // serialization_failure / deadlock_detected
			return Conflict("concurrent state transition conflict; please retry").Problem
		case "22P02": // invalid_text_representation
			return BadRequest(CodeBadRequest, "invalid identifier or input syntax").Problem
		case "23503", "23514": // foreign_key_violation / check_violation
			return UnprocessableEntity("request violates domain integrity constraints").Problem
		case "57P01", "57P02", "57P03", "53300": // admin_shutdown / cannot_connect_now / too_many_connections
			return ServiceUnavailable("database is temporarily unavailable").Problem
		default:
			return InternalError().Problem
		}
	}

	return InternalError().Problem
}

func safeConflictMessage(err error) string {
	switch {
	case errors.Is(err, account.ErrAccountArchived):
		return "account is archived"
	case errors.Is(err, account.ErrCardClosed):
		return "card is closed"
	case errors.Is(err, account.ErrHasFinancialHistory):
		return "operation is not allowed on an entity with financial history"
	case errors.Is(err, categorizer.ErrManualCategoryLock):
		return "manual category cannot be overwritten automatically"
	case errors.Is(err, transfermatch.ErrTransactionAlreadyLinked):
		return "bank transaction already belongs to an active transfer match"
	case errors.Is(err, transfermatch.ErrInvalidMatchTransition):
		return "invalid transfer match status transition"
	default:
		return "request conflicts with current resource state"
	}
}

func safeSemanticMessage(err error) string {
	switch {
	case errors.Is(err, categorizer.ErrInvalidRule):
		return "invalid categorization rule parameters"
	case errors.Is(err, transfermatch.ErrInvalidTransferPair):
		return "invalid transfer transaction pair"
	case errors.Is(err, transfermatch.ErrInvalidRejectionReason):
		return "rejection reason exceeds maximum length of 500 characters"
	case errors.Is(err, transfermatch.ErrNegativeFee):
		return "transfer fee_minor cannot be negative"
	case errors.Is(err, account.ErrInvalidAccountType):
		return "invalid account type"
	case errors.Is(err, account.ErrInvalidPaymentSystem):
		return "invalid payment system"
	case errors.Is(err, account.ErrInvalidCardStatus):
		return "invalid card status"
	case errors.Is(err, account.ErrInvalidMaskedPAN):
		return "invalid masked PAN format"
	case errors.Is(err, account.ErrCrossFamilyReference):
		return "referenced entity does not belong to the active family"
	case errors.Is(err, account.ErrInvalidOwner):
		return "owner must be an active member of the family"
	case errors.Is(err, account.ErrCurrencyMismatch), errors.Is(err, domain.ErrCurrencyMismatch):
		return "currency mismatch between monetary values"
	case errors.Is(err, domain.ErrInvalidCurrency):
		return "invalid ISO 4217 currency code"
	case errors.Is(err, domain.ErrOverflow):
		return "monetary calculation overflow"
	case errors.Is(err, account.ErrInvalidAccountName):
		return "invalid account name"
	case errors.Is(err, account.ErrInvalidCardName):
		return "invalid card display name"
	default:
		return "request failed semantic validation"
	}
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
		if p.Instance == "" {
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

// WriteError maps err via MapDomainError and writes the resulting RFC 7807 Problem response.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	WriteProblem(w, r, MapDomainError(err))
}

// WriteJSON writes a JSON response with UTF-8 content type.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if payload != nil {
		_ = json.NewEncoder(w).Encode(payload)
	}
}
