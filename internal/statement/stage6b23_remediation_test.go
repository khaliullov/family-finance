package statement

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/database"
)

// TestStage6B23_Limitation001_PerRowMultiOverrideLifecycle verifies all 10 Stage 6B.23 Section 1
// requirements for multiple manual lifecycle overrides within a single batch (Migration 000025).
func TestStage6B23_Limitation001_PerRowMultiOverrideLifecycle(t *testing.T) {
	ctx := context.Background()
	appPool := getAppPool(t)
	defer appPool.Close()
	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("admin pool failed: %v", err)
	}
	defer adminPool.Close()

	svc := NewService(appPool, testCryptoKey, NewParserRegistry())
	sptr := func(s string) *string { return &s }
	jan1 := time.Date(2026, 1, 1, 10, 0, 0, 123456000, time.UTC)
	jan3 := time.Date(2026, 1, 3, 14, 0, 0, 654321000, time.UTC)

	seedPending := func(t *testing.T, fam, usr, acc uuid.UUID, ext string, amt int64, merch, desc string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		fp := ComputeImportFingerprint(acc, "pending", nil, jan1, amt, "RUB", desc)
		if err := database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
				) VALUES ($1,$2,$3,$4,$5,1,$6,'RUB',$6,'RUB','pending','purchase',$7,$8,$9,'*1234')
			`, id, fam, acc, ext, fp, amt, jan1, sptr(merch), desc); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1,$2,$3,$4,$5,'RUB','expense',$6,'household',$7,FALSE,FALSE)
			`, uuid.New(), fam, id, acc, amt, usr, jan1)
			return err
		}); err != nil {
			t.Fatalf("seedPending failed: %v", err)
		}
		return id
	}

	assertSettledLedger := func(t *testing.T, fam, txID uuid.UUID, wantAmt int64) {
		t.Helper()
		var status string
		var accAmt, aeSum int64
		var aeCnt int
		if err := database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE family_id=$1 AND id=$2`, fam, txID).Scan(&status, &accAmt); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT count(*), COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1 AND bank_transaction_id=$2`, fam, txID).Scan(&aeCnt, &aeSum)
		}); err != nil {
			t.Fatalf("verify settled ledger failed: %v", err)
		}
		if status != "posted" || accAmt != wantAmt || aeCnt != 1 || aeSum != wantAmt {
			t.Fatalf("settled DB state mismatch for tx %s: status=%s accAmt=%d aeCnt=%d aeSum=%d (want posted/%d/1/%d)",
				txID, status, accAmt, aeCnt, aeSum, wantAmt, wantAmt)
		}
	}

	assertPendingUntouched := func(t *testing.T, fam, txID uuid.UUID, wantAmt int64) {
		t.Helper()
		var status string
		var accAmt, aeSum int64
		var aeCnt int
		if err := database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE family_id=$1 AND id=$2`, fam, txID).Scan(&status, &accAmt); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT count(*), COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1 AND bank_transaction_id=$2`, fam, txID).Scan(&aeCnt, &aeSum)
		}); err != nil {
			t.Fatalf("verify pending untouched failed: %v", err)
		}
		if status != "pending" || accAmt != wantAmt || aeCnt != 1 || aeSum != wantAmt {
			t.Fatalf("pending hold mutated for tx %s: status=%s accAmt=%d aeCnt=%d aeSum=%d (want pending/%d/1/%d)",
				txID, status, accAmt, aeCnt, aeSum, wantAmt, wantAmt)
		}
	}

	// 1 & 2. Two and Three manual overrides in the same batch (mixed apply_settlement + release_pending)
	t.Run("01_02_TwoAndThreeManualOverridesInOneBatch_AllPromoteCleanly", func(t *testing.T) {
		for _, count := range []int{2, 3} {
			t.Run(fmt.Sprintf("%d_overrides", count), func(t *testing.T) {
				fam, usr, acc := setupStatementTenantFixture(t)
				txIDs := make([]uuid.UUID, count)
				dtos := make([]StagedRowDTO, count)
				for i := 0; i < count; i++ {
					ext := fmt.Sprintf("EXT-6B23-MULTI-%d-%d-%s", count, i, uuid.NewString()[:6])
					txIDs[i] = seedPending(t, fam, usr, acc, ext, -10000, fmt.Sprintf("Hold %d", i), fmt.Sprintf("HOLD DESC %d", i))
					if i == count-1 && count == 3 {
						// 3rd row exercises release_pending alongside apply_settlement rows
						dtos[i] = StagedRowDTO{
							RowIndex: i + 1, SourceExternalID: &ext, TransactionTime: jan1,
							AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
							OperationType: "purchase", BookingStatus: "cancelled",
							MerchantName: sptr(fmt.Sprintf("Different Cancelled %d", i)), RawDescription: fmt.Sprintf("CANCELLED DIFF %d", i), CardMask: sptr("*1234"),
						}
					} else {
						dtos[i] = StagedRowDTO{
							RowIndex: i + 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
							AmountMinor: int64(-25000 - i*100), Currency: "RUB", AccountAmountMinor: int64(-25000 - i*100), AccountCurrency: "RUB",
							OperationType: "purchase", BookingStatus: "posted",
							MerchantName: sptr(fmt.Sprintf("Different Settled %d", i)), RawDescription: fmt.Sprintf("POSTED DIFF %d", i), CardMask: sptr("*1234"),
						}
					}
				}

				p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: dtos}}
				b, err := svc.UploadAndStage(ctx, fam, usr, acc, "multi.csv", bytes.NewReader([]byte("x")), 1, p)
				if err != nil {
					t.Fatalf("UploadAndStage failed: %v", err)
				}
				prev, err := svc.GetImportPreview(ctx, fam, b.ID)
				if err != nil || len(prev.Rows) != count {
					t.Fatalf("GetImportPreview failed: err=%v len=%d", err, len(prev.Rows))
				}

				for i := 0; i < count; i++ {
					act := ResolutionActionApplySettlement
					if dtos[i].BookingStatus == "cancelled" {
						act = ResolutionActionReleasePending
					}
					if _, err := svc.UpdateStagedRow(ctx, fam, usr, b.ID, prev.Rows[i].ID, UpdateStagedRowRequest{
						ResolutionAction:    &act,
						MatchedExistingTxID: &txIDs[i],
						OverrideReason:      sptr(fmt.Sprintf("verified row %d", i+1)),
					}); err != nil {
						t.Fatalf("UpdateStagedRow[%d] failed: %v", i, err)
					}
				}

				if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); err != nil {
					t.Fatalf("ApproveBatch failed: %v", err)
				}
				res, err := svc.PromoteBatch(ctx, fam, usr, b.ID)
				if err != nil {
					t.Fatalf("PromoteBatch failed for %d-override batch: %v", count, err)
				}
				wantSettled := count
				wantCancelled := 0
				if count == 3 {
					wantSettled = 2
					wantCancelled = 1
				}
				if res.TransactionsSettled != wantSettled || res.TransactionsCancelled != wantCancelled {
					t.Fatalf("unexpected promotion stats: %+v (want settled=%d cancelled=%d)", res, wantSettled, wantCancelled)
				}

				// Verify DB state: bank_transactions, accounting_entries, and all overrides consumed exactly once
				for i := 0; i < count; i++ {
					if dtos[i].BookingStatus == "cancelled" {
						var st string
						var aeClass string
						_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
							_ = tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, txIDs[i]).Scan(&st)
							return tx.QueryRow(ctx, `SELECT classification FROM public.accounting_entries WHERE bank_transaction_id=$1`, txIDs[i]).Scan(&aeClass)
						})
						if st != "cancelled" || aeClass != "excluded" {
							t.Fatalf("row %d hold not cancelled/excluded: st=%s cls=%s", i, st, aeClass)
						}
					} else {
						assertSettledLedger(t, fam, txIDs[i], dtos[i].AccountAmountMinor)
					}
					var consumedCnt, revokedCnt, activeCnt int
					_ = adminPool.QueryRow(ctx, `
						SELECT count(*) FILTER (WHERE consumed_at IS NOT NULL),
						       count(*) FILTER (WHERE revoked_at IS NOT NULL),
						       count(*) FILTER (WHERE consumed_at IS NULL AND revoked_at IS NULL)
						FROM public.staged_lifecycle_overrides WHERE staged_row_id = $1
					`, prev.Rows[i].ID).Scan(&consumedCnt, &revokedCnt, &activeCnt)
					if consumedCnt != 1 || revokedCnt != 0 || activeCnt != 0 {
						t.Fatalf("row %d override state mismatch: consumed=%d revoked=%d active=%d", i, consumedCnt, revokedCnt, activeCnt)
					}
				}
			})
		}
	})

	// 3. Override row 1, then edit unrelated row 2 -> override row 1 remains valid and promotes!
	t.Run("03_OverrideRow1_EditUnrelatedRow2_Row1RemainsValid", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext1 := "EXT-6B23-UNREL1-" + uuid.NewString()[:6]
		ext2 := "EXT-6B23-UNREL2-" + uuid.NewString()[:6]
		tx1 := seedPending(t, fam, usr, acc, ext1, -10000, "Hold One", "HOLD ONE")
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{
			{
				RowIndex: 1, SourceExternalID: &ext1, TransactionTime: jan1, SettledTime: &jan3,
				AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Diff One"), RawDescription: "DIFF ONE", CardMask: sptr("*1234"),
			},
			{
				RowIndex: 2, SourceExternalID: &ext2, TransactionTime: jan1, SettledTime: &jan3,
				AmountMinor: -3000, Currency: "RUB", AccountAmountMinor: -3000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Normal Store"), RawDescription: "NORMAL STORE", CardMask: sptr("*1234"),
			},
		}}}
		b, err := svc.UploadAndStage(ctx, fam, usr, acc, "unrel.csv", bytes.NewReader([]byte("x")), 1, p)
		if err != nil {
			t.Fatal(err)
		}
		prev, _ := svc.GetImportPreview(ctx, fam, b.ID)
		actSettle := ResolutionActionApplySettlement
		if _, err := svc.UpdateStagedRow(ctx, fam, usr, b.ID, prev.Rows[0].ID, UpdateStagedRowRequest{
			ResolutionAction: &actSettle, MatchedExistingTxID: &tx1, OverrideReason: sptr("confirmed row 1"),
		}); err != nil {
			t.Fatalf("override row 1 failed: %v", err)
		}
		// Edit unrelated row 2 (reclassify operation_type -> fee, bumping batch_revision)
		opFee := "fee"
		if _, err := svc.UpdateStagedRow(ctx, fam, usr, b.ID, prev.Rows[1].ID, UpdateStagedRowRequest{
			OperationType: &opFee,
		}); err != nil {
			t.Fatalf("edit row 2 failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}
		res, err := svc.PromoteBatch(ctx, fam, usr, b.ID)
		if err != nil || res.TransactionsSettled != 1 || res.TransactionsCommitted != 1 {
			t.Fatalf("expected settled=1 committed=1, got res=%+v err=%v", res, err)
		}
		assertSettledLedger(t, fam, tx1, -25000)
	})

	// 4 & 5. Mutate row 1 -> revoked; mutate and restore original value -> STILL revoked!
	t.Run("04_05_MutateRow1_AndMutateRestore_StaysRevoked", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B23-MUT-" + uuid.NewString()[:6]
		tx1 := seedPending(t, fam, usr, acc, ext, -10000, "Hold Mut", "HOLD MUT")
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Diff Mut"), RawDescription: "ORIG DESC", CardMask: sptr("*1234"),
		}}}}
		b, _ := svc.UploadAndStage(ctx, fam, usr, acc, "mut.csv", bytes.NewReader([]byte("x")), 1, p)
		prev, _ := svc.GetImportPreview(ctx, fam, b.ID)
		rowID := prev.Rows[0].ID
		actSettle := ResolutionActionApplySettlement
		if _, err := svc.UpdateStagedRow(ctx, fam, usr, b.ID, rowID, UpdateStagedRowRequest{
			ResolutionAction: &actSettle, MatchedExistingTxID: &tx1, OverrideReason: sptr("confirmed"),
		}); err != nil {
			t.Fatal(err)
		}
		// Mutate raw_description and immediately restore identical original value
		if _, err := adminPool.Exec(ctx, `UPDATE public.staged_bank_transactions SET raw_description = 'CHANGED' WHERE id = $1`, rowID); err != nil {
			t.Fatal(err)
		}
		if _, err := adminPool.Exec(ctx, `UPDATE public.staged_bank_transactions SET raw_description = 'ORIG DESC' WHERE id = $1`, rowID); err != nil {
			t.Fatal(err)
		}
		var revokedCnt int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.staged_lifecycle_overrides WHERE staged_row_id=$1 AND revoked_at IS NOT NULL`, rowID).Scan(&revokedCnt)
		if revokedCnt != 1 {
			t.Fatalf("expected override permanently revoked, got revokedCnt=%d", revokedCnt)
		}
		_, _ = svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{})
		if _, err := svc.PromoteBatch(ctx, fam, usr, b.ID); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected fail-closed ErrUnresolvedStagedRows after mutate+restore, got %v", err)
		}
		assertPendingUntouched(t, fam, tx1, -10000)
	})

	// 6 & 7. Revoke override (no replay) & double consumption rejected
	t.Run("06_07_RevokeNoReplay_AndDoubleConsumptionRejected", func(t *testing.T) {
		// Revoke -> ResolveStagedTransaction replay fails closed
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B23-REV-" + uuid.NewString()[:6]
		tx1 := seedPending(t, fam, usr, acc, ext, -10000, "Hold Rev", "HOLD REV")
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Diff Rev"), RawDescription: "DIFF REV", CardMask: sptr("*1234"),
		}}}}
		b, _ := svc.UploadAndStage(ctx, fam, usr, acc, "rev.csv", bytes.NewReader([]byte("x")), 1, p)
		prev, _ := svc.GetImportPreview(ctx, fam, b.ID)
		rowID := prev.Rows[0].ID
		actSettle := ResolutionActionApplySettlement
		_, _ = svc.UpdateStagedRow(ctx, fam, usr, b.ID, rowID, UpdateStagedRowRequest{
			ResolutionAction: &actSettle, MatchedExistingTxID: &tx1, OverrideReason: sptr("confirmed"),
		})
		_ = svc.ResolveStagedTransactionAsUser(ctx, fam, usr, rowID, ResolutionActionSkipDuplicate)
		_ = svc.ResolveStagedTransaction(ctx, fam, rowID, ResolutionActionApplySettlement)
		_, _ = svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{})
		if _, err := svc.PromoteBatch(ctx, fam, usr, b.ID); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected replay after revoke to fail closed, got %v", err)
		}
		assertPendingUntouched(t, fam, tx1, -10000)

		// Consume once -> second consume_staged_lifecycle_override returns false
		_, _ = svc.UpdateStagedRow(ctx, fam, usr, b.ID, rowID, UpdateStagedRowRequest{
			ResolutionAction: &actSettle, MatchedExistingTxID: &tx1, OverrideReason: sptr("fresh override"),
		})
		_, _ = svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{})
		if err := database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE public.statement_import_batches SET status='promoting' WHERE family_id=$1 AND id=$2`, fam, b.ID); err != nil {
				return err
			}
			repo := NewRepository()
			row, err := repo.GetStagedTransactionByID(ctx, tx, fam, rowID)
			if err != nil {
				return err
			}
			ex, err := lookupExistingTxByID(ctx, tx, fam, acc, tx1)
			if err != nil {
				return err
			}
			ok1, err := consumeDBStagedLifecycleOverride(ctx, tx, fam, acc, b.ID, row, ex, ResolutionActionApplySettlement)
			if err != nil || !ok1 {
				return fmt.Errorf("expected first consume=true, got ok=%v err=%v", ok1, err)
			}
			ok2, err := consumeDBStagedLifecycleOverride(ctx, tx, fam, acc, b.ID, row, ex, ResolutionActionApplySettlement)
			if err != nil || ok2 {
				return fmt.Errorf("expected second consume=false, got ok=%v err=%v", ok2, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("double consumption check failed: %v", err)
		}
	})

	// 8. Concurrent override consumption across multi-override batch -> zero deadlocks, zero double settlement
	t.Run("08_ConcurrentMultiOverridePromote_NoDoubleSettlement", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext1 := "EXT-6B23-CONC1-" + uuid.NewString()[:6]
		ext2 := "EXT-6B23-CONC2-" + uuid.NewString()[:6]
		tx1 := seedPending(t, fam, usr, acc, ext1, -10000, "Hold C1", "HOLD C1")
		tx2 := seedPending(t, fam, usr, acc, ext2, -10000, "Hold C2", "HOLD C2")
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{
			{
				RowIndex: 1, SourceExternalID: &ext1, TransactionTime: jan1, SettledTime: &jan3,
				AmountMinor: -22000, Currency: "RUB", AccountAmountMinor: -22000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Diff C1"), RawDescription: "DIFF C1", CardMask: sptr("*1234"),
			},
			{
				RowIndex: 2, SourceExternalID: &ext2, TransactionTime: jan1, SettledTime: &jan3,
				AmountMinor: -24000, Currency: "RUB", AccountAmountMinor: -24000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Diff C2"), RawDescription: "DIFF C2", CardMask: sptr("*1234"),
			},
		}}}
		b, _ := svc.UploadAndStage(ctx, fam, usr, acc, "conc.csv", bytes.NewReader([]byte("x")), 1, p)
		prev, _ := svc.GetImportPreview(ctx, fam, b.ID)
		actSettle := ResolutionActionApplySettlement
		_, _ = svc.UpdateStagedRow(ctx, fam, usr, b.ID, prev.Rows[0].ID, UpdateStagedRowRequest{ResolutionAction: &actSettle, MatchedExistingTxID: &tx1, OverrideReason: sptr("c1")})
		_, _ = svc.UpdateStagedRow(ctx, fam, usr, b.ID, prev.Rows[1].ID, UpdateStagedRowRequest{ResolutionAction: &actSettle, MatchedExistingTxID: &tx2, OverrideReason: sptr("c2")})
		_, _ = svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{})

		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]*PromotionResult, 3)
		errs := make([]error, 3)
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx], errs[idx] = svc.PromoteBatch(ctx, fam, usr, b.ID)
			}(i)
		}
		close(start)
		wg.Wait()

		totalSettled := 0
		for i := 0; i < 3; i++ {
			if errs[i] != nil {
				var pgErr *pgconn.PgError
				if errors.As(errs[i], &pgErr) && pgErr.Code == "40P01" {
					t.Fatalf("DEADLOCK on concurrent multi-override promote: %v", errs[i])
				}
				t.Fatalf("concurrent promote[%d] error: %v", i, errs[i])
			}
			totalSettled += results[i].TransactionsSettled
		}
		if totalSettled != 2 {
			t.Fatalf("expected total settled=2 across 3 concurrent promotions, got %d", totalSettled)
		}
		assertSettledLedger(t, fam, tx1, -22000)
		assertSettledLedger(t, fam, tx2, -24000)
	})

	// 9 & 10. Batch revision changed after approval -> ErrRevisionMismatch; editing overridden row after approval -> fails closed!
	t.Run("09_10_PostApprovalBatchBumpAndRowEdit_FailClosed", func(t *testing.T) {
		// 9. Post-approval batch_revision bump -> ErrRevisionMismatch
		fam1, usr1, acc1 := setupStatementTenantFixture(t)
		ext1 := "EXT-6B23-POSTAPP1-" + uuid.NewString()[:6]
		tx1 := seedPending(t, fam1, usr1, acc1, ext1, -10000, "Hold PA1", "HOLD PA1")
		p1 := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext1, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Diff PA1"), RawDescription: "DIFF PA1", CardMask: sptr("*1234"),
		}}}}
		b1, _ := svc.UploadAndStage(ctx, fam1, usr1, acc1, "pa1.csv", bytes.NewReader([]byte("x")), 1, p1)
		prev1, _ := svc.GetImportPreview(ctx, fam1, b1.ID)
		actSettle := ResolutionActionApplySettlement
		_, _ = svc.UpdateStagedRow(ctx, fam1, usr1, b1.ID, prev1.Rows[0].ID, UpdateStagedRowRequest{ResolutionAction: &actSettle, MatchedExistingTxID: &tx1, OverrideReason: sptr("pa1")})
		_, _ = svc.ApproveBatch(ctx, fam1, usr1, b1.ID, ApproveBatchRequest{})
		if _, err := adminPool.Exec(ctx, `UPDATE public.statement_import_batches SET batch_revision = batch_revision + 1 WHERE id = $1`, b1.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.PromoteBatch(ctx, fam1, usr1, b1.ID); !errors.Is(err, ErrRevisionMismatch) {
			t.Fatalf("expected ErrRevisionMismatch after post-approval batch_revision bump, got %v", err)
		}
		assertPendingUntouched(t, fam1, tx1, -10000)

		// 10. Edit overridden row after approval -> revokes approval (ErrBatchNotApproved) AND revokes override (re-approving still fails closed!)
		fam2, usr2, acc2 := setupStatementTenantFixture(t)
		ext2 := "EXT-6B23-POSTAPP2-" + uuid.NewString()[:6]
		tx2 := seedPending(t, fam2, usr2, acc2, ext2, -10000, "Hold PA2", "HOLD PA2")
		p2 := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext2, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Diff PA2"), RawDescription: "DIFF PA2", CardMask: sptr("*1234"),
		}}}}
		b2, _ := svc.UploadAndStage(ctx, fam2, usr2, acc2, "pa2.csv", bytes.NewReader([]byte("x")), 1, p2)
		prev2, _ := svc.GetImportPreview(ctx, fam2, b2.ID)
		_, _ = svc.UpdateStagedRow(ctx, fam2, usr2, b2.ID, prev2.Rows[0].ID, UpdateStagedRowRequest{ResolutionAction: &actSettle, MatchedExistingTxID: &tx2, OverrideReason: sptr("pa2")})
		_, _ = svc.ApproveBatch(ctx, fam2, usr2, b2.ID, ApproveBatchRequest{})
		opFee := "fee"
		_, _ = svc.UpdateStagedRow(ctx, fam2, usr2, b2.ID, prev2.Rows[0].ID, UpdateStagedRowRequest{OperationType: &opFee})
		if _, err := svc.PromoteBatch(ctx, fam2, usr2, b2.ID); !errors.Is(err, ErrBatchNotApproved) {
			t.Fatalf("expected ErrBatchNotApproved immediately after post-approval row edit, got %v", err)
		}
		// Even after re-approving, row 1's override was revoked by editing row 1 -> PromoteBatch MUST fail closed!
		_, _ = svc.ApproveBatch(ctx, fam2, usr2, b2.ID, ApproveBatchRequest{})
		if _, err := svc.PromoteBatch(ctx, fam2, usr2, b2.ID); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ErrUnresolvedStagedRows after re-approving modified overridden row, got %v", err)
		}
		assertPendingUntouched(t, fam2, tx2, -10000)
	})
}

