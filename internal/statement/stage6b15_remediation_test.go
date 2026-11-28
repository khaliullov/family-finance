package statement

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
)

// TestStage6B15_Finding001_UnforgeableAuditSnapshotAndMultiBatch verifies that Migration 000022
// replaces GUC-based audit snapshots with unforgeable, per-batch, transaction-scoped columns on
// statement_import_batches so family_app cannot forge old_values via local or session-level GUCs
// or direct SQL updates, and multi-batch / multi-increment / savepoint transactions record exact
// transaction-initial pre-mutation batch metadata.
func TestStage6B15_Finding001_UnforgeableAuditSnapshotAndMultiBatch(t *testing.T) {
	ctx := context.Background()
	pool := getAppPool(t)
	defer pool.Close()

	familyID, userID, accountID := setupStatementTenantFixture(t)
	svc := NewService(pool, testCryptoKey, nil)
	now := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	// Seed a pending hold to reference in cancellation decisions
	pendingID := uuid.New()
	pendingFp := ComputeImportFingerprint(accountID, "pending", nil, now, -15000, "RUB", "AUDIT HOLD")
	if err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, raw_description
			) VALUES ($1,$2,$3,'EXT-6B15-HOLD',$4,1,-15000,'RUB',-15000,'RUB','pending','purchase',$5,'AUDIT HOLD')
		`, pendingID, familyID, accountID, pendingFp, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id, amount_minor, currency,
				classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
			) VALUES ($1,$2,$3,$4,-15000,'RUB','expense',$5,'household',$6,FALSE,FALSE)
		`, uuid.New(), familyID, pendingID, accountID, userID, now)
		return err
	}); err != nil {
		t.Fatalf("seed pending hold failed: %v", err)
	}

	stageApprovedCancelledBatch := func(tag string) (uuid.UUID, uuid.UUID) {
		p := &StubParser{ParsedData: &ParsedStatementDTO{
			ParserVersion: "1.0",
			Rows: []StagedRowDTO{{
				RowIndex:           1,
				TransactionTime:    now,
				AmountMinor:        -15000,
				Currency:           "RUB",
				AccountAmountMinor: -15000,
				AccountCurrency:    "RUB",
				OperationType:      "purchase",
				BookingStatus:      "cancelled",
				RawDescription:     "UNRELATED CANCEL " + tag,
			}},
		}}
		body := []byte("audit-6b15-" + tag + "-" + uuid.NewString())
		batch, err := svc.UploadAndStage(ctx, familyID, userID, accountID, tag+".csv", bytes.NewReader(body), int64(len(body)), p)
		if err != nil {
			t.Fatalf("UploadAndStage(%s) failed: %v", tag, err)
		}
		notes := "approved-" + tag
		if _, err := svc.ApproveBatch(ctx, familyID, userID, batch.ID, ApproveBatchRequest{Notes: &notes}); err != nil {
			t.Fatalf("ApproveBatch(%s) failed: %v", tag, err)
		}
		prev, err := svc.GetImportPreview(ctx, familyID, batch.ID)
		if err != nil || len(prev.Rows) != 1 {
			t.Fatalf("GetImportPreview(%s) failed: %v", tag, err)
		}
		return batch.ID, prev.Rows[0].ID
	}

	batchA, rowA := stageApprovedCancelledBatch("A")
	batchB, _ := stageApprovedCancelledBatch("B")

	// 1. Direct GUC forgery (local & session-level) by family_app must have ZERO effect on audit_logs.old_values
	t.Run("GUCForgeryIgnored_LocalAndSession", func(t *testing.T) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire conn failed: %v", err)
		}
		defer conn.Release()

		// Poison session-level GUCs (is_local = false) in a committed transaction
		tx1, err := conn.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx1: %v", err)
		}
		for _, kv := range [][2]string{
			{"app.batch_pre_state_id", batchA.String()},
			{"app.batch_pre_revision", "999"},
			{"app.batch_pre_approved_revision", "888"},
			{"app.batch_pre_status", "FORGED_STATUS"},
		} {
			if _, err := tx1.Exec(ctx, `SELECT set_config($1, $2, false)`, kv[0], kv[1]); err != nil {
				t.Fatalf("set_config(%s) failed: %v", kv[0], err)
			}
		}
		if err := tx1.Commit(ctx); err != nil {
			t.Fatalf("commit tx1: %v", err)
		}

		// Now in tx2 on the SAME pooled connection, also attempt local GUC forgery + malformed int
		tx2, err := conn.Begin(ctx)
		if err != nil {
			t.Fatalf("begin tx2: %v", err)
		}
		defer func() { _ = tx2.Rollback(ctx) }()

		_, _ = tx2.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, familyID.String())
		_, _ = tx2.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, userID.String())
		_, _ = tx2.Exec(ctx, `SELECT set_config('app.batch_pre_revision', 'not-an-int', true)`)

		if _, err := tx2.Exec(ctx, `
			UPDATE public.staged_bank_transactions
			SET duplicate_status = 'cancellation_update',
			    resolution_action = 'release_pending',
			    matched_existing_tx_id = $1
			WHERE family_id = $2 AND id = $3
		`, pendingID, familyID, rowA); err != nil {
			t.Fatalf("staged update failed under poisoned GUC: %v", err)
		}

		var oldRaw []byte
		if err := tx2.QueryRow(ctx, `
			SELECT old_values FROM public.audit_logs
			WHERE family_id = $1 AND entity_id = $2
			ORDER BY created_at DESC LIMIT 1
		`, familyID, rowA).Scan(&oldRaw); err != nil {
			t.Fatalf("query audit_logs failed: %v", err)
		}
		var oldMap map[string]any
		if err := json.Unmarshal(oldRaw, &oldMap); err != nil {
			t.Fatalf("unmarshal old_values: %v", err)
		}
		if oldMap["batch_status"] != "approved" || oldMap["batch_revision"] != float64(1) || oldMap["approved_batch_revision"] != float64(1) {
			t.Fatalf("FORGERY LEAKED into audit_logs.old_values: %s", string(oldRaw))
		}
	})

	// 2. Direct UPDATE tampering on audit_prev_* columns must fail closed
	t.Run("DirectAuditPrevColumnTamperRejected", func(t *testing.T) {
		err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE public.statement_import_batches
				SET audit_prev_status = 'forged', audit_prev_batch_revision = 999
				WHERE family_id = $1 AND id = $2
			`, familyID, batchA)
			return err
		})
		if err == nil {
			t.Fatal("expected direct UPDATE to audit_prev_* columns to fail closed, but it succeeded")
		}
		if !strings.Contains(err.Error(), "internal batch audit snapshot columns is prohibited") {
			t.Fatalf("unexpected error message: %v", err)
		}
	})

	// 3. Multi-batch updates + double-increment + SAVEPOINT rollback in a single transaction
	t.Run("MultiBatch_DoubleIncrement_And_Savepoint", func(t *testing.T) {
		err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			// Mutate Batch A twice in the same tx: approved rev 1 -> staged rev 2 -> staged rev 3
			if _, err := tx.Exec(ctx, `
				UPDATE public.statement_import_batches
				SET batch_revision = batch_revision + 1, status = 'staged',
				    approved_by_user_id = NULL, approved_at = NULL, approved_batch_revision = NULL
				WHERE family_id = $1 AND id = $2
			`, familyID, batchA); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE public.statement_import_batches
				SET batch_revision = batch_revision + 1
				WHERE family_id = $1 AND id = $2
			`, familyID, batchA); err != nil {
				return err
			}

			// Mutate Batch B in the same tx (previously clobbered Batch A's GUC!)
			if _, err := tx.Exec(ctx, `
				UPDATE public.statement_import_batches
				SET batch_revision = batch_revision + 1, status = 'staged',
				    approved_by_user_id = NULL, approved_at = NULL, approved_batch_revision = NULL
				WHERE family_id = $1 AND id = $2
			`, familyID, batchB); err != nil {
				return err
			}

			// Nested savepoint mutating Batch A again, then rolled back
			if _, err := tx.Exec(ctx, `SAVEPOINT sp_audit`); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE public.statement_import_batches
				SET batch_revision = batch_revision + 1
				WHERE family_id = $1 AND id = $2
			`, familyID, batchA); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_audit`); err != nil {
				return err
			}

			// Update staged row of Batch A -> old_values MUST capture tx-initial (approved, rev 1, approved_rev 1)
			// and new_values MUST capture current (staged, rev 3, approved_rev null)
			if _, err := tx.Exec(ctx, `
				UPDATE public.staged_bank_transactions
				SET duplicate_status = 'cancellation_update',
				    resolution_action = 'release_pending',
				    matched_existing_tx_id = $1
				WHERE family_id = $2 AND id = $3
			`, pendingID, familyID, rowA); err != nil {
				return err
			}

			var oldRaw, newRaw []byte
			if err := tx.QueryRow(ctx, `
				SELECT old_values, new_values FROM public.audit_logs
				WHERE family_id = $1 AND entity_id = $2
				ORDER BY created_at DESC LIMIT 1
			`, familyID, rowA).Scan(&oldRaw, &newRaw); err != nil {
				return err
			}

			var oldMap, newMap map[string]any
			if err := json.Unmarshal(oldRaw, &oldMap); err != nil {
				return err
			}
			if err := json.Unmarshal(newRaw, &newMap); err != nil {
				return err
			}
			if oldMap["batch_status"] != "approved" || oldMap["batch_revision"] != float64(1) || oldMap["approved_batch_revision"] != float64(1) {
				t.Errorf("expected tx-initial old_values (approved, rev=1, approved_rev=1), got %s", string(oldRaw))
			}
			if newMap["batch_status"] != "staged" || newMap["batch_revision"] != float64(3) || newMap["approved_batch_revision"] != nil {
				t.Errorf("expected post-mutation new_values (staged, rev=3, approved_rev=null), got %s", string(newRaw))
			}
			return errors.New("intentional_rollback_after_assert")
		})
		if err == nil || err.Error() != "intentional_rollback_after_assert" {
			t.Fatalf("unexpected tx result: %v", err)
		}
	})
}

