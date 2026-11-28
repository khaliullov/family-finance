package statement

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/database"
)

func sptr(s string) *string { return &s }

// -----------------------------------------------------------------------------
// Stage 6B.9 / FINDING-6B8-001 & FINDING-6B8-007:
//  1. Eager pre-loop fingerprint snapshot in PromoteBatch prevents approved new/commit
//     rows from being silently dropped after an earlier override row commits.
//  2. Concurrently skipped staged rows update duplicate_status/resolution_action/
//     matched_existing_tx_id accurately and emit staged_row_concurrent_duplicate_skipped audit logs.
//
// -----------------------------------------------------------------------------
func TestStage6B9_Finding001_PromoteBatchSnapshotAndSkippedRowState(t *testing.T) {
	pool := getAppPool(t)
	defer pool.Close()
	ctx := context.Background()
	parsers := NewDefaultParserRegistry()
	svc := NewService(pool, testCryptoKey, parsers)

	header := `"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма в валюте счёта";"Валюта счёта";"Кэшбэк";"Категория";"MCC";"Описание";"Бонусы (включая кэшбэк)";"Округление на инвесткопилку";"Сумма операции с округлением"`

	t.Run("OverrideDuplicateRowDoesNotDropSubsequentApprovedNewRow", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)

		// Step 1: Commit 1 pre-existing transaction T1 (-500.00 RUB)
		rowLine := `"Primary Checking";"20.11.2026 12:00:00";"20.11.2026 12:00:00";"*1234";"OK";"-500.00";"RUB";"-500.00";"RUB";"0";"Кофе";"5814";"Coffee Bean";"0";"0";"500.00"`
		stmt1 := stringsJoin(header, rowLine)
		b1, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "s1.csv", bytes.NewReader([]byte(stmt1)), int64(len(stmt1)), nil)
		if err != nil {
			t.Fatalf("upload s1 failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b1.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve b1 failed: %v", err)
		}
		res1, err := svc.PromoteBatch(ctx, familyID, userID, b1.ID)
		if err != nil || res1.TransactionsCommitted != 1 {
			t.Fatalf("promote b1 failed: res=%+v err=%v", res1, err)
		}

		// Step 2: Upload statement containing TWO identical rows matching T1's fingerprint.
		// Staging classifies Row 1 = confirmed_duplicate/skip_duplicate, Row 2 = new/commit.
		stmt2 := stringsJoin(header, rowLine, rowLine)
		b2, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "s2.csv", bytes.NewReader([]byte(stmt2)), int64(len(stmt2)), nil)
		if err != nil {
			t.Fatalf("upload s2 failed: %v", err)
		}
		prev2, err := svc.GetImportPreview(ctx, familyID, b2.ID)
		if err != nil || len(prev2.Rows) != 2 {
			t.Fatalf("preview b2 failed: rows=%d err=%v", len(prev2.Rows), err)
		}
		if prev2.Rows[0].DuplicateStatus != DuplicateStatusConfirmed || prev2.Rows[0].ResolutionAction != ResolutionActionSkipDuplicate {
			t.Fatalf("expected row 0 confirmed_duplicate/skip_duplicate, got %s/%s", prev2.Rows[0].DuplicateStatus, prev2.Rows[0].ResolutionAction)
		}
		if prev2.Rows[1].DuplicateStatus != DuplicateStatusNew || prev2.Rows[1].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("expected row 1 new/commit, got %s/%s", prev2.Rows[1].DuplicateStatus, prev2.Rows[1].ResolutionAction)
		}

		// Step 3: User explicitly overrides Row 1 from skip_duplicate -> commit (approving BOTH rows)
		commitAction := ResolutionActionCommit
		if _, err := svc.UpdateStagedRow(ctx, familyID, userID, b2.ID, prev2.Rows[0].ID, UpdateStagedRowRequest{
			ResolutionAction: &commitAction,
		}); err != nil {
			t.Fatalf("override row 0 to commit failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b2.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve b2 failed: %v", err)
		}

		// Step 4: Promote b2 -> MUST commit BOTH Row 1 and Row 2 (3 total transactions, -150000 minor sum)
		res2, err := svc.PromoteBatch(ctx, familyID, userID, b2.ID)
		if err != nil {
			t.Fatalf("promote b2 failed: %v", err)
		}
		if res2.TransactionsCommitted != 2 || res2.TransactionsSkipped != 0 {
			t.Fatalf("FINDING-6B8-001 REGRESSION: expected 2 committed and 0 skipped, got committed=%d skipped=%d",
				res2.TransactionsCommitted, res2.TransactionsSkipped)
		}

		var txCount int
		var sumMinor int64
		err = database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transactions WHERE family_id = $1`, familyID).Scan(&txCount)
			_ = tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor), 0) FROM public.accounting_entries WHERE family_id = $1`, familyID).Scan(&sumMinor)
			return nil
		})
		if err != nil || txCount != 3 || sumMinor != -150000 {
			t.Fatalf("ledger mismatch after override promotion: txCount=%d sumMinor=%d err=%v (want 3, -150000)", txCount, sumMinor, err)
		}
	})

	t.Run("ConcurrentIdenticalImports_UpdateSkippedRowStateAndAudit", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)

		stmt := stringsJoin(header,
			`"Primary Checking";"21.11.2026 09:30:00";"21.11.2026 09:30:00";"*1234";"OK";"-750.00";"RUB";"-750.00";"RUB";"0";"Продукты";"5411";"Pyaterochka";"0";"0";"750.00"`,
		)
		// Stage and approve two identical batches BEFORE either promotes
		bA, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "cA.csv", bytes.NewReader([]byte(stmt)), int64(len(stmt)), nil)
		if err != nil {
			t.Fatalf("upload bA failed: %v", err)
		}
		bB, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "cB.csv", bytes.NewReader([]byte(stmt)), int64(len(stmt)), nil)
		if err != nil {
			t.Fatalf("upload bB failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, bA.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve bA failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, bB.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve bB failed: %v", err)
		}

		// Promote both concurrently across independent goroutines
		var wg sync.WaitGroup
		results := make([]*PromotionResult, 2)
		errs := make([]error, 2)
		batchIDs := []uuid.UUID{bA.ID, bB.ID}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = svc.PromoteBatch(ctx, familyID, userID, batchIDs[idx])
			}(i)
		}
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent promote[%d] failed: %v", i, err)
			}
		}

		totalCommitted := results[0].TransactionsCommitted + results[1].TransactionsCommitted
		totalSkipped := results[0].TransactionsSkipped + results[1].TransactionsSkipped
		if totalCommitted != 1 || totalSkipped != 1 {
			t.Fatalf("expected exactly 1 committed and 1 skipped across concurrent promotions, got committed=%d skipped=%d", totalCommitted, totalSkipped)
		}

		// Determine which batch skipped the row
		skippedBatchID := bA.ID
		if results[1].TransactionsSkipped == 1 {
			skippedBatchID = bB.ID
		}

		var committedTxID uuid.UUID
		var stagedRowID uuid.UUID
		var dupStatus, resAction string
		var matchedID *uuid.UUID
		var auditCount int
		err = database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT id FROM public.bank_transactions WHERE family_id = $1`, familyID).Scan(&committedTxID); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `
				SELECT id, duplicate_status, resolution_action, matched_existing_tx_id
				FROM public.staged_bank_transactions
				WHERE family_id = $1 AND batch_id = $2
			`, familyID, skippedBatchID).Scan(&stagedRowID, &dupStatus, &resAction, &matchedID); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT count(*) FROM public.audit_logs
				WHERE family_id = $1
				  AND entity_type = 'staged_bank_transaction'
				  AND entity_id = $2
				  AND action = 'staged_row_concurrent_duplicate_skipped'
			`, familyID, stagedRowID).Scan(&auditCount)
		})
		if err != nil {
			t.Fatalf("failed to verify concurrently skipped staged row: %v", err)
		}
		if dupStatus != DuplicateStatusConfirmed || resAction != ResolutionActionSkipDuplicate {
			t.Fatalf("FINDING-6B8-007 REGRESSION: skipped staged row state not updated: got %s/%s, want confirmed_duplicate/skip_duplicate", dupStatus, resAction)
		}
		if matchedID == nil || *matchedID != committedTxID {
			t.Fatalf("FINDING-6B8-007 REGRESSION: skipped staged row matched_existing_tx_id=%v, want %s", matchedID, committedTxID)
		}
		if auditCount != 1 {
			t.Fatalf("expected 1 staged_row_concurrent_duplicate_skipped audit log entry, got %d", auditCount)
		}
	})

	t.Run("ConcurrentExternalIDImport_UpdatesSkippedRowStateAndAudit", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		txTime := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
		extID := "EXT-CONC-" + uuid.New().String()[:8]

		// Create two staged+approved batches directly carrying the same source_external_id
		createBatchWithExtID := func() (uuid.UUID, uuid.UUID) {
			bID := uuid.New()
			rID := uuid.New()
			docID := uuid.New()
			fp := ComputeImportFingerprint(accountID, "posted", &txTime, txTime, -88000, "RUB", "External Store")
			err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content)
					VALUES ($1, $2, $3, 'ext.csv', 10, $4, 'text/csv', 'enc')
				`, docID, familyID, userID, fp); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision, approved_batch_revision, approved_by_user_id, approved_at)
					VALUES ($1, $2, $3, $4, 'tbank_csv_v1', '1.0.0', 'approved', 'reconciled', 1, 1, $5, NOW())
				`, bID, familyID, accountID, docID, userID); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `
					INSERT INTO public.staged_bank_transactions (
						id, family_id, batch_id, account_id, source_external_id, row_index, transaction_time, settled_time,
						amount_minor, currency, account_amount_minor, account_currency,
						booking_status, operation_type, raw_description, import_fingerprint,
						duplicate_status, resolution_action
					) VALUES (
						$1, $2, $3, $4, $5, 1, $6, $6,
						-88000, 'RUB', -88000, 'RUB',
						'posted', 'purchase', 'External Store', $7,
						'new', 'commit'
					)
				`, rID, familyID, bID, accountID, extID, txTime, fp)
				return err
			})
			if err != nil {
				t.Fatalf("seed batch with external_id failed: %v", err)
			}
			return bID, rID
		}

		b1, r1 := createBatchWithExtID()
		b2, r2 := createBatchWithExtID()

		res1, err := svc.PromoteBatch(ctx, familyID, userID, b1)
		if err != nil || res1.TransactionsCommitted != 1 {
			t.Fatalf("promote b1 failed: res=%+v err=%v", res1, err)
		}
		res2, err := svc.PromoteBatch(ctx, familyID, userID, b2)
		if err != nil || res2.TransactionsSkipped != 1 || res2.TransactionsCommitted != 0 {
			t.Fatalf("promote b2 expected 1 skipped 0 committed, got res=%+v err=%v", res2, err)
		}

		var txID uuid.UUID
		var dupStatus, resAction string
		var matchedID *uuid.UUID
		var auditCount int
		_ = r1
		err = database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT id FROM public.bank_transactions WHERE family_id = $1 AND external_id = $2`, familyID, extID).Scan(&txID); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT duplicate_status, resolution_action, matched_existing_tx_id FROM public.staged_bank_transactions WHERE id = $1`, r2).Scan(&dupStatus, &resAction, &matchedID); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT count(*) FROM public.audit_logs
				WHERE family_id = $1 AND entity_id = $2 AND action = 'staged_row_concurrent_duplicate_skipped'
				  AND new_values->>'reason' = 'concurrent_external_id_match'
			`, familyID, r2).Scan(&auditCount)
		})
		if err != nil {
			t.Fatalf("verify external_id skip state failed: %v", err)
		}
		if dupStatus != DuplicateStatusConfirmed || resAction != ResolutionActionSkipDuplicate || matchedID == nil || *matchedID != txID || auditCount != 1 {
			t.Fatalf("unexpected external_id skipped state: status=%s action=%s matched=%v wantTx=%s audit=%d", dupStatus, resAction, matchedID, txID, auditCount)
		}
	})
}

// -----------------------------------------------------------------------------
// Stage 6B.9 / FINDING-6B8-002:
// Exhaustive unit tests for SelectPendingSettlementCandidate and SelectPendingCancellationCandidate
// plus DB integration reproduction of competing exact + probable candidates.
// -----------------------------------------------------------------------------
func TestStage6B9_Finding002_Priority3DecisionMatrixUnit(t *testing.T) {
	idA := uuid.New()
	idB := uuid.New()

	tests := []struct {
		name         string
		candidates   []PendingMatchCandidate
		wantDecision SettlementDecision
		wantID       *uuid.UUID
	}{
		{
			name:         "ZeroCandidates_None",
			candidates:   nil,
			wantDecision: SettlementDecisionNone,
			wantID:       nil,
		},
		{
			name: "SingleExact_ExactAmount_AutoSettle",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: true, Confidence: MerchantExactMatch},
			},
			wantDecision: SettlementDecisionAutoSettle,
			wantID:       &idA,
		},
		{
			name: "SingleExact_ChangedAmount_AutoSettle",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: false, Confidence: MerchantExactMatch},
			},
			wantDecision: SettlementDecisionAutoSettle,
			wantID:       &idA,
		},
		{
			name: "SingleNormalized_ChangedAmount_AutoSettle",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: false, Confidence: MerchantNormalizedMatch},
			},
			wantDecision: SettlementDecisionAutoSettle,
			wantID:       &idA,
		},
		{
			name: "SingleProbable_ExactAmount_AutoSettle",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -450, IsExactAmount: true, Confidence: MerchantProbableMatch},
			},
			wantDecision: SettlementDecisionAutoSettle,
			wantID:       &idA,
		},
		{
			name: "SingleProbable_ChangedAmount_ManualReview",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: false, Confidence: MerchantProbableMatch},
			},
			wantDecision: SettlementDecisionManualReview,
			wantID:       nil,
		},
		{
			name: "SingleAmbiguous_ExactAmount_ManualReview",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: true, Confidence: MerchantAmbiguous},
			},
			wantDecision: SettlementDecisionManualReview,
			wantID:       nil,
		},
		{
			// Exact Stage 6B.8 reproduction: 1 exact (changed amount) + 1 probable (exact amount)
			// Previously fell through Case 1 into Case 2 and auto-settled the probable candidate!
			name: "CompetingExactChangedAndProbableExact_ManualReview_NoFallthrough",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: false, Confidence: MerchantExactMatch},
				{ID: idB, AmountMinor: -450, IsExactAmount: true, Confidence: MerchantProbableMatch},
			},
			wantDecision: SettlementDecisionManualReview,
			wantID:       nil,
		},
		{
			name: "CompetingExactAndProbableBothChanged_ManualReview",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: false, Confidence: MerchantExactMatch},
				{ID: idB, AmountMinor: -400, IsExactAmount: false, Confidence: MerchantProbableMatch},
			},
			wantDecision: SettlementDecisionManualReview,
			wantID:       nil,
		},
		{
			name: "CompetingExactAndAmbiguous_ManualReview",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: true, Confidence: MerchantExactMatch},
				{ID: idB, AmountMinor: -500, IsExactAmount: true, Confidence: MerchantAmbiguous},
			},
			wantDecision: SettlementDecisionManualReview,
			wantID:       nil,
		},
		{
			name: "TwoExactCandidates_EvenIfOneExactAmount_ManualReview",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: true, Confidence: MerchantExactMatch},
				{ID: idB, AmountMinor: -450, IsExactAmount: false, Confidence: MerchantExactMatch},
			},
			wantDecision: SettlementDecisionManualReview,
			wantID:       nil,
		},
		{
			name: "TwoProbableCandidates_EvenIfOneExactAmount_ManualReview",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -450, IsExactAmount: true, Confidence: MerchantProbableMatch},
				{ID: idB, AmountMinor: -500, IsExactAmount: false, Confidence: MerchantProbableMatch},
			},
			wantDecision: SettlementDecisionManualReview,
			wantID:       nil,
		},
		{
			name: "SingleExact_CardAmbiguousOnMultiCardAccount_ManualReview",
			candidates: []PendingMatchCandidate{
				{ID: idA, AmountMinor: -500, IsExactAmount: true, Confidence: MerchantExactMatch, CardAmbiguous: true},
			},
			wantDecision: SettlementDecisionManualReview,
			wantID:       nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotDec, gotID := SelectPendingSettlementCandidate(tc.candidates)
			if gotDec != tc.wantDecision {
				t.Fatalf("SelectPendingSettlementCandidate decision=%v, want %v", gotDec, tc.wantDecision)
			}
			if (gotID == nil) != (tc.wantID == nil) || (gotID != nil && *gotID != *tc.wantID) {
				t.Fatalf("SelectPendingSettlementCandidate id=%v, want %v", gotID, tc.wantID)
			}

			gotCanDec, gotCanID := SelectPendingCancellationCandidate(tc.candidates)
			if gotCanDec != tc.wantDecision {
				t.Fatalf("SelectPendingCancellationCandidate decision=%v, want %v", gotCanDec, tc.wantDecision)
			}
			if (gotCanID == nil) != (tc.wantID == nil) || (gotCanID != nil && *gotCanID != *tc.wantID) {
				t.Fatalf("SelectPendingCancellationCandidate id=%v, want %v", gotCanID, tc.wantID)
			}
		})
	}
}

func TestStage6B9_Finding002_CompetingExactAndProbableCandidatesDB(t *testing.T) {
	pool := getAppPool(t)
	defer pool.Close()
	ctx := context.Background()
	familyID, userID, accountID := setupStatementTenantFixture(t)

	txTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

	err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
		// Seed Pending A: Yandex -500 (exact merchant match, different amount)
		idA := uuid.New()
		fpA := ComputeImportFingerprint(accountID, "pending", nil, txTime, -50000, "RUB", "Yandex")
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
			) VALUES ($1, $2, $3, $4, 1, -50000, 'RUB', -50000, 'RUB', 'pending', 'purchase', $5, 'Yandex', 'Yandex', '*1234')
		`, idA, familyID, accountID, fpA, txTime); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
			VALUES ($1, $2, $3, $4, -50000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
		`, uuid.New(), familyID, idA, accountID, userID, txTime); err != nil {
			return err
		}

		// Seed Pending B: Yandex Go -450 (probable merchant match, exact amount)
		idB := uuid.New()
		fpB := ComputeImportFingerprint(accountID, "pending", nil, txTime.Add(time.Hour), -45000, "RUB", "Yandex Go")
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
			) VALUES ($1, $2, $3, $4, 1, -45000, 'RUB', -45000, 'RUB', 'pending', 'purchase', $5, 'Yandex Go', 'Yandex Go', '*1234')
		`, idB, familyID, accountID, fpB, txTime.Add(time.Hour)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
			VALUES ($1, $2, $3, $4, -45000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
		`, uuid.New(), familyID, idB, accountID, userID, txTime.Add(time.Hour)); err != nil {
			return err
		}

		// Incoming posted row: Yandex -450
		staged, err := MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
			{
				RowIndex:           1,
				TransactionTime:    txTime,
				SettledTime:        &settledTime,
				AmountMinor:        -45000,
				Currency:           "RUB",
				AccountAmountMinor: -45000,
				AccountCurrency:    "RUB",
				OperationType:      "purchase",
				BookingStatus:      "posted",
				MerchantName:       sptr("Yandex"),
				RawDescription:     "Yandex",
				CardMask:           sptr("*1234"),
			},
		})
		if err != nil {
			return err
		}
		if staged[0].DuplicateStatus != DuplicateStatusPotential || staged[0].ResolutionAction != ResolutionActionPending || staged[0].MatchedExistingTxID != nil {
			t.Fatalf("FINDING-6B8-002 REGRESSION: expected potential_duplicate/pending with nil matched ID, got %s/%s matched=%v",
				staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("test failed: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Stage 6B.9 / FINDING-6B8-003:
// Generic stop-word-only merchant_name must NEVER trigger exact/normalized auto-match
// when raw_description carries distinguishing merchant tokens.
// -----------------------------------------------------------------------------
func TestStage6B9_Finding003_StopWordOnlyMerchantNames(t *testing.T) {
	unitCases := []struct {
		name     string
		stM, stD string
		cM, cD   string
		want     MerchantMatchClassification
	}{
		{"Kafe_Pushkin_vs_Chekhov", "Кафе", "Кафе Пушкин", "Кафе", "Кафе Чехов", MerchantContradictory},
		{"OOO_Alpha_vs_Beta", "ООО", "ООО Альфа", "ООО", "ООО Бета", MerchantContradictory},
		{"Bar_One_vs_Two", "Bar", "Bar Negroni", "Bar", "Bar Martini", MerchantContradictory},
		{"Shop_Apple_vs_Sony", "Shop", "Shop Apple", "Shop", "Shop Sony", MerchantContradictory},
		{"Market_VkusVill_vs_Azbuka", "Market", "Market VkusVill", "Market", "Market Azbuka", MerchantContradictory},
		{"Cafe_Starbucks_vs_Surf", "Cafe", "Cafe Starbucks", "Cafe", "Cafe Surf", MerchantContradictory},
		{"Pokupka_Distinct", "Покупка", "Покупка Магнит", "Покупка", "Покупка Лента", MerchantContradictory},
		{"Oplata_Distinct", "Оплата", "Оплата МТС", "Оплата", "Оплата Билайн", MerchantContradictory},
		{"Restaurant_Distinct", "Restaurant", "Restaurant White Rabbit", "Restaurant", "Restaurant Selfie", MerchantContradictory},
		// Positive controls: meaningful merchant names still match cleanly
		{"MeaningfulIdentical_KafePushkin", "Кафе Пушкин", "Покупка", "Кафе Пушкин", "Оплата", MerchantExactMatch},
		{"MeaningfulShort_KFC", "KFC", "KFC Moscow", "KFC", "KFC SPB", MerchantExactMatch},
		{"Meaningful2Char_OZ", "OZ", "OZ", "OZ", "OZ", MerchantExactMatch},
		{"GenericMerchant_IdenticalDistinctDesc", "Кафе", "Кафе Пушкин", "Кафе", "Кафе Пушкин", MerchantExactMatch},
		// Stop-word-only on BOTH merchant AND description -> MerchantAmbiguous (never exact)
		{"StopWordsOnly_BothSides", "Кафе", "Покупка", "Кафе", "Покупка", MerchantAmbiguous},
	}

	for _, tc := range unitCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyMerchantMatch(sptr(tc.stM), tc.stD, sptr(tc.cM), tc.cD)
			if got != tc.want {
				t.Fatalf("ClassifyMerchantMatch(%q/%q vs %q/%q) = %v, want %v", tc.stM, tc.stD, tc.cM, tc.cD, got, tc.want)
			}
		})
	}

	// DB integration test: pending "Кафе" / "Кафе Пушкин" must NOT auto-settle posted "Кафе" / "Кафе Чехов"
	pool := getAppPool(t)
	defer pool.Close()
	ctx := context.Background()
	familyID, userID, accountID := setupStatementTenantFixture(t)
	txTime := time.Date(2026, 11, 20, 18, 0, 0, 0, time.UTC)

	err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
		pID := uuid.New()
		fp := ComputeImportFingerprint(accountID, "pending", nil, txTime, -250000, "RUB", "Кафе Пушкин")
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
			) VALUES ($1, $2, $3, $4, 1, -250000, 'RUB', -250000, 'RUB', 'pending', 'purchase', $5, 'Кафе', 'Кафе Пушкин', '*1234')
		`, pID, familyID, accountID, fp, txTime); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
			VALUES ($1, $2, $3, $4, -250000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
		`, uuid.New(), familyID, pID, accountID, userID, txTime); err != nil {
			return err
		}

		staged, err := MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
			{
				RowIndex:           1,
				TransactionTime:    txTime.Add(time.Hour),
				AmountMinor:        -250000,
				Currency:           "RUB",
				AccountAmountMinor: -250000,
				AccountCurrency:    "RUB",
				OperationType:      "purchase",
				BookingStatus:      "posted",
				MerchantName:       sptr("Кафе"),
				RawDescription:     "Кафе Чехов",
				CardMask:           sptr("*1234"),
			},
		})
		if err != nil {
			return err
		}
		if staged[0].ResolutionAction == ResolutionActionApplySettlement || staged[0].MatchedExistingTxID != nil {
			t.Fatalf("FINDING-6B8-003 REGRESSION: unrelated cafes auto-settled! status=%s action=%s matched=%v",
				staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("DB integration test failed: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Stage 6B.9 / FINDING-6B8-004:
// 1. Single manual_alias match ALWAYS requires manual review (never silently skips).
// 2. A manual_alias on a pending transaction NEVER suppresses its incoming posted settlement.
// -----------------------------------------------------------------------------
func TestStage6B9_Finding004_ManualAliasLifecycleAndFailClosed(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	adminPool, err := pgxpool.New(context.Background(), getPGConnString())
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	ctx := context.Background()
	familyID, userID, accountID := setupStatementTenantFixture(t)
	txTime := time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 11, 21, 11, 0, 0, 0, time.UTC)

	t.Run("SingleManualAliasOnPostedRequiresManualReview", func(t *testing.T) {
		postedID := uuid.New()
		origFp := ComputeImportFingerprint(accountID, "posted", &txTime, txTime, -30000, "RUB", "Original Merchant")
		incomingFp := ComputeImportFingerprint(accountID, "posted", &settledTime, settledTime, -30000, "RUB", "Aliased Merchant")

		// Seed posted tx + admin manual_alias pointing incomingFp -> postedID
		seedTx, err := adminPool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin seed tx failed: %v", err)
		}
		if _, err := seedTx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, posted_time, raw_description
			) VALUES ($1, $2, $3, $4, 1, -30000, 'RUB', -30000, 'RUB', 'posted', 'purchase', $5, $5, 'Original Merchant')
		`, postedID, familyID, accountID, origFp, txTime); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("insert posted tx failed: %v", err)
		}
		if _, err := seedTx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
			VALUES ($1, $2, $3, $4, -30000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
		`, uuid.New(), familyID, postedID, accountID, userID, txTime); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("insert accounting entry failed: %v", err)
		}
		if _, err := seedTx.Exec(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1, $2, $3, $4, 'manual_alias')
		`, familyID, accountID, postedID, incomingFp); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("insert manual_alias failed: %v", err)
		}
		if err := seedTx.Commit(ctx); err != nil {
			t.Fatalf("commit seed failed: %v", err)
		}

		err = database.WithFamilyUserTx(ctx, appPool, familyID, userID, func(tx pgx.Tx) error {
			staged, err := MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    settledTime,
					SettledTime:        &settledTime,
					AmountMinor:        -30000,
					Currency:           "RUB",
					AccountAmountMinor: -30000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					RawDescription:     "Aliased Merchant",
				},
			})
			if err != nil {
				return err
			}
			if staged[0].DuplicateStatus != DuplicateStatusPotential || staged[0].ResolutionAction != ResolutionActionPending || staged[0].MatchedExistingTxID != nil {
				t.Fatalf("FINDING-6B8-004 REGRESSION: single manual_alias silently skipped instead of manual review: got %s/%s matched=%v",
					staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("match failed: %v", err)
		}
	})

	t.Run("ManualAliasOnPendingDoesNotSuppressPostedSettlement", func(t *testing.T) {
		fam2, usr2, acc2 := setupStatementTenantFixture(t)
		pendID := uuid.New()
		pendFp := ComputeImportFingerprint(acc2, "pending", nil, txTime, -42000, "RUB", "Nordic Bakery")
		postedFp := ComputeImportFingerprint(acc2, "posted", &settledTime, txTime, -42000, "RUB", "Nordic Bakery")

		seedTx, err := adminPool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin seed failed: %v", err)
		}
		if _, err := seedTx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
			) VALUES ($1, $2, $3, $4, 1, -42000, 'RUB', -42000, 'RUB', 'pending', 'purchase', $5, 'Nordic Bakery', 'Nordic Bakery', '*1234')
		`, pendID, fam2, acc2, pendFp, txTime); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("insert pending tx failed: %v", err)
		}
		if _, err := seedTx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
			VALUES ($1, $2, $3, $4, -42000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
		`, uuid.New(), fam2, pendID, acc2, usr2, txTime); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("insert accounting entry failed: %v", err)
		}
		// Attach a manual_alias carrying postedFp onto the PENDING transaction
		if _, err := seedTx.Exec(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1, $2, $3, $4, 'manual_alias')
		`, fam2, acc2, pendID, postedFp); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("insert pending manual_alias failed: %v", err)
		}
		if err := seedTx.Commit(ctx); err != nil {
			t.Fatalf("commit seed failed: %v", err)
		}

		// Incoming posted settlement MUST NOT be suppressed by Priority 2; it must reach Priority 3 and settle pendID!
		err = database.WithFamilyUserTx(ctx, appPool, fam2, usr2, func(tx pgx.Tx) error {
			staged, err := MatchStagedRows(ctx, tx, fam2, acc2, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    txTime,
					SettledTime:        &settledTime,
					AmountMinor:        -42000,
					Currency:           "RUB",
					AccountAmountMinor: -42000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					MerchantName:       sptr("Nordic Bakery"),
					RawDescription:     "Nordic Bakery",
					CardMask:           sptr("*1234"),
				},
			})
			if err != nil {
				return err
			}
			if staged[0].DuplicateStatus != DuplicateStatusSettlementUpdate || staged[0].ResolutionAction != ResolutionActionApplySettlement || staged[0].MatchedExistingTxID == nil || *staged[0].MatchedExistingTxID != pendID {
				t.Fatalf("FINDING-6B8-004 REGRESSION: manual_alias on pending tx interfered with posted settlement! got %s/%s matched=%v want %s",
					staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID, pendID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("match failed: %v", err)
		}
	})
}

// -----------------------------------------------------------------------------
// Stage 6B.9 / FINDING-6B8-005:
// Mixed-script merchant descriptions (e.g. Cyrillic boilerplate + Latin brand)
// must still detect cross-script translingual plausibility and route to manual review.
// -----------------------------------------------------------------------------
func TestStage6B9_Finding005_MixedScriptTranslingualMatching(t *testing.T) {
	unitCases := []struct {
		name string
		stD  string
		cD   string
		want MerchantMatchClassification
	}{
		{"Ashan_vs_Oplata_AUCHAN_MOSCOW", "Оплата AUCHAN MOSCOW", "Ашан", MerchantAmbiguous},
		{"OplataKartoyAshan_vs_OplataAUCHAN", "Оплата AUCHAN", "Оплата картой Ашан", MerchantAmbiguous},
		{"LeruaMerlen_vs_Oplata_LEROY_MERLIN", "Покупка LEROY MERLIN MOSCOW", "Леруа Мерлен", MerchantAmbiguous},
		{"YandexTaxi_MixedScripts_Normalized", "Yandex Такси", "Яндекс Taxi", MerchantNormalizedMatch},
		{"UnrelatedMixedScript_VkusVill_vs_Starbucks", "Оплата Starbucks", "Оплата ВкусВилл", MerchantContradictory},
		{"SameScriptUnrelated_Latin", "AUCHAN MOSCOW", "STARBUCKS MOSCOW", MerchantContradictory},
	}

	for _, tc := range unitCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyMerchantMatch(nil, tc.stD, nil, tc.cD)
			if got != tc.want {
				t.Fatalf("ClassifyMerchantMatch(%q vs %q) = %v, want %v", tc.stD, tc.cD, got, tc.want)
			}
		})
	}

	// DB integration test: pending "Ашан" vs incoming posted "Оплата AUCHAN MOSCOW" -> potential_duplicate/pending
	pool := getAppPool(t)
	defer pool.Close()
	ctx := context.Background()
	familyID, userID, accountID := setupStatementTenantFixture(t)
	txTime := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)

	err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
		pID := uuid.New()
		fp := ComputeImportFingerprint(accountID, "pending", nil, txTime, -345000, "RUB", "Ашан")
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, raw_description, card_mask
			) VALUES ($1, $2, $3, $4, 1, -345000, 'RUB', -345000, 'RUB', 'pending', 'purchase', $5, 'Ашан', '*1234')
		`, pID, familyID, accountID, fp, txTime); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
			VALUES ($1, $2, $3, $4, -345000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
		`, uuid.New(), familyID, pID, accountID, userID, txTime); err != nil {
			return err
		}

		staged, err := MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
			{
				RowIndex:           1,
				TransactionTime:    txTime,
				SettledTime:        &settledTime,
				AmountMinor:        -345000,
				Currency:           "RUB",
				AccountAmountMinor: -345000,
				AccountCurrency:    "RUB",
				OperationType:      "purchase",
				BookingStatus:      "posted",
				RawDescription:     "Оплата AUCHAN MOSCOW",
				CardMask:           sptr("*1234"),
			},
		})
		if err != nil {
			return err
		}
		if staged[0].DuplicateStatus != DuplicateStatusPotential || staged[0].ResolutionAction != ResolutionActionPending {
			t.Fatalf("FINDING-6B8-005 REGRESSION: mixed-script AUCHAN bypassed manual review! got %s/%s",
				staged[0].DuplicateStatus, staged[0].ResolutionAction)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("DB integration test failed: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Stage 6B.9 / FINDING-6B8-007:
// Multi-card account NULL card_mask ambiguity:
//   - Multi-card account + missing card_mask on one side -> manual review (never auto-settle).
//   - Single-card account + missing card_mask on one side -> still auto-settles cleanly.
//
// -----------------------------------------------------------------------------
func TestStage6B9_Finding007_MultiCardNullMaskAmbiguity(t *testing.T) {
	pool := getAppPool(t)
	defer pool.Close()
	ctx := context.Background()
	txTime := time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 11, 21, 16, 0, 0, 0, time.UTC)

	t.Run("MultiCardAccount_NullIncomingMask_RequiresManualReview", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			// Register 2 active cards on the same account (*1234 and *5678)
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.cards (id, family_id, account_id, owner_user_id, masked_pan, display_name, payment_system, is_primary, status)
				VALUES ($1, $2, $3, $4, '*1234', 'Card 1', 'MIR', TRUE, 'ACTIVE'),
				       ($5, $2, $3, $4, '*5678', 'Card 2', 'MIR', FALSE, 'ACTIVE')
			`, uuid.New(), familyID, accountID, userID, uuid.New()); err != nil {
				return err
			}

			// Seed pending hold with card_mask = *1234
			pID := uuid.New()
			fp := ComputeImportFingerprint(accountID, "pending", nil, txTime, -12000, "RUB", "Coffee House")
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
				) VALUES ($1, $2, $3, $4, 1, -12000, 'RUB', -12000, 'RUB', 'pending', 'purchase', $5, 'Coffee House', 'Coffee House', '*1234')
			`, pID, familyID, accountID, fp, txTime); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
				VALUES ($1, $2, $3, $4, -12000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
			`, uuid.New(), familyID, pID, accountID, userID, txTime); err != nil {
				return err
			}

			// Incoming posted transaction has NULL card_mask -> MUST NOT wildcard-auto-settle on a multi-card account!
			staged, err := MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    txTime,
					SettledTime:        &settledTime,
					AmountMinor:        -12000,
					Currency:           "RUB",
					AccountAmountMinor: -12000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					MerchantName:       sptr("Coffee House"),
					RawDescription:     "Coffee House",
					CardMask:           nil,
				},
			})
			if err != nil {
				return err
			}
			if staged[0].DuplicateStatus != DuplicateStatusPotential || staged[0].ResolutionAction != ResolutionActionPending || staged[0].MatchedExistingTxID != nil {
				t.Fatalf("FINDING-6B8-007 REGRESSION: NULL card_mask acted as wildcard on multi-card account! got %s/%s matched=%v",
					staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID)
			}

			// Matching card mask (*1234) on the same multi-card account DOES auto-settle cleanly
			stagedMatch, err := MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    txTime,
					SettledTime:        &settledTime,
					AmountMinor:        -12000,
					Currency:           "RUB",
					AccountAmountMinor: -12000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					MerchantName:       sptr("Coffee House"),
					RawDescription:     "Coffee House",
					CardMask:           sptr("*1234"),
				},
			})
			if err != nil {
				return err
			}
			if stagedMatch[0].DuplicateStatus != DuplicateStatusSettlementUpdate || stagedMatch[0].ResolutionAction != ResolutionActionApplySettlement || stagedMatch[0].MatchedExistingTxID == nil || *stagedMatch[0].MatchedExistingTxID != pID {
				t.Fatalf("expected matching card mask *1234 to auto-settle on multi-card account, got %s/%s matched=%v",
					stagedMatch[0].DuplicateStatus, stagedMatch[0].ResolutionAction, stagedMatch[0].MatchedExistingTxID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("multi-card test failed: %v", err)
		}
	})

	t.Run("SingleCardAccount_NullIncomingMask_AutoSettlesCleanly", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			// Register only 1 active card (*1234)
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.cards (id, family_id, account_id, owner_user_id, masked_pan, display_name, payment_system, is_primary, status)
				VALUES ($1, $2, $3, $4, '*1234', 'Only Card', 'MIR', TRUE, 'ACTIVE')
			`, uuid.New(), familyID, accountID, userID); err != nil {
				return err
			}

			pID := uuid.New()
			fp := ComputeImportFingerprint(accountID, "pending", nil, txTime, -12000, "RUB", "Coffee House")
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
				) VALUES ($1, $2, $3, $4, 1, -12000, 'RUB', -12000, 'RUB', 'pending', 'purchase', $5, 'Coffee House', 'Coffee House', '*1234')
			`, pID, familyID, accountID, fp, txTime); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
				VALUES ($1, $2, $3, $4, -12000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
			`, uuid.New(), familyID, pID, accountID, userID, txTime); err != nil {
				return err
			}

			staged, err := MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    txTime,
					SettledTime:        &settledTime,
					AmountMinor:        -12000,
					Currency:           "RUB",
					AccountAmountMinor: -12000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					MerchantName:       sptr("Coffee House"),
					RawDescription:     "Coffee House",
					CardMask:           nil,
				},
			})
			if err != nil {
				return err
			}
			if staged[0].DuplicateStatus != DuplicateStatusSettlementUpdate || staged[0].ResolutionAction != ResolutionActionApplySettlement || staged[0].MatchedExistingTxID == nil || *staged[0].MatchedExistingTxID != pID {
				t.Fatalf("expected single-card account NULL mask to auto-settle cleanly, got %s/%s matched=%v",
					staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("single-card test failed: %v", err)
		}
	})
}
