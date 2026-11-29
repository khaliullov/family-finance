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

// TestStage6B21_Finding001_UnforgeableManualLifecycleOverride verifies every security,
// cryptographic-digest, replay, staleness, financial-invariant, and concurrency property
// of the DB-enforced manual lifecycle override trust boundary (Migration 000024).
func TestStage6B21_Finding001_UnforgeableManualLifecycleOverride(t *testing.T) {
	ctx := context.Background()
	appPool := getAppPool(t)
	defer appPool.Close()
	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect admin pool: %v", err)
	}
	defer adminPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()

	svc := NewService(appPool, testCryptoKey, NewParserRegistry())
	sptr := func(s string) *string { return &s }

	jan1 := time.Date(2026, 1, 1, 12, 0, 0, 123456000, time.UTC)
	jan3 := time.Date(2026, 1, 3, 15, 30, 0, 654321000, time.UTC)

	seedPending := func(t *testing.T, famID, usrID, accID uuid.UUID, extID *string, opAmt int64, opCur string, accAmt int64, accCur string, opType, rawDesc string, merch, cardMask *string) uuid.UUID {
		t.Helper()
		txID := uuid.New()
		fp := ComputeImportFingerprint(accID, "pending", nil, jan1, accAmt, accCur, rawDesc)
		if err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			var maxSeq int
			_ = tx.QueryRow(ctx, `SELECT COALESCE(MAX(fingerprint_sequence),0) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2 AND fingerprint_hash=$3`, famID, accID, fp).Scan(&maxSeq)
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'pending',$11,$12,$13,$14,$15)
			`, txID, famID, accID, extID, fp, maxSeq+1, opAmt, opCur, accAmt, accCur, opType, jan1, merch, rawDesc, cardMask); err != nil {
				return err
			}
			cls := "expense"
			if accAmt > 0 {
				cls = "income"
			} else if accAmt == 0 {
				cls = "excluded"
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'household',$9,FALSE,FALSE)
			`, uuid.New(), famID, txID, accID, accAmt, accCur, cls, usrID, jan1)
			return err
		}); err != nil {
			t.Fatalf("seedPending failed: %v", err)
		}
		return txID
	}

	stageRow := func(t *testing.T, famID, usrID, accID uuid.UUID, dto StagedRowDTO) (*StatementImportBatch, StagedRowPreview) {
		t.Helper()
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{dto}}}
		b, err := svc.UploadAndStage(ctx, famID, usrID, accID, "s6b21.csv", bytes.NewReader([]byte("x")), 1, p)
		if err != nil {
			t.Fatalf("UploadAndStage failed: %v", err)
		}
		prev, err := svc.GetImportPreview(ctx, famID, b.ID)
		if err != nil || len(prev.Rows) != 1 {
			t.Fatalf("GetImportPreview failed: err=%v rows=%d", err, len(prev.Rows))
		}
		return b, prev.Rows[0]
	}

	assertPendingUntouched := func(t *testing.T, famID, txID uuid.UUID, wantAmt int64) {
		t.Helper()
		var st string
		var amt int64
		if err := database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE family_id=$1 AND id=$2`, famID, txID).Scan(&st, &amt)
		}); err != nil {
			t.Fatalf("query pending failed: %v", err)
		}
		if st != "pending" || amt != wantAmt {
			t.Fatalf("pending hold mutated! got status=%s amt=%d, want pending/%d", st, amt, wantAmt)
		}
	}

	// 1. Forgery attacks: direct DML, audit_logs forgery, worker execution, NULL user, viewer role, empty reason
	t.Run("01_Forgery_DirectDML_AuditLogs_Worker_Viewer_EmptyReason", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B21-FORGE-" + uuid.NewString()[:8]
		// Seed pending hold that intentionally diverges from staged row (different merchant + big delta)
		// so promotion can ONLY succeed if an override is trusted.
		txID := seedPending(t, fam, usr, acc, &ext, -10000, "RUB", -10000, "RUB", "purchase", "HOLD ALPHA SHOP", sptr("Alpha Shop"), sptr("*1234"))
		batch, rowPrev := stageRow(t, fam, usr, acc, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Beta Electronics"), RawDescription: "BETA ELECTRONICS STORE", CardMask: sptr("*1234"),
		})
		if rowPrev.ResolutionAction != ResolutionActionPending {
			t.Fatalf("expected initial fail-closed pending review, got %s", rowPrev.ResolutionAction)
		}

		// 1a. Direct INSERT/UPDATE/DELETE as family_app and family_worker MUST fail with 42501
		for _, rolePool := range []struct {
			name string
			p    *pgxpool.Pool
		}{
			{"family_app", appPool},
			{"family_worker", workerPool},
		} {
			for _, op := range []struct {
				op  string
				sql string
			}{
				{"INSERT", fmt.Sprintf(`INSERT INTO public.staged_lifecycle_overrides (family_id, account_id, batch_id, staged_row_id, target_tx_id, resolution_action, operation_type, batch_revision, staged_row_revision, staged_identity_digest, target_identity_digest, actor_user_id, reason) VALUES ('%s','%s','%s','%s','%s','apply_settlement','purchase',1,1,repeat('a',64),repeat('b',64),'%s','forged')`, fam, acc, batch.ID, rowPrev.ID, txID, usr)},
				{"UPDATE", `UPDATE public.staged_lifecycle_overrides SET consumed_at = NULL`},
				{"DELETE", `DELETE FROM public.staged_lifecycle_overrides`},
			} {
				tx, err := rolePool.p.Begin(ctx)
				if err != nil {
					t.Fatalf("begin %s failed: %v", rolePool.name, err)
				}
				_, _ = tx.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, fam.String())
				_, _ = tx.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usr.String())
				_, execErr := tx.Exec(ctx, op.sql)
				_ = tx.Rollback(ctx)
				if execErr == nil {
					t.Fatalf("SECURITY VIOLATION: %s was allowed to %s public.staged_lifecycle_overrides", rolePool.name, op.op)
				}
				var pgErr *pgconn.PgError
				if !errors.As(execErr, &pgErr) || pgErr.Code != "42501" {
					t.Fatalf("expected SQLSTATE 42501 for %s %s, got: %v", rolePool.name, op.op, execErr)
				}
			}
		}

		// 1b. family_worker calling SECURITY DEFINER override routines MUST fail with 42501
		txW, _ := workerPool.Begin(ctx)
		_, _ = txW.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, fam.String())
		_, _ = txW.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usr.String())
		var dummyID uuid.UUID
		errW := txW.QueryRow(ctx, `SELECT public.record_staged_lifecycle_override($1,$2,$3,$4,$5,'apply_settlement',NULL,NULL,'worker attempt',NULL,NULL)`,
			fam, usr, batch.ID, rowPrev.ID, txID).Scan(&dummyID)
		_ = txW.Rollback(ctx)
		if errW == nil {
			t.Fatal("SECURITY VIOLATION: family_worker executed record_staged_lifecycle_override")
		}

		// 1c. family_app with NULL app.current_user_id MUST be rejected by record_staged_lifecycle_override
		txNoUsr, _ := appPool.Begin(ctx)
		_, _ = txNoUsr.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, fam.String())
		errNoUsr := txNoUsr.QueryRow(ctx, `SELECT public.record_staged_lifecycle_override($1,$2,$3,$4,$5,'apply_settlement',NULL,NULL,'no user ctx',NULL,NULL)`,
			fam, usr, batch.ID, rowPrev.ID, txID).Scan(&dummyID)
		_ = txNoUsr.Rollback(ctx)
		if errNoUsr == nil {
			t.Fatal("SECURITY VIOLATION: record_staged_lifecycle_override succeeded without app.current_user_id")
		}

		// 1d. Viewer role member MUST be rejected by UpdateStagedRow / record_staged_lifecycle_override
		viewerID := uuid.New()
		if _, err := adminPool.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name, last_name, is_active) VALUES ($1,$2,'hash','View','Only',TRUE)`, viewerID, "viewer-"+viewerID.String()[:8]+"@test.local"); err != nil {
			t.Fatalf("seed viewer user failed: %v", err)
		}
		if _, err := adminPool.Exec(ctx, `INSERT INTO public.family_members (id, family_id, user_id, role) VALUES (gen_random_uuid(), $1, $2, 'viewer')`, fam, viewerID); err != nil {
			t.Fatalf("seed viewer membership failed: %v", err)
		}
		actSettle := ResolutionActionApplySettlement
		if _, err := svc.UpdateStagedRow(ctx, fam, viewerID, batch.ID, rowPrev.ID, UpdateStagedRowRequest{
			ResolutionAction:    &actSettle,
			MatchedExistingTxID: &txID,
			OverrideReason:      sptr("viewer attempting override"),
		}); err == nil {
			t.Fatal("SECURITY VIOLATION: viewer role was allowed to create a manual lifecycle override")
		}

		// 1e. Explicitly empty/blank reason MUST be rejected
		if _, err := svc.UpdateStagedRow(ctx, fam, usr, batch.ID, rowPrev.ID, UpdateStagedRowRequest{
			ResolutionAction:    &actSettle,
			MatchedExistingTxID: &txID,
			OverrideReason:      sptr("   "),
		}); err == nil {
			t.Fatal("expected blank OverrideReason to be rejected")
		}

		// 1f. Audit-log forgery exploit (Stage 6B.20 PoC): forge audit_logs + direct UPDATE staged_bank_transactions
		if err := database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
			// Directly point staged row at target tx
			if _, err := tx.Exec(ctx, `
				UPDATE public.staged_bank_transactions
				SET resolution_action = 'apply_settlement',
				    matched_existing_tx_id = $1,
				    duplicate_status = 'settlement_update'
				WHERE family_id = $2 AND id = $3
			`, txID, fam, rowPrev.ID); err != nil {
				return err
			}
			// Compute real digests and insert forged audit_logs row
			repo := NewRepository()
			liveRow, err := repo.GetStagedTransactionByID(ctx, tx, fam, rowPrev.ID)
			if err != nil {
				return err
			}
			liveEx, err := lookupExistingTxByID(ctx, tx, fam, acc, txID)
			if err != nil {
				return err
			}
			sd := computeStagedIdentityDigest(liveRow, 1)
			td := computeExistingTxIdentityDigest(liveEx)
			return recordAuditEvent(ctx, tx, fam, &usr, "staged_bank_transaction", rowPrev.ID, "staged_row_updated", nil, map[string]any{
				"resolution_action":      ResolutionActionApplySettlement,
				"matched_existing_tx_id": txID.String(),
				"staged_identity_digest": sd,
				"target_identity_digest": td,
			})
		}); err != nil {
			t.Fatalf("audit forgery setup failed: %v", err)
		}

		if _, err := svc.ApproveBatch(ctx, fam, usr, batch.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}
		if _, err := svc.PromoteBatch(ctx, fam, usr, batch.ID); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("SECURITY VIOLATION: forged audit_logs bypassed override check! err=%v", err)
		}
		assertPendingUntouched(t, fam, txID, -10000)
	})

	// 2. Replay attack: legitimate override -> revoke -> ResolveStagedTransaction(NULL user) -> PromoteBatch MUST fail closed
	t.Run("02_Replay_RevokedOverride_CannotBeReplayed", func(t *testing.T) {
		// 2a. Revoke via UpdateStagedRow(skip_duplicate): clears matched_existing_tx_id + logs non-null resolution_action + revokes override
		fam1, usr1, acc1 := setupStatementTenantFixture(t)
		ext1 := "EXT-6B21-REPLAY1-" + uuid.NewString()[:8]
		tx1 := seedPending(t, fam1, usr1, acc1, &ext1, -10000, "RUB", -10000, "RUB", "purchase", "HOLD ALPHA", sptr("Alpha"), sptr("*1234"))
		b1, r1 := stageRow(t, fam1, usr1, acc1, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext1, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Beta"), RawDescription: "POSTED BETA", CardMask: sptr("*1234"),
		})
		actSettle := ResolutionActionApplySettlement
		if _, err := svc.UpdateStagedRow(ctx, fam1, usr1, b1.ID, r1.ID, UpdateStagedRowRequest{
			ResolutionAction:    &actSettle,
			MatchedExistingTxID: &tx1,
			OverrideReason:      sptr("initial manual link"),
		}); err != nil {
			t.Fatalf("UpdateStagedRow override failed: %v", err)
		}
		actSkip := ResolutionActionSkipDuplicate
		if _, err := svc.UpdateStagedRow(ctx, fam1, usr1, b1.ID, r1.ID, UpdateStagedRowRequest{
			ResolutionAction: &actSkip,
		}); err != nil {
			t.Fatalf("UpdateStagedRow revoke failed: %v", err)
		}
		// Verify matched_existing_tx_id cleared, override revoked, and audit_logs has non-null resolution_action
		var matchedAfter *uuid.UUID
		var revokedCount int
		var loggedAction *string
		_ = adminPool.QueryRow(ctx, `SELECT matched_existing_tx_id FROM public.staged_bank_transactions WHERE id=$1`, r1.ID).Scan(&matchedAfter)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.staged_lifecycle_overrides WHERE staged_row_id=$1 AND revoked_at IS NOT NULL AND consumed_at IS NULL`, r1.ID).Scan(&revokedCount)
		_ = adminPool.QueryRow(ctx, `SELECT new_values->>'resolution_action' FROM public.audit_logs WHERE entity_id=$1 AND action='staged_row_updated' ORDER BY created_at DESC LIMIT 1`, r1.ID).Scan(&loggedAction)
		if matchedAfter != nil || revokedCount != 1 || loggedAction == nil || *loggedAction != ResolutionActionSkipDuplicate {
			t.Fatalf("revocation state mismatch: matched=%v revoked=%d loggedAction=%v", matchedAfter, revokedCount, loggedAction)
		}
		if err := svc.ResolveStagedTransaction(ctx, fam1, r1.ID, ResolutionActionApplySettlement); err == nil {
			t.Fatal("expected ResolveStagedTransaction(apply_settlement) after UpdateStagedRow revocation to fail")
		}

		// 2b. Revoke via ResolveStagedTransactionAsUser(skip_duplicate) -> ResolveStagedTransaction(apply_settlement) -> PromoteBatch MUST fail closed
		fam2, usr2, acc2 := setupStatementTenantFixture(t)
		ext2 := "EXT-6B21-REPLAY2-" + uuid.NewString()[:8]
		tx2 := seedPending(t, fam2, usr2, acc2, &ext2, -10000, "RUB", -10000, "RUB", "purchase", "HOLD ALPHA 2", sptr("Alpha 2"), sptr("*1234"))
		b2, r2 := stageRow(t, fam2, usr2, acc2, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext2, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Beta 2"), RawDescription: "POSTED BETA 2", CardMask: sptr("*1234"),
		})
		if _, err := svc.UpdateStagedRow(ctx, fam2, usr2, b2.ID, r2.ID, UpdateStagedRowRequest{
			ResolutionAction:    &actSettle,
			MatchedExistingTxID: &tx2,
			OverrideReason:      sptr("manual link before replay"),
		}); err != nil {
			t.Fatalf("UpdateStagedRow override failed: %v", err)
		}
		if err := svc.ResolveStagedTransactionAsUser(ctx, fam2, usr2, r2.ID, ResolutionActionSkipDuplicate); err != nil {
			t.Fatalf("ResolveStagedTransactionAsUser revoke failed: %v", err)
		}
		// Even if ResolveStagedTransaction toggles action back to apply_settlement with NULL user,
		// the override is permanently revoked and cannot be replayed at PromoteBatch!
		if err := svc.ResolveStagedTransaction(ctx, fam2, r2.ID, ResolutionActionApplySettlement); err != nil {
			t.Fatalf("ResolveStagedTransaction toggle failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, fam2, usr2, b2.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}
		if _, err := svc.PromoteBatch(ctx, fam2, usr2, b2.ID); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("SECURITY VIOLATION: revoked override was replayed via ResolveStagedTransaction! err=%v", err)
		}
		assertPendingUntouched(t, fam2, tx2, -10000)
	})

	// 3. Stale state: any post-override mutation to staged row, target tx, or batch_revision fails closed
	t.Run("03_StaleState_PostOverrideMutations_FailClosed", func(t *testing.T) {
		mutations := []struct {
			name   string
			mutate func(t *testing.T, famID, usrID, batchID, rowID, txID uuid.UUID)
		}{
			{
				name: "staged_row_operation_type_changed",
				mutate: func(t *testing.T, famID, usrID, batchID, rowID, txID uuid.UUID) {
					op := "fee"
					if _, err := svc.UpdateStagedRow(ctx, famID, usrID, batchID, rowID, UpdateStagedRowRequest{OperationType: &op}); err != nil {
						t.Fatalf("UpdateStagedRow opType failed: %v", err)
					}
				},
			},
			{
				name: "staged_row_raw_description_changed",
				mutate: func(t *testing.T, famID, usrID, batchID, rowID, txID uuid.UUID) {
					if _, err := adminPool.Exec(ctx, `UPDATE public.staged_bank_transactions SET raw_description = 'TAMPERED DESC' WHERE id = $1`, rowID); err != nil {
						t.Fatalf("tamper staged row failed: %v", err)
					}
				},
			},
			{
				name: "target_tx_digest_drift",
				mutate: func(t *testing.T, famID, usrID, batchID, rowID, txID uuid.UUID) {
					if _, err := adminPool.Exec(ctx, `UPDATE public.staged_lifecycle_overrides SET target_identity_digest = repeat('0', 64) WHERE staged_row_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL`, rowID); err != nil {
						t.Fatalf("simulate target digest drift failed: %v", err)
					}
				},
			},
			{
				name: "target_tx_already_cancelled",
				mutate: func(t *testing.T, famID, usrID, batchID, rowID, txID uuid.UUID) {
					if err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
						var cancelled bool
						return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1, (SELECT account_id FROM public.bank_transactions WHERE id=$2), $2)`, famID, txID).Scan(&cancelled)
					}); err != nil {
						t.Fatalf("cancel target tx failed: %v", err)
					}
				},
			},
			{
				name: "batch_revision_changed_after_approval",
				mutate: func(t *testing.T, famID, usrID, batchID, rowID, txID uuid.UUID) {
					if _, err := svc.ApproveBatch(ctx, famID, usrID, batchID, ApproveBatchRequest{}); err != nil {
						t.Fatalf("ApproveBatch failed: %v", err)
					}
					if _, err := adminPool.Exec(ctx, `UPDATE public.statement_import_batches SET batch_revision = batch_revision + 1 WHERE id = $1`, batchID); err != nil {
						t.Fatalf("bump batch_revision failed: %v", err)
					}
				},
			},
		}

		actSettle := ResolutionActionApplySettlement
		for _, tc := range mutations {
			t.Run(tc.name, func(t *testing.T) {
				fam, usr, acc := setupStatementTenantFixture(t)
				ext := "EXT-6B21-STALE-" + uuid.NewString()[:8]
				txID := seedPending(t, fam, usr, acc, &ext, -10000, "RUB", -10000, "RUB", "purchase", "HOLD STALE", sptr("Alpha"), sptr("*1234"))
				b, r := stageRow(t, fam, usr, acc, StagedRowDTO{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
					AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted",
					MerchantName: sptr("Beta"), RawDescription: "POSTED BETA", CardMask: sptr("*1234"),
				})
				if _, err := svc.UpdateStagedRow(ctx, fam, usr, b.ID, r.ID, UpdateStagedRowRequest{
					ResolutionAction:    &actSettle,
					MatchedExistingTxID: &txID,
					OverrideReason:      sptr("confirmed"),
				}); err != nil {
					t.Fatalf("UpdateStagedRow failed: %v", err)
				}
				tc.mutate(t, fam, usr, b.ID, r.ID, txID)
				if tc.name == "batch_revision_changed_after_approval" {
					if _, err := svc.PromoteBatch(ctx, fam, usr, b.ID); !errors.Is(err, ErrRevisionMismatch) {
						t.Fatalf("SECURITY VIOLATION (%s): post-approval batch_revision bump was not rejected with ErrRevisionMismatch! err=%v", tc.name, err)
					}
				} else {
					if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); err != nil {
						t.Fatalf("ApproveBatch failed: %v", err)
					}
					if _, err := svc.PromoteBatch(ctx, fam, usr, b.ID); !errors.Is(err, ErrUnresolvedStagedRows) {
						t.Fatalf("SECURITY VIOLATION (%s): stale override was accepted at PromoteBatch! err=%v", tc.name, err)
					}
				}
				if tc.name != "target_tx_already_cancelled" {
					assertPendingUntouched(t, fam, txID, -10000)
				}
			})
		}
	})

	// 4. Digest collision-freedom & exact Go == PostgreSQL byte-for-byte parity
	t.Run("04_Digest_CollisionFree_AndGoPGParity", func(t *testing.T) {
		famID, accID, batID, rowID, txID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		baseRow := StagedBankTransaction{
			ID: rowID, FamilyID: famID, BatchID: batID, AccountID: accID, RowRevision: 2,
			TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -12345, Currency: "USD", AccountAmountMinor: -987654, AccountCurrency: "RUB",
			BookingStatus: "posted", OperationType: "purchase",
			SourceExternalID: sptr("EXT|1"), CardMask: sptr("*1234"),
			RawDescription: "A|B", MerchantName: sptr("C"), ImportFingerprint: strings.Repeat("f", 64),
		}
		collidingRow := baseRow
		collidingRow.RawDescription = "A"
		collidingRow.MerchantName = sptr("B|C")

		d1 := computeStagedIdentityDigest(&baseRow, 3)
		d2 := computeStagedIdentityDigest(&collidingRow, 3)
		if d1 == d2 {
			t.Fatalf("DIGEST COLLISION: (A|B, C) and (A, B|C) produced identical digest %s", d1)
		}

		// Verify Go == PostgreSQL exact parity including multibyte UTF-8 (Cyrillic + Arabic + emoji)
		utf8Row := baseRow
		utf8Row.RawDescription = "Пятёрочка ١٢ ☕"
		utf8Row.MerchantName = sptr("Кофе;Дом:1")
		goStaged := computeStagedIdentityDigest(&utf8Row, 7)
		var pgStaged string
		if err := adminPool.QueryRow(ctx, `
			SELECT public.compute_staged_identity_digest(
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19
			)
		`,
			utf8Row.FamilyID, utf8Row.AccountID, utf8Row.BatchID, utf8Row.ID,
			7, utf8Row.RowRevision, utf8Row.OperationType, utf8Row.BookingStatus,
			utf8Row.AmountMinor, utf8Row.Currency, utf8Row.AccountAmountMinor, utf8Row.AccountCurrency,
			utf8Row.SourceExternalID, utf8Row.CardMask, utf8Row.TransactionTime, utf8Row.SettledTime,
			utf8Row.RawDescription, utf8Row.MerchantName, utf8Row.ImportFingerprint,
		).Scan(&pgStaged); err != nil {
			t.Fatalf("pg compute_staged_identity_digest failed: %v", err)
		}
		if goStaged != pgStaged {
			t.Fatalf("staged digest mismatch Go vs PG:\nGo: %s\nPG: %s", goStaged, pgStaged)
		}

		utf8Ex := externalIDExistingTx{
			id: txID, familyID: famID, accountID: accID, operationType: "purchase",
			externalID: sptr("EXT|1"), cardMask: sptr("*1234"), transactionTime: jan1,
			amountMinor: -12345, currency: "USD", accountAmountMinor: -987654, accountCurrency: "RUB",
			rawDescription: "Пятёрочка ١٢ ☕", merchantName: sptr("Кофе;Дом:1"), fingerprintHash: strings.Repeat("e", 64),
		}
		goEx := computeExistingTxIdentityDigest(&utf8Ex)
		var pgEx string
		if err := adminPool.QueryRow(ctx, `
			SELECT public.compute_existing_tx_identity_digest(
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14
			)
		`,
			utf8Ex.familyID, utf8Ex.accountID, utf8Ex.id, utf8Ex.operationType,
			utf8Ex.externalID, utf8Ex.cardMask, utf8Ex.transactionTime,
			utf8Ex.amountMinor, utf8Ex.currency, utf8Ex.accountAmountMinor, utf8Ex.accountCurrency,
			utf8Ex.rawDescription, utf8Ex.merchantName, utf8Ex.fingerprintHash,
		).Scan(&pgEx); err != nil {
			t.Fatalf("pg compute_existing_tx_identity_digest failed: %v", err)
		}
		if goEx != pgEx {
			t.Fatalf("existing tx digest mismatch Go vs PG:\nGo: %s\nPG: %s", goEx, pgEx)
		}

		// Verify mutating every identity-bearing field changes the staged digest
		mutated := []func(*StagedBankTransaction, *int){
			func(r *StagedBankTransaction, _ *int) { r.FamilyID = uuid.New() },
			func(r *StagedBankTransaction, _ *int) { r.AccountID = uuid.New() },
			func(r *StagedBankTransaction, _ *int) { r.BatchID = uuid.New() },
			func(r *StagedBankTransaction, _ *int) { r.ID = uuid.New() },
			func(_ *StagedBankTransaction, br *int) { *br = 99 },
			func(r *StagedBankTransaction, _ *int) { r.RowRevision = 99 },
			func(r *StagedBankTransaction, _ *int) { r.OperationType = "fee" },
			func(r *StagedBankTransaction, _ *int) { r.BookingStatus = "cancelled" },
			func(r *StagedBankTransaction, _ *int) { r.AmountMinor++ },
			func(r *StagedBankTransaction, _ *int) { r.Currency = "EUR" },
			func(r *StagedBankTransaction, _ *int) { r.AccountAmountMinor++ },
			func(r *StagedBankTransaction, _ *int) { r.AccountCurrency = "EUR" },
			func(r *StagedBankTransaction, _ *int) { r.SourceExternalID = sptr("OTHER") },
			func(r *StagedBankTransaction, _ *int) { r.CardMask = sptr("*9999") },
			func(r *StagedBankTransaction, _ *int) { r.TransactionTime = r.TransactionTime.Add(time.Second) },
			func(r *StagedBankTransaction, _ *int) { t2 := jan3.Add(time.Second); r.SettledTime = &t2 },
			func(r *StagedBankTransaction, _ *int) { r.RawDescription += "x" },
			func(r *StagedBankTransaction, _ *int) { r.MerchantName = sptr("Other") },
			func(r *StagedBankTransaction, _ *int) { r.ImportFingerprint = strings.Repeat("1", 64) },
		}
		for i, fn := range mutated {
			cp := utf8Row
			br := 7
			fn(&cp, &br)
			if computeStagedIdentityDigest(&cp, br) == goStaged {
				t.Fatalf("field mutation #%d failed to change staged identity digest", i)
			}
		}
	})

	// 5. Hard financial invariants can NEVER be bypassed even by manual override
	t.Run("05_HardFinancialInvariants_NeverBypassable", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		extSame := "EXT-6B21-INV-" + uuid.NewString()[:8]
		extOther := "EXT-6B21-INV-OTHER-" + uuid.NewString()[:8]
		txUSDOnRUB := seedPending(t, fam, usr, acc, &extSame, -1000, "USD", -90000, "RUB", "purchase", "USD HOLD", sptr("Shop"), sptr("*1234"))
		txRUB := seedPending(t, fam, usr, acc, &extOther, -5000, "RUB", -5000, "RUB", "purchase", "RUB HOLD", sptr("Shop"), sptr("*1234"))

		cases := []struct {
			name   string
			target uuid.UUID
			action string
			dto    StagedRowDTO
		}{
			{
				name:   "original_currency_mismatch_USD_vs_EUR",
				target: txUSDOnRUB,
				action: ResolutionActionApplySettlement,
				dto: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &extSame, TransactionTime: jan1, SettledTime: &jan3,
					AmountMinor: -1000, Currency: "EUR", AccountAmountMinor: -90000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Shop"), RawDescription: "USD HOLD", CardMask: sptr("*1234"),
				},
			},
			{
				name:   "sign_flip_expense_to_income",
				target: txRUB,
				action: ResolutionActionApplySettlement,
				dto: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &extOther, TransactionTime: jan1, SettledTime: &jan3,
					AmountMinor: 5000, Currency: "RUB", AccountAmountMinor: 5000, AccountCurrency: "RUB",
					OperationType: "refund", BookingStatus: "posted", MerchantName: sptr("Shop"), RawDescription: "RUB HOLD", CardMask: sptr("*1234"),
				},
			},
			{
				name:   "zero_vs_nonzero_non_card_check",
				target: txRUB,
				action: ResolutionActionApplySettlement,
				dto: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &extOther, TransactionTime: jan1, SettledTime: &jan3,
					AmountMinor: 0, Currency: "RUB", AccountAmountMinor: 0, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Shop"), RawDescription: "RUB HOLD", CardMask: sptr("*1234"),
				},
			},
			{
				name:   "conflicting_non_empty_external_ids",
				target: txRUB,
				action: ResolutionActionApplySettlement,
				dto: StagedRowDTO{
					RowIndex: 1, SourceExternalID: sptr("EXT-CONFLICT-DIFFERENT"), TransactionTime: jan1, SettledTime: &jan3,
					AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Shop"), RawDescription: "RUB HOLD", CardMask: sptr("*1234"),
				},
			},
			{
				name:   "lifecycle_incompatible_posted_row_release_pending",
				target: txRUB,
				action: ResolutionActionReleasePending,
				dto: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &extOther, TransactionTime: jan1, SettledTime: &jan3,
					AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Shop"), RawDescription: "RUB HOLD", CardMask: sptr("*1234"),
				},
			},
			{
				name:   "lifecycle_incompatible_cancelled_row_apply_settlement",
				target: txRUB,
				action: ResolutionActionApplySettlement,
				dto: StagedRowDTO{
					RowIndex: 1, SourceExternalID: &extOther, TransactionTime: jan1,
					AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "cancelled", MerchantName: sptr("Shop"), RawDescription: "RUB HOLD", CardMask: sptr("*1234"),
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, r := stageRow(t, fam, usr, acc, tc.dto)
				act := tc.action
				if _, err := svc.UpdateStagedRow(ctx, fam, usr, b.ID, r.ID, UpdateStagedRowRequest{
					ResolutionAction:    &act,
					MatchedExistingTxID: &tc.target,
					OverrideReason:      sptr("attempt invariant bypass"),
				}); err == nil {
					t.Fatalf("SECURITY VIOLATION: UpdateStagedRow allowed hard invariant violation %s", tc.name)
				}
			})
		}
		assertPendingUntouched(t, fam, txUSDOnRUB, -90000)
		assertPendingUntouched(t, fam, txRUB, -5000)
	})

	// 6. Legitimate manual override: single-use consumption + concurrent races
	t.Run("06_LegitimateOverride_SingleUse_AndConcurrency", func(t *testing.T) {
		// 6a. Legitimate override succeeds once and marks consumed_at
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B21-LEGIT-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, &ext, -10000, "RUB", -10000, "RUB", "purchase", "HOLD ALPHA", sptr("Alpha"), sptr("*1234"))
		b, r := stageRow(t, fam, usr, acc, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Beta"), RawDescription: "POSTED BETA", CardMask: sptr("*1234"),
		})
		actSettle := ResolutionActionApplySettlement
		if _, err := svc.UpdateStagedRow(ctx, fam, usr, b.ID, r.ID, UpdateStagedRowRequest{
			ResolutionAction:    &actSettle,
			MatchedExistingTxID: &txID,
			OverrideReason:      sptr("bank confirmed merchant name rebrand & adjustment"),
		}); err != nil {
			t.Fatalf("legitimate UpdateStagedRow override failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}

		// Race two concurrent PromoteBatch calls on the same approved override batch
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]*PromotionResult, 2)
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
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
		for i := 0; i < 2; i++ {
			if errs[i] != nil {
				t.Fatalf("concurrent PromoteBatch[%d] failed: %v", i, errs[i])
			}
			totalSettled += results[i].TransactionsSettled
		}
		if totalSettled != 1 {
			t.Fatalf("expected exactly 1 settlement across concurrent PromoteBatch, got %d", totalSettled)
		}
		var consumedCnt, activeCnt int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE consumed_at IS NOT NULL), count(*) FILTER (WHERE consumed_at IS NULL AND revoked_at IS NULL) FROM public.staged_lifecycle_overrides WHERE staged_row_id = $1`, r.ID).Scan(&consumedCnt, &activeCnt)
		if consumedCnt != 1 || activeCnt != 0 {
			t.Fatalf("expected consumed=1 active=0, got consumed=%d active=%d", consumedCnt, activeCnt)
		}

		// 6b. Race PromoteBatch vs UpdateStagedRow (revoke) + competing UpdateStagedRow overrides
		famR, usrR, accR := setupStatementTenantFixture(t)
		extR := "EXT-6B21-RACE-" + uuid.NewString()[:8]
		txR1 := seedPending(t, famR, usrR, accR, &extR, -10000, "RUB", -10000, "RUB", "purchase", "HOLD RACE 1", sptr("Alpha"), sptr("*1234"))
		txR2 := seedPending(t, famR, usrR, accR, nil, -10000, "RUB", -10000, "RUB", "purchase", "HOLD RACE 2", sptr("Gamma"), sptr("*1234"))
		bR, rR := stageRow(t, famR, usrR, accR, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &extR, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Beta"), RawDescription: "POSTED BETA RACE", CardMask: sptr("*1234"),
		})
		// Race two competing UpdateStagedRow overrides on the same staged row
		startOv := make(chan struct{})
		var wgOv sync.WaitGroup
		ovErrs := make([]error, 2)
		targets := []uuid.UUID{txR1, txR2}
		for i := 0; i < 2; i++ {
			wgOv.Add(1)
			go func(idx int) {
				defer wgOv.Done()
				<-startOv
				act := ResolutionActionApplySettlement
				_, ovErrs[idx] = svc.UpdateStagedRow(ctx, famR, usrR, bR.ID, rR.ID, UpdateStagedRowRequest{
					ResolutionAction:    &act,
					MatchedExistingTxID: &targets[idx],
					OverrideReason:      sptr(fmt.Sprintf("override %d", idx)),
				})
			}(i)
		}
		close(startOv)
		wgOv.Wait()
		for i, e := range ovErrs {
			var pgErr *pgconn.PgError
			if e != nil && errors.As(e, &pgErr) && pgErr.Code == "40P01" {
				t.Fatalf("DEADLOCK between competing UpdateStagedRow overrides [%d]: %v", i, e)
			}
		}
		var activeAfterCompete int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.staged_lifecycle_overrides WHERE staged_row_id=$1 AND consumed_at IS NULL AND revoked_at IS NULL`, rR.ID).Scan(&activeAfterCompete)
		if activeAfterCompete != 1 {
			t.Fatalf("expected exactly 1 active override after competing overrides, got %d", activeAfterCompete)
		}
		// Now approve and race PromoteBatch vs UpdateStagedRow(skip_duplicate)
		if _, err := svc.ApproveBatch(ctx, famR, usrR, bR.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}
		startPR := make(chan struct{})
		var wgPR sync.WaitGroup
		var promErr, revErr error
		wgPR.Add(2)
		go func() {
			defer wgPR.Done()
			<-startPR
			_, promErr = svc.PromoteBatch(ctx, famR, usrR, bR.ID)
		}()
		go func() {
			defer wgPR.Done()
			<-startPR
			skip := ResolutionActionSkipDuplicate
			_, revErr = svc.UpdateStagedRow(ctx, famR, usrR, bR.ID, rR.ID, UpdateStagedRowRequest{ResolutionAction: &skip})
		}()
		close(startPR)
		wgPR.Wait()
		if promErr == nil && revErr == nil {
			t.Fatal("INVARIANT VIOLATION: both PromoteBatch and concurrent revoke UpdateStagedRow succeeded")
		}
		for _, e := range []error{promErr, revErr} {
			var pgErr *pgconn.PgError
			if e != nil && errors.As(e, &pgErr) && pgErr.Code == "40P01" {
				t.Fatalf("DEADLOCK between PromoteBatch and concurrent revoke: %v", e)
			}
		}
	})
}

