package categorizer

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// Engine is a stateless, thread-safe, deterministic rule evaluation engine.
// Rules are precompiled and sorted at construction time so categorizing 1,000+
// transactions executes in well under 10ms with zero database round-trips.
type Engine struct {
	tier1UserRules   []compiledRule
	tier2Merchant    []compiledRule
	tier3MCC         []compiledRule
	tier4RegexAmount []compiledRule

	categoriesByID   map[uuid.UUID]CategoryInfo
	categoriesByName map[string]CategoryInfo
}

// NewEngine validates, compiles, and deterministically orders all active categorization rules
// for a single family tenant.
func NewEngine(rules []Rule, categories []CategoryInfo) (*Engine, error) {
	e := &Engine{
		categoriesByID:   make(map[uuid.UUID]CategoryInfo, len(categories)),
		categoriesByName: make(map[string]CategoryInfo, len(categories)),
	}

	for _, c := range categories {
		e.categoriesByID[c.ID] = c
		key := strings.ToLower(strings.TrimSpace(c.Name))
		if _, exists := e.categoriesByName[key]; !exists || c.IsSystem {
			e.categoriesByName[key] = c
		}
	}

	for _, r := range rules {
		if !r.IsActive {
			continue
		}
		cr, err := compileRule(r)
		if err != nil {
			return nil, fmt.Errorf("compile rule %s: %w", r.ID, err)
		}
		switch cr.tier {
		case 1:
			e.tier1UserRules = append(e.tier1UserRules, cr)
		case 2:
			e.tier2Merchant = append(e.tier2Merchant, cr)
		case 3:
			e.tier3MCC = append(e.tier3MCC, cr)
		default:
			e.tier4RegexAmount = append(e.tier4RegexAmount, cr)
		}
	}

	sortCompiledRules(e.tier1UserRules)
	sortCompiledRules(e.tier2Merchant)
	sortCompiledRules(e.tier3MCC)
	sortCompiledRules(e.tier4RegexAmount)

	return e, nil
}

// sortCompiledRules establishes a total deterministic order within each precedence tier:
//  1. Explicit priority ASC (lower number = higher precedence)
//  2. Rule type specificity rank ASC (merchant_name_exact < merchant_name_contains < mcc_code < description_regex < amount_range)
//  3. CreatedAt ASC (older rule wins deterministically on tie)
//  4. Rule UUID bytes ASC (final total-order tie-breaker)
func sortCompiledRules(list []compiledRule) {
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i].rule, list[j].rule
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		ra, rb := a.RuleType.specificityRank(), b.RuleType.specificityRank()
		if ra != rb {
			return ra < rb
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return bytes.Compare(a.ID[:], b.ID[:]) < 0
	})
}

// Categorize evaluates a single transaction against the explicit precedence hierarchy:
//  0. Manual protection: existing manual category is NEVER overwritten.
//  1. Tier 1: User-specific rules (scope = 'user', matching payer or account owner).
//  2. Tier 2: Family merchant/counterparty rules (merchant_name_exact, merchant_name_contains).
//  3. Tier 3: Family MCC code rules -> Conservative built-in MCC defaults (trusted ISO 18245 MCC only).
//  4. Tier 4: Family regex / amount-range rules -> Conservative built-in merchant keyword patterns.
//  5. Tier 5: Conservative fallback (Uncategorized / CategoryID = nil).
func (e *Engine) Categorize(in TransactionInput) Decision {
	// 0. Non-negotiable Manual Category Protection
	if in.CurrentCategorySource == CategorySourceManual {
		catName := ""
		if in.CurrentCategoryID != nil {
			if c, ok := e.categoriesByID[*in.CurrentCategoryID]; ok {
				catName = c.Name
			}
		}
		return Decision{
			EntryID:       in.EntryID,
			CategoryID:    in.CurrentCategoryID,
			CategoryName:  catName,
			Source:        CategorySourceManual,
			Tier:          0,
			Reason:        "preserved manually assigned category",
			Evidence:      map[string]any{"guard": "manual_category_protection"},
			SkippedManual: true,
			Changed:       false,
		}
	}

	normMerchant := NormalizeForMatching(in.MerchantName)
	normDesc := NormalizeForMatching(in.RawDescription)
	curUpper := strings.ToUpper(strings.TrimSpace(in.Currency))
	magMinor := absMinorUint64(in.AmountMinor)

	// Tier 1: User-specific rules (matched to transaction payer or account owner)
	if cr, ok := e.matchRules(e.tier1UserRules, in, normMerchant, normDesc, curUpper, magMinor, true); ok {
		return e.buildRuleDecision(in, cr)
	}

	// Tier 2: Family-level merchant / counterparty rules
	if cr, ok := e.matchRules(e.tier2Merchant, in, normMerchant, normDesc, curUpper, magMinor, false); ok {
		return e.buildRuleDecision(in, cr)
	}

	// Tier 3A: Family-level MCC rules (requires valid ISO 18245 MCC with trusted provenance)
	if cr, ok := e.matchRules(e.tier3MCC, in, normMerchant, normDesc, curUpper, magMinor, false); ok {
		return e.buildRuleDecision(in, cr)
	}

	// Tier 3B: Conservative built-in MCC default mapping (trusted ISO 18245 MCC only)
	if dec, ok := e.matchBuiltinMCC(in); ok {
		return dec
	}

	// Tier 4A: Family-level description_regex / amount_range rules
	if cr, ok := e.matchRules(e.tier4RegexAmount, in, normMerchant, normDesc, curUpper, magMinor, false); ok {
		return e.buildRuleDecision(in, cr)
	}

	// Tier 4B: Conservative built-in keyword rules (debit purchases only)
	if dec, ok := e.matchBuiltinKeywords(in, normMerchant, normDesc); ok {
		return dec
	}

	// Tier 5: Safe fallback — Uncategorized (never guess on unknown merchants)
	changed := in.CurrentCategoryID != nil || in.CurrentCategorySource != CategorySourceFallback
	return Decision{
		EntryID:      in.EntryID,
		CategoryID:   nil,
		CategoryName: "Uncategorized",
		Source:       CategorySourceFallback,
		Tier:         5,
		Reason:       "no deterministic rule matched; left uncategorized",
		Evidence: map[string]any{
			"mcc_present":    in.MCC != nil,
			"mcc_valid":      IsValidISO18245MCC(in.MCC),
			"mcc_provenance": string(in.MCCProvenance),
			"currency":       curUpper,
			"amount_minor":   in.AmountMinor,
		},
		Changed: changed,
	}
}

