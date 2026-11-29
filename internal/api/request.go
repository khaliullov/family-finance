package api

import (
	"strings"

	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/domain"
)

const (
	// DefaultMaxJSONBodyBytes caps JSON request bodies at 1 MiB.
	DefaultMaxJSONBodyBytes = httpx.DefaultMaxJSONBodyBytes
)

// Shared strict decoding and parameter parsing helpers backed by internal/api/httpx.
var (
	DecodeStrictJSON         = httpx.DecodeStrictJSON
	DecodeOptionalStrictJSON = httpx.DecodeOptionalStrictJSON
	ParsePathUUID            = httpx.ParsePathUUID
	ParseOptionalQueryUUID   = httpx.ParseOptionalQueryUUID
	ParseOptionalQueryTime   = httpx.ParseOptionalQueryTime
	ParseTimeRange           = httpx.ParseTimeRange
)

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
