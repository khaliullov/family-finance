package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/database"
)

const (
	// HeaderIdempotencyKey is the HTTP request header carrying a client-supplied idempotency key.
	HeaderIdempotencyKey = "Idempotency-Key"
	// HeaderIdempotencyReplayed is set to "true" on responses served from the persistent idempotency ledger.
	HeaderIdempotencyReplayed = "Idempotency-Replayed"

	// MaxIdempotencyKeyLen caps raw idempotency keys after trimming.
	MaxIdempotencyKeyLen = 128
	// DefaultIdempotencyTTL defines the default 24-hour retention window for committed idempotency records.
	DefaultIdempotencyTTL = 24 * time.Hour

	// Stage 4.3 machine-readable RFC 7807 error codes.
	CodeInvalidIdempotencyKey   = "INVALID_IDEMPOTENCY_KEY"
	CodeIdempotencyConflict     = "IDEMPOTENCY_CONFLICT"
	CodeCategoryArchived        = "CATEGORY_ARCHIVED"
	CodeSystemCategoryImmutable = "SYSTEM_CATEGORY_IMMUTABLE"
	CodeBankTxImmutable         = "BANK_TRANSACTION_IMMUTABLE"
	CodeCategoryCycle           = "CATEGORY_CYCLE"
	CodeCategoryDepthExceeded   = "CATEGORY_DEPTH_EXCEEDED"
	CodeSplitSumMismatch        = "SPLIT_SUM_MISMATCH"
)

// ConflictWithCode constructs a 409 Conflict RFC 7807 APIError with a specific machine-readable code.
func ConflictWithCode(code, detail string) *APIError {
	if code == "" {
		code = CodeConflict
	}
	if detail == "" {
		detail = "request conflicts with current resource state"
	}
	return &APIError{
		Problem: Problem{
			Type:   "https://familyfinance.local/errors/conflict",
			Title:  "Conflict",
			Status: http.StatusConflict,
			Code:   code,
			Detail: detail,
		},
	}
}

// UnprocessableWithCode constructs a 422 Unprocessable Entity RFC 7807 APIError with a specific code.
func UnprocessableWithCode(code, detail string, fields ...FieldError) *APIError {
	if code == "" {
		code = CodeUnprocessableEntity
	}
	if detail == "" {
		detail = "request failed semantic validation"
	}
	return &APIError{
		Problem: Problem{
			Type:          "https://familyfinance.local/errors/unprocessable-entity",
			Title:         "Unprocessable Entity",
			Status:        http.StatusUnprocessableEntity,
			Code:          code,
			Detail:        detail,
			InvalidParams: fields,
		},
	}
}

// ValidateIdempotencyKey trims and validates a raw Idempotency-Key string:
//   - Length 1..128 bytes after trimming
//   - Printable ASCII only (0x21..0x7E) — rejects whitespace, control characters, and non-ASCII
//
// It never echoes the raw key in returned errors so callers/logs cannot leak it.
func ValidateIdempotencyKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", BadRequest(CodeInvalidIdempotencyKey, "Idempotency-Key header is required", FieldError{
			Name:   HeaderIdempotencyKey,
			Reason: "must be provided and non-empty",
		})
	}
	if len(trimmed) > MaxIdempotencyKeyLen {
		return "", BadRequest(CodeInvalidIdempotencyKey, "Idempotency-Key header exceeds maximum length", FieldError{
			Name:   HeaderIdempotencyKey,
			Reason: "must be at most 128 characters",
		})
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b < 0x21 || b > 0x7E {
			return "", BadRequest(CodeInvalidIdempotencyKey, "Idempotency-Key header contains invalid characters", FieldError{
				Name:   HeaderIdempotencyKey,
				Reason: "must contain only printable ASCII characters (0x21-0x7E) without whitespace or control characters",
			})
		}
	}
	return trimmed, nil
}

// ParseIdempotencyKeyHeader extracts, validates, and SHA-256 hashes the Idempotency-Key HTTP header.
// Only the lowercase hex SHA-256 hash is returned so downstream code never logs or persists raw keys.
func ParseIdempotencyKeyHeader(r *http.Request) (keyHash string, err error) {
	if r == nil {
		return "", BadRequest(CodeInvalidIdempotencyKey, "Idempotency-Key header is required", FieldError{
			Name:   HeaderIdempotencyKey,
			Reason: "must be provided",
		})
	}
	vals := r.Header.Values(HeaderIdempotencyKey)
	if len(vals) == 0 {
		return "", BadRequest(CodeInvalidIdempotencyKey, "Idempotency-Key header is required", FieldError{
			Name:   HeaderIdempotencyKey,
			Reason: "must be provided and non-empty",
		})
	}
	if len(vals) > 1 {
		return "", BadRequest(CodeInvalidIdempotencyKey, "duplicate Idempotency-Key headers are not allowed", FieldError{
			Name:   HeaderIdempotencyKey,
			Reason: "must appear at most once",
		})
	}
	trimmed, err := ValidateIdempotencyKey(vals[0])
	if err != nil {
		return "", err
	}
	return HashIdempotencyKey(trimmed), nil
}