// CategorizeBatch deterministically evaluates a slice of transactions in order.
func (e *Engine) CategorizeBatch(inputs []TransactionInput) []Decision {
	out := make([]Decision, len(inputs))
	for i, in := range inputs {
		out[i] = e.Categorize(in)
	}
	return out
}

func (e *Engine) matchRules(
	rules []compiledRule,
	in TransactionInput,
	normMerchant, normDesc, curUpper string,
	magMinor uint64,
	requireUserMatch bool,
) (compiledRule, bool) {
	for _, cr := range rules {
		r := cr.rule

		// Tenant defense-in-depth (in addition to PostgreSQL RLS)
		if in.FamilyID != uuid.Nil && r.FamilyID != in.FamilyID {
			continue
		}

		// User-scope ownership check
		if requireUserMatch {
			matchedUser := false
			if in.PayerUserID != nil && *in.PayerUserID == r.CreatedByUserID {
				matchedUser = true
			}
			if in.AccountOwnerUserID != nil && *in.AccountOwnerUserID == r.CreatedByUserID {
				matchedUser = true
			}
			if !matchedUser {
				continue
			}
		}

		// Optional account filter
		if r.AccountID != nil && *r.AccountID != in.AccountID {
			continue
		}

		// Direction filter
		switch r.Direction {
		case RuleDirectionDebit:
			if in.AmountMinor >= 0 {
				continue
			}
		case RuleDirectionCredit:
			if in.AmountMinor <= 0 {
				continue
			}
		}

		// Optional currency filter (no implicit currency conversion)
		if cr.currencyUpper != "" && cr.currencyUpper != curUpper {
			continue
		}

		// Optional exact integer minor-unit magnitude bounds (overflow-safe)
		if r.MinAmountMinor != nil && magMinor < uint64(*r.MinAmountMinor) {
			continue
		}
		if r.MaxAmountMinor != nil && magMinor > uint64(*r.MaxAmountMinor) {
			continue
		}

		// Rule-type-specific predicate
		switch r.RuleType {
		case RuleTypeMerchantNameExact:
			if normMerchant != "" && normMerchant == cr.normalizedMatch {
				return cr, true
			}
			// Fallback to normalized description only if merchant_name is absent AND exact match holds
			if normMerchant == "" && normDesc != "" && normDesc == cr.normalizedMatch {
				return cr, true
			}

		case RuleTypeMerchantNameContains:
			if normMerchant != "" && strings.Contains(normMerchant, cr.normalizedMatch) {
				return cr, true
			}
			if normDesc != "" && strings.Contains(normDesc, cr.normalizedMatch) {
				return cr, true
			}

		case RuleTypeMCCCode:
			// Strict MCC provenance & ISO 18245 validation
			if !in.MCCProvenance.IsTrusted() || !IsValidISO18245MCC(in.MCC) {
				continue
			}
			if *in.MCC == cr.mccCode {
				return cr, true
			}

		case RuleTypeDescriptionRegex:
			if cr.regex == nil {
				continue
			}
			if (in.MerchantName != "" && cr.regex.MatchString(in.MerchantName)) ||
				(in.RawDescription != "" && cr.regex.MatchString(in.RawDescription)) {
				return cr, true
			}

		case RuleTypeAmountRange:
			// Amount bounds and optional direction/currency/account already satisfied above
			return cr, true
		}
	}
	return compiledRule{}, false
}