// TestStage6B21_Finding003_ConservativeSettlementBounds verifies the tightened MCC-aware
// settlement variance policy and hard absolute caps (remediating FINDING-6B20-003).
func TestStage6B21_Finding003_ConservativeSettlementBounds(t *testing.T) {
	ctx := context.Background()
	pool := getAppPool(t)
	defer pool.Close()
	svc := NewService(pool, testCryptoKey, NewParserRegistry())
	sptr := func(s string) *string { return &s }
	iptr := func(i int) *int { return &i }

	jan1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	jan3 := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)
	jan10 := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)

	seedPending := func(t *testing.T, fam, usr, acc uuid.UUID, ext string, opAmt int64, opCur string, accAmt int64, accCur string, merch, rawDesc string, mcc *int) uuid.UUID {
		t.Helper()
		id := uuid.New()
		fp := ComputeImportFingerprint(acc, "pending", nil, jan1, accAmt, accCur, rawDesc)
		if err := database.WithFamilyUserTx(ctx, pool, fam, usr, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask, mcc
				) VALUES ($1,$2,$3,$4,$5,1,$6,$7,$8,$9,'pending','purchase',$10,$11,$12,'*1234',$13)
			`, id, fam, acc, ext, fp, opAmt, opCur, accAmt, accCur, jan1, merch, rawDesc, mcc); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1,$2,$3,$4,$5,$6,'expense',$7,'household',$8,FALSE,FALSE)
			`, uuid.New(), fam, id, acc, accAmt, accCur, usr, jan1)
			return err
		}); err != nil {
			t.Fatalf("seedPending failed: %v", err)
		}
		return id
	}

	assertManualReview := func(t *testing.T, fam, usr, acc uuid.UUID, txID uuid.UUID, origAmt int64, dto StagedRowDTO) {
		t.Helper()
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{dto}}}
		b, err := svc.UploadAndStage(ctx, fam, usr, acc, "bounds.csv", bytes.NewReader([]byte("x")), 1, p)
		if err != nil {
			t.Fatalf("UploadAndStage failed: %v", err)
		}
		prev, err := svc.GetImportPreview(ctx, fam, b.ID)
		if err != nil || len(prev.Rows) != 1 {
			t.Fatalf("GetImportPreview failed: %v", err)
		}
		r := prev.Rows[0]
		if r.DuplicateStatus != DuplicateStatusPotential || r.ResolutionAction != ResolutionActionPending || r.MatchedExistingTxID != nil {
			t.Fatalf("expected fail-closed potential_duplicate/pending/nil, got %s/%s/%v", r.DuplicateStatus, r.ResolutionAction, r.MatchedExistingTxID)
		}
		var st string
		var amt int64
		_ = database.WithFamilyTx(ctx, pool, fam, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE id=$1`, txID).Scan(&st, &amt)
		})
		if st != "pending" || amt != origAmt {
			t.Fatalf("pending hold mutated: status=%s amt=%d want pending/%d", st, amt, origAmt)
		}
	}

	// 1. Exact Stage 6B.20 audit scenarios MUST fail closed to manual review
	t.Run("01_Stage6B20_RetailGroceryElectronicsAndUncappedFX_FailClosed", func(t *testing.T) {
		// Pyaterochka -500 -> -590 RUB (+18%, 9 days later, grocery MCC 5411)
		fam1, usr1, acc1 := setupStatementTenantFixture(t)
		ext1 := "EXT-6B21-PYAT-" + uuid.NewString()[:8]
		tx1 := seedPending(t, fam1, usr1, acc1, ext1, -50000, "RUB", -50000, "RUB", "Pyaterochka", "PYATEROCHKA 123", iptr(5411))
		assertManualReview(t, fam1, usr1, acc1, tx1, -50000, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext1, TransactionTime: jan10, SettledTime: &jan10,
			AmountMinor: -59000, Currency: "RUB", AccountAmountMinor: -59000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Pyaterochka"), RawDescription: "PYATEROCHKA 123", CardMask: sptr("*1234"), MCC: iptr(5411),
		})

		// DNS -25,000 -> -30,000 RUB (+20%, electronics MCC 5732)
		fam2, usr2, acc2 := setupStatementTenantFixture(t)
		ext2 := "EXT-6B21-DNS-" + uuid.NewString()[:8]
		tx2 := seedPending(t, fam2, usr2, acc2, ext2, -2500000, "RUB", -2500000, "RUB", "DNS", "DNS SHOP", iptr(5732))
		assertManualReview(t, fam2, usr2, acc2, tx2, -2500000, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext2, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -3000000, Currency: "RUB", AccountAmountMinor: -3000000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("DNS"), RawDescription: "DNS SHOP", CardMask: sptr("*1234"), MCC: iptr(5732),
		})

		// Pure FX large delta: 1,000,000 -> 1,150,000 RUB (+15% FX > 10% cap)
		fam3, usr3, acc3 := setupStatementTenantFixture(t)
		ext3 := "EXT-6B21-FX15-" + uuid.NewString()[:8]
		tx3 := seedPending(t, fam3, usr3, acc3, ext3, -1000000, "USD", -100000000, "RUB", "Apple Store", "APPLE STORE", iptr(5732))
		assertManualReview(t, fam3, usr3, acc3, tx3, -100000000, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext3, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -1000000, Currency: "USD", AccountAmountMinor: -115000000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Apple Store"), RawDescription: "APPLE STORE", CardMask: sptr("*1234"), MCC: iptr(5732),
		})

		// Merchant name "Restaurant Tip Cafe" with NO MCC (nil) and 10% increase MUST NOT infer tipping from name!
		fam4, usr4, acc4 := setupStatementTenantFixture(t)
		ext4 := "EXT-6B21-NONAME-" + uuid.NewString()[:8]
		tx4 := seedPending(t, fam4, usr4, acc4, ext4, -10000, "RUB", -10000, "RUB", "Restaurant Tip Cafe", "RESTAURANT TIP CAFE", nil)
		assertManualReview(t, fam4, usr4, acc4, tx4, -10000, StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext4, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -11000, Currency: "RUB", AccountAmountMinor: -11000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Restaurant Tip Cafe"), RawDescription: "RESTAURANT TIP CAFE", CardMask: sptr("*1234"), MCC: nil,
		})
	})

	// 2. Legitimate small rounding, documented tipping MCC, and bounded pure FX auto-settle cleanly
	t.Run("02_LegitimateRounding_TippingMCC_AndBoundedFX_AutoSettle", func(t *testing.T) {
		for _, tc := range []struct {
			name                 string
			opA, opB, accA, accB int64
			opCur, accCur        string
			mcc                  *int
			merchant, rawDesc    string
		}{
			{"small_rounding_general", -10000, -10050, -10000, -10050, "RUB", "RUB", nil, "Local Store", "LOCAL STORE"},
			{"documented_tip_mcc_5812", -4500, -4750, -4500, -4750, "RUB", "RUB", iptr(5812), "Bistro Cafe", "BISTRO CAFE"},
			{"bounded_pure_fx", -1000, -1000, -95000, -100000, "USD", "RUB", iptr(5732), "Apple Store", "APPLE.COM/BILL"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fam, usr, acc := setupStatementTenantFixture(t)
				ext := "EXT-6B21-OK-" + uuid.NewString()[:8]
				txID := seedPending(t, fam, usr, acc, ext, tc.opA, tc.opCur, tc.accA, tc.accCur, tc.merchant, tc.rawDesc, tc.mcc)
				p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
					AmountMinor: tc.opB, Currency: tc.opCur, AccountAmountMinor: tc.accB, AccountCurrency: tc.accCur,
					OperationType: "purchase", BookingStatus: "posted",
					MerchantName: sptr(tc.merchant), RawDescription: tc.rawDesc, CardMask: sptr("*1234"), MCC: tc.mcc,
				}}}}
				b, err := svc.UploadAndStage(ctx, fam, usr, acc, "ok.csv", bytes.NewReader([]byte("x")), 1, p)
				if err != nil {
					t.Fatalf("UploadAndStage failed: %v", err)
				}
				prev, _ := svc.GetImportPreview(ctx, fam, b.ID)
				if prev.Rows[0].ResolutionAction != ResolutionActionApplySettlement {
					t.Fatalf("expected auto apply_settlement for %s, got %+v", tc.name, prev.Rows[0])
				}
				if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); err != nil {
					t.Fatalf("ApproveBatch failed: %v", err)
				}
				res, err := svc.PromoteBatch(ctx, fam, usr, b.ID)
				if err != nil || res.TransactionsSettled != 1 {
					t.Fatalf("PromoteBatch failed: res=%+v err=%v", res, err)
				}
				var st string
				var finalAmt int64
				_ = database.WithFamilyTx(ctx, pool, fam, func(tx pgx.Tx) error {
					return tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE id=$1`, txID).Scan(&st, &finalAmt)
				})
				if st != "posted" || finalAmt != tc.accB {
					t.Fatalf("unexpected settled ledger state: status=%s amt=%d want posted/%d", st, finalAmt, tc.accB)
				}
			})
		}
	})

	// 3. Exact boundary unit matrix (below / at / above) + overflow safety
	t.Run("03_ExactPolicyBoundaries_AndOverflowSafety", func(t *testing.T) {
		mccTip := iptr(5812)
		mccRetail := iptr(5411)
		cases := []struct {
			name               string
			exAcc, stAcc       int64
			exAccCur, stAccCur string
			exOp, stOp         int64
			exOpCur, stOpCur   string
			exMCC, stMCC       *int
			want               bool
		}{
			// General same-currency both-changed: <= 2% AND <= 5,000
			{"general_2pct_exact_ok", -100000, -102000, "RUB", "RUB", -100000, -102000, "RUB", "RUB", nil, nil, true},
			{"general_2pct_above_reject", -100000, -102001, "RUB", "RUB", -100000, -102001, "RUB", "RUB", nil, nil, false},
			{"general_abs_5000_exact_ok", -500000, -505000, "RUB", "RUB", -500000, -505000, "RUB", "RUB", mccRetail, mccRetail, true},
			{"general_abs_5001_reject", -500000, -505001, "RUB", "RUB", -500000, -505001, "RUB", "RUB", mccRetail, mccRetail, false},
			// General same-currency billing-only (exact opAmount): <= 6% AND <= 10,000
			{"billing_only_6pct_exact_ok", -100000, -106000, "RUB", "RUB", -100000, -100000, "RUB", "RUB", nil, nil, true},
			{"billing_only_6pct_above_reject", -100000, -106001, "RUB", "RUB", -100000, -100000, "RUB", "RUB", nil, nil, false},
			{"billing_only_abs_10000_exact_ok", -500000, -510000, "RUB", "RUB", -500000, -500000, "RUB", "RUB", nil, nil, true},
			{"billing_only_abs_10001_reject", -500000, -510001, "RUB", "RUB", -500000, -500000, "RUB", "RUB", nil, nil, false},
			// Tipping MCC same-currency: <= 15% AND <= 150,000
			{"tip_mcc_15pct_exact_ok", -100000, -115000, "RUB", "RUB", -100000, -115000, "RUB", "RUB", mccTip, mccTip, true},
			{"tip_mcc_15pct_above_reject", -100000, -115001, "RUB", "RUB", -100000, -115001, "RUB", "RUB", mccTip, mccTip, false},
			{"tip_mcc_abs_150000_exact_ok", -2000000, -2150000, "RUB", "RUB", -2000000, -2150000, "RUB", "RUB", mccTip, mccTip, true},
			{"tip_mcc_abs_150001_reject", -2000000, -2150001, "RUB", "RUB", -2000000, -2150001, "RUB", "RUB", mccTip, mccTip, false},
			{"tip_mcc_conflict_with_retail_reject", -100000, -110000, "RUB", "RUB", -100000, -110000, "RUB", "RUB", mccTip, mccRetail, false},
			// Pure FX (exact opAmount): <= 10% AND <= 250,000 hard cap
			{"pure_fx_10pct_exact_ok", -100000, -110000, "RUB", "RUB", -1000, -1000, "USD", "USD", nil, nil, true},
			{"pure_fx_10pct_above_reject", -100000, -110001, "RUB", "RUB", -1000, -1000, "USD", "USD", nil, nil, false},
			{"pure_fx_hard_cap_250000_ok", -5000000, -5250000, "RUB", "RUB", -50000, -50000, "USD", "USD", nil, nil, true},
			{"pure_fx_hard_cap_250001_reject", -5000000, -5250001, "RUB", "RUB", -50000, -50000, "USD", "USD", nil, nil, false},
			// Combined FX + tip: tipping MCC only
			{"fx_tip_non_tip_mcc_reject", -100000, -110000, "RUB", "RUB", -1000, -1050, "USD", "USD", mccRetail, mccRetail, false},
			{"fx_tip_with_tip_mcc_ok", -100000, -118000, "RUB", "RUB", -1000, -1100, "USD", "USD", mccTip, mccTip, true},
			{"fx_tip_acc_over_20pct_reject", -100000, -121000, "RUB", "RUB", -1000, -1100, "USD", "USD", mccTip, mccTip, false},
			// Overflow & edge safety
			{"min_int64_exact_ok", math.MinInt64, math.MinInt64, "RUB", "RUB", math.MinInt64, math.MinInt64, "RUB", "RUB", nil, nil, true},
			{"max_int64_exact_ok", math.MaxInt64, math.MaxInt64, "RUB", "RUB", math.MaxInt64, math.MaxInt64, "RUB", "RUB", nil, nil, true},
			{"min_int64_delta_over_cap_reject", math.MinInt64, math.MinInt64 + 5001, "RUB", "RUB", math.MinInt64, math.MinInt64 + 5001, "RUB", "RUB", nil, nil, false},
			{"min_int64_to_small_reject", math.MinInt64, -100, "RUB", "RUB", math.MinInt64, -100, "RUB", "RUB", nil, nil, false},
			{"orig_currency_mismatch_reject", -10000, -10000, "RUB", "RUB", -100, -100, "USD", "EUR", nil, nil, false},
			{"sign_flip_reject", -10000, 10000, "RUB", "RUB", -10000, 10000, "RUB", "RUB", nil, nil, false},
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
	})
}

