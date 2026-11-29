package transfermatch

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const matcherRuleVersion = "stage3.1-conservative-v2"

var (
	sbpPattern              = regexp.MustCompile(`(?i)((?:^|[^\p{L}\p{N}])(сбп|sbp)(?:$|[^\p{L}\p{N}])|систем[аеуы]\s+быстрых\s+платеж|fast\s+payment\s+system)`)
	outgoingTransferPattern = regexp.MustCompile(`(?i)(исходящий\s+перевод|перевод\s+по\s+сбп|перевод\s+сбп|перевод\s+в\s+другой\s+банк|перевод\s+на\s+карт|перевод\s+между\s+своими|перевод\s+на\s+счет|перевод\s+на\s+счёт|оплата\s+карт|погашен[иея]\s*(долг|карт|кредитн)|outgoing\s+transfer|transfer\s+out|internal\s+transfer)`)
	incomingTransferPattern = regexp.MustCompile(`(?i)(входящий\s+перевод|пополнение\s+через\s+сбп|пополнение\s+сбп|пополнение\s+карт|пополнение\s+счета|пополнение\s+счёта|перевод\s+между\s+своими|перевод\s+от\s+|зачисление\s+перевода|incoming\s+transfer|transfer\s+in|internal\s+transfer)`)
	genericTransferPattern  = regexp.MustCompile(`(?i)(перевод|пополнение\s+(карт|счет|счёт|через\s+сбп|сбп)|зачисление\s+перевода|transfer|repayment|(?:^|[^\p{L}\p{N}])(сбп|sbp)(?:$|[^\p{L}\p{N}]))`)
	intraBankOwnAccPattern  = regexp.MustCompile(`(?i)(между\s+своими\s+счет|между\s+счетами|со\s+своего\s+счета|на\s+свой\s+счет|на\s+свой\s+счёт|internal\s+transfer|own\s+account\s+transfer)`)

	// Explicit non-transfer expense/income patterns that MUST NEVER be matched automatically
	// (FINDING-3.1-005): telecom/mobile top-ups, cashback, salary, utilities, loans, subscriptions,
	// marketplace refunds, cash advances, and ATM cash.
	nonTransferExpenseOrIncomePattern = regexp.MustCompile(`(?i)(пополнение\s+(телефон|баланс|связ|мобильн|мтс|билайн|мегафон|теле2|steam|кошельк)|кешбэк|кэшбэк|cashback|зарплат|аванс\s+по\s+зп|salary|payroll|жкх|коммунальн|квартплат|электроэнерг|погашение\s+кредита|оплата\s+кредита|ипотек|loan\s+payment|mortgage|подписк|subscription|возврат\s+(товар|покупк|заказ)|refund|снятие\s+наличн|cash\s*advance|банкомат|atm\s*withdraw)`)
)

// transferNeutralMCCs lists financial/transfer MCCs that are NOT retail merchant purchases,
// but remember: MCC alone NEVER triggers Tier 1 auto-confirmation.
var transferNeutralMCCs = map[int]struct{}{
	4829: {}, // Wire Transfer Money Orders
	6010: {}, // Manual Cash Disbursements
	6011: {}, // Automated Cash Disbursements
	6012: {}, // Financial Institutions
	6051: {}, // Quasi Cash
	6536: {}, // MoneySend Intracountry
	6537: {}, // MoneySend Intercountry
	6538: {}, // MoneySend Funding
	6540: {}, // POI Funding Transactions
}

// isRetailMerchantPurchase enforces the negative constraint from docs/transfer_matcher.md (TC-TR-02)
// and FINDING-3.1-004: any transaction carrying a valid retail merchant MCC (e.g., 5411 groceries,
// 5812 dining) is unconditionally disqualified from automated transfer matching even if operation_type
// claims transfer_out/transfer_in (fail-closed on contradictory metadata).
func isRetailMerchantPurchase(tx CandidateTx) bool {
	if tx.MCC != nil && *tx.MCC >= 1 && *tx.MCC <= 9999 {
		if _, isTransferMCC := transferNeutralMCCs[*tx.MCC]; !isTransferMCC {
			return true
		}
	}
	return false
}