func (e *Engine) buildRuleDecision(in TransactionInput, cr compiledRule) Decision {
	r := cr.rule
	catID := r.CategoryID
	ruleID := r.ID
	catName := ""
	if c, ok := e.categoriesByID[catID]; ok {
		catName = c.Name
	}

	changed := in.CurrentCategoryID == nil || *in.CurrentCategoryID != catID || in.CurrentCategorySource != CategorySourceRule
	reason := fmt.Sprintf("matched %s rule (tier=%d, priority=%d, type=%s, value=%q)",
		r.Scope, cr.tier, r.Priority, r.RuleType, r.MatchValue)

	return Decision{
		EntryID:       in.EntryID,
		CategoryID:    &catID,
		CategoryName:  catName,
		Source:        CategorySourceRule,
		MatchedRuleID: &ruleID,
		Tier:          cr.tier,
		RulePriority:  r.Priority,
		Reason:        reason,
		Evidence: map[string]any{
			"rule_id":        r.ID.String(),
			"rule_scope":     string(r.Scope),
			"rule_type":      string(r.RuleType),
			"priority":       r.Priority,
			"match_value":    r.MatchValue,
			"mcc_provenance": string(in.MCCProvenance),
			"currency":       strings.ToUpper(strings.TrimSpace(in.Currency)),
			"amount_minor":   in.AmountMinor,
		},
		Changed: changed,
	}
}

func (e *Engine) matchBuiltinMCC(in TransactionInput) (Decision, bool) {
	// Refuse missing, invalid, or untrusted-provenance MCC
	if !in.MCCProvenance.IsTrusted() || !IsValidISO18245MCC(in.MCC) {
		return Decision{}, false
	}

	// Conservative direction & operation guard: never assign retail expense categories
	// to transfers, ATM cash, fees, card checks, or arbitrary positive income (refunds allowed).
	op := strings.ToLower(strings.TrimSpace(in.OperationType))
	if op == "transfer_out" || op == "transfer_in" || op == "atm_cash" || op == "card_check" || op == "fee" {
		return Decision{}, false
	}
	if in.AmountMinor >= 0 && op != "refund" {
		return Decision{}, false
	}

	catName, ok := defaultMCCCategoryMapping[*in.MCC]
	if !ok {
		return Decision{}, false
	}
	cat, exists := e.categoriesByName[strings.ToLower(catName)]
	if !exists {
		return Decision{}, false
	}

	catID := cat.ID
	changed := in.CurrentCategoryID == nil || *in.CurrentCategoryID != catID || in.CurrentCategorySource != CategorySourceMCCDefault
	return Decision{
		EntryID:      in.EntryID,
		CategoryID:   &catID,
		CategoryName: cat.Name,
		Source:       CategorySourceMCCDefault,
		Tier:         3,
		Reason:       fmt.Sprintf("matched ISO 18245 MCC %04d (provenance=%s) -> %s", *in.MCC, in.MCCProvenance, cat.Name),
		Evidence: map[string]any{
			"mcc":            *in.MCC,
			"mcc_provenance": string(in.MCCProvenance),
			"category_name":  cat.Name,
		},
		Changed: changed,
	}, true
}

func (e *Engine) matchBuiltinKeywords(in TransactionInput, normMerchant, normDesc string) (Decision, bool) {
	// Conservative guard: built-in keywords only apply to debit purchases
	op := strings.ToLower(strings.TrimSpace(in.OperationType))
	if in.AmountMinor >= 0 || (op != "" && op != "purchase") {
		return Decision{}, false
	}

	for _, kw := range builtinKeywordRules {
		matchedText := ""
		for _, needle := range kw.needles {
			if normMerchant != "" && strings.Contains(normMerchant, needle) {
				matchedText = "merchant_name"
				break
			}
			if normDesc != "" && strings.Contains(normDesc, needle) {
				matchedText = "raw_description"
				break
			}
		}
		if matchedText == "" {
			continue
		}

		cat, exists := e.categoriesByName[strings.ToLower(kw.categoryName)]
		if !exists {
			continue
		}
		catID := cat.ID
		changed := in.CurrentCategoryID == nil || *in.CurrentCategoryID != catID || in.CurrentCategorySource != CategorySourceKeyword
		return Decision{
			EntryID:      in.EntryID,
			CategoryID:   &catID,
			CategoryName: cat.Name,
			Source:       CategorySourceKeyword,
			Tier:         4,
			Reason:       fmt.Sprintf("matched conservative keyword %s on %s -> %s", kw.id, matchedText, cat.Name),
			Evidence: map[string]any{
				"keyword_rule":  kw.id,
				"matched_field": matchedText,
				"category_name": cat.Name,
			},
			Changed: changed,
		}, true
	}
	return Decision{}, false
}
