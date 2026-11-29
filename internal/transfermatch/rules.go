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

const matcherRuleVersion = "stage3-conservative-v1"

var (
	sbpPattern              = regexp.MustCompile(`(?i)((?:^|[^\p{L}\p{N}])(сбп|sbp)(?:$|[^\p{L}\p{N}])|систем[аеуы]\s+быстрых\s+платеж|fast\s+payment\s+system)`)
	outgoingTransferPattern = regexp.MustCompile(`(?i)(исходящий\s+перевод|перевод\s+по\s+сбп|перевод\s+сбп|перевод\s+в\s+другой\s+банк|перевод\s+на\s+карт|перевод\s+между\s+своими|перевод\s+на\s+счет|перевод\s+на\s+счёт|оплата\s+карт|погашен|outgoing\s+transfer|transfer\s+out|internal\s+transfer)`)
	incomingTransferPattern = regexp.MustCompile(`(?i)(входящий\s+перевод|пополнение\s+через\s+сбп|пополнение\s+сбп|пополнение\s+карт|пополнение\s+счета|пополнение\s+счёта|перевод\s+между\s+своими|перевод\s+от\s+|зачисление\s+перевода|incoming\s+transfer|transfer\s+in|internal\s+transfer)`)
	genericTransferPattern  = regexp.MustCompile(`(?i)(перевод|пополнение|зачисление|transfer|repayment|сбп|sbp)`)
	intraBankOwnAccPattern  = regexp.MustCompile(`(?i)(между\s+своими\s+счет|между\s+счетами|со\s+своего\s+счета|на\s+свой\s+счет|на\s+свой\s+счёт|internal\s+transfer|own\s+account\s+transfer)`)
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

// isRetailMerchantPurchase enforces the negative constraint from docs/transfer_matcher.md (TC-TR-02):
// ordinary retail merchant purchases (e.g., MCC 5411 groceries, 5812 dining) MUST NEVER be
// matched as internal transfers even when amounts and timestamps coincide.
func isRetailMerchantPurchase(tx CandidateTx) bool {
	op := strings.ToLower(strings.TrimSpace(tx.OperationType))
	if op == "transfer_out" || op == "transfer_in" {
		return false
	}
	if tx.MCC != nil && *tx.MCC >= 1 && *tx.MCC <= 9999 {
		if _, isTransferMCC := transferNeutralMCCs[*tx.MCC]; !isTransferMCC {
			return true
		}
	}
	return false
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

func isEligibleForAutomatedMatching(tx CandidateTx) bool {
	// Only settled/posted operations participate in automated matching.
	// Pending holds and cancelled reversals are strictly excluded.
	if !strings.EqualFold(strings.TrimSpace(tx.BookingStatus), "posted") {
		return false
	}
	if tx.AccountAmountMinor == 0 {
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
	if !isEligibleForAutomatedMatching(src) || !isEligibleForAutomatedMatching(dst) {
		return CandidateMatch{}, false
	}

	// Symmetric rejection memory check (TC-TR-08)
	if _, rejected := rejectedPairs[MakePairKey(src.ID, dst.ID)]; rejected {
		return CandidateMatch{}, false
	}

	// Time window check (supporting delayed settlement / different posting dates within Tier2MaxDelta)
	txDelta := absDuration(src.TransactionTime, dst.TransactionTime)
	if txDelta > cfg.Tier2MaxDelta {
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

	// Exact integer minor-unit amount comparison (overflow-safe)
	srcAbs := absMinorUint64(src.AccountAmountMinor)
	dstAbs := uint64(dst.AccountAmountMinor)
	if srcAbs < dstAbs {
		// Inflow cannot exceed outflow for same-currency transfer
		return CandidateMatch{}, false
	}
	diffUint := srcAbs - dstAbs
	if diffUint > uint64(mathMaxInt64) {
		return CandidateMatch{}, false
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

	var allPairs []CandidateMatch
	srcDegree := make(map[uuid.UUID]int)
	dstDegree := make(map[uuid.UUID]int)

	for _, src := range outflows {
		for _, dst := range inflows {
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

	// Total deterministic ranking across all pairs:
	//  1. Tier ASC (1 before 2)
	//  2. ConfidenceBps DESC
	//  3. TimeDelta ASC (closest timestamp first)
	//  4. FeeMinor ASC (exact match preferred over fee variance)
	//  5. SourceTxID bytes ASC
	//  6. DestTxID bytes ASC
	sort.Slice(allPairs, func(i, j int) bool {
		a, b := allPairs[i], allPairs[j]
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

	// Strictly 1-to-1 disjoint greedy assignment
	usedTx := make(map[uuid.UUID]struct{}, len(allPairs)*2)
	selected := make([]CandidateMatch, 0, len(allPairs))
	for _, cm := range allPairs {
		if _, ok := usedTx[cm.SourceTxID]; ok {
			continue
		}
		if _, ok := usedTx[cm.DestTxID]; ok {
			continue
		}
		usedTx[cm.SourceTxID] = struct{}{}
		usedTx[cm.DestTxID] = struct{}{}
		selected = append(selected, cm)
	}

	return selected, downgradedCount
}

func sortCandidateTxs(txs []CandidateTx) {
	sort.Slice(txs, func(i, j int) bool {
		if !txs[i].TransactionTime.Equal(txs[j].TransactionTime) {
			return txs[i].TransactionTime.Before(txs[j].TransactionTime)
		}
		return bytes.Compare(txs[i].ID[:], txs[j].ID[:]) < 0
	})
}