// TestStage6B15_Finding002_ExternalIDConcurrencyAndIntraBatchConflicts verifies that:
//  1. Cross-batch new pending vs new posted sharing external_id fails closed during PromoteBatch (never drops settlement).
//  2. Intra-batch duplicate brand-new external_id (pending+posted or divergent posted+posted) routes 2nd row to manual review.
//  3. Incoming posted/pending matching an existing cancelled external_id fails closed to manual review (while cancelled skips).
//  4. Cross-batch concurrent posted rows with identical amount still deduplicate safely.
func TestStage6B15_Finding002_ExternalIDConcurrencyAndIntraBatchConflicts(t *testing.T) {
	ctx := context.Background()
	pool := getAppPool(t)
	defer pool.Close()

	familyID, userID, accountID := setupStatementTenantFixture(t)
	svc := NewService(pool, testCryptoKey, nil)
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	settled := now.Add(24 * time.Hour)

	stageOnly := func(rows []StagedRowDTO) *StatementImportBatch {
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: rows}}
		body := []byte("f002-" + uuid.NewString())
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "f002.csv", bytes.NewReader(body), int64(len(body)), p)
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

	t.Run("CrossBatch_NewPendingThenNewPosted_FailsClosedNoSettlementLoss", func(t *testing.T) {
		ext := "EXT-6B15-NP-" + uuid.NewString()[:8]
		bPend := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "pending", RawDescription: "MERCHANT NP",
		}})
		bPost := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -10500, Currency: "RUB", AccountAmountMinor: -10500, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "MERCHANT NP",
		}})

		resP, err := svc.PromoteBatch(ctx, familyID, userID, bPend)
		if err != nil || resP.TransactionsCommitted != 1 {
			t.Fatalf("pending promote failed: res=%+v err=%v", resP, err)
		}

		// Promoting the posted batch MUST fail closed with ErrUnresolvedStagedRows instead of silently skipping!
		_, errPost := svc.PromoteBatch(ctx, familyID, userID, bPost)
		if !errors.Is(errPost, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ErrUnresolvedStagedRows when posted external_id conflicts with pending hold, got: %v", errPost)
		}
	})

	t.Run("CrossBatch_NewPostedDivergentAmount_FailsClosed", func(t *testing.T) {
		ext := "EXT-6B15-DIV-" + uuid.NewString()[:8]
		b1 := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "MERCHANT DIV A",
		}})
		b2 := stageAndApprove([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -25000, Currency: "RUB", AccountAmountMinor: -25000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "MERCHANT DIV B",
		}})

		if _, err := svc.PromoteBatch(ctx, familyID, userID, b1); err != nil {
			t.Fatalf("b1 promote failed: %v", err)
		}
		_, err2 := svc.PromoteBatch(ctx, familyID, userID, b2)
		if !errors.Is(err2, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ErrUnresolvedStagedRows for divergent posted amount on same external_id, got: %v", err2)
		}
	})

	t.Run("CrossBatch_NewPostedIdenticalAmount_SafeSkip", func(t *testing.T) {
		ext := "EXT-6B15-SAME-" + uuid.NewString()[:8]
		row := StagedRowDTO{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "MERCHANT SAME",
		}
		b1 := stageAndApprove([]StagedRowDTO{row})
		b2 := stageAndApprove([]StagedRowDTO{row})

		if _, err := svc.PromoteBatch(ctx, familyID, userID, b1); err != nil {
			t.Fatalf("b1 promote failed: %v", err)
		}
		res2, err2 := svc.PromoteBatch(ctx, familyID, userID, b2)
		if err2 != nil || res2.TransactionsSkipped != 1 || res2.TransactionsCommitted != 0 {
			t.Fatalf("expected safe concurrent duplicate skip for identical posted external_id, got res=%+v err=%v", res2, err2)
		}
	})

	t.Run("IntraBatch_DuplicateNewExternalID_RoutedToManualReview", func(t *testing.T) {
		ext1 := "EXT-6B15-IB1-" + uuid.NewString()[:8]
		b1 := stageOnly([]StagedRowDTO{
			{
				RowIndex: 1, SourceExternalID: &ext1, TransactionTime: now,
				AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "pending", RawDescription: "MERCHANT IB1",
			},
			{
				RowIndex: 2, SourceExternalID: &ext1, TransactionTime: now, SettledTime: &settled,
				AmountMinor: -10500, Currency: "RUB", AccountAmountMinor: -10500, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted", RawDescription: "MERCHANT IB1",
			},
		})
		prev, err := svc.GetImportPreview(ctx, familyID, b1.ID)
		if err != nil {
			t.Fatalf("GetImportPreview failed: %v", err)
		}
		if prev.Rows[0].DuplicateStatus != DuplicateStatusNew || prev.Rows[0].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("expected row 1 new/commit, got %s/%s", prev.Rows[0].DuplicateStatus, prev.Rows[0].ResolutionAction)
		}
		if prev.Rows[1].DuplicateStatus != DuplicateStatusPotential || prev.Rows[1].ResolutionAction != ResolutionActionPending {
			t.Fatalf("expected row 2 potential_duplicate/pending, got %s/%s", prev.Rows[1].DuplicateStatus, prev.Rows[1].ResolutionAction)
		}
		notes := "try-approve"
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b1.ID, ApproveBatchRequest{Notes: &notes}); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ApproveBatch to block unresolved duplicate external_id row, got: %v", err)
		}
	})

	t.Run("PostedRowMatchingExistingCancelledExternalID_FailsClosedToManualReview", func(t *testing.T) {
		ext := "EXT-6B15-CANC-" + uuid.NewString()[:8]
		txID := uuid.New()
		fp := ComputeImportFingerprint(accountID, "pending", nil, now, -10000, "RUB", "MERCHANT CANC")
		if err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, raw_description
				) VALUES ($1,$2,$3,$4,$5,1,-10000,'RUB',-10000,'RUB','pending','purchase',$6,'MERCHANT CANC')
			`, txID, familyID, accountID, ext, fp, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1,$2,$3,$4,-10000,'RUB','expense',$5,'household',$6,FALSE,FALSE)
			`, uuid.New(), familyID, txID, accountID, userID, now); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `SELECT public.cancel_pending_bank_transaction($1,$2,$3)`, familyID, accountID, txID)
			return err
		}); err != nil {
			t.Fatalf("seed cancelled tx failed: %v", err)
		}

		// Incoming posted row -> MUST require manual review (never silently skip_cancelled)
		bPosted := stageOnly([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now, SettledTime: &settled,
			AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted", RawDescription: "MERCHANT CANC",
		}})
		prevPosted, _ := svc.GetImportPreview(ctx, familyID, bPosted.ID)
		if prevPosted.Rows[0].DuplicateStatus != DuplicateStatusPotential || prevPosted.Rows[0].ResolutionAction != ResolutionActionPending {
			t.Fatalf("expected posted vs existing cancelled external_id -> potential_duplicate/pending, got %s/%s",
				prevPosted.Rows[0].DuplicateStatus, prevPosted.Rows[0].ResolutionAction)
		}

		// Incoming cancelled row -> still confirmed_duplicate / skip_cancelled
		bCanc := stageOnly([]StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
			AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "MERCHANT CANC",
		}})
		prevCanc, _ := svc.GetImportPreview(ctx, familyID, bCanc.ID)
		if prevCanc.Rows[0].DuplicateStatus != DuplicateStatusConfirmed || prevCanc.Rows[0].ResolutionAction != ResolutionActionSkipCancelled {
			t.Fatalf("expected cancelled vs existing cancelled external_id -> confirmed_duplicate/skip_cancelled, got %s/%s",
				prevCanc.Rows[0].DuplicateStatus, prevCanc.Rows[0].ResolutionAction)
		}
	})
}

