package statement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"
)

// MerchantMatchClassification defines confidence levels for matching merchant evidence.
type MerchantMatchClassification int

const (
	MerchantContradictory   MerchantMatchClassification = 0 // Conflicting evidence; cannot match
	MerchantAmbiguous       MerchantMatchClassification = 1 // Inconclusive evidence; requires user review
	MerchantProbableMatch   MerchantMatchClassification = 2 // Likely match (significant token overlap)
	MerchantNormalizedMatch MerchantMatchClassification = 3 // Identical after transliteration & stop-word cleanup
	MerchantExactMatch      MerchantMatchClassification = 4 // Exact string identity
)

// merchantNoiseWords are legal entities, locations, and generic payment/channel boilerplate
// that neither establish merchant identity nor indicate a distinct submerchant/product line.
var merchantNoiseWords = map[string]struct{}{
	// Legal entities
	"ooo": {}, "zao": {}, "pao": {}, "oao": {}, "ao": {}, "ip": {},
	"llc": {}, "ltd": {}, "inc": {}, "corp": {}, "gmbh": {}, "co": {}, "cjsc": {}, "pjsc": {},
	// Locations
	"moscow": {}, "moskva": {}, "msk": {}, "spb": {}, "sankt": {}, "peterburg": {},
	"rus": {}, "ru": {}, "rf": {}, "city": {}, "russia": {}, "rossiya": {},
	// Channels & generic transaction verbs/boilerplate
	"card": {}, "karta": {}, "kartoy": {}, "retail": {}, "pos": {}, "ecom": {}, "atm": {},
	"hold": {}, "auth": {}, "avtorizatsiya": {},
	"payment": {}, "purchase": {}, "pay": {}, "online": {}, "oplata": {}, "pokupka": {}, "sbp": {},
}

// merchantCategoryWords are generic business category or product-line words.
// They NEVER establish merchant identity on their own (excluded from significant identity tokens),
// but they DO participate in submerchant/product-line conflict detection so that e.g.
// "Yandex Go" vs "Yandex Market" or "Sber Bank" vs "Sber Market" are never auto-settled.
var merchantCategoryWords = map[string]struct{}{
	"cafe": {}, "kafe": {}, "shop": {}, "magazin": {}, "store": {}, "bar": {},
	"restaurant": {}, "restoran": {}, "bank": {}, "market": {},
	"supermarket": {}, "gipermarket": {}, "hypermarket": {},
	"taxi": {}, "taksi": {},
	"pharmacy": {}, "apteka": {},
	"coffee": {}, "kofe": {}, "kofeynya": {},
	"hotel": {}, "otel": {}, "gostinitsa": {},
	"delivery": {}, "dostavka": {},
	"fuel": {}, "azs": {}, "gas": {}, "petrol": {},
	"bakery": {}, "pekarnya": {},
	"service": {}, "servis": {}, "services": {}, "uslugi": {},
}

func isMerchantStopWord(tok string) bool {
	if _, ok := merchantNoiseWords[tok]; ok {
		return true
	}
	_, ok := merchantCategoryWords[tok]
	return ok
}