// HashIdempotencyKey returns the lowercase hex SHA-256 digest of a validated idempotency key.
func HashIdempotencyKey(validatedKey string) string {
	sum := sha256.Sum256([]byte(validatedKey))
	return hex.EncodeToString(sum[:])
}

// ComputeRequestFingerprint computes an unambiguous SHA-256 hex digest over:
//   - HTTP method (uppercased)
//   - Canonical route/path
//   - Deterministic canonical JSON representation of normalizedBody
//
// Each component is framed with an 8-byte big-endian length prefix to eliminate concatenation ambiguity.
func ComputeRequestFingerprint(method, canonicalPath string, normalizedBody any) (string, error) {
	var bodyBytes []byte
	if normalizedBody != nil {
		var err error
		bodyBytes, err = CanonicalizeJSON(normalizedBody)
		if err != nil {
			return "", fmt.Errorf("canonicalize request body: %w", err)
		}
	}

	h := sha256.New()
	writeLenPrefixed(h, []byte(strings.ToUpper(strings.TrimSpace(method))))
	writeLenPrefixed(h, []byte(strings.TrimSpace(canonicalPath)))
	writeLenPrefixed(h, bodyBytes)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CanonicalizeJSON produces deterministic compact JSON with lexicographically sorted object keys
// and exact json.Number preservation (zero floating-point coercion).
func CanonicalizeJSON(v any) ([]byte, error) {
	var raw []byte
	switch tv := v.(type) {
	case json.RawMessage:
		raw = tv
	case []byte:
		raw = tv
	default:
		var err error
		raw, err = json.Marshal(v)
		if err != nil {
			return nil, err
		}
	}

	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, parsed); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString(val.String())
	case string:
		encoded, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(encoded)
	case []any:
		buf.WriteByte('[')
		for i, elem := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			encKey, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(encKey)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		encoded, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(encoded)
	}
	return nil
}

func writeLenPrefixed(h hash.Hash, b []byte) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(b)
}

func buildIdempotencyAdvisoryLockKey(familyID, userID uuid.UUID, routeKey, keyHash string) string {
	return fmt.Sprintf("%d:%s|%d:%s|%d:%s|%d:%s",
		len(familyID.String()), familyID.String(),
		len(userID.String()), userID.String(),
		len(routeKey), routeKey,
		len(keyHash), keyHash,
	)
}

// IdempotencyOutcome carries either a freshly committed response or a replayed response
// retrieved from public.idempotency_keys.
type IdempotencyOutcome struct {
	StatusCode int
	Body       json.RawMessage
	Replayed   bool
}

// IdempotencyStore manages atomic, crash-safe HTTP idempotency execution backed by PostgreSQL 16.
type IdempotencyStore struct {
	pool *pgxpool.Pool
	ttl  time.Duration
}

// NewIdempotencyStore constructs a persistent IdempotencyStore with a default 24h TTL.
func NewIdempotencyStore(pool *pgxpool.Pool, ttl time.Duration) *IdempotencyStore {
	if ttl <= 0 {
		ttl = DefaultIdempotencyTTL
	}
	return &IdempotencyStore{
		pool: pool,
		ttl:  ttl,
	}
}

