package httpx

import (
	"context"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

type requestIDCtxKey struct{}

const (
	// HeaderRequestID is the canonical request correlation header.
	HeaderRequestID = "X-Request-ID"
)

var (
	validRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

	// Redaction patterns for log/error sanitization.
	bearerPattern   = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
	jwtPattern      = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	secretKVPattern = regexp.MustCompile(`(?i)\b(password|passwd|secret|token|refresh_token|access_token|cookie|set-cookie|authorization|psid|wses|session_data|otp)\s*([:=])\s*([^\s,;}"']+)`)
	panPattern      = regexp.MustCompile(`\b(?:\d[ -]?){13,19}\b`)
)

// RequestIDFromContext retrieves the correlation request ID from ctx, if present.
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(requestIDCtxKey{}).(string)
	return v
}

// ContextWithRequestID attaches a correlation request ID to ctx.
func ContextWithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDCtxKey{}, requestID)
}

// SanitizeRequestID returns a validated client request ID or generates a fresh UUIDv4.
func SanitizeRequestID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if validRequestIDPattern.MatchString(trimmed) {
		return trimmed
	}
	return uuid.NewString()
}

// RedactSensitiveString masks bearer tokens, JWTs, secret key-value pairs, and raw card PANs.
func RedactSensitiveString(input string) string {
	if input == "" {
		return ""
	}
	out := bearerPattern.ReplaceAllString(input, "Bearer [REDACTED]")
	out = jwtPattern.ReplaceAllString(out, "[REDACTED_JWT]")
	out = secretKVPattern.ReplaceAllString(out, "${1}${2}[REDACTED]")
	out = panPattern.ReplaceAllStringFunc(out, func(match string) string {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, match)
		if len(digits) < 13 || len(digits) > 19 {
			return match
		}
		return "*" + digits[len(digits)-4:]
	})
	return out
}
