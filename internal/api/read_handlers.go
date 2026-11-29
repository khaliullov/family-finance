package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/analytics"
	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/domain"
)

const (
	// SortKeyTransactions identifies deterministic ordering (event_time DESC, view_id DESC).
	SortKeyTransactions = "transactions_time_desc"
	// SortKeyTransfers identifies deterministic ordering (event_time DESC, record_kind ASC, id DESC).
	SortKeyTransfers = "transfers_time_desc"
)

// AnalyticsReader abstracts Stage 4.2 read-only transaction, transfer, and analytics queries.
type AnalyticsReader interface {
	ListTransactions(ctx context.Context, familyID uuid.UUID, filter analytics.TransactionFilter) ([]analytics.TransactionRecord, bool, error)
	GetTransactionDetail(ctx context.Context, familyID uuid.UUID, rawID string) (*analytics.TransactionRecord, error)
	ListTransfers(ctx context.Context, familyID uuid.UUID, filter analytics.TransferFilter) ([]analytics.TransferRecord, bool, error)
	GetSummary(ctx context.Context, familyID uuid.UUID, filter analytics.AnalyticsFilter) ([]analytics.SummaryCurrencyTotals, error)
	GetCashflow(ctx context.Context, familyID uuid.UUID, filter analytics.AnalyticsFilter) ([]analytics.CashflowCurrencySeries, error)
	GetCategoryBreakdown(ctx context.Context, familyID uuid.UUID, filter analytics.AnalyticsFilter) ([]analytics.CategoryBreakdownCurrencyGroup, error)
	GetAccountAggregates(ctx context.Context, familyID uuid.UUID, filter analytics.AnalyticsFilter) ([]analytics.AccountAggregateRecord, []analytics.AccountCurrencySummary, error)
}

// ReadHandler exposes Stage 4.2 read-only transactions, transfers, and analytics endpoints.
type ReadHandler struct {
	reader      AnalyticsReader
	cursorCodec *SignedCursorCodec
	nowFunc     func() time.Time
}

// NewReadHandler constructs the Stage 4.2 read-only handler with DI.
func NewReadHandler(reader AnalyticsReader, cursorCodec *SignedCursorCodec) *ReadHandler {
	if cursorCodec == nil {
		cursorCodec = NewSignedCursorCodec("")
	}
	return &ReadHandler{
		reader:      reader,
		cursorCodec: cursorCodec,
		nowFunc:     func() time.Time { return time.Now().UTC() },
	}
}

// RegisterRoutes attaches all 7 Stage 4.2 read-only /api/v1 endpoints guarded by auth + read RBAC.
func (h *ReadHandler) RegisterRoutes(mux *http.ServeMux, authMw func(http.Handler) http.Handler) {
	readGuard := func(fn http.HandlerFunc) http.Handler {
		return authMw(RequireRolesMiddleware(RoleOwner, RolePartner, RoleViewer)(fn))
	}

	mux.Handle("GET /api/v1/transactions", readGuard(h.HandleListTransactions))
	mux.Handle("GET /api/v1/transactions/{id}", readGuard(h.HandleGetTransactionDetail))
	mux.Handle("GET /api/v1/transfers", readGuard(h.HandleListTransfers))
	mux.Handle("GET /api/v1/analytics/summary", readGuard(h.HandleAnalyticsSummary))
	mux.Handle("GET /api/v1/analytics/cashflow", readGuard(h.HandleAnalyticsCashflow))
	mux.Handle("GET /api/v1/analytics/categories", readGuard(h.HandleAnalyticsCategories))
	mux.Handle("GET /api/v1/analytics/accounts", readGuard(h.HandleAnalyticsAccounts))
}

// =========================================================================
// Explicit Wire DTOs (zero raw DB structs, zero floats, zero internal fields)
// =========================================================================

type TransactionEntryDTO struct {
	ID                   uuid.UUID                  `json:"id"`
	AccountID            uuid.UUID                  `json:"account_id"`
	AmountMinor          int64                      `json:"amount_minor"`
	Currency             string                     `json:"currency"`
	Classification       string                     `json:"classification"`
	BeneficiaryType      string                     `json:"beneficiary_type"`
	PayerUserID          *uuid.UUID                 `json:"payer_user_id,omitempty"`
	Category             *analytics.SafeCategoryRef `json:"category"`
	CategorySource       string                     `json:"category_source"`
	CategorizedByRuleID  *uuid.UUID                 `json:"categorized_by_rule_id,omitempty"`
	CategorizationReason *string                    `json:"categorization_reason,omitempty"`
	CategorizedAt        *time.Time                 `json:"categorized_at,omitempty"`
	TransferMatchID      *uuid.UUID                 `json:"transfer_match_id,omitempty"`
	TransferMatchStatus  *string                    `json:"transfer_match_status,omitempty"`
	UserComment          *string                    `json:"user_comment,omitempty"`
	IsSplit              bool                       `json:"is_split"`
	IsManual             bool                       `json:"is_manual"`
	EntryTime            time.Time                  `json:"entry_time"`
	CreatedAt            time.Time                  `json:"created_at"`
	UpdatedAt            time.Time                  `json:"updated_at"`
}

