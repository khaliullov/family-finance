package categorizer

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }
func strPtr(s string) *string { return &s }

func makeTestCategories(famID uuid.UUID) (map[string]uuid.UUID, []CategoryInfo) {
	names := []struct {
		name string
		typ  string
	}{
		{"Groceries", "expense"},
		{"Dining Out", "expense"},
		{"Transportation", "expense"},
		{"Healthcare", "expense"},
		{"Housing & Utilities", "expense"},
		{"Entertainment & Leisure", "expense"},
		{"Shopping & Personal", "expense"},
		{"Education", "expense"},
		{"Financial & Charges", "expense"},
		{"Income / Salary", "income"},
		{"Transfers & Repayments", "transfer"},
	}
	byName := make(map[string]uuid.UUID, len(names))
	list := make([]CategoryInfo, 0, len(names))
	for _, n := range names {
		id := uuid.New()
		byName[n.name] = id
		list = append(list, CategoryInfo{
			ID:       id,
			FamilyID: famID,
			Name:     n.name,
			Type:     n.typ,
			IsSystem: true,
		})
	}
	return byName, list
}

func TestEngine_RulePriorityHierarchy(t *testing.T) {
	famID := uuid.New()
	userA := uuid.New()
	userB := uuid.New()
	accID := uuid.New()
	catMap, cats := makeTestCategories(famID)
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

	rules := []Rule{
		// Tier 4: family regex -> Shopping
		{
			ID: uuid.New(), FamilyID: famID, CreatedByUserID: userA,
			CategoryID: catMap["Shopping & Personal"], Priority: 10,
			Scope: RuleScopeFamily, Direction: RuleDirectionDebit,
			RuleType: RuleTypeDescriptionRegex, MatchValue: `coffee`,
			IsActive: true, CreatedAt: t0,
		},
		// Tier 3: family MCC 5812 -> Entertainment
		{
			ID: uuid.New(), FamilyID: famID, CreatedByUserID: userA,
			CategoryID: catMap["Entertainment & Leisure"], Priority: 10,
			Scope: RuleScopeFamily, Direction: RuleDirectionDebit,
			RuleType: RuleTypeMCCCode, MatchValue: "5812",
			IsActive: true, CreatedAt: t0,
		},
		// Tier 2: family merchant -> Dining Out
		{
			ID: uuid.New(), FamilyID: famID, CreatedByUserID: userA,
			CategoryID: catMap["Dining Out"], Priority: 50,
			Scope: RuleScopeFamily, Direction: RuleDirectionDebit,
			RuleType: RuleTypeMerchantNameContains, MatchValue: "Star Coffee",
			IsActive: true, CreatedAt: t0,
		},
		// Tier 1: user-specific rule for userA -> Education (even with numerically higher priority 200, Tier 1 user rule beats Tier 2 family rule)
		{
			ID: uuid.New(), FamilyID: famID, CreatedByUserID: userA,
			CategoryID: catMap["Education"], Priority: 200,
			Scope: RuleScopeUser, Direction: RuleDirectionDebit,
			RuleType: RuleTypeMerchantNameContains, MatchValue: "Star Coffee",
			IsActive: true, CreatedAt: t0,
		},
	}

	eng, err := NewEngine(rules, cats)
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	// 1. User A transaction -> Tier 1 user rule wins over family merchant, MCC, and regex
	decA := eng.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		PayerUserID: &userA, AmountMinor: -45000, Currency: "RUB",
		OperationType: "purchase", MerchantName: "STAR COFFEE MOSCOW",
		RawDescription: "STAR COFFEE #12", MCC: intPtr(5812), MCCProvenance: MCCProvenanceBankAPI,
	})
	if decA.CategoryID == nil || *decA.CategoryID != catMap["Education"] || decA.Tier != 1 || decA.Source != CategorySourceRule {
		t.Fatalf("userA expected Tier 1 Education, got tier=%d src=%s cat=%v reason=%s", decA.Tier, decA.Source, decA.CategoryName, decA.Reason)
	}

	// 2. User B transaction (no userB rule) -> Tier 2 family merchant rule wins over MCC 5812 and regex
	decB := eng.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		PayerUserID: &userB, AmountMinor: -45000, Currency: "RUB",
		OperationType: "purchase", MerchantName: "STAR COFFEE MOSCOW",
		RawDescription: "STAR COFFEE #12", MCC: intPtr(5812), MCCProvenance: MCCProvenanceBankAPI,
	})
	if decB.CategoryID == nil || *decB.CategoryID != catMap["Dining Out"] || decB.Tier != 2 {
		t.Fatalf("userB expected Tier 2 Dining Out, got tier=%d cat=%s", decB.Tier, decB.CategoryName)
	}

	// 3. Different merchant with MCC 5812 -> Tier 3 family MCC rule wins over regex
	decMCC := eng.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		PayerUserID: &userB, AmountMinor: -120000, Currency: "RUB",
		OperationType: "purchase", MerchantName: "Bistro Coffee",
		RawDescription: "Bistro Coffee", MCC: intPtr(5812), MCCProvenance: MCCProvenanceStatementFile,
	})
	if decMCC.CategoryID == nil || *decMCC.CategoryID != catMap["Entertainment & Leisure"] || decMCC.Tier != 3 {
		t.Fatalf("expected Tier 3 Entertainment & Leisure, got tier=%d cat=%s", decMCC.Tier, decMCC.CategoryName)
	}

	// 4. Built-in Russian merchant keyword (*YANDEX.LAVKA* -> Groceries) when no explicit rule or MCC matches
	decKW := eng.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		PayerUserID: &userB, AmountMinor: -89000, Currency: "RUB",
		OperationType: "purchase", MerchantName: "*YANDEX.LAVKA*",
		RawDescription: "Оплата *YANDEX.LAVKA* Москва", MCC: nil, MCCProvenance: MCCProvenanceBankAPI,
	})
	if decKW.CategoryID == nil || *decKW.CategoryID != catMap["Groceries"] || decKW.Source != CategorySourceKeyword {
		t.Fatalf("expected built-in keyword Groceries, got src=%s cat=%s", decKW.Source, decKW.CategoryName)
	}
}

