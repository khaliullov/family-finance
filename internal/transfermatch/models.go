package transfermatch

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrMatchNotFound            = errors.New("transfer match not found")
	ErrTransactionNotFound      = errors.New("bank transaction not found")
	ErrInvalidTransferPair      = errors.New("invalid transfer transaction pair")
	ErrTransactionAlreadyLinked = errors.New("bank transaction already belongs to an active transfer match")
	ErrInvalidMatchTransition   = errors.New("invalid transfer match status transition")
	ErrInvalidRejectionReason   = errors.New("rejection reason exceeds 500 characters")
	ErrNegativeFee              = errors.New("transfer fee_minor cannot be negative")
)

type MatchType string

const (
	MatchTypeExact    MatchType = "exact"
	MatchTypeProbable MatchType = "probable"
	MatchTypeManual   MatchType = "manual"
)

type MatchStatus string

const (
	MatchStatusAutoConfirmed MatchStatus = "auto_confirmed"
	MatchStatusConfirmed     MatchStatus = "confirmed"
	MatchStatusRejected      MatchStatus = "rejected"
	MatchStatusSuggested     MatchStatus = "suggested"
)

// PairKey is an order-independent canonical key for a pair of bank transactions,
// matching PostgreSQL's LEAST(source, dest) / GREATEST(source, dest) symmetric rejection index.
type PairKey struct {
	Low  uuid.UUID
	High uuid.UUID
}

func MakePairKey(a, b uuid.UUID) PairKey {
	if bytes.Compare(a[:], b[:]) <= 0 {
		return PairKey{Low: a, High: b}
	}
	return PairKey{Low: b, High: a}
}

// Config configures the conservative transfer matcher windows and integer fee caps.
// All monetary calculations are strictly integer minor units (zero floating-point math).
type Config struct {
	Tier1MaxDelta        time.Duration
	Tier2MaxDelta        time.Duration
	FeePercentageBps     int64            // 150 bps = 1.50%
	CurrencyFixedFeeCaps map[string]int64 // Explicit ISO 4217 minor-unit fixed fee caps
}

// DefaultConfig returns the specification-aligned defaults from docs/transfer_matcher.md.
func DefaultConfig() Config {
	return Config{
		Tier1MaxDelta:    30 * time.Minute,
		Tier2MaxDelta:    72 * time.Hour,
		FeePercentageBps: 150, // 1.5%
		CurrencyFixedFeeCaps: map[string]int64{
			"RUB": 50000,  // 500.00 RUB
			"USD": 1000,   // 10.00 USD
			"EUR": 1000,   // 10.00 EUR
			"GBP": 1000,   // 10.00 GBP
			"KZT": 250000, // 2500.00 KZT
			"JPY": 1000,   // 1000 JPY
		},
	}
}

func (c Config) normalized() Config {
	def := DefaultConfig()
	if c.Tier1MaxDelta <= 0 {
		c.Tier1MaxDelta = def.Tier1MaxDelta
	}
	if c.Tier2MaxDelta <= 0 {
		c.Tier2MaxDelta = def.Tier2MaxDelta
	}
	if c.Tier2MaxDelta < c.Tier1MaxDelta {
		c.Tier2MaxDelta = c.Tier1MaxDelta
	}
	if c.FeePercentageBps <= 0 {
		c.FeePercentageBps = def.FeePercentageBps
	}
	if c.CurrencyFixedFeeCaps == nil {
		c.CurrencyFixedFeeCaps = def.CurrencyFixedFeeCaps
	}
	return c
}

// maxFeeMinor computes max(fixedCapForCurrency, floor(destMinor * FeePercentageBps / 10000))
// using overflow-safe 128-bit integer arithmetic (zero floats).
// Fail-closed currency policy (FINDING-3.1-006): unsupported currencies NOT explicitly
// configured in CurrencyFixedFeeCaps receive 0 fee variance (exact amount match required).
func (c Config) maxFeeMinor(currency string, destMinor uint64) uint64 {
	capVal, ok := c.CurrencyFixedFeeCaps[strings.ToUpper(strings.TrimSpace(currency))]
	if !ok || capVal <= 0 {
		return 0
	}
	fixedCap := uint64(capVal)
	pctCap := mulDivFloorUint64(destMinor, uint64(c.FeePercentageBps), 10000)
	if pctCap > fixedCap {
		return pctCap
	}
	return fixedCap
}

