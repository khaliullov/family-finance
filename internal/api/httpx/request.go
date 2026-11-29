package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultMaxJSONBodyBytes caps JSON request bodies at 1 MiB.
	DefaultMaxJSONBodyBytes int64 = 1 << 20
	// maxJSONNestingDepth guards recursive JSON token inspection against stack exhaustion.
	maxJSONNestingDepth = 64
)

// DecodeStrictJSON enforces Content-Type, maximum body size, rejection of empty/whitespace/null
// bodies, duplicate or case-colliding JSON object keys, DisallowUnknownFields, and single-document
// JSON decoding (rejecting trailing tokens).
func DecodeStrictJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	return decodeStrictJSON(w, r, maxBytes, dst, false)
}

// DecodeOptionalStrictJSON behaves identically to DecodeStrictJSON when a request body is present,
// but permits a completely empty or whitespace-only request body (leaving dst unchanged).
func DecodeOptionalStrictJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	return decodeStrictJSON(w, r, maxBytes, dst, true)
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any, allowEmpty bool) error {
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
		if allowEmpty {
			return nil
		}
		return BadRequest(CodeBadRequest, "request body must not be empty")
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return PayloadTooLarge(fmt.Sprintf("request body exceeds maximum allowed size of %d bytes", maxBytes))
		}
		return BadRequest(CodeBadRequest, "failed to read request body")
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return BadRequest(CodeBadRequest, "request body must not be empty")
	}

	if bytes.Equal(trimmed, []byte("null")) {
		return BadRequest(CodeBadRequest, "request body must be a JSON object, not null")
	}

	// Validate JSON structure, single root value, and reject duplicate / case-colliding object keys.
	if err := validateSingleJSONNoDuplicateKeys(trimmed); err != nil {
		return err
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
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

	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return BadRequest(CodeTrailingData, "request body must contain a single JSON object")
	}

	return nil
}

// validateSingleJSONNoDuplicateKeys walks the JSON token stream to verify:
// 1. Valid JSON syntax with bounded nesting depth.
// 2. No duplicate or case-colliding keys in any object (prevents encoding/json key smuggling).
// 3. No trailing tokens after the single root JSON value.
func validateSingleJSONNoDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := walkJSONValue(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return BadRequest(CodeTrailingData, "request body must contain a single JSON object")
	}
	return nil
}

func walkJSONValue(dec *json.Decoder, depth int) error {
	if depth > maxJSONNestingDepth {
		return BadRequest(CodeBadRequest, "JSON nesting depth exceeds maximum limit")
	}
	tok, err := dec.Token()
	if err != nil {
		return BadRequest(CodeBadRequest, "malformed JSON request body")
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}

	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return BadRequest(CodeBadRequest, "malformed JSON request body")
			}
			key, ok := keyTok.(string)
			if !ok {
				return BadRequest(CodeBadRequest, "malformed JSON object key")
			}
			norm := strings.ToLower(key)
			if _, exists := seen[norm]; exists {
				return BadRequest(CodeDuplicateKey, "request body contains duplicate JSON object keys", FieldError{
					Name:   key,
					Reason: "duplicate or case-colliding key is not allowed",
				})
			}
			seen[norm] = struct{}{}
			if err := walkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return BadRequest(CodeBadRequest, "malformed JSON request body")
		}
	case '[':
		for dec.More() {
			if err := walkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return BadRequest(CodeBadRequest, "malformed JSON request body")
		}
	default:
		return BadRequest(CodeBadRequest, "malformed JSON request body")
	}
	return nil
}

// ParsePathUUID extracts and validates a non-nil UUID path parameter from Go 1.22+ ServeMux patterns.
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

// ParseOptionalQueryUUID parses an optional non-nil UUID query parameter.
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
