package statement

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/domain"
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
// merchant-matching boundary (strictly separate from CanonicalizeDescription and import fingerprints):
//  1. Composes to Unicode NFC so decomposed Cyrillic sequences (e.g. Е+U+0308 -> Ё, И+U+0306 -> Й),
//     Turkish dotted I (I+U+0307 -> İ), and decomposed Latin/Greek sequences unify cleanly.
//  2. Lowercases the composed string (folding German ẞ -> ß and Turkish İ -> i).
//  3. Preserves Cyrillic letters intact (retaining Cyrillic script semantics for ё, й, etc.).
//  4. Compatibility-folds non-ASCII Latin letters (accented, Fullwidth Latin Ｃａｆｅ, Latin ligatures,
//     and non-decomposing Latin ı/ø/ł/ß/æ/œ/đ/ð/þ/ħ/ŧ/ŋ/ƒ/ſ/ĳ) via NFKD + explicit folds to ASCII
//     Latin, accent-folds Greek letters (preserving Greek script), and NFKD-folds compatibility
//     letters/digits (e.g. Mathematical Alphanumerics 𝐂𝐚𝐟𝐞, Fullwidth/Math digits ０..９) so
//     compatibility forms cannot bypass category stop-word detection or homoglyph script checks.
//  5. Drops combining marks (Mn, Mc, Me) so combining marks never split words into fragments.
func CanonicalizeUnicodeForMatching(text string) string {
	composed := strings.ToLower(norm.NFC.String(text))
	var sb strings.Builder
	sb.Grow(len(composed))
	for _, r := range composed {
		// Preserve Cyrillic letters intact (e.g. 'ё', 'й') for accurate script detection & transliteration
		if (r >= 0x0400 && r <= 0x04FF) || unicode.Is(unicode.Cyrillic, r) {
			sb.WriteRune(r)
			continue
		}
		// Skip orphan/combining marks so they cannot split words into fragments
		if isCombiningMark(r) {
			continue
		}
		// Fold non-ASCII Latin letters (accented, fullwidth Latin, compatibility ligatures, and
		// non-decomposing Latin) to base ASCII Latin via NFKD + explicit folds.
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
				for _, dr := range strings.ToLower(norm.NFKD.String(string(r))) {
					if !isCombiningMark(dr) {
						sb.WriteRune(dr)
					}
				}
			}
			continue
		}
		// Accent-fold Greek letters (e.g. 'έ' -> 'ε', 'ή' -> 'η') while preserving Greek script identity
		if r > 0x7F && unicode.Is(unicode.Greek, r) {
			for _, dr := range strings.ToLower(norm.NFD.String(string(r))) {
				if !isCombiningMark(dr) {
					sb.WriteRune(dr)
				}
			}
			continue
		}
		// Compatibility-fold mathematical alphanumeric letters (e.g. 𝐂𝐚𝐟𝐞 -> cafe, 𝛂 -> α) and
		// compatibility decimal digits (e.g. ０..９, 𝟎..𝟗 -> 0..9) while leaving symbols (™, №, ℃)
		// and distinct non-compatibility scripts (Cherokee, Devanagari, CJK, Deseret, etc.) intact.
		if r > 0x7F && (unicode.IsLetter(r) || unicode.IsDigit(r)) &&
			!unicode.Is(unicode.Han, r) && !unicode.Is(unicode.Hiragana, r) &&
			!unicode.Is(unicode.Katakana, r) && !unicode.Is(unicode.Hangul, r) {
			kd := norm.NFKD.String(string(r))
			if kd != string(r) {
				for _, dr := range strings.ToLower(kd) {
					if !isCombiningMark(dr) {
						sb.WriteRune(dr)
					}
				}
				continue
			}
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

// isRawTokenRune reports whether r is a Unicode letter or decimal digit prior to compatibility/ligature
// expansion. Combining marks are stripped before splitting so they neither break words nor inflate raw length.
func isRawTokenRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
		(r >= 0x0400 && r <= 0x04FF) ||
		unicode.IsLetter(r) || unicode.IsDigit(r)
}

// splitRawPreExpansionTokens composes text to NFC, strips combining marks without performing any
// 1-to-many ligature, compatibility, or transliteration expansion, and splits on non-letter/digit
// boundaries. Measuring rune length on these raw tokens prevents single-character identifiers
// ("ß", "æ", "œ", "þ", "ĳ", "ﬁ", "ﬂ", "X", "Я", "Щ", etc.) from bypassing the 2-rune minimum.
func splitRawPreExpansionTokens(text string) []string {
	nfc := norm.NFC.String(text)
	var stripped strings.Builder
	stripped.Grow(len(nfc))
	for _, r := range nfc {
		if isCombiningMark(r) {
			continue
		}
		stripped.WriteRune(r)
	}
	return strings.FieldsFunc(stripped.String(), func(r rune) bool {
		return !isRawTokenRune(r)
	})
}

// isTokenRune reports whether r is a Unicode letter (ASCII Latin, Cyrillic, Greek, CJK, Non-BMP, etc.)
// or any Unicode decimal digit (category Nd: ASCII, Fullwidth, Arabic-Indic, Devanagari, Bengali, etc.).
func isTokenRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
		(r >= 0x0400 && r <= 0x04FF) ||
		unicode.IsLetter(r) || unicode.IsDigit(r)
}

// isAllDigits reports whether s is non-empty and consists solely of Unicode decimal digits (Nd).
func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// significantTokenInfo retains the normalized token alongside the raw scripts and numeric
// classification observed prior to transliteration. This allows cross-script phonetic
// matching even when a description mixes boilerplate in one script with a merchant name
// in another (e.g. "Оплата AUCHAN MOSCOW" vs "Ашан"), while preserving digits consistently
// and flagging any intra-token mixture of incompatible scripts (e.g. Latin+Cyrillic, Latin+Greek,
// Cherokee+Devanagari, Armenian+Hebrew, etc.) so they can never be auto-settled.
type significantTokenInfo struct {
	norm           string
	hasCyr         bool
	hasLat         bool
	hasMixedScript bool
	isNumeric      bool
}

type namedScriptTable struct {
	name  string
	table *unicode.RangeTable
}

// orderedUnicodeScripts holds all specific Unicode script RangeTables from Go's unicode.Scripts
// (excluding Common and Inherited) in deterministic sorted order.
var orderedUnicodeScripts []namedScriptTable

