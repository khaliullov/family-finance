package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/khaliullov/family-finance/internal/account"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

func TestDecodeStrictJSON(t *testing.T) {
	type payload struct {
		Name        string `json:"name"`
		AmountMinor int64  `json:"amount_minor"`
	}

	tests := []struct {
		name        string
		contentType string
		body        string
		maxBytes    int64
		wantStatus  int
		wantCode    string
	}{
		{
			name:        "valid json",
			contentType: "application/json; charset=utf-8",
			body:        `{"name":"groceries","amount_minor":-15000}`,
			maxBytes:    1024,
			wantStatus:  0,
		},
		{
			name:        "empty body rejected",
			contentType: "application/json",
			body:        ``,
			maxBytes:    1024,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeBadRequest,
		},
		{
			name:        "malformed json rejected",
			contentType: "application/json",
			body:        `{"name":"groceries"`,
			maxBytes:    1024,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeBadRequest,
		},
		{
			name:        "unknown field rejected",
			contentType: "application/json",
			body:        `{"name":"groceries","family_id":"forged"}`,
			maxBytes:    1024,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeUnknownField,
		},
		{
			name:        "trailing json document rejected",
			contentType: "application/json",
			body:        `{"name":"a","amount_minor":1}{"name":"b"}`,
			maxBytes:    1024,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeTrailingData,
		},
		{
			name:        "wrong type rejected",
			contentType: "application/json",
			body:        `{"name":"a","amount_minor":"12.34"}`,
			maxBytes:    1024,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeValidationError,
		},
		{
			name:        "oversized body rejected with 413",
			contentType: "application/json",
			body:        `{"name":"` + strings.Repeat("x", 200) + `"}`,
			maxBytes:    64,
			wantStatus:  http.StatusRequestEntityTooLarge,
			wantCode:    CodePayloadTooLarge,
		},
		{
			name:        "unsupported content type rejected with 415",
			contentType: "text/plain",
			body:        `{"name":"a"}`,
			maxBytes:    1024,
			wantStatus:  http.StatusUnsupportedMediaType,
			wantCode:    CodeUnsupportedMediaType,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/test", strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			rec := httptest.NewRecorder()
			var dst payload
			err := DecodeStrictJSON(rec, req, tc.maxBytes, &dst)
			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				if dst.Name != "groceries" || dst.AmountMinor != -15000 {
					t.Fatalf("unexpected decoded payload: %+v", dst)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error with status %d, got nil", tc.wantStatus)
			}
			p := MapDomainError(err)
			if p.Status != tc.wantStatus {
				t.Errorf("expected status %d, got %d (problem=%+v)", tc.wantStatus, p.Status, p)
			}
			if tc.wantCode != "" && p.Code != tc.wantCode {
				t.Errorf("expected code %q, got %q", tc.wantCode, p.Code)
			}
		})
	}
}

