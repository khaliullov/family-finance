package categorizer

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

const maxRegexPatternLength = 255

var (
	isoCurrencyRegexp = regexp.MustCompile(`^[A-Z]{3}$`)
	isoMCCRegexp      = regexp.MustCompile(`^[0-9]{4}$`)
)

// IsValidISO18245MCC verifies that an MCC pointer is present and within the valid ISO 18245 range (1..9999).
func IsValidISO18245MCC(mcc *int) bool {
	if mcc == nil {
		return false
	}
	return *mcc >= 1 && *mcc <= 9999
}

// absMinorUint64 computes the exact unsigned magnitude of a signed int64 minor-unit amount
// without signed integer overflow (safe even for math.MinInt64).
func absMinorUint64(v int64) uint64 {
	if v == math.MinInt64 {
		return uint64(math.MaxInt64) + 1
	}
	if v < 0 {
		return uint64(-v)
	}
	return uint64(v)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// NormalizeForMatching produces a deterministic, case-folded, Unicode NFKC-normalized
// string for merchant and description matching.
//
// NOTE: This function is strictly scoped to categorization matching and MUST NOT be used
// to replace or alter statement.CanonicalizeDescription or ComputeImportFingerprint.
func NormalizeForMatching(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if isASCII(s) {
		var b strings.Builder
		b.Grow(len(s))
		prevSpace := false
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
				b.WriteByte(c)
				prevSpace = false
			} else if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
		}
		return strings.TrimSpace(b.String())
	}

	s = strings.ToLower(norm.NFKC.String(s))
	s = strings.ReplaceAll(s, "ё", "е")
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
		} else if r == '.' || r == '-' || r == '_' || r == '/' || r == '*' || unicode.IsSpace(r) || unicode.IsPunct(r) {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// ValidateRule checks all structural, monetary, currency, MCC, and regex invariants on a Rule.
func ValidateRule(r Rule) error {
	if r.FamilyID == uuid.Nil {
		return fmt.Errorf("%w: missing family_id", ErrInvalidRule)
	}
	if r.CreatedByUserID == uuid.Nil {
		return fmt.Errorf("%w: missing created_by_user_id", ErrInvalidRule)
	}
	if r.CategoryID == uuid.Nil {
		return fmt.Errorf("%w: missing category_id", ErrInvalidRule)
	}
	if !r.RuleType.IsValid() {
		return fmt.Errorf("%w: unsupported rule_type %q", ErrInvalidRule, r.RuleType)
	}
	scope := r.Scope
	if scope == "" {
		scope = RuleScopeFamily
	}
	if !scope.IsValid() {
		return fmt.Errorf("%w: invalid scope %q", ErrInvalidRule, r.Scope)
	}
	dir := r.Direction
	if dir == "" {
		dir = RuleDirectionAny
	}
	if !dir.IsValid() {
		return fmt.Errorf("%w: invalid direction %q", ErrInvalidRule, r.Direction)
	}
	if r.Currency != nil {
		cur := strings.ToUpper(strings.TrimSpace(*r.Currency))
		if !isoCurrencyRegexp.MatchString(cur) {
			return fmt.Errorf("%w: invalid ISO 4217 currency %q", ErrInvalidRule, *r.Currency)
		}
	}
	if r.MinAmountMinor != nil && *r.MinAmountMinor < 0 {
		return fmt.Errorf("%w: min_amount_minor must be non-negative magnitude (use direction for debit/credit)", ErrInvalidRule)
	}
	if r.MaxAmountMinor != nil && *r.MaxAmountMinor < 0 {
		return fmt.Errorf("%w: max_amount_minor must be non-negative magnitude (use direction for debit/credit)", ErrInvalidRule)
	}
	if r.MinAmountMinor != nil && r.MaxAmountMinor != nil && *r.MinAmountMinor > *r.MaxAmountMinor {
		return fmt.Errorf("%w: min_amount_minor (%d) > max_amount_minor (%d)", ErrInvalidRule, *r.MinAmountMinor, *r.MaxAmountMinor)
	}

	mv := strings.TrimSpace(r.MatchValue)
	switch r.RuleType {
	case RuleTypeMerchantNameExact, RuleTypeMerchantNameContains:
		if NormalizeForMatching(mv) == "" {
			return fmt.Errorf("%w: match_value cannot be blank for %s", ErrInvalidRule, r.RuleType)
		}
	case RuleTypeMCCCode:
		// Strict ISO 18245 4-digit ASCII format (0001..9999); reject signs, short strings, leading extra zeros, or 0000.
		if !isoMCCRegexp.MatchString(mv) || mv == "0000" {
			return fmt.Errorf("%w: MCC code %q must be exactly 4 numeric digits in 0001..9999", ErrInvalidRule, r.MatchValue)
		}
		code, err := strconv.Atoi(mv)
		if err != nil || code < 1 || code > 9999 {
			return fmt.Errorf("%w: invalid ISO 18245 MCC code %q", ErrInvalidRule, r.MatchValue)
		}
	case RuleTypeDescriptionRegex:
		if mv == "" {
			return fmt.Errorf("%w: regex match_value cannot be empty", ErrInvalidRule)
		}
		if len(mv) > maxRegexPatternLength {
			return fmt.Errorf("%w: regex pattern exceeds maximum length %d", ErrInvalidRule, maxRegexPatternLength)
		}
		re, err := regexp.Compile("(?i)" + mv)
		if err != nil {
			return fmt.Errorf("%w: invalid description_regex %q: %v", ErrInvalidRule, mv, err)
		}
		if re.MatchString("") {
			return fmt.Errorf("%w: description_regex %q must not match empty strings", ErrInvalidRule, mv)
		}
	case RuleTypeAmountRange:
		if r.MinAmountMinor == nil && r.MaxAmountMinor == nil {
			return fmt.Errorf("%w: amount_range rule requires min_amount_minor or max_amount_minor", ErrInvalidRule)
		}
	}

	return nil
}

// ruleTier maps a validated Rule into the explicit precedence hierarchy:
//
//	Tier 1: User-specific rules (scope == 'user')
//	Tier 2: Family merchant/counterparty rules (merchant_name_exact, merchant_name_contains)
//	Tier 3: Family MCC code rules (mcc_code)
//	Tier 4: Family description_regex / amount_range rules
func ruleTier(r Rule) int {
	if r.Scope == RuleScopeUser {
		return 1
	}
	switch r.RuleType {
	case RuleTypeMerchantNameExact, RuleTypeMerchantNameContains:
		return 2
	case RuleTypeMCCCode:
		return 3
	default:
		return 4
	}
}

func compileRule(r Rule) (compiledRule, error) {
	if r.Scope == "" {
		r.Scope = RuleScopeFamily
	}
	if r.Direction == "" {
		r.Direction = RuleDirectionAny
	}
	if err := ValidateRule(r); err != nil {
		return compiledRule{}, err
	}

	cr := compiledRule{
		rule: r,
		tier: ruleTier(r),
	}
	if r.Currency != nil {
		cr.currencyUpper = strings.ToUpper(strings.TrimSpace(*r.Currency))
	}

	mv := strings.TrimSpace(r.MatchValue)
	switch r.RuleType {
	case RuleTypeMerchantNameExact, RuleTypeMerchantNameContains:
		cr.normalizedMatch = NormalizeForMatching(mv)
	case RuleTypeMCCCode:
		code, _ := strconv.Atoi(mv)
		cr.mccCode = code
	case RuleTypeDescriptionRegex:
		re, err := regexp.Compile("(?i)" + mv)
		if err != nil {
			return compiledRule{}, fmt.Errorf("%w: %v", ErrInvalidRule, err)
		}
		cr.regex = re
	}

	return cr, nil
}

// defaultMCCCategoryMapping maps conservative, unambiguous ISO 18245 MCC codes to
// standard system category names seeded in migrations/000002_seed_categories.up.sql.
// Deliberately excludes transfer/financial-institution MCCs (4829, 6012, 6538) and
// ambiguous multi-purpose codes to avoid false-positive categorization.
var defaultMCCCategoryMapping = map[int]string{
	// Groceries
	5411: "Groceries", // Grocery Stores, Supermarkets
	5422: "Groceries", // Freezer and Locker Meat Provisioners
	5441: "Groceries", // Candy, Nut, and Confectionery Stores
	5451: "Groceries", // Dairy Products Stores
	5462: "Groceries", // Bakeries
	5499: "Groceries", // Miscellaneous Food Stores

	// Dining Out
	5811: "Dining Out", // Caterers
	5812: "Dining Out", // Eating Places, Restaurants
	5813: "Dining Out", // Drinking Places (Bars, Cafes)
	5814: "Dining Out", // Fast Food Restaurants

	// Transportation
	4111: "Transportation", // Local and Suburban Commuter Passenger Transportation
	4112: "Transportation", // Passenger Railways
	4121: "Transportation", // Taxicabs and Limousines
	4131: "Transportation", // Bus Lines
	5541: "Transportation", // Service Stations (Fuel)
	5542: "Transportation", // Automated Fuel Dispensers
	7523: "Transportation", // Parking Lots, Parking Meters, and Garages

	// Healthcare
	5912: "Healthcare", // Drug Stores and Pharmacies
	8011: "Healthcare", // Doctors and Physicians
	8021: "Healthcare", // Dentists and Orthodontists
	8062: "Healthcare", // Hospitals
	8071: "Healthcare", // Medical and Dental Laboratories
	8099: "Healthcare", // Medical Services and Health Practitioners

	// Housing & Utilities
	4900: "Housing & Utilities", // Utilities - Electric, Gas, Water, Sanitary

	// Entertainment & Leisure
	7832: "Entertainment & Leisure", // Motion Picture Theaters
	7922: "Entertainment & Leisure", // Theatrical Producers / Ticket Agencies
	7991: "Entertainment & Leisure", // Tourist Attractions and Exhibits

	// Education
	8211: "Education", // Elementary and Secondary Schools
	8220: "Education", // Colleges, Universities
	8299: "Education", // Schools and Educational Services
}

type builtinKeywordRule struct {
	id           string
	categoryName string
	needles      []string // pre-normalized lowercase substrings for O(N) fast matching
}

// builtinKeywordRules provides conservative, high-precision keyword patterns for common
// Russian and international merchants (Tier 4 fallback after explicit family rules and MCC).
// Evaluated strictly on debit purchases (amount_minor < 0 && operation_type == "purchase")
// so transfers, fees, or unrelated income are never misclassified.
var builtinKeywordRules = []builtinKeywordRule{
	{
		id:           "kw_groceries_ru",
		categoryName: "Groceries",
		needles: []string{
			"yandex lavka", "yandexlavka", "яндекс лавка",
			"pyaterochka", "пятерочка", "пятёрочка",
			"vkusvill", "вкусвилл",
			"perekrestok", "перекресток", "перекрёсток",
			"azbuka vkusa", "азбука вкуса",
			"magnit", "магнит", "lenta", "лента",
			"samokat", "самокат", "auchan", "ашан",
		},
	},
	{
		id:           "kw_transport_ru",
		categoryName: "Transportation",
		needles: []string{
			"yandex taxi", "яндекс такси", "yandex go", "uber",
			"метрополитен", "mos metro", "ржд", "rzd ru",
			"aeroexpress", "аэроэкспресс",
		},
	},
	{
		id:           "kw_healthcare_ru",
		categoryName: "Healthcare",
		needles: []string{
			"аптека", "apteka", "invitro", "инвитро",
			"gemotest", "гемотест", "rigla", "ригла",
			"gorzdrav", "горздрав", "eapteka", "еаптека",
		},
	},
	{
		id:           "kw_dining_ru",
		categoryName: "Dining Out",
		needles: []string{
			"cofix", "кофикс", "surf coffee",
			"шоколадница", "shokoladnitsa",
			"dodo pizza", "додо пицца",
			"teremok", "теремок", "вкусно и точка",
		},
	},
	{
		id:           "kw_utilities_ru",
		categoryName: "Housing & Utilities",
		needles: []string{
			"мосэнергосбыт", "mosenergosbyt", "моэк",
			"жкх", "коммунальн", "мгтс",
			"rostelecom", "ростелеком",
		},
	},
}
