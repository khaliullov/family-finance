package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

// MutationHandler exposes Stage 4.3 /api/v1 financial mutation endpoints with strict RBAC,
// strict JSON decoding, persistent atomic Idempotency-Key enforcement, and RFC 7807 errors.
type MutationHandler struct {
	svc   *MutationService
	idemp *IdempotencyStore
}

// NewMutationHandler constructs the Stage 4.3 HTTP MutationHandler.
func NewMutationHandler(svc *MutationService, idemp *IdempotencyStore) *MutationHandler {
	return &MutationHandler{
		svc:   svc,
		idemp: idemp,
	}
}

// RegisterRoutes attaches all Stage 4.3 mutation and detail routes under /api/v1.
func (h *MutationHandler) RegisterRoutes(mux *http.ServeMux, authMw func(http.Handler) http.Handler) {
	readGuard := func(next http.HandlerFunc) http.Handler {
		return authMw(RequireRolesMiddleware(RoleOwner, RolePartner, RoleViewer)(next))
	}
	writeGuard := func(next http.HandlerFunc) http.Handler {
		return authMw(RequireRolesMiddleware(RoleOwner, RolePartner)(next))
	}
	ownerGuard := func(next http.HandlerFunc) http.Handler {
		return authMw(RequireRolesMiddleware(RoleOwner)(next))
	}

	// 1. Transaction entry manual category override (set & clear)
	mux.Handle("PATCH /api/v1/transactions/entries/{id}/category", writeGuard(h.HandleSetEntryCategory))
	mux.Handle("DELETE /api/v1/transactions/entries/{id}/category", writeGuard(h.HandleClearEntryCategory))

	// 2. Categorization rules CRUD (GET /api/v1/rules registered by Stage 4.0 Handler)
	mux.Handle("GET /api/v1/rules/{id}", readGuard(h.HandleGetRule))
	mux.Handle("POST /api/v1/rules", writeGuard(h.HandleCreateRule))
	mux.Handle("PATCH /api/v1/rules/{id}", writeGuard(h.HandleUpdateRule))
	mux.Handle("DELETE /api/v1/rules/{id}", writeGuard(h.HandleDeleteRule))

	// 3. Manual transactions CRUD
	mux.Handle("POST /api/v1/manual-transactions", writeGuard(h.HandleCreateManualTransaction))
	mux.Handle("PATCH /api/v1/manual-transactions/{id}", writeGuard(h.HandleUpdateManualTransaction))
	mux.Handle("DELETE /api/v1/manual-transactions/{id}", writeGuard(h.HandleDeleteManualTransaction))

	// 4. Transaction split management
	mux.Handle("PUT /api/v1/transactions/{id}/splits", writeGuard(h.HandleReplaceTransactionSplits))
	mux.Handle("DELETE /api/v1/transactions/{id}/splits", writeGuard(h.HandleRemoveTransactionSplits))

	// 5. Transfer state transitions
	mux.Handle("POST /api/v1/transfers/{id}/confirm", writeGuard(h.HandleConfirmTransfer))
	mux.Handle("POST /api/v1/transfers/{id}/reject", writeGuard(h.HandleRejectTransfer))
	mux.Handle("POST /api/v1/transfers/manual-link", writeGuard(h.HandleManualLinkTransfer))

	// 6. Custom categories CRUD & owner-only soft-archival (GET /api/v1/categories registered by Stage 4.0 Handler)
	mux.Handle("GET /api/v1/categories/{id}", readGuard(h.HandleGetCategory))
	mux.Handle("POST /api/v1/categories", writeGuard(h.HandleCreateCategory))
	mux.Handle("PATCH /api/v1/categories/{id}", writeGuard(h.HandleUpdateCategory))
	mux.Handle("POST /api/v1/categories/{id}/archive", ownerGuard(h.HandleArchiveCategory))
	mux.Handle("DELETE /api/v1/categories/{id}", ownerGuard(h.HandleArchiveCategory))
}

// --- Request Write DTOs (strict, zero mass-assignment of internal/tenant/audit fields) ---

