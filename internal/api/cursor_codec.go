package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/api/httpx"
)

// SignedCursorPayload is the opaque JSON payload encoded inside an HMAC-signed keyset cursor.
// FilterHash cryptographically binds the cursor to the authenticated family_id AND the normalized
// filter parameters so cursors cannot be replayed across families, filters, or endpoints.
type SignedCursorPayload struct {
	Version    int       `json:"v"`
	SortKey    string    `json:"s"`
	FilterHash string    `json:"fh"`
	EventTime  time.Time `json:"ts"`
	TieID      string    `json:"id"`
	Kind       string    `json:"k,omitempty"`
}

// SignedCursorCodec signs and validates tamper-resistant keyset pagination cursors using HMAC-SHA256.
type SignedCursorCodec struct {
	key []byte
}

// NewSignedCursorCodec derives a dedicated cursor MAC key from secret using SHA-256 domain separation.
// If secret is empty (e.g., isolated unit tests), an ephemeral 32-byte random key is generated.
func NewSignedCursorCodec(secret string) *SignedCursorCodec {
	if strings.TrimSpace(secret) != "" {
		sum := sha256.Sum256([]byte("family-finance:cursor-hmac:v1:" + secret))
		return &SignedCursorCodec{key: sum[:]}
	}
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return &SignedCursorCodec{key: k}
}

// ComputeFilterBinding computes a truncated SHA-256 fingerprint binding familyID and canonical filter string.
func ComputeFilterBinding(familyID uuid.UUID, canonicalFilters string) string {
	h := sha256.Sum256([]byte(familyID.String() + "|" + canonicalFilters))
	return hex.EncodeToString(h[:16])
}

// Encode serializes and HMAC-signs payload into "<base64url(payload)>.<base64url(mac)>".
func (c *SignedCursorCodec) Encode(payload SignedCursorPayload) (string, error) {
	if strings.TrimSpace(payload.SortKey) == "" || strings.TrimSpace(payload.TieID) == "" || strings.TrimSpace(payload.FilterHash) == "" {
		return "", httpx.BadRequest(httpx.CodeInvalidCursor, "invalid cursor state")
	}
	payload.Version = CurrentCursorVersion
	payload.EventTime = payload.EventTime.UTC()

	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(raw)

	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(encodedPayload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	token := encodedPayload + "." + sig
	if len(token) > MaxCursorLength {
		return "", httpx.BadRequest(httpx.CodeInvalidCursor, "pagination cursor exceeds maximum length")
	}
	return token, nil
}

// Decode verifies length, HMAC signature, JSON structure, version, sort key, and family+filter binding.
func (c *SignedCursorCodec) Decode(token, expectedSortKey, expectedFilterHash string) (*SignedCursorPayload, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > MaxCursorLength {
		return nil, httpx.BadRequest(httpx.CodeInvalidCursor, "pagination cursor exceeds maximum length", httpx.FieldError{
			Name:   "cursor",
			Reason: "exceeds maximum allowed length",
		})
	}

	parts := strings.Split(trimmed, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, httpx.BadRequest(httpx.CodeInvalidCursor, "malformed pagination cursor", httpx.FieldError{
			Name:   "cursor",
			Reason: "must be a valid opaque signed cursor token",
		})
	}

	gotMAC, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, httpx.BadRequest(httpx.CodeInvalidCursor, "malformed pagination cursor signature", httpx.FieldError{
			Name:   "cursor",
			Reason: "invalid cursor signature encoding",
		})
	}

	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(parts[0]))
	expectedMAC := mac.Sum(nil)
	if !hmac.Equal(gotMAC, expectedMAC) {
		return nil, httpx.BadRequest(httpx.CodeInvalidCursor, "invalid or tampered pagination cursor", httpx.FieldError{
			Name:   "cursor",
			Reason: "cursor signature verification failed",
		})
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, httpx.BadRequest(httpx.CodeInvalidCursor, "malformed pagination cursor payload", httpx.FieldError{
			Name:   "cursor",
			Reason: "invalid cursor payload encoding",
		})
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var payload SignedCursorPayload
	if err := dec.Decode(&payload); err != nil {
		return nil, httpx.BadRequest(httpx.CodeInvalidCursor, "malformed pagination cursor structure", httpx.FieldError{
			Name:   "cursor",
			Reason: "invalid cursor structure",
		})
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, httpx.BadRequest(httpx.CodeInvalidCursor, "malformed pagination cursor structure", httpx.FieldError{
			Name:   "cursor",
			Reason: "trailing cursor data is not allowed",
		})
	}

	if payload.Version != CurrentCursorVersion ||
		payload.SortKey != expectedSortKey ||
		payload.FilterHash != expectedFilterHash ||
		payload.EventTime.IsZero() ||
		strings.TrimSpace(payload.TieID) == "" {
		return nil, httpx.BadRequest(httpx.CodeInvalidCursor, "pagination cursor does not match the active tenant, endpoint, or filters", httpx.FieldError{
			Name:   "cursor",
			Reason: "cursor version, tenant binding, sort key, or filter binding mismatch",
		})
	}

	payload.EventTime = payload.EventTime.UTC()
	return &payload, nil
}