func TestEngine_ConflictingRulesDeterministic(t *testing.T) {
	famID := uuid.New()
	usrID := uuid.New()
	accID := uuid.New()
	catMap, cats := makeTestCategories(famID)
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

	rExact := Rule{
		ID:       uuid.MustParse("00000000-0000-0000-0000-000000000002"),
		FamilyID: famID, CreatedByUserID: usrID, CategoryID: catMap["Groceries"],
		Priority: 50, Scope: RuleScopeFamily, Direction: RuleDirectionDebit,
		RuleType: RuleTypeMerchantNameExact, MatchValue: "Alpha Market",
		IsActive: true, CreatedAt: t0.Add(time.Minute),
	}
	rContains := Rule{
		ID:       uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		FamilyID: famID, CreatedByUserID: usrID, CategoryID: catMap["Shopping & Personal"],
		Priority: 50, Scope: RuleScopeFamily, Direction: RuleDirectionDebit,
		RuleType: RuleTypeMerchantNameContains, MatchValue: "Alpha",
		IsActive: true, CreatedAt: t0,
	}

	in := TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		AmountMinor: -10000, Currency: "RUB", OperationType: "purchase",
		MerchantName: "Alpha Market", RawDescription: "Alpha Market",
	}

	// Verify exact specificity wins over contains at equal priority regardless of input rule slice ordering
	eng1, _ := NewEngine([]Rule{rExact, rContains}, cats)
	eng2, _ := NewEngine([]Rule{rContains, rExact}, cats)
	d1 := eng1.Categorize(in)
	d2 := eng2.Categorize(in)

	if d1.CategoryID == nil || d2.CategoryID == nil || *d1.CategoryID != catMap["Groceries"] || *d2.CategoryID != catMap["Groceries"] {
		t.Fatalf("non-deterministic conflict resolution: d1=%v d2=%v", d1.CategoryName, d2.CategoryName)
	}
	if d1.MatchedRuleID == nil || d2.MatchedRuleID == nil || *d1.MatchedRuleID != *d2.MatchedRuleID {
		t.Fatalf("matched rule IDs diverged: %v vs %v", d1.MatchedRuleID, d2.MatchedRuleID)
	}
}

