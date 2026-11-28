package statement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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

var merchantStopWords = map[string]struct{}{
	// Legal entities
	"ooo": {}, "zao": {}, "pao": {}, "oao": {}, "ao": {}, "ip": {},
	"llc": {}, "ltd": {}, "inc": {}, "corp": {}, "gmbh": {}, "co": {}, "cjsc": {}, "pjsc": {},
	// Locations
	"moscow": {}, "moskva": {}, "msk": {}, "spb": {}, "sankt": {}, "peterburg": {},
	"rus": {}, "ru": {}, "rf": {}, "city": {}, "russia": {}, "rossiya": {},
	// Channels & generic transaction words
	"card": {}, "karta": {}, "kartoy": {}, "retail": {}, "pos": {}, "ecom": {}, "atm": {},
	"cafe": {}, "kafe": {}, "shop": {}, "magazin": {}, "store": {}, "bar": {},
	"pay": {}, "online": {}, "oplata": {}, "pokupka": {}, "sbp": {}, "bank": {}, "market": {},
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
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// NormalizeForMatching converts text to lowercased, transliterated, normalized Latin string.
func NormalizeForMatching(text string) string {
	s := strings.ToLower(text)
	s = TransliterateRussianToLatin(s)
	s = strings.ReplaceAll(s, "x", "ks")
	return s
}

// TokenizeSignificantMerchant extracts normalized, transliterated non-stop-word tokens.
func TokenizeSignificantMerchant(text string) map[string]struct{} {
	norm := NormalizeForMatching(text)
	f := strings.FieldsFunc(norm, func(r rune) bool {
		return r < 'a' || (r > 'z' && (r < '0' || r > '9'))
	})
	tokens := make(map[string]struct{})
	for _, tok := range f {
		if len(tok) < 2 {
			continue
		}
		if _, isStop := merchantStopWords[tok]; !isStop {
			tokens[tok] = struct{}{}
		}
	}
	return tokens
}

// AllTokensExtract extracts all tokens without stop-word filtering (minimum 2 chars).
func AllTokensExtract(text string) map[string]struct{} {
	norm := NormalizeForMatching(text)
	f := strings.FieldsFunc(norm, func(r rune) bool {
		return r < 'a' || (r > 'z' && (r < '0' || r > '9'))
	})
	tokens := make(map[string]struct{})
	for _, tok := range f {
		if len(tok) >= 2 {
			tokens[tok] = struct{}{}
		}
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

// TokenizeMerchant splits text into meaningful lowercase tokens (filtering tiny punctuation and noise).
func TokenizeMerchant(text string) map[string]struct{} {
	tokens := make(map[string]struct{})
	f := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == ',' || r == '.' || r == '-' || r == '_' ||
			r == '/' || r == '\\' || r == '*' || r == '"' || r == '\'' || r == '«' || r == '»' || r == ':'
	})
	for _, tok := range f {
		if len(tok) >= 2 { // filter out single-char noise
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

// isCrossScript reports whether one string uses Cyrillic while the other uses Latin without Cyrillic.
func isCrossScript(a, b string) bool {
	aCyr, aLat := hasCyrillic(a), hasLatin(a)
	bCyr, bLat := hasCyrillic(b), hasLatin(b)
	return (aCyr && !bCyr && bLat) || (bCyr && !aCyr && aLat)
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

// tokensPhoneticallyPlausible checks if any significant token pair across two cross-script sets
// has a strong deterministic phonetic skeleton similarity (>= 65%, integer-only check).
func tokensPhoneticallyPlausible(stTokens, candTokens map[string]struct{}) bool {
	for t1 := range stTokens {
		s1 := phoneticSkeleton(t1)
		if len(s1) < 3 {
			continue
		}
		for t2 := range candTokens {
			s2 := phoneticSkeleton(t2)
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

// ClassifyMerchantMatch evaluates whether staged row merchant/description matches
// an existing candidate pending transaction with confidence classification.
func ClassifyMerchantMatch(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) MerchantMatchClassification {
	stCleanM := CleanMerchantName(stMerchant)
	candCleanM := CleanMerchantName(candMerchant)
	stCleanD := CanonicalizeDescription(stRawDesc)
	candCleanD := CanonicalizeDescription(candRawDesc)

	// Extract significant tokens (excluding stop-words) up front so generic stop-word-only strings
	// (such as "Bar" vs "Bar" or "Cafe" vs "Cafe") are never promoted to exact/normalized auto-matches.
	stTokens := TokenizeSignificantMerchant(stCleanM + " " + stCleanD)
	candTokens := TokenizeSignificantMerchant(candCleanM + " " + candCleanD)

	// 1. Exact string match on merchant or raw description (only when significant non-stop tokens exist)
	if len(stTokens) > 0 && len(candTokens) > 0 {
		if stCleanM != "" && candCleanM != "" && stCleanM == candCleanM {
			return MerchantExactMatch
		}
		if stCleanD != "" && candCleanD != "" && stCleanD == candCleanD {
			return MerchantExactMatch
		}

		// 2. Normalized full string match (transliterated & unified)
		stNormM := NormalizeForMatching(stCleanM)
		candNormM := NormalizeForMatching(candCleanM)
		if stNormM != "" && candNormM != "" && stNormM == candNormM {
			return MerchantNormalizedMatch
		}

		stNormD := NormalizeForMatching(stCleanD)
		candNormD := NormalizeForMatching(candCleanD)
		if stNormD != "" && candNormD != "" && stNormD == candNormD {
			return MerchantNormalizedMatch
		}

		// 3. Whole-token overlap across significant (non-stop-word) tokens
		shared := 0
		for tok := range stTokens {
			if _, ok := candTokens[tok]; ok {
				shared++
			}
		}

		if shared > 0 {
			if shared == len(stTokens) && shared == len(candTokens) {
				return MerchantNormalizedMatch
			}
			return MerchantProbableMatch
		}

		// 4. Cross-script translingual plausibility (e.g. "Ашан"/"Auchan", "Леруа Мерлен"/"Leroy Merlin").
		// Absence of direct transliteration overlap across different scripts does not prove contradiction
		// when phonetic skeletons are plausibly similar -> fail safely to MerchantAmbiguous (manual review).
		stCombined := strings.TrimSpace(stCleanM + " " + stCleanD)
		candCombined := strings.TrimSpace(candCleanM + " " + candCleanD)
		if isCrossScript(stCombined, candCombined) && tokensPhoneticallyPlausible(stTokens, candTokens) {
			return MerchantAmbiguous
		}

		// Same script with 0 shared significant tokens, or cross-script with no phonetic plausibility -> contradictory
		return MerchantContradictory
	}

	// If one has significant tokens and the other has only stop-words or empty text:
	if len(stTokens) > 0 || len(candTokens) > 0 {
		return MerchantContradictory
	}

	// Both have only stop words or are completely empty -> inconclusive (requires user review)
	stAll := AllTokensExtract(stCleanM + " " + stCleanD)
	candAll := AllTokensExtract(candCleanM + " " + candCleanD)
	if len(stAll) == 0 && len(candAll) == 0 {
		return MerchantAmbiguous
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
			return MerchantAmbiguous
		}
	}

	return MerchantContradictory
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

type pendingCandidateInfo struct {
	id            uuid.UUID
	amount        int64
	isExactAmount bool
}

type fingerprintMatchRow struct {
	id                 uuid.UUID
	bookingStatus      string
	accountAmountMinor int64
	rawDescription     string
	transactionTime    time.Time
	matchedCanonical   bool
	matchedManualAlias bool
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
			SELECT bt.id, bt.booking_status, bt.account_amount_minor, bt.raw_description, bt.transaction_time,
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
		// Match canonical posted fingerprint, lifecycle-valid posted/settled/manual aliases,
		// OR strict pre-000017 legacy fallback ONLY when bt is posted, exact amount matches,
		// AND no settled_posted alias exists on bt.
		rows, err = tx.Query(ctx, `
			SELECT bt.id, bt.booking_status, bt.account_amount_minor, bt.raw_description, bt.transaction_time,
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
			          AND fa.alias_type IN ('initial_posted', 'settled_posted', 'manual_alias')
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
	totalBatchFpCount := make(map[string]int)
	for i, r := range rows {
		fp := ComputeImportFingerprint(
			accountID,
			r.BookingStatus,
			r.SettledTime,
			r.TransactionTime,
			r.AccountAmountMinor,
			r.AccountCurrency,
			r.RawDescription,
		)
		rowFingerprints[i] = fp
		totalBatchFpCount[fp]++
	}

	batchFpCount := make(map[string]int)
	claimedExistingIDs := make(map[uuid.UUID]bool)

	for i, r := range rows {
		fp := rowFingerprints[i]
		batchFpCount[fp]++
		occurrenceInBatch := batchFpCount[fp]
		totalInBatchForFp := totalBatchFpCount[fp]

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

		// 1. Priority 1: Match by Source External ID
		if r.SourceExternalID != nil && strings.TrimSpace(*r.SourceExternalID) != "" {
			extID := strings.TrimSpace(*r.SourceExternalID)
			var existingID uuid.UUID
			var existingStatus string
			err := tx.QueryRow(ctx, `
				SELECT id, booking_status FROM public.bank_transactions
				WHERE family_id = $1 AND account_id = $2 AND external_id = $3
				LIMIT 1
			`, familyID, accountID, extID).Scan(&existingID, &existingStatus)
			if err == nil {
				if existingStatus == "posted" {
					st.DuplicateStatus = DuplicateStatusConfirmed
					st.ResolutionAction = ResolutionActionSkipDuplicate
					st.MatchedExistingTxID = &existingID
					staged[i] = st
					continue
				} else if existingStatus == "pending" {
					if st.BookingStatus == "posted" {
						st.DuplicateStatus = DuplicateStatusSettlementUpdate
						st.ResolutionAction = ResolutionActionApplySettlement
						st.MatchedExistingTxID = &existingID
						claimedExistingIDs[existingID] = true
						staged[i] = st
						continue
					} else if st.BookingStatus == "cancelled" {
						st.DuplicateStatus = DuplicateStatusCancellationUpdate
						st.ResolutionAction = ResolutionActionReleasePending
						st.MatchedExistingTxID = &existingID
						claimedExistingIDs[existingID] = true
						staged[i] = st
						continue
					}
				} else if existingStatus == "cancelled" {
					st.DuplicateStatus = DuplicateStatusConfirmed
					st.ResolutionAction = ResolutionActionSkipCancelled
					st.MatchedExistingTxID = &existingID
					staged[i] = st
					continue
				}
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
			if err == nil {
				type cancelCandWithConf struct {
					id            uuid.UUID
					amount        int64
					isExactAmount bool
					confidence    MerchantMatchClassification
				}
				stCard4 := normalizeCardMaskLast4(st.CardMask)
				var cancelCandidates []cancelCandWithConf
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
						continue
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
					// Card mask check
					candCard4 := normalizeCardMaskLast4(cCardMask)
					if stCard4 != "" && candCard4 != "" && stCard4 != candCard4 {
						continue
					}
					conf := ClassifyMerchantMatch(st.MerchantName, st.RawDescription, cMerchant, cRawDesc)
					if conf == MerchantContradictory {
						continue
					}
					cancelCandidates = append(cancelCandidates, cancelCandWithConf{
						id:            cid,
						amount:        cAmount,
						isExactAmount: (cAmount == st.AccountAmountMinor),
						confidence:    conf,
					})
				}
				cRows.Close()

				if len(cancelCandidates) == 1 {
					cand := cancelCandidates[0]
					if cand.confidence >= MerchantProbableMatch {
						claimedExistingIDs[cand.id] = true
						st.DuplicateStatus = DuplicateStatusCancellationUpdate
						st.ResolutionAction = ResolutionActionReleasePending
						st.MatchedExistingTxID = &cand.id
						staged[i] = st
						continue
					} else {
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					}
				} else if len(cancelCandidates) > 1 {
					var exactCancel []cancelCandWithConf
					for _, c := range cancelCandidates {
						if c.isExactAmount && c.confidence >= MerchantNormalizedMatch {
							exactCancel = append(exactCancel, c)
						}
					}
					if len(exactCancel) == 1 {
						cand := exactCancel[0]
						claimedExistingIDs[cand.id] = true
						st.DuplicateStatus = DuplicateStatusCancellationUpdate
						st.ResolutionAction = ResolutionActionReleasePending
						st.MatchedExistingTxID = &cand.id
						staged[i] = st
						continue
					}
					st.DuplicateStatus = DuplicateStatusPotential
					st.ResolutionAction = ResolutionActionPending
					st.MatchedExistingTxID = nil
					staged[i] = st
					continue
				}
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

		matchedTxs, err := queryFingerprintMatches(
			ctx, tx, familyID, accountID, fp, st.BookingStatus, legacyPendingFp, st.AccountAmountMinor,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to query fingerprint multiplicity: %w", err)
		}

		dbFpCount := len(matchedTxs)
		if occurrenceInBatch <= dbFpCount {
			if dbFpCount == 1 {
				// Unambiguous single existing transaction match
				matchedID := matchedTxs[0].id
				st.DuplicateStatus = DuplicateStatusConfirmed
				st.ResolutionAction = ResolutionActionSkipDuplicate
				st.MatchedExistingTxID = &matchedID
				staged[i] = st
				continue
			}

			// Multiple existing transactions share this fingerprint.
			// Only auto-deduplicate when they are homogeneous multiplicity siblings AND the batch accounts
			// for all existing copies (no arbitrary selection among distinct or colliding transactions).
			if isHomogeneousMultiplicity(matchedTxs) && totalInBatchForFp >= dbFpCount {
				matchedID := matchedTxs[occurrenceInBatch-1].id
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
			if err == nil {
				type candWithConf struct {
					id            uuid.UUID
					amount        int64
					isExactAmount bool
					confidence    MerchantMatchClassification
				}
				stCard4 := normalizeCardMaskLast4(st.CardMask)
				var candidates []candWithConf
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
						continue
					}
					if claimedExistingIDs[cid] {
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
					// Card mask check: different card masks on the same account cannot auto-settle
					candCard4 := normalizeCardMaskLast4(cCardMask)
					if stCard4 != "" && candCard4 != "" && stCard4 != candCard4 {
						continue
					}
					// Merchant compatibility check with classification
					conf := ClassifyMerchantMatch(st.MerchantName, st.RawDescription, cMerchant, cRawDesc)
					if conf == MerchantContradictory {
						continue
					}
					candidates = append(candidates, candWithConf{
						id:            cid,
						amount:        cAmount,
						isExactAmount: (cAmount == st.AccountAmountMinor),
						confidence:    conf,
					})
				}
				pRows.Close()

				if len(candidates) > 0 {
					var highConf []candWithConf
					var probConf []candWithConf
					var ambigConf []candWithConf
					for _, c := range candidates {
						switch {
						case c.confidence >= MerchantNormalizedMatch:
							highConf = append(highConf, c)
						case c.confidence == MerchantProbableMatch:
							probConf = append(probConf, c)
						case c.confidence == MerchantAmbiguous:
							ambigConf = append(ambigConf, c)
						}
					}

					// Case 1: High confidence candidates exist
					if len(highConf) == 1 && len(probConf) == 0 && len(ambigConf) == 0 {
						cand := highConf[0]
						claimedExistingIDs[cand.id] = true
						st.DuplicateStatus = DuplicateStatusSettlementUpdate
						st.ResolutionAction = ResolutionActionApplySettlement
						st.MatchedExistingTxID = &cand.id
						staged[i] = st
						continue
					} else if len(highConf) == 1 && len(probConf) == 0 {
						// Single high-confidence candidate dominates lower-confidence ambiguous candidates
						cand := highConf[0]
						claimedExistingIDs[cand.id] = true
						st.DuplicateStatus = DuplicateStatusSettlementUpdate
						st.ResolutionAction = ResolutionActionApplySettlement
						st.MatchedExistingTxID = &cand.id
						staged[i] = st
						continue
					} else if len(highConf) > 1 {
						// Multiple high confidence: auto-settle only if exactly one has exact amount
						var exactHigh []candWithConf
						for _, c := range highConf {
							if c.isExactAmount {
								exactHigh = append(exactHigh, c)
							}
						}
						if len(exactHigh) == 1 {
							cand := exactHigh[0]
							claimedExistingIDs[cand.id] = true
							st.DuplicateStatus = DuplicateStatusSettlementUpdate
							st.ResolutionAction = ResolutionActionApplySettlement
							st.MatchedExistingTxID = &cand.id
							staged[i] = st
							continue
						}
						// Multiple plausible candidates -> fail closed into manual review (never pick arbitrarily)
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					}

					// Case 2: No high confidence, but probable candidates exist
					if len(probConf) == 1 {
						cand := probConf[0]
						if cand.isExactAmount && len(ambigConf) == 0 {
							// Exact amount with single probable merchant match -> auto settle
							claimedExistingIDs[cand.id] = true
							st.DuplicateStatus = DuplicateStatusSettlementUpdate
							st.ResolutionAction = ResolutionActionApplySettlement
							st.MatchedExistingTxID = &cand.id
							staged[i] = st
							continue
						}
						// Amount changed or competing ambiguous candidates -> flag for user review
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					} else if len(probConf) > 1 {
						var exactProb []candWithConf
						for _, c := range probConf {
							if c.isExactAmount {
								exactProb = append(exactProb, c)
							}
						}
						if len(exactProb) == 1 && len(ambigConf) == 0 {
							cand := exactProb[0]
							claimedExistingIDs[cand.id] = true
							st.DuplicateStatus = DuplicateStatusSettlementUpdate
							st.ResolutionAction = ResolutionActionApplySettlement
							st.MatchedExistingTxID = &cand.id
							staged[i] = st
							continue
						}
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					}

					// Case 3: Only ambiguous candidates exist (e.g., translingual Ашан/Auchan) ->
					// NEVER auto-settle and NEVER silently commit as new! Require user review.
					if len(ambigConf) > 0 {
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending
						st.MatchedExistingTxID = nil
						staged[i] = st
						continue
					}
				}
			}
		}

		// 5. Priority 4: Fuzzy Candidate Match (Similar amount and date window +/- 3 days, different description)
		clearingTime := st.TransactionTime.UTC()
		if st.SettledTime != nil && !st.SettledTime.IsZero() {
			clearingTime = st.SettledTime.UTC()
		}

		fRows, err := tx.Query(ctx, `
			SELECT id FROM public.bank_transactions
			WHERE family_id = $1
			  AND account_id = $2
			  AND booking_status = 'posted'
			  AND account_amount_minor = $3
			  AND transaction_time BETWEEN ($4::TIMESTAMPTZ - INTERVAL '3 days') AND ($4::TIMESTAMPTZ + INTERVAL '3 days')
			  AND raw_description != $5
			ORDER BY ABS(EXTRACT(EPOCH FROM (transaction_time - $4::TIMESTAMPTZ))) ASC
		`, familyID, accountID, st.AccountAmountMinor, clearingTime, st.RawDescription)
		if err == nil {
			for fRows.Next() {
				var candidateID uuid.UUID
				if err := fRows.Scan(&candidateID); err == nil {
					if !claimedExistingIDs[candidateID] {
						claimedExistingIDs[candidateID] = true
						st.DuplicateStatus = DuplicateStatusPotential
						st.ResolutionAction = ResolutionActionPending // Requires explicit user resolution!
						st.MatchedExistingTxID = &candidateID
						break
					}
				}
			}
			fRows.Close()
			if st.MatchedExistingTxID != nil {
				staged[i] = st
				continue
			}
		}

		// 6. Default: Strictly New Transaction
		st.DuplicateStatus = DuplicateStatusNew
		st.ResolutionAction = ResolutionActionCommit
		staged[i] = st
	}

	return staged, nil
}
