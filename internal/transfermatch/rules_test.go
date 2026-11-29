package transfermatch

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func intPtr(v int) *int { return &v }

func TestRules_TransferMatcherMatrix_TC01_To_TC08(t *testing.T) {
	famID := uuid.New()
	connSame := uuid.New()
	accA := uuid.New()
	accB := uuid.New()
	accCC := uuid.New()
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC) // Friday
	cfg := DefaultConfig()

	// TC-TR-01: Standard SBP transfer between partners -> Tier 1 auto_confirmed
	t.Run("TC-TR-01_StandardSBPTransfer", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -1000000, AccountCurrency: "RUB", OperationType: "transfer_out",
			BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП: Анна",
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking",
			AccountAmountMinor: 1000000, AccountCurrency: "RUB", OperationType: "transfer_in",
			BookingStatus: "posted", TransactionTime: t0.Add(time.Minute), RawDescription: "Пополнение СБП: Иван",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 1 || matches[0].Status != MatchStatusAutoConfirmed || matches[0].MatchType != MatchTypeExact || matches[0].FeeMinor != 0 {
			t.Fatalf("TC-TR-01 failed: got %+v", matches)
		}
	})

	// TC-TR-02: Simultaneous merchant purchase & client payment -> UNMATCHED (False Positive Defense)
	t.Run("TC-TR-02_MerchantPurchaseNotMatched", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -350000, AccountCurrency: "RUB", OperationType: "purchase",
			BookingStatus: "posted", TransactionTime: t0, MerchantName: "Пятерочка", RawDescription: "Пятерочка",
			MCC: intPtr(5411),
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking",
			AccountAmountMinor: 350000, AccountCurrency: "RUB", OperationType: "purchase",
			BookingStatus: "posted", TransactionTime: t0.Add(15 * time.Minute), RawDescription: "Клиентский платеж",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 0 {
			t.Fatalf("TC-TR-02 false positive! merchant purchase must NEVER match: %+v", matches)
		}
	})

	// Ordinary equal amounts with zero transfer cues -> UNMATCHED
	t.Run("EqualAmountsAloneNeverMatch", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -500000, AccountCurrency: "RUB", OperationType: "purchase",
			BookingStatus: "posted", TransactionTime: t0, RawDescription: "Hardware Store",
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking",
			AccountAmountMinor: 500000, AccountCurrency: "RUB", OperationType: "purchase",
			BookingStatus: "posted", TransactionTime: t0.Add(5 * time.Minute), RawDescription: "Client Invoice #88",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 0 {
			t.Fatalf("equal amounts without transfer cues must NOT match: %+v", matches)
		}
	})

	// MCC alone (6538/4829/6012) NEVER triggers Tier 1 auto_confirmed
	t.Run("MCCAloneNeverAutoConfirms", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -250000, AccountCurrency: "RUB", OperationType: "purchase",
			BookingStatus: "posted", TransactionTime: t0, RawDescription: "Card Op 1", MCC: intPtr(6538),
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking",
			AccountAmountMinor: 250000, AccountCurrency: "RUB", OperationType: "purchase",
			BookingStatus: "posted", TransactionTime: t0.Add(2 * time.Minute), RawDescription: "Card Op 2", MCC: intPtr(6538),
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 1 || matches[0].Status != MatchStatusSuggested {
			t.Fatalf("MCC alone must NEVER auto-confirm; expected suggested, got %+v", matches)
		}
	})

	// TC-TR-03: Credit card repayment from checking -> Tier 1 auto_confirmed, is_credit_card_repayment = true
	t.Run("TC-TR-03_CreditCardRepayment", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -4500000, AccountCurrency: "RUB", OperationType: "transfer_out",
			BookingStatus: "posted", TransactionTime: t0, RawDescription: "Оплата карты *1234",
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accCC, AccountType: "credit_card",
			AccountAmountMinor: 4500000, AccountCurrency: "RUB", OperationType: "transfer_in",
			BookingStatus: "posted", TransactionTime: t0.Add(5 * time.Minute), RawDescription: "Пополнение карты",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 1 || matches[0].Status != MatchStatusAutoConfirmed || !matches[0].IsCreditCardRepayment {
			t.Fatalf("TC-TR-03 failed: got %+v", matches)
		}
	})

	// Annual credit card fee / interest MUST NEVER match as repayment
	t.Run("CreditCardAnnualFeeExcluded", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -99000, AccountCurrency: "RUB", OperationType: "fee",
			BookingStatus: "posted", TransactionTime: t0, RawDescription: "Годовое обслуживание карты",
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accCC, AccountType: "credit_card",
			AccountAmountMinor: 99000, AccountCurrency: "RUB", OperationType: "transfer_in",
			BookingStatus: "posted", TransactionTime: t0.Add(time.Minute), RawDescription: "Пополнение карты",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 0 {
			t.Fatalf("annual card fee must never match as transfer: %+v", matches)
		}
	})

	// TC-TR-04: Inter-bank transfer with 50 RUB fee -> Tier 2B suggested with fee_minor = 5000
	t.Run("TC-TR-04_InterBankTransferWithFee", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -5005000, AccountCurrency: "RUB", OperationType: "transfer_out",
			BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод в другой банк",
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking",
			AccountAmountMinor: 5000000, AccountCurrency: "RUB", OperationType: "transfer_in",
			BookingStatus: "posted", TransactionTime: t0.Add(2 * time.Minute), RawDescription: "Входящий перевод",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 1 || matches[0].Status != MatchStatusSuggested || matches[0].FeeMinor != 5000 {
			t.Fatalf("TC-TR-04 failed: got %+v", matches)
		}
	})

	// Excessive amount difference (beyond conservative fee cap) -> UNMATCHED
	t.Run("DifferentAmountsBeyondFeeCapUnmatched", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -2000000, AccountCurrency: "RUB", OperationType: "transfer_out",
			BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод в другой банк",
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking",
			AccountAmountMinor: 1000000, AccountCurrency: "RUB", OperationType: "transfer_in",
			BookingStatus: "posted", TransactionTime: t0.Add(2 * time.Minute), RawDescription: "Входящий перевод",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 0 {
			t.Fatalf("large amount difference must not match: %+v", matches)
		}
	})

	// TC-TR-05: Delayed weekend clearing (64h) -> Tier 2A suggested; > 72h -> UNMATCHED
	t.Run("TC-TR-05_DelayedWeekendClearingAndPostingDates", func(t *testing.T) {
		fri18 := time.Date(2026, 5, 1, 18, 0, 0, 0, time.UTC)
		mon10 := fri18.Add(64 * time.Hour)
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -2000000, AccountCurrency: "RUB", OperationType: "transfer_out",
			BookingStatus: "posted", TransactionTime: fri18, PostedTime: &fri18, RawDescription: "Межбанковский перевод",
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking",
			AccountAmountMinor: 2000000, AccountCurrency: "RUB", OperationType: "transfer_in",
			BookingStatus: "posted", TransactionTime: mon10, PostedTime: &mon10, RawDescription: "Входящий перевод",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 1 || matches[0].Status != MatchStatusSuggested || matches[0].Explanation.Scenario != "tier2a_delayed_clearing" {
			t.Fatalf("TC-TR-05 failed: got %+v", matches)
		}

		// Exceeding 72h window -> UNMATCHED
		tooLate := fri18.Add(73 * time.Hour)
		dst.TransactionTime = tooLate
		dst.PostedTime = &tooLate
		matchesLate, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matchesLate) != 0 {
			t.Fatalf("expected >72h delta to be unmatched, got %+v", matchesLate)
		}
	})

	// TC-TR-06: Cross-currency -> NEVER auto-matched or auto-suggested
	t.Run("TC-TR-06_CrossCurrencyNeverAutoMatched", func(t *testing.T) {
		src := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking",
			AccountAmountMinor: -10000000, AccountCurrency: "RUB", OperationType: "transfer_out",
			BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП",
		}
		dst := CandidateTx{
			ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "savings",
			AccountAmountMinor: 105000, AccountCurrency: "USD", OperationType: "transfer_in",
			BookingStatus: "posted", TransactionTime: t0.Add(5 * time.Minute), RawDescription: "Пополнение СБП",
		}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 0 {
			t.Fatalf("TC-TR-06 failed: cross-currency must never auto-match: %+v", matches)
		}
	})

	// Same-direction, cancelled reversal, refund -> UNMATCHED
	t.Run("SameDirectionReversalsAndRefundsExcluded", func(t *testing.T) {
		out1 := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -100000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП"}
		out2 := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: -100000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП"}
		inCancelled := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "cancelled", TransactionTime: t0, RawDescription: "Пополнение СБП"}
		inRefund := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "RUB", OperationType: "refund", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Возврат СБП"}
		matches, _ := EvaluateCandidates([]CandidateTx{out1, out2, inCancelled, inRefund}, nil, cfg)
		if len(matches) != 0 {
			t.Fatalf("same-direction/cancelled/refund must never match: %+v", matches)
		}
	})

	// Intra-bank own-account transfer (Tier 1 Case C)
	t.Run("IntraBankOwnAccountTier1", func(t *testing.T) {
		src := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", BankConnectionID: &connSame, AccountAmountMinor: -300000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод между своими счетами"}
		dst := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "savings", BankConnectionID: &connSame, AccountAmountMinor: 300000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(10 * time.Second), RawDescription: "Перевод между своими счетами"}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(matches) != 1 || matches[0].Status != MatchStatusAutoConfirmed {
			t.Fatalf("expected intra-bank own-account Tier 1 auto_confirmed, got %+v", matches)
		}
	})

	// Ambiguous multi-candidate: 1 outflow vs 2 identical SBP inflows -> MUST downgrade to suggested and match 1-to-1 only!
	t.Run("AmbiguousMultipleCandidatesDowngradedAndOneToOne", func(t *testing.T) {
		src := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -100000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП: Анна"}
		dst1 := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(time.Minute), RawDescription: "Пополнение СБП: Иван"}
		dst2 := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(2 * time.Minute), RawDescription: "Пополнение СБП: Иван"}

		matches, downgraded := EvaluateCandidates([]CandidateTx{src, dst1, dst2}, nil, cfg)
		if len(matches) != 1 {
			t.Fatalf("expected strictly 1-to-1 match, got %d", len(matches))
		}
		if matches[0].Status != MatchStatusSuggested || downgraded < 1 {
			t.Fatalf("ambiguous candidate must be downgraded to suggested, got status=%s downgraded=%d", matches[0].Status, downgraded)
		}
		if matches[0].DestTxID != dst1.ID {
			t.Fatalf("expected deterministic closest timestamp dst1 (%s), got %s", dst1.ID, matches[0].DestTxID)
		}
	})

	// TC-TR-08: Symmetric rejection suppresses both A->B and B->A
	t.Run("TC-TR-08_SymmetricRejectionMemory", func(t *testing.T) {
		aID, bID := uuid.New(), uuid.New()
		rejected := map[PairKey]struct{}{MakePairKey(bID, aID): {}}
		src := CandidateTx{ID: aID, FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -100000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП"}
		dst := CandidateTx{ID: bID, FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(time.Minute), RawDescription: "Пополнение СБП"}
		matches, _ := EvaluateCandidates([]CandidateTx{src, dst}, rejected, cfg)
		if len(matches) != 0 {
			t.Fatalf("TC-TR-08 failed: symmetrically rejected pair must be suppressed, got %+v", matches)
		}
	})
}