type TransactionViewDTO struct {
	ViewID                   string                   `json:"view_id"`
	ID                       uuid.UUID                `json:"id"`
	Source                   string                   `json:"source"`
	Account                  analytics.SafeAccountRef `json:"account"`
	CardID                   *uuid.UUID               `json:"card_id,omitempty"`
	AmountMinor              int64                    `json:"amount_minor"`
	Currency                 string                   `json:"currency"`
	OriginalAmountMinor      *int64                   `json:"original_amount_minor,omitempty"`
	OriginalCurrency         *string                  `json:"original_currency,omitempty"`
	BookingStatus            string                   `json:"booking_status"`
	OperationType            string                   `json:"operation_type"`
	TransactionTime          time.Time                `json:"transaction_time"`
	PostedTime               *time.Time               `json:"posted_time,omitempty"`
	MerchantName             *string                  `json:"merchant_name,omitempty"`
	Description              string                   `json:"description"`
	MCC                      *int                     `json:"mcc,omitempty"`
	BankCategory             *string                  `json:"bank_category,omitempty"`
	RelatedBankTransactionID *uuid.UUID               `json:"related_bank_transaction_id,omitempty"`
	IsSplit                  bool                     `json:"is_split"`
	Entries                  []TransactionEntryDTO    `json:"entries"`
	CreatedAt                time.Time                `json:"created_at"`
	UpdatedAt                time.Time                `json:"updated_at"`
}

type TransferItemDTO struct {
	ID                    uuid.UUID                    `json:"id"`
	RecordKind            string                       `json:"record_kind"`
	Status                string                       `json:"status"`
	MatchType             *string                      `json:"match_type,omitempty"`
	ConfidenceScore       *string                      `json:"confidence_score,omitempty"`
	FeeMinor              int64                        `json:"fee_minor"`
	IsCreditCardRepayment bool                         `json:"is_credit_card_repayment"`
	IsOneSided            bool                         `json:"is_one_sided"`
	SourceLeg             *analytics.TransferLegRecord `json:"source_leg"`
	DestinationLeg        *analytics.TransferLegRecord `json:"destination_leg"`
	Explanation           *TransferMatchExplanationDTO `json:"explanation,omitempty"`
	EventTime             time.Time                    `json:"event_time"`
	CreatedAt             time.Time                    `json:"created_at"`
	UpdatedAt             time.Time                    `json:"updated_at"`
}

type PeriodComparisonDTO struct {
	From                  time.Time `json:"from"`
	To                    time.Time `json:"to"`
	TotalIncomeMinor      int64     `json:"total_income_minor"`
	TotalExpenseMinor     int64     `json:"total_expense_minor"`
	NetCashflowMinor      int64     `json:"net_cashflow_minor"`
	IncomeDeltaMinor      int64     `json:"income_delta_minor"`
	ExpenseDeltaMinor     int64     `json:"expense_delta_minor"`
	NetCashflowDeltaMinor int64     `json:"net_cashflow_delta_minor"`
	TransactionCount      int64     `json:"transaction_count"`
	EntryCount            int64     `json:"entry_count"`
}

type SummaryCurrencyDTO struct {
	Currency                  string               `json:"currency"`
	TotalIncomeMinor          int64                `json:"total_income_minor"`
	TotalExpenseMinor         int64                `json:"total_expense_minor"`
	NetCashflowMinor          int64                `json:"net_cashflow_minor"`
	TransactionCount          int64                `json:"transaction_count"`
	EntryCount                int64                `json:"entry_count"`
	ConfirmedTransferOutMinor int64                `json:"confirmed_transfer_out_minor"`
	ConfirmedTransferCount    int64                `json:"confirmed_transfer_count"`
	PendingExcludedCount      int64                `json:"pending_excluded_count"`
	Comparison                *PeriodComparisonDTO `json:"comparison,omitempty"`
}

type AnalyticsSummaryResponseDTO struct {
	From              time.Time            `json:"from"`
	To                time.Time            `json:"to"`
	Timezone          string               `json:"timezone"`
	IncludeArchived   bool                 `json:"include_archived"`
	TransfersExcluded bool                 `json:"transfers_excluded"`
	PendingExcluded   bool                 `json:"pending_excluded"`
	Currencies        []SummaryCurrencyDTO `json:"currencies"`
}

type CashflowBucketDTO struct {
	BucketStart      time.Time `json:"bucket_start"`
	BucketEnd        time.Time `json:"bucket_end"`
	IncomeMinor      int64     `json:"income_minor"`
	ExpenseMinor     int64     `json:"expense_minor"`
	NetCashflowMinor int64     `json:"net_cashflow_minor"`
	TransactionCount int64     `json:"transaction_count"`
	EntryCount       int64     `json:"entry_count"`
}

type CashflowCurrencyDTO struct {
	Currency          string              `json:"currency"`
	TotalIncomeMinor  int64               `json:"total_income_minor"`
	TotalExpenseMinor int64               `json:"total_expense_minor"`
	NetCashflowMinor  int64               `json:"net_cashflow_minor"`
	Buckets           []CashflowBucketDTO `json:"buckets"`
}

type AnalyticsCashflowResponseDTO struct {
	From              time.Time             `json:"from"`
	To                time.Time             `json:"to"`
	Timezone          string                `json:"timezone"`
	Granularity       string                `json:"granularity"`
	IncludeArchived   bool                  `json:"include_archived"`
	TransfersExcluded bool                  `json:"transfers_excluded"`
	PendingExcluded   bool                  `json:"pending_excluded"`
	Currencies        []CashflowCurrencyDTO `json:"currencies"`
}

type CategoryBreakdownItemDTO struct {
	CategoryID       *uuid.UUID `json:"category_id"`
	ParentCategoryID *uuid.UUID `json:"parent_category_id,omitempty"`
	CategoryName     string     `json:"category_name"`
	CategoryIcon     *string    `json:"category_icon,omitempty"`
	CategoryColor    *string    `json:"category_color,omitempty"`
	IsUncategorized  bool       `json:"is_uncategorized"`
	Classification   string     `json:"classification"`
	TotalAmountMinor int64      `json:"total_amount_minor"`
	TransactionCount int64      `json:"transaction_count"`
	EntryCount       int64      `json:"entry_count"`
	ShareBps         int64      `json:"share_bps"`
	SharePercent     string     `json:"share_percent"`
}

