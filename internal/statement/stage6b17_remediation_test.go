package statement

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
)

// TestStage6B17_Finding001_ExternalIDFinancialIdentity verifies that provider external_id matching
// enforces all four identity dimensions (provider, financial, content, lifecycle) at both staging
// (MatchStagedRows) and promotion (PromoteBatch), never silently discarding financially distinct
// transactions while preserving exact duplicate re-import behavior.
func TestStage6B17_Finding001_ExternalIDFinancialIdentity(t *testing.T) {
	ctx := context.Background()
	pool := getAppPool(t)
	defer pool.Close()

	familyID, userID, accountID := setupStatementTenantFixture(t)
	svc := NewService(pool, testCryptoKey, nil)
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	settled := now.Add(24 * time.Hour)

	insertTx := func(extID, status string, accAmount int64, opCur string, opAmount int64, desc string) uuid.UUID {
		id := uuid.New()
		var pTime *time.Time
		if status == "posted" {
			pTime = &settled
		}
		fp := ComputeImportFingerprint(accountID, status, pTime, now, accAmount, "RUB", desc)
		err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time, raw_description
				) VALUES ($1,$2,$3,$4,$5,1,$6,$7,$8,'RUB',$9,'purchase',$10,$11,$12)
			`, id, familyID, accountID, extID, fp, opAmount, opCur, accAmount, status, now, pTime, desc); err != nil {
				return err
			}
			cls := "expense"
			if status == "cancelled" {
				cls = "excluded"
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1,$2,$3,$4,$5,'RUB',$6,$7,'household',$8,FALSE,FALSE)
			`, uuid.New(), familyID, id, accountID, accAmount, cls, userID, now)
			return err
		})
		if err != nil {
			t.Fatalf("insertTx failed: %v", err)
		}
		return id
	}

	stageOnly := func(rows []StagedRowDTO) *StatementImportBatch {
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: rows}}
		body := []byte("6b17-f1-" + uuid.NewString())
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "f1.csv", bytes.NewReader(body), int64(len(body)), p)
		if err != nil {
			t.Fatalf("UploadAndStage failed: %v", err)
		}
		return b
	}

	stageAndApprove := func(rows []StagedRowDTO) uuid.UUID {
		b := stageOnly(rows)
		notes := "approve"
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b.ID, ApproveBatchRequest{Notes: &notes}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}
		return b.ID
	}

	// 1. Original Probe 2A: All four financially/semantically distinct cases against an existing posted external_id
	//    MUST fail closed into potential_duplicate / pending with MatchedExistingTxID = nil.
	t.Run("Probe2A_ExistingPostedExternalID_MismatchesFailClosed", func(t *testing.T) {
		ext := "EXT-6B17-2A-" + uuid.NewString()[:8]
		existingID := insertTx(ext, "posted", -10000, "RUB", -10000, "ORIGINAL MERCHANT A")

		mismatches := []struct {
			name string
			row  StagedRowDTO
		}{
			{
				name: "DifferentAmount",
				row: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
					AmountMinor: -50000, Currency: "RUB", AccountAmountMinor: -50000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted", RawDescription: "ORIGINAL MERCHANT A",
				},
			},
			{
				name: "DifferentOriginalCurrency",
				row: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
					AmountMinor: -120, Currency: "USD", AccountAmountMinor: -10000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted", RawDescription: "ORIGINAL MERCHANT A",
				},
			},
			{
				name: "DifferentFingerprintAndDescription",
				row: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: now.Add(72 * time.Hour), SettledTime: &settled,
					AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted", RawDescription: "COMPLETELY DIFFERENT MERCHANT B",
				},
			},
			{
				name: "ConflictingStatus_CancelledVsPosted",
				row: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
					AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "ORIGINAL MERCHANT A",
				},
			},
			{
				name: "UnverifiedPendingVsPosted",
				row: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: now.Add(48 * time.Hour),
					AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "pending", RawDescription: "UNRELATED HOLD",
				},
			},
		}

		for _, mc := range mismatches {
			b := stageOnly([]StagedRowDTO{mc.row})
			prev, err := svc.GetImportPreview(ctx, familyID, b.ID)
			if err != nil {
				t.Fatalf("%s preview failed: %v", mc.name, err)
			}
			r := prev.Rows[0]
			if r.DuplicateStatus != DuplicateStatusPotential || r.ResolutionAction != ResolutionActionPending || r.MatchedExistingTxID != nil {
				t.Errorf("%s: expected potential_duplicate/pending/nil, got %s/%s/%v",
					mc.name, r.DuplicateStatus, r.ResolutionAction, r.MatchedExistingTxID)
			}
		}

		// Positive control: exact posted duplicate STILL cleanly skips!
		bExact := stageOnly([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "ORIGINAL MERCHANT A",
		}})
		prevExact, _ := svc.GetImportPreview(ctx, familyID, bExact.ID)
		rExact := prevExact.Rows[0]
		if rExact.DuplicateStatus != DuplicateStatusConfirmed || rExact.ResolutionAction != ResolutionActionSkipDuplicate || rExact.MatchedExistingTxID == nil || *rExact.MatchedExistingTxID != existingID {
			t.Fatalf("exact posted re-import should skip safely, got %s/%s/%v",
				rExact.DuplicateStatus, rExact.ResolutionAction, rExact.MatchedExistingTxID)
		}
	})

	// 2. Original Probe 2B: Concurrent PromoteBatch with same external_id & same account_amount_minor
	//    but DIFFERENT original currency & fingerprint MUST fail closed with ErrUnresolvedStagedRows!
	t.Run("Probe2B_ConcurrentNewPosted_DifferentCurrencyAndFingerprint_FailsClosed", func(t *testing.T) {
		ext := "EXT-6B17-2B-" + uuid.NewString()[:8]
		b1 := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -100, Currency: "USD", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "AIRLINE TICKET USD",
		}})
		b2 := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now.Add(48 * time.Hour), SettledTime: &settled,
			AmountMinor: -90, Currency: "EUR", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "GROCERY STORE EUR",
		}})

		res1, err1 := svc.PromoteBatch(ctx, familyID, userID, b1)
		if err1 != nil || res1.TransactionsCommitted != 1 {
			t.Fatalf("b1 promote failed: res=%+v err=%v", res1, err1)
		}
		_, err2 := svc.PromoteBatch(ctx, familyID, userID, b2)
		if !errors.Is(err2, ErrUnresolvedStagedRows) {
			t.Fatalf("Probe 2B FAILED: expected ErrUnresolvedStagedRows for currency/fingerprint mismatch on same external_id, got %v", err2)
		}
	})

	// 3. Settled pending -> posted lifecycle alias re-imports (both posted re-import and original pending re-import)
	t.Run("SettledAliases_ExactPostedAndOriginalPendingReimportsSkipSafely", func(t *testing.T) {
		ext := "EXT-6B17-ALIAS-" + uuid.NewString()[:8]
		pendID := insertTx(ext, "pending", -9500, "RUB", -9500, "HOTEL FX HOLD")
		// Settle with FX adjustment (-9500 -> -10000) via PromoteBatch
		bSettle := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -9500, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "HOTEL FX HOLD",
		}})
		resSettle, err := svc.PromoteBatch(ctx, familyID, userID, bSettle)
		if err != nil || resSettle.TransactionsSettled != 1 {
			t.Fatalf("settlement promote failed: res=%+v err=%v", resSettle, err)
		}

		// Re-import exact settled posted row -> confirmed_duplicate / skip_duplicate (via settled_posted alias)
		bRePosted := stageOnly([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -9500, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "HOTEL FX HOLD",
		}})
		pPosted, _ := svc.GetImportPreview(ctx, familyID, bRePosted.ID)
		if pPosted.Rows[0].DuplicateStatus != DuplicateStatusConfirmed || pPosted.Rows[0].ResolutionAction != ResolutionActionSkipDuplicate ||
			pPosted.Rows[0].MatchedExistingTxID == nil || *pPosted.Rows[0].MatchedExistingTxID != pendID {
			t.Fatalf("expected settled posted re-import to skip cleanly, got %+v", pPosted.Rows[0])
		}

		// Re-import original pending hold row -> confirmed_duplicate / skip_duplicate (via initial_pending alias)
		bRePend := stageOnly([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -9500, Currency: "RUB", AccountAmountMinor: -9500, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "pending", RawDescription: "HOTEL FX HOLD",
		}})
		pPend, _ := svc.GetImportPreview(ctx, familyID, bRePend.ID)
		if pPend.Rows[0].DuplicateStatus != DuplicateStatusConfirmed || pPend.Rows[0].ResolutionAction != ResolutionActionSkipDuplicate ||
			pPend.Rows[0].MatchedExistingTxID == nil || *pPend.Rows[0].MatchedExistingTxID != pendID {
			t.Fatalf("expected original pending re-import after settlement to skip cleanly, got %+v", pPend.Rows[0])
		}
	})

	// 4. Cancelled -> Cancelled exact vs divergent amount
	t.Run("CancelledToCancelled_ExactSkips_DivergentFailsClosed", func(t *testing.T) {
		ext := "EXT-6B17-CC-" + uuid.NewString()[:8]
		txID := insertTx(ext, "pending", -10000, "RUB", -10000, "CANCELLED HOLD")
		if err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT public.cancel_pending_bank_transaction($1,$2,$3)`, familyID, accountID, txID)
			return err
		}); err != nil {
			t.Fatalf("cancel failed: %v", err)
		}

		bSame := stageOnly([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "CANCELLED HOLD",
		}})
		pSame, _ := svc.GetImportPreview(ctx, familyID, bSame.ID)
		if pSame.Rows[0].DuplicateStatus != DuplicateStatusConfirmed || pSame.Rows[0].ResolutionAction != ResolutionActionSkipCancelled {
			t.Fatalf("expected exact cancelled->cancelled skip, got %s/%s", pSame.Rows[0].DuplicateStatus, pSame.Rows[0].ResolutionAction)
		}

		bDiff := stageOnly([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "CANCELLED HOLD",
		}})
		pDiff, _ := svc.GetImportPreview(ctx, familyID, bDiff.ID)
		if pDiff.Rows[0].DuplicateStatus != DuplicateStatusPotential || pDiff.Rows[0].ResolutionAction != ResolutionActionPending {
			t.Fatalf("expected divergent cancelled->cancelled manual review, got %s/%s", pDiff.Rows[0].DuplicateStatus, pDiff.Rows[0].ResolutionAction)
		}
	})
}

// TestStage6B17_Finding002_AtomicConcurrencyAndLockOrder verifies all nine required concurrency
// scenarios using genuine concurrent PostgreSQL transactions and synchronization barriers:
//  1. PromoteBatch vs direct cancellation (including proof that Probe 2F TOCTOU is eliminated).
//  2. Direct cancellation vs direct cancellation.
//  3. PromoteBatch vs PromoteBatch (concurrent cancellations).
//  4. Settlement vs cancellation.
//  5. Two concurrent settlements.
//  6. Rollback during cancellation + retry.
//  7. Retry after cancellation.
//  8. Lock-order deadlock stress across mixed PromoteBatch + direct settle + direct cancel.
func TestStage6B17_Finding002_AtomicConcurrencyAndLockOrder(t *testing.T) {
	ctx := context.Background()
	pool := getAppPool(t)
	defer pool.Close()

	familyID, userID, accountID := setupStatementTenantFixture(t)
	svc := NewService(pool, testCryptoKey, nil)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	settled := now.Add(24 * time.Hour)

	insertPending := func(extID string, amount int64, desc string) uuid.UUID {
		id := uuid.New()
		fp := ComputeImportFingerprint(accountID, "pending", nil, now, amount, "RUB", desc)
		if err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, raw_description
				) VALUES ($1,$2,$3,$4,$5,1,$6,'RUB',$6,'RUB','pending','purchase',$7,$8)
			`, id, familyID, accountID, extID, fp, amount, now, desc); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1,$2,$3,$4,$5,'RUB','expense',$6,'household',$7,FALSE,FALSE)
			`, uuid.New(), familyID, id, accountID, amount, userID, now)
			return err
		}); err != nil {
			t.Fatalf("insertPending failed: %v", err)
		}
		return id
	}

	stageAndApprove := func(rows []StagedRowDTO) uuid.UUID {
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: rows}}
		body := []byte("6b17-f2-" + uuid.NewString())
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "f2.csv", bytes.NewReader(body), int64(len(body)), p)
		if err != nil {
			t.Fatalf("UploadAndStage failed: %v", err)
		}
		notes := "approve"
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b.ID, ApproveBatchRequest{Notes: &notes}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}
		return b.ID
	}

	assertCancelledLedgerInvariants := func(t *testing.T, txID uuid.UUID) {
		t.Helper()
		var btStatus string
		var aeCount int
		var aeClass string
		var netImpact int64
		if err := database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, txID).Scan(&btStatus); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT count(*), min(classification),
				       COALESCE(sum(CASE WHEN classification = 'excluded' THEN 0 ELSE amount_minor END), 0)
				FROM public.accounting_entries WHERE bank_transaction_id = $1
			`, txID).Scan(&aeCount, &aeClass, &netImpact)
		}); err != nil {
			t.Fatalf("ledger invariant query failed: %v", err)
		}
		if btStatus != "cancelled" || aeCount != 1 || aeClass != "excluded" || netImpact != 0 {
			t.Fatalf("ledger invariant violation: status=%s aeCount=%d aeClass=%s netImpact=%d",
				btStatus, aeCount, aeClass, netImpact)
		}
	}

	// 1A. Probe 2F Elimination: Direct cancel_pending_bank_transaction_atomic MUST block on accounts FOR UPDATE!
	t.Run("1A_DirectCancelRespectsAccountLock_NoTOCTOU", func(t *testing.T) {
		ext := "EXT-6B17-2F-" + uuid.NewString()[:8]
		txID := insertPending(ext, -10000, "HOLD 2F")

		acctLocked := make(chan struct{})
		releaseTx1 := make(chan struct{})
		tx2Done := make(chan bool, 1)
		tx2ErrCh := make(chan error, 1)

		var tx1Cancelled bool
		var tx1Err error
		var wg sync.WaitGroup
		wg.Add(2)

		// Tx1 locks accounts FOR UPDATE, notifies Tx2, waits briefly to verify Tx2 is blocked on accounts,
		// then atomically cancels txID and commits!
		go func() {
			defer wg.Done()
			tx1Err = database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
				var dummy int64
				if err := tx.QueryRow(ctx, `SELECT current_balance_minor FROM public.accounts WHERE family_id=$1 AND id=$2 FOR UPDATE`, familyID, accountID).Scan(&dummy); err != nil {
					return err
				}
				close(acctLocked)
				<-releaseTx1
				return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, familyID, accountID, txID).Scan(&tx1Cancelled)
			})
		}()

		// Tx2 attempts direct cancel_pending_bank_transaction_atomic while Tx1 holds accounts FOR UPDATE.
		// Because Migration 000023 acquires accounts FOR UPDATE inside the DB function, Tx2 MUST block
		// until Tx1 commits, and then return FALSE (already cancelled)!
		go func() {
			defer wg.Done()
			<-acctLocked
			var cancelled bool
			err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, familyID, accountID, txID).Scan(&cancelled)
			})
			tx2ErrCh <- err
			tx2Done <- cancelled
		}()

		<-acctLocked
		// Verify Tx2 has NOT bypassed the account lock (wait on pg_locks until Tx2 is actively waiting on Tx1's account lock)
		waitCtx, cancelWait := context.WithTimeout(ctx, 3*time.Second)
		defer cancelWait()
		for {
			var waitingCount int
			_ = database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `
					SELECT count(*) FROM pg_locks
					WHERE NOT granted AND locktype IN ('tuple', 'transactionid')
				`).Scan(&waitingCount)
			})
			if waitingCount > 0 {
				break
			}
			select {
			case err := <-tx2ErrCh:
				t.Fatalf("TOCTOU REGRESSION: Tx2 completed without blocking on accounts FOR UPDATE (err=%v)", err)
			case <-waitCtx.Done():
				// Proceed to release Tx1; assertion below still verifies (tx1Cancelled=true, tx2Cancelled=false)
				goto release
			default:
			}
		}
	release:
		close(releaseTx1)
		wg.Wait()

		tx2Err := <-tx2ErrCh
		tx2Cancelled := <-tx2Done
		if tx1Err != nil || tx2Err != nil {
			t.Fatalf("unexpected error: tx1Err=%v tx2Err=%v", tx1Err, tx2Err)
		}
		if !tx1Cancelled || tx2Cancelled {
			t.Fatalf("expected Tx1=true, Tx2=false; got Tx1=%v Tx2=%v", tx1Cancelled, tx2Cancelled)
		}
		assertCancelledLedgerInvariants(t, txID)
	})

	// 1B. PromoteBatch vs Direct Cancellation racing behind barrier
	t.Run("1B_PromoteBatchVsDirectCancellation_Barrier", func(t *testing.T) {
		ext := "EXT-6B17-PB-DIR-" + uuid.NewString()[:8]
		txID := insertPending(ext, -11000, "HOLD PB-DIR")
		b := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -11000, Currency: "RUB", AccountAmountMinor: -11000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "HOLD PB-DIR",
		}})

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var promRes *PromotionResult
		var promErr, dirErr error
		var dirCancelled bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-barrier
			promRes, promErr = svc.PromoteBatch(ctx, familyID, userID, b)
		}()
		go func() {
			defer wg.Done()
			<-barrier
			dirErr = database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, familyID, accountID, txID).Scan(&dirCancelled)
			})
		}()
		close(barrier)
		wg.Wait()

		if promErr != nil || dirErr != nil {
			t.Fatalf("unexpected errors: promErr=%v dirErr=%v", promErr, dirErr)
		}
		dirCount := 0
		if dirCancelled {
			dirCount = 1
		}
		if promRes.TransactionsCancelled+dirCount != 1 {
			t.Fatalf("expected exactly 1 cancellation winner across PromoteBatch (%d) and direct (%v)",
				promRes.TransactionsCancelled, dirCancelled)
		}
		if dirCancelled && promRes.TransactionsSkipped != 1 {
			t.Fatalf("when direct cancellation won, expected PromoteBatch TransactionsSkipped=1, got %+v", promRes)
		}
		assertCancelledLedgerInvariants(t, txID)
	})

	// 2. Direct cancellation vs Direct cancellation behind barrier
	t.Run("2_DirectCancelVsDirectCancel_Barrier", func(t *testing.T) {
		ext := "EXT-6B17-DD-" + uuid.NewString()[:8]
		txID := insertPending(ext, -12000, "HOLD DD")

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var c1, c2 bool
		var e1, e2 error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-barrier
			e1 = database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, familyID, accountID, txID).Scan(&c1)
			})
		}()
		go func() {
			defer wg.Done()
			<-barrier
			e2 = database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, familyID, accountID, txID).Scan(&c2)
			})
		}()
		close(barrier)
		wg.Wait()

		if e1 != nil || e2 != nil {
			t.Fatalf("unexpected errors: e1=%v e2=%v", e1, e2)
		}
		if c1 == c2 {
			t.Fatalf("expected exactly one TRUE and one FALSE, got c1=%v c2=%v", c1, c2)
		}
		assertCancelledLedgerInvariants(t, txID)
	})

	// 3. PromoteBatch vs PromoteBatch (two concurrent cancellations)
	t.Run("3_PromoteBatchVsPromoteBatch_ConcurrentCancellations", func(t *testing.T) {
		ext := "EXT-6B17-PP-C-" + uuid.NewString()[:8]
		txID := insertPending(ext, -13000, "HOLD PP-C")
		row := StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -13000, Currency: "RUB", AccountAmountMinor: -13000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "HOLD PP-C",
		}
		b1 := stageAndApprove([]StagedRowDTO{row})
		b2 := stageAndApprove([]StagedRowDTO{row})

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var r1, r2 *PromotionResult
		var e1, e2 error
		wg.Add(2)
		go func() { defer wg.Done(); <-barrier; r1, e1 = svc.PromoteBatch(ctx, familyID, userID, b1) }()
		go func() { defer wg.Done(); <-barrier; r2, e2 = svc.PromoteBatch(ctx, familyID, userID, b2) }()
		close(barrier)
		wg.Wait()

		if e1 != nil || e2 != nil {
			t.Fatalf("unexpected errors: e1=%v e2=%v", e1, e2)
		}
		if r1.TransactionsCancelled+r2.TransactionsCancelled != 1 || r1.TransactionsSkipped+r2.TransactionsSkipped != 1 {
			t.Fatalf("expected (cancelled=1, skipped=1), got r1=%+v r2=%+v", r1, r2)
		}
		assertCancelledLedgerInvariants(t, txID)
	})

	// 4. Settlement vs Cancellation race behind barrier
	t.Run("4_SettlementVsCancellation_Barrier", func(t *testing.T) {
		ext := "EXT-6B17-SC-" + uuid.NewString()[:8]
		txID := insertPending(ext, -14000, "HOLD SC")
		bSettle := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -14000, Currency: "RUB", AccountAmountMinor: -14000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "HOLD SC",
		}})
		bCancel := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -14000, Currency: "RUB", AccountAmountMinor: -14000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "HOLD SC",
		}})

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var rS, rC *PromotionResult
		var eS, eC error
		wg.Add(2)
		go func() { defer wg.Done(); <-barrier; rS, eS = svc.PromoteBatch(ctx, familyID, userID, bSettle) }()
		go func() { defer wg.Done(); <-barrier; rC, eC = svc.PromoteBatch(ctx, familyID, userID, bCancel) }()
		close(barrier)
		wg.Wait()

		wins := 0
		if eS == nil && rS.TransactionsSettled == 1 {
			wins++
		}
		if eC == nil && rC.TransactionsCancelled == 1 {
			wins++
		}
		if wins != 1 {
			t.Fatalf("expected exactly 1 winner between settlement and cancellation, got settle=(%+v,%v) cancel=(%+v,%v)", rS, eS, rC, eC)
		}
		var finalStatus string
		_ = database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, txID).Scan(&finalStatus)
		})
		if finalStatus != "posted" && finalStatus != "cancelled" {
			t.Fatalf("unexpected final status: %s", finalStatus)
		}
	})

	// 5. Two concurrent settlements behind barrier
	t.Run("5_TwoConcurrentSettlements_Barrier", func(t *testing.T) {
		ext := "EXT-6B17-SS-" + uuid.NewString()[:8]
		txID := insertPending(ext, -15000, "HOLD SS")
		row := StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -15000, Currency: "RUB", AccountAmountMinor: -15000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "HOLD SS",
		}
		b1 := stageAndApprove([]StagedRowDTO{row})
		b2 := stageAndApprove([]StagedRowDTO{row})

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var r1, r2 *PromotionResult
		var e1, e2 error
		wg.Add(2)
		go func() { defer wg.Done(); <-barrier; r1, e1 = svc.PromoteBatch(ctx, familyID, userID, b1) }()
		go func() { defer wg.Done(); <-barrier; r2, e2 = svc.PromoteBatch(ctx, familyID, userID, b2) }()
		close(barrier)
		wg.Wait()

		wins := 0
		if e1 == nil && r1.TransactionsSettled == 1 {
			wins++
		}
		if e2 == nil && r2.TransactionsSettled == 1 {
			wins++
		}
		if wins != 1 {
			t.Fatalf("expected exactly 1 settlement winner, got r1=(%+v,%v) r2=(%+v,%v)", r1, e1, r2, e2)
		}
		var status string
		var aeCount int
		_ = database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, txID).Scan(&status)
			return tx.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE bank_transaction_id=$1`, txID).Scan(&aeCount)
		})
		if status != "posted" || aeCount != 1 {
			t.Fatalf("expected posted with 1 accounting entry, got status=%s aeCount=%d", status, aeCount)
		}
	})

	// 6 & 7. Rollback during cancellation + subsequent retry + retry after completed cancellation
	t.Run("6_7_RollbackDuringCancellation_And_RetryAfterCancellation", func(t *testing.T) {
		ext := "EXT-6B17-RB-" + uuid.NewString()[:8]
		txID := insertPending(ext, -16000, "HOLD RB")

		// Simulated failure after cancel_pending_bank_transaction_atomic -> full rollback
		err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, familyID, accountID, txID).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				t.Errorf("expected true before rollback")
			}
			return errors.New("simulated_mid_tx_failure")
		})
		if err == nil {
			t.Fatal("expected simulated failure rollback")
		}

		// Retry via PromoteBatch succeeds and cancels exactly once
		b1 := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -16000, Currency: "RUB", AccountAmountMinor: -16000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "HOLD RB",
		}})
		res1, err1 := svc.PromoteBatch(ctx, familyID, userID, b1)
		if err1 != nil || res1.TransactionsCancelled != 1 {
			t.Fatalf("retry PromoteBatch failed: res=%+v err=%v", res1, err1)
		}
		assertCancelledLedgerInvariants(t, txID)

		// Retry after cancellation: PromoteBatch on an already-cancelled hold skips cleanly
		b2 := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -16000, Currency: "RUB", AccountAmountMinor: -16000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "HOLD RB",
		}})
		res2, err2 := svc.PromoteBatch(ctx, familyID, userID, b2)
		if err2 != nil || res2.TransactionsCancelled != 0 || res2.TransactionsSkipped != 1 {
			t.Fatalf("expected post-cancellation retry to skip cleanly, got res=%+v err=%v", res2, err2)
		}
	})

	// 8. Lock-order deadlock stress: simultaneous PromoteBatch + direct settle + direct cancel on holds in same account
	t.Run("8_LockOrderDeadlockStress_ZeroDeadlocks", func(t *testing.T) {
		extA := "EXT-6B17-DL-A-" + uuid.NewString()[:8]
		extB := "EXT-6B17-DL-B-" + uuid.NewString()[:8]
		extC := "EXT-6B17-DL-C-" + uuid.NewString()[:8]
		_ = insertPending(extA, -1000, "HOLD DL A")
		txB := insertPending(extB, -2000, "HOLD DL B")
		txC := insertPending(extC, -3000, "HOLD DL C")

		bA := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &extA, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -1000, Currency: "RUB", AccountAmountMinor: -1000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "HOLD DL A",
		}})

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-barrier
			_, errs[0] = svc.PromoteBatch(ctx, familyID, userID, bA)
		}()
		go func() {
			defer wg.Done()
			<-barrier
			fpB := ComputeImportFingerprint(accountID, "posted", &settled, now, -2000, "RUB", "HOLD DL B")
			errs[1] = database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `SELECT public.settle_pending_bank_transaction($1,$2,$3,$4,$5,$6,$7)`,
					familyID, accountID, txB, settled, int64(-2000), &extB, fpB)
				return err
			})
		}()
		go func() {
			defer wg.Done()
			<-barrier
			errs[2] = database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
				var ok bool
				return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, familyID, accountID, txC).Scan(&ok)
			})
		}()
		close(barrier)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d failed (possible deadlock/40P01): %v", i, err)
			}
		}
	})
}

// TestStage6B17_Finding003_UnicodeMixedScriptAndSingleCharSafety verifies that:
//   - All 5 Stage 6B.16 reproductions (Greek/Latin homoglyphs Cαfe/Ηotel/Αlpha and 1-char X/Я)
//     return AutoSettleEligible = false.
//   - Cyrillic+Greek intra-token homoglyphs return AutoSettleEligible = false.
//   - Legitimate inter-token mixed-script controls (Оплата STARBUCKS, Яндекс Go), Japanese Han+Kana,
//     Turkish I/İ/ı, German ß/ẞ, Greek accents, Ukrainian Cyrillic, leading zeros, CJK, Non-BMP, and
//     invalid UTF-8 behave safely and deterministically.
func TestStage6B17_Finding003_UnicodeMixedScriptAndSingleCharSafety(t *testing.T) {
	blocked := []struct {
		name string
		a, b string
	}{
		{"GreekLat_Cafe_vs_CafePushkin", "Cαfe", "Cαfe Pushkin"},
		{"GreekLat_Hotel_vs_HotelRitz", "Ηotel", "Ηotel Ritz"},
		{"GreekLat_Alpha_vs_AlphaPushkin", "Αlpha", "Αlpha Pushkin"},
		{"CyrGreek_Cafe_vs_CafePushkin", "Кαфе", "Кαфе Пушкин"},
		{"CyrLat_Cafe_vs_CafePushkin", "Сafé", "Сafé Pushkin"},
		{"OneChar_X_vs_KS", "X", "KS"},
		{"OneChar_Ya_vs_YA", "Я", "YA"},
		{"OneChar_X_vs_X", "X", "X"},
		{"OneChar_Shch_vs_SHCH", "Щ", "SHCH"},
		{"CJK_TokyoCafe_vs_OsakaCafe", "東京カフェ", "大阪カフェ"},
		{"CJK_SingleChar_Different", "Shop 東", "Shop 西"},
		{"NonBMP_SharedPrefix_Different", "Brand 𐐀𐐁𐐂", "Brand 𐐃𐐄𐐅"},
		{"LeadingZero_Mismatch", "Branch 0042", "Branch 42"},
	}
	for _, tc := range blocked {
		ev := EvaluateMerchantMatch(nil, tc.a, nil, tc.b)
		if ev.AutoSettleEligible {
			t.Errorf("%s: MUST return AutoSettleEligible=false, got cls=%d auto=%v conflict=%v",
				tc.name, ev.Classification, ev.AutoSettleEligible, ev.HasConflictingTokens)
		}
	}

	allowed := []struct {
		name string
		a, b string
	}{
		{"InterToken_OplataStarbucks", "Оплата STARBUCKS", "STARBUCKS"},
		{"InterToken_YandexGo", "Яндекс Go", "Yandex Go"},
		{"InterToken_OOOApple", "ООО Apple", "Apple"},
		{"Japanese_HanKana_Exact", "東京カフェ", "東京カフェ"},
		{"Turkish_ISIK_Upper_LowerDotless", "IŞIK", "ışık"},
		{"Turkish_ISIK_ASCII", "IŞIK", "isik"},
		{"Turkish_ISTANBUL_Dotted", "İSTANBUL", "istanbul"},
		{"German_Strasse_SharpS", "STRAẞE", "STRASSE"},
		{"Greek_Accented_NFC_NFD", "Καφέ Αθήνα", "Καφε\u0301 Αθη\u0301να"},
		{"Ukrainian_Kyiv", "Київ", "Kiiv"},
		{"LeadingZero_Exact", "Branch 0042", "Branch 0042"},
	}
	for _, tc := range allowed {
		ev := EvaluateMerchantMatch(nil, tc.a, nil, tc.b)
		if !ev.AutoSettleEligible {
			t.Errorf("%s: expected AutoSettleEligible=true, got cls=%d auto=%v conflict=%v",
				tc.name, ev.Classification, ev.AutoSettleEligible, ev.HasConflictingTokens)
		}
	}

	// Determinism on invalid UTF-8 & combining marks
	for _, in := range []string{"\xff\xfe", "Cafe\xffPushkin", "Caf\xc3", "\u0301\u0308", "Cafe" + strings.Repeat("\u0301", 256)} {
		if CanonicalizeUnicodeForMatching(in) != CanonicalizeUnicodeForMatching(in) {
			t.Errorf("non-deterministic canonicalization for %q", in)
		}
	}
}