// Execute runs fn inside a tenant-and-user-scoped PostgreSQL transaction atomically linked to
// public.idempotency_keys under an exact-scope transaction advisory lock:
//   - Acquires pg_advisory_xact_lock BEFORE any financial mutation lock (Level 0 lock order).
//   - Replays unexpired identical requests (StatusCode + sanitized Body + Replayed=true).
//   - Rejects unexpired mismatched requests with 409 IDEMPOTENCY_CONFLICT.
//   - Deletes expired keys inside the same transaction and executes fresh.
//   - Commits both the financial mutation and idempotency record atomically; failed mutations roll back both.
func (s *IdempotencyStore) Execute(
	ctx context.Context,
	p Principal,
	routeKey, keyHash, requestHash string,
	fn func(tx pgx.Tx) (statusCode int, responseDTO any, err error),
) (IdempotencyOutcome, error) {
	if s == nil || s.pool == nil {
		return IdempotencyOutcome{}, ServiceUnavailable("idempotency store is unavailable")
	}
	if p.FamilyID == uuid.Nil || p.UserID == uuid.Nil {
		return IdempotencyOutcome{}, Unauthorized("authentication and verified family membership required")
	}
	if strings.TrimSpace(routeKey) == "" || len(keyHash) != 64 || len(requestHash) != 64 {
		return IdempotencyOutcome{}, BadRequest(CodeInvalidIdempotencyKey, "invalid idempotency scope parameters")
	}

	ttlSeconds := int64(s.ttl / time.Second)
	if ttlSeconds < 1 {
		ttlSeconds = int64(DefaultIdempotencyTTL / time.Second)
	}

	var outcome IdempotencyOutcome
	err := database.WithFamilyUserTx(ctx, s.pool, p.FamilyID, p.UserID, func(tx pgx.Tx) error {
		// Level 0 lock: serialize concurrent requests targeting the exact same (family, user, route, key)
		// BEFORE acquiring any account or entity locks.
		lockKey := buildIdempotencyAdvisoryLockKey(p.FamilyID, p.UserID, routeKey, keyHash)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
			return fmt.Errorf("acquire idempotency advisory lock: %w", err)
		}

		var (
			existingID    uuid.UUID
			storedReqHash string
			storedStatus  int16
			storedBody    []byte
			isExpired     bool
		)
		err := tx.QueryRow(ctx, `
			SELECT id, request_hash, response_status, response_body, (expires_at <= NOW()) AS is_expired
			FROM public.idempotency_keys
			WHERE family_id = $1
			  AND user_id = $2
			  AND route_key = $3
			  AND key_hash = $4
		`, p.FamilyID, p.UserID, routeKey, keyHash).Scan(
			&existingID, &storedReqHash, &storedStatus, &storedBody, &isExpired,
		)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lookup idempotency key: %w", err)
		}

		if err == nil {
			if !isExpired {
				if storedReqHash != requestHash {
					return ConflictWithCode(
						CodeIdempotencyConflict,
						"idempotency key was already used with a different request payload",
					)
				}
				outcome = IdempotencyOutcome{
					StatusCode: int(storedStatus),
					Body:       json.RawMessage(append([]byte(nil), storedBody...)),
					Replayed:   true,
				}
				return nil
			}

			// Expired key: delete atomically inside the same advisory-locked transaction before re-executing.
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.idempotency_keys
				WHERE family_id = $1 AND id = $2
			`, p.FamilyID, existingID); err != nil {
				return fmt.Errorf("evict expired idempotency key: %w", err)
			}
		}

		statusCode, responseDTO, err := fn(tx)
		if err != nil {
			return err
		}
		if statusCode < 200 || statusCode > 299 {
			return fmt.Errorf("idempotent mutation returned non-2xx status %d", statusCode)
		}

		var bodyBytes []byte
		if statusCode == http.StatusNoContent || responseDTO == nil {
			bodyBytes = []byte("{}")
		} else {
			bodyBytes, err = json.Marshal(responseDTO)
			if err != nil {
				return fmt.Errorf("marshal idempotent response body: %w", err)
			}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO public.idempotency_keys (
				family_id, user_id, route_key, key_hash, request_hash,
				response_status, response_body, expires_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7::jsonb, NOW() + ($8::bigint * INTERVAL '1 second')
			)
		`, p.FamilyID, p.UserID, routeKey, keyHash, requestHash, int16(statusCode), bodyBytes, ttlSeconds); err != nil {
			return fmt.Errorf("persist idempotency key: %w", err)
		}

		outcome = IdempotencyOutcome{
			StatusCode: statusCode,
			Body:       json.RawMessage(bodyBytes),
			Replayed:   false,
		}
		return nil
	})
	if err != nil {
		return IdempotencyOutcome{}, err
	}
	return outcome, nil
}

// PurgeExpired removes up to limit expired idempotency keys for a single family using
// idx_idempotency_keys_expires_at without global table locks.
func (s *IdempotencyStore) PurgeExpired(ctx context.Context, familyID uuid.UUID, limit int) (int64, error) {
	if s == nil || s.pool == nil {
		return 0, ServiceUnavailable("idempotency store is unavailable")
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	var deleted int64
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			DELETE FROM public.idempotency_keys
			WHERE family_id = $1
			  AND id IN (
			      SELECT id
			      FROM public.idempotency_keys
			      WHERE family_id = $1 AND expires_at <= NOW()
			      ORDER BY expires_at ASC
			      LIMIT $2
			  )
		`, familyID, limit)
		if err != nil {
			return fmt.Errorf("purge expired idempotency keys: %w", err)
		}
		deleted = tag.RowsAffected()
		return nil
	})
	return deleted, err
}

// WriteIdempotentResponse writes an IdempotencyOutcome to w, setting Idempotency-Replayed: true on cache hits.
func WriteIdempotentResponse(w http.ResponseWriter, outcome IdempotencyOutcome) {
	if outcome.Replayed {
		w.Header().Set(HeaderIdempotencyReplayed, "true")
	}
	if outcome.StatusCode == http.StatusNoContent {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(outcome.StatusCode)
	_, _ = w.Write(outcome.Body)
	_, _ = w.Write([]byte("\n"))
}