// TestStage6B15_Finding003_UnicodeScriptsTurkishDotlessIAndHomoglyphs verifies that:
//  1. Distinct non-Latin/non-Cyrillic script merchants sharing an ASCII prefix never auto-settle.
//  2. Turkish dotless 'ı' and dotted 'İ', German 'ß'/'ẞ', Greek accents, and Ukrainian Cyrillic normalize cleanly.
//  3. Intra-token mixed Cyrillic/Latin homoglyphs (e.g. "Сafé", "ОZОN") never auto-settle.
//  4. TokenizeMerchant enforces rune count (dropping single-rune Cyrillic noise like "я").
//  5. Invalid UTF-8 and repeated/isolated combining marks are deterministic and panic-free.
func TestStage6B15_Finding003_UnicodeScriptsTurkishDotlessIAndHomoglyphs(t *testing.T) {
	// 1. Blocked unintended collisions
	blockedPairs := []struct {
		name string
		a, b string
	}{
		{"Greek_SharedPrefix_DifferentMerchants", "Alpha Καφέ", "Alpha Ταβέρνα"},
		{"Greek_DistinctNoLatin", "Καφέ Αθήνα", "Ταβέρνα Πειραιάς"},
		{"NonBMP_Deseret_SharedPrefix", "Brand 𐐀𐐁𐐂", "Brand 𐐃𐐄𐐅"},
		{"CJK_SharedPrefix_DifferentCities", "Apple 東京", "Apple 大阪"},
		{"Homoglyph_CyrC_Cafe_vs_CafePushkin", "Сafé", "Сafé Pushkin"},
		{"Homoglyph_OZON_CyrO_vs_LatinOZON", "OZON", "ОZОN"},
	}
	for _, tc := range blockedPairs {
		ev := EvaluateMerchantMatch(nil, tc.a, nil, tc.b)
		if ev.AutoSettleEligible {
			t.Errorf("%s: MUST NOT be AutoSettleEligible (got cls=%d, conflict=%v)", tc.name, ev.Classification, ev.HasConflictingTokens)
		}
	}

	// 2. Positive safe equivalence controls
	allowedPairs := []struct {
		name string
		a, b string
	}{
		{"Turkish_DotlessI_kirtasiye", "kırtasiye", "kirtasiye"},
		{"Turkish_DotlessI_Diyarbakir", "Diyarbakır", "diyarbakir"},
		{"Turkish_DottedI_Istanbul", "İSTANBUL", "istanbul"},
		{"Turkish_NFD_DottedI", "I\u0307STANBUL", "istanbul"},
		{"German_SharpS_Lower", "Straße", "STRASSE"},
		{"German_SharpS_Upper_U1E9E", "STRAẞE", "STRASSE"},
		{"Greek_NFC_vs_NFD", "Καφέ Αθήνα", "Καφε\u0301 Αθη\u0301να"},
		{"Greek_Accented_vs_Unaccented", "Καφέ Αθήνα", "Καφε Αθηνα"},
		{"Vietnamese_NFC_vs_NFD", "Phở Đà Nẵng", "Pho\u031b\u0309 Đa\u0300 Na\u0306\u0303ng"},
		{"Ukrainian_Kyiv_Translit", "Київ", "Kiiv"},
		{"Ukrainian_Silpo_Translit", "Сільпо", "Silpo"},
	}
	for _, tc := range allowedPairs {
		ev := EvaluateMerchantMatch(nil, tc.a, nil, tc.b)
		if !ev.AutoSettleEligible {
			t.Errorf("%s: expected AutoSettleEligible=true, got cls=%d auto=%v", tc.name, ev.Classification, ev.AutoSettleEligible)
		}
	}

	// 3. Single-rune Cyrillic noise filtered by TokenizeMerchant
	if toks := TokenizeMerchant("я a в"); len(toks) != 0 {
		t.Errorf("expected TokenizeMerchant to filter single-rune Cyrillic and Latin noise, got %v", toks)
	}

	// 4. Determinism & panic-freedom on invalid UTF-8 and combining marks
	weirdInputs := []string{
		"\xff\xfe",
		"Cafe\xffPushkin",
		"Caf\xc3",
		"\u0301\u0308\u0306",
		"Cafe" + strings.Repeat("\u0301", 256),
		"Cafe\u20dd",
		"Cafe\u0903",
	}
	for _, in := range weirdInputs {
		c1 := CanonicalizeUnicodeForMatching(in)
		c2 := CanonicalizeUnicodeForMatching(in)
		if c1 != c2 {
			t.Errorf("non-deterministic canonicalization for %q: %q vs %q", in, c1, c2)
		}
	}
}

