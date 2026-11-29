package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/auth"
)

func TestSignedCursorCodec_SecurityAndBindings(t *testing.T) {
	codec := NewSignedCursorCodec("unit-test-hmac-secret-at-least-32-bytes!!")
	famA := uuid.New()
	famB := uuid.New()
	now := time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)

	bindA := ComputeFilterBinding(famA, "status=posted|limit=20")
	bindB := ComputeFilterBinding(famB, "status=posted|limit=20")
	bindDiffFilter := ComputeFilterBinding(famA, "status=pending|limit=20")

	tok, err := codec.Encode(SignedCursorPayload{
		SortKey:    SortKeyTransactions,
		FilterHash: bindA,
		EventTime:  now,
		TieID:      "bt:" + uuid.NewString(),
	})
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	// Valid decode succeeds
	dec, err := codec.Decode(tok, SortKeyTransactions, bindA)
	if err != nil || dec == nil || !dec.EventTime.Equal(now) {
		t.Fatalf("Decode valid token failed: %+v, err=%v", dec, err)
	}

	// Cross-family replay MUST fail
	if _, err := codec.Decode(tok, SortKeyTransactions, bindB); err == nil {
		t.Fatal("expected cross-family cursor reuse to fail")
	}

	// Filter mismatch MUST fail
	if _, err := codec.Decode(tok, SortKeyTransactions, bindDiffFilter); err == nil {
		t.Fatal("expected filter-mismatch cursor reuse to fail")
	}

	// Sort key mismatch MUST fail
	if _, err := codec.Decode(tok, SortKeyTransfers, bindA); err == nil {
		t.Fatal("expected sort-key mismatch cursor reuse to fail")
	}

	// Tampered payload byte MUST fail HMAC check
	parts := strings.Split(tok, ".")
	tampered := "A" + parts[0][1:] + "." + parts[1]
	if _, err := codec.Decode(tampered, SortKeyTransactions, bindA); err == nil {
		t.Fatal("expected tampered payload cursor to fail")
	}

	// Tampered signature byte MUST fail HMAC check
	tamperedSig := parts[0] + ".A" + parts[1][1:]
	if _, err := codec.Decode(tamperedSig, SortKeyTransactions, bindA); err == nil {
		t.Fatal("expected tampered signature cursor to fail")
	}

	// Oversized cursor MUST fail
	if _, err := codec.Decode(strings.Repeat("a", MaxCursorLength+10), SortKeyTransactions, bindA); err == nil {
		t.Fatal("expected oversized cursor to fail")
	}
}

func TestStage42ReadHandlers_StrictQueryAndInputValidation(t *testing.T) {
	famID := uuid.New()
	userID := uuid.New()

	h := NewReadHandler(nil, NewSignedCursorCodec("test-secret-key-32-bytes-minimum!!"))
	mux := http.NewServeMux()
	passAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := auth.ContextWithFamilyAndUser(r.Context(), famID, userID, RoleViewer)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
	h.RegisterRoutes(mux, passAuth)
	router := Chain(mux, RequestIDMiddleware, SecurityHeadersMiddleware)

	badRequests := []struct {
		name     string
		url      string
		body     string
		wantCode string
	}{
		{"unsupported query param on transactions", "/api/v1/transactions?family_id=" + uuid.NewString(), "", CodeInvalidFilter},
		{"duplicate query param on transactions", "/api/v1/transactions?limit=10&limit=20", "", CodeInvalidFilter},
		{"GET request with non-empty body rejected", "/api/v1/transactions", `{"forged":true}`, CodeBadRequest},
		{"nil account_id UUID", "/api/v1/transactions?account_id=" + uuid.Nil.String(), "", CodeInvalidUUID},
		{"invalid category_id UUID", "/api/v1/transactions?category_id=not-a-uuid", "", CodeInvalidUUID},
		{"invalid status enum", "/api/v1/transactions?status=settled", "", CodeInvalidFilter},
		{"invalid type enum", "/api/v1/transactions?type=crypto_swap", "", CodeInvalidFilter},
		{"float min_amount rejected", "/api/v1/transactions?min_amount=12.34", "", CodeInvalidFilter},
		{"reversed min/max amount", "/api/v1/transactions?min_amount=500&max_amount=100", "", CodeInvalidFilter},
		{"reversed date range", "/api/v1/transactions?from=2026-03-10T00:00:00Z&to=2026-03-01T00:00:00Z", "", CodeInvalidFilter},
		{"date range exceeds 366d", "/api/v1/transactions?from=2024-01-01T00:00:00Z&to=2026-06-01T00:00:00Z", "", CodeInvalidFilter},
		{"search exceeds 100 chars", "/api/v1/transactions?search=" + strings.Repeat("a", 101), "", CodeInvalidFilter},
		{"non-strict boolean include_archived", "/api/v1/transactions?include_archived=yes", "", CodeInvalidFilter},
		{"limit above max", "/api/v1/transactions?limit=101", "", CodeInvalidPagination},
		{"limit zero", "/api/v1/transactions?limit=0", "", CodeInvalidPagination},
		{"malformed cursor", "/api/v1/transactions?cursor=not.valid", "", CodeInvalidCursor},
		{"detail nil uuid", "/api/v1/transactions/" + uuid.Nil.String(), "", CodeInvalidUUID},
		{"detail malformed id", "/api/v1/transactions/bt:not-a-uuid", "", CodeInvalidUUID},
		{"detail unsupported query param", "/api/v1/transactions/bt:" + uuid.NewString() + "?foo=bar", "", CodeInvalidFilter},
		{"transfers bad status", "/api/v1/transfers?status=unknown", "", CodeInvalidFilter},
		{"transfers bad match_type", "/api/v1/transfers?match_type=fuzzy", "", CodeInvalidFilter},
		{"transfers bad bool", "/api/v1/transfers?include_unmatched=1", "", CodeInvalidFilter},
		{"summary partial date window", "/api/v1/analytics/summary?from=2026-03-01T00:00:00Z", "", CodeInvalidFilter},
		{"summary bad currency", "/api/v1/analytics/summary?currency=FAKE", "", CodeInvalidFilter},
		{"summary unsupported param", "/api/v1/analytics/summary?group_by=sql", "", CodeInvalidFilter},
		{"cashflow bad granularity", "/api/v1/analytics/cashflow?granularity=hour", "", CodeInvalidFilter},
		{"categories bad type", "/api/v1/analytics/categories?type=transfer", "", CodeInvalidFilter},
		{"accounts bad include_archived", "/api/v1/analytics/accounts?include_archived=2", "", CodeInvalidFilter},
	}

	for _, tc := range badRequests {
		t.Run(tc.name, func(t *testing.T) {
			var bodyReader *strings.Reader
			var req *http.Request
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
				req = httptest.NewRequest(http.MethodGet, tc.url, bodyReader)
			} else {
				req = httptest.NewRequest(http.MethodGet, tc.url, nil)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d; body=%s", rec.Code, rec.Body.String())
			}
			var prob Problem
			if err := json.Unmarshal(rec.Body.Bytes(), &prob); err != nil {
				t.Fatalf("invalid RFC 7807 JSON: %v", err)
			}
			if prob.Code != tc.wantCode || prob.RequestID == "" {
				t.Errorf("got code=%q reqID=%q; want code=%q", prob.Code, prob.RequestID, tc.wantCode)
			}
		})
	}
}