func isNonTransferExpenseOrIncome(tx CandidateTx) bool {
	combined := tx.MerchantName + " " + tx.RawDescription + " " + tx.BankCategory
	return nonTransferExpenseOrIncomePattern.MatchString(combined)
}

func isTransferMCC(mcc *int) bool {
	if mcc == nil {
		return false
	}
	_, ok := transferNeutralMCCs[*mcc]
	return ok
}

func isOutgoingTransferCue(tx CandidateTx) bool {
	if strings.EqualFold(strings.TrimSpace(tx.OperationType), "transfer_out") {
		return true
	}
	text := tx.MerchantName + " " + tx.RawDescription + " " + tx.BankCategory
	return outgoingTransferPattern.MatchString(text)
}

func isIncomingTransferCue(tx CandidateTx) bool {
	if strings.EqualFold(strings.TrimSpace(tx.OperationType), "transfer_in") {
		return true
	}
	text := tx.MerchantName + " " + tx.RawDescription + " " + tx.BankCategory
	return incomingTransferPattern.MatchString(text)
}

func hasGenericTransferCue(tx CandidateTx) bool {
	op := strings.ToLower(strings.TrimSpace(tx.OperationType))
	if op == "transfer_out" || op == "transfer_in" {
		return true
	}
	text := tx.MerchantName + " " + tx.RawDescription + " " + tx.BankCategory
	return genericTransferPattern.MatchString(text)
}

func hasSBPReciprocalEvidence(src, dst CandidateTx) bool {
	srcText := src.MerchantName + " " + src.RawDescription + " " + src.BankCategory
	dstText := dst.MerchantName + " " + dst.RawDescription + " " + dst.BankCategory
	if !sbpPattern.MatchString(srcText) || !sbpPattern.MatchString(dstText) {
		return false
	}
	return isOutgoingTransferCue(src) && isIncomingTransferCue(dst)
}

func hasIntraBankInternalEvidence(src, dst CandidateTx) bool {
	if src.BankConnectionID == nil || dst.BankConnectionID == nil {
		return false
	}
	if *src.BankConnectionID != *dst.BankConnectionID {
		return false
	}
	srcText := src.MerchantName + " " + src.RawDescription + " " + src.BankCategory
	dstText := dst.MerchantName + " " + dst.RawDescription + " " + dst.BankCategory
	return intraBankOwnAccPattern.MatchString(srcText) && intraBankOwnAccPattern.MatchString(dstText)
}

func isValidTimestamp(t time.Time) bool {
	return !t.IsZero() && t.Year() >= 1970 && t.Year() <= 2200
}

func isEligibleForAutomatedMatching(tx CandidateTx) bool {
	// Only settled/posted operations with valid non-zero timestamps participate in automated matching.
	// Pending holds and cancelled reversals are strictly excluded.
	if !strings.EqualFold(strings.TrimSpace(tx.BookingStatus), "posted") {
		return false
	}
	if tx.AccountAmountMinor == 0 {
		return false
	}
	// Fail closed on missing, zero, or invalid timestamps (FINDING-3.1-007)
	if !isValidTimestamp(tx.TransactionTime) {
		return false
	}
	if tx.PostedTime != nil && !isValidTimestamp(*tx.PostedTime) {
		return false
	}
	// Exclude refunds, fees, ATM cash, card checks, and linked refund/reversal adjustments
	op := strings.ToLower(strings.TrimSpace(tx.OperationType))
	switch op {
	case "refund", "fee", "atm_cash", "card_check":
		return false
	}
	if tx.RelatedBankTransactionID != nil {
		return false
	}
	if IsCreditCardFeeOrInterest(tx) {
		return false
	}
	if isRetailMerchantPurchase(tx) {
		return false
	}
	if isNonTransferExpenseOrIncome(tx) {
		return false
	}
	return true
}

func absDuration(a, b time.Time) time.Duration {
	if a.After(b) {
		return a.Sub(b)
	}
	return b.Sub(a)
}