type CategoryBreakdownCurrencyDTO struct {
	Currency          string                     `json:"currency"`
	TotalExpenseMinor int64                      `json:"total_expense_minor"`
	TotalIncomeMinor  int64                      `json:"total_income_minor"`
	Expenses          []CategoryBreakdownItemDTO `json:"expenses"`
	Income            []CategoryBreakdownItemDTO `json:"income"`
}

type AnalyticsCategoriesResponseDTO struct {
	From              time.Time                      `json:"from"`
	To                time.Time                      `json:"to"`
	Timezone          string                         `json:"timezone"`
	IncludeArchived   bool                           `json:"include_archived"`
	TransfersExcluded bool                           `json:"transfers_excluded"`
	PendingExcluded   bool                           `json:"pending_excluded"`
	Currencies        []CategoryBreakdownCurrencyDTO `json:"currencies"`
}

type AccountAggregateDTO struct {
	Account             analytics.SafeAccountRef `json:"account"`
	PeriodIncomeMinor   int64                    `json:"period_income_minor"`
	PeriodExpenseMinor  int64                    `json:"period_expense_minor"`
	PeriodNetMovement   int64                    `json:"period_net_movement_minor"`
	PeriodTransferIn    int64                    `json:"period_transfer_in_minor"`
	PeriodTransferOut   int64                    `json:"period_transfer_out_minor"`
	TransactionCount    int64                    `json:"transaction_count"`
	EntryCount          int64                    `json:"entry_count"`
	CurrentBalanceMinor *int64                   `json:"current_balance_minor"`
	CurrentBalanceState string                   `json:"current_balance_state"`
	DebtBalanceMinor    *int64                   `json:"debt_balance_minor"`
	DebtBalanceState    string                   `json:"debt_balance_state"`
	BalanceUpdatedAt    *time.Time               `json:"balance_updated_at,omitempty"`
	BalanceSource       *string                  `json:"balance_source,omitempty"`
}

type AccountCurrencySummaryDTO struct {
	Currency            string `json:"currency"`
	AccountCount        int    `json:"account_count"`
	PeriodIncomeMinor   int64  `json:"period_income_minor"`
	PeriodExpenseMinor  int64  `json:"period_expense_minor"`
	PeriodNetMovement   int64  `json:"period_net_movement_minor"`
	KnownAssetsMinor    int64  `json:"known_assets_minor"`
	KnownDebtMinor      int64  `json:"known_debt_minor"`
	KnownNetWorthMinor  int64  `json:"known_net_worth_minor"`
	UnknownBalanceCount int    `json:"unknown_balance_count"`
}

type AnalyticsAccountsResponseDTO struct {
	From            time.Time                   `json:"from"`
	To              time.Time                   `json:"to"`
	Timezone        string                      `json:"timezone"`
	IncludeArchived bool                        `json:"include_archived"`
	Accounts        []AccountAggregateDTO       `json:"accounts"`
	CurrencyTotals  []AccountCurrencySummaryDTO `json:"currency_totals"`
}

// =========================================================================
// Strict Query Validation Helpers
// =========================================================================

func rejectBodyOnGET(r *http.Request) error {
	if r.ContentLength > 0 {
		return httpx.BadRequest(httpx.CodeBadRequest, "GET requests must not include a request body")
	}
	if r.Body != nil {
		var buf [1]byte
		n, err := r.Body.Read(buf[:])
		if n > 0 {
			return httpx.BadRequest(httpx.CodeBadRequest, "GET requests must not include a request body")
		}
		if err != nil && err != io.EOF {
			return httpx.BadRequest(httpx.CodeBadRequest, "invalid request body")
		}
	}
	return nil
}

func validateAllowedQueryParams(r *http.Request, allowed ...string) error {
	allowSet := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allowSet[k] = struct{}{}
	}
	q := r.URL.Query()
	for key, vals := range q {
		if _, ok := allowSet[key]; !ok {
			return httpx.BadRequest(httpx.CodeInvalidFilter, "unsupported query parameter", httpx.FieldError{
				Name:   key,
				Reason: "unsupported query parameter",
			})
		}
		if len(vals) > 1 {
			return httpx.BadRequest(httpx.CodeInvalidFilter, "duplicate query parameter is not allowed", httpx.FieldError{
				Name:   key,
				Reason: "parameter must be specified at most once",
			})
		}
	}
	return nil
}

func parseStrictOptionalBool(r *http.Request, param string) (*bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(param))
	if raw == "" {
		return nil, nil
	}
	switch strings.ToLower(raw) {
	case "true":
		v := true
		return &v, nil
	case "false":
		v := false
		return &v, nil
	default:
		return nil, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid boolean query parameter", httpx.FieldError{
			Name:   param,
			Reason: "must be true or false",
		})
	}
}

func parseOptionalInt64(r *http.Request, param string) (*int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(param))
	if raw == "" {
		return nil, nil
	}
	val, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid integer minor-unit amount filter", httpx.FieldError{
			Name:   param,
			Reason: "must be a valid signed 64-bit integer in minor units",
		})
	}
	return &val, nil
}

func parseBoundedLimit(r *http.Request) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return DefaultPageLimit, nil
	}
	val, err := strconv.Atoi(raw)
	if err != nil || val < 1 || val > MaxPageLimit {
		return 0, httpx.BadRequest(httpx.CodeInvalidPagination, "invalid pagination limit", httpx.FieldError{
			Name:   "limit",
			Reason: "must be an integer between 1 and 100",
		})
	}
	return val, nil
}

