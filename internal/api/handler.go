package api

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

const (
	// SortKeyCategories identifies keyset ordering (is_system DESC, name ASC, id ASC).
	SortKeyCategories = "categories_sys_name_asc"
	// SortKeyRules identifies keyset ordering (priority ASC, created_at ASC, id ASC).
	SortKeyRules = "rules_priority_asc"
	// SortKeySuggestedTransfers identifies keyset ordering (confidence_score DESC, created_at ASC, id ASC).
	SortKeySuggestedTransfers = "transfers_confidence_desc"
)

// DBPinger checks database connectivity for readiness probes without exposing credentials.
type DBPinger interface {
	Ping(ctx context.Context) error
}

// RuleLister delegates categorization rule listing to internal/categorizer.Service.
type RuleLister interface {
	ListRules(ctx context.Context, familyID uuid.UUID) ([]categorizer.Rule, error)
}

// SuggestedTransferLister delegates suggested transfer match listing to internal/transfermatch.Service.
type SuggestedTransferLister interface {
	ListSuggestedMatches(ctx context.Context, familyID uuid.UUID) ([]transfermatch.TransferMatch, error)
}

// Handler exposes Stage 4.0 versioned /api/v1 foundation endpoints.
// It contains zero SQL and zero financial business logic, delegating exclusively to injected services.
type Handler struct {
	pinger      DBPinger
	categories  CategoryReader
	rules       RuleLister
	transfers   SuggestedTransferLister
	readTimeout time.Duration
}

// NewHandler constructs the Stage 4.0 API Handler with explicit dependency injection.
func NewHandler(
	pinger DBPinger,
	categories CategoryReader,
	rules RuleLister,
	transfers SuggestedTransferLister,
) *Handler {
	return &Handler{
		pinger:      pinger,
		categories:  categories,
		rules:       rules,
		transfers:   transfers,
		readTimeout: 2 * time.Second,
	}
}

// RegisterRoutes attaches the Stage 4.0 /api/v1 foundation endpoints to mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, authMw func(http.Handler) http.Handler) {
	// Versioned liveness & readiness endpoints (unauthenticated, zero secrets exposed)
	mux.HandleFunc("GET /api/v1/health", h.HandleHealth)
	mux.HandleFunc("GET /api/v1/ready", h.HandleReady)

	// Read-only authenticated family endpoints (owner, partner, viewer)
	readGuard := func(next http.HandlerFunc) http.Handler {
		return authMw(RequireRolesMiddleware(RoleOwner, RolePartner, RoleViewer)(next))
	}

	mux.Handle("GET /api/v1/categories", readGuard(h.HandleListCategories))
	mux.Handle("GET /api/v1/rules", readGuard(h.HandleListRules))
	mux.Handle("GET /api/v1/transfers/suggested", readGuard(h.HandleListSuggestedTransfers))
}

// HealthResponse is the explicit DTO for GET /api/v1/health.
type HealthResponse struct {
	Status     string `json:"status"`
	APIVersion string `json:"api_version"`
}

// ReadyResponse is the explicit DTO for GET /api/v1/ready.
type ReadyResponse struct {
	Status     string `json:"status"`
	Database   string `json:"database"`
	APIVersion string `json:"api_version"`
}