// TestStage6B23_Limitation002_MCCProvenanceAndCompatibility verifies all Stage 6B.23 Section 2
// MCC provenance rules, removed categories (7011/7512), and DB-level fail-closed guarantees.
func TestStage6B23_Limitation002_MCCProvenanceAndCompatibility(t *testing.T) {
	ctx := context.Background()
	appPool := getAppPool(t)
	defer appPool.Close()
	svc := NewService(appPool, testCryptoKey, NewParserRegistry())
	sptr := func(s string) *string { return &s }
	iptr := func(i int) *int { return &i }
	jan1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	jan3 := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)

	// 1. Unit matrix of isTippingEligibleMCCPair
	mccCases := []struct {
		name         string
		exMCC, stMCC *int
		want         bool
	}{
		{"ex_nil_st_5812_csv_only_rejected", nil, iptr(5812), false},
		{"ex_nil_st_7011_csv_only_rejected", nil, iptr(7011), false},
		{"ex_5812_st_7011_contradict_rejected", iptr(5812), iptr(7011), false},
		{"ex_7011_st_5812_contradict_rejected", iptr(7011), iptr(5812), false},
		{"ex_5812_st_5813_two_tipping_contradict_rejected", iptr(5812), iptr(5813), false},
		{"ex_7011_st_7011_hotel_removed", iptr(7011), iptr(7011), false},
		{"ex_7512_st_7512_car_rental_removed", iptr(7512), iptr(7512), false},
		{"ex_5411_st_5812_retail_vs_tip_rejected", iptr(5411), iptr(5812), false},
		{"ex_nil_st_nil_both_missing", nil, nil, false},
		{"ex_invalid_zero", iptr(0), iptr(5812), false},
		{"ex_invalid_negative", iptr(-5812), iptr(5812), false},
		{"ex_invalid_over_9999", iptr(15812), iptr(15812), false},
		{"ex_5812_st_invalid_zero", iptr(5812), iptr(0), false},
		{"ex_5812_st_invalid_over_9999", iptr(5812), iptr(99999), false},
		{"ex_5812_st_5812_restaurant_ok", iptr(5812), iptr(5812), true},
		{"ex_5814_st_5814_cafe_ok", iptr(5814), iptr(5814), true},
		{"ex_4121_st_4121_taxi_ok", iptr(4121), iptr(4121), true},
		{"ex_5811_st_5811_caterers_ok", iptr(5811), iptr(5811), true},
		{"ex_5813_st_5813_bar_ok", iptr(5813), iptr(5813), true},
		{"ex_5812_st_nil_trusted_db_mcc_ok", iptr(5812), nil, true},
	}
	for _, tc := range mccCases {
		got := isTippingEligibleMCCPair(tc.exMCC, tc.stMCC)
		if got != tc.want {
			t.Errorf("%s: isTippingEligibleMCCPair(%v, %v) = %v, want %v", tc.name, tc.exMCC, tc.stMCC, got, tc.want)
		}
	}

	// 2. End-to-end PostgreSQL verification for negative & positive MCC provenance cases (+10% RUB delta: >2% general, <15% tipping)
	e2eCases := []struct {
		name          string
		exMCC, stMCC  *int
		merchant      string
		wantAutoMatch bool
	}{
		{"csv_only_5812_when_db_nil_fails_closed", nil, iptr(5812), "Local Store", false},
		{"csv_only_7011_when_db_nil_fails_closed", nil, iptr(7011), "Grand Hotel", false},
		{"contradictory_5812_vs_7011_fails_closed", iptr(5812), iptr(7011), "Hotel Restaurant", false},
		{"contradictory_7011_vs_5812_fails_closed", iptr(7011), iptr(5812), "Hotel Restaurant", false},
		{"removed_car_rental_7512_fails_closed", iptr(7512), iptr(7512), "Hertz Rental", false},
		{"merchant_name_restaurant_tip_cafe_no_mcc_fails_closed", nil, nil, "Restaurant Tip Cafe", false},
		{"retail_5411_vs_csv_5812_fails_closed", iptr(5411), iptr(5812), "Supermarket", false},
		{"trusted_5812_matching_5812_auto_settles", iptr(5812), iptr(5812), "Bistro Paris", true},
		{"trusted_5812_with_csv_nil_auto_settles", iptr(5812), nil, "Bistro Paris", true},
	}
	for _, tc := range e2eCases {
		t.Run(tc.name, func(t *testing.T) {
			fam, usr, acc := setupStatementTenantFixture(t)
			ext := "EXT-6B23-MCC-" + uuid.NewString()[:8]
			txID := uuid.New()
			fp := ComputeImportFingerprint(acc, "pending", nil, jan1, -100000, "RUB", strings.ToUpper(tc.merchant))
			if err := database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.bank_transactions (
						id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
						amount_minor, currency, account_amount_minor, account_currency,
						booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask, mcc
					) VALUES ($1,$2,$3,$4,$5,1,-100000,'RUB',-100000,'RUB','pending','purchase',$6,$7,$8,'*1234',$9)
				`, txID, fam, acc, ext, fp, jan1, sptr(tc.merchant), strings.ToUpper(tc.merchant), tc.exMCC); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `
					INSERT INTO public.accounting_entries (
						id, family_id, bank_transaction_id, account_id, amount_minor, currency,
						classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
					) VALUES ($1,$2,$3,$4,-100000,'RUB','expense',$5,'household',$6,FALSE,FALSE)
				`, uuid.New(), fam, txID, acc, usr, jan1)
				return err
			}); err != nil {
				t.Fatalf("seed failed: %v", err)
			}

			p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{{
				RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
				AmountMinor: -110000, Currency: "RUB", AccountAmountMinor: -110000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted",
				MerchantName: sptr(tc.merchant), RawDescription: strings.ToUpper(tc.merchant), CardMask: sptr("*1234"), MCC: tc.stMCC,
			}}}}
			b, err := svc.UploadAndStage(ctx, fam, usr, acc, "mcc.csv", bytes.NewReader([]byte("x")), 1, p)
			if err != nil {
				t.Fatalf("UploadAndStage failed: %v", err)
			}
			prev, _ := svc.GetImportPreview(ctx, fam, b.ID)
			row := prev.Rows[0]
			if tc.wantAutoMatch {
				if row.DuplicateStatus != DuplicateStatusSettlementUpdate || row.ResolutionAction != ResolutionActionApplySettlement || row.MatchedExistingTxID == nil || *row.MatchedExistingTxID != txID {
					t.Fatalf("expected auto settlement_update, got %+v", row)
				}
			} else {
				if row.DuplicateStatus != DuplicateStatusPotential || row.ResolutionAction != ResolutionActionPending || row.MatchedExistingTxID != nil {
					t.Fatalf("expected fail-closed potential_duplicate/pending/nil, got %+v", row)
				}
				// Verify pending hold & accounting entries completely untouched
				var st string
				var amt, aeSum int64
				var aeCnt int
				_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
					_ = tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE id=$1`, txID).Scan(&st, &amt)
					return tx.QueryRow(ctx, `SELECT count(*), COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE bank_transaction_id=$1`, txID).Scan(&aeCnt, &aeSum)
				})
				if st != "pending" || amt != -100000 || aeCnt != 1 || aeSum != -100000 {
					t.Fatalf("pending hold was unexpectedly mutated: st=%s amt=%d aeCnt=%d aeSum=%d", st, amt, aeCnt, aeSum)
				}
			}
		})
	}
}