// EvaluatePair evaluates a single (source outflow, destination inflow) pair against the
// conservative multi-tier rules. Returns (match, true) if eligible for Tier 1 or Tier 2,
// or (zero, false) if the pair must remain unmatched (Tier 3 manual pool only).
func EvaluatePair(src, dst CandidateTx, rejectedPairs map[PairKey]struct{}, cfg Config) (CandidateMatch, bool) {
	cfg = cfg.normalized()

	// Hard invariants
	if src.ID == uuid.Nil || dst.ID == uuid.Nil || src.ID == dst.ID {
		return CandidateMatch{}, false
	}
	if src.FamilyID != dst.FamilyID {
		return CandidateMatch{}, false
	}
	if src.AccountID == dst.AccountID {
		return CandidateMatch{}, false
	}
	// Opposite directions strictly required
	if !(src.AccountAmountMinor < 0 && dst.AccountAmountMinor > 0) {
		return CandidateMatch{}, false
	}
	// Strict currency compatibility — cross-currency is NEVER auto-matched or auto-suggested
	srcCur := strings.ToUpper(strings.TrimSpace(src.AccountCurrency))
	dstCur := strings.ToUpper(strings.TrimSpace(dst.AccountCurrency))
	if srcCur == "" || srcCur != dstCur {
		return CandidateMatch{}, false
	}

	// Cheap timestamp & exact integer amount short-circuit BEFORE regex-heavy checks
	if !isValidTimestamp(src.TransactionTime) || !isValidTimestamp(dst.TransactionTime) {
		return CandidateMatch{}, false
	}
	txDelta := absDuration(src.TransactionTime, dst.TransactionTime)
	if txDelta > cfg.Tier2MaxDelta {
		return CandidateMatch{}, false
	}
	srcAbs := absMinorUint64(src.AccountAmountMinor)
	dstAbs := uint64(dst.AccountAmountMinor)
	if srcAbs < dstAbs {
		return CandidateMatch{}, false
	}
	diffUint := srcAbs - dstAbs
	if diffUint > uint64(mathMaxInt64) {
		return CandidateMatch{}, false
	}
	if diffUint > 0 && diffUint > cfg.maxFeeMinor(srcCur, dstAbs) {
		return CandidateMatch{}, false
	}

	if !isEligibleForAutomatedMatching(src) || !isEligibleForAutomatedMatching(dst) {
		return CandidateMatch{}, false
	}

	// Symmetric rejection memory check (TC-TR-08)
	if _, rejected := rejectedPairs[MakePairKey(src.ID, dst.ID)]; rejected {
		return CandidateMatch{}, false
	}

	var postedDeltaSec *int64
	if src.PostedTime != nil && dst.PostedTime != nil {
		pDelta := absDuration(*src.PostedTime, *dst.PostedTime)
		sec := int64(pDelta.Seconds())
		postedDeltaSec = &sec
		// Allow delayed clearing/posting dates up to Tier2MaxDelta (e.g., weekend clearing)
		if pDelta > cfg.Tier2MaxDelta {
			return CandidateMatch{}, false
		}
	}

	feeMinor := int64(diffUint)

	// Credit card repayment specialization (Task 3.3)
	isCCRepay, ccStrongProof, ccEvidence := ClassifyCreditCardRepayment(src, dst)

	// Check reciprocal semantic evidence for Tier 1
	sbpReciprocal := hasSBPReciprocalEvidence(src, dst)
	intraBank := hasIntraBankInternalEvidence(src, dst)

	// Tier 1: Exact Match (auto_confirmed)
	// Requires: exact amount (fee == 0), txDelta <= 30 min, AND mandatory reciprocal semantic proof.
	// MCC alone NEVER triggers Tier 1.
	if feeMinor == 0 && txDelta <= cfg.Tier1MaxDelta && (sbpReciprocal || ccStrongProof || intraBank) {
		var evidence []string
		scenario := ""
		switch {
		case ccStrongProof:
			scenario = "tier1_credit_card_repayment"
			evidence = append(evidence, ccEvidence...)
		case sbpReciprocal:
			scenario = "tier1_sbp_reciprocal"
			evidence = append(evidence, "sbp_reciprocal_signatures")
		case intraBank:
			scenario = "tier1_intrabank_own_accounts"
			evidence = append(evidence, "same_bank_connection", "intrabank_own_account_signatures")
		}
		evidence = append(evidence, "exact_amount", "same_currency", "within_tier1_window")

		return CandidateMatch{
			SourceTxID:            src.ID,
			DestTxID:              dst.ID,
			SourceAccountID:       src.AccountID,
			DestAccountID:         dst.AccountID,
			MatchType:             MatchTypeExact,
			Status:                MatchStatusAutoConfirmed,
			ConfidenceBps:         9800,
			FeeMinor:              0,
			IsCreditCardRepayment: isCCRepay,
			Tier:                  1,
			TimeDelta:             txDelta,
			Explanation: MatchExplanation{
				RuleVersion:           matcherRuleVersion,
				Tier:                  1,
				Scenario:              scenario,
				EvidenceCodes:         evidence,
				Summary:               fmt.Sprintf("Tier 1 exact internal transfer (%s); exact amount %d %s within %ds", scenario, dstAbs, srcCur, int64(txDelta.Seconds())),
				TimeDeltaSeconds:      int64(txDelta.Seconds()),
				PostedDeltaSeconds:    postedDeltaSec,
				AmountDeltaMinor:      0,
				FeeMinor:              0,
				SourceCurrency:        srcCur,
				DestinationCurrency:   dstCur,
				CrossCurrency:         false,
				IsCreditCardRepayment: isCCRepay,
			},
		}, true
	}

	// Conservative guard for Tier 2:
	// Equal amounts alone between two ordinary non-transfer transactions MUST NOT generate a transfer match.
	// At least one side must have explicit transfer/repayment/savings-movement evidence (or transfer MCC / transfer op type).
	hasTransferContext := isCCRepay ||
		hasGenericTransferCue(src) || hasGenericTransferCue(dst) ||
		isTransferMCC(src.MCC) || isTransferMCC(dst.MCC)
	if !hasTransferContext {
		return CandidateMatch{}, false
	}

	// Tier 2B: Transfer Fee Variance
	if feeMinor > 0 {
		maxFee := cfg.maxFeeMinor(srcCur, dstAbs)
		if diffUint > maxFee {
			return CandidateMatch{}, false
		}
		// Require transfer context on at least the outflow or explicit transfer cues
		if !(hasGenericTransferCue(src) || hasGenericTransferCue(dst) || isCCRepay) {
			return CandidateMatch{}, false
		}
		evidence := []string{"same_currency", "within_tier2_window", "fee_within_conservative_cap"}
		if isCCRepay {
			evidence = append(evidence, ccEvidence...)
		}
		if hasGenericTransferCue(src) {
			evidence = append(evidence, "source_transfer_cue")
		}
		if hasGenericTransferCue(dst) {
			evidence = append(evidence, "dest_transfer_cue")
		}
		return CandidateMatch{
			SourceTxID:            src.ID,
			DestTxID:              dst.ID,
			SourceAccountID:       src.AccountID,
			DestAccountID:         dst.AccountID,
			MatchType:             MatchTypeProbable,
			Status:                MatchStatusSuggested,
			ConfidenceBps:         8200,
			FeeMinor:              feeMinor,
			IsCreditCardRepayment: isCCRepay,
			Tier:                  2,
			TimeDelta:             txDelta,
			Explanation: MatchExplanation{
				RuleVersion:           matcherRuleVersion,
				Tier:                  2,
				Scenario:              "tier2b_fee_variance",
				EvidenceCodes:         evidence,
				Summary:               fmt.Sprintf("Tier 2B probable transfer with fee %d %s (delta %ds); requires user confirmation", feeMinor, srcCur, int64(txDelta.Seconds())),
				TimeDeltaSeconds:      int64(txDelta.Seconds()),
				PostedDeltaSeconds:    postedDeltaSec,
				AmountDeltaMinor:      feeMinor,
				FeeMinor:              feeMinor,
				SourceCurrency:        srcCur,
				DestinationCurrency:   dstCur,
				CrossCurrency:         false,
				IsCreditCardRepayment: isCCRepay,
			},
		}, true
	}

	// feeMinor == 0 from here on -> Tier 2A (inter-bank delay) or Tier 2C (unverified evidence)
	scenario := "tier2c_unverified_evidence"
	confidence := 8500
	evidence := []string{"exact_amount", "same_currency"}
	if txDelta > cfg.Tier1MaxDelta {
		scenario = "tier2a_delayed_clearing"
		confidence = 8000
		evidence = append(evidence, "within_tier2_delay_window")
	} else {
		evidence = append(evidence, "within_tier1_window", "missing_reciprocal_proof")
	}
	if isCCRepay {
		evidence = append(evidence, ccEvidence...)
	}
	if isTransferMCC(src.MCC) || isTransferMCC(dst.MCC) {
		evidence = append(evidence, "transfer_mcc_hint_not_proof")
	}
	if hasGenericTransferCue(src) {
		evidence = append(evidence, "source_transfer_cue")
	}
	if hasGenericTransferCue(dst) {
		evidence = append(evidence, "dest_transfer_cue")
	}

	return CandidateMatch{
		SourceTxID:            src.ID,
		DestTxID:              dst.ID,
		SourceAccountID:       src.AccountID,
		DestAccountID:         dst.AccountID,
		MatchType:             MatchTypeProbable,
		Status:                MatchStatusSuggested,
		ConfidenceBps:         confidence,
		FeeMinor:              0,
		IsCreditCardRepayment: isCCRepay,
		Tier:                  2,
		TimeDelta:             txDelta,
		Explanation: MatchExplanation{
			RuleVersion:           matcherRuleVersion,
			Tier:                  2,
			Scenario:              scenario,
			EvidenceCodes:         evidence,
			Summary:               fmt.Sprintf("Tier 2 probable transfer (%s); exact amount %d %s (delta %ds); requires user confirmation", scenario, dstAbs, srcCur, int64(txDelta.Seconds())),
			TimeDeltaSeconds:      int64(txDelta.Seconds()),
			PostedDeltaSeconds:    postedDeltaSec,
			AmountDeltaMinor:      0,
			FeeMinor:              0,
			SourceCurrency:        srcCur,
			DestinationCurrency:   dstCur,
			CrossCurrency:         false,
			IsCreditCardRepayment: isCCRepay,
		},
	}, true
}