// CategoryDTO is the explicit wire representation for category endpoints.
type CategoryDTO struct {
	ID         uuid.UUID  `json:"id"`
	ParentID   *uuid.UUID `json:"parent_id,omitempty"`
	Name       string     `json:"name"`
	Type       string     `json:"type"`
	Icon       *string    `json:"icon,omitempty"`
	Color      *string    `json:"color,omitempty"`
	IsSystem   bool       `json:"is_system"`
	IsArchived bool       `json:"is_archived"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// CategorizationRuleDTO is the explicit wire representation for GET /api/v1/rules.
// Monetary thresholds are strictly int64 minor units with explicit ISO 4217 currency.
type CategorizationRuleDTO struct {
	ID              uuid.UUID  `json:"id"`
	CreatedByUserID uuid.UUID  `json:"created_by_user_id"`
	CategoryID      uuid.UUID  `json:"category_id"`
	Priority        int        `json:"priority"`
	Scope           string     `json:"scope"`
	AccountID       *uuid.UUID `json:"account_id,omitempty"`
	Direction       string     `json:"direction"`
	RuleType        string     `json:"rule_type"`
	MatchValue      string     `json:"match_value"`
	MinAmountMinor  *int64     `json:"min_amount_minor,omitempty"`
	MaxAmountMinor  *int64     `json:"max_amount_minor,omitempty"`
	Currency        *string    `json:"currency,omitempty"`
	IsActive        bool       `json:"is_active"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// TransferMatchExplanationDTO exposes deterministic matching evidence without floats.
type TransferMatchExplanationDTO struct {
	RuleVersion             string   `json:"rule_version"`
	Tier                    int      `json:"tier"`
	Scenario                string   `json:"scenario"`
	EvidenceCodes           []string `json:"evidence_codes"`
	Summary                 string   `json:"summary"`
	TimeDeltaSeconds        int64    `json:"time_delta_seconds"`
	PostedDeltaSeconds      *int64   `json:"posted_delta_seconds,omitempty"`
	AmountDeltaMinor        int64    `json:"amount_delta_minor"`
	FeeMinor                int64    `json:"fee_minor"`
	SourceCurrency          string   `json:"source_currency"`
	DestinationCurrency     string   `json:"destination_currency"`
	CrossCurrency           bool     `json:"cross_currency"`
	IsCreditCardRepayment   bool     `json:"is_credit_card_repayment"`
	AmbiguousCandidateCount int      `json:"ambiguous_candidate_count,omitempty"`
	OverridesPriorRejection bool     `json:"overrides_prior_rejection,omitempty"`
}

// TransferMatchDTO is the explicit wire representation for GET /api/v1/transfers/suggested.
// ConfidenceScore is serialized as an exact decimal string (NUMERIC(5,2), never float).
// FeeMinor is an exact int64 minor-unit integer.
type TransferMatchDTO struct {
	ID                    uuid.UUID                   `json:"id"`
	SourceTransactionID   uuid.UUID                   `json:"source_bank_transaction_id"`
	DestTransactionID     uuid.UUID                   `json:"destination_bank_transaction_id"`
	MatchType             string                      `json:"match_type"`
	ConfidenceScore       string                      `json:"confidence_score"`
	Status                string                      `json:"status"`
	FeeMinor              int64                       `json:"fee_minor"`
	IsCreditCardRepayment bool                        `json:"is_credit_card_repayment"`
	MatchedByUserID       *uuid.UUID                  `json:"matched_by_user_id,omitempty"`
	MatchedAt             time.Time                   `json:"matched_at"`
	Explanation           TransferMatchExplanationDTO `json:"explanation"`
	CreatedAt             time.Time                   `json:"created_at"`
	UpdatedAt             time.Time                   `json:"updated_at"`
}

// HandleHealth returns liveness status without exposing internal infrastructure details.
func (h *Handler) HandleHealth(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, HealthResponse{
		Status:     "UP",
		APIVersion: "v1",
	})
}

// HandleReady checks PostgreSQL pool readiness and returns 200 or 503 without leaking connection details.
func (h *Handler) HandleReady(w http.ResponseWriter, r *http.Request) {
	if h.pinger == nil {
		WriteJSON(w, http.StatusServiceUnavailable, ReadyResponse{
			Status:     "UNAVAILABLE",
			Database:   "DOWN",
			APIVersion: "v1",
		})
		return
	}
	timeout := h.readTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	if err := h.pinger.Ping(ctx); err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, ReadyResponse{
			Status:     "UNAVAILABLE",
			Database:   "DOWN",
			APIVersion: "v1",
		})
		return
	}
	WriteJSON(w, http.StatusOK, ReadyResponse{
		Status:     "READY",
		Database:   "UP",
		APIVersion: "v1",
	})
}

