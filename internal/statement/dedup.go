package statement

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/domain"
)

type MerchantMatchClassification = domain.MerchantMatchClassification

const (
	MerchantContradictory   = domain.MerchantContradictory
	MerchantAmbiguous       = domain.MerchantAmbiguous
	MerchantProbableMatch   = domain.MerchantProbableMatch
	MerchantNormalizedMatch = domain.MerchantNormalizedMatch
	MerchantExactMatch      = domain.MerchantExactMatch
)

type MerchantMatchEvidence = domain.MerchantMatchEvidence

type significantTokenInfo struct {
	norm           string
	hasCyr         bool
	hasLat         bool
	hasMixedScript bool
	isNumeric      bool
}

func TransliterateRussianToLatin(s string) string {
	return domain.TransliterateRussianToLatin(s)
}

func CanonicalizeUnicodeForMatching(text string) string {
	return domain.CanonicalizeUnicodeForMatching(text)
}

func NormalizeForMatching(text string) string {
	return domain.NormalizeForMatching(text)
}

func ExtractSignificantTokenInfos(text string) []significantTokenInfo {
	infos := domain.ExtractSignificantTokenInfos(text)
	out := make([]significantTokenInfo, len(infos))
	for i, inf := range infos {
		out[i] = significantTokenInfo{
			norm:           inf.Norm,
			hasCyr:         inf.HasCyr,
			hasLat:         inf.HasLat,
			hasMixedScript: inf.HasMixedScript,
			isNumeric:      inf.IsNumeric,
		}
	}
	return out
}

func TokenizeSignificantMerchant(text string) map[string]struct{} {
	return domain.TokenizeSignificantMerchant(text)
}

func AllTokensExtract(text string) map[string]struct{} {
	return domain.AllTokensExtract(text)
}

// CanonicalizeDescription normalizes raw transaction description by trimming, lowercasing,
// and collapsing repeated internal whitespace into single spaces.
func CanonicalizeDescription(rawDesc string) string {
	return domain.CanonicalizeDescription(rawDesc)
}

func CleanMerchantName(name *string) string {
	return domain.CleanMerchantName(name)
}

func TokenizeMerchant(text string) map[string]struct{} {
	return domain.TokenizeMerchant(text)
}

func normalizeCardMaskLast4(mask *string) string {
	return domain.NormalizeCardMaskLast4(mask)
}

func EvaluateMerchantMatch(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) MerchantMatchEvidence {
	return domain.EvaluateMerchantMatch(stMerchant, stRawDesc, candMerchant, candRawDesc)
}

func ClassifyMerchantMatch(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) MerchantMatchClassification {
	return domain.ClassifyMerchantMatch(stMerchant, stRawDesc, candMerchant, candRawDesc)
}

