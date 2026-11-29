package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/domain"
)

const (
	// DefaultMaxJSONBodyBytes caps JSON request bodies at 1 MiB.
	DefaultMaxJSONBodyBytes int64 = 1 << 20
)

// DecodeStrictJSON enforces Content-Type, maximum body size, DisallowUnknownFields,
// and single-document JSON decoding (rejecting empty bodies and trailing tokens).
func DecodeStrictJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxJSONBodyBytes
	}

	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || strings.ToLower(mediaType) != "application/json" {
			return UnsupportedMediaType("Content-Type must be application/json")
		}
	}

	if r.Body == nil {
		return BadRequest(CodeBadRequest, "request body must not be empty")
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return PayloadTooLarge(fmt.Sprintf("request body exceeds maximum allowed size of %d bytes", maxBytes))
		}
		if errors.Is(err, io.EOF) {
			return BadRequest(CodeBadRequest, "request body must not be empty")
		}
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			return BadRequest(CodeBadRequest, "malformed JSON request body")
		}
		var unmarshalTypeErr *json.UnmarshalTypeError
		if errors.As(err, &unmarshalTypeErr) {
			field := unmarshalTypeErr.Field
			if field == "" {
				field = "body"
			}
			return BadRequest(CodeValidationError, "invalid JSON field type", FieldError{
				Name:   field,
				Reason: "unexpected value type",
			})
		}
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			fieldName := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), "\"")
			return BadRequest(CodeUnknownField, "request body contains an unsupported field", FieldError{
				Name:   fieldName,
				Reason: "unknown field is not allowed",
			})
		}
		return BadRequest(CodeBadRequest, "malformed JSON request body")
	}

	// Reject any trailing non-whitespace JSON tokens after the single root document.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return PayloadTooLarge(fmt.Sprintf("request body exceeds maximum allowed size of %d bytes", maxBytes))
		}
		return BadRequest(CodeTrailingData, "request body must contain a single JSON object")
	}

	return nil
}

// ParsePathUUID extracts and validates a UUID path parameter from Go 1.22+ ServeMux patterns.
func ParsePathUUID(r *http.Request, param string) (uuid.UUID, error) {
	raw := strings.TrimSpace(r.PathValue(param))
	if raw == "" {
		return uuid.Nil, BadRequest(CodeInvalidUUID, "missing required identifier", FieldError{
			Name:   param,
			Reason: "must be a valid UUID",
		})
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, BadRequest(CodeInvalidUUID, "invalid UUID path parameter", FieldError{
			Name:   param,
			Reason: "must be a valid non-nil UUID",
		})
	}
	return id, nil
}

// ParseOptionalQueryUUID parses an optional UUID query parameter.
func ParseOptionalQueryUUID(r *http.Request, param string) (*uuid.UUID, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(param))
	if raw == "" {
		return nil, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid UUID query parameter", FieldError{
			Name:   param,
			Reason: "must be a valid non-nil UUID",
		})
	}
	return &id, nil
}

// ParseOptionalQueryTime parses an optional RFC3339 timestamp query parameter and normalizes it to UTC.
func ParseOptionalQueryTime(r *http.Request, param string) (*time.Time, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(param))
	if raw == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, BadRequest(CodeInvalidFilter, "invalid timestamp query parameter", FieldError{
			Name:   param,
			Reason: "must be an RFC3339 timestamp (e.g. 2026-01-15T00:00:00Z)",
		})
	}
	utc := parsed.UTC()
	return &utc, nil
}

// ParseTimeRange parses optional from/to RFC3339 UTC bounds and validates from <= to and optional maxSpan.
func ParseTimeRange(r *http.Request, fromParam, toParam string, maxSpan time.Duration) (from, to *time.Time, err error) {
	from, err = ParseOptionalQueryTime(r, fromParam)
	if err != nil {
		return nil, nil, err
	}
	to, err = ParseOptionalQueryTime(r, toParam)
	if err != nil {
		return nil, nil, err
	}
	if from != nil && to != nil {
		if from.After(*to) {
			return nil, nil, BadRequest(CodeInvalidFilter, "invalid time range", FieldError{
				Name:   fromParam,
				Reason: fromParam + " must not be after " + toParam,
			})
		}
		if maxSpan > 0 && to.Sub(*from) > maxSpan {
			return nil, nil, BadRequest(CodeInvalidFilter, "requested time range exceeds maximum span", FieldError{
				Name:   toParam,
				Reason: "time range exceeds maximum allowed window",
			})
		}
	}
	return from, to, nil
}

// ValidateCurrencyInput validates an ISO 4217 uppercase 3-letter currency code using internal/domain.
func ValidateCurrencyInput(field, currency string) (string, error) {
	upper := strings.ToUpper(strings.TrimSpace(currency))
	if err := domain.ValidateCurrency(upper); err != nil {
		return "", UnprocessableEntity("invalid ISO 4217 currency code", FieldError{
			Name:   field,
			Reason: "must be a supported 3-letter ISO 4217 currency code",
		})
	}
	return upper, nil
}