// TestStage6B23_Limitation003_CurrencyAwareSettlementCaps verifies centralized currency-calibrated
// settlement caps across RUB, USD, EUR, GBP, KZT, JPY (0-decimal), unknown currencies, and overflow safety.
func TestStage6B23_Limitation003_CurrencyAwareSettlementCaps(t *testing.T) {
	ctx := context.Background()
	appPool := getAppPool(t)
	defer appPool.Close()
	svc := NewService(appPool, testCryptoKey, NewParserRegistry())
	sptr := func(s string) *string { return &s }
	iptr := func(i int) *int { return &i }
	mccTip := iptr(5812)
	jan1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	jan3 := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name               string
		exAcc, stAcc       int64
		exAccCur, stAccCur string
		exOp, stOp         int64
		exOpCur, stOpCur   string
		exMCC, stMCC       *int
		want               bool
	}{
		// RUB (2 decimals): exact Stage 6B.21 bounds preserved without relaxation
		{"RUB_general_at_cap_5000", -500000, -505000, "RUB", "RUB", -500000, -505000, "RUB", "RUB", nil, nil, true},
		{"RUB_general_above_cap_5001", -500000, -505001, "RUB", "RUB", -500000, -505001, "RUB", "RUB", nil, nil, false},
		{"RUB_billing_at_cap_10000", -500000, -510000, "RUB", "RUB", -500000, -500000, "RUB", "RUB", nil, nil, true},
		{"RUB_billing_above_cap_10001", -500000, -510001, "RUB", "RUB", -500000, -500000, "RUB", "RUB", nil, nil, false},
		{"RUB_tip_at_cap_150000", -2000000, -2150000, "RUB", "RUB", -2000000, -2150000, "RUB", "RUB", mccTip, mccTip, true},
		{"RUB_tip_above_cap_150001", -2000000, -2150001, "RUB", "RUB", -2000000, -2150001, "RUB", "RUB", mccTip, mccTip, false},
		{"RUB_fx_at_cap_250000", -5000000, -5250000, "RUB", "RUB", -50000, -50000, "USD", "USD", nil, nil, true},
		{"RUB_fx_above_cap_250001", -5000000, -5250001, "RUB", "RUB", -50000, -50000, "USD", "USD", nil, nil, false},

		// USD (2 decimals): $1 retail, $2 billing-only, $25 tip, $50 pure FX (kills $1,400 tip / $2,400 FX!)
		{"USD_general_at_cap_100", -10000, -10100, "USD", "USD", -10000, -10100, "USD", "USD", nil, nil, true},
		{"USD_general_above_cap_101", -10000, -10101, "USD", "USD", -10000, -10101, "USD", "USD", nil, nil, false},
		{"USD_billing_at_cap_200", -10000, -10200, "USD", "USD", -10000, -10000, "USD", "USD", nil, nil, true},
		{"USD_billing_above_cap_201", -10000, -10201, "USD", "USD", -10000, -10000, "USD", "USD", nil, nil, false},
		{"USD_tip_at_cap_2500", -20000, -22500, "USD", "USD", -20000, -22500, "USD", "USD", mccTip, mccTip, true},
		{"USD_tip_above_cap_2501", -20000, -22501, "USD", "USD", -20000, -22501, "USD", "USD", mccTip, mccTip, false},
		{"USD_stage6b22_1400_tip_rejected", -1000000, -1140000, "USD", "USD", -1000000, -1140000, "USD", "USD", mccTip, mccTip, false},
		{"USD_fx_at_cap_5000", -100000, -105000, "USD", "USD", -90000, -90000, "EUR", "EUR", nil, nil, true},
		{"USD_fx_above_cap_5001", -100000, -105001, "USD", "USD", -90000, -90000, "EUR", "EUR", nil, nil, false},
		{"USD_stage6b22_2400_fx_rejected", -3000000, -3240000, "USD", "USD", -2700000, -2700000, "EUR", "EUR", nil, nil, false},

		// EUR (2 decimals): €1 / €2 / €25 / €50
		{"EUR_tip_at_cap_2500", -20000, -22500, "EUR", "EUR", -20000, -22500, "EUR", "EUR", mccTip, mccTip, true},
		{"EUR_tip_above_cap_2501", -20000, -22501, "EUR", "EUR", -20000, -22501, "EUR", "EUR", mccTip, mccTip, false},
		{"EUR_fx_at_cap_5000", -100000, -105000, "EUR", "EUR", -100000, -100000, "USD", "USD", nil, nil, true},
		{"EUR_fx_above_cap_5001", -100000, -105001, "EUR", "EUR", -100000, -100000, "USD", "USD", nil, nil, false},

		// GBP (2 decimals): £1 / £2 / £20 / £40
		{"GBP_tip_at_cap_2000", -20000, -22000, "GBP", "GBP", -20000, -22000, "GBP", "GBP", mccTip, mccTip, true},
		{"GBP_tip_above_cap_2001", -20000, -22001, "GBP", "GBP", -20000, -22001, "GBP", "GBP", mccTip, mccTip, false},
		{"GBP_fx_at_cap_4000", -100000, -104000, "GBP", "GBP", -120000, -120000, "USD", "USD", nil, nil, true},
		{"GBP_fx_above_cap_4001", -100000, -104001, "GBP", "GBP", -120000, -120000, "USD", "USD", nil, nil, false},

		// KZT (2 decimals): 250 / 500 / 7,500 / 12,500 KZT
		{"KZT_tip_at_cap_750000", -10000000, -10750000, "KZT", "KZT", -10000000, -10750000, "KZT", "KZT", mccTip, mccTip, true},
		{"KZT_tip_above_cap_750001", -10000000, -10750001, "KZT", "KZT", -10000000, -10750001, "KZT", "KZT", mccTip, mccTip, false},
		{"KZT_fx_at_cap_1250000", -20000000, -21250000, "KZT", "KZT", -40000, -40000, "USD", "USD", nil, nil, true},
		{"KZT_fx_above_cap_1250001", -20000000, -21250001, "KZT", "KZT", -40000, -40000, "USD", "USD", nil, nil, false},

		// JPY (0 decimals! 1 minor unit = ¥1): ¥150 / ¥300 / ¥3,500 / ¥7,500
		{"JPY_micro_hold_99_requires_exact", -99, -100, "JPY", "JPY", -99, -100, "JPY", "JPY", nil, nil, false},
		{"JPY_general_at_cap_150", -10000, -10150, "JPY", "JPY", -10000, -10150, "JPY", "JPY", nil, nil, true},
		{"JPY_general_above_cap_151", -10000, -10151, "JPY", "JPY", -10000, -10151, "JPY", "JPY", nil, nil, false},
		{"JPY_tip_at_cap_3500", -30000, -33500, "JPY", "JPY", -30000, -33500, "JPY", "JPY", mccTip, mccTip, true},
		{"JPY_tip_above_cap_3501", -30000, -33501, "JPY", "JPY", -30000, -33501, "JPY", "JPY", mccTip, mccTip, false},
		{"JPY_fx_at_cap_7500", -100000, -107500, "JPY", "JPY", -70000, -70000, "USD", "USD", nil, nil, true},
		{"JPY_fx_above_cap_7501", -100000, -107501, "JPY", "JPY", -70000, -70000, "USD", "USD", nil, nil, false},

		// Combined FX + tip (checks BOTH op-currency AND acc-currency caps!)
		{"FX_tip_USD_on_RUB_within_both_caps", -100000, -118000, "RUB", "RUB", -1000, -1100, "USD", "USD", mccTip, mccTip, true},
		{"FX_tip_USD_op_over_2500_cap_rejected", -2000000, -2100000, "RUB", "RUB", -20000, -22501, "USD", "USD", mccTip, mccTip, false},
		{"FX_tip_unknown_op_currency_fails_closed", -100000, -110000, "RUB", "RUB", -1000, -1050, "CHF", "CHF", mccTip, mccTip, false},

		// Unknown account currency: exact match allowed, ANY non-zero variance fails closed!
		{"unknown_CHF_exact_match_ok", -10000, -10000, "CHF", "CHF", -10000, -10000, "CHF", "CHF", nil, nil, true},
		{"unknown_CHF_1_minor_delta_fails_closed", -10000, -10001, "CHF", "CHF", -10000, -10001, "CHF", "CHF", mccTip, mccTip, false},
		{"unknown_TRY_fx_delta_fails_closed", -10000, -10001, "TRY", "TRY", -300, -300, "USD", "USD", nil, nil, false},

		// Overflow, sign, and currency safety
		{"min_int64_exact_ok", math.MinInt64, math.MinInt64, "USD", "USD", math.MinInt64, math.MinInt64, "USD", "USD", nil, nil, true},
		{"max_int64_exact_ok", math.MaxInt64, math.MaxInt64, "JPY", "JPY", math.MaxInt64, math.MaxInt64, "JPY", "JPY", nil, nil, true},
		{"min_int64_above_usd_cap_reject", math.MinInt64, math.MinInt64 + 101, "USD", "USD", math.MinInt64, math.MinInt64 + 101, "USD", "USD", nil, nil, false},
		{"max_int64_sign_flip_reject", math.MaxInt64, -100, "USD", "USD", math.MaxInt64, -100, "USD", "USD", nil, nil, false},
		{"currency_mismatch_reject", -10000, -10000, "USD", "EUR", -10000, -10000, "USD", "USD", nil, nil, false},
	}

	for _, tc := range cases {
		got := isSettlementAmountWithinBounds(
			tc.exAcc, tc.stAcc, tc.exAccCur, tc.stAccCur,
			tc.exOp, tc.stOp, tc.exOpCur, tc.stOpCur,
			tc.exMCC, tc.stMCC,
		)
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Integration test: USD account -$10,000 -> -$11,400 (MCC 5812) MUST fail closed to manual review (pending untouched)
	fam, usr, _ := setupStatementTenantFixture(t)
	usdAcc := uuid.New()
	if err := database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ($1,$2,$3,'USD Main','checking','USD')`, usdAcc, fam, usr)
		return err
	}); err != nil {
		t.Fatalf("create USD account failed: %v", err)
	}
	ext := "EXT-6B23-USD-TIP-" + uuid.NewString()[:8]
	txID := uuid.New()
	fp := ComputeImportFingerprint(usdAcc, "pending", nil, jan1, -1000000, "USD", "FINE DINING NYC")
	if err := database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask, mcc
			) VALUES ($1,$2,$3,$4,$5,1,-1000000,'USD',-1000000,'USD','pending','purchase',$6,'Fine Dining NYC','FINE DINING NYC','*1234',5812)
		`, txID, fam, usdAcc, ext, fp, jan1); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id, amount_minor, currency,
				classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
			) VALUES ($1,$2,$3,$4,-1000000,'USD','expense',$5,'household',$6,FALSE,FALSE)
		`, uuid.New(), fam, txID, usdAcc, usr, jan1)
		return err
	}); err != nil {
		t.Fatalf("seed USD pending failed: %v", err)
	}
	p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{{
		RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
		AmountMinor: -1140000, Currency: "USD", AccountAmountMinor: -1140000, AccountCurrency: "USD",
		OperationType: "purchase", BookingStatus: "posted",
		MerchantName: sptr("Fine Dining NYC"), RawDescription: "FINE DINING NYC", CardMask: sptr("*1234"), MCC: mccTip,
	}}}}
	b, err := svc.UploadAndStage(ctx, fam, usr, usdAcc, "usd.csv", bytes.NewReader([]byte("x")), 1, p)
	if err != nil {
		t.Fatalf("UploadAndStage USD failed: %v", err)
	}
	prev, _ := svc.GetImportPreview(ctx, fam, b.ID)
	if prev.Rows[0].DuplicateStatus != DuplicateStatusPotential || prev.Rows[0].ResolutionAction != ResolutionActionPending || prev.Rows[0].MatchedExistingTxID != nil {
		t.Fatalf("expected $1,400 USD tip to fail closed to manual review, got %+v", prev.Rows[0])
	}
	var st string
	var amt int64
	_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE id=$1`, txID).Scan(&st, &amt)
	})
	if st != "pending" || amt != -1000000 {
		t.Fatalf("USD pending hold mutated: status=%s amt=%d", st, amt)
	}
}