// nullableUUID distinguishes an omitted JSON field from an explicit null or UUID (FINDING-4.3-002).
type nullableUUID struct {
	Set   bool
	Value *uuid.UUID
}

func (n *nullableUUID) UnmarshalJSON(data []byte) error {
	n.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		n.Value = nil
		return nil
	}
	var id uuid.UUID
	if err := json.Unmarshal(data, &id); err != nil {
		return err
	}
	n.Value = &id
	return nil
}

type nullableString struct {
	Set   bool
	Value *string
}

func (n *nullableString) UnmarshalJSON(data []byte) error {
	n.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		n.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	n.Value = &s
	return nil
}

type setEntryCategoryRequest struct {
	CategoryID nullableUUID `json:"category_id"`
	Reason     string       `json:"reason,omitempty"`
}

type createRuleHTTPRequest struct {
	CategoryID         uuid.UUID  `json:"category_id"`
	Priority           *int       `json:"priority,omitempty"`
	Scope              string     `json:"scope,omitempty"`
	AccountID          *uuid.UUID `json:"account_id,omitempty"`
	Direction          string     `json:"direction,omitempty"`
	RuleType           string     `json:"rule_type"`
	MatchValue         string     `json:"match_value,omitempty"`
	MinAmountMinor     *int64     `json:"min_amount_minor,omitempty"`
	MaxAmountMinor     *int64     `json:"max_amount_minor,omitempty"`
	Currency           *string    `json:"currency,omitempty"`
	IsActive           *bool      `json:"is_active,omitempty"`
	ApplyRetroactively bool       `json:"apply_retroactively,omitempty"`
}

type createManualTransactionHTTPRequest struct {
	AccountID       uuid.UUID  `json:"account_id"`
	AmountMinor     int64      `json:"amount_minor"`
	Currency        string     `json:"currency"`
	Classification  string     `json:"classification"`
	CategoryID      *uuid.UUID `json:"category_id,omitempty"`
	PayerUserID     *uuid.UUID `json:"payer_user_id,omitempty"`
	BeneficiaryType string     `json:"beneficiary_type,omitempty"`
	EntryTime       string     `json:"entry_time"`
	UserComment     *string    `json:"user_comment,omitempty"`
}

type updateManualTransactionHTTPRequest struct {
	AmountMinor     *int64         `json:"amount_minor,omitempty"`
	Classification  *string        `json:"classification,omitempty"`
	CategoryID      nullableUUID   `json:"category_id,omitempty"`
	ClearCategory   bool           `json:"clear_category,omitempty"`
	PayerUserID     nullableUUID   `json:"payer_user_id,omitempty"`
	BeneficiaryType *string        `json:"beneficiary_type,omitempty"`
	EntryTime       *string        `json:"entry_time,omitempty"`
	UserComment     nullableString `json:"user_comment,omitempty"`
}

type updateCategoryHTTPRequest struct {
	ParentID    nullableUUID   `json:"parent_id,omitempty"`
	ClearParent bool           `json:"clear_parent,omitempty"`
	Name        *string        `json:"name,omitempty"`
	Type        *string        `json:"type,omitempty"`
	Icon        nullableString `json:"icon,omitempty"`
	Color       nullableString `json:"color,omitempty"`
}

type replaceSplitsHTTPRequest struct {
	Splits []SplitItemInput `json:"splits"`
}

type rejectTransferHTTPRequest struct {
	Reason string `json:"reason,omitempty"`
}

type manualLinkTransferHTTPRequest struct {
	SourceBankTransactionID      uuid.UUID `json:"source_bank_transaction_id"`
	DestinationBankTransactionID uuid.UUID `json:"destination_bank_transaction_id"`
	FeeMinor                     int64     `json:"fee_minor,omitempty"`
	Reason                       string    `json:"reason,omitempty"`
}

// --- 1. Manual Category Override Handlers ---