func TestMapDomainError_StatusAndZeroSQLLeakage(t *testing.T) {
	sensitiveSQL := &pgconn.PgError{
		Code:           "23505",
		Message:        `duplicate key value violates unique constraint "uq_bank_transactions_secret_idx"`,
		Detail:         `Key (family_id, external_id)=(1111, secret-token-999) already exists.`,
		ConstraintName: "uq_bank_transactions_secret_idx",
	}

	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"bad request", BadRequest(CodeBadRequest, "bad input"), http.StatusBadRequest, CodeBadRequest},
		{"unauthorized nil family", database.ErrNilFamilyID, http.StatusUnauthorized, CodeUnauthorized},
		{"unauthorized creds", auth.ErrInvalidCredentials, http.StatusUnauthorized, CodeUnauthorized},
		{"forbidden family", auth.ErrFamilyMembershipNotFound, http.StatusForbidden, CodeForbidden},
		{"forbidden rule", categorizer.ErrRuleForbidden, http.StatusForbidden, CodeForbidden},
		{"not found pgx", pgx.ErrNoRows, http.StatusNotFound, CodeNotFound},
		{"not found account", account.ErrAccountNotFound, http.StatusNotFound, CodeNotFound},
		{"not found match", transfermatch.ErrMatchNotFound, http.StatusNotFound, CodeNotFound},
		{"conflict manual lock", categorizer.ErrManualCategoryLock, http.StatusConflict, CodeConflict},
		{"conflict already linked", transfermatch.ErrTransactionAlreadyLinked, http.StatusConflict, CodeConflict},
		{"conflict unique pg", sensitiveSQL, http.StatusConflict, CodeConflict},
		{"conflict deadlock pg", &pgconn.PgError{Code: "40P01", Message: "deadlock detected on relation accounts"}, http.StatusConflict, CodeConflict},
		{"unprocessable currency", domain.ErrInvalidCurrency, http.StatusUnprocessableEntity, CodeUnprocessableEntity},
		{"unprocessable negative fee", transfermatch.ErrNegativeFee, http.StatusUnprocessableEntity, CodeUnprocessableEntity},
		{"unprocessable fk pg", &pgconn.PgError{Code: "23503", Message: "insert or update on table accounting_entries violates fk"}, http.StatusUnprocessableEntity, CodeUnprocessableEntity},
		{"rate limited", TooManyRequests("slow down"), http.StatusTooManyRequests, CodeRateLimited},
		{"timeout 503", context.DeadlineExceeded, http.StatusServiceUnavailable, CodeServiceUnavailable},
		{"pg unavailable 503", &pgconn.PgError{Code: "57P03", Message: "the database system is starting up"}, http.StatusServiceUnavailable, CodeServiceUnavailable},
		{"unknown internal error 500", errors.New("pq: SELECT * FROM secret_table WHERE password='abc'"), http.StatusInternalServerError, CodeInternalError},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := MapDomainError(tc.err)
			if p.Status != tc.wantStatus {
				t.Errorf("expected status %d, got %d", tc.wantStatus, p.Status)
			}
			if p.Code != tc.wantCode {
				t.Errorf("expected code %q, got %q", tc.wantCode, p.Code)
			}
			for _, forbidden := range []string{"SELECT", "uq_bank_transactions_secret_idx", "secret-token-999", "accounting_entries", "password"} {
				if strings.Contains(p.Detail, forbidden) {
					t.Errorf("Problem.Detail leaked sensitive internal string %q: %q", forbidden, p.Detail)
				}
			}
		})
	}
}

func TestPaginationAndCursor(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	id := uuid.New()
	rank := 42

	token, err := EncodeCursor(KeysetCursor{
		SortKey:   SortKeyRules,
		ID:        id,
		Rank:      &rank,
		Timestamp: &now,
	})
	if err != nil {
		t.Fatalf("EncodeCursor failed: %v", err)
	}

	decoded, err := DecodeCursor(token, SortKeyRules)
	if err != nil {
		t.Fatalf("DecodeCursor failed: %v", err)
	}
	if decoded.ID != id || decoded.Rank == nil || *decoded.Rank != 42 || !decoded.Timestamp.Equal(now) {
		t.Fatalf("unexpected decoded cursor: %+v", decoded)
	}

	// Wrong sort key (cross-endpoint replay) must fail
	if _, err := DecodeCursor(token, SortKeyCategories); err == nil {
		t.Fatal("expected error when replaying cursor with mismatched sort key")
	}

	// Oversized cursor rejected
	if _, err := DecodeCursor(strings.Repeat("a", MaxCursorLength+1), SortKeyRules); err == nil {
		t.Fatal("expected error on oversized cursor")
	}

	// Malformed base64 rejected
	if _, err := DecodeCursor("!!!not-base64!!!", SortKeyRules); err == nil {
		t.Fatal("expected error on malformed cursor")
	}

	// Pagination bounds
	for _, rawQuery := range []string{"limit=0", "limit=-5", "limit=101", "limit=abc"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/categories?"+rawQuery, nil)
		if _, err := ParsePageParams(req, SortKeyCategories); err == nil {
			t.Errorf("expected error for query %q", rawQuery)
		}
	}

	reqDefault := httptest.NewRequest(http.MethodGet, "/api/v1/categories", nil)
	params, err := ParsePageParams(reqDefault, SortKeyCategories)
	if err != nil || params.Limit != DefaultPageLimit || params.Cursor != nil {
		t.Fatalf("unexpected default page params: %+v, err=%v", params, err)
	}
}

