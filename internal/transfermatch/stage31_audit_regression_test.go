package transfermatch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
)

func TestStage31_AuditRegressions_FalsePositives_Boundaries_And_OptimalBipartite(t *testing.T) {
	famID := uuid.New()
	accA := uuid.New()
	accB := uuid.New()
	accCC := uuid.New()
	t0 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()

	// FINDING-3.1-003: Unrelated third-party transfer_out -> credit_card transfer_in MUST NOT auto-confirm
	t.Run("FINDING-003_CreditCardFalsePositiveDefense", func(t *testing.T) {
		src := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -1000000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод другу Ивану"}
		dst := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accCC, AccountType: "credit_card", AccountAmountMinor: 1000000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(5 * time.Minute), RawDescription: "Входящий перевод от клиента"}
		ms, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		for _, m := range ms {
			if m.Status == MatchStatusAutoConfirmed || m.IsCreditCardRepayment {
				t.Fatalf("unrelated third-party transfer must NOT auto-confirm or mark is_credit_card_repayment: %+v", m)
			}
		}
	})

	// FINDING-3.1-004: Contradictory metadata (transfer_out + retail MCC 5411) MUST fail closed
	t.Run("FINDING-004_ContradictoryRetailMCCDisqualified", func(t *testing.T) {
		src := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -350000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП Пятерочка", MCC: intPtr(5411)}
		dst := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 350000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(time.Minute), RawDescription: "Пополнение СБП"}
		ms, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg)
		if len(ms) != 0 {
			t.Fatalf("contradictory transfer_out + retail MCC 5411 must be unmatched, got %+v", ms)
		}
	})

	// FINDING-3.1-005: Telecom top-up, cashback, salary, utilities, loan, subscription MUST NOT match
	t.Run("FINDING-005_NonTransferDescriptionsExcluded", func(t *testing.T) {
		cases := [][2]string{
			{"Пополнение телефона МТС", "Зачисление кешбэка"},
			{"Оплата ЖКХ Мосэнерго", "Зарплата аванс"},
			{"Погашение кредита Сбер", "Возврат товара Ozon"},
			{"Подписка Яндекс Плюс", "Кэшбэк за покупки"},
			{"Снятие наличных банкомат", "Пополнение счета"},
		}
		for _, pair := range cases {
			src := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -100000, AccountCurrency: "RUB", OperationType: "purchase", BookingStatus: "posted", TransactionTime: t0, RawDescription: pair[0]}
			dst := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "RUB", OperationType: "purchase", BookingStatus: "posted", TransactionTime: t0.Add(10 * time.Minute), RawDescription: pair[1]}
			if ms, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg); len(ms) != 0 {
				t.Fatalf("false positive on non-transfer pair (%q, %q): %+v", pair[0], pair[1], ms)
			}
		}
	})

	// FINDING-3.1-006: Unsupported currency (CHF) fails closed to exact amount (0 fee variance)
	t.Run("FINDING-006_UnsupportedCurrencyFeeVarianceFailClosed", func(t *testing.T) {
		src := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -100001, AccountCurrency: "CHF", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод в другой банк"}
		dst := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "CHF", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(time.Minute), RawDescription: "Входящий перевод"}
		if ms, _ := EvaluateCandidates([]CandidateTx{src, dst}, nil, cfg); len(ms) != 0 {
			t.Fatalf("unsupported currency CHF must reject non-zero fee variance, got %+v", ms)
		}
		// Exact RUB fee boundary: dest=1,000,000 (10,000 RUB) -> cap = max(50000, 15000) = 50000
		srcAtCap := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -1050000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод в другой банк"}
		srcOverCap := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -1050001, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод в другой банк"}
		dstRUB := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 1000000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(time.Minute), RawDescription: "Входящий перевод"}
		if ms, _ := EvaluateCandidates([]CandidateTx{srcAtCap, dstRUB}, nil, cfg); len(ms) != 1 || ms[0].FeeMinor != 50000 {
			t.Fatalf("RUB fee exactly at 50000 cap must suggest, got %+v", ms)
		}
		if ms, _ := EvaluateCandidates([]CandidateTx{srcOverCap, dstRUB}, nil, cfg); len(ms) != 0 {
			t.Fatalf("RUB fee 50001 (above 50000 cap) must be rejected, got %+v", ms)
		}
	})

	// FINDING-3.1-007: Zero / invalid timestamps fail closed + exact 30m / 72h window boundaries
	t.Run("FINDING-007_TimestampValidationAndExactBoundaries", func(t *testing.T) {
		srcZero := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -50000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: time.Time{}, RawDescription: "Перевод СБП"}
		dstZero := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 50000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: time.Time{}, RawDescription: "Пополнение СБП"}
		if ms, _ := EvaluateCandidates([]CandidateTx{srcZero, dstZero}, nil, cfg); len(ms) != 0 {
			t.Fatalf("zero timestamps must never match, got %+v", ms)
		}

		// Exact 30m00s -> Tier 1 auto_confirmed; 30m01s -> Tier 2A suggested; 72h00m -> Tier 2A suggested; 72h01s -> unmatched
		makePair := func(delta time.Duration) []CandidateMatch {
			s := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -50000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП"}
			d := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 50000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(delta), RawDescription: "Пополнение СБП"}
			ms, _ := EvaluateCandidates([]CandidateTx{s, d}, nil, cfg)
			return ms
		}
		if ms := makePair(30 * time.Minute); len(ms) != 1 || ms[0].Status != MatchStatusAutoConfirmed {
			t.Fatalf("at exact 30m00s expected auto_confirmed, got %+v", ms)
		}
		if ms := makePair(30*time.Minute + time.Second); len(ms) != 1 || ms[0].Status != MatchStatusSuggested {
			t.Fatalf("at 30m01s expected suggested, got %+v", ms)
		}
		if ms := makePair(72 * time.Hour); len(ms) != 1 || ms[0].Status != MatchStatusSuggested {
			t.Fatalf("at exact 72h00m expected suggested, got %+v", ms)
		}
		if ms := makePair(72*time.Hour + time.Second); len(ms) != 0 {
			t.Fatalf("at 72h00m01s expected unmatched, got %+v", ms)
		}
	})

	// FINDING-3.1-008: Optimal bipartite matching resolves {(S1,D1), (S1,D2), (S2,D1)} to size 2 {(S1,D2), (S2,D1)}
	// deterministically regardless of input ordering, with all ambiguous edges downgraded to suggested.
	t.Run("FINDING-008_OptimalBipartiteNoGreedyStranding", func(t *testing.T) {
		s1 := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -100000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0, RawDescription: "Перевод СБП"}
		s2 := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accA, AccountType: "checking", AccountAmountMinor: -100000, AccountCurrency: "RUB", OperationType: "transfer_out", BookingStatus: "posted", TransactionTime: t0.Add(-9 * time.Minute), RawDescription: "Перевод СБП"}
		d1 := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(time.Minute), RawDescription: "Пополнение СБП"}
		d2 := CandidateTx{ID: uuid.New(), FamilyID: famID, AccountID: accB, AccountType: "checking", AccountAmountMinor: 100000, AccountCurrency: "RUB", OperationType: "transfer_in", BookingStatus: "posted", TransactionTime: t0.Add(5 * time.Minute), RawDescription: "Пополнение СБП"}
		rej := map[PairKey]struct{}{MakePairKey(s2.ID, d2.ID): {}}

		mForward, _ := EvaluateCandidates([]CandidateTx{s1, s2, d1, d2}, rej, cfg)
		mReverse, _ := EvaluateCandidates([]CandidateTx{d2, d1, s2, s1}, rej, cfg)
		if len(mForward) != 2 || len(mReverse) != 2 {
			t.Fatalf("optimal bipartite matcher must match BOTH pairs (size 2), got forward=%d reverse=%d", len(mForward), len(mReverse))
		}
		for i := range mForward {
			if mForward[i].Status != MatchStatusSuggested {
				t.Fatalf("ambiguous graph edges must be downgraded to suggested, got %s", mForward[i].Status)
			}
			if mForward[i].SourceTxID != mReverse[i].SourceTxID || mForward[i].DestTxID != mReverse[i].DestTxID {
				t.Fatalf("permutation non-determinism: forward=%+v reverse=%+v", mForward, mReverse)
			}
		}
	})
}