func (h *MutationHandler) HandleSetEntryCategory(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	entryID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req setEntryCategoryRequest
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	if !req.CategoryID.Set {
		WriteError(w, r, BadRequest(CodeValidationError, "category_id field is required (UUID or explicit null)", FieldError{
			Name:   "category_id",
			Reason: "must be present as a valid non-nil UUID or explicit null",
		}))
		return
	}
	dto, err := h.svc.SetEntryCategory(r.Context(), p, entryID, req.CategoryID.Value, req.Reason)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, dto)
}

func (h *MutationHandler) HandleClearEntryCategory(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	entryID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	dto, err := h.svc.SetEntryCategory(r.Context(), p, entryID, nil, "manual category override cleared")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, dto)
}

// --- 2. Categorization Rules Handlers ---

func (h *MutationHandler) HandleGetRule(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	ruleID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	dto, err := h.svc.GetRule(r.Context(), p, ruleID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, dto)
}

func (h *MutationHandler) HandleCreateRule(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	keyHash, err := ParseIdempotencyKeyHeader(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req createRuleHTTPRequest
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	if req.CategoryID == uuid.Nil {
		WriteError(w, r, BadRequest(CodeInvalidUUID, "invalid category_id", FieldError{
			Name:   "category_id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}
	if req.AccountID != nil && *req.AccountID == uuid.Nil {
		WriteError(w, r, BadRequest(CodeInvalidUUID, "invalid account_id", FieldError{
			Name:   "account_id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}
	priority := 100
	if req.Priority != nil {
		if *req.Priority < categorizer.MinRulePriority || *req.Priority > categorizer.MaxRulePriority {
			WriteError(w, r, UnprocessableEntity("invalid rule priority", FieldError{
				Name:   "priority",
				Reason: fmt.Sprintf("must be between %d and %d", categorizer.MinRulePriority, categorizer.MaxRulePriority),
			}))
			return
		}
		priority = *req.Priority
	}
	trimmedMatch := strings.TrimSpace(req.MatchValue)
	if len([]rune(trimmedMatch)) > categorizer.MaxRuleMatchValueRunes {
		WriteError(w, r, UnprocessableEntity("invalid rule match value", FieldError{
			Name:   "match_value",
			Reason: fmt.Sprintf("must be at most %d characters", categorizer.MaxRuleMatchValueRunes),
		}))
		return
	}

	domainReq := categorizer.CreateRuleRequest{
		CategoryID:         req.CategoryID,
		Priority:           priority,
		Scope:              categorizer.RuleScope(strings.ToLower(strings.TrimSpace(req.Scope))),
		AccountID:          req.AccountID,
		Direction:          categorizer.RuleDirection(strings.ToLower(strings.TrimSpace(req.Direction))),
		RuleType:           categorizer.RuleType(strings.ToLower(strings.TrimSpace(req.RuleType))),
		MatchValue:         trimmedMatch,
		MinAmountMinor:     req.MinAmountMinor,
		MaxAmountMinor:     req.MaxAmountMinor,
		Currency:           req.Currency,
		IsActive:           req.IsActive,
		ApplyRetroactively: req.ApplyRetroactively,
	}

	const routeKey = "POST /api/v1/rules"
	reqHash, err := ComputeRequestFingerprint(http.MethodPost, "/api/v1/rules", domainReq)
	if err != nil {
		WriteError(w, r, InternalError())
		return
	}

	outcome, err := h.idemp.Execute(r.Context(), p, routeKey, keyHash, reqHash,
		func(tx pgx.Tx, _ int, cachedBody json.RawMessage) error {
			return h.svc.AuthorizeCreateRuleReplayTx(r.Context(), tx, p, domainReq.AccountID, cachedBody)
		},
		func(tx pgx.Tx) (int, any, error) {
			dto, err := h.svc.CreateRuleTx(r.Context(), tx, p, domainReq)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, dto, nil
		})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteIdempotentResponse(w, outcome)
}

func (h *MutationHandler) HandleUpdateRule(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	ruleID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var patch RulePatchInput
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &patch); err != nil {
		WriteError(w, r, err)
		return
	}
	if patch.CategoryID != nil && *patch.CategoryID == uuid.Nil {
		WriteError(w, r, BadRequest(CodeInvalidUUID, "invalid category_id"))
		return
	}
	if patch.AccountID != nil && *patch.AccountID == uuid.Nil {
		WriteError(w, r, BadRequest(CodeInvalidUUID, "invalid account_id"))
		return
	}
	dto, err := h.svc.UpdateRule(r.Context(), p, ruleID, patch)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, dto)
}

func (h *MutationHandler) HandleDeleteRule(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	ruleID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := h.svc.DeleteRule(r.Context(), p, ruleID); err != nil {
		WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- 3. Manual Transactions Handlers ---

func (h *MutationHandler) HandleCreateManualTransaction(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	keyHash, err := ParseIdempotencyKeyHeader(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req createManualTransactionHTTPRequest
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	parsedTime, err := time.Parse(time.RFC3339, strings.TrimSpace(req.EntryTime))
	if err != nil {
		WriteError(w, r, BadRequest(CodeValidationError, "invalid entry_time timestamp", FieldError{
			Name:   "entry_time",
			Reason: "must be a valid RFC3339 timestamp",
		}))
		return
	}

	input := CreateManualTransactionInput{
		AccountID:       req.AccountID,
		AmountMinor:     req.AmountMinor,
		Currency:        strings.ToUpper(strings.TrimSpace(req.Currency)),
		Classification:  strings.ToLower(strings.TrimSpace(req.Classification)),
		CategoryID:      req.CategoryID,
		PayerUserID:     req.PayerUserID,
		BeneficiaryType: strings.ToLower(strings.TrimSpace(req.BeneficiaryType)),
		EntryTime:       parsedTime.UTC(),
		UserComment:     req.UserComment,
	}

	const routeKey = "POST /api/v1/manual-transactions"
	reqHash, err := ComputeRequestFingerprint(http.MethodPost, "/api/v1/manual-transactions", input)
	if err != nil {
		WriteError(w, r, InternalError())
		return
	}

	outcome, err := h.idemp.Execute(r.Context(), p, routeKey, keyHash, reqHash,
		func(tx pgx.Tx, _ int, cachedBody json.RawMessage) error {
			return h.svc.AuthorizeCreateManualTransactionReplayTx(r.Context(), tx, p, input, cachedBody)
		},
		func(tx pgx.Tx) (int, any, error) {
			dto, err := h.svc.CreateManualTransactionTx(r.Context(), tx, p, input)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, dto, nil
		})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteIdempotentResponse(w, outcome)
}

func (h *MutationHandler) HandleUpdateManualTransaction(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	entryID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req updateManualTransactionHTTPRequest
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}

	var parsedTime *time.Time
	if req.EntryTime != nil {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(*req.EntryTime))
		if err != nil {
			WriteError(w, r, BadRequest(CodeValidationError, "invalid entry_time timestamp", FieldError{
				Name:   "entry_time",
				Reason: "must be a valid RFC3339 timestamp",
			}))
			return
		}
		utc := t.UTC()
		parsedTime = &utc
	}

	input := UpdateManualTransactionInput{
		AmountMinor:      req.AmountMinor,
		Classification:   req.Classification,
		CategoryID:       req.CategoryID.Value,
		ClearCategory:    req.ClearCategory || (req.CategoryID.Set && req.CategoryID.Value == nil),
		PayerUserID:      req.PayerUserID.Value,
		ClearPayerUserID: req.PayerUserID.Set && req.PayerUserID.Value == nil,
		BeneficiaryType:  req.BeneficiaryType,
		EntryTime:        parsedTime,
		UserComment:      req.UserComment.Value,
		ClearUserComment: req.UserComment.Set && req.UserComment.Value == nil,
	}
	if req.CategoryID.Set && req.CategoryID.Value != nil && req.ClearCategory {
		input.ClearCategory = true
		input.CategoryID = req.CategoryID.Value
	}
	dto, err := h.svc.UpdateManualTransaction(r.Context(), p, entryID, input)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, dto)
}

func (h *MutationHandler) HandleDeleteManualTransaction(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	entryID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := h.svc.DeleteManualTransaction(r.Context(), p, entryID); err != nil {
		WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- 4. Split Management Handlers ---

func (h *MutationHandler) HandleReplaceTransactionSplits(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	keyHash, err := ParseIdempotencyKeyHeader(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	bankTxID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req replaceSplitsHTTPRequest
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}

	canonicalPath := "/api/v1/transactions/" + bankTxID.String() + "/splits"
	routeKey := "PUT " + canonicalPath
	reqHash, err := ComputeRequestFingerprint(http.MethodPut, canonicalPath, req)
	if err != nil {
		WriteError(w, r, InternalError())
		return
	}

	outcome, err := h.idemp.Execute(r.Context(), p, routeKey, keyHash, reqHash,
		func(tx pgx.Tx, _ int, cachedBody json.RawMessage) error {
			return h.svc.AuthorizeBankTxSplitsReplayTx(r.Context(), tx, p, bankTxID, req.Splits, cachedBody)
		},
		func(tx pgx.Tx) (int, any, error) {
			dto, err := h.svc.ReplaceTransactionSplitsTx(r.Context(), tx, p, bankTxID, req.Splits)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusOK, dto, nil
		})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteIdempotentResponse(w, outcome)
}

func (h *MutationHandler) HandleRemoveTransactionSplits(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	keyHash, err := ParseIdempotencyKeyHeader(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	bankTxID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}

	canonicalPath := "/api/v1/transactions/" + bankTxID.String() + "/splits"
	routeKey := "DELETE " + canonicalPath
	reqHash, err := ComputeRequestFingerprint(http.MethodDelete, canonicalPath, nil)
	if err != nil {
		WriteError(w, r, InternalError())
		return
	}

	outcome, err := h.idemp.Execute(r.Context(), p, routeKey, keyHash, reqHash,
		func(tx pgx.Tx, _ int, cachedBody json.RawMessage) error {
			return h.svc.AuthorizeBankTxSplitsReplayTx(r.Context(), tx, p, bankTxID, nil, cachedBody)
		},
		func(tx pgx.Tx) (int, any, error) {
			dto, err := h.svc.RemoveTransactionSplitsTx(r.Context(), tx, p, bankTxID)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusOK, dto, nil
		})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteIdempotentResponse(w, outcome)
}

// --- 5. Transfer State Transition Handlers ---

func (h *MutationHandler) HandleConfirmTransfer(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	keyHash, err := ParseIdempotencyKeyHeader(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	matchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}

	canonicalPath := "/api/v1/transfers/" + matchID.String() + "/confirm"
	routeKey := "POST " + canonicalPath
	reqHash, err := ComputeRequestFingerprint(http.MethodPost, canonicalPath, nil)
	if err != nil {
		WriteError(w, r, InternalError())
		return
	}

	outcome, err := h.idemp.Execute(r.Context(), p, routeKey, keyHash, reqHash,
		func(tx pgx.Tx, _ int, _ json.RawMessage) error {
			return h.svc.AuthorizeTransferMatchReplayTx(r.Context(), tx, p, matchID)
		},
		func(tx pgx.Tx) (int, any, error) {
			dto, err := h.svc.ConfirmTransferTx(r.Context(), tx, p, matchID)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusOK, dto, nil
		})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteIdempotentResponse(w, outcome)
}

func (h *MutationHandler) HandleRejectTransfer(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	keyHash, err := ParseIdempotencyKeyHeader(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	matchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}

	var req rejectTransferHTTPRequest
	if err := httpx.DecodeOptionalStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)

	canonicalPath := "/api/v1/transfers/" + matchID.String() + "/reject"
	routeKey := "POST " + canonicalPath
	reqHash, err := ComputeRequestFingerprint(http.MethodPost, canonicalPath, req)
	if err != nil {
		WriteError(w, r, InternalError())
		return
	}

	outcome, err := h.idemp.Execute(r.Context(), p, routeKey, keyHash, reqHash,
		func(tx pgx.Tx, _ int, _ json.RawMessage) error {
			return h.svc.AuthorizeTransferMatchReplayTx(r.Context(), tx, p, matchID)
		},
		func(tx pgx.Tx) (int, any, error) {
			dto, err := h.svc.RejectTransferTx(r.Context(), tx, p, matchID, req.Reason)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusOK, dto, nil
		})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteIdempotentResponse(w, outcome)
}

func (h *MutationHandler) HandleManualLinkTransfer(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	keyHash, err := ParseIdempotencyKeyHeader(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req manualLinkTransferHTTPRequest
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)

	domainReq := transfermatch.ManualLinkRequest{
		SourceBankTransactionID:      req.SourceBankTransactionID,
		DestinationBankTransactionID: req.DestinationBankTransactionID,
		FeeMinor:                     req.FeeMinor,
		Reason:                       req.Reason,
	}

	const routeKey = "POST /api/v1/transfers/manual-link"
	reqHash, err := ComputeRequestFingerprint(http.MethodPost, "/api/v1/transfers/manual-link", req)
	if err != nil {
		WriteError(w, r, InternalError())
		return
	}

	outcome, err := h.idemp.Execute(r.Context(), p, routeKey, keyHash, reqHash,
		func(tx pgx.Tx, _ int, cachedBody json.RawMessage) error {
			return h.svc.AuthorizeManualLinkTransferReplayTx(r.Context(), tx, p, domainReq.SourceBankTransactionID, domainReq.DestinationBankTransactionID, cachedBody)
		},
		func(tx pgx.Tx) (int, any, error) {
			dto, err := h.svc.ManualLinkTransferTx(r.Context(), tx, p, domainReq)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, dto, nil
		})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteIdempotentResponse(w, outcome)
}

// --- 6. Custom Category Handlers ---

func (h *MutationHandler) HandleGetCategory(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	catID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	dto, err := h.svc.GetCategory(r.Context(), p, catID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, dto)
}

func (h *MutationHandler) HandleCreateCategory(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	keyHash, err := ParseIdempotencyKeyHeader(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req CreateCategoryInput
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Type = strings.ToLower(strings.TrimSpace(req.Type))

	const routeKey = "POST /api/v1/categories"
	reqHash, err := ComputeRequestFingerprint(http.MethodPost, "/api/v1/categories", req)
	if err != nil {
		WriteError(w, r, InternalError())
		return
	}

	outcome, err := h.idemp.Execute(r.Context(), p, routeKey, keyHash, reqHash,
		func(tx pgx.Tx, _ int, _ json.RawMessage) error {
			return h.svc.AuthorizeCreateCategoryReplayTx(r.Context(), tx, p)
		},
		func(tx pgx.Tx) (int, any, error) {
			dto, err := h.svc.CreateCategoryTx(r.Context(), tx, p, req)
			if err != nil {
				return 0, nil, err
			}
			return http.StatusCreated, dto, nil
		})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteIdempotentResponse(w, outcome)
}

func (h *MutationHandler) HandleUpdateCategory(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	catID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req updateCategoryHTTPRequest
	if err := DecodeStrictJSON(w, r, DefaultMaxJSONBodyBytes, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	input := UpdateCategoryInput{
		ParentID:    req.ParentID.Value,
		ClearParent: req.ClearParent || (req.ParentID.Set && req.ParentID.Value == nil),
		Name:        req.Name,
		Type:        req.Type,
		Icon:        req.Icon.Value,
		ClearIcon:   req.Icon.Set && req.Icon.Value == nil,
		Color:       req.Color.Value,
		ClearColor:  req.Color.Set && req.Color.Value == nil,
	}
	dto, err := h.svc.UpdateCategory(r.Context(), p, catID, input)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, dto)
}

func (h *MutationHandler) HandleArchiveCategory(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	catID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	dto, err := h.svc.ArchiveCategory(r.Context(), p, catID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, dto)
}