func (h *ReadHandler) parseAnalyticsWindow(r *http.Request) (from, to time.Time, err error) {
	rawFrom := strings.TrimSpace(r.URL.Query().Get("from"))
	rawTo := strings.TrimSpace(r.URL.Query().Get("to"))
	if (rawFrom == "") != (rawTo == "") {
		return time.Time{}, time.Time{}, httpx.BadRequest(httpx.CodeInvalidFilter, "both from and to timestamps must be provided together", httpx.FieldError{
			Name:   "from",
			Reason: "provide both from and to RFC3339 timestamps, or omit both for the default 30-day UTC window",
		})
	}
	if rawFrom == "" && rawTo == "" {
		now := h.nowFunc().UTC()
		return now.Add(-30 * 24 * time.Hour), now, nil
	}
	f, t, err := httpx.ParseTimeRange(r, "from", "to", analytics.MaxDateRangeSpan)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return f.UTC(), t.UTC(), nil
}

// =========================================================================
// 1. GET /api/v1/transactions
// =========================================================================

func (h *ReadHandler) HandleListTransactions(w http.ResponseWriter, r *http.Request) {
	if err := rejectBodyOnGET(r); err != nil {
		WriteError(w, r, err)
		return
	}
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateAllowedQueryParams(r,
		"account_id", "category_id", "status", "type", "from", "to",
		"min_amount", "max_amount", "search", "include_archived", "limit", "cursor",
	); err != nil {
		WriteError(w, r, err)
		return
	}

	limit, err := parseBoundedLimit(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	accountID, err := httpx.ParseOptionalQueryUUID(r, "account_id")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	categoryID, err := httpx.ParseOptionalQueryUUID(r, "category_id")
	if err != nil {
		WriteError(w, r, err)
		return
	}

	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	if status != "" && !domain.BookingStatus(status).IsValid() {
		WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid status filter", httpx.FieldError{
			Name:   "status",
			Reason: "must be one of: pending, posted, cancelled",
		}))
		return
	}

	rawType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	var opType, classification string
	if rawType != "" {
		switch rawType {
		case "purchase", "refund", "transfer_out", "transfer_in", "atm_cash", "fee", "card_check":
			opType = rawType
		case "expense", "income", "transfer", "debt_repayment", "excluded":
			classification = rawType
		default:
			WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid type filter", httpx.FieldError{
				Name:   "type",
				Reason: "must be a valid operation_type (purchase, refund, transfer_out, transfer_in, atm_cash, fee, card_check) or classification (expense, income, transfer, debt_repayment, excluded)",
			}))
			return
		}
	}

	from, to, err := httpx.ParseTimeRange(r, "from", "to", analytics.MaxDateRangeSpan)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	minAmt, err := parseOptionalInt64(r, "min_amount")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	maxAmt, err := parseOptionalInt64(r, "max_amount")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if minAmt != nil && maxAmt != nil && *minAmt > *maxAmt {
		WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid amount range", httpx.FieldError{
			Name:   "min_amount",
			Reason: "min_amount must not be greater than max_amount",
		}))
		return
	}

	search := strings.TrimSpace(r.URL.Query().Get("search"))
	if utf8.RuneCountInString(search) > analytics.MaxSearchLength {
		WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "search query exceeds maximum length", httpx.FieldError{
			Name:   "search",
			Reason: fmt.Sprintf("must not exceed %d characters", analytics.MaxSearchLength),
		}))
		return
	}

	incArchPtr, err := parseStrictOptionalBool(r, "include_archived")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	includeArchived := incArchPtr != nil && *incArchPtr

	canonicalFilter := fmt.Sprintf("acc=%s|cat=%s|st=%s|op=%s|cl=%s|from=%s|to=%s|min=%s|max=%s|q=%s|arch=%t",
		uuidPtrStr(accountID), uuidPtrStr(categoryID), status, opType, classification,
		timePtrStr(from), timePtrStr(to), int64PtrStr(minAmt), int64PtrStr(maxAmt),
		strings.ToLower(search), includeArchived,
	)
	filterBinding := ComputeFilterBinding(p.FamilyID, canonicalFilter)

	var cursorPos *analytics.KeysetPosition
	if rawCur := r.URL.Query().Get("cursor"); strings.TrimSpace(rawCur) != "" {
		decoded, err := h.cursorCodec.Decode(rawCur, SortKeyTransactions, filterBinding)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		cursorPos = &analytics.KeysetPosition{
			EventTime: decoded.EventTime,
			TieID:     decoded.TieID,
		}
	}

	if h.reader == nil {
		WriteError(w, r, ServiceUnavailable("transactions service is unavailable"))
		return
	}

	records, hasMore, err := h.reader.ListTransactions(r.Context(), p.FamilyID, analytics.TransactionFilter{
		AccountID:       accountID,
		CategoryID:      categoryID,
		Status:          status,
		OperationType:   opType,
		Classification:  classification,
		From:            from,
		To:              to,
		MinAmountMinor:  minAmt,
		MaxAmountMinor:  maxAmt,
		Search:          search,
		IncludeArchived: includeArchived,
		Limit:           limit,
		Cursor:          cursorPos,
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	items := make([]TransactionViewDTO, 0, len(records))
	for _, rec := range records {
		items = append(items, toTransactionViewDTO(rec))
	}

	var nextCursor *string
	if hasMore && len(records) > 0 {
		last := records[len(records)-1]
		tok, err := h.cursorCodec.Encode(SignedCursorPayload{
			SortKey:    SortKeyTransactions,
			FilterHash: filterBinding,
			EventTime:  last.TransactionTime.UTC(),
			TieID:      last.ViewID,
		})
		if err != nil {
			WriteError(w, r, InternalError())
			return
		}
		nextCursor = &tok
	}

	WriteJSON(w, http.StatusOK, NewPageResponse(items, limit, hasMore, nextCursor))
}

// =========================================================================
// 2. GET /api/v1/transactions/{id}
// =========================================================================

func (h *ReadHandler) HandleGetTransactionDetail(w http.ResponseWriter, r *http.Request) {
	if err := rejectBodyOnGET(r); err != nil {
		WriteError(w, r, err)
		return
	}
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateAllowedQueryParams(r); err != nil {
		WriteError(w, r, err)
		return
	}

	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isValidTransactionViewID(rawID) {
		WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid transaction identifier", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID, bt:<uuid>, or manual:<uuid>",
		}))
		return
	}

	if h.reader == nil {
		WriteError(w, r, ServiceUnavailable("transactions service is unavailable"))
		return
	}

	rec, err := h.reader.GetTransactionDetail(r.Context(), p.FamilyID, rawID)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	WriteJSON(w, http.StatusOK, toTransactionViewDTO(*rec))
}

