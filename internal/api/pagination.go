package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultPageLimit is the default bounded page size when limit is omitted.
	DefaultPageLimit = 50
	// MaxPageLimit is the hard upper bound on page size across all list endpoints.
	MaxPageLimit = 100
	// MaxCursorLength bounds encoded cursor tokens to prevent abuse.
	MaxCursorLength = 512
	// CurrentCursorVersion tracks opaque cursor schema compatibility.
	CurrentCursorVersion = 1
)

// KeysetCursor represents a deterministic opaque keyset pagination cursor.
// SortKey binds the cursor to a specific endpoint ordering so cursors cannot be
// replayed across incompatible queries or sort orders.
type KeysetCursor struct {
	Version   int        `json:"v"`
	SortKey   string     `json:"s"`
	ID        uuid.UUID  `json:"id"`
	Timestamp *time.Time `json:"ts,omitempty"`
	Rank      *int       `json:"r,omitempty"`
	Score     *string    `json:"sc,omitempty"`
	Label     *string    `json:"lb,omitempty"`
	Flag      *bool      `json:"fl,omitempty"`
}

// EncodeCursor serializes a KeysetCursor into an opaque base64url token without padding.
func EncodeCursor(c KeysetCursor) (string, error) {
	if c.ID == uuid.Nil || strings.TrimSpace(c.SortKey) == "" {
		return "", BadRequest(CodeInvalidCursor, "invalid pagination cursor state")
	}
	c.Version = CurrentCursorVersion
	if c.Timestamp != nil {
		utc := c.Timestamp.UTC()
		c.Timestamp = &utc
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	if len(encoded) > MaxCursorLength {
		return "", BadRequest(CodeInvalidCursor, "pagination cursor exceeds maximum length")
	}
	return encoded, nil
}

// DecodeCursor validates and decodes an opaque base64url KeysetCursor bound to expectedSortKey.
func DecodeCursor(encoded string, expectedSortKey string) (*KeysetCursor, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > MaxCursorLength {
		return nil, BadRequest(CodeInvalidCursor, "pagination cursor is too long", FieldError{
			Name:   "cursor",
			Reason: "exceeds maximum length",
		})
	}
	raw, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, BadRequest(CodeInvalidCursor, "malformed pagination cursor", FieldError{
			Name:   "cursor",
			Reason: "must be a valid opaque cursor token",
		})
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c KeysetCursor
	if err := dec.Decode(&c); err != nil {
		return nil, BadRequest(CodeInvalidCursor, "malformed pagination cursor", FieldError{
			Name:   "cursor",
			Reason: "invalid cursor structure",
		})
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, BadRequest(CodeInvalidCursor, "malformed pagination cursor", FieldError{
			Name:   "cursor",
			Reason: "trailing cursor data is not allowed",
		})
	}
	if c.Version != CurrentCursorVersion || c.ID == uuid.Nil || c.SortKey != expectedSortKey {
		return nil, BadRequest(CodeInvalidCursor, "pagination cursor does not match this endpoint or version", FieldError{
			Name:   "cursor",
			Reason: "cursor version, identifier, or sort binding is invalid",
		})
	}
	if c.Timestamp != nil {
		utc := c.Timestamp.UTC()
		c.Timestamp = &utc
	}
	return &c, nil
}

// PageParams holds validated bounded pagination parameters parsed from an HTTP request.
type PageParams struct {
	Limit  int
	Cursor *KeysetCursor
}

// ParsePageParams parses and strictly validates ?limit and ?cursor query parameters.
// Clients cannot supply arbitrary sort expressions or unbounded page sizes.
func ParsePageParams(r *http.Request, expectedSortKey string) (PageParams, error) {
	q := r.URL.Query()
	limit := DefaultPageLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > MaxPageLimit {
			return PageParams{}, BadRequest(CodeInvalidPagination, "invalid pagination limit", FieldError{
				Name:   "limit",
				Reason: "must be an integer between 1 and 100",
			})
		}
		limit = parsed
	}

	cursor, err := DecodeCursor(q.Get("cursor"), expectedSortKey)
	if err != nil {
		return PageParams{}, err
	}

	return PageParams{
		Limit:  limit,
		Cursor: cursor,
	}, nil
}

// PageResponse is the standardized envelope for cursor-paginated /api/v1 collections.
type PageResponse[T any] struct {
	Items      []T     `json:"items"`
	Limit      int     `json:"limit"`
	HasMore    bool    `json:"has_more"`
	NextCursor *string `json:"next_cursor,omitempty"`
}

// NewPageResponse guarantees items is serialized as [] (never JSON null).
func NewPageResponse[T any](items []T, limit int, hasMore bool, nextCursor *string) PageResponse[T] {
	if items == nil {
		items = make([]T, 0)
	}
	return PageResponse[T]{
		Items:      items,
		Limit:      limit,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}
}

// MoneyDTO represents an exact monetary value in signed integer minor units with an explicit
// ISO 4217 currency code. Floating-point values are strictly prohibited.
// Sign convention matches internal/domain: negative = outflow/debit, positive = inflow/credit.
type MoneyDTO struct {
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
}

// NewMoneyDTO constructs a validated MoneyDTO without floating-point arithmetic.
func NewMoneyDTO(amountMinor int64, currency string) (MoneyDTO, error) {
	curr, err := ValidateCurrencyInput("currency", currency)
	if err != nil {
		return MoneyDTO{}, err
	}
	return MoneyDTO{
		AmountMinor: amountMinor,
		Currency:    curr,
	}, nil
}