// HandleListCategories returns bounded keyset-paginated categories for the authenticated family.
func (h *Handler) HandleListCategories(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}

	page, err := ParsePageParams(r, SortKeyCategories)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	catType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	if catType != "" && catType != "expense" && catType != "income" && catType != "transfer" {
		WriteError(w, r, BadRequest(CodeInvalidFilter, "invalid category type filter", FieldError{
			Name:   "type",
			Reason: "must be one of: expense, income, transfer",
		}))
		return
	}

	includeArchived := false
	if rawArch := strings.TrimSpace(r.URL.Query().Get("include_archived")); rawArch != "" {
		parsed, err := strconv.ParseBool(rawArch)
		if err != nil {
			WriteError(w, r, BadRequest(CodeInvalidFilter, "invalid include_archived filter", FieldError{
				Name:   "include_archived",
				Reason: "must be true or false",
			}))
			return
		}
		includeArchived = parsed
	}

	if h.categories == nil {
		WriteError(w, r, ServiceUnavailable("categories service is unavailable"))
		return
	}

	records, hasMore, err := h.categories.ListCategories(r.Context(), p.FamilyID, CategoryListFilter{
		Type:            catType,
		IncludeArchived: includeArchived,
		Limit:           page.Limit,
		Cursor:          page.Cursor,
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	items := make([]CategoryDTO, 0, len(records))
	for _, rec := range records {
		var archAt *time.Time
		if rec.ArchivedAt != nil {
			u := rec.ArchivedAt.UTC()
			archAt = &u
		}
		items = append(items, CategoryDTO{
			ID:         rec.ID,
			ParentID:   rec.ParentID,
			Name:       rec.Name,
			Type:       rec.Type,
			Icon:       rec.Icon,
			Color:      rec.Color,
			IsSystem:   rec.IsSystem,
			IsArchived: rec.IsArchived,
			ArchivedAt: archAt,
			CreatedAt:  rec.CreatedAt.UTC(),
			UpdatedAt:  rec.UpdatedAt.UTC(),
		})
	}

	var nextCursor *string
	if hasMore && len(records) > 0 {
		last := records[len(records)-1]
		flag := last.IsSystem
		label := last.Name
		encoded, err := EncodeCursor(KeysetCursor{
			SortKey: SortKeyCategories,
			ID:      last.ID,
			Flag:    &flag,
			Label:   &label,
		})
		if err != nil {
			WriteError(w, r, InternalError())
			return
		}
		nextCursor = &encoded
	}

	WriteJSON(w, http.StatusOK, NewPageResponse(items, page.Limit, hasMore, nextCursor))
}

// HandleListRules lists categorization rules for the authenticated family via categorizer.Service.
func (h *Handler) HandleListRules(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}

	page, err := ParsePageParams(r, SortKeyRules)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	q := r.URL.Query()
	scopeFilter := strings.ToLower(strings.TrimSpace(q.Get("scope")))
	if scopeFilter != "" && !categorizer.RuleScope(scopeFilter).IsValid() {
		WriteError(w, r, BadRequest(CodeInvalidFilter, "invalid rule scope filter", FieldError{
			Name:   "scope",
			Reason: "must be one of: family, user",
		}))
		return
	}

	ruleTypeFilter := strings.ToLower(strings.TrimSpace(q.Get("rule_type")))
	if ruleTypeFilter != "" && !categorizer.RuleType(ruleTypeFilter).IsValid() {
		WriteError(w, r, BadRequest(CodeInvalidFilter, "invalid rule_type filter", FieldError{
			Name:   "rule_type",
			Reason: "must be one of: merchant_name_exact, merchant_name_contains, mcc_code, description_regex, amount_range",
		}))
		return
	}

	var activeFilter *bool
	if rawActive := strings.TrimSpace(q.Get("is_active")); rawActive != "" {
		parsed, err := strconv.ParseBool(rawActive)
		if err != nil {
			WriteError(w, r, BadRequest(CodeInvalidFilter, "invalid is_active filter", FieldError{
				Name:   "is_active",
				Reason: "must be true or false",
			}))
			return
		}
		activeFilter = &parsed
	}

	if page.Cursor != nil && (page.Cursor.Rank == nil || page.Cursor.Timestamp == nil) {
		WriteError(w, r, BadRequest(CodeInvalidCursor, "rules pagination cursor is missing sort key fields", FieldError{
			Name:   "cursor",
			Reason: "missing required sort key fields",
		}))
		return
	}

	if h.rules == nil {
		WriteError(w, r, ServiceUnavailable("categorizer service is unavailable"))
		return
	}

	allRules, err := h.rules.ListRules(r.Context(), p.FamilyID)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	filtered := make([]categorizer.Rule, 0, len(allRules))
	for _, rule := range allRules {
		if scopeFilter != "" && string(rule.Scope) != scopeFilter {
			continue
		}
		if ruleTypeFilter != "" && string(rule.RuleType) != ruleTypeFilter {
			continue
		}
		if activeFilter != nil && rule.IsActive != *activeFilter {
			continue
		}
		if page.Cursor != nil && !ruleAfterCursor(rule, page.Cursor) {
			continue
		}
		filtered = append(filtered, rule)
	}

	hasMore := len(filtered) > page.Limit
	if hasMore {
		filtered = filtered[:page.Limit]
	}

	items := make([]CategorizationRuleDTO, 0, len(filtered))
	for _, rule := range filtered {
		items = append(items, CategorizationRuleDTO{
			ID:              rule.ID,
			CreatedByUserID: rule.CreatedByUserID,
			CategoryID:      rule.CategoryID,
			Priority:        rule.Priority,
			Scope:           string(rule.Scope),
			AccountID:       rule.AccountID,
			Direction:       string(rule.Direction),
			RuleType:        string(rule.RuleType),
			MatchValue:      rule.MatchValue,
			MinAmountMinor:  rule.MinAmountMinor,
			MaxAmountMinor:  rule.MaxAmountMinor,
			Currency:        rule.Currency,
			IsActive:        rule.IsActive,
			CreatedAt:       rule.CreatedAt.UTC(),
			UpdatedAt:       rule.UpdatedAt.UTC(),
		})
	}

	var nextCursor *string
	if hasMore && len(filtered) > 0 {
		last := filtered[len(filtered)-1]
		rank := last.Priority
		ts := last.CreatedAt.UTC()
		encoded, err := EncodeCursor(KeysetCursor{
			SortKey:   SortKeyRules,
			ID:        last.ID,
			Rank:      &rank,
			Timestamp: &ts,
		})
		if err != nil {
			WriteError(w, r, InternalError())
			return
		}
		nextCursor = &encoded
	}

	WriteJSON(w, http.StatusOK, NewPageResponse(items, page.Limit, hasMore, nextCursor))
}