// mulDivFloorUint64 computes floor((a * b) / d) without 64-bit multiplication overflow.
func mulDivFloorUint64(a, b, d uint64) uint64 {
	if d == 0 {
		return 0
	}
	hi, lo := bits.Mul64(a, b)
	if hi >= d {
		return math.MaxUint64
	}
	q, _ := bits.Div64(hi, lo, d)
	return q
}

func absMinorUint64(v int64) uint64 {
	if v == math.MinInt64 {
		return uint64(math.MaxInt64) + 1
	}
	if v < 0 {
		return uint64(-v)
	}
	return uint64(v)
}

// FormatConfidenceBps formats integer basis points (0..10000) as a NUMERIC(5,2) decimal string
// without floating-point conversion (e.g., 9850 -> "98.50", 10000 -> "100.00").
func FormatConfidenceBps(bps int) string {
	if bps < 0 {
		bps = 0
	}
	if bps > 10000 {
		bps = 10000
	}
	return fmt.Sprintf("%d.%02d", bps/100, bps%100)
}

// CandidateTx represents a bank transaction and its parent account metadata considered for transfer matching.
type CandidateTx struct {
	ID                       uuid.UUID
	FamilyID                 uuid.UUID
	AccountID                uuid.UUID
	AccountType              string // checking, credit_card, savings, deposit, cash
	BankConnectionID         *uuid.UUID
	AccountAmountMinor       int64  // Exact integer minor units (< 0 outflow, > 0 inflow)
	AccountCurrency          string // ISO 4217 uppercase 3-letter code
	OperationType            string // purchase, refund, transfer_out, transfer_in, atm_cash, fee, card_check
	BookingStatus            string // pending, posted, cancelled
	TransactionTime          time.Time
	PostedTime               *time.Time
	MerchantName             string
	RawDescription           string
	MCC                      *int
	BankCategory             string
	RelatedBankTransactionID *uuid.UUID
}

// MatchExplanation is persisted as JSONB in transfer_matches.match_explanation to provide
// a deterministic, auditable explanation for every automated or manual transfer pairing.
type MatchExplanation struct {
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
	ManualReason            string   `json:"manual_reason,omitempty"`
}

// CandidateMatch is a deterministic pairing proposed by the pure rules engine.
type CandidateMatch struct {
	SourceTxID            uuid.UUID
	DestTxID              uuid.UUID
	SourceAccountID       uuid.UUID
	DestAccountID         uuid.UUID
	MatchType             MatchType
	Status                MatchStatus
	ConfidenceBps         int // 0..10000 (10000 = 100.00)
	FeeMinor              int64
	IsCreditCardRepayment bool
	Tier                  int
	TimeDelta             time.Duration
	Explanation           MatchExplanation
}

// TransferMatch represents a persisted row in public.transfer_matches.
type TransferMatch struct {
	ID                    uuid.UUID
	FamilyID              uuid.UUID
	SourceTxID            uuid.UUID
	DestTxID              uuid.UUID
	MatchType             MatchType
	ConfidenceScore       string // Exact NUMERIC(5,2) string
	Status                MatchStatus
	FeeMinor              int64
	IsCreditCardRepayment bool
	MatchedByUserID       *uuid.UUID
	MatchedAt             time.Time
	Explanation           MatchExplanation
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// ManualLinkRequest describes a Tier 3 user-initiated transfer pairing (including cross-currency transfers).
type ManualLinkRequest struct {
	SourceBankTransactionID      uuid.UUID
	DestinationBankTransactionID uuid.UUID
	FeeMinor                     int64
	Reason                       string
}

// MatchRunStats summarizes a transfer matching run.
type MatchRunStats struct {
	EvaluatedSources           int
	EvaluatedDestinations      int
	AutoConfirmed              int
	Suggested                  int
	DowngradedAmbiguous        int
	SkippedAlreadyMatchedConcr int
	Matches                    []TransferMatch
}