func isValidTransactionViewID(raw string) bool {
	if raw == "" {
		return false
	}
	idPart := raw
	if strings.HasPrefix(raw, "bt:") {
		idPart = strings.TrimPrefix(raw, "bt:")
	} else if strings.HasPrefix(raw, "manual:") {
		idPart = strings.TrimPrefix(raw, "manual:")
	}
	parsed, err := uuid.Parse(idPart)
	return err == nil && parsed != uuid.Nil
}

// =========================================================================
// 3. GET /api/v1/transfers
// =========================================================================

func (h *ReadHandler) HandleListTransfers(w http.ResponseWriter, r *http.Request) {
	if err := rejectBodyOnGET(r); err != nil {
		WriteError(w, r, err)
		return
	}
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateAllowedQueryParams(r,
		"status", "match_type", "account_id", "from", "to",
		"is_credit_card_repayment", "include_unmatched", "limit", "cursor",
	); err != nil {
		WriteError(w, r, err)
		return
	}

	limit, err := parseBoundedLimit(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	if status != "" {
		switch status {
		case "suggested", "confirmed", "auto_confirmed", "rejected", "unmatched":
		default:
			WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid transfer status filter", httpx.FieldError{
				Name:   "status",
				Reason: "must be one of: suggested, confirmed, auto_confirmed, rejected, unmatched",
			}))
			return
		}
	}

	matchType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("match_type")))
	if matchType != "" {
		switch matchType {
		case "exact", "probable", "manual":
		default:
			WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid match_type filter", httpx.FieldError{
				Name:   "match_type",
				Reason: "must be one of: exact, probable, manual",
			}))
			return
		}
	}

	accountID, err := httpx.ParseOptionalQueryUUID(r, "account_id")
	if err != nil {
		WriteError(w, r, err)
		return
	}

	from, to, err := httpx.ParseTimeRange(r, "from", "to", analytics.MaxDateRangeSpan)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	isCCRepay, err := parseStrictOptionalBool(r, "is_credit_card_repayment")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	incUnmatchedPtr, err := parseStrictOptionalBool(r, "include_unmatched")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	includeUnmatched := incUnmatchedPtr != nil && *incUnmatchedPtr

	canonicalFilter := fmt.Sprintf("st=%s|mt=%s|acc=%s|from=%s|to=%s|cc=%s|unm=%t",
		status, matchType, uuidPtrStr(accountID), timePtrStr(from), timePtrStr(to), boolPtrStr(isCCRepay), includeUnmatched,
	)
	filterBinding := ComputeFilterBinding(p.FamilyID, canonicalFilter)

	var cursorPos *analytics.KeysetPosition
	if rawCur := r.URL.Query().Get("cursor"); strings.TrimSpace(rawCur) != "" {
		decoded, err := h.cursorCodec.Decode(rawCur, SortKeyTransfers, filterBinding)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if decoded.Kind != "match" && decoded.Kind != "unmatched" {
			WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidCursor, "invalid transfer cursor kind", httpx.FieldError{
				Name:   "cursor",
				Reason: "invalid cursor record kind",
			}))
			return
		}
		if parsed, err := uuid.Parse(decoded.TieID); err != nil || parsed == uuid.Nil {
			WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidCursor, "invalid transfer cursor identifier", httpx.FieldError{
				Name:   "cursor",
				Reason: "invalid cursor UUID",
			}))
			return
		}
		cursorPos = &analytics.KeysetPosition{
			EventTime: decoded.EventTime,
			TieID:     decoded.TieID,
			Kind:      decoded.Kind,
		}
	}

	if h.reader == nil {
		WriteError(w, r, ServiceUnavailable("transfers service is unavailable"))
		return
	}

	records, hasMore, err := h.reader.ListTransfers(r.Context(), p.FamilyID, analytics.TransferFilter{
		Status:                status,
		MatchType:             matchType,
		AccountID:             accountID,
		From:                  from,
		To:                    to,
		IsCreditCardRepayment: isCCRepay,
		IncludeUnmatched:      includeUnmatched,
		Limit:                 limit,
		Cursor:                cursorPos,
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	items := make([]TransferItemDTO, 0, len(records))
	for _, rec := range records {
		items = append(items, toTransferItemDTO(rec))
	}

	var nextCursor *string
	if hasMore && len(records) > 0 {
		last := records[len(records)-1]
		tok, err := h.cursorCodec.Encode(SignedCursorPayload{
			SortKey:    SortKeyTransfers,
			FilterHash: filterBinding,
			EventTime:  last.EventTime.UTC(),
			TieID:      last.ID.String(),
			Kind:       last.RecordKind,
		})
		if err != nil {
			WriteError(w, r, InternalError())
			return
		}
		nextCursor = &tok
	}

	WriteJSON(w, http.StatusOK, NewPageResponse(items, limit, hasMore, nextCursor))
}

// =========================================================================
// 4. GET /api/v1/analytics/summary
// =========================================================================

func (h *ReadHandler) HandleAnalyticsSummary(w http.ResponseWriter, r *http.Request) {
	if err := rejectBodyOnGET(r); err != nil {
		WriteError(w, r, err)
		return
	}
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateAllowedQueryParams(r, "from", "to", "currency", "account_id", "include_archived", "compare_previous"); err != nil {
		WriteError(w, r, err)
		return
	}

	filter, err := h.parseCommonAnalyticsFilter(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	cmpPtr, err := parseStrictOptionalBool(r, "compare_previous")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	filter.ComparePrevious = cmpPtr != nil && *cmpPtr

	if h.reader == nil {
		WriteError(w, r, ServiceUnavailable("analytics service is unavailable"))
		return
	}

	groups, err := h.reader.GetSummary(r.Context(), p.FamilyID, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	outGroups := make([]SummaryCurrencyDTO, 0, len(groups))
	for _, g := range groups {
		dto := SummaryCurrencyDTO{
			Currency:                  g.Currency,
			TotalIncomeMinor:          g.TotalIncomeMinor,
			TotalExpenseMinor:         g.TotalExpenseMinor,
			NetCashflowMinor:          g.NetCashflowMinor,
			TransactionCount:          g.TransactionCount,
			EntryCount:                g.EntryCount,
			ConfirmedTransferOutMinor: g.ConfirmedTransferOutMinor,
			ConfirmedTransferCount:    g.ConfirmedTransferCount,
			PendingExcludedCount:      g.PendingExcludedCount,
		}
		if g.Comparison != nil {
			dto.Comparison = &PeriodComparisonDTO{
				From:                  g.Comparison.From,
				To:                    g.Comparison.To,
				TotalIncomeMinor:      g.Comparison.TotalIncomeMinor,
				TotalExpenseMinor:     g.Comparison.TotalExpenseMinor,
				NetCashflowMinor:      g.Comparison.NetCashflowMinor,
				IncomeDeltaMinor:      g.Comparison.IncomeDeltaMinor,
				ExpenseDeltaMinor:     g.Comparison.ExpenseDeltaMinor,
				NetCashflowDeltaMinor: g.Comparison.NetCashflowDeltaMinor,
				TransactionCount:      g.Comparison.TransactionCount,
				EntryCount:            g.Comparison.EntryCount,
			}
		}
		outGroups = append(outGroups, dto)
	}

	WriteJSON(w, http.StatusOK, AnalyticsSummaryResponseDTO{
		From:              filter.From,
		To:                filter.To,
		Timezone:          "UTC",
		IncludeArchived:   filter.IncludeArchived,
		TransfersExcluded: true,
		PendingExcluded:   true,
		Currencies:        outGroups,
	})
}

// =========================================================================
// 5. GET /api/v1/analytics/cashflow
// =========================================================================

func (h *ReadHandler) HandleAnalyticsCashflow(w http.ResponseWriter, r *http.Request) {
	if err := rejectBodyOnGET(r); err != nil {
		WriteError(w, r, err)
		return
	}
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateAllowedQueryParams(r, "from", "to", "granularity", "currency", "account_id", "include_archived"); err != nil {
		WriteError(w, r, err)
		return
	}

	filter, err := h.parseCommonAnalyticsFilter(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	granStr := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("granularity")))
	if granStr == "" {
		filter.Granularity = analytics.GranularityMonth
	} else {
		g := analytics.Granularity(granStr)
		if !g.IsValid() {
			WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid granularity parameter", httpx.FieldError{
				Name:   "granularity",
				Reason: "must be one of: day, week, month",
			}))
			return
		}
		filter.Granularity = g
	}

	if h.reader == nil {
		WriteError(w, r, ServiceUnavailable("analytics service is unavailable"))
		return
	}

	seriesList, err := h.reader.GetCashflow(r.Context(), p.FamilyID, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	outSeries := make([]CashflowCurrencyDTO, 0, len(seriesList))
	for _, s := range seriesList {
		buckets := make([]CashflowBucketDTO, 0, len(s.Buckets))
		for _, b := range s.Buckets {
			buckets = append(buckets, CashflowBucketDTO{
				BucketStart:      b.BucketStart,
				BucketEnd:        b.BucketEnd,
				IncomeMinor:      b.IncomeMinor,
				ExpenseMinor:     b.ExpenseMinor,
				NetCashflowMinor: b.NetCashflowMinor,
				TransactionCount: b.TransactionCount,
				EntryCount:       b.EntryCount,
			})
		}
		outSeries = append(outSeries, CashflowCurrencyDTO{
			Currency:          s.Currency,
			TotalIncomeMinor:  s.TotalIncomeMinor,
			TotalExpenseMinor: s.TotalExpenseMinor,
			NetCashflowMinor:  s.NetCashflowMinor,
			Buckets:           buckets,
		})
	}

	WriteJSON(w, http.StatusOK, AnalyticsCashflowResponseDTO{
		From:              filter.From,
		To:                filter.To,
		Timezone:          "UTC",
		Granularity:       string(filter.Granularity),
		IncludeArchived:   filter.IncludeArchived,
		TransfersExcluded: true,
		PendingExcluded:   true,
		Currencies:        outSeries,
	})
}