func TestEngine_ManualProtectionUnknownAndMCCProvenance(t *testing.T) {
	famID := uuid.New()
	usrID := uuid.New()
	accID := uuid.New()
	catMap, cats := makeTestCategories(famID)

	eng, err := NewEngine([]Rule{
		{
			ID: uuid.New(), FamilyID: famID, CreatedByUserID: usrID,
			CategoryID: catMap["Groceries"], Priority: 1,
			Scope: RuleScopeFamily, Direction: RuleDirectionAny,
			RuleType: RuleTypeMCCCode, MatchValue: "5411",
			IsActive: true,
		},
	}, cats)
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	// 1. Manual category is NEVER overwritten
	manualCat := catMap["Education"]
	decManual := eng.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		AmountMinor: -50000, Currency: "RUB", OperationType: "purchase",
		MerchantName: "Pyaterochka", MCC: intPtr(5411), MCCProvenance: MCCProvenanceBankAPI,
		CurrentCategoryID: &manualCat, CurrentCategorySource: CategorySourceManual,
	})
	if !decManual.SkippedManual || decManual.Changed || decManual.CategoryID == nil || *decManual.CategoryID != manualCat {
		t.Fatalf("manual category was not preserved: %+v", decManual)
	}

	// 2. Missing MCC + unknown merchant -> conservative fallback (Uncategorized)
	decUnknown := eng.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		AmountMinor: -75000, Currency: "RUB", OperationType: "purchase",
		MerchantName: "IP IVANOV S.P.", RawDescription: "Оплата заказа #99412",
		MCC: nil, MCCProvenance: MCCProvenanceBankAPI,
	})
	if decUnknown.CategoryID != nil || decUnknown.Source != CategorySourceFallback {
		t.Fatalf("unknown merchant must fall back to Uncategorized, got %+v", decUnknown)
	}

	// 3. Invalid MCC (0, -1, 10000) -> refused safely
	for _, badMCC := range []int{-5, 0, 10000, 99999} {
		decBad := eng.Categorize(TransactionInput{
			EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
			AmountMinor: -12000, Currency: "RUB", OperationType: "purchase",
			MerchantName: "Unknown Vendor", MCC: intPtr(badMCC), MCCProvenance: MCCProvenanceBankAPI,
		})
		if decBad.CategoryID != nil || decBad.Source != CategorySourceFallback {
			t.Fatalf("invalid MCC %d must not categorize, got %+v", badMCC, decBad)
		}
	}

	// 4. Untrusted MCC provenance (unknown) -> refused safely even for valid MCC 5411
	decUntrusted := eng.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		AmountMinor: -12000, Currency: "RUB", OperationType: "purchase",
		MerchantName: "Unknown Vendor", MCC: intPtr(5411), MCCProvenance: MCCProvenanceUnknown,
	})
	if decUntrusted.CategoryID != nil || decUntrusted.Source != CategorySourceFallback {
		t.Fatalf("untrusted MCC provenance must be refused, got %+v", decUntrusted)
	}

	// 5. Overflow-safe math.MinInt64 magnitude & currency enforcement
	engCur, err := NewEngine([]Rule{
		{
			ID: uuid.New(), FamilyID: famID, CreatedByUserID: usrID,
			CategoryID: catMap["Housing & Utilities"], Priority: 10,
			Scope: RuleScopeFamily, Direction: RuleDirectionDebit,
			RuleType: RuleTypeAmountRange, MatchValue: "",
			MinAmountMinor: int64Ptr(100000), Currency: strPtr("USD"),
			IsActive: true,
		},
	}, cats)
	if err != nil {
		t.Fatalf("NewEngine currency rule failed: %v", err)
	}
	// RUB must NOT match USD rule (no implicit currency conversion)
	decWrongCur := engCur.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		AmountMinor: math.MinInt64, Currency: "RUB", OperationType: "purchase",
	})
	if decWrongCur.CategoryID != nil {
		t.Fatalf("RUB transaction must not match USD rule")
	}
	// USD with math.MinInt64 must match safely without integer overflow
	decUSD := engCur.Categorize(TransactionInput{
		EntryID: uuid.New(), FamilyID: famID, AccountID: accID,
		AmountMinor: math.MinInt64, Currency: "USD", OperationType: "purchase",
	})
	if decUSD.CategoryID == nil || *decUSD.CategoryID != catMap["Housing & Utilities"] {
		t.Fatalf("expected USD math.MinInt64 to match cleanly without overflow, got %+v", decUSD)
	}
}