func ruleAfterCursor(rule categorizer.Rule, cur *KeysetCursor) bool {
	if rule.Priority != *cur.Rank {
		return rule.Priority > *cur.Rank
	}
	ruleTS := rule.CreatedAt.UTC()
	curTS := cur.Timestamp.UTC()
	if !ruleTS.Equal(curTS) {
		return ruleTS.After(curTS)
	}
	return bytes.Compare(rule.ID[:], cur.ID[:]) > 0
}

// HandleListSuggestedTransfers lists pending suggested transfer matches via transfermatch.Service.
func (h *Handler) HandleListSuggestedTransfers(w http.ResponseWriter, r *http.Request) {
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}

	page, err := ParsePageParams(r, SortKeySuggestedTransfers)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	var curScoreBps int
	if page.Cursor != nil {
		if page.Cursor.Score == nil || page.Cursor.Timestamp == nil {
			WriteError(w, r, BadRequest(CodeInvalidCursor, "transfer pagination cursor is missing sort key fields", FieldError{
				Name:   "cursor",
				Reason: "missing required sort key fields",
			}))
			return
		}
		var ok bool
		curScoreBps, ok = parseConfidenceBps(*page.Cursor.Score)
		if !ok {
			WriteError(w, r, BadRequest(CodeInvalidCursor, "transfer pagination cursor has invalid confidence_score", FieldError{
				Name:   "cursor",
				Reason: "invalid score format",
			}))
			return
		}
	}

	if h.transfers == nil {
		WriteError(w, r, ServiceUnavailable("transfer matching service is unavailable"))
		return
	}

	allMatches, err := h.transfers.ListSuggestedMatches(r.Context(), p.FamilyID)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	filtered := make([]transfermatch.TransferMatch, 0, len(allMatches))
	for _, tm := range allMatches {
		if page.Cursor != nil && !transferAfterCursor(tm, curScoreBps, page.Cursor) {
			continue
		}
		filtered = append(filtered, tm)
	}

	hasMore := len(filtered) > page.Limit
	if hasMore {
		filtered = filtered[:page.Limit]
	}

	items := make([]TransferMatchDTO, 0, len(filtered))
	for _, tm := range filtered {
		evidence := tm.Explanation.EvidenceCodes
		if evidence == nil {
			evidence = make([]string, 0)
		}
		items = append(items, TransferMatchDTO{
			ID:                    tm.ID,
			SourceTransactionID:   tm.SourceTxID,
			DestTransactionID:     tm.DestTxID,
			MatchType:             string(tm.MatchType),
			ConfidenceScore:       tm.ConfidenceScore,
			Status:                string(tm.Status),
			FeeMinor:              tm.FeeMinor,
			IsCreditCardRepayment: tm.IsCreditCardRepayment,
			MatchedByUserID:       tm.MatchedByUserID,
			MatchedAt:             tm.MatchedAt.UTC(),
			Explanation: TransferMatchExplanationDTO{
				RuleVersion:             tm.Explanation.RuleVersion,
				Tier:                    tm.Explanation.Tier,
				Scenario:                tm.Explanation.Scenario,
				EvidenceCodes:           evidence,
				Summary:                 tm.Explanation.Summary,
				TimeDeltaSeconds:        tm.Explanation.TimeDeltaSeconds,
				PostedDeltaSeconds:      tm.Explanation.PostedDeltaSeconds,
				AmountDeltaMinor:        tm.Explanation.AmountDeltaMinor,
				FeeMinor:                tm.Explanation.FeeMinor,
				SourceCurrency:          tm.Explanation.SourceCurrency,
				DestinationCurrency:     tm.Explanation.DestinationCurrency,
				CrossCurrency:           tm.Explanation.CrossCurrency,
				IsCreditCardRepayment:   tm.Explanation.IsCreditCardRepayment,
				AmbiguousCandidateCount: tm.Explanation.AmbiguousCandidateCount,
				OverridesPriorRejection: tm.Explanation.OverridesPriorRejection,
			},
			CreatedAt: tm.CreatedAt.UTC(),
			UpdatedAt: tm.UpdatedAt.UTC(),
		})
	}

	var nextCursor *string
	if hasMore && len(filtered) > 0 {
		last := filtered[len(filtered)-1]
		score := last.ConfidenceScore
		ts := last.CreatedAt.UTC()
		encoded, err := EncodeCursor(KeysetCursor{
			SortKey:   SortKeySuggestedTransfers,
			ID:        last.ID,
			Score:     &score,
			Timestamp: &ts,
		})
		if err != nil {
			WriteError(w, r, InternalError())
			return
		}
		nextCursor = &encoded
	}

	WriteJSON(w, http.StatusOK, NewPageResponse(items, page.Limit, hasMore, nextCursor))
}