// TestStage31_AuditRegressions_PG16_FinancialLedgerReconciliation_And_ConfirmRejectRace
// independently reconciles a full multi-scenario ledger directly against PostgreSQL 16's
// v_family_real_expenses (under family_app security_invoker RLS) and stress-tests concurrent
// ConfirmMatch vs RejectMatch under -race.
func TestStage31_AuditRegressions_PG16_FinancialLedgerReconciliation_And_ConfirmRejectRace(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openTMPools(t)
	appSvc := NewService(appPool, DefaultConfig())
	workerSvc := NewService(workerPool, DefaultConfig())

	f := setupTMFixture(t, appPool, "reconcile")
	t0 := time.Date(2026, 7, 10, 10, 0, 0, 0, time.UTC)

	// Known Synthetic Financial Ledger:
	// 1. Real grocery expense:               -3,500.00 RUB (-350,000 minor) -> MUST APPEAR in v_family_real_expenses
	// 2. Real credit card annual fee:          -990.00 RUB ( -99,000 minor) -> MUST APPEAR in v_family_real_expenses
	// 3. Real mobile top-up (false-pos trap): -1,000.00 RUB (-100,000 minor) + unrelated cashback +1,000 -> MUST APPEAR
	// 4. SBP internal transfer:              -10,000.00 RUB -> auto_confirmed -> EXCLUDED (0 expense)
	// 5. Credit card repayment:              -45,000.00 RUB -> auto_confirmed (is_credit_card_repayment=true) -> EXCLUDED (0 expense)
	// 6. Suggested fee transfer (unconfirmed): -5,050.00 RUB (-505,000 minor) -> MUST APPEAR until confirmed
	// 7. Cancelled reversal hold:            -2,000.00 RUB -> cancelled -> EXCLUDED from real expenses
	// 8. Merchant refund (+1,500.00 RUB):    classification=income -> EXCLUDED from v_family_real_expenses
	//
	// Expected total real expenses in v_family_real_expenses AFTER MatchFamilyTransfers:
	//   -350,000 + (-99,000) + (-100,000) + (-505,000) = -1,054,000 minor (-10,540.00 RUB)
	// Expected AFTER ConfirmMatch on suggested #6:
	//   -350,000 + (-99,000) + (-100,000) = -549,000 minor (-5,490.00 RUB)
	// Expected AFTER RejectMatch on confirmed #6:
	//   Restored to -1,054,000 minor (-10,540.00 RUB)!

	_, _ = seedTMTx(t, appPool, f, f.accCheckA, -350000, "RUB", "posted", "purchase", "Пятерочка", t0, intPtr(5411), &f.catGrocer, "groceries")
	feeTx, _ := seedTMTx(t, appPool, f, f.accCheckA, -99000, "RUB", "posted", "fee", "Годовое обслуживание карты", t0.Add(time.Minute), nil, nil, "card fee")
	_, _ = seedTMTx(t, appPool, f, f.accCheckA, -100000, "RUB", "posted", "purchase", "Пополнение телефона МТС", t0.Add(2*time.Minute), nil, nil, "mobile")
	_, _ = seedTMTx(t, appPool, f, f.accCheckB, 100000, "RUB", "posted", "purchase", "Зачисление кешбэка", t0.Add(3*time.Minute), nil, nil, "cashback")

	_, _ = seedTMTx(t, appPool, f, f.accCheckA, -1000000, "RUB", "posted", "transfer_out", "Перевод СБП: Анна", t0.Add(time.Hour), nil, &f.catGrocer, "sbp note")
	_, _ = seedTMTx(t, appPool, f, f.accCheckB, 1000000, "RUB", "posted", "transfer_in", "Пополнение СБП: Иван", t0.Add(time.Hour+time.Minute), nil, nil, "")

	_, _ = seedTMTx(t, appPool, f, f.accCheckA, -4500000, "RUB", "posted", "transfer_out", "Оплата карты *1234", t0.Add(2*time.Hour), nil, nil, "")
	ccDstTx, _ := seedTMTx(t, appPool, f, f.accCreditA, 4500000, "RUB", "posted", "transfer_in", "Пополнение карты", t0.Add(2*time.Hour+2*time.Minute), nil, nil, "")

	suggSrcTx, _ := seedTMTx(t, appPool, f, f.accCheckA, -505000, "RUB", "posted", "transfer_out", "Перевод в другой банк", t0.Add(3*time.Hour), nil, &f.catGrocer, "sugg note")
	suggDstTx, _ := seedTMTx(t, appPool, f, f.accCheckB, 500000, "RUB", "posted", "transfer_in", "Входящий перевод", t0.Add(3*time.Hour+2*time.Minute), nil, nil, "")

	_, _ = seedTMTx(t, appPool, f, f.accCheckA, -200000, "RUB", "cancelled", "purchase", "Cancelled Hold", t0.Add(4*time.Hour), nil, nil, "")
	_, _ = seedTMTx(t, appPool, f, f.accCheckA, 150000, "RUB", "posted", "refund", "Возврат покупки", t0.Add(5*time.Hour), nil, nil, "")

	sumRealExpensesViaView := func() int64 {
		t.Helper()
		var sum int64
		err := database.WithFamilyTx(ctx, appPool, f.famID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor), 0) FROM public.v_family_real_expenses`).Scan(&sum)
		})
		if err != nil {
			t.Fatalf("SELECT SUM(amount_minor) FROM v_family_real_expenses failed: %v", err)
		}
		return sum
	}

	st, err := workerSvc.MatchFamilyTransfers(ctx, f.famID)
	if err != nil || st.AutoConfirmed != 2 || st.Suggested != 1 {
		t.Fatalf("unexpected match stats: err=%v stats=%+v", err, st)
	}
	if got := sumRealExpensesViaView(); got != -1054000 {
		t.Fatalf("reconciliation after auto-match: got %d want -1054000", got)
	}

	suggested, err := appSvc.ListSuggestedMatches(ctx, f.famID)
	if err != nil || len(suggested) != 1 {
		t.Fatalf("ListSuggestedMatches failed: err=%v len=%d", err, len(suggested))
	}
	suggID := suggested[0].ID

	// Confirm suggested match -> expenses drop by 505,000 to -549,000
	if _, err := appSvc.ConfirmMatch(ctx, f.famID, f.userID, suggID); err != nil {
		t.Fatalf("ConfirmMatch failed: %v", err)
	}
	if got := sumRealExpensesViaView(); got != -549000 {
		t.Fatalf("reconciliation after confirm: got %d want -549000", got)
	}

	// Reject confirmed match -> expenses restore to -1,054,000!
	if _, err := appSvc.RejectMatch(ctx, f.famID, f.userID, suggID, "Not same transfer"); err != nil {
		t.Fatalf("RejectMatch failed: %v", err)
	}
	if got := sumRealExpensesViaView(); got != -1054000 {
		t.Fatalf("reconciliation after reject: got %d want -1054000", got)
	}

	// FINDING-3.1-012: ManualLink rejects fee tx, and annotates overrides_prior_rejection when explicitly linking rejected pair
	if _, err := appSvc.ManualLink(ctx, f.famID, f.userID, ManualLinkRequest{
		SourceBankTransactionID:      feeTx,
		DestinationBankTransactionID: ccDstTx,
	}); !errors.Is(err, ErrInvalidTransferPair) {
		t.Fatalf("expected ErrInvalidTransferPair linking fee tx, got %v", err)
	}
	overridden, err := appSvc.ManualLink(ctx, f.famID, f.userID, ManualLinkRequest{
		SourceBankTransactionID:      suggSrcTx,
		DestinationBankTransactionID: suggDstTx,
		FeeMinor:                     5000,
		Reason:                       "Verified bank receipt",
	})
	if err != nil || !overridden.Explanation.OverridesPriorRejection {
		t.Fatalf("expected ManualLink on prior rejected pair to succeed with OverridesPriorRejection=true, got err=%v match=%+v", err, overridden)
	}

	// Concurrent ConfirmMatch vs RejectMatch race on a fresh suggested pair -> 0 deadlocks, consistent final state
	rSrc, _ := seedTMTx(t, appPool, f, f.accCheckA, -770000, "RUB", "posted", "transfer_out", "Перевод в другой банк", t0.Add(6*time.Hour), nil, nil, "")
	rDst, _ := seedTMTx(t, appPool, f, f.accCheckB, 770000, "RUB", "posted", "transfer_in", "Входящий перевод", t0.Add(8*time.Hour), nil, nil, "")
	stRace, err := workerSvc.MatchFamilyTransfers(ctx, f.famID)
	if err != nil || stRace.Suggested != 1 {
		t.Fatalf("seed race suggested match failed: err=%v stats=%+v", err, stRace)
	}
	raceMatchID := stRace.Matches[0].ID

	start := make(chan struct{})
	var wg sync.WaitGroup
	var confirmErr, rejectErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, confirmErr = appSvc.ConfirmMatch(ctx, f.famID, f.userID, raceMatchID)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, rejectErr = appSvc.RejectMatch(ctx, f.famID, f.userID, raceMatchID, "Race reject")
	}()
	close(start)
	wg.Wait()

	// Exactly two valid serializations:
	//  (1) Confirm first, then Reject -> both succeed, final status = 'rejected', 0 linked entries
	//  (2) Reject first, then Confirm -> Reject succeeds, Confirm returns ErrInvalidMatchTransition, final status = 'rejected', 0 linked entries
	if rejectErr != nil {
		t.Fatalf("RejectMatch failed unexpectedly in Confirm-vs-Reject race: %v", rejectErr)
	}
	if confirmErr != nil && !errors.Is(confirmErr, ErrInvalidMatchTransition) {
		t.Fatalf("ConfirmMatch returned unexpected error in Confirm-vs-Reject race: %v", confirmErr)
	}
	var finalStatus string
	var linkedCnt int
	if err := database.WithFamilyTx(ctx, appPool, f.famID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT status FROM public.transfer_matches WHERE id = $1`, raceMatchID).Scan(&finalStatus); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1 AND bank_transaction_id IN ($2, $3) AND transfer_match_id IS NOT NULL`, f.famID, rSrc, rDst).Scan(&linkedCnt)
	}); err != nil {
		t.Fatalf("inspect race final state failed: %v", err)
	}
	if finalStatus != "rejected" || linkedCnt != 0 {
		t.Fatalf("inconsistent post-race state: status=%q linkedCnt=%d (want rejected, 0)", finalStatus, linkedCnt)
	}
}

// TestStage32_ObjectiveAlignmentAndManualLinkFeeBound verifies FINDING-3.2-001 and FINDING-3.2-002.
func TestStage32_ObjectiveAlignmentAndManualLinkFeeBound(t *testing.T) {
	// FINDING-3.2-001: Exact higher-confidence edge (conf=8500, fee=0, delta=10m) MUST beat
	// fee-bearing lower-confidence edge (conf=8200, fee=5000, delta=1m).
	s1 := uuid.New()
	dExact := uuid.New()
	dFee := uuid.New()
	edgeExact := CandidateMatch{SourceTxID: s1, DestTxID: dExact, Tier: 2, ConfidenceBps: 8500, FeeMinor: 0, TimeDelta: 10 * time.Minute}
	edgeFee := CandidateMatch{SourceTxID: s1, DestTxID: dFee, Tier: 2, ConfidenceBps: 8200, FeeMinor: 5000, TimeDelta: 1 * time.Minute}

	got1 := selectOptimalBipartiteMatches([]CandidateMatch{edgeExact, edgeFee})
	got2 := selectOptimalBipartiteMatches([]CandidateMatch{edgeFee, edgeExact})
	if len(got1) != 1 || got1[0].DestTxID != dExact || len(got2) != 1 || got2[0].DestTxID != dExact {
		t.Fatalf("FINDING-3.2-001 regression: expected exact higher-confidence edge %s, got1=%+v got2=%+v", dExact, got1, got2)
	}

	// FINDING-3.2-002: Same-currency ManualLink rejects FeeMinor exceeding source outflow magnitude.
	ctx := context.Background()
	appPool, _ := openTMPools(t)
	appSvc := NewService(appPool, DefaultConfig())
	f := setupTMFixture(t, appPool, "s32mlf")
	t0 := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	txOut, _ := seedTMTx(t, appPool, f, f.accCheckA, -10000, "RUB", "posted", "transfer_out", "Out", t0, nil, nil, "")
	txIn, _ := seedTMTx(t, appPool, f, f.accCheckB, 10000, "RUB", "posted", "transfer_in", "In", t0.Add(time.Minute), nil, nil, "")
	if _, err := appSvc.ManualLink(ctx, f.famID, f.userID, ManualLinkRequest{
		SourceBankTransactionID:      txOut,
		DestinationBankTransactionID: txIn,
		FeeMinor:                     10001,
		Reason:                       "Exceeds outflow",
	}); !errors.Is(err, ErrInvalidTransferPair) {
		t.Fatalf("FINDING-3.2-002 regression: expected ErrInvalidTransferPair for FeeMinor > outflow, got %v", err)
	}
}