// TransliterateRussianToLatin maps Russian Cyrillic characters to lowercase Latin equivalents.
func TransliterateRussianToLatin(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		switch r {
		case 'а', 'А':
			sb.WriteString("a")
		case 'б', 'Б':
			sb.WriteString("b")
		case 'в', 'В':
			sb.WriteString("v")
		case 'г', 'Г':
			sb.WriteString("g")
		case 'д', 'Д':
			sb.WriteString("d")
		case 'е', 'Е', 'ё', 'Ё':
			sb.WriteString("e")
		case 'ж', 'Ж':
			sb.WriteString("zh")
		case 'з', 'З':
			sb.WriteString("z")
		case 'и', 'И':
			sb.WriteString("i")
		case 'й', 'Й':
			sb.WriteString("y")
		case 'к', 'К':
			sb.WriteString("k")
		case 'л', 'Л':
			sb.WriteString("l")
		case 'м', 'М':
			sb.WriteString("m")
		case 'н', 'Н':
			sb.WriteString("n")
		case 'о', 'О':
			sb.WriteString("o")
		case 'п', 'П':
			sb.WriteString("p")
		case 'р', 'Р':
			sb.WriteString("r")
		case 'с', 'С':
			sb.WriteString("s")
		case 'т', 'Т':
			sb.WriteString("t")
		case 'у', 'У':
			sb.WriteString("u")
		case 'ф', 'Ф':
			sb.WriteString("f")
		case 'х', 'Х':
			sb.WriteString("kh")
		case 'ц', 'Ц':
			sb.WriteString("ts")
		case 'ч', 'Ч':
			sb.WriteString("ch")
		case 'ш', 'Ш':
			sb.WriteString("sh")
		case 'щ', 'Щ':
			sb.WriteString("shch")
		case 'ъ', 'Ъ', 'ь', 'Ь':
			// omit hard/soft signs
		case 'ы', 'Ы':
			sb.WriteString("y")
		case 'э', 'Э':
			sb.WriteString("e")
		case 'ю', 'Ю':
			sb.WriteString("yu")
		case 'я', 'Я':
			sb.WriteString("ya")
		case 'і', 'І', 'ї', 'Ї':
			sb.WriteString("i")
		case 'є', 'Є':
			sb.WriteString("ye")
		case 'ґ', 'Ґ':
			sb.WriteString("g")
		case 'ў', 'Ў':
			sb.WriteString("u")
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// isCombiningMark reports whether r is any Unicode combining mark (Mn, Mc, Me).
func isCombiningMark(r rune) bool {
	return unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Me, r)
}

// hasCJKOrIdeograph reports whether s contains at least one CJK / Hangul / Kana rune.
func hasCJKOrIdeograph(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

// CanonicalizeUnicodeForMatching normalizes Unicode text deterministically at the canonical
// tokenization/matching boundary:
//  1. Composes to Unicode NFC so decomposed Cyrillic sequences (e.g. Е+U+0308 -> Ё, И+U+0306 -> Й),
//     Turkish dotted I (I+U+0307 -> İ), and decomposed Latin/Greek sequences unify cleanly.
//  2. Lowercases the composed string (folding German ẞ -> ß and Turkish İ -> i).
//  3. Preserves Cyrillic letters intact (retaining Cyrillic script semantics for ё, й, etc.)
//     while folding accented and non-decomposing Latin letters (é/è/ê/ë -> e, ı -> i, ß -> ss,
//     ø -> o, ł -> l, æ -> ae, œ -> oe, đ/ð -> d, þ -> th, ħ -> h, ŧ -> t, ŋ -> n, ƒ -> f, etc.)
//     to base ASCII Latin letters, and accent-folding Greek letters (e.g. έ -> ε) while keeping
//     all non-Latin/non-Cyrillic script letters intact so distinct foreign-script merchants never collide.
//  4. Drops combining marks (Mn, Mc, Me) so combining marks never split words into fragments.
func CanonicalizeUnicodeForMatching(text string) string {
	composed := strings.ToLower(norm.NFC.String(text))
	var sb strings.Builder
	sb.Grow(len(composed))
	for _, r := range composed {
		// Preserve Cyrillic letters intact (e.g. 'ё', 'й') for accurate script detection & transliteration
		if r >= 0x0400 && r <= 0x04FF {
			sb.WriteRune(r)
			continue
		}
		// Fold non-ASCII Latin letters (accented + non-decomposing Latin) to base ASCII Latin
		if r > 0x7F && unicode.Is(unicode.Latin, r) {
			switch r {
			case 'ß':
				sb.WriteString("ss")
			case 'ı':
				sb.WriteByte('i')
			case 'ø':
				sb.WriteByte('o')
			case 'ł':
				sb.WriteByte('l')
			case 'æ':
				sb.WriteString("ae")
			case 'œ':
				sb.WriteString("oe")
			case 'đ', 'ð':
				sb.WriteByte('d')
			case 'þ':
				sb.WriteString("th")
			case 'ħ':
				sb.WriteByte('h')
			case 'ŧ':
				sb.WriteByte('t')
			case 'ŋ':
				sb.WriteByte('n')
			case 'ƒ':
				sb.WriteByte('f')
			case 'ſ':
				sb.WriteByte('s')
			case 'ĳ':
				sb.WriteString("ij")
			default:
				for _, dr := range norm.NFD.String(string(r)) {
					if !isCombiningMark(dr) {
						sb.WriteRune(dr)
					}
				}
			}
			continue
		}
		// Accent-fold Greek letters (e.g. 'έ' -> 'ε', 'ή' -> 'η') while preserving Greek script identity
		if r > 0x7F && unicode.Is(unicode.Greek, r) {
			for _, dr := range norm.NFD.String(string(r)) {
				if !isCombiningMark(dr) {
					sb.WriteRune(dr)
				}
			}
			continue
		}
		// Skip orphan/combining marks so they cannot split words into fragments
		if isCombiningMark(r) {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// NormalizeForMatching converts text to Unicode-canonicalized, lowercased, transliterated, normalized string.
func NormalizeForMatching(text string) string {
	s := CanonicalizeUnicodeForMatching(text)
	s = TransliterateRussianToLatin(s)
	s = strings.ReplaceAll(s, "x", "ks")
	return s
}

// isTokenRune reports whether r is a Unicode letter (ASCII Latin, Cyrillic, Greek, CJK, Non-BMP, etc.)
// or an ASCII digit. Callers must pass runes from CanonicalizeUnicodeForMatching so NFC/NFD and
// Latin/Greek accents are unified.
func isTokenRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
		(r >= 0x0400 && r <= 0x04FF) ||
		unicode.IsLetter(r)
}

// isAllDigits reports whether s is non-empty and consists solely of ASCII digits '0'..'9'.
func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// significantTokenInfo retains the normalized token alongside the raw scripts and numeric
// classification observed prior to transliteration. This allows cross-script phonetic
// matching even when a description mixes boilerplate in one script with a merchant name
// in another (e.g. "Оплата AUCHAN MOSCOW" vs "Ашан"), while preserving digits consistently
// and flagging any intra-token mixture of incompatible scripts (e.g. Latin+Cyrillic or Latin+Greek
// homoglyphs) so they can never be auto-settled.
type significantTokenInfo struct {
	norm           string
	hasCyr         bool
	hasLat         bool
	hasMixedScript bool
	isNumeric      bool
}

type unicodeScript uint8

const (
	scriptNone unicodeScript = iota
	scriptLatin
	scriptCyrillic
	scriptGreek
	scriptJapanese // Han + Hiragana + Katakana (compatible Japanese script family)
	scriptHangul
	scriptArabic
	scriptHebrew
	scriptArmenian
	scriptGeorgian
	scriptOtherLetter
)

// runeScript classifies a canonicalized Unicode letter into its script family.
// Non-letter runes (digits, punctuation, symbols) return scriptNone.
// Han, Hiragana, and Katakana map to scriptJapanese because legitimate Japanese merchant names
// routinely combine Kanji and Kana within a single unspaced token (e.g. "東京カフェ").
func runeScript(r rune) unicodeScript {
	switch {
	case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || unicode.Is(unicode.Latin, r):
		return scriptLatin
	case (r >= 0x0400 && r <= 0x04FF) || unicode.Is(unicode.Cyrillic, r):
		return scriptCyrillic
	case unicode.Is(unicode.Greek, r):
		return scriptGreek
	case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
		return scriptJapanese
	case unicode.Is(unicode.Hangul, r):
		return scriptHangul
	case unicode.Is(unicode.Arabic, r):
		return scriptArabic
	case unicode.Is(unicode.Hebrew, r):
		return scriptHebrew
	case unicode.Is(unicode.Armenian, r):
		return scriptArmenian
	case unicode.Is(unicode.Georgian, r):
		return scriptGeorgian
	case unicode.IsLetter(r):
		return scriptOtherLetter
	default:
		return scriptNone
	}
}

// hasMixedScriptsInToken reports whether a single raw canonicalized token mixes two or more
// distinct incompatible Unicode letter scripts (e.g., Latin+Cyrillic "Сafé"/"ОZОN",
// Latin+Greek "Cαfe"/"Ηotel"/"Αlpha", Cyrillic+Greek, etc.). Digits do not count as a script,
// and separate words using different scripts (e.g., "Оплата STARBUCKS", "Яндекс Go") are NOT
// flagged because each individual token is single-script.
func hasMixedScriptsInToken(rw string) bool {
	var seen unicodeScript
	for _, r := range rw {
		sc := runeScript(r)
		if sc == scriptNone {
			continue
		}
		if seen == scriptNone {
			seen = sc
		} else if sc != seen {
			return true
		}
	}
	return false
}

// extractTokenInfos is the single canonical tokenizer for merchant matching.
// It canonicalizes Unicode (NFC composition + Latin/Greek accent folding),
// splits on non-alphanumeric Unicode letter/digit boundaries, enforces minimum length on the
// pre-transliteration raw token (preventing 1-character expansions like "X"->"ks" or "Я"->"ya"
// from creating artificial multi-character collisions while preserving CJK ideographs),
// transliterates and normalizes each token while preserving digits and leading zeros,
// flags intra-token multi-script homoglyphs, and optionally filters stop/category words.
func extractTokenInfos(text string, filterStopWords bool) []significantTokenInfo {
	canonical := CanonicalizeUnicodeForMatching(text)
	rawWords := strings.FieldsFunc(canonical, func(r rune) bool {
		return !isTokenRune(r)
	})
	seen := make(map[string]int)
	var infos []significantTokenInfo
	for _, rw := range rawWords {
		// Enforce minimum token length BEFORE multi-character transliteration/expansion
		// so single-character merchant identifiers ("X", "Я", "Щ", etc.) never expand into
		// artificial 2+ character tokens ("ks", "ya", "shch"). Legitimate CJK ideographs are preserved.
		if utf8.RuneCountInString(rw) < 2 && !hasCJKOrIdeograph(rw) {
			continue
		}
		norm := NormalizeForMatching(rw)
		var cleaned strings.Builder
		cleaned.Grow(len(norm))
		for _, r := range norm {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || unicode.IsLetter(r) {
				cleaned.WriteRune(r)
			}
		}
		tok := cleaned.String()
		if utf8.RuneCountInString(tok) < 2 && !hasCJKOrIdeograph(tok) {
			continue
		}
		if filterStopWords && isMerchantStopWord(tok) {
			continue
		}
		cyr := hasCyrillic(rw)
		lat := hasLatin(rw)
		mixed := hasMixedScriptsInToken(rw)
		if idx, exists := seen[tok]; exists {
			infos[idx].hasCyr = infos[idx].hasCyr || cyr
			infos[idx].hasLat = infos[idx].hasLat || lat
			infos[idx].hasMixedScript = infos[idx].hasMixedScript || mixed
			continue
		}
		seen[tok] = len(infos)
		infos = append(infos, significantTokenInfo{
			norm:           tok,
			hasCyr:         cyr,
			hasLat:         lat,
			hasMixedScript: mixed,
			isNumeric:      isAllDigits(tok),
		})
	}
	return infos
}

// ExtractSignificantTokenInfos splits raw text before transliteration, discards stop/category
// words and single-character noise, and preserves per-token script & numeric metadata.
func ExtractSignificantTokenInfos(text string) []significantTokenInfo {
	return extractTokenInfos(text, true)
}

// TokenizeSignificantMerchant extracts normalized, transliterated non-stop-word tokens
// (including numeric and alphanumeric tokens) using the canonical tokenizer.
func TokenizeSignificantMerchant(text string) map[string]struct{} {
	infos := extractTokenInfos(text, true)
	tokens := make(map[string]struct{}, len(infos))
	for _, info := range infos {
		tokens[info.norm] = struct{}{}
	}
	return tokens
}

// AllTokensExtract extracts all normalized tokens without stop-word filtering (minimum 2 chars,
// including numeric and alphanumeric tokens) using the canonical tokenizer.
func AllTokensExtract(text string) map[string]struct{} {
	infos := extractTokenInfos(text, false)
	tokens := make(map[string]struct{}, len(infos))
	for _, info := range infos {
		tokens[info.norm] = struct{}{}
	}
	return tokens
}

// CanonicalizeDescription normalizes raw transaction description by trimming, lowercasing,
// and collapsing repeated internal whitespace into single spaces.
func CanonicalizeDescription(rawDesc string) string {
	return strings.ToLower(strings.Join(strings.Fields(rawDesc), " "))
}

// CleanMerchantName normalizes a merchant name string.
func CleanMerchantName(name *string) string {
	if name == nil {
		return ""
	}
	return strings.ToLower(strings.Join(strings.Fields(*name), " "))
}

// TokenizeMerchant splits text into meaningful Unicode-canonicalized lowercase tokens
// (filtering tiny punctuation and single-character noise).
func TokenizeMerchant(text string) map[string]struct{} {
	canonical := CanonicalizeUnicodeForMatching(text)
	tokens := make(map[string]struct{})
	f := strings.FieldsFunc(canonical, func(r rune) bool {
		return !isTokenRune(r)
	})
	for _, tok := range f {
		if utf8.RuneCountInString(tok) >= 2 || hasCJKOrIdeograph(tok) { // filter out single-rune noise
			tokens[tok] = struct{}{}
		}
	}
	return tokens
}

// hasCyrillic reports whether s contains at least one Cyrillic rune.
func hasCyrillic(s string) bool {
	for _, r := range s {
		if r >= 0x0400 && r <= 0x04FF {
			return true
		}
	}
	return false
}

// hasLatin reports whether s contains at least one ASCII Latin letter.
func hasLatin(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}

// phoneticSkeleton produces a deterministic phonetic skeleton for cross-script token comparison
// (e.g. "ashan"/"auchan" -> "asan", "lerua"/"leroy" -> "lara", "merlen"/"merlin" -> "marlan"/"marlin").
func phoneticSkeleton(tok string) string {
	replacer := strings.NewReplacer(
		"shch", "s",
		"sch", "s",
		"ch", "s",
		"sh", "s",
		"zh", "s",
		"kh", "k",
		"ck", "k",
		"ph", "f",
		"au", "a",
		"ou", "u",
		"oy", "a",
		"ey", "e",
		"ua", "a",
		"ya", "a",
		"yu", "u",
		"ts", "c",
		"ks", "k",
	)
	s := replacer.Replace(tok)
	var sb strings.Builder
	sb.Grow(len(s))
	var last byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case 'c', 'q':
			c = 'k'
		case 'w':
			c = 'v'
		case 'y', 'j':
			c = 'i'
		case 'e', 'o', 'u':
			c = 'a'
		}
		if c != last {
			sb.WriteByte(c)
			last = c
		}
	}
	return sb.String()
}

// levenshteinDistance computes edit distance between two ASCII strings using integer arithmetic only.
func levenshteinDistance(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

// tokensPhoneticallyPlausible checks if any cross-script significant token pair
// (one token containing Cyrillic and the other containing Latin prior to transliteration)
// has a strong deterministic phonetic skeleton similarity (>= 65%, integer-only check).
func tokensPhoneticallyPlausible(stTokens, candTokens []significantTokenInfo) bool {
	for _, t1 := range stTokens {
		s1 := phoneticSkeleton(t1.norm)
		if len(s1) < 3 {
			continue
		}
		for _, t2 := range candTokens {
			if !((t1.hasCyr && t2.hasLat) || (t2.hasCyr && t1.hasLat)) {
				continue
			}
			s2 := phoneticSkeleton(t2.norm)
			if len(s2) < 3 {
				continue
			}
			maxLen := len(s1)
			if len(s2) > maxLen {
				maxLen = len(s2)
			}
			dist := levenshteinDistance(s1, s2)
			// Require similarity >= 65% (distance <= 35% of maxLen) using pure integer arithmetic
			if dist*100 <= maxLen*35 {
				return true
			}
		}
	}
	return false
}

// normalizeCardMaskLast4 extracts the trailing 4 digits of a card mask (e.g. "*1234" or "****1234" -> "1234").
func normalizeCardMaskLast4(mask *string) string {
	if mask == nil {
		return ""
	}
	var digits strings.Builder
	for _, r := range *mask {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	d := digits.String()
	if len(d) < 4 {
		return ""
	}
	return d[len(d)-4:]
}

// MerchantMatchEvidence captures both the merchant similarity classification and conservative
// structural evidence used by the downstream settlement eligibility policy.
type MerchantMatchEvidence struct {
	Classification       MerchantMatchClassification
	SharedTokens         int
	OnlyStagedTokens     int
	OnlyCandidateTokens  int
	AllSharedNumeric     bool
	HasConflictingTokens bool
	AutoSettleEligible   bool
}

// extractQualifierTokenSet returns all normalized tokens excluding pure noise words
// (legal entities, locations, payment verbs), retaining both meaningful brand tokens and
// business-category/product-line qualifiers (e.g. "market", "bank", "taxi", "go") to detect
// parent-brand submerchant conflicts like "Yandex Go" vs "Yandex Market".
func extractQualifierTokenSet(text string) map[string]struct{} {
	infos := extractTokenInfos(text, false)
	out := make(map[string]struct{}, len(infos))
	for _, info := range infos {
		if _, isNoise := merchantNoiseWords[info.norm]; isNoise {
			continue
		}
		out[info.norm] = struct{}{}
	}
	return out
}

// hasQualifierConflict reports whether two non-noise qualifier token sets both contain
// mutually exclusive tokens (i.e. each side has at least one brand or category/product-line
// qualifier absent from the other side).
func hasQualifierConflict(a, b map[string]struct{}) bool {
	onlyA := false
	for tok := range a {
		if _, ok := b[tok]; !ok {
			onlyA = true
			break
		}
	}
	if !onlyA {
		return false
	}
	for tok := range b {
		if _, ok := a[tok]; !ok {
			return true
		}
	}
	return false
}

// EvaluateMerchantMatch implements the conservative merchant identity decision model:
//   - Generic category/stop words never establish merchant identity on their own.
//   - Mutually exclusive distinguishing tokens or product-line qualifiers on both sides
//     (e.g. "Yandex Go" vs "Yandex Market", "Sber Bank" vs "Sber Market", or "585 Gold" vs "585 Silver")
//     prevent automatic settlement even when parent merchant_name is identical.
//   - Numeric-only shared tokens with additional unshared words never auto-settle.
//   - Cross-script phonetic plausibility always routes to MerchantAmbiguous (manual review).
func EvaluateMerchantMatch(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) MerchantMatchEvidence {
	stCleanM := CleanMerchantName(stMerchant)
	candCleanM := CleanMerchantName(candMerchant)
	stCleanD := CanonicalizeDescription(stRawDesc)
	candCleanD := CanonicalizeDescription(candRawDesc)

	stMerchantTokens := TokenizeSignificantMerchant(stCleanM)
	candMerchantTokens := TokenizeSignificantMerchant(candCleanM)
	stDescTokens := TokenizeSignificantMerchant(stCleanD)
	candDescTokens := TokenizeSignificantMerchant(candCleanD)

	stCombined := stCleanM + " " + stCleanD
	candCombined := candCleanM + " " + candCleanD

	stTokenInfos := ExtractSignificantTokenInfos(stCombined)
	candTokenInfos := ExtractSignificantTokenInfos(candCombined)
	qualifierConflict := hasQualifierConflict(extractQualifierTokenSet(stCombined), extractQualifierTokenSet(candCombined))

	stTokens := make(map[string]significantTokenInfo, len(stTokenInfos))
	for _, info := range stTokenInfos {
		stTokens[info.norm] = info
	}
	candTokens := make(map[string]significantTokenInfo, len(candTokenInfos))
	for _, info := range candTokenInfos {
		candTokens[info.norm] = info
	}

	if len(stTokens) > 0 && len(candTokens) > 0 {
		shared := 0
		allSharedNumeric := true
		hasMixedScriptToken := false
		for tok, info := range stTokens {
			if info.hasMixedScript {
				hasMixedScriptToken = true
			}
			if candInfo, ok := candTokens[tok]; ok {
				shared++
				if !info.isNumeric {
					allSharedNumeric = false
				}
				if candInfo.hasMixedScript {
					hasMixedScriptToken = true
				}
			}
		}
		for _, info := range candTokens {
			if info.hasMixedScript {
				hasMixedScriptToken = true
				break
			}
		}
		if shared == 0 {
			allSharedNumeric = false
		}
		onlySt := len(stTokens) - shared
		onlyCand := len(candTokens) - shared
		hasConflict := onlySt > 0 && onlyCand > 0

		ev := MerchantMatchEvidence{
			SharedTokens:         shared,
			OnlyStagedTokens:     onlySt,
			OnlyCandidateTokens:  onlyCand,
			AllSharedNumeric:     allSharedNumeric,
			HasConflictingTokens: hasConflict || qualifierConflict,
		}

		// Case 1: Zero shared meaningful tokens
		if shared == 0 {
			if tokensPhoneticallyPlausible(stTokenInfos, candTokenInfos) {
				ev.Classification = MerchantAmbiguous
				return ev
			}
			ev.Classification = MerchantContradictory
			return ev
		}

		// Case 2: Both sides have mutually exclusive distinguishing brand tokens (e.g. "Sber Prime" vs
		// "Sber Zvuk", or "585 Gold" vs "585 Silver"). Never auto-settle even if merchant_name is identical.
		if hasConflict {
			if allSharedNumeric {
				ev.Classification = MerchantContradictory
				return ev
			}
			ev.Classification = MerchantAmbiguous
			return ev
		}

		// Case 3: Exact meaningful token-set equality (onlySt == 0 && onlyCand == 0)
		if shared == len(stTokens) && shared == len(candTokens) {
			if qualifierConflict || hasMixedScriptToken {
				// Conflicting product-line/category qualifiers (e.g. "Sber Bank" vs "Sber Market")
				// or intra-token Cyrillic/Latin homoglyphs (e.g. "Сafé" / "ОZОN") -> manual review, never auto-settle.
				ev.Classification = MerchantAmbiguous
				return ev
			}
			ev.AutoSettleEligible = true
			if (len(stMerchantTokens) > 0 && len(candMerchantTokens) > 0 &&
				CanonicalizeUnicodeForMatching(stCleanM) == CanonicalizeUnicodeForMatching(candCleanM)) ||
				(len(stDescTokens) > 0 && len(candDescTokens) > 0 &&
					CanonicalizeUnicodeForMatching(stCleanD) == CanonicalizeUnicodeForMatching(candCleanD)) {
				ev.Classification = MerchantExactMatch
				return ev
			}
			ev.Classification = MerchantNormalizedMatch
			return ev
		}

		// Case 4: Strict subset overlap (one side is more specific, the other adds no conflicting brand tokens)
		if allSharedNumeric || hasMixedScriptToken {
			// Numeric-only shared tokens (e.g. "36.6" vs "36.6 Rigla") or intra-token mixed-script
			// homoglyphs (e.g. "Сafé" vs "Сafé Pushkin") never auto-settle -> require manual review.
			ev.Classification = MerchantAmbiguous
			return ev
		}

		ev.Classification = MerchantProbableMatch
		// Conservative settlement gate: if the two sides carry mutually exclusive product-line/category
		// qualifiers (e.g. "Yandex Go" vs "Yandex Market"), keep probable classification for UI review
		// but disallow automatic settlement!
		ev.AutoSettleEligible = !qualifierConflict
		return ev
	}

	// One side has meaningful tokens and the other has only stop/category words or is empty
	if len(stTokens) > 0 || len(candTokens) > 0 {
		return MerchantMatchEvidence{Classification: MerchantContradictory}
	}

	// Neither side has meaningful tokens (only stop/category words or completely empty)
	stAll := AllTokensExtract(stCleanM + " " + stCleanD)
	candAll := AllTokensExtract(candCleanM + " " + candCleanD)
	if len(stAll) == 0 && len(candAll) == 0 {
		return MerchantMatchEvidence{Classification: MerchantAmbiguous}
	}
	if len(stAll) > 0 && len(stAll) == len(candAll) {
		identical := true
		for tok := range stAll {
			if _, ok := candAll[tok]; !ok {
				identical = false
				break
			}
		}
		if identical {
			return MerchantMatchEvidence{Classification: MerchantAmbiguous}
		}
	}

	return MerchantMatchEvidence{Classification: MerchantContradictory}
}

// ClassifyMerchantMatch evaluates whether staged row merchant/description matches
// an existing candidate pending transaction with confidence classification.
func ClassifyMerchantMatch(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) MerchantMatchClassification {
	return EvaluateMerchantMatch(stMerchant, stRawDesc, candMerchant, candRawDesc).Classification
}

// CheckMerchantCompatibility evaluates whether staged row merchant/description matches
// an existing candidate pending transaction.
// Returns (matches, isContradictory).
func CheckMerchantCompatibility(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) (bool, bool) {
	cls := ClassifyMerchantMatch(stMerchant, stRawDesc, candMerchant, candRawDesc)
	switch cls {
	case MerchantExactMatch, MerchantNormalizedMatch, MerchantProbableMatch:
		return true, false
	case MerchantContradictory:
		return false, true
	default:
		return false, false
	}
}

// ComputeImportFingerprint computes a deterministic SHA-256 fingerprint for a staged transaction row.
// Combines account ID, normalized booking status, authoritative clearing timestamp, minor unit amount,
// uppercase ISO currency, and normalized trimmed description.
func ComputeImportFingerprint(
	accountID uuid.UUID,
	bookingStatus string,
	settledTime *time.Time,
	txTime time.Time,
	accountAmountMinor int64,
	accountCurrency string,
	rawDesc string,
) string {
	clearingTime := txTime.UTC()
	if settledTime != nil && !settledTime.IsZero() {
		clearingTime = settledTime.UTC()
	}

	normStatus := strings.ToLower(strings.TrimSpace(bookingStatus))
	normCur := strings.ToUpper(strings.TrimSpace(accountCurrency))
	normDesc := CanonicalizeDescription(rawDesc)

	payload := fmt.Sprintf("%s|%s|%s|%d|%s|%s",
		accountID.String(),
		normStatus,
		clearingTime.Format(time.RFC3339Nano),
		accountAmountMinor,
		normCur,
		normDesc,
	)

	hash := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(hash[:])
}

// SettlementDecision encodes the explicit fail-closed outcome for pending settlement
// and cancellation candidate selection.
type SettlementDecision int

const (
	SettlementDecisionNone         SettlementDecision = iota // No compatible pending candidates exist
	SettlementDecisionAutoSettle                             // Unambiguous single pending candidate eligible for auto-link
	SettlementDecisionManualReview                           // Ambiguous or competing candidates; requires explicit user review
)

// PendingMatchCandidate represents a non-contradictory pending transaction candidate evaluated
// by SelectPendingSettlementCandidate / SelectPendingCancellationCandidate.
type PendingMatchCandidate struct {
	ID                   uuid.UUID
	AmountMinor          int64
	IsExactAmount        bool
	Confidence           MerchantMatchClassification
	CardAmbiguous        bool
	AutoSettleIneligible bool
}

// SelectPendingSettlementCandidate applies an exhaustive, fail-closed decision matrix over
// all non-contradictory pending candidates for an incoming posted transaction.
//
// Invariants:
//   - 0 candidates -> SettlementDecisionNone
//   - >1 candidates of ANY confidence combination (including 1 exact + 1 probable, 1 exact + 1 ambiguous,
//     multiple exact, multiple probable, etc.) -> ALWAYS SettlementDecisionManualReview (nil ID).
//     No fall-through from a higher confidence bucket to a lower confidence bucket is possible.
//   - 1 candidate with CardAmbiguous or AutoSettleIneligible -> SettlementDecisionManualReview.
//   - 1 candidate with Confidence >= MerchantNormalizedMatch -> SettlementDecisionAutoSettle.
//   - 1 candidate with Confidence == MerchantProbableMatch && IsExactAmount -> SettlementDecisionAutoSettle.
//   - 1 candidate with Confidence == MerchantProbableMatch && !IsExactAmount -> SettlementDecisionManualReview.
//   - 1 candidate with Confidence == MerchantAmbiguous -> SettlementDecisionManualReview.
func SelectPendingSettlementCandidate(candidates []PendingMatchCandidate) (SettlementDecision, *uuid.UUID) {
	if len(candidates) == 0 {
		return SettlementDecisionNone, nil
	}
	if len(candidates) > 1 {
		return SettlementDecisionManualReview, nil
	}
	cand := candidates[0]
	if cand.CardAmbiguous || cand.AutoSettleIneligible {
		return SettlementDecisionManualReview, nil
	}
	if cand.Confidence >= MerchantNormalizedMatch {
		id := cand.ID
		return SettlementDecisionAutoSettle, &id
	}
	if cand.Confidence == MerchantProbableMatch && cand.IsExactAmount {
		id := cand.ID
		return SettlementDecisionAutoSettle, &id
	}
	return SettlementDecisionManualReview, nil
}

// SelectPendingCancellationCandidate applies the same fail-closed decision matrix when matching
// an incoming cancelled statement row against open pending authorization holds.
func SelectPendingCancellationCandidate(candidates []PendingMatchCandidate) (SettlementDecision, *uuid.UUID) {
	return SelectPendingSettlementCandidate(candidates)
}

// accountHasMultipleCards reports whether the account has >= 2 active cards (by card identity,
// even if two cards share identical last-4 digits) OR >= 2 distinct non-null card masks across
// registered cards, existing bank transactions, or staged rows in the current batch.
// Fails closed by propagating any database query error.
func accountHasMultipleCards(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID uuid.UUID,
	batchRows []StagedRowDTO,
) (bool, error) {
	// 1. Check active card count by card identity first (handles duplicate last-4 digits across distinct cards)
	var activeCardCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM public.cards
		WHERE family_id = $1 AND account_id = $2 AND status <> 'CLOSED'
	`, familyID, accountID).Scan(&activeCardCount); err != nil {
		return false, fmt.Errorf("failed to count active cards for account %s: %w", accountID, err)
	}
	if activeCardCount >= 2 {
		return true, nil
	}

	// 2. Check distinct normalized 4-digit card masks across current batch, active cards, and account transactions
	masks := make(map[string]struct{})
	for _, r := range batchRows {
		if m4 := normalizeCardMaskLast4(r.CardMask); m4 != "" {
			masks[m4] = struct{}{}
		}
	}
	if len(masks) >= 2 {
		return true, nil
	}

	rows, err := tx.Query(ctx, `
		SELECT DISTINCT mask4 FROM (
			SELECT RIGHT(REGEXP_REPLACE(masked_pan, '[^0-9]', '', 'g'), 4) AS mask4
			FROM public.cards
			WHERE family_id = $1 AND account_id = $2 AND status <> 'CLOSED'
			UNION
			SELECT RIGHT(REGEXP_REPLACE(COALESCE(bt.card_mask, c.masked_pan), '[^0-9]', '', 'g'), 4) AS mask4
			FROM public.bank_transactions bt
			LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.id = bt.card_id
			WHERE bt.family_id = $1 AND bt.account_id = $2
			  AND COALESCE(bt.card_mask, c.masked_pan) IS NOT NULL
		) m
		WHERE length(mask4) = 4
	`, familyID, accountID)
	if err != nil {
		return false, fmt.Errorf("failed to inspect card masks for account %s: %w", accountID, err)
	}
	defer rows.Close()

	for rows.Next() {
		var m4 string
		if err := rows.Scan(&m4); err != nil {
			return false, fmt.Errorf("failed to scan card mask for account %s: %w", accountID, err)
		}
		if len(m4) == 4 {
			masks[m4] = struct{}{}
			if len(masks) >= 2 {
				return true, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("error iterating card masks for account %s: %w", accountID, err)
	}
	return len(masks) >= 2, nil
}

type fingerprintMatchRow struct {
	id                 uuid.UUID
	externalID         *string
	bookingStatus      string
	accountAmountMinor int64
	rawDescription     string
	transactionTime    time.Time
	matchedCanonical   bool
	matchedManualAlias bool
}

// externalIDsConflict reports whether two optional external IDs are both non-empty and unequal.
// Two bank transactions with distinct non-empty bank external_ids cannot represent the same
// bank operation and must never be silently deduplicated solely by fingerprint.
func externalIDsConflict(a, b *string) bool {
	if a == nil || b == nil {
		return false
	}
	sa := strings.TrimSpace(*a)
	sb := strings.TrimSpace(*b)
	return sa != "" && sb != "" && sa != sb
}

// filterConflictingExternalIDs removes existing fingerprint matches whose non-empty external_id
// conflicts with incomingExternalID, as well as any transaction IDs already claimed.
func filterConflictingExternalIDs(matches []fingerprintMatchRow, incomingExternalID *string, claimed map[uuid.UUID]bool) []fingerprintMatchRow {
	var out []fingerprintMatchRow
	for _, m := range matches {
		if claimed != nil && claimed[m.id] {
			continue
		}
		if externalIDsConflict(incomingExternalID, m.externalID) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// queryFingerprintMatches returns every distinct existing bank_transaction in (familyID, accountID)
// that validly matches the incoming staged transaction's fingerprint under lifecycle-aware alias rules.
// A single bank_transaction is guaranteed to appear at most once even if both canonical and alias match.
func queryFingerprintMatches(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID uuid.UUID,
	fp string,
	incomingStatus string,
	legacyPendingFp string,
	incomingAmountMinor int64,
) ([]fingerprintMatchRow, error) {
	var rows pgx.Rows
	var err error

	if incomingStatus == "pending" {
		rows, err = tx.Query(ctx, `
			SELECT bt.id, bt.external_id, bt.booking_status, bt.account_amount_minor, bt.raw_description, bt.transaction_time,
			       (bt.fingerprint_hash = $3) AS matched_canonical,
			       EXISTS (
			           SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa_m
			           WHERE fa_m.family_id = bt.family_id
			             AND fa_m.account_id = bt.account_id
			             AND fa_m.bank_transaction_id = bt.id
			             AND fa_m.fingerprint_hash = $3
			             AND fa_m.alias_type = 'manual_alias'
			       ) AS matched_manual_alias
			FROM public.bank_transactions bt
			WHERE bt.family_id = $1 AND bt.account_id = $2
			  AND (
			    bt.fingerprint_hash = $3
			    OR EXISTS (
			        SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa
			        WHERE fa.family_id = bt.family_id
			          AND fa.account_id = bt.account_id
			          AND fa.bank_transaction_id = bt.id
			          AND fa.fingerprint_hash = $3
			          AND fa.alias_type IN ('initial_pending', 'manual_alias')
			    )
			  )
			ORDER BY bt.transaction_time ASC, bt.fingerprint_sequence ASC, bt.id ASC
		`, familyID, accountID, fp)
	} else {
		// incomingStatus == "posted"
		// Match canonical posted fingerprint, lifecycle-valid posted/settled aliases,
		// posted-only manual_alias (a manual_alias on a pending tx must NEVER suppress
		// incoming posted settlement), OR strict pre-000017 legacy fallback ONLY when bt
		// is posted, exact amount matches, AND no settled_posted alias exists on bt.
		rows, err = tx.Query(ctx, `
			SELECT bt.id, bt.external_id, bt.booking_status, bt.account_amount_minor, bt.raw_description, bt.transaction_time,
			       (bt.fingerprint_hash = $3) AS matched_canonical,
			       EXISTS (
			           SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa_m
			           WHERE fa_m.family_id = bt.family_id
			             AND fa_m.account_id = bt.account_id
			             AND fa_m.bank_transaction_id = bt.id
			             AND fa_m.fingerprint_hash = $3
			             AND fa_m.alias_type = 'manual_alias'
			             AND bt.booking_status = 'posted'
			       ) AS matched_manual_alias
			FROM public.bank_transactions bt
			WHERE bt.family_id = $1 AND bt.account_id = $2
			  AND (
			    bt.fingerprint_hash = $3
			    OR EXISTS (
			        SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa
			        WHERE fa.family_id = bt.family_id
			          AND fa.account_id = bt.account_id
			          AND fa.bank_transaction_id = bt.id
			          AND fa.fingerprint_hash = $3
			          AND (
			              fa.alias_type IN ('initial_posted', 'settled_posted')
			              OR (fa.alias_type = 'manual_alias' AND bt.booking_status = 'posted')
			          )
			    )
			    OR (
			        $4 != ''
			        AND bt.booking_status = 'posted'
			        AND bt.account_amount_minor = $5
			        AND bt.fingerprint_hash = $4
			        AND NOT EXISTS (
			            SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa_s
			            WHERE fa_s.family_id = bt.family_id
			              AND fa_s.account_id = bt.account_id
			              AND fa_s.bank_transaction_id = bt.id
			              AND fa_s.alias_type = 'settled_posted'
			        )
			    )
			  )
			ORDER BY bt.transaction_time ASC, bt.fingerprint_sequence ASC, bt.id ASC
		`, familyID, accountID, fp, legacyPendingFp, incomingAmountMinor)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query fingerprint matches: %w", err)
	}
	defer rows.Close()

	var result []fingerprintMatchRow
	for rows.Next() {
		var m fingerprintMatchRow
		if err := rows.Scan(
			&m.id,
			&m.externalID,
			&m.bookingStatus,
			&m.accountAmountMinor,
			&m.rawDescription,
			&m.transactionTime,
			&m.matchedCanonical,
			&m.matchedManualAlias,
		); err != nil {
			return nil, fmt.Errorf("failed to scan fingerprint match row: %w", err)
		}
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating fingerprint match rows: %w", err)
	}
	return result, nil
}

// isHomogeneousMultiplicity reports whether multiple matched transactions are strictly identical
// multiplicity siblings (same status, amount, canonical description, transaction time, and canonical/alias origin)
// with no manual alias collision. Heterogeneous collisions (e.g., canonical fingerprint colliding with another
// transaction's settled_posted or manual alias) return false and must fail closed into manual review.
func isHomogeneousMultiplicity(matches []fingerprintMatchRow) bool {
	if len(matches) <= 1 {
		return true
	}
	base := matches[0]
	baseDesc := CanonicalizeDescription(base.rawDescription)
	if base.matchedManualAlias {
		return false
	}
	for _, m := range matches[1:] {
		if m.matchedManualAlias {
			return false
		}
		if m.bookingStatus != base.bookingStatus ||
			m.accountAmountMinor != base.accountAmountMinor ||
			CanonicalizeDescription(m.rawDescription) != baseDesc ||
			!m.transactionTime.UTC().Equal(base.transactionTime.UTC()) ||
			m.matchedCanonical != base.matchedCanonical {
			return false
		}
	}
	return true
}

// externalIDExistingTx holds the full four-dimensional identity of an existing bank_transaction
// matched by provider external_id:
//   - Provider identity:  external_id
//   - Financial identity: account_amount_minor, account_currency, amount_minor, currency
//   - Content identity:   fingerprint_hash (plus verified lifecycle-appropriate fingerprint aliases)
//   - Lifecycle identity: booking_status
//
// Provider identity alone MUST NEVER silently erase a financially distinct or conflicting operation.
type externalIDExistingTx struct {
	id                 uuid.UUID
	bookingStatus      string
	accountAmountMinor int64
	accountCurrency    string
	amountMinor        int64
	currency           string
	fingerprintHash    string
	hasVerifiedAlias   bool
	hasSettledAlias    bool
}

// lookupExternalIDExistingTx retrieves the complete financial, content, and lifecycle identity
// for an existing bank_transaction matching (familyID, accountID, extID).
func lookupExternalIDExistingTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID uuid.UUID,
	extID, incomingFp, incomingStatus string,
) (*externalIDExistingTx, error) {
	var ex externalIDExistingTx
	err := tx.QueryRow(ctx, `
		SELECT bt.id, bt.booking_status,
		       bt.account_amount_minor, bt.account_currency,
		       bt.amount_minor, bt.currency,
		       bt.fingerprint_hash,
		       EXISTS (
		           SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa
		           WHERE fa.family_id = bt.family_id
		             AND fa.account_id = bt.account_id
		             AND fa.bank_transaction_id = bt.id
		             AND fa.fingerprint_hash = $4
		             AND (
		                 ($5 = 'posted' AND fa.alias_type IN ('initial_posted', 'settled_posted'))
		                 OR ($5 = 'pending' AND fa.alias_type = 'initial_pending')
		             )
		       ) AS has_verified_alias,
		       EXISTS (
		           SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa_s
		           WHERE fa_s.family_id = bt.family_id
		             AND fa_s.account_id = bt.account_id
		             AND fa_s.bank_transaction_id = bt.id
		             AND fa_s.alias_type = 'settled_posted'
		       ) AS has_settled_alias
		FROM public.bank_transactions bt
		WHERE bt.family_id = $1 AND bt.account_id = $2 AND bt.external_id = $3
		LIMIT 1
	`, familyID, accountID, extID, incomingFp, incomingStatus).Scan(
		&ex.id, &ex.bookingStatus,
		&ex.accountAmountMinor, &ex.accountCurrency,
		&ex.amountMinor, &ex.currency,
		&ex.fingerprintHash, &ex.hasVerifiedAlias, &ex.hasSettledAlias,
	)
	if err != nil {
		return nil, err
	}
	return &ex, nil
}

// sameFinancialIdentity reports whether existing and incoming carry identical account & operation
// amounts and currencies (case-insensitive currency comparison).
func (ex *externalIDExistingTx) sameFinancialIdentity(accountAmountMinor int64, accountCurrency string, amountMinor int64, currency string) bool {
	return ex.accountAmountMinor == accountAmountMinor &&
		strings.EqualFold(strings.TrimSpace(ex.accountCurrency), strings.TrimSpace(accountCurrency)) &&
		ex.amountMinor == amountMinor &&
		strings.EqualFold(strings.TrimSpace(ex.currency), strings.TrimSpace(currency))
}

// sameCurrenciesAndSign reports whether currencies match and amounts do not flip debit/credit sign.
func (ex *externalIDExistingTx) sameCurrenciesAndSign(accountAmountMinor int64, accountCurrency string, currency string) bool {
	if !strings.EqualFold(strings.TrimSpace(ex.accountCurrency), strings.TrimSpace(accountCurrency)) {
		return false
	}
	if strings.TrimSpace(ex.currency) != "" && strings.TrimSpace(currency) != "" &&
		!strings.EqualFold(strings.TrimSpace(ex.currency), strings.TrimSpace(currency)) {
		return false
	}
	if (ex.accountAmountMinor < 0 && accountAmountMinor > 0) || (ex.accountAmountMinor > 0 && accountAmountMinor < 0) {
		return false
	}
	return true
}

// isVerifiedPostedDuplicate reports whether an incoming posted row is an exact, semantically
// justified duplicate of an existing posted bank_transaction (matching financial identity AND
// content identity via canonical fingerprint, verified posted alias, or pre-000017 legacy fallback).
func (ex *externalIDExistingTx) isVerifiedPostedDuplicate(
	accountAmountMinor int64, accountCurrency string,
	amountMinor int64, currency string,
	incomingFp, legacyPendingFp string,
) bool {
	if ex.bookingStatus != "posted" {
		return false
	}
	if !ex.sameFinancialIdentity(accountAmountMinor, accountCurrency, amountMinor, currency) {
		return false
	}
	if ex.fingerprintHash == incomingFp || ex.hasVerifiedAlias {
		return true
	}
	if legacyPendingFp != "" && !ex.hasSettledAlias && ex.fingerprintHash == legacyPendingFp {
		return true
	}
	return false
}

// isVerifiedPendingReimportOfPosted reports whether an incoming pending row is a verified
// re-import of the original authorization hold for an already-settled posted transaction.
func (ex *externalIDExistingTx) isVerifiedPendingReimportOfPosted(
	accountAmountMinor int64, accountCurrency string,
	amountMinor int64, currency string,
	incomingFp string,
) bool {
	if ex.bookingStatus != "posted" {
		return false
	}
	if !ex.sameCurrenciesAndSign(accountAmountMinor, accountCurrency, currency) {
		return false
	}
	// Exact original pending fingerprint (canonical on settled tx or initial_pending alias)
	// safely handles settlement FX/tip amount adjustments without dropping unrelated rows.
	if ex.fingerprintHash == incomingFp || ex.hasVerifiedAlias {
		return true
	}
	return false
}

// MatchStagedRows evaluates staged rows against existing committed transactions in the database.
// Implements:
// 1. Exact Source External ID deduplication & settlement/cancellation candidate matching.
// 2. Lifecycle-aware multiplicity-based fingerprint & alias deduplication with fail-closed collision handling.
// 3. Pending-to-posted settlement matching using conservative merchant classification, card mask, currency & date bounds.
// 4. Pending authorization cancellation and release for cancelled statement operations.
// 5. Fuzzy candidate detection for potential duplicates.
func MatchStagedRows(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID, batchID uuid.UUID,
	rows []StagedRowDTO,
) ([]StagedBankTransaction, error) {
	staged := make([]StagedBankTransaction, len(rows))
	rowFingerprints := make([]string, len(rows))
	for i, r := range rows {
		rowFingerprints[i] = ComputeImportFingerprint(
			accountID,
			r.BookingStatus,
			r.SettledTime,
			r.TransactionTime,
			r.AccountAmountMinor,
			r.AccountCurrency,
			r.RawDescription,
		)
	}

	claimedExistingIDs := make(map[uuid.UUID]bool)
	seenBatchExternalIDs := make(map[string]bool)
	multiCardAccount, err := accountHasMultipleCards(ctx, tx, familyID, accountID, rows)
	if err != nil {
		return nil, fmt.Errorf("failed to determine multi-card status: %w", err)
	}

	for i, r := range rows {
		fp := rowFingerprints[i]

		st := StagedBankTransaction{
			ID:                 uuid.New(),
			FamilyID:           familyID,
			BatchID:            batchID,
			AccountID:          accountID,
			SourceExternalID:   r.SourceExternalID,
			CardMask:           r.CardMask,
			RowIndex:           r.RowIndex,
			TransactionTime:    r.TransactionTime,
			SettledTime:        r.SettledTime,
			AmountMinor:        r.AmountMinor,
			Currency:           strings.ToUpper(strings.TrimSpace(r.Currency)),
			AccountAmountMinor: r.AccountAmountMinor,
			AccountCurrency:    strings.ToUpper(strings.TrimSpace(r.AccountCurrency)),
			OperationType:      r.OperationType,
			BookingStatus:      strings.ToLower(strings.TrimSpace(r.BookingStatus)),
			RawDescription:     r.RawDescription,
			MerchantName:       r.MerchantName,
			MCC:                r.MCC,
			BankCategory:       r.BankCategory,
			ImportFingerprint:  fp,
			DuplicateStatus:    DuplicateStatusNew,
			ResolutionAction:   ResolutionActionCommit,
		}

		// 1. Priority 1: Match by Source External ID (enforcing provider + financial + content + lifecycle identity)
		if r.SourceExternalID != nil && strings.TrimSpace(*r.SourceExternalID) != "" {
			extID := strings.TrimSpace(*r.SourceExternalID)
			ex, err := lookupExternalIDExistingTx(ctx, tx, familyID, accountID, extID, fp, st.BookingStatus)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, fmt.Errorf("failed to query external_id match for row %d: %w", r.RowIndex, err)
			}
			if err == nil {
				seenBatchExternalIDs[extID] = true
				existingID := ex.id
				switch ex.bookingStatus {
				case "posted":
					switch st.BookingStatus {
					case "posted":
						legacyPendingFp := ComputeImportFingerprint(
							accountID, "pending", nil, st.TransactionTime,
							st.AccountAmountMinor, st.AccountCurrency, st.RawDescription,
						)
						if ex.isVerifiedPostedDuplicate(
							st.AccountAmountMinor, st.AccountCurrency,
							st.AmountMinor, st.Currency,
							fp, legacyPendingFp,
						) {
							claimedExistingIDs[existingID] = true
							st.DuplicateStatus = DuplicateStatusConfirmed
							st.ResolutionAction = ResolutionActionSkipDuplicate
							st.MatchedExistingTxID = &existingID
							staged[i] = st
							continue
						}
						// Financially or content-distinct posted row colliding on external_id -> manual review (fail closed).
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					case "pending":
						if ex.isVerifiedPendingReimportOfPosted(
							st.AccountAmountMinor, st.AccountCurrency,
							st.AmountMinor, st.Currency,
							fp,
						) {
							claimedExistingIDs[existingID] = true
							st.DuplicateStatus = DuplicateStatusConfirmed
							st.ResolutionAction = ResolutionActionSkipDuplicate
							st.MatchedExistingTxID = &existingID
							staged[i] = st
							continue
						}
						// Pending row with unverified fingerprint/currency against posted external_id -> manual review.
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					case "cancelled":
						// Conflicting lifecycle: bank reports cancelled for an already-posted external_id -> manual review.
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					}
				case "pending":
					if st.BookingStatus == "posted" {
						// Never permit two incoming rows in the same batch to claim the same pending settlement target,
						// and reject currency/sign mismatches into manual review.
						if claimedExistingIDs[existingID] || !ex.sameCurrenciesAndSign(st.AccountAmountMinor, st.AccountCurrency, st.Currency) {
							st.DuplicateStatus = DuplicateStatusPotential
							st.ResolutionAction = ResolutionActionPending
							st.MatchedExistingTxID = nil
							staged[i] = st
							continue
						}
						st.DuplicateStatus = DuplicateStatusSettlementUpdate
						st.ResolutionAction = ResolutionActionApplySettlement
						st.MatchedExistingTxID = &existingID
						claimedExistingIDs[existingID] = true
						staged[i] = st
						continue
					} else if st.BookingStatus == "cancelled" {
						if claimedExistingIDs[existingID] || !ex.sameCurrenciesAndSign(st.AccountAmountMinor, st.AccountCurrency, st.Currency) {
							st.DuplicateStatus = DuplicateStatusPotential
							st.ResolutionAction = ResolutionActionPending
							st.MatchedExistingTxID = nil
							staged[i] = st
							continue
						}
						st.DuplicateStatus = DuplicateStatusCancellationUpdate
						st.ResolutionAction = ResolutionActionReleasePending
						st.MatchedExistingTxID = &existingID
						claimedExistingIDs[existingID] = true
						staged[i] = st
						continue
					} else if st.BookingStatus == "pending" {
						// Pending-to-pending with matching external_id:
						// - Unclaimed + identical financial identity + identical fingerprint -> confirmed duplicate hold re-import.
						// - Changed fingerprint/amount/currency or already claimed -> manual review (fail closed).
						if !claimedExistingIDs[existingID] &&
							ex.sameFinancialIdentity(st.AccountAmountMinor, st.AccountCurrency, st.AmountMinor, st.Currency) &&
							ex.fingerprintHash == fp {
							claimedExistingIDs[existingID] = true
							st.DuplicateStatus = DuplicateStatusConfirmed
							st.ResolutionAction = ResolutionActionSkipDuplicate
							st.MatchedExistingTxID = &existingID
							staged[i] = st
							continue
						}
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					}
				case "cancelled":
					// Only auto-skip when the incoming row is also cancelled with matching financial identity.
					// An incoming posted or pending row (or financially distinct cancelled row) sharing an
					// external_id with an already-cancelled transaction must fail closed into manual review.
					if st.BookingStatus == "cancelled" &&
						ex.sameFinancialIdentity(st.AccountAmountMinor, st.AccountCurrency, st.AmountMinor, st.Currency) {
						claimedExistingIDs[existingID] = true
						st.DuplicateStatus = DuplicateStatusConfirmed
						st.ResolutionAction = ResolutionActionSkipCancelled
						st.MatchedExistingTxID = &existingID
						staged[i] = st
						continue
					}
					st.DuplicateStatus = DuplicateStatusPotential
					st.ResolutionAction = ResolutionActionPending
					st.MatchedExistingTxID = nil
					staged[i] = st
					continue
				}
			} else {
				// No existing bank_transaction for extID yet: guard against duplicate/conflicting
				// incoming rows sharing the same brand-new external_id within this batch (e.g.
				// pending + posted or divergent posted rows with the same external_id).
				if seenBatchExternalIDs[extID] {
					st.DuplicateStatus = DuplicateStatusPotential
					st.ResolutionAction = ResolutionActionPending
					st.MatchedExistingTxID = nil
					staged[i] = st
					continue
				}
				seenBatchExternalIDs[extID] = true
			}
		}

		// 2. Cancellation Lifecycle Handling for Cancelled Rows
		if st.BookingStatus == "cancelled" {
			// Search for active pending hold to release
			cRows, err := tx.Query(ctx, `
				SELECT bt.id, bt.transaction_time, bt.account_amount_minor, bt.currency, bt.raw_description, bt.merchant_name, bt.mcc,
				       COALESCE(bt.card_mask, c.masked_pan) AS effective_card_mask
				FROM public.bank_transactions bt
				LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.id = bt.card_id
				WHERE bt.family_id = $1
				  AND bt.account_id = $2
				  AND bt.booking_status = 'pending'
				  AND bt.account_currency = $3
				  AND bt.transaction_time BETWEEN ($4::TIMESTAMPTZ - INTERVAL '14 days') AND ($4::TIMESTAMPTZ + INTERVAL '2 days')
				ORDER BY ABS(EXTRACT(EPOCH FROM (bt.transaction_time - $4::TIMESTAMPTZ))) ASC
			`, familyID, accountID, st.AccountCurrency, st.TransactionTime.UTC())
			if err != nil {
				return nil, fmt.Errorf("failed to query pending cancellation candidates for row %d: %w", r.RowIndex, err)
			}

			stCard4 := normalizeCardMaskLast4(st.CardMask)
			var cancelCandidates []PendingMatchCandidate
			for cRows.Next() {
				var cid uuid.UUID
				var cTime time.Time
				var cAmount int64
				var cCurrency string
				var cRawDesc string
				var cMerchant *string
				var cMCC *int
				var cCardMask *string
				if err := cRows.Scan(&cid, &cTime, &cAmount, &cCurrency, &cRawDesc, &cMerchant, &cMCC, &cCardMask); err != nil {
					cRows.Close()
					return nil, fmt.Errorf("failed to scan pending cancellation candidate for row %d: %w", r.RowIndex, err)
				}
				if claimedExistingIDs[cid] {
					continue
				}
				// Direction check
				if (st.AccountAmountMinor < 0 && cAmount > 0) || (st.AccountAmountMinor > 0 && cAmount < 0) {
					continue
				}
				// Original operation currency check
				if st.Currency != "" && cCurrency != "" && strings.ToUpper(st.Currency) != strings.ToUpper(cCurrency) {
					continue
				}
				// Card mask check: different card masks never match; missing card mask on one side
				// of a multi-card account forces manual review instead of unrestricted wildcarding.
				candCard4 := normalizeCardMaskLast4(cCardMask)
				if stCard4 != "" && candCard4 != "" && stCard4 != candCard4 {
					continue
				}
				cardAmbiguous := multiCardAccount && ((stCard4 == "") != (candCard4 == ""))

				ev := EvaluateMerchantMatch(st.MerchantName, st.RawDescription, cMerchant, cRawDesc)
				if ev.Classification == MerchantContradictory {
					continue
				}
				cancelCandidates = append(cancelCandidates, PendingMatchCandidate{
					ID:                   cid,
					AmountMinor:          cAmount,
					IsExactAmount:        (cAmount == st.AccountAmountMinor),
					Confidence:           ev.Classification,
					CardAmbiguous:        cardAmbiguous,
					AutoSettleIneligible: !ev.AutoSettleEligible,
				})
			}
			if err := cRows.Err(); err != nil {
				cRows.Close()
				return nil, fmt.Errorf("error iterating pending cancellation candidates for row %d: %w", r.RowIndex, err)
			}
			cRows.Close()

			decision, matchedID := SelectPendingCancellationCandidate(cancelCandidates)
			switch decision {
			case SettlementDecisionAutoSettle:
				claimedExistingIDs[*matchedID] = true
				st.DuplicateStatus = DuplicateStatusCancellationUpdate
				st.ResolutionAction = ResolutionActionReleasePending
				st.MatchedExistingTxID = matchedID
				staged[i] = st
				continue
			case SettlementDecisionManualReview:
				st.DuplicateStatus = DuplicateStatusPotential
				st.ResolutionAction = ResolutionActionPending
				st.MatchedExistingTxID = nil
				staged[i] = st
				continue
			}

			// Standalone cancelled operation without pending hold: skip
			st.DuplicateStatus = DuplicateStatusNew
			st.ResolutionAction = ResolutionActionSkipCancelled
			staged[i] = st
			continue
		}

		// 3. Priority 2: Lifecycle-aware Multiplicity-based Fingerprint & Alias Matching
		var legacyPendingFp string
		if st.BookingStatus == "posted" {
			legacyPendingFp = ComputeImportFingerprint(
				accountID,
				"pending",
				nil,
				st.TransactionTime,
				st.AccountAmountMinor,
				st.AccountCurrency,
				st.RawDescription,
			)
		}

		allMatchedTxs, err := queryFingerprintMatches(
			ctx, tx, familyID, accountID, fp, st.BookingStatus, legacyPendingFp, st.AccountAmountMinor,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to query fingerprint multiplicity: %w", err)
		}

		// Exclude already-claimed transactions and any existing transaction whose non-empty external_id
		// conflicts with this incoming row's non-empty source_external_id.
		matchedTxs := filterConflictingExternalIDs(allMatchedTxs, st.SourceExternalID, claimedExistingIDs)

		if len(matchedTxs) > 0 {
			if len(matchedTxs) == 1 {
				// Manual aliases NEVER silently suppress an incoming transaction without explicit review.
				if matchedTxs[0].matchedManualAlias {
					st.DuplicateStatus = DuplicateStatusPotential
					st.ResolutionAction = ResolutionActionPending
					st.MatchedExistingTxID = nil
					staged[i] = st
					continue
				}
				// Unambiguous single existing transaction match
				matchedID := matchedTxs[0].id
				claimedExistingIDs[matchedID] = true
				st.DuplicateStatus = DuplicateStatusConfirmed
				st.ResolutionAction = ResolutionActionSkipDuplicate
				st.MatchedExistingTxID = &matchedID
				staged[i] = st
				continue
			}

			// Count remaining non-cancelled rows in this batch from index i onward that share fp
			// and do not conflict with matchedTxs' external_id identity.
			remainingCompatibleInBatch := 0
			for j := i; j < len(rows); j++ {
				if rowFingerprints[j] == fp && !externalIDsConflict(rows[j].SourceExternalID, st.SourceExternalID) {
					remainingCompatibleInBatch++
				}
			}

			// Multiple existing transactions share this fingerprint.
			// Only auto-deduplicate when they are homogeneous multiplicity siblings AND the batch accounts
			// for all remaining unclaimed copies (no arbitrary selection among distinct or colliding transactions).
			if isHomogeneousMultiplicity(matchedTxs) && remainingCompatibleInBatch >= len(matchedTxs) {
				matchedID := matchedTxs[0].id
				claimedExistingIDs[matchedID] = true
				st.DuplicateStatus = DuplicateStatusConfirmed
				st.ResolutionAction = ResolutionActionSkipDuplicate
				st.MatchedExistingTxID = &matchedID
				staged[i] = st
				continue
			}

			// Ambiguous collision (canonical-vs-alias collision, manual alias collision, heterogeneous metadata,
			// or fewer incoming rows than existing distinct matches) -> fail closed into manual review!
			st.DuplicateStatus = DuplicateStatusPotential
			st.ResolutionAction = ResolutionActionPending
			st.MatchedExistingTxID = nil
			staged[i] = st
			continue
		}

		// 4. Priority 3: Pending Authorization Settlement Matching
		// If staged row is 'posted', look for an active 'pending' hold on this account
		if st.BookingStatus == "posted" {
			clearingTime := st.TransactionTime.UTC()
			if st.SettledTime != nil && !st.SettledTime.IsZero() {
				clearingTime = st.SettledTime.UTC()
			}

			pRows, err := tx.Query(ctx, `
				SELECT bt.id, bt.transaction_time, bt.account_amount_minor, bt.currency, bt.raw_description, bt.merchant_name, bt.mcc, bt.external_id,
				       COALESCE(bt.card_mask, c.masked_pan) AS effective_card_mask
				FROM public.bank_transactions bt
				LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.id = bt.card_id
				WHERE bt.family_id = $1
				  AND bt.account_id = $2
				  AND bt.booking_status = 'pending'
				  AND bt.account_currency = $3
				  AND bt.transaction_time BETWEEN ($4::TIMESTAMPTZ - INTERVAL '14 days') AND ($4::TIMESTAMPTZ + INTERVAL '2 days')
				ORDER BY ABS(EXTRACT(EPOCH FROM (bt.transaction_time - $4::TIMESTAMPTZ))) ASC
			`, familyID, accountID, st.AccountCurrency, clearingTime)
			if err != nil {
				return nil, fmt.Errorf("failed to query pending settlement candidates for row %d: %w", r.RowIndex, err)
			}

			stCard4 := normalizeCardMaskLast4(st.CardMask)
			var candidates []PendingMatchCandidate
			for pRows.Next() {
				var cid uuid.UUID
				var cTime time.Time
				var cAmount int64
				var cCurrency string
				var cRawDesc string
				var cMerchant *string
				var cMCC *int
				var cExtID *string
				var cCardMask *string
				if err := pRows.Scan(&cid, &cTime, &cAmount, &cCurrency, &cRawDesc, &cMerchant, &cMCC, &cExtID, &cCardMask); err != nil {
					pRows.Close()
					return nil, fmt.Errorf("failed to scan pending settlement candidate for row %d: %w", r.RowIndex, err)
				}
				if claimedExistingIDs[cid] {
					continue
				}
				// Conflicting non-empty external_id cannot settle an unrelated pending authorization
				if externalIDsConflict(st.SourceExternalID, cExtID) {
					continue
				}
				// Direction check: cannot flip credit/debit
				if (st.AccountAmountMinor < 0 && cAmount > 0) || (st.AccountAmountMinor > 0 && cAmount < 0) {
					continue
				}
				// Operation currency check: different transaction currencies cannot auto-settle
				if st.Currency != "" && cCurrency != "" && strings.ToUpper(st.Currency) != strings.ToUpper(cCurrency) {
					continue
				}
				// Card mask check: different card masks never auto-settle; missing card mask on one side
				// of a multi-card account forces manual review instead of unrestricted wildcarding.
				candCard4 := normalizeCardMaskLast4(cCardMask)
				if stCard4 != "" && candCard4 != "" && stCard4 != candCard4 {
					continue
				}
				cardAmbiguous := multiCardAccount && ((stCard4 == "") != (candCard4 == ""))

				// Conservative merchant identity & eligibility evaluation
				ev := EvaluateMerchantMatch(st.MerchantName, st.RawDescription, cMerchant, cRawDesc)
				if ev.Classification == MerchantContradictory {
					continue
				}
				candidates = append(candidates, PendingMatchCandidate{
					ID:                   cid,
					AmountMinor:          cAmount,
					IsExactAmount:        (cAmount == st.AccountAmountMinor),
					Confidence:           ev.Classification,
					CardAmbiguous:        cardAmbiguous,
					AutoSettleIneligible: !ev.AutoSettleEligible,
				})
			}
			if err := pRows.Err(); err != nil {
				pRows.Close()
				return nil, fmt.Errorf("error iterating pending settlement candidates for row %d: %w", r.RowIndex, err)
			}
			pRows.Close()

			decision, matchedID := SelectPendingSettlementCandidate(candidates)
			switch decision {
			case SettlementDecisionAutoSettle:
				claimedExistingIDs[*matchedID] = true
				st.DuplicateStatus = DuplicateStatusSettlementUpdate
				st.ResolutionAction = ResolutionActionApplySettlement
				st.MatchedExistingTxID = matchedID
				staged[i] = st
				continue
			case SettlementDecisionManualReview:
				st.DuplicateStatus = DuplicateStatusPotential
				st.ResolutionAction = ResolutionActionPending
				st.MatchedExistingTxID = nil
				staged[i] = st
				continue
			}
		}

		// 5. Priority 4: Fuzzy Candidate Match (Similar amount and date window +/- 3 days, different description)
		clearingTime := st.TransactionTime.UTC()
		if st.SettledTime != nil && !st.SettledTime.IsZero() {
			clearingTime = st.SettledTime.UTC()
		}

		fRows, err := tx.Query(ctx, `
			SELECT id, external_id FROM public.bank_transactions
			WHERE family_id = $1
			  AND account_id = $2
			  AND booking_status = 'posted'
			  AND account_amount_minor = $3
			  AND transaction_time BETWEEN ($4::TIMESTAMPTZ - INTERVAL '3 days') AND ($4::TIMESTAMPTZ + INTERVAL '3 days')
			  AND raw_description != $5
			ORDER BY ABS(EXTRACT(EPOCH FROM (transaction_time - $4::TIMESTAMPTZ))) ASC
		`, familyID, accountID, st.AccountAmountMinor, clearingTime, st.RawDescription)
		if err != nil {
			return nil, fmt.Errorf("failed to query fuzzy duplicate candidates for row %d: %w", r.RowIndex, err)
		}
		for fRows.Next() {
			var candidateID uuid.UUID
			var candExtID *string
			if err := fRows.Scan(&candidateID, &candExtID); err != nil {
				fRows.Close()
				return nil, fmt.Errorf("failed to scan fuzzy duplicate candidate for row %d: %w", r.RowIndex, err)
			}
			if externalIDsConflict(st.SourceExternalID, candExtID) {
				continue
			}
			if !claimedExistingIDs[candidateID] {
				claimedExistingIDs[candidateID] = true
				st.DuplicateStatus = DuplicateStatusPotential
				st.ResolutionAction = ResolutionActionPending // Requires explicit user resolution!
				st.MatchedExistingTxID = &candidateID
				break
			}
		}
		if err := fRows.Err(); err != nil {
			fRows.Close()
			return nil, fmt.Errorf("error iterating fuzzy duplicate candidates for row %d: %w", r.RowIndex, err)
		}
		fRows.Close()
		if st.MatchedExistingTxID != nil {
			staged[i] = st
			continue
		}

		// 6. Default: Strictly New Transaction
		st.DuplicateStatus = DuplicateStatusNew
		st.ResolutionAction = ResolutionActionCommit
		staged[i] = st
	}

	return staged, nil
}