func TestParseQueryAndMoneyHelpers(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test?from=2026-01-01T00:00:00Z&to=2026-01-31T23:59:59Z", nil)
	from, to, err := ParseTimeRange(req, "from", "to", 90*24*time.Hour)
	if err != nil || from == nil || to == nil {
		t.Fatalf("expected valid time range, got err=%v", err)
	}

	// Reversed range rejected
	reqBad := httptest.NewRequest(http.MethodGet, "/api/v1/test?from=2026-02-01T00:00:00Z&to=2026-01-01T00:00:00Z", nil)
	if _, _, err := ParseTimeRange(reqBad, "from", "to", 90*24*time.Hour); err == nil {
		t.Fatal("expected reversed time range to fail")
	}

	// Excessive range rejected
	reqWide := httptest.NewRequest(http.MethodGet, "/api/v1/test?from=2025-01-01T00:00:00Z&to=2026-06-01T00:00:00Z", nil)
	if _, _, err := ParseTimeRange(reqWide, "from", "to", 90*24*time.Hour); err == nil {
		t.Fatal("expected excessive time range to fail")
	}

	// Money DTO validation
	m, err := NewMoneyDTO(-50000, "rub")
	if err != nil || m.Currency != "RUB" || m.AmountMinor != -50000 {
		t.Fatalf("unexpected MoneyDTO: %+v, err=%v", m, err)
	}
	if _, err := NewMoneyDTO(100, "INVALID"); err == nil {
		t.Fatal("expected invalid currency to fail")
	}
}

func TestAuthorizationPolicies(t *testing.T) {
	famID := uuid.New()
	ownerID := uuid.New()
	partnerID := uuid.New()
	viewerID := uuid.New()

	// Unauthenticated context rejected with 401
	if _, err := RequirePrincipal(context.Background()); err == nil {
		t.Fatal("expected 401 on empty context")
	}

	owner := Principal{UserID: ownerID, FamilyID: famID, Role: RoleOwner}
	partner := Principal{UserID: partnerID, FamilyID: famID, Role: RolePartner}
	viewer := Principal{UserID: viewerID, FamilyID: famID, Role: RoleViewer}

	if err := RequireWriteAccess(owner); err != nil {
		t.Errorf("owner should have write access: %v", err)
	}
	if err := RequireWriteAccess(partner); err != nil {
		t.Errorf("partner should have write access: %v", err)
	}
	if err := RequireWriteAccess(viewer); err == nil {
		t.Error("viewer must be denied write access")
	}
	if err := RequireOwner(owner); err != nil {
		t.Errorf("owner should pass RequireOwner: %v", err)
	}
	if err := RequireOwner(partner); err == nil {
		t.Error("partner must fail RequireOwner")
	}

	// Personal resource mutation matrix
	if !CanMutatePersonalResource(owner, partnerID) {
		t.Error("owner should be allowed to manage family member personal resource")
	}
	if !CanMutatePersonalResource(partner, partnerID) {
		t.Error("partner should be allowed to mutate own personal resource")
	}
	if CanMutatePersonalResource(partner, ownerID) {
		t.Error("partner must NOT mutate another member's personal resource")
	}
	if CanMutatePersonalResource(viewer, viewerID) {
		t.Error("viewer must NOT mutate any resource")
	}

	// Middleware enforcement for viewer on write route
	mw := RequireRolesMiddleware(RoleOwner, RolePartner)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/rules", nil)
	ctx := auth.ContextWithFamilyAndUser(req.Context(), famID, viewerID, RoleViewer)
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req.WithContext(ctx))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer on write route, got %d", rec.Code)
	}
	var prob Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &prob); err != nil || prob.Code != CodeForbidden {
		t.Fatalf("expected RFC 7807 FORBIDDEN problem, got body=%s", rec.Body.String())
	}
}