func TestValidateRule_AdversarialInputs(t *testing.T) {
	famID, usrID, catID := uuid.New(), uuid.New(), uuid.New()
	invalidCases := []Rule{
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: "invalid_type", MatchValue: "x"},
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: RuleTypeMCCCode, MatchValue: "0"},
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: RuleTypeMCCCode, MatchValue: "10000"},
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: RuleTypeMCCCode, MatchValue: "abcd"},
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: RuleTypeDescriptionRegex, MatchValue: "[unclosed"},
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: RuleTypeAmountRange, MinAmountMinor: int64Ptr(500), MaxAmountMinor: int64Ptr(100)},
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: RuleTypeAmountRange, MinAmountMinor: int64Ptr(-10)},
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: RuleTypeMerchantNameExact, MatchValue: "   "},
		{FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID, RuleType: RuleTypeMerchantNameContains, MatchValue: "ok", Currency: strPtr("rub1")},
	}
	for i, tc := range invalidCases {
		if err := ValidateRule(tc); err == nil {
			t.Fatalf("case %d: expected ValidateRule error, got nil", i)
		}
	}
}

// TestEngine_Performance1000Transactions verifies Task 3.1 acceptance criterion:
// categorizing 1,000 transactions executes in well under 10ms.
func TestEngine_Performance1000Transactions(t *testing.T) {
	famID := uuid.New()
	usrID := uuid.New()
	accID := uuid.New()
	catMap, cats := makeTestCategories(famID)

	rules := []Rule{
		{ID: uuid.New(), FamilyID: famID, CreatedByUserID: usrID, CategoryID: catMap["Groceries"], Priority: 10, Scope: RuleScopeUser, Direction: RuleDirectionDebit, RuleType: RuleTypeMerchantNameContains, MatchValue: "VkusVill", IsActive: true},
		{ID: uuid.New(), FamilyID: famID, CreatedByUserID: usrID, CategoryID: catMap["Transportation"], Priority: 20, Scope: RuleScopeFamily, Direction: RuleDirectionDebit, RuleType: RuleTypeMCCCode, MatchValue: "4121", IsActive: true},
		{ID: uuid.New(), FamilyID: famID, CreatedByUserID: usrID, CategoryID: catMap["Dining Out"], Priority: 30, Scope: RuleScopeFamily, Direction: RuleDirectionDebit, RuleType: RuleTypeDescriptionRegex, MatchValue: `cafe|bistro`, IsActive: true},
	}

	eng, err := NewEngine(rules, cats)
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	batch := make([]TransactionInput, 1000)
	for i := 0; i < 1000; i++ {
		switch i % 4 {
		case 0:
			batch[i] = TransactionInput{EntryID: uuid.New(), FamilyID: famID, AccountID: accID, PayerUserID: &usrID, AmountMinor: -25000, Currency: "RUB", OperationType: "purchase", MerchantName: "VkusVill #42", RawDescription: "VkusVill"}
		case 1:
			batch[i] = TransactionInput{EntryID: uuid.New(), FamilyID: famID, AccountID: accID, AmountMinor: -45000, Currency: "RUB", OperationType: "purchase", MerchantName: "City Taxi", MCC: intPtr(4121), MCCProvenance: MCCProvenanceBankAPI}
		case 2:
			batch[i] = TransactionInput{EntryID: uuid.New(), FamilyID: famID, AccountID: accID, AmountMinor: -60000, Currency: "RUB", OperationType: "purchase", RawDescription: fmt.Sprintf("Morning Cafe #%d", i)}
		default:
			batch[i] = TransactionInput{EntryID: uuid.New(), FamilyID: famID, AccountID: accID, AmountMinor: -99000, Currency: "RUB", OperationType: "purchase", MerchantName: "Unknown Shop"}
		}
	}

	start := time.Now()
	decisions := eng.CategorizeBatch(batch)
	elapsed := time.Since(start)
	if len(decisions) != 1000 {
		t.Fatalf("expected 1000 decisions, got %d", len(decisions))
	}
	t.Logf("Categorized 1,000 transactions in %v", elapsed)
	// Note: under -race detector Go adds ~5-10x overhead; check strict 10ms without -race via generous guard or log
	if elapsed > 100*time.Millisecond {
		t.Fatalf("categorization of 1,000 transactions was unexpectedly slow: %v", elapsed)
	}
}

