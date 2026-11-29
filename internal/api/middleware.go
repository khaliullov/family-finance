package api

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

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
	secretKVPattern = regexp.MustCompile(`(?i)\b(password|passwd|secret|token|refresh_token|access_token|cookie|set-cookie|authorization|psid|wses|session_data)\s*([:=])\s*([^\s,;}"']+)`)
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

// Chain applies middleware in outer-to-inner order so mws[0] runs first.
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	wrapped := h
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			wrapped = mws[i](wrapped)
		}
	}
	return wrapped
}

// RequestIDMiddleware ensures every HTTP request carries a validated X-Request-ID header and context value.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := SanitizeRequestID(r.Header.Get(HeaderRequestID))
		w.Header().Set(HeaderRequestID, reqID)
		ctx := ContextWithRequestID(r.Context(), reqID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// SecurityHeadersMiddleware applies baseline HTTP security headers to API responses.
func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		// Apply strict non-HTML CSP to JSON API endpoints; preserve embedded diagnostic UI pages.
		if !isDiagnosticUIPath(r.URL.Path) {
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

func isDiagnosticUIPath(path string) bool {
	return path == "/web/connections" || path == "/connections/ui" || path == "/api/v1/connections/ui"
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wroteHeader {
		sr.status = code
		sr.wroteHeader = true
		sr.ResponseWriter.WriteHeader(code)
	}
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if !sr.wroteHeader {
		sr.WriteHeader(http.StatusOK)
	}
	n, err := sr.ResponseWriter.Write(b)
	sr.bytes += n
	return n, err
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

// RecoveryMiddleware catches panics in downstream handlers and responds with a safe RFC 7807 500 error.
func RecoveryMiddleware(logger *slog.Logger) func(http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				if rec := recover(); rec != nil {
					logger.Error("http handler panic recovered",
						slog.String("request_id", RequestIDFromContext(r.Context())),
						slog.String("method", r.Method),
						slog.String("path", r.URL.Path),
					)
					if !sr.wroteHeader {
						WriteProblem(sr, r, InternalError().Problem)
					}
				}
			}()
			next.ServeHTTP(sr, r)
		})
	}
}

// RequestLoggingMiddleware emits structured request logs without logging headers, cookies,
// query strings, tokens, PANs, or raw request/response bodies.
func RequestLoggingMiddleware(logger *slog.Logger) func(http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(sr, r)
			duration := time.Since(start)

			level := slog.LevelInfo
			if sr.status >= 500 {
				level = slog.LevelError
			} else if sr.status >= 400 {
				level = slog.LevelWarn
			}

			logger.Log(r.Context(), level, "http_request",
				slog.String("request_id", RequestIDFromContext(r.Context())),
				slog.String("method", r.Method),
				slog.String("path", RedactSensitiveString(r.URL.Path)),
				slog.Int("status", sr.status),
				slog.Int("bytes", sr.bytes),
				slog.Int64("duration_ms", duration.Milliseconds()),
			)
		})
	}
}

// TimeoutMiddleware bounds the request context lifetime for non-streaming endpoints.
func TimeoutMiddleware(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if timeout <= 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// CORSMiddleware enforces an explicit origin allowlist. Wildcard '*' origins are strictly
// ignored and never emitted for authenticated APIs.
func CORSMiddleware(allowedOrigins []string) func(http.Handler) http.Handler {
	allowSet := make(map[string]struct{}, len(allowedOrigins))
	for _, raw := range allowedOrigins {
		origin := strings.TrimSpace(raw)
		if origin == "" || origin == "*" {
			continue
		}
		allowSet[origin] = struct{}{}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(allowSet) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			if origin != "" {
				w.Header().Add("Vary", "Origin")
				if _, ok := allowSet[origin]; ok {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
					w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Family-ID, X-Request-ID, Idempotency-Key")
					w.Header().Set("Access-Control-Expose-Headers", "X-Request-ID, Retry-After")
					w.Header().Set("Access-Control-Max-Age", "300")
					if r.Method == http.MethodOptions {
						w.WriteHeader(http.StatusNoContent)
						return
					}
				} else if r.Method == http.MethodOptions {
					w.WriteHeader(http.StatusForbidden)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