func TestMiddlewareStack_SecurityHeadersRecoveryRedactionCORS(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/ok", func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"req": RequestIDFromContext(r.Context())})
	})
	mux.HandleFunc("GET /api/v1/panic", func(w http.ResponseWriter, r *http.Request) {
		panic("database password=supersecret leaked")
	})

	handler := Chain(
		mux,
		RequestIDMiddleware,
		RecoveryMiddleware(logger),
		SecurityHeadersMiddleware,
		CORSMiddleware([]string{"*", "https://app.familyfinance.local"}),
		RequestLoggingMiddleware(logger),
	)

	// 1. Valid request + malicious X-Request-ID header injection sanitized
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ok", nil)
	req.Header.Set(HeaderRequestID, "bad\r\ninjected-header")
	req.Header.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturevalue123")
	req.Header.Set("Origin", "https://app.familyfinance.local")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	reqID := rec.Header().Get(HeaderRequestID)
	if _, err := uuid.Parse(reqID); err != nil {
		t.Errorf("expected sanitized UUIDv4 X-Request-ID, got %q", reqID)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing nosniff header")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("missing X-Frame-Options: DENY")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("missing Cache-Control: no-store")
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://app.familyfinance.local" {
		t.Errorf("expected exact allowlisted origin, got %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}

	// Verify Bearer JWT never appears in logs
	if strings.Contains(logBuf.String(), "eyJhbGci") || strings.Contains(logBuf.String(), "signaturevalue123") {
		t.Errorf("structured logs leaked Authorization JWT: %s", logBuf.String())
	}

	// 2. Wildcard origin must never be reflected for unallowlisted origin
	reqEvil := httptest.NewRequest(http.MethodOptions, "/api/v1/ok", nil)
	reqEvil.Header.Set("Origin", "https://evil.example")
	recEvil := httptest.NewRecorder()
	handler.ServeHTTP(recEvil, reqEvil)
	if recEvil.Code != http.StatusForbidden {
		t.Errorf("expected 403 for unallowlisted CORS preflight, got %d", recEvil.Code)
	}
	if recEvil.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("unallowlisted origin must not get ACAO header")
	}

	// 3. Panic recovery returns safe RFC 7807 500 without leaking panic string
	reqPanic := httptest.NewRequest(http.MethodGet, "/api/v1/panic", nil)
	reqPanic.Header.Set(HeaderRequestID, "req-panic-01")
	recPanic := httptest.NewRecorder()
	handler.ServeHTTP(recPanic, reqPanic)
	if recPanic.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on panic, got %d", recPanic.Code)
	}
	var prob Problem
	if err := json.Unmarshal(recPanic.Body.Bytes(), &prob); err != nil {
		t.Fatalf("invalid RFC 7807 body on panic: %v", err)
	}
	if prob.RequestID != "req-panic-01" || prob.Code != CodeInternalError {
		t.Errorf("unexpected panic problem: %+v", prob)
	}
	if strings.Contains(recPanic.Body.String(), "supersecret") {
		t.Errorf("panic response leaked internal panic message!")
	}
}

func TestRedactSensitiveString(t *testing.T) {
	raw := "Authorization=Bearer tok123456 card=4276 3800 1234 5678 password=mySecret! psid=abc999 jwt=eyJhbGciOiJIUzI1NiJ9.eyJ1c2VyIjoiMSJ9.abcdef123456"
	redacted := RedactSensitiveString(raw)

	for _, secret := range []string{"tok123456", "4276 3800 1234 5678", "mySecret!", "abc999", "abcdef123456"} {
		if strings.Contains(redacted, secret) {
			t.Errorf("secret %q was not redacted: %q", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "*5678") {
		t.Errorf("expected masked last-4 PAN *5678 in %q", redacted)
	}
}
