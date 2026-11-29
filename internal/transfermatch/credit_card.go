package transfermatch

import (
	"regexp"
	"strings"
)

var (
	// Explicit credit card repayment signatures (Russian and English bank exports).
	ccRepaymentPattern = regexp.MustCompile(`(?i)(оплата\s+карт|погашен[иея]\s*(долг|карт|кредитн)|погашение\s+задолженност|пополнение\s+карт|пополнение\s+кредитн|перевод\s+на\s+карт|перевод\s+между\s+своими|credit\s*card\s*(payment|repayment)|card\s*repayment|pay\s*card)`)

	// Explicit bank fee / interest / annual maintenance signatures that MUST NEVER be
	// classified as credit card repayments (must remain real expenses).
	ccFeeOrInterestPattern = regexp.MustCompile(`(?i)(годовое\s+обслуживан|обслуживание\s+карт|комиссия\s+за\s+обслуживан|проценты\s+по\s+кредит|начисление\s+процентов|annual\s*fee|card\s*fee|interest\s*charge|service\s*fee|штраф|пеня)`)

	// Cash advance or external third-party/loan cues that disqualify automatic credit card repayment classification.
	ccThirdPartyOrAdvancePattern = regexp.MustCompile(`(?i)(снятие\s+наличн|cash\s*advance|другу|арендодат|от\s+клиент|клиентск|зарплат|salary|payroll|ипотек|mortgage|loan\s+payment|погашение\s+кредита\b)`)
)

// IsCreditCardFeeOrInterest returns true when a transaction represents a card maintenance fee
// or interest charge, which must remain a real expense ("Financial & Charges") and never be
// matched as a credit card repayment transfer.
func IsCreditCardFeeOrInterest(tx CandidateTx) bool {
	if strings.EqualFold(strings.TrimSpace(tx.OperationType), "fee") {
		return true
	}
	combined := tx.MerchantName + " " + tx.RawDescription + " " + tx.BankCategory
	return ccFeeOrInterestPattern.MatchString(combined)
}

// ClassifyCreditCardRepayment evaluates whether (src, dst) represents a credit card debt repayment:
//   - Destination account is type 'credit_card'
//   - Source account is a non-credit funding account (checking, savings, deposit, cash)
//   - Distinct accounts, opposite signs (src < 0, dst > 0)
//   - Neither side is a card fee, interest charge, cash advance, or external third-party payment
//   - Tier 1 strongProof STRICTLY requires explicit repayment description wording (ccRepaymentPattern)
//     on at least one side AND transfer/repayment confirmation on the counterpart (FINDING-3.1-003).
//
// Returns (isRepayment, hasStrongReciprocalProof, evidenceCodes).
func ClassifyCreditCardRepayment(src, dst CandidateTx) (bool, bool, []string) {
	if src.AccountID == dst.AccountID {
		return false, false, nil
	}
	if !strings.EqualFold(strings.TrimSpace(dst.AccountType), "credit_card") {
		return false, false, nil
	}
	if strings.EqualFold(strings.TrimSpace(src.AccountType), "credit_card") {
		return false, false, nil
	}
	if !(src.AccountAmountMinor < 0 && dst.AccountAmountMinor > 0) {
		return false, false, nil
	}
	if IsCreditCardFeeOrInterest(src) || IsCreditCardFeeOrInterest(dst) {
		return false, false, nil
	}

	srcText := src.MerchantName + " " + src.RawDescription + " " + src.BankCategory
	dstText := dst.MerchantName + " " + dst.RawDescription + " " + dst.BankCategory

	// Disqualify third-party / cash advance / unrelated counterparty descriptions
	if ccThirdPartyOrAdvancePattern.MatchString(srcText) || ccThirdPartyOrAdvancePattern.MatchString(dstText) {
		return false, false, nil
	}

	evidence := []string{"cc_destination_account"}
	srcExplicitRepay := ccRepaymentPattern.MatchString(srcText)
	dstExplicitRepay := ccRepaymentPattern.MatchString(dstText)
	srcTransferCue := srcExplicitRepay || isOutgoingTransferCue(src)
	dstTransferCue := dstExplicitRepay || isIncomingTransferCue(dst)

	if srcExplicitRepay {
		evidence = append(evidence, "cc_source_repayment_signature")
	}
	if dstExplicitRepay {
		evidence = append(evidence, "cc_dest_repayment_signature")
	}

	// Tier 1 auto-confirmation requires explicit repayment wording (not merely generic transfer_out/transfer_in)
	strongProof := (srcExplicitRepay || dstExplicitRepay) && srcTransferCue && dstTransferCue
	return true, strongProof, evidence
}