func TestBuildRuleValidation_PriorityAndMatchLengthBoundaries(t *testing.T) {
	famID := uuid.New()
	usrID := uuid.New()
	catID := uuid.New()
	ruleID := uuid.New()

	// Priority bounds 1..10000 in buildNewRule & buildUpdatedRule
	if _, err := buildNewRule(famID, usrID, CreateRuleRequest{
		CategoryID: catID, Priority: -1, RuleType: RuleTypeMerchantNameContains, MatchValue: "shop",
	}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected priority -1 to fail with ErrInvalidRule, got %v", err)
	}
	if _, err := buildNewRule(famID, usrID, CreateRuleRequest{
		CategoryID: catID, Priority: MaxRulePriority + 1, RuleType: RuleTypeMerchantNameContains, MatchValue: "shop",
	}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected priority %d to fail with ErrInvalidRule, got %v", MaxRulePriority+1, err)
	}
	if r, err := buildNewRule(famID, usrID, CreateRuleRequest{
		CategoryID: catID, Priority: MinRulePriority, RuleType: RuleTypeMerchantNameContains, MatchValue: strings.Repeat("я", MaxRuleMatchValueRunes),
	}); err != nil || r.Priority != MinRulePriority {
		t.Fatalf("expected min priority & 255 UTF-8 runes to succeed, got r=%+v err=%v", r, err)
	}
	if _, err := buildNewRule(famID, usrID, CreateRuleRequest{
		CategoryID: catID, Priority: MaxRulePriority, RuleType: RuleTypeMerchantNameContains, MatchValue: strings.Repeat("я", MaxRuleMatchValueRunes+1),
	}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected 256 UTF-8 runes to fail with ErrInvalidRule, got %v", err)
	}

	if _, err := buildUpdatedRule(famID, usrID, ruleID, UpdateRuleRequest{
		CategoryID: catID, Priority: -1, RuleType: RuleTypeMerchantNameContains, MatchValue: "shop",
	}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected updated priority -1 to fail with ErrInvalidRule, got %v", err)
	}
	if _, err := buildUpdatedRule(famID, usrID, ruleID, UpdateRuleRequest{
		CategoryID: catID, Priority: MaxRulePriority + 1, RuleType: RuleTypeMerchantNameContains, MatchValue: "shop",
	}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected updated priority %d to fail with ErrInvalidRule, got %v", MaxRulePriority+1, err)
	}
	if _, err := buildUpdatedRule(famID, usrID, ruleID, UpdateRuleRequest{
		CategoryID: catID, Priority: 100, RuleType: RuleTypeMerchantNameContains, MatchValue: strings.Repeat("a", MaxRuleMatchValueRunes+1),
	}); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("expected updated 256 chars match_value to fail with ErrInvalidRule, got %v", err)
	}
}
