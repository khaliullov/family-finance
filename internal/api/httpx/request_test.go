package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecodeStrictJSON_AllEdgeCases(t *testing.T) {
	type nested struct {
		Key string `json:"key"`
	}
	type payload struct {
		Name   string   `json:"name"`
		Count  int      `json:"count"`
		Nested *nested  `json:"nested,omitempty"`
		Items  []nested `json:"items,omitempty"`
	}

	tests := []struct {
		name       string
		ct         string
		body       string
		maxBytes   int64
		wantStatus int
		wantCode   string
	}{
		{
			name:       "valid nested object and array",
			ct:         "application/json; charset=utf-8",
			body:       `{"name":"ok","count":3,"nested":{"key":"v1"},"items":[{"key":"a"},{"key":"b"}]}`,
			maxBytes:   1024,
			wantStatus: 0,
		},
		{
			name:       "empty body rejected",
			ct:         "application/json",
			body:       ``,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeBadRequest,
		},
		{
			name:       "whitespace only body rejected",
			ct:         "application/json",
			body:       "   \n\t  ",
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeBadRequest,
		},
		{
			name:       "literal json null rejected",
			ct:         "application/json",
			body:       `null`,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeBadRequest,
		},
		{
			name:       "exact duplicate key rejected",
			ct:         "application/json",
			body:       `{"name":"a","name":"b"}`,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeDuplicateKey,
		},
		{
			name:       "case colliding key smuggling rejected",
			ct:         "application/json",
			body:       `{"name":"safe","Name":"forged"}`,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeDuplicateKey,
		},
		{
			name:       "nested duplicate key rejected",
			ct:         "application/json",
			body:       `{"name":"ok","nested":{"key":"a","Key":"b"}}`,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeDuplicateKey,
		},
		{
			name:       "duplicate key inside array item rejected",
			ct:         "application/json",
			body:       `{"name":"ok","items":[{"key":"a","key":"b"}]}`,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeDuplicateKey,
		},
		{
			name:       "unknown field rejected",
			ct:         "application/json",
			body:       `{"name":"ok","role":"owner"}`,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeUnknownField,
		},
		{
			name:       "multiple json values rejected",
			ct:         "application/json",
			body:       `{"name":"a"}{"name":"b"}`,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeTrailingData,
		},
		{
			name:       "malformed json rejected",
			ct:         "application/json",
			body:       `{"name":}`,
			maxBytes:   1024,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeBadRequest,
		},
		{
			name:       "oversized body rejected 413",
			ct:         "application/json",
			body:       `{"name":"` + strings.Repeat("a", 200) + `"}`,
			maxBytes:   64,
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   CodePayloadTooLarge,
		},
		{
			name:       "unsupported content type rejected 415",
			ct:         "application/x-www-form-urlencoded",
			body:       `{"name":"ok"}`,
			maxBytes:   1024,
			wantStatus: http.StatusUnsupportedMediaType,
			wantCode:   CodeUnsupportedMediaType,
		},
		{
			name:       "invalid media type syntax rejected 415",
			ct:         "application/json; ;;;",
			body:       `{"name":"ok"}`,
			maxBytes:   1024,
			wantStatus: http.StatusUnsupportedMediaType,
			wantCode:   CodeUnsupportedMediaType,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/test", strings.NewReader(tc.body))
			if tc.ct != "" {
				req.Header.Set("Content-Type", tc.ct)
			}
			rec := httptest.NewRecorder()
			var dst payload
			err := DecodeStrictJSON(rec, req, tc.maxBytes, &dst)
			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				if dst.Name != "ok" || dst.Count != 3 || dst.Nested == nil || dst.Nested.Key != "v1" || len(dst.Items) != 2 {
					t.Fatalf("unexpected decoded payload: %+v", dst)
				}
				return
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected *APIError, got %v", err)
			}
			if apiErr.Problem.Status != tc.wantStatus || apiErr.Problem.Code != tc.wantCode {
				t.Fatalf("got status=%d code=%s; want status=%d code=%s", apiErr.Problem.Status, apiErr.Problem.Code, tc.wantStatus, tc.wantCode)
			}
		})
	}
}

func TestDecodeOptionalStrictJSON(t *testing.T) {
	type opt struct {
		Notes string `json:"notes,omitempty"`
	}

	// Empty and whitespace bodies allowed
	for _, body := range []string{"", "   \n\t "} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/opt", strings.NewReader(body))
		rec := httptest.NewRecorder()
		var dst opt
		if err := DecodeOptionalStrictJSON(rec, req, 1024, &dst); err != nil {
			t.Fatalf("expected optional empty body %q to succeed, got %v", body, err)
		}
	}

	// Non-empty unknown field still rejected
	reqBad := httptest.NewRequest(http.MethodPost, "/api/v1/opt", strings.NewReader(`{"unknown":true}`))
	reqBad.Header.Set("Content-Type", "application/json")
	var dst opt
	err := DecodeOptionalStrictJSON(httptest.NewRecorder(), reqBad, 1024, &dst)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Problem.Code != CodeUnknownField {
		t.Fatalf("expected UNKNOWN_FIELD for non-empty bad optional body, got %v", err)
	}
}

func TestWriteProblem_IncludesRequestIDAndInstance(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/accounts/bad-id", nil)
	req = req.WithContext(ContextWithRequestID(req.Context(), "req-stage41-check"))
	rec := httptest.NewRecorder()

	WriteAPIError(rec, req, BadRequest(CodeInvalidUUID, "invalid uuid", FieldError{Name: "id", Reason: "must be UUID"}))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/problem+json") {
		t.Fatalf("expected application/problem+json, got %q", rec.Header().Get("Content-Type"))
	}
	var p Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("unmarshal problem failed: %v", err)
	}
	if p.RequestID != "req-stage41-check" || p.Instance != "/api/v1/accounts/bad-id" || p.Code != CodeInvalidUUID || len(p.InvalidParams) != 1 {
		t.Fatalf("unexpected problem payload: %+v", p)
	}
}
