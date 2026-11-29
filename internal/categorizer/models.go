package categorizer

import (
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
)

var (
	ErrInvalidRule        = errors.New("invalid categorization rule")
	ErrRuleNotFound       = errors.New("categorization rule not found")
	ErrRuleForbidden      = errors.New("forbidden: cannot modify or delete another user's personal rule")
	ErrCategoryNotFound   = errors.New("category not found")
	ErrAccountNotFound    = errors.New("account not found")
	ErrEntryNotFound      = errors.New("accounting entry not found")
	ErrManualCategoryLock = errors.New("manual category cannot be overwritten automatically")
)

// RuleType matches the database CHECK constraint on public.categorization_rules.rule_type.
type RuleType string

const (
	RuleTypeMerchantNameExact    RuleType = "merchant_name_exact"
	RuleTypeMerchantNameContains RuleType = "merchant_name_contains"
	RuleTypeMCCCode              RuleType = "mcc_code"
	RuleTypeDescriptionRegex     RuleType = "description_regex"
	RuleTypeAmountRange          RuleType = "amount_range"
)

func (rt RuleType) IsValid() bool {
	switch rt {
	case RuleTypeMerchantNameExact,
		RuleTypeMerchantNameContains,
		RuleTypeMCCCode,
		RuleTypeDescriptionRegex,
		RuleTypeAmountRange:
		return true
	default:
		return false
	}
}

// specificityRank defines deterministic tie-breaking when two rules share the same tier and priority.
// Lower rank = more specific = higher precedence.
func (rt RuleType) specificityRank() int {
	switch rt {
	case RuleTypeMerchantNameExact:
		return 1
	case RuleTypeMerchantNameContains:
		return 2
	case RuleTypeMCCCode:
		return 3
	case RuleTypeDescriptionRegex:
		return 4
	case RuleTypeAmountRange:
		return 5
	default:
		return 99
	}
}

// RuleScope controls whether a rule is scoped to a specific family member or the entire family.
type RuleScope string

const (
	RuleScopeFamily RuleScope = "family"
	RuleScopeUser   RuleScope = "user"
)

func (s RuleScope) IsValid() bool {
	return s == RuleScopeFamily || s == RuleScopeUser
}

// RuleDirection restricts a rule to debit outflows, credit inflows, or any direction.
type RuleDirection string

const (
	RuleDirectionAny    RuleDirection = "any"
	RuleDirectionDebit  RuleDirection = "debit"
	RuleDirectionCredit RuleDirection = "credit"
)

func (d RuleDirection) IsValid() bool {
	return d == RuleDirectionAny || d == RuleDirectionDebit || d == RuleDirectionCredit
}

// CategorySource records how an accounting entry obtained its current category.
type CategorySource string

const (
	CategorySourceNone       CategorySource = "none"
	CategorySourceManual     CategorySource = "manual"
	CategorySourceRule       CategorySource = "rule"
	CategorySourceMCCDefault CategorySource = "mcc_default"
	CategorySourceKeyword    CategorySource = "keyword"
	CategorySourceFallback   CategorySource = "fallback"
)

func (cs CategorySource) IsValid() bool {
	switch cs {
	case CategorySourceNone,
		CategorySourceManual,
		CategorySourceRule,
		CategorySourceMCCDefault,
		CategorySourceKeyword,
		CategorySourceFallback:
		return true
	default:
		return false
	}
}

// MCCProvenance identifies the origin of a transaction's MCC code.
// Only verified bank API and parsed statement file MCCs are eligible for automated MCC classification.
type MCCProvenance string

const (
	MCCProvenanceUnknown       MCCProvenance = "unknown"
	MCCProvenanceBankAPI       MCCProvenance = "bank_api"
	MCCProvenanceStatementFile MCCProvenance = "statement_file"
)

func (p MCCProvenance) IsTrusted() bool {
	return p == MCCProvenanceBankAPI || p == MCCProvenanceStatementFile
}