// =========================================================================
// 6. GET /api/v1/analytics/categories
// =========================================================================

func (h *ReadHandler) HandleAnalyticsCategories(w http.ResponseWriter, r *http.Request) {
	if err := rejectBodyOnGET(r); err != nil {
		WriteError(w, r, err)
		return
	}
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateAllowedQueryParams(r, "from", "to", "type", "currency", "account_id", "include_archived"); err != nil {
		WriteError(w, r, err)
		return
	}

	filter, err := h.parseCommonAnalyticsFilter(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	cls := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	if cls != "" && cls != "expense" && cls != "income" {
		WriteError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid category analytics type filter", httpx.FieldError{
			Name:   "type",
			Reason: "must be one of: expense, income",
		}))
		return
	}
	filter.Classification = cls

	if h.reader == nil {
		WriteError(w, r, ServiceUnavailable("analytics service is unavailable"))
		return
	}

	groups, err := h.reader.GetCategoryBreakdown(r.Context(), p.FamilyID, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	outGroups := make([]CategoryBreakdownCurrencyDTO, 0, len(groups))
	for _, g := range groups {
		expDTOs := make([]CategoryBreakdownItemDTO, 0, len(g.Expenses))
		for _, item := range g.Expenses {
			expDTOs = append(expDTOs, toCategoryBreakdownItemDTO(item))
		}
		incDTOs := make([]CategoryBreakdownItemDTO, 0, len(g.Income))
		for _, item := range g.Income {
			incDTOs = append(incDTOs, toCategoryBreakdownItemDTO(item))
		}
		outGroups = append(outGroups, CategoryBreakdownCurrencyDTO{
			Currency:          g.Currency,
			TotalExpenseMinor: g.TotalExpenseMinor,
			TotalIncomeMinor:  g.TotalIncomeMinor,
			Expenses:          expDTOs,
			Income:            incDTOs,
		})
	}

	WriteJSON(w, http.StatusOK, AnalyticsCategoriesResponseDTO{
		From:              filter.From,
		To:                filter.To,
		Timezone:          "UTC",
		IncludeArchived:   filter.IncludeArchived,
		TransfersExcluded: true,
		PendingExcluded:   true,
		Currencies:        outGroups,
	})
}