// TestStage6B21_Finding004_UnicodeDecimalDigitsPreserved verifies that non-ASCII Unicode decimal
// digits (Category Nd: Arabic-Indic, Devanagari, Bengali, Fullwidth, etc.) are preserved across
// tokenization and merchant matching so distinct numeric branch/store identifiers never collide.
func TestStage6B21_Finding004_UnicodeDecimalDigitsPreserved(t *testing.T) {
	ctx := context.Background()
	pool := getAppPool(t)
	defer pool.Close()
	svc := NewService(pool, testCryptoKey, NewParserRegistry())
	sptr := func(s string) *string { return &s }
	jan1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	jan2 := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)

	// 1. Distinct Unicode decimal digits MUST NOT collapse into AutoSettleEligible=true
	distinctPairs := []struct {
		name string
		a, b string
	}{
		{"arabic_indic_distinct", "Brand ١٢", "Brand ٣٤"},
		{"devanagari_distinct", "Brand ०१", "Brand ०२"},
		{"bengali_distinct", "Brand ১২", "Brand ৩৪"},
		{"fullwidth_distinct", "Brand １２", "Brand ３４"},
		{"ascii_distinct", "Brand 12", "Brand 34"},
		{"mixed_cyrillic_arabic_digits", "Магазин ١٢", "Магазин ٣٤"},
		{"prefix_digits", "١٢Branch", "٣٤Branch"},
		{"infix_digits", "Br١٢anch", "Br٣٤anch"},
		{"suffix_digits", "Branch١٢", "Branch٣٤"},
		{"arabic_vs_ascii_distinct_scripts_digits", "Brand ١٢", "Brand 34"},
	}
	for _, tc := range distinctPairs {
		res := EvaluateMerchantMatch(sptr(tc.a), tc.a, sptr(tc.b), tc.b)
		if res.AutoSettleEligible {
			t.Errorf("FINDING-6B20-004 REGRESSION (%s): %q vs %q collapsed into AutoSettleEligible=true (res=%+v)", tc.name, tc.a, tc.b, res)
		}
	}

	// 2. Identical Unicode decimal digits MUST be extracted and match cleanly
	identicalPairs := []struct {
		name      string
		a, b      string
		wantToken string
	}{
		{"arabic_indic_identical", "Brand ١٢", "Brand ١٢", "١٢"},
		{"devanagari_identical", "Brand ०१", "Brand ०१", "०१"},
		{"bengali_identical", "Brand ১২", "Brand ১২", "১২"},
		{"infix_identical", "Br١٢anch", "Br١٢anch", "br١٢anch"},
	}
	for _, tc := range identicalPairs {
		toks := AllTokensExtract(tc.a)
		if _, found := toks[tc.wantToken]; !found {
			t.Errorf("%s: AllTokensExtract(%q) = %v, expected token %q to be preserved", tc.name, tc.a, toks, tc.wantToken)
		}
		res := EvaluateMerchantMatch(sptr(tc.a), tc.a, sptr(tc.b), tc.b)
		if !res.AutoSettleEligible {
			t.Errorf("%s: identical %q vs %q should be AutoSettleEligible=true, got %+v", tc.name, tc.a, tc.b, res)
		}
	}

	// 3. End-to-end PostgreSQL MatchStagedRows check: Brand ١٢ pending vs Brand ٣٤ posted MUST fail closed
	fam, usr, acc := setupStatementTenantFixture(t)
	ext := "EXT-6B21-UNI-" + uuid.NewString()[:8]
	txID := uuid.New()
	fp := ComputeImportFingerprint(acc, "pending", nil, jan1, -5000, "RUB", "Brand ١٢")
	if err := database.WithFamilyUserTx(ctx, pool, fam, usr, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
			) VALUES ($1,$2,$3,$4,$5,1,-5000,'RUB',-5000,'RUB','pending','purchase',$6,'Brand ١٢','Brand ١٢','*1234')
		`, txID, fam, acc, ext, fp, jan1); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id, amount_minor, currency,
				classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
			) VALUES ($1,$2,$3,$4,-5000,'RUB','expense',$5,'household',$6,FALSE,FALSE)
		`, uuid.New(), fam, txID, acc, usr, jan1)
		return err
	}); err != nil {
		t.Fatalf("seed unicode pending tx failed: %v", err)
	}

	p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{{
		RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan2,
		AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
		OperationType: "purchase", BookingStatus: "posted",
		MerchantName: sptr("Brand ٣٤"), RawDescription: "Brand ٣٤", CardMask: sptr("*1234"),
	}}}}
	b, err := svc.UploadAndStage(ctx, fam, usr, acc, "unicode.csv", bytes.NewReader([]byte("x")), 1, p)
	if err != nil {
		t.Fatalf("UploadAndStage failed: %v", err)
	}
	prev, err := svc.GetImportPreview(ctx, fam, b.ID)
	if err != nil || len(prev.Rows) != 1 {
		t.Fatalf("GetImportPreview failed: %v", err)
	}
	if prev.Rows[0].DuplicateStatus != DuplicateStatusPotential || prev.Rows[0].ResolutionAction != ResolutionActionPending || prev.Rows[0].MatchedExistingTxID != nil {
		t.Fatalf("FINDING-6B20-004 E2E REGRESSION: Brand ١٢ auto-matched Brand ٣٤! got %+v", prev.Rows[0])
	}
}