// Rule represents a persisted categorization rule in public.categorization_rules.
type Rule struct {
	ID              uuid.UUID
	FamilyID        uuid.UUID
	CreatedByUserID uuid.UUID
	CategoryID      uuid.UUID
	Priority        int
	Scope           RuleScope
	AccountID       *uuid.UUID
	Direction       RuleDirection
	RuleType        RuleType
	MatchValue      string
	MinAmountMinor  *int64
	MaxAmountMinor  *int64
	Currency        *string
	IsActive        bool
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// compiledRule holds a validated rule along with precomputed matchers for fast evaluation.
type compiledRule struct {
	rule            Rule
	tier            int
	normalizedMatch string
	mccCode         int
	regex           *regexp.Regexp
	currencyUpper   string
}

// CategoryInfo carries lightweight category metadata for a family.
type CategoryInfo struct {
	ID       uuid.UUID
	FamilyID uuid.UUID
	Name     string
	Type     string // "expense", "income", "transfer"
	IsSystem bool
}

// TransactionInput carries all immutable evidence and current accounting state
// needed to evaluate a single accounting entry deterministically.
type TransactionInput struct {
	EntryID               uuid.UUID
	FamilyID              uuid.UUID
	BankTransactionID     *uuid.UUID
	AccountID             uuid.UUID
	AccountType           string
	BankProvider          string
	PayerUserID           *uuid.UUID
	AccountOwnerUserID    *uuid.UUID
	AmountMinor           int64 // Exact integer minor units (negative = debit/outflow, positive = credit/inflow)
	Currency              string
	OperationType         string // purchase, refund, transfer_out, transfer_in, atm_cash, fee, card_check
	BookingStatus         string // pending, posted, cancelled
	MerchantName          string
	RawDescription        string
	MCC                   *int
	MCCProvenance         MCCProvenance
	BankCategory          string
	CurrentCategoryID     *uuid.UUID
	CurrentCategorySource CategorySource
	TransferMatchID       *uuid.UUID
}

// Decision captures a deterministic, fully explainable categorization outcome.
type Decision struct {
	EntryID       uuid.UUID
	CategoryID    *uuid.UUID
	CategoryName  string
	Source        CategorySource
	MatchedRuleID *uuid.UUID
	Tier          int
	RulePriority  int
	Reason        string
	Evidence      map[string]any
	SkippedManual bool
	Changed       bool
}

// CreateRuleRequest describes input for creating a categorization rule.
type CreateRuleRequest struct {
	CategoryID         uuid.UUID
	Priority           int
	Scope              RuleScope
	AccountID          *uuid.UUID
	Direction          RuleDirection
	RuleType           RuleType
	MatchValue         string
	MinAmountMinor     *int64
	MaxAmountMinor     *int64
	Currency           *string
	IsActive           *bool
	ApplyRetroactively bool
}

// UpdateRuleRequest describes input for modifying an existing categorization rule.
type UpdateRuleRequest struct {
	CategoryID         uuid.UUID
	Priority           int
	Scope              RuleScope
	AccountID          *uuid.UUID
	Direction          RuleDirection
	RuleType           RuleType
	MatchValue         string
	MinAmountMinor     *int64
	MaxAmountMinor     *int64
	Currency           *string
	IsActive           bool
	ApplyRetroactively bool
}

// CategorizeOptions scopes an automated categorization batch run.
type CategorizeOptions struct {
	EntryIDs       []uuid.UUID // Optional subset of entries; empty = all eligible family entries
	AccountIDs     []uuid.UUID // Optional subset of accounts
	ReprocessAuto  bool        // When true, re-evaluates previously auto-categorized entries (never manual)
	IncludePending bool        // When false (default), still categorizes pending unless cancelled
	SkipCancelled  bool        // Defaults to true when invoked via Service
}

// CategorizeStats summarizes a batch categorization run.
type CategorizeStats struct {
	Evaluated         int
	Updated           int
	SkippedManual     int
	Unchanged         int
	LeftUncategorized int
	Decisions         []Decision
}
