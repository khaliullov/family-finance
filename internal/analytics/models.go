package analytics

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"time"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

var (
	ErrTransactionNotFound = errors.New("transaction not found")
	ErrServiceUnavailable  = errors.New("analytics database pool is unavailable")
	ErrArithmeticOverflow  = errors.New("monetary aggregation overflow")
)

const (
	// MaxDateRangeSpan bounds analytics and transaction range queries to prevent DoS.
	MaxDateRangeSpan = 366 * 24 * time.Hour
	// MaxSearchLength caps substring search input length.
	MaxSearchLength = 100
	// DefaultListLimit is the default page size for transaction and transfer listings.
	DefaultListLimit = 50
	// MaxListLimit is the hard upper bound for paginated listings.
	MaxListLimit = 100
)

// Granularity defines allowed UTC time-series bucket intervals for cashflow analytics.
type Granularity string

const (
	GranularityDay   Granularity = "day"
	GranularityWeek  Granularity = "week"
	GranularityMonth Granularity = "month"
)

func (g Granularity) IsValid() bool {
	return g == GranularityDay || g == GranularityWeek || g == GranularityMonth
}

// KeysetPosition represents a decoded deterministic keyset boundary for SQL queries.
type KeysetPosition struct {
	EventTime time.Time
	TieID     string
	Kind      string
}

// TransactionFilter specifies validated filter parameters for GET /api/v1/transactions.
type TransactionFilter struct {
	AccountID       *uuid.UUID
	CategoryID      *uuid.UUID
	Status          string // "", "pending", "posted", "cancelled"
	OperationType   string // "", "purchase", "refund", "transfer_out", "transfer_in", "atm_cash", "fee", "card_check"
	Classification  string // "", "expense", "income", "transfer", "debt_repayment", "excluded"
	From            *time.Time
	To              *time.Time
	MinAmountMinor  *int64
	MaxAmountMinor  *int64
	Search          string
	IncludeArchived bool
	Limit           int
	Cursor          *KeysetPosition
}

// SafeAccountRef exposes only non-sensitive account display metadata.
type SafeAccountRef struct {
	ID         uuid.UUID `json:"id"`
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	Currency   string    `json:"currency"`
	IsArchived bool      `json:"is_archived"`
}

// SafeCategoryRef exposes safe category display metadata (nil when uncategorized).
type SafeCategoryRef struct {
	ID       uuid.UUID  `json:"id"`
	ParentID *uuid.UUID `json:"parent_id,omitempty"`
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Icon     *string    `json:"icon,omitempty"`
	Color    *string    `json:"color,omitempty"`
}