func init() {
	names := make([]string, 0, len(unicode.Scripts))
	for name := range unicode.Scripts {
		if name == "Common" || name == "Inherited" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	orderedUnicodeScripts = make([]namedScriptTable, 0, len(names))
	for _, name := range names {
		orderedUnicodeScripts = append(orderedUnicodeScripts, namedScriptTable{
			name:  name,
			table: unicode.Scripts[name],
		})
	}
}

// isJapaneseCompatibleMark reports whether r is a Japanese prolongation or iteration mark
// (e.g. U+30FC 'ー', U+3005 '々') whose UAX #24 Script_Extensions belongs to the Japanese
// Han/Hiragana/Katakana family even though its primary Script property is Common.
func isJapaneseCompatibleMark(r rune) bool {
	return r == 0x30FC || r == 0x3005 || (r >= 0x3031 && r <= 0x3035)
}

// runeScript returns the exact canonical Unicode script family name for a letter rune, or "" for
// non-letter runes (digits, punctuation, symbols).
//
// Script classification and UAX #24 Script_Extensions note:
//   - Han, Hiragana, Katakana, and Japanese prolongation/iteration marks ('ー', '々') map to
//     "Japanese" because legitimate Japanese merchant names combine Kanji and Kana inside a
//     single unspaced token (e.g. "東京カフェ", "スターバックス").
//   - Every other Unicode letter is resolved to its exact primary Unicode script name from Go's
//     unicode.Scripts table (e.g. "Cherokee", "Devanagari", "Armenian", "Hebrew", "Deseret", ...),
//     removing any shared catch-all bucket so unrelated scripts are never conflated.
//   - Limitation: Go's standard unicode.Scripts exposes the primary Script (sc) property rather
//     than full UAX #24 Script_Extensions (scx). Conservatively, any letter whose primary script
//     is Common/Inherited/unlisted (aside from explicit Japanese marks above) receives a unique
//     code-point sentinel ("unknown:U+XXXX") rather than a shared bucket, failing closed.
func runeScript(r rune) string {
	switch {
	case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
		return "Latin"
	case r >= 0x0400 && r <= 0x04FF:
		return "Cyrillic"
	case !unicode.IsLetter(r):
		return ""
	case unicode.Is(unicode.Latin, r):
		return "Latin"
	case unicode.Is(unicode.Cyrillic, r):
		return "Cyrillic"
	case unicode.Is(unicode.Greek, r):
		return "Greek"
	case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || isJapaneseCompatibleMark(r):
		return "Japanese"
	}
	for _, st := range orderedUnicodeScripts {
		if unicode.Is(st.table, r) {
			return st.name
		}
	}
	return fmt.Sprintf("unknown:U+%04X", r)
}

// hasMixedScriptsInToken reports whether a single canonicalized token mixes two or more
// distinct incompatible Unicode letter scripts (e.g., Latin+Cyrillic "Сafé"/"ОZОN",
// Latin+Greek "Cαfe"/"Ηotel"/"Αlpha", Cyrillic+Greek "Кαфе", Cherokee+Devanagari "Ꭺक",
// Armenian+Hebrew "Հא", Latin+Cherokee "CᎪfe", etc.). Digits do not count as a script,
// and separate words using different scripts (e.g., "Оплата STARBUCKS", "Яндекс Go") are NOT
// flagged because each individual token is single-script.
func hasMixedScriptsInToken(rw string) bool {
	seen := ""
	for _, r := range rw {
		sc := runeScript(r)
		if sc == "" {
			continue
		}
		if seen == "" {
			seen = sc
		} else if sc != seen {
			return true
		}
	}
	return false
}

// extractTokenInfos is the single canonical tokenizer for merchant matching.
// It splits raw NFC-composed text BEFORE any 1-to-many ligature, compatibility, or transliteration
// expansion so single-character identifiers ("ß", "æ", "œ", "þ", "ĳ", "ﬁ", "ﬂ", "X", "Я", "Щ", etc.)
// cannot bypass the 2-rune minimum (preserving CJK ideographs), then canonicalizes Unicode
// (compatibility-folding Fullwidth Latin & Mathematical Alphanumerics while preserving Cyrillic NFC
// and Greek script identity), flags intra-token multi-script homoglyphs using exact Unicode scripts,
// transliterates while preserving digits/leading zeros, and optionally filters stop/category words.
func extractTokenInfos(text string, filterStopWords bool) []significantTokenInfo {
	preTokens := splitRawPreExpansionTokens(text)
	seen := make(map[string]int)
	var infos []significantTokenInfo
	for _, rawTok := range preTokens {
		// Enforce minimum token length BEFORE ALL expansions (ligatures ß/æ/œ/þ/ĳ, NFKD ligatures
		// ﬁ/ﬂ/ﬀ, Cyrillic transliteration Я/Щ/Ж, and x->ks). Legitimate CJK ideographs are preserved.
		if utf8.RuneCountInString(rawTok) < 2 && !hasCJKOrIdeograph(rawTok) {
			continue
		}
		rw := CanonicalizeUnicodeForMatching(rawTok)
		if utf8.RuneCountInString(rw) < 2 && !hasCJKOrIdeograph(rw) {
			continue
		}
		norm := NormalizeForMatching(rw)
		var cleaned strings.Builder
		cleaned.Grow(len(norm))
		for _, r := range norm {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || unicode.IsLetter(r) || unicode.IsDigit(r) {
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
	return domain.CanonicalizeDescription(rawDesc)
}

// CleanMerchantName normalizes a merchant name string.
func CleanMerchantName(name *string) string {
	if name == nil {
		return ""
	}
	return strings.ToLower(strings.Join(strings.Fields(*name), " "))
}

// TokenizeMerchant splits text into meaningful Unicode-canonicalized lowercase tokens
// (enforcing minimum length prior to compatibility/ligature expansion).
func TokenizeMerchant(text string) map[string]struct{} {
	preTokens := splitRawPreExpansionTokens(text)
	tokens := make(map[string]struct{})
	for _, rawTok := range preTokens {
		if utf8.RuneCountInString(rawTok) < 2 && !hasCJKOrIdeograph(rawTok) {
			continue
		}
		tok := CanonicalizeUnicodeForMatching(rawTok)
		if utf8.RuneCountInString(tok) >= 2 || hasCJKOrIdeograph(tok) {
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
	return domain.ComputeCrossSourceFingerprint(
		accountID,
		bookingStatus,
		settledTime,
		txTime,
		accountAmountMinor,
		accountCurrency,
		rawDesc,
	)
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
	candidateFps []string,
	incomingStatus string,
	legacyPendingFp string,
	incomingAmountMinor int64,
) ([]fingerprintMatchRow, error) {
	if len(candidateFps) == 0 {
		return nil, nil
	}
	var rows pgx.Rows
	var err error

	if incomingStatus == "pending" {
		rows, err = tx.Query(ctx, `
			SELECT bt.id, bt.external_id, bt.booking_status, bt.account_amount_minor, bt.raw_description, bt.transaction_time,
			       (bt.fingerprint_hash = ANY($3)) AS matched_canonical,
			       EXISTS (
			           SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa_m
			           WHERE fa_m.family_id = bt.family_id
			             AND fa_m.account_id = bt.account_id
			             AND fa_m.bank_transaction_id = bt.id
			             AND fa_m.fingerprint_hash = ANY($3)
			             AND fa_m.alias_type = 'manual_alias'
			       ) AS matched_manual_alias
			FROM public.bank_transactions bt
			WHERE bt.family_id = $1 AND bt.account_id = $2
			  AND (
			    bt.fingerprint_hash = ANY($3)
			    OR EXISTS (
			        SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa
			        WHERE fa.family_id = bt.family_id
			          AND fa.account_id = bt.account_id
			          AND fa.bank_transaction_id = bt.id
			          AND fa.fingerprint_hash = ANY($3)
			          AND fa.alias_type IN ('initial_pending', 'manual_alias')
			    )
			  )
			ORDER BY bt.transaction_time ASC, bt.fingerprint_sequence ASC, bt.id ASC
		`, familyID, accountID, candidateFps)
	} else {
		// incomingStatus == "posted"
		// Match canonical posted fingerprint, lifecycle-valid posted/settled aliases,
		// posted-only manual_alias (a manual_alias on a pending tx must NEVER suppress
		// incoming posted settlement), OR strict pre-000017 legacy fallback ONLY when bt
		// is posted, exact amount matches, AND no settled_posted alias exists on bt.
		rows, err = tx.Query(ctx, `
			SELECT bt.id, bt.external_id, bt.booking_status, bt.account_amount_minor, bt.raw_description, bt.transaction_time,
			       (bt.fingerprint_hash = ANY($3)) AS matched_canonical,
			       EXISTS (
			           SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa_m
			           WHERE fa_m.family_id = bt.family_id
			             AND fa_m.account_id = bt.account_id
			             AND fa_m.bank_transaction_id = bt.id
			             AND fa_m.fingerprint_hash = ANY($3)
			             AND fa_m.alias_type = 'manual_alias'
			             AND bt.booking_status = 'posted'
			       ) AS matched_manual_alias
			FROM public.bank_transactions bt
			WHERE bt.family_id = $1 AND bt.account_id = $2
			  AND (
			    bt.fingerprint_hash = ANY($3)
			    OR EXISTS (
			        SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa
			        WHERE fa.family_id = bt.family_id
			          AND fa.account_id = bt.account_id
			          AND fa.bank_transaction_id = bt.id
			          AND fa.fingerprint_hash = ANY($3)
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
		`, familyID, accountID, candidateFps, legacyPendingFp, incomingAmountMinor)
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

const (
	// Lifecycle clearing/cancellation time bounds relative to the pending authorization timestamp.
	// Lower bound (-48h): accommodates timezone offsets between POS/acquirer and bank UTC/MSK
	// timestamps (up to 26h UTC-12..UTC+14), date-only midnight truncation, and minor clock skew.
	// Upper bound (+14d): covers standard card network authorization-to-clearing/release windows
	// (retail 1-3d; hotels/airlines/cross-border up to 14d). Anything outside fails closed.
	lifecycleMinDeltaFromAuth = -48 * time.Hour
	lifecycleMaxDeltaFromAuth = 14 * 24 * time.Hour

	// Centralized, conservative settlement amount variance bounds (pure integer basis points,
	// Integer-only relative settlement variance limits (basis points: 100 bps = 1%, 10000 bps = 100%).
	// Absolute minor-unit caps are defined per ISO 4217 currency in currencySettlementPolicies below
	// (Stage 6B.23 / LIMITATION-6B22-003) — unknown currencies fail closed to exact match only.
	settlementGeneralBothChangedMaxBps uint64 = 200  // 2% max relative delta for non-tipping retail
	settlementGeneralBillingOnlyMaxBps uint64 = 600  // 6% max billing-only clearing adjustment (exact op amount)
	settlementTipSameCurMaxBps         uint64 = 1500 // 15% max relative delta for trusted tipping MCCs
	settlementFXOnlyMaxBps             uint64 = 1000 // 10% max pure FX rate move (exact op amount)
	settlementFXPlusTipOpMaxBps        uint64 = 1500 // 15% max op-currency delta on tipping MCC cross-currency
	settlementFXPlusTipAccMaxBps       uint64 = 2000 // 20% max account-currency delta on tipping MCC cross-currency
)

// CurrencySettlementPolicy defines deterministic, integer-only, currency-calibrated minor-unit
// thresholds for automatic pending->posted settlement matching.
//
// Financial rationale per supported currency (no external FX dependency, no float arithmetic):
//   - RUB (2 decimals, kopecks): Preserves exact Stage 6B.21 thresholds without relaxation:
//     50 RUB retail rounding, 100 RUB billing-only, 1,500 RUB tipping MCC, 2,500 RUB pure FX,
//     500 RUB op / 2,500 RUB acc combined FX+tip.
//   - USD (2 decimals, cents): Conservative major-currency bounds preventing multi-hundred-dollar
//     auto-merges: $1.00 retail, $2.00 billing-only, $25.00 tipping MCC, $50.00 pure FX.
//   - EUR (2 decimals, cents): Parallel to USD: €1.00 retail, €2.00 billing-only, €25.00 tip, €50.00 FX.
//   - GBP (2 decimals, pence): Tighter nominal cap reflecting higher unit value: £1.00 / £2.00 / £20.00 / £40.00.
//   - KZT (2 decimals, tiyn): Conservative ~5x RUB nominal scale: 250 / 500 / 7,500 / 12,500 KZT.
//   - JPY (0 decimals, yen): Zero-decimal ISO 4217 exponent (1 minor unit = ¥1):
//     ¥100 micro-hold floor, ¥150 retail, ¥300 billing-only, ¥3,500 tip, ¥7,500 FX.
//   - Unknown/unlisted currencies: FAIL CLOSED to exact settlement match only (manual review required).
type CurrencySettlementPolicy struct {
	Decimals                 uint8  // ISO 4217 minor-unit exponent (e.g. 2 for RUB/USD/EUR/GBP/KZT, 0 for JPY)
	MinVarianceBaseMinor     uint64 // Holds strictly below this minor-unit amount require exact match
	GeneralBothChangedMaxAbs uint64 // Tier 1b: non-tipping/unknown MCC, both amounts changed (<= 2%)
	GeneralBillingOnlyMaxAbs uint64 // Tier 1a: non-tipping/unknown MCC, exact opAmount (<= 6%)
	TipSameCurMaxAbs         uint64 // Tier 2: trusted tipping MCC same-currency (<= 15%)
	FXOnlyMaxAbs             uint64 // Tier 3: pure FX account-currency hard cap (<= 10%, exact opAmount)
	FXPlusTipOpMaxAbs        uint64 // Tier 4: combined FX+tip operation-currency hard cap (<= 15%)
	FXPlusTipAccMaxAbs       uint64 // Tier 4: combined FX+tip account-currency hard cap (<= 20%)
	FXRoundingFloorMinor     uint64 // Rounding floor for tiny FX conversions (never bypasses FXOnlyMaxAbs)
}

var currencySettlementPolicies = map[string]CurrencySettlementPolicy{
	"RUB": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,     // 1.00 RUB
		GeneralBothChangedMaxAbs: 5_000,   // 50.00 RUB
		GeneralBillingOnlyMaxAbs: 10_000,  // 100.00 RUB
		TipSameCurMaxAbs:         150_000, // 1,500.00 RUB
		FXOnlyMaxAbs:             250_000, // 2,500.00 RUB
		FXPlusTipOpMaxAbs:        50_000,  // 500.00 RUB
		FXPlusTipAccMaxAbs:       250_000, // 2,500.00 RUB
		FXRoundingFloorMinor:     2,       // 0.02 RUB
	},
	"USD": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,   // $1.00
		GeneralBothChangedMaxAbs: 100,   // $1.00
		GeneralBillingOnlyMaxAbs: 200,   // $2.00
		TipSameCurMaxAbs:         2_500, // $25.00
		FXOnlyMaxAbs:             5_000, // $50.00
		FXPlusTipOpMaxAbs:        2_500, // $25.00
		FXPlusTipAccMaxAbs:       5_000, // $50.00
		FXRoundingFloorMinor:     2,     // $0.02
	},
	"EUR": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,   // €1.00
		GeneralBothChangedMaxAbs: 100,   // €1.00
		GeneralBillingOnlyMaxAbs: 200,   // €2.00
		TipSameCurMaxAbs:         2_500, // €25.00
		FXOnlyMaxAbs:             5_000, // €50.00
		FXPlusTipOpMaxAbs:        2_500, // €25.00
		FXPlusTipAccMaxAbs:       5_000, // €50.00
		FXRoundingFloorMinor:     2,     // €0.02
	},
	"GBP": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,   // £1.00
		GeneralBothChangedMaxAbs: 100,   // £1.00
		GeneralBillingOnlyMaxAbs: 200,   // £2.00
		TipSameCurMaxAbs:         2_000, // £20.00
		FXOnlyMaxAbs:             4_000, // £40.00
		FXPlusTipOpMaxAbs:        2_000, // £20.00
		FXPlusTipAccMaxAbs:       4_000, // £40.00
		FXRoundingFloorMinor:     2,     // £0.02
	},
	"KZT": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,       // 1.00 KZT
		GeneralBothChangedMaxAbs: 25_000,    // 250.00 KZT
		GeneralBillingOnlyMaxAbs: 50_000,    // 500.00 KZT
		TipSameCurMaxAbs:         750_000,   // 7,500.00 KZT
		FXOnlyMaxAbs:             1_250_000, // 12,500.00 KZT
		FXPlusTipOpMaxAbs:        250_000,   // 2,500.00 KZT
		FXPlusTipAccMaxAbs:       1_250_000, // 12,500.00 KZT
		FXRoundingFloorMinor:     2,         // 0.02 KZT
	},
	"JPY": {
		Decimals:                 0,
		MinVarianceBaseMinor:     100,   // ¥100 (0-decimal currency: 1 minor unit = ¥1)
		GeneralBothChangedMaxAbs: 150,   // ¥150
		GeneralBillingOnlyMaxAbs: 300,   // ¥300
		TipSameCurMaxAbs:         3_500, // ¥3,500
		FXOnlyMaxAbs:             7_500, // ¥7,500
		FXPlusTipOpMaxAbs:        3_500, // ¥3,500
		FXPlusTipAccMaxAbs:       7_500, // ¥7,500
		FXRoundingFloorMinor:     2,     // ¥2
	},
}

func lookupCurrencySettlementPolicy(currency string) (CurrencySettlementPolicy, bool) {
	pol, ok := currencySettlementPolicies[strings.ToUpper(strings.TrimSpace(currency))]
	return pol, ok
}

// tippingEligibleMCCs enumerates ISO 18245 merchant category codes where card-network post-auth
// gratuity/tip adjustments are standard practice. Tipping eligibility is NEVER inferred from
// merchant names or descriptions.
//
// Stage 6B.23 review removed:
//   - 7512 (Automobile Rental Agency): security-deposit pre-auths, fuel/damage/toll adjustments
//     are not tipping adjustments and must route to manual review.
//   - 7011 (Lodging - Hotels/Motels/Resorts): incidental security holds and split room/ancillary
//     folios carry high conflation risk and must route to manual review.
var tippingEligibleMCCs = map[int]struct{}{
	4121: {}, // Taxicabs and Limousines
	5811: {}, // Caterers
	5812: {}, // Eating Places, Restaurants
	5813: {}, // Drinking Places (Alcoholic Beverages) - Bars, Taverns
	5814: {}, // Fast Food Restaurants / Coffee Shops
}

func isValidISO18245MCC(mcc *int) bool {
	return mcc != nil && *mcc >= 1 && *mcc <= 9999
}

// isTippingEligibleMCCPair enforces strict MCC provenance and compatibility (Stage 6B.23 / LIMITATION-6B22-002):
//  1. Existing bank_transactions.mcc (exMCC) MUST be present, valid (1..9999), and in tippingEligibleMCCs.
//     CSV/statement-supplied stMCC ALONE can NEVER widen automatic settlement tolerance when exMCC is NULL.
//  2. If incoming stMCC is present, it MUST be valid (1..9999) AND equal to *exMCC (contradictory MCCs —
//     even two different tipping MCCs such as 5812 vs 5813 — fail closed to general bounds).
//  3. If exMCC is a trusted tipping MCC and stMCC is NULL (statement export omits MCC), trusted exMCC applies.
func isTippingEligibleMCCPair(exMCC, stMCC *int) bool {
	if !isValidISO18245MCC(exMCC) {
		return false
	}
	if _, ok := tippingEligibleMCCs[*exMCC]; !ok {
		return false
	}
	if stMCC != nil {
		if !isValidISO18245MCC(stMCC) {
			return false
		}
		if *stMCC != *exMCC {
			return false
		}
	}
	return true
}

var errAmbiguousExternalIDMatch = errors.New("multiple existing bank transactions matched external_id")

// absUint64 returns |v| as uint64 without signed overflow even for math.MinInt64.
func absUint64(v int64) uint64 {
	if v < 0 {
		return uint64(-(v + 1)) + 1
	}
	return uint64(v)
}

// absDiffUint64 returns |a - b| without underflow or overflow.
func absDiffUint64(a, b uint64) uint64 {
	if a >= b {
		return a - b
	}
	return b - a
}

// withinBasisPoints128 evaluates diff/base <= maxBps/10000 using exact 128-bit integer arithmetic
// (diff * 10000 <= base * maxBps) with zero floating-point arithmetic and zero overflow risk.
func withinBasisPoints128(diff, base, maxBps uint64) bool {
	if diff == 0 {
		return true
	}
	if base == 0 {
		return false
	}
	lHi, lLo := bits.Mul64(diff, 10000)
	rHi, rLo := bits.Mul64(base, maxBps)
	if lHi != rHi {
		return lHi < rHi
	}
	return lLo <= rLo
}

// isSaneLifecycleTimestamp rejects zero/missing and obviously malformed timestamps.
func isSaneLifecycleTimestamp(t time.Time) bool {
	if t.IsZero() {
		return false
	}
	y := t.UTC().Year()
	return y >= 1970 && y <= 2100
}

// isWithinLifecycleTimeWindow verifies that both authorization and clearing/cancellation timestamps
// are present, well-formed, internally consistent, and within the bounded interval [-48h, +14d]
// relative to the existing pending authorization timestamp. Missing timestamps never bypass bounds.
func isWithinLifecycleTimeWindow(authTime, incomingTxTime time.Time, incomingSettledTime *time.Time, isSettlement bool) bool {
	if !isSaneLifecycleTimestamp(authTime) || !isSaneLifecycleTimestamp(incomingTxTime) {
		return false
	}
	authUTC := authTime.UTC()
	txUTC := incomingTxTime.UTC()

	deltaTx := txUTC.Sub(authUTC)
	if deltaTx < lifecycleMinDeltaFromAuth || deltaTx > lifecycleMaxDeltaFromAuth {
		return false
	}

	if incomingSettledTime != nil {
		if !isSaneLifecycleTimestamp(*incomingSettledTime) {
			return false
		}
		settledUTC := incomingSettledTime.UTC()
		// Settled timestamp cannot precede its own operation timestamp by more than the timezone skew bound.
		if settledUTC.Sub(txUTC) < lifecycleMinDeltaFromAuth {
			return false
		}
		if isSettlement {
			deltaSettle := settledUTC.Sub(authUTC)
			if deltaSettle < lifecycleMinDeltaFromAuth || deltaSettle > lifecycleMaxDeltaFromAuth {
				return false
			}
		}
	}
	return true
}

// isSettlementAmountWithinBounds implements the integer-only, overflow-safe, MCC-aware
// settlement amount variance policy distinguishing justified clearing adjustments (rounding,
// documented tipping MCC adjustments, bounded FX clearing) from distinct purchases or reuse.
func isSettlementAmountWithinBounds(
	exAccountAmount, stAccountAmount int64, exAccountCur, stAccountCur string,
	exOpAmount, stOpAmount int64, exOpCur, stOpCur string,
	exMCC, stMCC *int,
) bool {
	exAccC := strings.TrimSpace(exAccountCur)
	stAccC := strings.TrimSpace(stAccountCur)
	exOpC := strings.TrimSpace(exOpCur)
	stOpC := strings.TrimSpace(stOpCur)
	if exAccC == "" || stAccC == "" || !strings.EqualFold(exAccC, stAccC) {
		return false
	}
	if exOpC == "" || stOpC == "" || !strings.EqualFold(exOpC, stOpC) {
		return false
	}
	// Direction (sign) preservation on both account and operation amounts; zero only matches zero.
	if (exAccountAmount < 0 && stAccountAmount > 0) || (exAccountAmount > 0 && stAccountAmount < 0) {
		return false
	}
	if (exOpAmount < 0 && stOpAmount > 0) || (exOpAmount > 0 && stOpAmount < 0) {
		return false
	}
	if (exAccountAmount == 0) != (stAccountAmount == 0) || (exOpAmount == 0) != (stOpAmount == 0) {
		return false
	}
	// Exact settlement is always valid regardless of magnitude or currency policy.
	if exAccountAmount == stAccountAmount && exOpAmount == stOpAmount {
		return true
	}

	// Non-zero variance requires an explicitly calibrated currency policy for the account currency.
	// Unknown/unlisted currencies fail closed to manual review (never silently auto-settled).
	accPolicy, accSupported := lookupCurrencySettlementPolicy(exAccC)
	if !accSupported {
		return false
	}

	baseAcc := absUint64(exAccountAmount)
	diffAcc := absDiffUint64(baseAcc, absUint64(stAccountAmount))
	baseOp := absUint64(exOpAmount)
	diffOp := absDiffUint64(baseOp, absUint64(stOpAmount))
	tippingEligible := isTippingEligibleMCCPair(exMCC, stMCC)

	// Cross-currency FX settlement (original operation currency != account billing currency)
	if !strings.EqualFold(exOpC, exAccC) {
		if exOpAmount == stOpAmount {
			// Pure FX clearing: enforce BOTH relative cap (10%) AND currency-calibrated hard absolute cap.
			if baseAcc < accPolicy.MinVarianceBaseMinor {
				return diffAcc <= accPolicy.FXRoundingFloorMinor && diffAcc <= baseAcc
			}
			if diffAcc > accPolicy.FXOnlyMaxAbs {
				return false
			}
			return withinBasisPoints128(diffAcc, baseAcc, settlementFXOnlyMaxBps) || diffAcc <= accPolicy.FXRoundingFloorMinor
		}
		// Combined tip + FX change: strictly restricted to trusted tipping MCCs AND supported op currency.
		if !tippingEligible {
			return false
		}
		opPolicy, opSupported := lookupCurrencySettlementPolicy(exOpC)
		if !opSupported {
			return false
		}
		if baseOp < opPolicy.MinVarianceBaseMinor || baseAcc < accPolicy.MinVarianceBaseMinor {
			return false
		}
		if diffOp > opPolicy.FXPlusTipOpMaxAbs || !withinBasisPoints128(diffOp, baseOp, settlementFXPlusTipOpMaxBps) {
			return false
		}
		if diffAcc > accPolicy.FXPlusTipAccMaxAbs {
			return false
		}
		return withinBasisPoints128(diffAcc, baseAcc, settlementFXPlusTipAccMaxBps)
	}

	// Same-currency settlement: micro-holds below currency floor require exact amount match.
	if baseAcc < accPolicy.MinVarianceBaseMinor || baseOp < accPolicy.MinVarianceBaseMinor {
		return false
	}

	// Tier 2: Trusted tipping MCCs only (15% relative, currency-calibrated absolute cap).
	if tippingEligible {
		if diffAcc > accPolicy.TipSameCurMaxAbs || !withinBasisPoints128(diffAcc, baseAcc, settlementTipSameCurMaxBps) {
			return false
		}
		if diffOp > accPolicy.TipSameCurMaxAbs || !withinBasisPoints128(diffOp, baseOp, settlementTipSameCurMaxBps) {
			return false
		}
		return true
	}

	// Tier 1a: Non-tipping/unknown MCC where original operation amount is exact and only billing amount shifted.
	if exOpAmount == stOpAmount {
		if diffAcc > accPolicy.GeneralBillingOnlyMaxAbs {
			return false
		}
		return withinBasisPoints128(diffAcc, baseAcc, settlementGeneralBillingOnlyMaxBps)
	}

	// Tier 1b: Non-tipping/unknown MCC where both amounts changed (strict 2% / currency-calibrated cap).
	if diffAcc > accPolicy.GeneralBothChangedMaxAbs || !withinBasisPoints128(diffAcc, baseAcc, settlementGeneralBothChangedMaxBps) {
		return false
	}
	if diffOp > accPolicy.GeneralBothChangedMaxAbs || !withinBasisPoints128(diffOp, baseOp, settlementGeneralBothChangedMaxBps) {
		return false
	}
	return true
}

// evaluateCardMaskCompatibility evaluates card identity across incoming staged and existing rows.
//   - Malformed non-empty masks fail closed (compatible=false, ambiguous=true).
//   - Contradictory masks fail closed (compatible=false, ambiguous=false).
//   - One-sided mask fails closed when requireBothIfOnePresent is true (never invents compatibility).
//   - Absent masks on both sides are neutral (compatible=true, ambiguous=false) and never act as positive evidence.
func evaluateCardMaskCompatibility(stMask, exMask *string, requireBothIfOnePresent bool) (compatible bool, ambiguous bool) {
	stRaw := ""
	if stMask != nil {
		stRaw = strings.TrimSpace(*stMask)
	}
	exRaw := ""
	if exMask != nil {
		exRaw = strings.TrimSpace(*exMask)
	}
	stHas := stRaw != ""
	exHas := exRaw != ""
	if !stHas && !exHas {
		return true, false
	}
	var st4, ex4 string
	if stHas {
		st4 = normalizeCardMaskLast4(&stRaw)
		if len(st4) != 4 {
			return false, true
		}
	}
	if exHas {
		ex4 = normalizeCardMaskLast4(&exRaw)
		if len(ex4) != 4 {
			return false, true
		}
	}
	if stHas && exHas {
		if st4 != ex4 {
			return false, false
		}
		return true, false
	}
	if requireBothIfOnePresent {
		return false, true
	}
	return true, false
}

// externalIDExistingTx holds the complete multi-dimensional identity of an existing bank_transaction
// used for Priority 1 external_id matching and promotion-time lifecycle revalidation:
//   - Provider identity:  external_id
//   - Financial identity: account_amount_minor, account_currency, amount_minor, currency
//   - Content identity:   fingerprint_hash (plus verified aliases), merchant_name, raw_description
//   - Instrument & time:  effective card_mask, transaction_time
//   - Lifecycle identity: booking_status
//
// Provider identity alone MUST NEVER silently settle, cancel, or erase a distinct operation.
type externalIDExistingTx struct {
	id                 uuid.UUID
	familyID           uuid.UUID
	accountID          uuid.UUID
	externalID         *string
	bookingStatus      string
	operationType      string
	accountAmountMinor int64
	accountCurrency    string
	amountMinor        int64
	currency           string
	fingerprintHash    string
	transactionTime    time.Time
	merchantName       *string
	rawDescription     string
	mcc                *int
	cardMask           *string
	hasVerifiedAlias   bool
	hasSettledAlias    bool
}

// lookupExternalIDExistingTx retrieves the complete financial, content, merchant, card, time, MCC,
// and lifecycle identity for an existing bank_transaction matching (familyID, accountID, extID).
// Fetches LIMIT 2 and fails closed with errAmbiguousExternalIDMatch if more than one row matches.
func lookupExternalIDExistingTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID uuid.UUID,
	extID, incomingFp, incomingStatus string,
) (*externalIDExistingTx, error) {
	rows, err := tx.Query(ctx, `
		SELECT bt.id, bt.family_id, bt.account_id, bt.external_id, bt.booking_status, bt.operation_type,
		       bt.account_amount_minor, bt.account_currency,
		       bt.amount_minor, bt.currency,
		       bt.fingerprint_hash,
		       bt.transaction_time, bt.merchant_name, bt.raw_description, bt.mcc,
		       COALESCE(bt.card_mask, c.masked_pan) AS effective_card_mask,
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
		LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
		WHERE bt.family_id = $1 AND bt.account_id = $2 AND bt.external_id = $3
		LIMIT 2
	`, familyID, accountID, extID, incomingFp, incomingStatus)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var matched []externalIDExistingTx
	for rows.Next() {
		var ex externalIDExistingTx
		if err := rows.Scan(
			&ex.id, &ex.familyID, &ex.accountID, &ex.externalID, &ex.bookingStatus, &ex.operationType,
			&ex.accountAmountMinor, &ex.accountCurrency,
			&ex.amountMinor, &ex.currency,
			&ex.fingerprintHash,
			&ex.transactionTime, &ex.merchantName, &ex.rawDescription, &ex.mcc, &ex.cardMask,
			&ex.hasVerifiedAlias, &ex.hasSettledAlias,
		); err != nil {
			return nil, err
		}
		matched = append(matched, ex)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(matched) == 0 {
		return nil, pgx.ErrNoRows
	}
	if len(matched) > 1 {
		return nil, errAmbiguousExternalIDMatch
	}
	return &matched[0], nil
}

// lookupExistingTxByID retrieves live identity fields for a target bank_transaction inside
// UpdateStagedRow and PromoteBatch (under accounts FOR UPDATE) to independently revalidate
// lifecycle identity and compute canonical target digests.
func lookupExistingTxByID(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID, txID uuid.UUID,
) (*externalIDExistingTx, error) {
	var ex externalIDExistingTx
	err := tx.QueryRow(ctx, `
		SELECT bt.id, bt.family_id, bt.account_id, bt.external_id, bt.booking_status, bt.operation_type,
		       bt.account_amount_minor, bt.account_currency,
		       bt.amount_minor, bt.currency,
		       bt.fingerprint_hash,
		       bt.transaction_time, bt.merchant_name, bt.raw_description, bt.mcc,
		       COALESCE(bt.card_mask, c.masked_pan) AS effective_card_mask
		FROM public.bank_transactions bt
		LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
		WHERE bt.family_id = $1 AND bt.account_id = $2 AND bt.id = $3
	`, familyID, accountID, txID).Scan(
		&ex.id, &ex.familyID, &ex.accountID, &ex.externalID, &ex.bookingStatus, &ex.operationType,
		&ex.accountAmountMinor, &ex.accountCurrency,
		&ex.amountMinor, &ex.currency,
		&ex.fingerprintHash,
		&ex.transactionTime, &ex.merchantName, &ex.rawDescription, &ex.mcc, &ex.cardMask,
	)
	if err != nil {
		return nil, err
	}
	return &ex, nil
}

// evaluatePendingToPostedIdentity enforces the explicit pending -> posted settlement identity policy.
// Requires valid pending status, non-conflicting external_id, compatible currencies/sign with
// bounded integer-only MCC-aware settlement variance, bounded clearing time window [-48h, +14d],
// compatible card identity, and non-contradictory auto-settle-eligible merchant evidence (probable
// matches require exact amount).
func evaluatePendingToPostedIdentity(ex *externalIDExistingTx, st *StagedBankTransaction, strictOneSidedCard bool) (bool, string) {
	if ex == nil || st == nil {
		return false, "missing_transaction_context"
	}
	if ex.bookingStatus != "pending" {
		return false, "target_not_pending"
	}
	if externalIDsConflict(st.SourceExternalID, ex.externalID) {
		return false, "conflicting_external_id"
	}
	if !isSettlementAmountWithinBounds(
		ex.accountAmountMinor, st.AccountAmountMinor, ex.accountCurrency, st.AccountCurrency,
		ex.amountMinor, st.AmountMinor, ex.currency, st.Currency,
		ex.mcc, st.MCC,
	) {
		return false, "amount_currency_or_sign_out_of_bounds"
	}
	if !isWithinLifecycleTimeWindow(ex.transactionTime, st.TransactionTime, st.SettledTime, true) {
		return false, "timestamp_missing_malformed_or_out_of_window"
	}
	cardOK, cardAmbig := evaluateCardMaskCompatibility(st.CardMask, ex.cardMask, strictOneSidedCard)
	if !cardOK || cardAmbig {
		return false, "card_mask_mismatch_or_one_sided"
	}
	ev := EvaluateMerchantMatch(st.MerchantName, st.RawDescription, ex.merchantName, ex.rawDescription)
	if !ev.AutoSettleEligible {
		return false, "merchant_not_auto_settle_eligible"
	}
	switch ev.Classification {
	case MerchantExactMatch, MerchantNormalizedMatch:
		return true, ""
	case MerchantProbableMatch:
		// A probable merchant match is accepted only with exact amount identity on both sides.
		if ex.accountAmountMinor == st.AccountAmountMinor && ex.amountMinor == st.AmountMinor {
			return true, ""
		}
		return false, "probable_merchant_requires_exact_amount"
	default:
		return false, "merchant_contradictory_or_ambiguous"
	}
}

// evaluatePendingToCancelledIdentity enforces the explicit pending -> cancelled identity policy.
// Cancellation is NOT settlement and does NOT inherit settlement amount variance rules: exact
// account and original operation amounts and currencies are required alongside bounded timing,
// compatible card identity, and verified non-contradictory merchant evidence.
func evaluatePendingToCancelledIdentity(ex *externalIDExistingTx, st *StagedBankTransaction, allowAlreadyCancelled bool, strictOneSidedCard bool) (bool, string) {
	if ex == nil || st == nil {
		return false, "missing_transaction_context"
	}
	if ex.bookingStatus != "pending" && !(allowAlreadyCancelled && ex.bookingStatus == "cancelled") {
		return false, "target_invalid_lifecycle_status"
	}
	if externalIDsConflict(st.SourceExternalID, ex.externalID) {
		return false, "conflicting_external_id"
	}
	if strings.TrimSpace(ex.accountCurrency) == "" || strings.TrimSpace(st.AccountCurrency) == "" ||
		strings.TrimSpace(ex.currency) == "" || strings.TrimSpace(st.Currency) == "" {
		return false, "missing_currency"
	}
	if !ex.sameFinancialIdentity(st.AccountAmountMinor, st.AccountCurrency, st.AmountMinor, st.Currency) {
		return false, "cancellation_requires_exact_financial_identity"
	}
	if !isWithinLifecycleTimeWindow(ex.transactionTime, st.TransactionTime, st.SettledTime, false) {
		return false, "timestamp_missing_malformed_or_out_of_window"
	}
	cardOK, cardAmbig := evaluateCardMaskCompatibility(st.CardMask, ex.cardMask, strictOneSidedCard)
	if !cardOK || cardAmbig {
		return false, "card_mask_mismatch_or_one_sided"
	}
	ev := EvaluateMerchantMatch(st.MerchantName, st.RawDescription, ex.merchantName, ex.rawDescription)
	if !ev.AutoSettleEligible || ev.Classification < MerchantProbableMatch {
		return false, "merchant_contradictory_ambiguous_or_insufficient"
	}
	return true, ""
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
			if errors.Is(err, errAmbiguousExternalIDMatch) {
				seenBatchExternalIDs[extID] = true
				st.DuplicateStatus = DuplicateStatusPotential
				st.ResolutionAction = ResolutionActionPending
				st.MatchedExistingTxID = nil
				staged[i] = st
				continue
			}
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
						// Enforce full pending -> posted settlement identity policy (merchant, card,
						// bounded time window, bounded integer amount variance, currencies/sign,
						// and single-claim exclusivity within the batch).
						ok, _ := evaluatePendingToPostedIdentity(ex, &st, true)
						if claimedExistingIDs[existingID] || !ok {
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
						// Enforce separate stricter pending -> cancelled identity policy (exact financial
						// identity, merchant verification, card compatibility, bounded time window, and
						// single-claim exclusivity within the batch).
						ok, _ := evaluatePendingToCancelledIdentity(ex, &st, false, true)
						if claimedExistingIDs[existingID] || !ok {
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
			if !isSaneLifecycleTimestamp(st.TransactionTime) || (st.SettledTime != nil && !isSaneLifecycleTimestamp(*st.SettledTime)) {
				st.DuplicateStatus = DuplicateStatusPotential
				st.ResolutionAction = ResolutionActionPending
				st.MatchedExistingTxID = nil
				staged[i] = st
				continue
			}

			// Search for active pending hold to release
			cRows, err := tx.Query(ctx, `
				SELECT bt.id, bt.transaction_time, bt.account_amount_minor, bt.amount_minor, bt.currency, bt.raw_description, bt.merchant_name, bt.mcc,
				       COALESCE(bt.card_mask, c.masked_pan) AS effective_card_mask
				FROM public.bank_transactions bt
				LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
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

			var cancelCandidates []PendingMatchCandidate
			for cRows.Next() {
				var cid uuid.UUID
				var cTime time.Time
				var cAmount int64
				var cOpAmount int64
				var cCurrency string
				var cRawDesc string
				var cMerchant *string
				var cMCC *int
				var cCardMask *string
				if err := cRows.Scan(&cid, &cTime, &cAmount, &cOpAmount, &cCurrency, &cRawDesc, &cMerchant, &cMCC, &cCardMask); err != nil {
					cRows.Close()
					return nil, fmt.Errorf("failed to scan pending cancellation candidate for row %d: %w", r.RowIndex, err)
				}
				if claimedExistingIDs[cid] {
					continue
				}
				if !isWithinLifecycleTimeWindow(cTime, st.TransactionTime, st.SettledTime, false) {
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
				// Card mask check: contradictory masks never match; missing card mask on one side
				// of a multi-card account forces manual review instead of unrestricted wildcarding.
				cardOK, cardAmbiguous := evaluateCardMaskCompatibility(st.CardMask, cCardMask, multiCardAccount)
				if !cardOK && !cardAmbiguous {
					continue
				}

				ev := EvaluateMerchantMatch(st.MerchantName, st.RawDescription, cMerchant, cRawDesc)
				if ev.Classification == MerchantContradictory {
					continue
				}
				exactAmount := (cAmount == st.AccountAmountMinor && cOpAmount == st.AmountMinor)
				cancelCandidates = append(cancelCandidates, PendingMatchCandidate{
					ID:                   cid,
					AmountMinor:          cAmount,
					IsExactAmount:        exactAmount,
					Confidence:           ev.Classification,
					CardAmbiguous:        cardAmbiguous,
					AutoSettleIneligible: !ev.AutoSettleEligible || !exactAmount,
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

		candidateFps := domain.ComputeCrossSourceCandidateFingerprints(
			accountID,
			st.BookingStatus,
			st.SettledTime,
			st.TransactionTime,
			st.AccountAmountMinor,
			st.AccountCurrency,
			st.RawDescription,
		)
		hasExactFP := false
		for _, cfp := range candidateFps {
			if cfp == fp {
				hasExactFP = true
				break
			}
		}
		if !hasExactFP {
			candidateFps = append([]string{fp}, candidateFps...)
		}

		allMatchedTxs, err := queryFingerprintMatches(
			ctx, tx, familyID, accountID, candidateFps, st.BookingStatus, legacyPendingFp, st.AccountAmountMinor,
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
			if !isSaneLifecycleTimestamp(st.TransactionTime) || (st.SettledTime != nil && !isSaneLifecycleTimestamp(*st.SettledTime)) {
				st.DuplicateStatus = DuplicateStatusPotential
				st.ResolutionAction = ResolutionActionPending
				st.MatchedExistingTxID = nil
				staged[i] = st
				continue
			}

			clearingTime := st.TransactionTime.UTC()
			if st.SettledTime != nil && !st.SettledTime.IsZero() {
				clearingTime = st.SettledTime.UTC()
			}

			pRows, err := tx.Query(ctx, `
				SELECT bt.id, bt.transaction_time, bt.account_amount_minor, bt.amount_minor, bt.currency, bt.raw_description, bt.merchant_name, bt.mcc, bt.external_id,
				       COALESCE(bt.card_mask, c.masked_pan) AS effective_card_mask
				FROM public.bank_transactions bt
				LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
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

			var candidates []PendingMatchCandidate
			for pRows.Next() {
				var cid uuid.UUID
				var cTime time.Time
				var cAmount int64
				var cOpAmount int64
				var cCurrency string
				var cRawDesc string
				var cMerchant *string
				var cMCC *int
				var cExtID *string
				var cCardMask *string
				if err := pRows.Scan(&cid, &cTime, &cAmount, &cOpAmount, &cCurrency, &cRawDesc, &cMerchant, &cMCC, &cExtID, &cCardMask); err != nil {
					pRows.Close()
					return nil, fmt.Errorf("failed to scan pending settlement candidate for row %d: %w", r.RowIndex, err)
				}
				if claimedExistingIDs[cid] {
					continue
				}
				if !isWithinLifecycleTimeWindow(cTime, st.TransactionTime, st.SettledTime, true) {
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
				// Card mask check: contradictory masks never auto-settle; missing card mask on one side
				// of a multi-card account forces manual review instead of unrestricted wildcarding.
				cardOK, cardAmbiguous := evaluateCardMaskCompatibility(st.CardMask, cCardMask, multiCardAccount)
				if !cardOK && !cardAmbiguous {
					continue
				}

				// Conservative merchant identity & eligibility evaluation
				ev := EvaluateMerchantMatch(st.MerchantName, st.RawDescription, cMerchant, cRawDesc)
				if ev.Classification == MerchantContradictory {
					continue
				}
				amountInBounds := isSettlementAmountWithinBounds(
					cAmount, st.AccountAmountMinor, st.AccountCurrency, st.AccountCurrency,
					cOpAmount, st.AmountMinor, cCurrency, st.Currency,
					cMCC, st.MCC,
				)
				candidates = append(candidates, PendingMatchCandidate{
					ID:                   cid,
					AmountMinor:          cAmount,
					IsExactAmount:        (cAmount == st.AccountAmountMinor && cOpAmount == st.AmountMinor),
					Confidence:           ev.Classification,
					CardAmbiguous:        cardAmbiguous,
					AutoSettleIneligible: !ev.AutoSettleEligible || !amountInBounds,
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

		// 5. Priority 4: Fuzzy & Cross-Source Candidate Match (exact amount & currency within +/- 3 days)
		clearingTime := st.TransactionTime.UTC()
		if st.SettledTime != nil && !st.SettledTime.IsZero() {
			clearingTime = st.SettledTime.UTC()
		}

		fRows, err := tx.Query(ctx, `
			SELECT id, external_id, raw_description, transaction_time, posted_time
			FROM public.bank_transactions
			WHERE family_id = $1
			  AND account_id = $2
			  AND booking_status = 'posted'
			  AND account_amount_minor = $3
			  AND UPPER(account_currency) = UPPER($4)
			  AND transaction_time BETWEEN ($5::TIMESTAMPTZ - INTERVAL '3 days') AND ($5::TIMESTAMPTZ + INTERVAL '3 days')
			ORDER BY ABS(EXTRACT(EPOCH FROM (transaction_time - $5::TIMESTAMPTZ))) ASC, id ASC
		`, familyID, accountID, st.AccountAmountMinor, st.AccountCurrency, clearingTime)
		if err != nil {
			return nil, fmt.Errorf("failed to query fuzzy duplicate candidates for row %d: %w", r.RowIndex, err)
		}
		type fuzzyCandidate struct {
			id         uuid.UUID
			extID      *string
			rawDesc    string
			txTime     time.Time
			postedTime *time.Time
		}
		var eligible []fuzzyCandidate
		for fRows.Next() {
			var cand fuzzyCandidate
			if err := fRows.Scan(&cand.id, &cand.extID, &cand.rawDesc, &cand.txTime, &cand.postedTime); err != nil {
				fRows.Close()
				return nil, fmt.Errorf("failed to scan fuzzy duplicate candidate for row %d: %w", r.RowIndex, err)
			}
			if externalIDsConflict(st.SourceExternalID, cand.extID) {
				continue
			}
			if !claimedExistingIDs[cand.id] {
				eligible = append(eligible, cand)
			}
		}
		if err := fRows.Err(); err != nil {
			fRows.Close()
			return nil, fmt.Errorf("error iterating fuzzy duplicate candidates for row %d: %w", r.RowIndex, err)
		}
		fRows.Close()

		// Pass 1: Cross-source exact timestamp (±2s) + comment-stripped description match
		for _, cand := range eligible {
			if !domain.DescriptionsMatchCrossSource(cand.rawDesc, st.RawDescription) {
				continue
			}
			txDiff := cand.txTime.UTC().Sub(st.TransactionTime.UTC())
			if txDiff < 0 {
				txDiff = -txDiff
			}
			postedMatch := false
			if cand.postedTime != nil && st.SettledTime != nil && !st.SettledTime.IsZero() {
				pDiff := cand.postedTime.UTC().Sub(st.SettledTime.UTC())
				if pDiff < 0 {
					pDiff = -pDiff
				}
				postedMatch = pDiff <= 2*time.Second
			}
			if txDiff <= 2*time.Second || postedMatch {
				candID := cand.id
				claimedExistingIDs[candID] = true
				st.DuplicateStatus = DuplicateStatusConfirmed
				st.ResolutionAction = ResolutionActionSkipDuplicate
				st.MatchedExistingTxID = &candID
				break
			}
		}
		// Pass 2: Remaining fuzzy candidates within ±3d (different description, or cross-source external-ID row) require explicit user review.
		// Identical descriptions with no external_id at distinct timestamps (>2s apart) remain legitimate independent purchases.
		if st.MatchedExistingTxID == nil {
			for _, cand := range eligible {
				isDifferentDesc := domain.CanonicalizeDescription(cand.rawDesc) != domain.CanonicalizeDescription(st.RawDescription)
				isCrossSourceExternal := cand.extID != nil && st.SourceExternalID == nil
				if !isDifferentDesc && !isCrossSourceExternal {
					continue
				}
				candID := cand.id
				claimedExistingIDs[candID] = true
				st.DuplicateStatus = DuplicateStatusPotential
				st.ResolutionAction = ResolutionActionPending // Requires explicit user resolution!
				st.MatchedExistingTxID = &candID
				break
			}
		}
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