// TestStage6B15_Finding004_ConcurrentCrossBatchCancellationAccounting verifies that when two
// approved batches concurrently promote release_pending targeting the same pending hold,
// exactly ONE batch reports TransactionsCancelled=1 while the second batch reconciles its
// staged row to confirmed_duplicate/skip_cancelled and reports TransactionsSkipped=1 (total
// cancelled reported == 1, never double-counted).
func TestStage6B15_Finding004_ConcurrentCrossBatchCancellationAccounting(t *testing.T) {
	ctx := context.Background()
	pool := getAppPool(t)
	defer pool.Close()

	familyID, userID, accountID := setupStatementTenantFixture(t)
	svc := NewService(pool, testCryptoKey, nil)
	now := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)

	ext := "EXT-6B15-CONC-CANC-" + uuid.NewString()[:8]
	txID := uuid.New()
	fp := ComputeImportFingerprint(accountID, "pending", nil, now, -12000, "RUB", "CONC CANCEL HOLD")
	if err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, raw_description
			) VALUES ($1,$2,$3,$4,$5,1,-12000,'RUB',-12000,'RUB','pending','purchase',$6,'CONC CANCEL HOLD')
		`, txID, familyID, accountID, ext, fp, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id, amount_minor, currency,
				classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
			) VALUES ($1,$2,$3,$4,-12000,'RUB','expense',$5,'household',$6,FALSE,FALSE)
		`, uuid.New(), familyID, txID, accountID, userID, now)
		return err
	}); err != nil {
		t.Fatalf("seed pending hold failed: %v", err)
	}

	row := StagedRowDTO{
		RowIndex: 1, SourceExternalID: &ext, TransactionTime: now,
		AmountMinor: -12000, Currency: "RUB", AccountAmountMinor: -12000, AccountCurrency: "RUB",
		OperationType: "purchase", BookingStatus: "cancelled", RawDescription: "CONC CANCEL HOLD",
	}
	stageAndApprove := func() uuid.UUID {
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: []StagedRowDTO{row}}}
		body := []byte("canc-" + uuid.NewString())
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "canc.csv", bytes.NewReader(body), int64(len(body)), p)
		if err != nil {
			t.Fatalf("UploadAndStage failed: %v", err)
		}
		notes := "approve"
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b.ID, ApproveBatchRequest{Notes: &notes}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}
		return b.ID
	}

	b1 := stageAndApprove()
	b2 := stageAndApprove()

	barrier := make(chan struct{})
	var wg sync.WaitGroup
	var res1, res2 *PromotionResult
	var err1, err2 error
	wg.Add(2)
	go func() { defer wg.Done(); <-barrier; res1, err1 = svc.PromoteBatch(ctx, familyID, userID, b1) }()
	go func() { defer wg.Done(); <-barrier; res2, err2 = svc.PromoteBatch(ctx, familyID, userID, b2) }()
	close(barrier)
	wg.Wait()

	if err1 != nil || err2 != nil {
		t.Fatalf("expected both concurrent cancellation batches to complete cleanly (1 cancelled, 1 reconciled skip), got err1=%v err2=%v", err1, err2)
	}
	totalCancelled := res1.TransactionsCancelled + res2.TransactionsCancelled
	totalSkipped := res1.TransactionsSkipped + res2.TransactionsSkipped
	if totalCancelled != 1 || totalSkipped != 1 {
		t.Fatalf("expected exactly 1 cancelled and 1 skipped across concurrent batches, got cancelled=%d skipped=%d (res1=%+v, res2=%+v)",
			totalCancelled, totalSkipped, res1, res2)
	}

	// Verify the losing batch's staged row was reconciled to confirmed_duplicate / skip_cancelled and audited
	loserBatchID := b2
	if res1.TransactionsSkipped == 1 {
		loserBatchID = b1
	}
	var dupStatus, resAction string
	var skipAuditCount int
	if err := database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
		var stagedID uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT id, duplicate_status, resolution_action
			FROM public.staged_bank_transactions
			WHERE family_id = $1 AND batch_id = $2
		`, familyID, loserBatchID).Scan(&stagedID, &dupStatus, &resAction); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM public.audit_logs
			WHERE family_id = $1 AND entity_id = $2 AND action = 'staged_row_concurrent_cancellation_skipped'
		`, familyID, stagedID).Scan(&skipAuditCount)
	}); err != nil {
		t.Fatalf("verify loser batch state failed: %v", err)
	}
	if dupStatus != DuplicateStatusConfirmed || resAction != ResolutionActionSkipCancelled || skipAuditCount != 1 {
		t.Fatalf("unexpected loser staged row state: dup=%s action=%s auditCount=%d", dupStatus, resAction, skipAuditCount)
	}
}