const mathMaxInt64 = int64(^uint64(0) >> 1)

// EvaluateCandidates evaluates all candidate outflows and inflows deterministically,
// enforces ambiguity downgrades (never auto-confirming when multiple candidates compete
// for the same source or destination), and resolves strictly 1-to-1 disjoint matches.
func EvaluateCandidates(
	txs []CandidateTx,
	rejectedPairs map[PairKey]struct{},
	cfg Config,
) ([]CandidateMatch, int) {
	cfg = cfg.normalized()

	// Partition into deterministic sorted outflows and inflows
	var outflows, inflows []CandidateTx
	for _, tx := range txs {
		if !isEligibleForAutomatedMatching(tx) {
			continue
		}
		if tx.AccountAmountMinor < 0 {
			outflows = append(outflows, tx)
		} else if tx.AccountAmountMinor > 0 {
			inflows = append(inflows, tx)
		}
	}

	sortCandidateTxs(outflows)
	sortCandidateTxs(inflows)

	// Two-pointer sliding time-window scan over TransactionTime-sorted outflows & inflows.
	// Any pair outside Tier2MaxDelta is guaranteed ineligible, avoiding O(N*M) regex re-evaluation.
	var allPairs []CandidateMatch
	srcDegree := make(map[uuid.UUID]int)
	dstDegree := make(map[uuid.UUID]int)

	winStart := 0
	for _, src := range outflows {
		minTime := src.TransactionTime.Add(-cfg.Tier2MaxDelta)
		maxTime := src.TransactionTime.Add(cfg.Tier2MaxDelta)
		for winStart < len(inflows) && inflows[winStart].TransactionTime.Before(minTime) {
			winStart++
		}
		for j := winStart; j < len(inflows); j++ {
			dst := inflows[j]
			if dst.TransactionTime.After(maxTime) {
				break
			}
			cm, ok := EvaluatePair(src, dst, rejectedPairs, cfg)
			if !ok {
				continue
			}
			allPairs = append(allPairs, cm)
			srcDegree[src.ID]++
			dstDegree[dst.ID]++
		}
	}

	// Conservative Ambiguity Guard:
	// If multiple candidate counterparties compete for the same source OR destination,
	// NEVER auto-confirm; downgrade Tier 1 candidates to Tier 2 'suggested' for user review.
	downgradedCount := 0
	for i := range allPairs {
		sd := srcDegree[allPairs[i].SourceTxID]
		dd := dstDegree[allPairs[i].DestTxID]
		maxDeg := sd
		if dd > maxDeg {
			maxDeg = dd
		}
		if maxDeg > 1 {
			allPairs[i].Explanation.AmbiguousCandidateCount = maxDeg
			allPairs[i].Explanation.EvidenceCodes = append(allPairs[i].Explanation.EvidenceCodes, "ambiguous_multi_candidate_downgrade")
			if allPairs[i].Status == MatchStatusAutoConfirmed {
				allPairs[i].Tier = 2
				allPairs[i].MatchType = MatchTypeProbable
				allPairs[i].Status = MatchStatusSuggested
				allPairs[i].ConfidenceBps = 7500
				allPairs[i].Explanation.Tier = 2
				allPairs[i].Explanation.Scenario = "tier2_ambiguous_multi_candidate"
				allPairs[i].Explanation.Summary = fmt.Sprintf("Downgraded from Tier 1 to suggested due to %d competing candidates; requires user confirmation", maxDeg)
				downgradedCount++
			}
		}
	}

	// Deterministic Maximum-Cardinality Optimal-Weight Bipartite Matching (FINDING-3.1-008):
	// Replaces greedy selection so a locally closest edge can never strand another valid pair
	// (e.g., {(S1,D1), (S1,D2), (S2,D1)} selects {(S1,D2), (S2,D1)} with size 2 instead of size 1),
	// while preserving strict 1-to-1 disjointness and ambiguity downgrades (never auto-confirming
	// any edge touching a multi-candidate node).
	selected := selectOptimalBipartiteMatches(allPairs)
	return selected, downgradedCount
}