func transferAfterCursor(tm transfermatch.TransferMatch, curScoreBps int, cur *KeysetCursor) bool {
	tmScoreBps, ok := parseConfidenceBps(tm.ConfidenceScore)
	if !ok {
		return false
	}
	// Ordered by confidence_score DESC, created_at ASC, id ASC.
	if tmScoreBps != curScoreBps {
		return tmScoreBps < curScoreBps
	}
	tmTS := tm.CreatedAt.UTC()
	curTS := cur.Timestamp.UTC()
	if !tmTS.Equal(curTS) {
		return tmTS.After(curTS)
	}
	return bytes.Compare(tm.ID[:], cur.ID[:]) > 0
}

// parseConfidenceBps parses a NUMERIC(5,2) decimal string (e.g. "98.50", "100.00") into exact
// integer basis points (0..10000) without floating-point conversion.
func parseConfidenceBps(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, false
	}
	whole, err := strconv.Atoi(parts[0])
	if err != nil || whole < 0 || whole > 100 {
		return 0, false
	}
	frac := 0
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 0 || len(f) > 2 {
			return 0, false
		}
		if len(f) == 1 {
			f += "0"
		}
		frac, err = strconv.Atoi(f)
		if err != nil || frac < 0 || frac > 99 {
			return 0, false
		}
	}
	bps := whole*100 + frac
	if bps < 0 || bps > 10000 {
		return 0, false
	}
	return bps, true
}