// =========================================================================
// 7. GET /api/v1/analytics/accounts
// =========================================================================

func (h *ReadHandler) HandleAnalyticsAccounts(w http.ResponseWriter, r *http.Request) {
	if err := rejectBodyOnGET(r); err != nil {
		WriteError(w, r, err)
		return
	}
	p, err := RequirePrincipal(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := validateAllowedQueryParams(r, "from", "to", "currency", "account_id", "include_archived"); err != nil {
		WriteError(w, r, err)
		return
	}

	filter, err := h.parseCommonAnalyticsFilter(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	if h.reader == nil {
		WriteError(w, r, ServiceUnavailable("analytics service is unavailable"))
		return
	}

	accRecords, currTotals, err := h.reader.GetAccountAggregates(r.Context(), p.FamilyID, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	accDTOs := make([]AccountAggregateDTO, 0, len(accRecords))
	for _, a := range accRecords {
		accDTOs = append(accDTOs, AccountAggregateDTO{
			Account:             a.Account,
			PeriodIncomeMinor:   a.PeriodIncomeMinor,
			PeriodExpenseMinor:  a.PeriodExpenseMinor,
			PeriodNetMovement:   a.PeriodNetMovement,
			PeriodTransferIn:    a.PeriodTransferIn,
			PeriodTransferOut:   a.PeriodTransferOut,
			TransactionCount:    a.TransactionCount,
			EntryCount:          a.EntryCount,
			CurrentBalanceMinor: a.CurrentBalanceMinor,
			CurrentBalanceState: a.CurrentBalanceState,
			DebtBalanceMinor:    a.DebtBalanceMinor,
			DebtBalanceState:    a.DebtBalanceState,
			BalanceUpdatedAt:    a.BalanceUpdatedAt,
			BalanceSource:       a.BalanceSource,
		})
	}

	currDTOs := make([]AccountCurrencySummaryDTO, 0, len(currTotals))
	for _, c := range currTotals {
		currDTOs = append(currDTOs, AccountCurrencySummaryDTO{
			Currency:            c.Currency,
			AccountCount:        c.AccountCount,
			PeriodIncomeMinor:   c.PeriodIncomeMinor,
			PeriodExpenseMinor:  c.PeriodExpenseMinor,
			PeriodNetMovement:   c.PeriodNetMovement,
			KnownAssetsMinor:    c.KnownAssetsMinor,
			KnownDebtMinor:      c.KnownDebtMinor,
			KnownNetWorthMinor:  c.KnownNetWorthMinor,
			UnknownBalanceCount: c.UnknownBalanceCount,
		})
	}

	WriteJSON(w, http.StatusOK, AnalyticsAccountsResponseDTO{
		From:            filter.From,
		To:              filter.To,
		Timezone:        "UTC",
		IncludeArchived: filter.IncludeArchived,
		Accounts:        accDTOs,
		CurrencyTotals:  currDTOs,
	})
}

func (h *ReadHandler) parseCommonAnalyticsFilter(r *http.Request) (analytics.AnalyticsFilter, error) {
	from, to, err := h.parseAnalyticsWindow(r)
	if err != nil {
		return analytics.AnalyticsFilter{}, err
	}

	var currency string
	if rawCurr := strings.TrimSpace(r.URL.Query().Get("currency")); rawCurr != "" {
		upper := strings.ToUpper(rawCurr)
		if err := domain.ValidateCurrency(upper); err != nil {
			return analytics.AnalyticsFilter{}, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid ISO 4217 currency filter", httpx.FieldError{
				Name:   "currency",
				Reason: "must be a supported 3-letter ISO 4217 currency code",
			})
		}
		currency = upper
	}

	accountID, err := httpx.ParseOptionalQueryUUID(r, "account_id")
	if err != nil {
		return analytics.AnalyticsFilter{}, err
	}

	incArchPtr, err := parseStrictOptionalBool(r, "include_archived")
	if err != nil {
		return analytics.AnalyticsFilter{}, err
	}

	return analytics.AnalyticsFilter{
		From:            from,
		To:              to,
		Currency:        currency,
		AccountID:       accountID,
		IncludeArchived: incArchPtr != nil && *incArchPtr,
	}, nil
}

// =========================================================================
// DTO Mappers & Canonical Filter String Helpers
// =========================================================================

func toTransactionViewDTO(rec analytics.TransactionRecord) TransactionViewDTO {
	entries := make([]TransactionEntryDTO, 0, len(rec.Entries))
	for _, e := range rec.Entries {
		entries = append(entries, TransactionEntryDTO{
			ID:                   e.ID,
			AccountID:            e.AccountID,
			AmountMinor:          e.AmountMinor,
			Currency:             e.Currency,
			Classification:       e.Classification,
			BeneficiaryType:      e.BeneficiaryType,
			PayerUserID:          e.PayerUserID,
			Category:             e.Category,
			CategorySource:       e.CategorySource,
			CategorizedByRuleID:  e.CategorizedByRuleID,
			CategorizationReason: e.CategorizationReason,
			CategorizedAt:        e.CategorizedAt,
			TransferMatchID:      e.TransferMatchID,
			TransferMatchStatus:  e.TransferMatchStatus,
			UserComment:          e.UserComment,
			IsSplit:              e.IsSplit,
			IsManual:             e.IsManual,
			EntryTime:            e.EntryTime,
			CreatedAt:            e.CreatedAt,
			UpdatedAt:            e.UpdatedAt,
		})
	}
	return TransactionViewDTO{
		ViewID:                   rec.ViewID,
		ID:                       rec.ID,
		Source:                   rec.Source,
		Account:                  rec.Account,
		CardID:                   rec.CardID,
		AmountMinor:              rec.AmountMinor,
		Currency:                 rec.Currency,
		OriginalAmountMinor:      rec.OriginalAmountMinor,
		OriginalCurrency:         rec.OriginalCurrency,
		BookingStatus:            rec.BookingStatus,
		OperationType:            rec.OperationType,
		TransactionTime:          rec.TransactionTime,
		PostedTime:               rec.PostedTime,
		MerchantName:             rec.MerchantName,
		Description:              rec.Description,
		MCC:                      rec.MCC,
		BankCategory:             rec.BankCategory,
		RelatedBankTransactionID: rec.RelatedBankTransactionID,
		IsSplit:                  rec.IsSplit,
		Entries:                  entries,
		CreatedAt:                rec.CreatedAt,
		UpdatedAt:                rec.UpdatedAt,
	}
}

func toTransferItemDTO(rec analytics.TransferRecord) TransferItemDTO {
	dto := TransferItemDTO{
		ID:                    rec.ID,
		RecordKind:            rec.RecordKind,
		Status:                rec.Status,
		MatchType:             rec.MatchType,
		ConfidenceScore:       rec.ConfidenceScore,
		FeeMinor:              rec.FeeMinor,
		IsCreditCardRepayment: rec.IsCreditCardRepayment,
		IsOneSided:            rec.IsOneSided,
		SourceLeg:             rec.SourceLeg,
		DestinationLeg:        rec.DestinationLeg,
		EventTime:             rec.EventTime,
		CreatedAt:             rec.CreatedAt,
		UpdatedAt:             rec.UpdatedAt,
	}
	if rec.Explanation != nil {
		ev := rec.Explanation.EvidenceCodes
		if ev == nil {
			ev = make([]string, 0)
		}
		dto.Explanation = &TransferMatchExplanationDTO{
			RuleVersion:             rec.Explanation.RuleVersion,
			Tier:                    rec.Explanation.Tier,
			Scenario:                rec.Explanation.Scenario,
			EvidenceCodes:           ev,
			Summary:                 rec.Explanation.Summary,
			TimeDeltaSeconds:        rec.Explanation.TimeDeltaSeconds,
			PostedDeltaSeconds:      rec.Explanation.PostedDeltaSeconds,
			AmountDeltaMinor:        rec.Explanation.AmountDeltaMinor,
			FeeMinor:                rec.Explanation.FeeMinor,
			SourceCurrency:          rec.Explanation.SourceCurrency,
			DestinationCurrency:     rec.Explanation.DestinationCurrency,
			CrossCurrency:           rec.Explanation.CrossCurrency,
			IsCreditCardRepayment:   rec.Explanation.IsCreditCardRepayment,
			AmbiguousCandidateCount: rec.Explanation.AmbiguousCandidateCount,
			OverridesPriorRejection: rec.Explanation.OverridesPriorRejection,
		}
	}
	return dto
}

func toCategoryBreakdownItemDTO(item analytics.CategoryBreakdownItem) CategoryBreakdownItemDTO {
	return CategoryBreakdownItemDTO{
		CategoryID:       item.CategoryID,
		ParentCategoryID: item.ParentCategoryID,
		CategoryName:     item.CategoryName,
		CategoryIcon:     item.CategoryIcon,
		CategoryColor:    item.CategoryColor,
		IsUncategorized:  item.IsUncategorized,
		Classification:   item.Classification,
		TotalAmountMinor: item.TotalAmountMinor,
		TransactionCount: item.TransactionCount,
		EntryCount:       item.EntryCount,
		ShareBps:         item.ShareBps,
		SharePercent:     item.SharePercent,
	}
}

func uuidPtrStr(u *uuid.UUID) string {
	if u == nil {
		return ""
	}
	return u.String()
}

func timePtrStr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func int64PtrStr(v *int64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(*v, 10)
}

func boolPtrStr(b *bool) string {
	if b == nil {
		return ""
	}
	return strconv.FormatBool(*b)
}