// selectOptimalBipartiteMatches computes a deterministic maximum-cardinality, minimum-cost
// 1-to-1 bipartite matching over candidate pairs using exact integer costs and successive
// shortest augmenting paths (Bellman-Ford / SPFA). Zero floating-point arithmetic.
func selectOptimalBipartiteMatches(pairs []CandidateMatch) []CandidateMatch {
	if len(pairs) == 0 {
		return nil
	}

	// Fast-path isolated 1-to-1 pairs (degree 1 on both endpoints): they are guaranteed
	// to belong to every maximum-cardinality matching with zero flow-graph overhead.
	srcDeg := make(map[uuid.UUID]int, len(pairs))
	dstDeg := make(map[uuid.UUID]int, len(pairs))
	for _, p := range pairs {
		srcDeg[p.SourceTxID]++
		dstDeg[p.DestTxID]++
	}

	var selected []CandidateMatch
	var contested []CandidateMatch
	for _, p := range pairs {
		if srcDeg[p.SourceTxID] == 1 && dstDeg[p.DestTxID] == 1 {
			selected = append(selected, p)
		} else {
			contested = append(contested, p)
		}
	}

	if len(contested) == 0 {
		sortSelectedMatches(selected)
		return selected
	}

	// Sort contested pairs into canonical deterministic order first so vertex numbering and
	// tie-breaking are completely independent of input slice / SQL row order.
	sorted := make([]CandidateMatch, len(contested))
	copy(sorted, contested)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Tier != b.Tier {
			return a.Tier < b.Tier
		}
		if a.ConfidenceBps != b.ConfidenceBps {
			return a.ConfidenceBps > b.ConfidenceBps
		}
		if a.TimeDelta != b.TimeDelta {
			return a.TimeDelta < b.TimeDelta
		}
		if a.FeeMinor != b.FeeMinor {
			return a.FeeMinor < b.FeeMinor
		}
		if cmp := bytes.Compare(a.SourceTxID[:], b.SourceTxID[:]); cmp != 0 {
			return cmp < 0
		}
		return bytes.Compare(a.DestTxID[:], b.DestTxID[:]) < 0
	})

	// Canonical vertex sets for left (sources) and right (destinations) sorted by UUID bytes
	leftSet := make(map[uuid.UUID]struct{})
	rightSet := make(map[uuid.UUID]struct{})
	for _, p := range sorted {
		leftSet[p.SourceTxID] = struct{}{}
		rightSet[p.DestTxID] = struct{}{}
	}
	leftIDs := make([]uuid.UUID, 0, len(leftSet))
	for id := range leftSet {
		leftIDs = append(leftIDs, id)
	}
	sort.Slice(leftIDs, func(i, j int) bool { return bytes.Compare(leftIDs[i][:], leftIDs[j][:]) < 0 })

	rightIDs := make([]uuid.UUID, 0, len(rightSet))
	for id := range rightSet {
		rightIDs = append(rightIDs, id)
	}
	sort.Slice(rightIDs, func(i, j int) bool { return bytes.Compare(rightIDs[i][:], rightIDs[j][:]) < 0 })

	leftIdx := make(map[uuid.UUID]int, len(leftIDs))
	for i, id := range leftIDs {
		leftIdx[id] = i
	}
	rightIdx := make(map[uuid.UUID]int, len(rightIDs))
	for i, id := range rightIDs {
		rightIdx[id] = i
	}

	// Build min-cost max-flow network:
	//   source = 0
	//   left nodes = 1 .. L
	//   right nodes = 1+L .. L+R
	//   sink = 1+L+R
	L, R := len(leftIDs), len(rightIDs)
	srcNode := 0
	sinkNode := 1 + L + R
	numNodes := sinkNode + 1

	// Exact 5-component lexicographic cost tuple (FINDING-3.3-001):
	// Forms a totally ordered abelian group (Z^5, +, <_{lex}), eliminating ordinal-index
	// corruption and bit-scaling bleed-through across multi-edge match sums.
	// Objective hierarchy (subject to maximum cardinality):
	//   1. tier     ASC (Tier 1 beats Tier 2)
	//   2. confLoss ASC (higher ConfidenceBps sum preferred)
	//   3. feeMinor ASC (exact 0-fee / lower total fee preferred)
	//   4. deltaSec ASC (smaller total TimeDelta preferred)
	//   5. tieRank  ASC (deterministic canonical UUID tie-breaker)
	type lexCost struct {
		tier     int64
		confLoss int64
		feeMinor int64
		deltaSec int64
		tieRank  int64
	}
	addCost := func(a, b lexCost) lexCost {
		return lexCost{
			tier:     a.tier + b.tier,
			confLoss: a.confLoss + b.confLoss,
			feeMinor: a.feeMinor + b.feeMinor,
			deltaSec: a.deltaSec + b.deltaSec,
			tieRank:  a.tieRank + b.tieRank,
		}
	}
	negCost := func(a lexCost) lexCost {
		return lexCost{
			tier:     -a.tier,
			confLoss: -a.confLoss,
			feeMinor: -a.feeMinor,
			deltaSec: -a.deltaSec,
			tieRank:  -a.tieRank,
		}
	}
	lessCost := func(a, b lexCost) bool {
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.confLoss != b.confLoss {
			return a.confLoss < b.confLoss
		}
		if a.feeMinor != b.feeMinor {
			return a.feeMinor < b.feeMinor
		}
		if a.deltaSec != b.deltaSec {
			return a.deltaSec < b.deltaSec
		}
		return a.tieRank < b.tieRank
	}

	type flowEdge struct {
		to, rev, cap int
		cost         lexCost
		pairIdx      int // index into sorted (-1 for non-pair edges)
	}
	adj := make([][]flowEdge, numNodes)
	addEdge := func(u, v, cap int, cost lexCost, pairIdx int) {
		adj[u] = append(adj[u], flowEdge{to: v, rev: len(adj[v]), cap: cap, cost: cost, pairIdx: pairIdx})
		adj[v] = append(adj[v], flowEdge{to: u, rev: len(adj[u]) - 1, cap: 0, cost: negCost(cost), pairIdx: -1})
	}

	zeroCost := lexCost{}
	for i := 0; i < L; i++ {
		addEdge(srcNode, 1+i, 1, zeroCost, -1)
	}
	for j := 0; j < R; j++ {
		addEdge(1+L+j, sinkNode, 1, zeroCost, -1)
	}

	for idx, p := range sorted {
		u := 1 + leftIdx[p.SourceTxID]
		v := 1 + L + rightIdx[p.DestTxID]
		cost := lexCost{
			tier:     int64(p.Tier),
			confLoss: int64(10000 - p.ConfidenceBps),
			feeMinor: p.FeeMinor,
			deltaSec: int64(p.TimeDelta.Seconds()),
			tieRank:  int64(idx),
		}
		addEdge(u, v, 1, cost, idx)
	}

	infCost := lexCost{tier: int64(1 << 60)}
	dist := make([]lexCost, numNodes)
	parentNode := make([]int, numNodes)
	parentEdge := make([]int, numNodes)
	inQueue := make([]bool, numNodes)
	queue := make([]int, 0, numNodes*2)

	for {
		for i := 0; i < numNodes; i++ {
			dist[i] = infCost
			parentNode[i] = -1
			parentEdge[i] = -1
			inQueue[i] = false
		}
		dist[srcNode] = zeroCost
		queue = queue[:0]
		queue = append(queue, srcNode)
		inQueue[srcNode] = true

		for head := 0; head < len(queue); head++ {
			u := queue[head]
			inQueue[u] = false
			for ei, e := range adj[u] {
				if e.cap > 0 {
					cand := addCost(dist[u], e.cost)
					if lessCost(cand, dist[e.to]) {
						dist[e.to] = cand
						parentNode[e.to] = u
						parentEdge[e.to] = ei
						if !inQueue[e.to] {
							queue = append(queue, e.to)
							inQueue[e.to] = true
						}
					}
				}
			}
		}

		if parentNode[sinkNode] == -1 {
			break // Maximum cardinality reached
		}

		// Augment 1 unit along shortest path
		for cur := sinkNode; cur != srcNode; cur = parentNode[cur] {
			p := parentNode[cur]
			ei := parentEdge[cur]
			rev := adj[p][ei].rev
			adj[p][ei].cap--
			adj[cur][rev].cap++
		}
	}

	// Collect matched pairs from contested components in canonical order
	for i := 0; i < L; i++ {
		u := 1 + i
		for _, e := range adj[u] {
			if e.pairIdx >= 0 && e.cap == 0 {
				selected = append(selected, sorted[e.pairIdx])
			}
		}
	}

	sortSelectedMatches(selected)
	return selected
}

func sortSelectedMatches(selected []CandidateMatch) {
	sort.Slice(selected, func(i, j int) bool {
		a, b := selected[i], selected[j]
		if a.Tier != b.Tier {
			return a.Tier < b.Tier
		}
		if cmp := bytes.Compare(a.SourceTxID[:], b.SourceTxID[:]); cmp != 0 {
			return cmp < 0
		}
		return bytes.Compare(a.DestTxID[:], b.DestTxID[:]) < 0
	})
}

func sortCandidateTxs(txs []CandidateTx) {
	sort.Slice(txs, func(i, j int) bool {
		if !txs[i].TransactionTime.Equal(txs[j].TransactionTime) {
			return txs[i].TransactionTime.Before(txs[j].TransactionTime)
		}
		return bytes.Compare(txs[i].ID[:], txs[j].ID[:]) < 0
	})
}