// TransactionEntryRecord represents one accounting interpretation (split or unsplit) of a transaction.
type TransactionEntryRecord struct {
	ID                   uuid.UUID
	AccountID            uuid.UUID
	AmountMinor          int64
	Currency             string
	Classification       string
	BeneficiaryType      string
	PayerUserID          *uuid.UUID
	Category             *SafeCategoryRef
	CategorySource       string
	CategorizedByRuleID  *uuid.UUID
	CategorizationReason *string
	CategorizedAt        *time.Time
	TransferMatchID      *uuid.UUID
	TransferMatchStatus  *string
	UserComment          *string
	IsSplit              bool
	IsManual             bool
	EntryTime            time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// TransactionRecord represents a unified bank-backed or manual TransactionView with all its entries.
type TransactionRecord struct {
	ViewID                   string // "bt:<uuid>" or "manual:<uuid>"
	ID                       uuid.UUID
	Source                   string // "bank" or "manual"
	Account                  SafeAccountRef
	CardID                   *uuid.UUID
	AmountMinor              int64
	Currency                 string
	OriginalAmountMinor      *int64
	OriginalCurrency         *string
	BookingStatus            string // "pending", "posted", "cancelled" (manual => "posted")
	OperationType            string // bank operation_type or manual classification
	TransactionTime          time.Time
	PostedTime               *time.Time
	MerchantName             *string
	Description              string
	MCC                      *int
	BankCategory             *string
	RelatedBankTransactionID *uuid.UUID
	IsSplit                  bool
	Entries                  []TransactionEntryRecord
	CreatedAt                time.Time
	UpdatedAt                time.Time
}

// TransferFilter specifies validated filters for GET /api/v1/transfers.
type TransferFilter struct {
	Status                string // "", "suggested", "confirmed", "auto_confirmed", "rejected", "unmatched"
	MatchType             string // "", "exact", "probable", "manual"
	AccountID             *uuid.UUID
	From                  *time.Time
	To                    *time.Time
	IsCreditCardRepayment *bool
	IncludeUnmatched      bool
	Limit                 int
	Cursor                *KeysetPosition
}

// TransferLegRecord describes one physical bank transaction side of a transfer.
type TransferLegRecord struct {
	BankTransactionID uuid.UUID      `json:"bank_transaction_id"`
	Account           SafeAccountRef `json:"account"`
	AmountMinor       int64          `json:"amount_minor"`
	Currency          string         `json:"currency"`
	OperationType     string         `json:"operation_type"`
	BookingStatus     string         `json:"booking_status"`
	TransactionTime   time.Time      `json:"transaction_time"`
	PostedTime        *time.Time     `json:"posted_time,omitempty"`
	MerchantName      *string        `json:"merchant_name,omitempty"`
	Description       string         `json:"description"`
}

// TransferRecord represents either a paired transfer_match or a one-sided unmatched transfer transaction.
type TransferRecord struct {
	ID                    uuid.UUID
	RecordKind            string // "match" or "unmatched"
	Status                string // "suggested", "confirmed", "auto_confirmed", "rejected", "unmatched"
	MatchType             *string
	ConfidenceScore       *string // Exact NUMERIC(5,2) string when paired
	FeeMinor              int64
	IsCreditCardRepayment bool
	IsOneSided            bool
	SourceLeg             *TransferLegRecord
	DestinationLeg        *TransferLegRecord
	Explanation           *transfermatch.MatchExplanation
	EventTime             time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// AnalyticsFilter specifies validated parameters shared across analytics endpoints.
type AnalyticsFilter struct {
	From            time.Time
	To              time.Time
	Currency        string // Optional uppercase ISO 4217 filter
	AccountID       *uuid.UUID
	IncludeArchived bool
	Granularity     Granularity // Used by cashflow
	Classification  string      // Used by categories ("expense", "income", or "" for both)
	ComparePrevious bool        // Used by summary for optional previous-period comparison
}

// PeriodComparison holds previous-period totals for the same duration immediately preceding From.
type PeriodComparison struct {
	From                  time.Time
	To                    time.Time
	TotalIncomeMinor      int64
	TotalExpenseMinor     int64
	NetCashflowMinor      int64
	IncomeDeltaMinor      int64
	ExpenseDeltaMinor     int64
	NetCashflowDeltaMinor int64
	TransactionCount      int64
	EntryCount            int64
}

// SummaryCurrencyTotals holds reconciled single-currency summary metrics (never mixed across currencies).
// Financial sign semantics match internal/domain and v_family_real_expenses:
//   - TotalIncomeMinor >= 0 (sum of posted/manual classification='income' excluding confirmed transfers)
//   - TotalExpenseMinor <= 0 for net outflow (sum of posted/manual classification='expense' excluding confirmed transfers; refunds net naturally)
//   - NetCashflowMinor = TotalIncomeMinor + TotalExpenseMinor
type SummaryCurrencyTotals struct {
	Currency                  string
	TotalIncomeMinor          int64
	TotalExpenseMinor         int64
	NetCashflowMinor          int64
	TransactionCount          int64
	EntryCount                int64
	ConfirmedTransferOutMinor int64
	ConfirmedTransferCount    int64
	PendingExcludedCount      int64
	Comparison                *PeriodComparison
}

// CashflowBucketPoint represents a single UTC time bucket for one currency.
type CashflowBucketPoint struct {
	BucketStart      time.Time
	BucketEnd        time.Time
	IncomeMinor      int64
	ExpenseMinor     int64
	NetCashflowMinor int64
	TransactionCount int64
	EntryCount       int64
}

// CashflowCurrencySeries groups time-series buckets for one currency.
type CashflowCurrencySeries struct {
	Currency          string
	TotalIncomeMinor  int64
	TotalExpenseMinor int64
	NetCashflowMinor  int64
	Buckets           []CashflowBucketPoint
}

// CategoryBreakdownItem represents a single leaf category (or explicit Uncategorized bucket) within a currency & classification.
type CategoryBreakdownItem struct {
	CategoryID       *uuid.UUID
	ParentCategoryID *uuid.UUID
	CategoryName     string
	CategoryIcon     *string
	CategoryColor    *string
	IsUncategorized  bool
	Classification   string // "expense" or "income"
	TotalAmountMinor int64
	TransactionCount int64
	EntryCount       int64
	ShareBps         int64  // 0..10000 integer basis points (10000 = 100.00%)
	SharePercent     string // Exact decimal string e.g. "42.50"; "0.00" when denominator is 0
}

// CategoryBreakdownCurrencyGroup holds expense and income category breakdowns for one currency.
type CategoryBreakdownCurrencyGroup struct {
	Currency          string
	TotalExpenseMinor int64
	TotalIncomeMinor  int64
	Expenses          []CategoryBreakdownItem
	Income            []CategoryBreakdownItem
}

// AccountAggregateRecord separates period transaction movement from current epistemic account balance.
type AccountAggregateRecord struct {
	Account             SafeAccountRef
	PeriodIncomeMinor   int64
	PeriodExpenseMinor  int64
	PeriodNetMovement   int64
	PeriodTransferIn    int64
	PeriodTransferOut   int64
	TransactionCount    int64
	EntryCount          int64
	CurrentBalanceMinor *int64
	CurrentBalanceState string // "known" or "unknown"
	DebtBalanceMinor    *int64
	DebtBalanceState    string // "known" or "unknown"
	BalanceUpdatedAt    *time.Time
	BalanceSource       *string
}

// AccountCurrencySummary summarizes account aggregates strictly within a single currency.
type AccountCurrencySummary struct {
	Currency            string
	AccountCount        int
	PeriodIncomeMinor   int64
	PeriodExpenseMinor  int64
	PeriodNetMovement   int64
	KnownAssetsMinor    int64
	KnownDebtMinor      int64
	KnownNetWorthMinor  int64
	UnknownBalanceCount int
}

// SafeAddInt64 adds two int64 values and returns ErrArithmeticOverflow on overflow/underflow.
func SafeAddInt64(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, ErrArithmeticOverflow
	}
	return a + b, nil
}

// AbsInt64Uint64 converts int64 to exact unsigned magnitude without MinInt64 overflow.
func AbsInt64Uint64(v int64) uint64 {
	if v == math.MinInt64 {
		return uint64(math.MaxInt64) + 1
	}
	if v < 0 {
		return uint64(-v)
	}
	return uint64(v)
}

// ComputeShareBps calculates deterministic integer basis points (0..10000) using overflow-safe
// 128-bit arithmetic with half-up rounding, returning (0, "0.00") when totalMinor == 0 (never NaN/Inf).
func ComputeShareBps(partMinor, totalMinor int64) (int64, string) {
	if totalMinor == 0 || partMinor == 0 {
		return 0, "0.00"
	}
	partAbs := AbsInt64Uint64(partMinor)
	totalAbs := AbsInt64Uint64(totalMinor)
	if totalAbs == 0 {
		return 0, "0.00"
	}
	// Compute round((partAbs * 10000) / totalAbs) using 128-bit math/bits
	hi, lo := bits.Mul64(partAbs, 10000)
	if hi >= totalAbs {
		return 10000, "100.00"
	}
	q, rem := bits.Div64(hi, lo, totalAbs)
	// Half-up rounding: if 2*rem >= totalAbs, increment q
	if rem >= (totalAbs-rem) && q < 10000 {
		q++
	}
	if q > 10000 {
		q = 10000
	}
	bps := int64(q)
	return bps, FormatBpsPercent(bps)
}

// FormatBpsPercent formats integer basis points (0..10000) as an exact 2-decimal string (e.g. 4250 -> "42.50").
func FormatBpsPercent(bps int64) string {
	if bps < 0 {
		bps = 0
	}
	if bps > 10000 {
		bps = 10000
	}
	return fmt.Sprintf("%d.%02d", bps/100, bps%100)
}

// EscapeLikePattern escapes PostgreSQL LIKE metacharacters so user search input is treated strictly as literal text.
func EscapeLikePattern(s string) string {
	var out []rune
	for _, r := range s {
		switch r {
		case '\\', '%', '_':
			out = append(out, '\\', r)
		default:
			out = append(out, r)
		}
	}
	return string(out)
}
