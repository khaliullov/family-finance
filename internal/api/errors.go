package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/khaliullov/family-finance/internal/account"
	"github.com/khaliullov/family-finance/internal/analytics"
	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

// Re-export shared RFC 7807 error codes and types from internal/api/httpx so all packages
// share one canonical error contract without circular imports.
const (
	CodeBadRequest           = httpx.CodeBadRequest
	CodeValidationError      = httpx.CodeValidationError
	CodeUnknownField         = httpx.CodeUnknownField
	CodeTrailingData         = httpx.CodeTrailingData
	CodeDuplicateKey         = httpx.CodeDuplicateKey
	CodeInvalidUUID          = httpx.CodeInvalidUUID
	CodeInvalidCursor        = httpx.CodeInvalidCursor
	CodeInvalidPagination    = httpx.CodeInvalidPagination
	CodeInvalidFilter        = httpx.CodeInvalidFilter
	CodeUnauthorized         = httpx.CodeUnauthorized
	CodeForbidden            = httpx.CodeForbidden
	CodeNotFound             = httpx.CodeNotFound
	CodeMethodNotAllowed     = httpx.CodeMethodNotAllowed
	CodeConflict             = httpx.CodeConflict
	CodePayloadTooLarge      = httpx.CodePayloadTooLarge
	CodeUnsupportedMediaType = httpx.CodeUnsupportedMediaType
	CodeUnprocessableEntity  = httpx.CodeUnprocessableEntity
	CodeRateLimited          = httpx.CodeRateLimited
	CodeInternalError        = httpx.CodeInternalError
	CodeNotImplemented       = httpx.CodeNotImplemented
	CodeServiceUnavailable   = httpx.CodeServiceUnavailable
)

type (
	FieldError = httpx.FieldError
	Problem    = httpx.Problem
	APIError   = httpx.APIError
)

// Constructor aliases backed by internal/api/httpx.
var (
	BadRequest           = httpx.BadRequest
	Unauthorized         = httpx.Unauthorized
	Forbidden            = httpx.Forbidden
	NotFound             = httpx.NotFound
	MethodNotAllowed     = httpx.MethodNotAllowed
	Conflict             = httpx.Conflict
	PayloadTooLarge      = httpx.PayloadTooLarge
	UnsupportedMediaType = httpx.UnsupportedMediaType
	UnprocessableEntity  = httpx.UnprocessableEntity
	TooManyRequests      = httpx.TooManyRequests
	InternalError        = httpx.InternalError
	NotImplemented       = httpx.NotImplemented
	ServiceUnavailable   = httpx.ServiceUnavailable
	WriteProblem         = httpx.WriteProblem
	WriteJSON            = httpx.WriteJSON
)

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
		errors.Is(err, transfermatch.ErrTransactionNotFound),
		errors.Is(err, analytics.ErrTransactionNotFound):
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
	case errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, analytics.ErrServiceUnavailable):
		return ServiceUnavailable("request timed out or dependency is temporarily unavailable").Problem
	case errors.Is(err, analytics.ErrArithmeticOverflow):
		return UnprocessableEntity("monetary aggregation overflow").Problem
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
		case "22001": // string_data_right_truncation
			return UnprocessableEntity("input value exceeds maximum allowed length").Problem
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

// WriteError maps err via MapDomainError and writes the resulting RFC 7807 Problem response.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	WriteProblem(w, r, MapDomainError(err))
}