func CheckMerchantCompatibility(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) (bool, bool) {
	return domain.CheckMerchantCompatibility(stMerchant, stRawDesc, candMerchant, candRawDesc)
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

type SettlementDecision = domain.SettlementDecision

const (
	SettlementDecisionNone         = domain.SettlementDecisionNone
	SettlementDecisionAutoSettle   = domain.SettlementDecisionAutoSettle
	SettlementDecisionManualReview = domain.SettlementDecisionManualReview
)

type PendingMatchCandidate = domain.PendingMatchCandidate

func SelectPendingSettlementCandidate(candidates []PendingMatchCandidate) (SettlementDecision, *uuid.UUID) {
	return domain.SelectPendingSettlementCandidate(candidates)
}

func SelectPendingCancellationCandidate(candidates []PendingMatchCandidate) (SettlementDecision, *uuid.UUID) {
	return domain.SelectPendingCancellationCandidate(candidates)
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
	merchantName       *string
	rawDescription     string
	transactionTime    time.Time
	matchedCanonical   bool
	matchedManualAlias bool
	matchedAmbiguous   bool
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

// filterValidFingerprintMatches removes claimed IDs, conflicting external IDs, >2s same-status
// clearing-date collisions, and canonically contradictory merchants colliding on generic " - "
// prefix aliases (ADV-71R3-002). Non-contradictory ambiguous matches remain flagged via matchedAmbiguous
// so callers fail closed to manual review rather than silently skipping duplicates.
func filterValidFingerprintMatches(
	allMatched []fingerprintMatchRow,
	bookingStatus string,
	txTime time.Time,
	merchantName *string,
	rawDescription string,
	incomingExternalID *string,
	claimed map[uuid.UUID]bool,
) []fingerprintMatchRow {
	rawMatched := filterConflictingExternalIDs(allMatched, incomingExternalID, claimed)
	var valid []fingerprintMatchRow
	for _, m := range rawMatched {
		if m.matchedManualAlias {
			// Explicit user manual_alias links are never dropped by heuristic merchant filters;
			// Priority 2 always routes matchedManualAlias rows to manual review (Pending, nil match).
			valid = append(valid, m)
			continue
		}
		if m.bookingStatus == bookingStatus && domain.AbsDuration(m.transactionTime, txTime) > 2*time.Second {
			continue
		}
		if m.bookingStatus == bookingStatus {
			compat, conflict := domain.EvaluateSameStatusDuplicateMerchant(merchantName, rawDescription, m.merchantName, m.rawDescription, true)
			if conflict {
				continue
			}
			if !compat {
				m.matchedAmbiguous = true
			}
		} else {
			ev := EvaluateMerchantMatch(merchantName, rawDescription, m.merchantName, m.rawDescription)
			if ev.Classification == MerchantContradictory || ev.HasConflictingTokens {
				continue
			}
			if !ev.AutoSettleEligible || ev.Classification < MerchantProbableMatch {
				m.matchedAmbiguous = true
			}
		}
		valid = append(valid, m)
	}
	return valid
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
			SELECT bt.id, bt.external_id, bt.booking_status, bt.account_amount_minor, bt.merchant_name, bt.raw_description, bt.transaction_time,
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
			SELECT bt.id, bt.external_id, bt.booking_status, bt.account_amount_minor, bt.merchant_name, bt.raw_description, bt.transaction_time,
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
			&m.merchantName,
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
// multiplicity siblings (same status, amount, merchant name, canonical description, transaction time, and canonical/alias origin)
// with no manual alias or ambiguous merchant collision.
func isHomogeneousMultiplicity(matches []fingerprintMatchRow) bool {
	if len(matches) <= 1 {
		return !matches[0].matchedAmbiguous && !matches[0].matchedManualAlias
	}
	base := matches[0]
	baseDesc := CanonicalizeDescription(base.rawDescription)
	baseMerch := CleanMerchantName(base.merchantName)
	if base.matchedManualAlias || base.matchedAmbiguous {
		return false
	}
	for _, m := range matches[1:] {
		if m.matchedManualAlias || m.matchedAmbiguous {
			return false
		}
		if m.bookingStatus != base.bookingStatus ||
			m.accountAmountMinor != base.accountAmountMinor ||
			CleanMerchantName(m.merchantName) != baseMerch ||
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
	lifecycleMinDeltaFromAuth = domain.LifecycleMinDeltaFromAuth
	lifecycleMaxDeltaFromAuth = domain.LifecycleMaxDeltaFromAuth
)

func isTippingEligibleMCCPair(exMCC, stMCC *int) bool {
	return domain.IsTippingEligibleMCCPair(exMCC, stMCC)
}

var errAmbiguousExternalIDMatch = errors.New("multiple existing bank transactions matched external_id")

func isSaneLifecycleTimestamp(t time.Time) bool {
	return domain.IsSaneLifecycleTimestamp(t)
}

func isWithinLifecycleTimeWindow(authTime, incomingTxTime time.Time, incomingSettledTime *time.Time, isSettlement bool) bool {
	return domain.IsWithinLifecycleTimeWindow(authTime, incomingTxTime, incomingSettledTime, isSettlement)
}

func isSettlementAmountWithinBounds(
	exAccountAmount, stAccountAmount int64, exAccountCur, stAccountCur string,
	exOpAmount, stOpAmount int64, exOpCur, stOpCur string,
	exMCC, stMCC *int,
) bool {
	return domain.IsSettlementAmountWithinBounds(
		exAccountAmount, stAccountAmount, exAccountCur, stAccountCur,
		exOpAmount, stOpAmount, exOpCur, stOpCur,
		exMCC, stMCC,
	)
}

func evaluateCardMaskCompatibility(stMask, exMask *string, requireBothIfOnePresent bool) (compatible bool, ambiguous bool) {
	return domain.EvaluateCardMaskCompatibility(stMask, exMask, requireBothIfOnePresent)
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
// justified duplicate of an existing posted bank_transaction (matching financial identity,
// compatible card identity, compatible merchant/description identity, AND content identity
// via canonical fingerprint, verified posted alias, or pre-000017 legacy fallback).
func (ex *externalIDExistingTx) isVerifiedPostedDuplicate(
	accountAmountMinor int64, accountCurrency string,
	amountMinor int64, currency string,
	incomingFp, legacyPendingFp string,
	incomingMerchant *string, incomingRawDesc string,
	incomingCardMask *string, strictOneSidedCard bool,
) bool {
	if ex.bookingStatus != "posted" {
		return false
	}
	if !ex.sameFinancialIdentity(accountAmountMinor, accountCurrency, amountMinor, currency) {
		return false
	}
	cardOK, cardAmbig := evaluateCardMaskCompatibility(incomingCardMask, ex.cardMask, strictOneSidedCard)
	if !cardOK || cardAmbig {
		return false
	}
	compat, conflict := domain.EvaluateSameStatusDuplicateMerchant(incomingMerchant, incomingRawDesc, ex.merchantName, ex.rawDescription, true)
	if conflict || !compat {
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

// isVerifiedPendingDuplicate reports whether an incoming pending row is an exact, semantically
// justified duplicate of an existing pending bank_transaction (matching financial identity,
// compatible card identity, compatible merchant/description identity, AND canonical/alias
// fingerprint identity) (ADV-71R4-003).
func (ex *externalIDExistingTx) isVerifiedPendingDuplicate(
	accountAmountMinor int64, accountCurrency string,
	amountMinor int64, currency string,
	incomingFp string,
	incomingMerchant *string, incomingRawDesc string,
	incomingCardMask *string, strictOneSidedCard bool,
) bool {
	if ex.bookingStatus != "pending" {
		return false
	}
	if !ex.sameFinancialIdentity(accountAmountMinor, accountCurrency, amountMinor, currency) {
		return false
	}
	if ex.fingerprintHash != incomingFp && !ex.hasVerifiedAlias {
		return false
	}
	cardOK, cardAmbig := evaluateCardMaskCompatibility(incomingCardMask, ex.cardMask, strictOneSidedCard)
	if !cardOK || cardAmbig {
		return false
	}
	compat, conflict := domain.EvaluateSameStatusDuplicateMerchant(incomingMerchant, incomingRawDesc, ex.merchantName, ex.rawDescription, true)
	return compat && !conflict
}

// isVerifiedPendingReimportOfPosted reports whether an incoming pending row is a verified
// re-import of the original authorization hold for an already-settled posted transaction.
func (ex *externalIDExistingTx) isVerifiedPendingReimportOfPosted(
	accountAmountMinor int64, accountCurrency string,
	amountMinor int64, currency string,
	incomingFp string,
	incomingMerchant *string, incomingRawDesc string,
	incomingCardMask *string, strictOneSidedCard bool,
) bool {
	if ex.bookingStatus != "posted" {
		return false
	}
	if !ex.sameCurrenciesAndSign(accountAmountMinor, accountCurrency, currency) {
		return false
	}
	cardOK, cardAmbig := evaluateCardMaskCompatibility(incomingCardMask, ex.cardMask, strictOneSidedCard)
	if !cardOK || cardAmbig {
		return false
	}
	ev := EvaluateMerchantMatch(incomingMerchant, incomingRawDesc, ex.merchantName, ex.rawDescription)
	if ev.Classification == MerchantContradictory || ev.HasConflictingTokens {
		return false
	}
	if !ev.AutoSettleEligible || ev.Classification < MerchantProbableMatch {
		if CanonicalizeDescription(incomingRawDesc) != CanonicalizeDescription(ex.rawDescription) ||
			CleanMerchantName(incomingMerchant) != CleanMerchantName(ex.merchantName) {
			return false
		}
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
							st.MerchantName, st.RawDescription,
							st.CardMask, multiCardAccount,
						) {
							claimedExistingIDs[existingID] = true
							st.DuplicateStatus = DuplicateStatusConfirmed
							st.ResolutionAction = ResolutionActionSkipDuplicate
							st.MatchedExistingTxID = &existingID
							staged[i] = st
							continue
						}
						// Financially, card-, or merchant-distinct posted row colliding on external_id -> manual review (fail closed).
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
							st.MerchantName, st.RawDescription,
							st.CardMask, multiCardAccount,
						) {
							claimedExistingIDs[existingID] = true
							st.DuplicateStatus = DuplicateStatusConfirmed
							st.ResolutionAction = ResolutionActionSkipDuplicate
							st.MatchedExistingTxID = &existingID
							staged[i] = st
							continue
						}
						// Pending row with unverified fingerprint/currency/merchant against posted external_id -> manual review.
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
						// - Unclaimed + identical financial/fingerprint/card/merchant identity -> confirmed duplicate hold re-import.
						// - Changed fingerprint/merchant/card/amount/currency or already claimed -> manual review (fail closed).
						if !claimedExistingIDs[existingID] &&
							ex.isVerifiedPendingDuplicate(
								st.AccountAmountMinor, st.AccountCurrency,
								st.AmountMinor, st.Currency,
								fp,
								st.MerchantName, st.RawDescription,
								st.CardMask, multiCardAccount,
							) {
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
					// Only auto-skip when the incoming row is also cancelled with matching financial, card,
					// and merchant identity. An incoming posted or pending row (or conflicting cancelled row)
					// sharing an external_id with an already-cancelled transaction must fail closed into manual review.
					if st.BookingStatus == "cancelled" &&
						ex.sameFinancialIdentity(st.AccountAmountMinor, st.AccountCurrency, st.AmountMinor, st.Currency) {
						cardOK, cardAmbig := evaluateCardMaskCompatibility(st.CardMask, ex.cardMask, multiCardAccount)
						compat, conflict := domain.EvaluateSameStatusDuplicateMerchant(st.MerchantName, st.RawDescription, ex.merchantName, ex.rawDescription, true)
						if cardOK && !cardAmbig && compat && !conflict {
							claimedExistingIDs[existingID] = true
							st.DuplicateStatus = DuplicateStatusConfirmed
							st.ResolutionAction = ResolutionActionSkipCancelled
							st.MatchedExistingTxID = &existingID
							staged[i] = st
							continue
						}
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

		// Exclude already-claimed transactions, external_id conflicts, false same-status
		// fingerprint collisions (>2s apart), and contradictory merchants colliding on generic
		// " - " prefix aliases (ADV-71R3-002).
		matchedTxs := filterValidFingerprintMatches(
			allMatchedTxs, st.BookingStatus, st.TransactionTime, st.MerchantName, st.RawDescription,
			st.SourceExternalID, claimedExistingIDs,
		)

		if len(matchedTxs) > 0 {
			if len(matchedTxs) == 1 {
				// Manual aliases or ambiguous merchants NEVER silently suppress an incoming transaction without review.
				if matchedTxs[0].matchedManualAlias || matchedTxs[0].matchedAmbiguous {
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

			// Count remaining non-cancelled rows in this batch from index i onward that share fp,
			// match status/amount/currency/merchant/description, fall within the strict ±2s TransactionTime
			// window (ADV-71R1-002), and do not conflict with matchedTxs' external_id identity.
			canonStDesc := CanonicalizeDescription(st.RawDescription)
			normStMerch := CleanMerchantName(st.MerchantName)
			normStStatus := strings.ToLower(strings.TrimSpace(st.BookingStatus))
			normStCur := strings.ToUpper(strings.TrimSpace(st.AccountCurrency))
			remainingCompatibleInBatch := 0
			for j := i; j < len(rows); j++ {
				if rowFingerprints[j] != fp {
					continue
				}
				if externalIDsConflict(rows[j].SourceExternalID, st.SourceExternalID) {
					continue
				}
				if strings.ToLower(strings.TrimSpace(rows[j].BookingStatus)) != normStStatus ||
					rows[j].AccountAmountMinor != st.AccountAmountMinor ||
					strings.ToUpper(strings.TrimSpace(rows[j].AccountCurrency)) != normStCur ||
					CleanMerchantName(rows[j].MerchantName) != normStMerch ||
					CanonicalizeDescription(rows[j].RawDescription) != canonStDesc ||
					domain.AbsDuration(rows[j].TransactionTime, st.TransactionTime) > 2*time.Second {
					continue
				}
				remainingCompatibleInBatch++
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
		// Anchor window on authoritative TransactionTime (operation timestamp), never batch SettledTime (ADV-71-001).
		txRefTime := st.TransactionTime.UTC()

		fRows, err := tx.Query(ctx, `
			SELECT id, external_id, merchant_name, raw_description, transaction_time, posted_time
			FROM public.bank_transactions
			WHERE family_id = $1
			  AND account_id = $2
			  AND booking_status = 'posted'
			  AND account_amount_minor = $3
			  AND UPPER(account_currency) = UPPER($4)
			  AND transaction_time BETWEEN ($5::TIMESTAMPTZ - INTERVAL '3 days') AND ($5::TIMESTAMPTZ + INTERVAL '3 days')
			ORDER BY ABS(EXTRACT(EPOCH FROM (transaction_time - $5::TIMESTAMPTZ))) ASC, id ASC
		`, familyID, accountID, st.AccountAmountMinor, st.AccountCurrency, txRefTime)
		if err != nil {
			return nil, fmt.Errorf("failed to query fuzzy duplicate candidates for row %d: %w", r.RowIndex, err)
		}
		type fuzzyCandidate struct {
			id           uuid.UUID
			extID        *string
			merchantName *string
			rawDesc      string
			txTime       time.Time
			postedTime   *time.Time
			txDiff       time.Duration
		}
		var eligible []fuzzyCandidate
		for fRows.Next() {
			var cand fuzzyCandidate
			if err := fRows.Scan(&cand.id, &cand.extID, &cand.merchantName, &cand.rawDesc, &cand.txTime, &cand.postedTime); err != nil {
				fRows.Close()
				return nil, fmt.Errorf("failed to scan fuzzy duplicate candidate for row %d: %w", r.RowIndex, err)
			}
			if externalIDsConflict(st.SourceExternalID, cand.extID) {
				continue
			}
			if !claimedExistingIDs[cand.id] {
				cand.txDiff = domain.AbsDuration(cand.txTime, st.TransactionTime)
				eligible = append(eligible, cand)
			}
		}
		if err := fRows.Err(); err != nil {
			fRows.Close()
			return nil, fmt.Errorf("error iterating fuzzy duplicate candidates for row %d: %w", r.RowIndex, err)
		}
		fRows.Close()

		// Pass 1: Cross-source exact TransactionTime (±2s) + canonical merchant compatibility check.
		// DescriptionsMatchCrossSource alone is NEVER enough to bypass contradictory merchants or
		// generic stopword prefixes (ADV-71R3-002).
		var pass1 []fuzzyCandidate
		for _, cand := range eligible {
			merchOK, _ := domain.EvaluateSameStatusDuplicateMerchant(st.MerchantName, st.RawDescription, cand.merchantName, cand.rawDesc, true)
			if !merchOK {
				continue
			}
			if cand.txDiff <= 2*time.Second {
				pass1 = append(pass1, cand)
			}
		}
		if len(pass1) > 0 {
			sort.SliceStable(pass1, func(a, b int) bool {
				if pass1[a].txDiff != pass1[b].txDiff {
					return pass1[a].txDiff < pass1[b].txDiff
				}
				return pass1[a].id.String() < pass1[b].id.String()
			})
			bestDiff := pass1[0].txDiff
			var bestTier []fuzzyCandidate
			for _, cand := range pass1 {
				if cand.txDiff == bestDiff {
					bestTier = append(bestTier, cand)
				}
			}

			autoSkip := len(bestTier) == 1
			if len(bestTier) > 1 {
				homogeneous := true
				firstDesc := domain.CanonicalizeDescription(bestTier[0].rawDesc)
				firstMerch := CleanMerchantName(bestTier[0].merchantName)
				for _, cand := range bestTier[1:] {
					if domain.CanonicalizeDescription(cand.rawDesc) != firstDesc || CleanMerchantName(cand.merchantName) != firstMerch {
						homogeneous = false
						break
					}
					if externalIDsConflict(bestTier[0].extID, cand.extID) {
						homogeneous = false
						break
					}
				}
				if homogeneous {
					remainingCompatible := 0
					for j := i; j < len(rows); j++ {
						rr := rows[j]
						if strings.ToLower(strings.TrimSpace(rr.BookingStatus)) != "posted" {
							continue
						}
						if rr.AccountAmountMinor != st.AccountAmountMinor || !strings.EqualFold(strings.TrimSpace(rr.AccountCurrency), strings.TrimSpace(st.AccountCurrency)) {
							continue
						}
						if domain.AbsDuration(rr.TransactionTime, st.TransactionTime) > 2*time.Second {
							continue
						}
						if rrCompat, _ := domain.EvaluateSameStatusDuplicateMerchant(rr.MerchantName, rr.RawDescription, st.MerchantName, st.RawDescription, true); !rrCompat {
							continue
						}
						if externalIDsConflict(bestTier[0].extID, rr.SourceExternalID) {
							continue
						}
						remainingCompatible++
					}
					autoSkip = remainingCompatible >= len(bestTier)
				}
			}

			candID := bestTier[0].id
			claimedExistingIDs[candID] = true
			if autoSkip {
				st.DuplicateStatus = DuplicateStatusConfirmed
				st.ResolutionAction = ResolutionActionSkipDuplicate
				st.MatchedExistingTxID = &candID
			} else {
				st.DuplicateStatus = DuplicateStatusPotential
				st.ResolutionAction = ResolutionActionPending
				st.MatchedExistingTxID = &candID
			}
		}
		// Pass 2: Remaining fuzzy candidates within ±3d (different description, or cross-source external-ID row) require explicit user review.
		// Identical descriptions with no external_id at distinct timestamps (>2s apart) remain legitimate independent purchases,
		// and canonically contradictory merchants are never linked as duplicates.
		if st.MatchedExistingTxID == nil {
			for _, cand := range eligible {
				if EvaluateMerchantMatch(st.MerchantName, st.RawDescription, cand.merchantName, cand.rawDesc).Classification == MerchantContradictory {
					continue
				}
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
