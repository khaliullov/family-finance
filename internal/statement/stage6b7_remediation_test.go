package statement

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
)

// -----------------------------------------------------------------------------
// Stage 6B.7 / FINDING-6B6-001: Fingerprint Identity, Multiplicity & Collision Regression Suite
// Covers all mandatory test cases:
// 1. Settled transaction (-4500 -> -4000) re-imported using posted fingerprint (-4000)
// 2. Settled transaction (-4500 -> -4000) re-imported using original pending fingerprint (-4500)
// 3. New independent posted transaction with the SAME amount as the old pending hold (-4500)
// 4. New independent transaction with same merchant, amount and date (different timestamp)
// 5. Two legitimate identical transactions in the same statement + re-import idempotency
// 6. Multiple existing transactions sharing a fingerprint (1-row import -> fail-closed manual review)
// 7. Canonical fingerprint collision with another transaction's alias (-> fail-closed manual review)
// 8. Repeated import of the same statement
// 9. Concurrent imports of the same statement
// -----------------------------------------------------------------------------
func TestStage6B7_FingerprintIdentityAndMultiplicity(t *testing.T) {
	pool := getAppPool(t)
	defer pool.Close()
	ctx := context.Background()
	parsers := NewDefaultParserRegistry()
	svc := NewService(pool, testCryptoKey, parsers)

	header := `"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма в валюте счёта";"Валюта счёта";"Кэшбэк";"Категория";"MCC";"Описание";"Бонусы (включая кэшбэк)";"Округление на инвесткопилку";"Сумма операции с округлением"`

	assertLedgerState := func(t *testing.T, familyID uuid.UUID, wantTotalTx, wantPosted, wantPending, wantEntries int, wantSum int64) {
		t.Helper()
		var totalTx, posted, pending, entries int
		var sum int64
		err := database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transactions WHERE family_id = $1`, familyID).Scan(&totalTx)
			_ = tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transactions WHERE family_id = $1 AND booking_status = 'posted'`, familyID).Scan(&posted)
			_ = tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transactions WHERE family_id = $1 AND booking_status = 'pending'`, familyID).Scan(&pending)
			_ = tx.QueryRow(ctx, `SELECT count(*), COALESCE(SUM(amount_minor), 0) FROM public.accounting_entries WHERE family_id = $1 AND classification != 'excluded'`, familyID).Scan(&entries, &sum)
			return nil
		})
		if err != nil {
			t.Fatalf("failed to query ledger state: %v", err)
		}
		if totalTx != wantTotalTx || posted != wantPosted || pending != wantPending || entries != wantEntries || sum != wantSum {
			t.Fatalf("LEDGER INVARIANT MISMATCH: got (tx=%d posted=%d pending=%d entries=%d sum=%d), want (tx=%d posted=%d pending=%d entries=%d sum=%d)",
				totalTx, posted, pending, entries, sum,
				wantTotalTx, wantPosted, wantPending, wantEntries, wantSum)
		}
	}

	// Subtest 1, 2, 3, 4: Settled (-45.00 -> -40.00), re-import posted (-40.00), re-import pending (-45.00),
	// new independent posted (-45.00), and new independent purchase on same date/merchant/amount
	t.Run("SettledReimportAndIndependentNewPurchase", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)

		// Step 1: Pending hold -45.00
		stmtPending := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"";"*1234";"В обработке";"-45.00";"RUB";"-45.00";"RUB";"0";"Рестораны";"5812";"Bistro Paris";"0";"0";"45.00"`,
		)
		b1, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "s1_pend.csv", bytes.NewReader([]byte(stmtPending)), int64(len(stmtPending)), nil)
		if err != nil {
			t.Fatalf("upload pending failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b1.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve pending failed: %v", err)
		}
		if _, err := svc.PromoteBatch(ctx, familyID, userID, b1.ID); err != nil {
			t.Fatalf("promote pending failed: %v", err)
		}
		assertLedgerState(t, familyID, 1, 0, 1, 1, -4500)

		// Step 2: Settle to posted -40.00
		stmtSettled := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"22.11.2026 10:00:00";"*1234";"OK";"-40.00";"RUB";"-40.00";"RUB";"0";"Рестораны";"5812";"Bistro Paris";"0";"0";"40.00"`,
		)
		b2, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "s2_settle.csv", bytes.NewReader([]byte(stmtSettled)), int64(len(stmtSettled)), nil)
		if err != nil {
			t.Fatalf("upload settled failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b2.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve settled failed: %v", err)
		}
		res2, err := svc.PromoteBatch(ctx, familyID, userID, b2.ID)
		if err != nil || res2.TransactionsSettled != 1 {
			t.Fatalf("promote settled failed: res=%+v err=%v", res2, err)
		}
		assertLedgerState(t, familyID, 1, 1, 0, 1, -4000)

		// Step 3 (Case A1): Re-import settled posted statement (-40.00) -> confirmed_duplicate / skip_duplicate
		b3, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "s3_reimport_posted.csv", bytes.NewReader([]byte(stmtSettled)), int64(len(stmtSettled)), nil)
		if err != nil {
			t.Fatalf("upload reimport posted failed: %v", err)
		}
		prev3, _ := svc.GetImportPreview(ctx, familyID, b3.ID)
		if prev3.Rows[0].DuplicateStatus != DuplicateStatusConfirmed || prev3.Rows[0].ResolutionAction != ResolutionActionSkipDuplicate {
			t.Fatalf("expected confirmed_duplicate/skip_duplicate for settled posted re-import, got %s/%s",
				prev3.Rows[0].DuplicateStatus, prev3.Rows[0].ResolutionAction)
		}
		_, _ = svc.ApproveBatch(ctx, familyID, userID, b3.ID, ApproveBatchRequest{})
		_, _ = svc.PromoteBatch(ctx, familyID, userID, b3.ID)
		assertLedgerState(t, familyID, 1, 1, 0, 1, -4000)

		// Step 4 (Case A2): Re-import original pending statement (-45.00) -> confirmed_duplicate / skip_duplicate
		b4, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "s4_reimport_pend.csv", bytes.NewReader([]byte(stmtPending)), int64(len(stmtPending)), nil)
		if err != nil {
			t.Fatalf("upload reimport pending failed: %v", err)
		}
		prev4, _ := svc.GetImportPreview(ctx, familyID, b4.ID)
		if prev4.Rows[0].DuplicateStatus != DuplicateStatusConfirmed || prev4.Rows[0].ResolutionAction != ResolutionActionSkipDuplicate {
			t.Fatalf("expected confirmed_duplicate/skip_duplicate for original pending re-import, got %s/%s",
				prev4.Rows[0].DuplicateStatus, prev4.Rows[0].ResolutionAction)
		}
		_, _ = svc.ApproveBatch(ctx, familyID, userID, b4.ID, ApproveBatchRequest{})
		_, _ = svc.PromoteBatch(ctx, familyID, userID, b4.ID)
		assertLedgerState(t, familyID, 1, 1, 0, 1, -4000)

		// Step 5 (Case B — FINDING-6B6-001 regression): Genuinely NEW posted transaction for -45.00 at same merchant/time!
		// Must NOT be falsely classified as duplicate of the settled -40.00 transaction!
		stmtNewPosted45 := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"22.11.2026 10:00:00";"*1234";"OK";"-45.00";"RUB";"-45.00";"RUB";"0";"Рестораны";"5812";"Bistro Paris";"0";"0";"45.00"`,
		)
		b5, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "s5_new_45.csv", bytes.NewReader([]byte(stmtNewPosted45)), int64(len(stmtNewPosted45)), nil)
		if err != nil {
			t.Fatalf("upload new -45.00 failed: %v", err)
		}
		prev5, _ := svc.GetImportPreview(ctx, familyID, b5.ID)
		if prev5.Rows[0].DuplicateStatus != DuplicateStatusNew || prev5.Rows[0].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("FINDING-6B6-001 REGRESSION: legitimate new -45.00 posted tx was NOT staged as new/commit! got %s/%s",
				prev5.Rows[0].DuplicateStatus, prev5.Rows[0].ResolutionAction)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b5.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve new -45.00 failed: %v", err)
		}
		res5, err := svc.PromoteBatch(ctx, familyID, userID, b5.ID)
		if err != nil || res5.TransactionsCommitted != 1 {
			t.Fatalf("promote new -45.00 failed: res=%+v err=%v", res5, err)
		}
		// Total ledger: Tx1 (-4000) + Tx2 (-4500) = -8500
		assertLedgerState(t, familyID, 2, 2, 0, 2, -8500)

		// Step 6: New independent transaction with same merchant, amount (-45.00), and date (different time 18:00:00)
		stmtSameDayLater := stringsJoin(header,
			`"Primary Checking";"20.11.2026 18:00:00";"22.11.2026 11:00:00";"*1234";"OK";"-45.00";"RUB";"-45.00";"RUB";"0";"Рестораны";"5812";"Bistro Paris";"0";"0";"45.00"`,
		)
		b6, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "s6_same_day.csv", bytes.NewReader([]byte(stmtSameDayLater)), int64(len(stmtSameDayLater)), nil)
		if err != nil {
			t.Fatalf("upload same-day purchase failed: %v", err)
		}
		prev6, _ := svc.GetImportPreview(ctx, familyID, b6.ID)
		if prev6.Rows[0].DuplicateStatus != DuplicateStatusNew || prev6.Rows[0].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("expected same-day independent purchase to be new/commit, got %s/%s",
				prev6.Rows[0].DuplicateStatus, prev6.Rows[0].ResolutionAction)
		}
		_, _ = svc.ApproveBatch(ctx, familyID, userID, b6.ID, ApproveBatchRequest{})
		_, _ = svc.PromoteBatch(ctx, familyID, userID, b6.ID)
		// Total ledger: -4000 + -4500 + -4500 = -13000
		assertLedgerState(t, familyID, 3, 3, 0, 3, -13000)
	})

	// Subtest 5 & 6: Two legitimate identical transactions in same statement, repeated import,
	// AND 1-row ambiguous import when 2 transactions share fingerprint
	t.Run("IdenticalMultiplicityAndAmbiguousSingleImport", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)

		stmtTwoIdentical := stringsJoin(header,
			`"Primary Checking";"21.11.2026 09:00:00";"21.11.2026 09:00:00";"*1234";"OK";"-57.00";"RUB";"-57.00";"RUB";"0";"Транспорт";"4111";"Moscow Metro";"0";"0";"57.00"`,
			`"Primary Checking";"21.11.2026 09:00:00";"21.11.2026 09:00:00";"*1234";"OK";"-57.00";"RUB";"-57.00";"RUB";"0";"Транспорт";"4111";"Moscow Metro";"0";"0";"57.00"`,
		)

		// First import: both committed
		b1, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "metro_2.csv", bytes.NewReader([]byte(stmtTwoIdentical)), int64(len(stmtTwoIdentical)), nil)
		if err != nil {
			t.Fatalf("upload metro_2 failed: %v", err)
		}
		_, _ = svc.ApproveBatch(ctx, familyID, userID, b1.ID, ApproveBatchRequest{})
		res1, err := svc.PromoteBatch(ctx, familyID, userID, b1.ID)
		if err != nil || res1.TransactionsCommitted != 2 {
			t.Fatalf("expected 2 committed identical txs, got res=%+v err=%v", res1, err)
		}
		assertLedgerState(t, familyID, 2, 2, 0, 2, -11400)

		// Repeated import of the SAME 2-row statement: both confirmed duplicates, mapped to distinct existing IDs
		b2, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "metro_2_repeat.csv", bytes.NewReader([]byte(stmtTwoIdentical)), int64(len(stmtTwoIdentical)), nil)
		if err != nil {
			t.Fatalf("upload repeat failed: %v", err)
		}
		prev2, _ := svc.GetImportPreview(ctx, familyID, b2.ID)
		if len(prev2.Rows) != 2 {
			t.Fatalf("expected 2 rows in preview, got %d", len(prev2.Rows))
		}
		for idx, row := range prev2.Rows {
			if row.DuplicateStatus != DuplicateStatusConfirmed || row.ResolutionAction != ResolutionActionSkipDuplicate {
				t.Fatalf("row %d: expected confirmed_duplicate/skip_duplicate, got %s/%s", idx, row.DuplicateStatus, row.ResolutionAction)
			}
		}
		if prev2.Rows[0].MatchedExistingTxID == nil || prev2.Rows[1].MatchedExistingTxID == nil ||
			*prev2.Rows[0].MatchedExistingTxID == *prev2.Rows[1].MatchedExistingTxID {
			t.Fatalf("expected 1-to-1 distinct matched IDs for repeated identical statement, got %v and %v",
				prev2.Rows[0].MatchedExistingTxID, prev2.Rows[1].MatchedExistingTxID)
		}
		_, _ = svc.ApproveBatch(ctx, familyID, userID, b2.ID, ApproveBatchRequest{})
		_, _ = svc.PromoteBatch(ctx, familyID, userID, b2.ID)
		assertLedgerState(t, familyID, 2, 2, 0, 2, -11400)

		// Single-row statement when 2 distinct DB transactions share the fingerprint -> MUST fail closed to manual review!
		stmtSingle := stringsJoin(header,
			`"Primary Checking";"21.11.2026 09:00:00";"21.11.2026 09:00:00";"*1234";"OK";"-57.00";"RUB";"-57.00";"RUB";"0";"Транспорт";"4111";"Moscow Metro";"0";"0";"57.00"`,
		)
		b3, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "metro_1_ambig.csv", bytes.NewReader([]byte(stmtSingle)), int64(len(stmtSingle)), nil)
		if err != nil {
			t.Fatalf("upload single failed: %v", err)
		}
		prev3, _ := svc.GetImportPreview(ctx, familyID, b3.ID)
		if prev3.Rows[0].DuplicateStatus != DuplicateStatusPotential || prev3.Rows[0].ResolutionAction != ResolutionActionPending || prev3.Rows[0].MatchedExistingTxID != nil {
			t.Fatalf("expected fail-closed potential_duplicate/pending with nil MatchedExistingTxID when 1 row matches 2 DB txs, got %s/%s matched=%v",
				prev3.Rows[0].DuplicateStatus, prev3.Rows[0].ResolutionAction, prev3.Rows[0].MatchedExistingTxID)
		}
	})

	// Subtest 7: Canonical fingerprint collision with another transaction's alias -> fail-closed manual review
	t.Run("CanonicalCollisionWithAliasFailsClosed", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)

		tTx := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
		tSettle := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
		fpPending := ComputeImportFingerprint(accountID, "pending", nil, tTx, -4500, "RUB", "Collision Cafe")
		fpPosted := ComputeImportFingerprint(accountID, "posted", &tSettle, tTx, -4000, "RUB", "Collision Cafe")

		// Seed Tx1 (settled -4500 -> -4000: canonical=fpPending, alias=fpPosted) AND
		// Tx2 (directly posted -4000: canonical=fpPosted, alias=fpPosted)
		tx1ID, tx2ID := uuid.New(), uuid.New()
		err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			// Tx1
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time, raw_description
				) VALUES ($1, $2, $3, $4, 1, -4500, 'RUB', -4000, 'RUB', 'posted', 'purchase', $5, $6, 'Collision Cafe')
			`, tx1ID, familyID, accountID, fpPending, tTx, tSettle); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1, $2, $3, $4, -4000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
			`, uuid.New(), familyID, tx1ID, accountID, userID, tTx); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
				VALUES ($1, $2, $3, $4, 'settled_posted')
			`, familyID, accountID, tx1ID, fpPosted); err != nil {
				return err
			}
			// Tx2
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time, raw_description
				) VALUES ($1, $2, $3, $4, 1, -4000, 'RUB', -4000, 'RUB', 'posted', 'purchase', $5, $6, 'Collision Cafe')
			`, tx2ID, familyID, accountID, fpPosted, tTx, tSettle); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1, $2, $3, $4, -4000, 'RUB', 'expense', $5, 'household', $6, FALSE, FALSE)
			`, uuid.New(), familyID, tx2ID, accountID, userID, tTx); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
				VALUES ($1, $2, $3, $4, 'initial_posted')
			`, familyID, accountID, tx2ID, fpPosted); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			t.Fatalf("failed to seed collision fixture: %v", err)
		}

		// Import a statement with 1 row matching fpPosted (and even 2 rows!) -> heterogeneous collision MUST fail closed!
		rows := []StagedRowDTO{
			{
				RowIndex:           1,
				TransactionTime:    tTx,
				SettledTime:        &tSettle,
				AmountMinor:        -4000,
				Currency:           "RUB",
				AccountAmountMinor: -4000,
				AccountCurrency:    "RUB",
				BookingStatus:      "posted",
				OperationType:      "purchase",
				RawDescription:     "Collision Cafe",
			},
			{
				RowIndex:           2,
				TransactionTime:    tTx,
				SettledTime:        &tSettle,
				AmountMinor:        -4000,
				Currency:           "RUB",
				AccountAmountMinor: -4000,
				AccountCurrency:    "RUB",
				BookingStatus:      "posted",
				OperationType:      "purchase",
				RawDescription:     "Collision Cafe",
			},
		}
		err = database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			staged, err := MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), rows)
			if err != nil {
				return err
			}
			for idx, st := range staged {
				if st.DuplicateStatus != DuplicateStatusPotential || st.ResolutionAction != ResolutionActionPending || st.MatchedExistingTxID != nil {
					t.Errorf("row %d: canonical-vs-alias collision MUST fail closed to potential_duplicate/pending with nil MatchedExistingTxID, got %s/%s matched=%v",
						idx+1, st.DuplicateStatus, st.ResolutionAction, st.MatchedExistingTxID)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("MatchStagedRows failed: %v", err)
		}
	})

	// Subtest 9: Concurrent imports of the SAME statement -> exactly 1 transaction, 1 accounting entry, exact balance
	t.Run("ConcurrentImportsOfSameStatement", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)

		stmtCSV := stringsJoin(header,
			`"Primary Checking";"23.11.2026 12:00:00";"23.11.2026 12:00:00";"*1234";"OK";"-99.50";"RUB";"-99.50";"RUB";"0";"Супермаркеты";"5411";"Concurrent Market";"0";"0";"99.50"`,
		)

		// Stage two separate batches from the identical statement before either is promoted
		b1, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "conc1.csv", bytes.NewReader([]byte(stmtCSV)), int64(len(stmtCSV)), nil)
		if err != nil {
			t.Fatalf("upload b1 failed: %v", err)
		}
		b2, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "conc2.csv", bytes.NewReader([]byte(stmtCSV)), int64(len(stmtCSV)), nil)
		if err != nil {
			t.Fatalf("upload b2 failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b1.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve b1 failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b2.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve b2 failed: %v", err)
		}

		// Concurrently promote both approved batches
		var wg sync.WaitGroup
		wg.Add(2)
		var res1, res2 *PromotionResult
		var err1, err2 error

		go func() {
			defer wg.Done()
			res1, err1 = svc.PromoteBatch(ctx, familyID, userID, b1.ID)
		}()
		go func() {
			defer wg.Done()
			res2, err2 = svc.PromoteBatch(ctx, familyID, userID, b2.ID)
		}()
		wg.Wait()

		if err1 != nil || err2 != nil {
			t.Fatalf("expected both concurrent promotions to complete safely, got err1=%v err2=%v", err1, err2)
		}
		totalCommitted := res1.TransactionsCommitted + res2.TransactionsCommitted
		totalSkipped := res1.TransactionsSkipped + res2.TransactionsSkipped
		if totalCommitted != 1 || totalSkipped != 1 {
			t.Fatalf("expected exactly 1 committed and 1 skipped across concurrent imports, got committed=%d skipped=%d (res1=%+v res2=%+v)",
				totalCommitted, totalSkipped, res1, res2)
		}

		assertLedgerState(t, familyID, 1, 1, 0, 1, -9950)
	})
}

// -----------------------------------------------------------------------------
// Stage 6B.7 / FINDING-6B6-004: Translingual Merchant Uncertainty & Attribute Boundaries
// Covers all mandatory test cases:
// - Ашан / Auchan -> MerchantAmbiguous -> requires review (NOT auto-settled, NOT silently committed as new)
// - Леруа Мерлен / Leroy Merlin -> MerchantAmbiguous -> requires review
// - ВкусВилл / Vkusvill -> MerchantNormalizedMatch -> auto-settles
// - Яндекс / Yandex -> MerchantNormalizedMatch -> auto-settles
// - Clearly unrelated merchants with identical amount and date -> MerchantContradictory -> NO auto-settle
// - Same merchant with different card masks -> NO auto-settle
// - Same merchant with different currencies -> NO auto-settle
// - Same merchant outside settlement date window -> NO auto-settle
// - Several plausible pending candidates -> requires review (nil MatchedExistingTxID, all candidates visible)
// -----------------------------------------------------------------------------
func TestStage6B7_TranslingualMerchantAndAttributeBoundaries(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	// 1. Unit tests for deterministic classification
	t.Run("UnitClassificationMatrix", func(t *testing.T) {
		cases := []struct {
			name   string
			stM    *string
			stD    string
			candM  *string
			candD  string
			expect MerchantMatchClassification
		}{
			{"Ашан vs Auchan", strPtr("Ашан"), "Ашан Москва", strPtr("Auchan"), "AUCHAN MOSCOW", MerchantAmbiguous},
			{"Леруа Мерлен vs Leroy Merlin", strPtr("Леруа Мерлен"), "", strPtr("Leroy Merlin"), "", MerchantAmbiguous},
			{"ВкусВилл vs Vkusvill", strPtr("ВкусВилл"), "", strPtr("Vkusvill"), "", MerchantNormalizedMatch},
			{"Яндекс vs Yandex", strPtr("Яндекс"), "", strPtr("Yandex"), "", MerchantNormalizedMatch},
			{"Unrelated Cyrillic with OOO and Moscow", strPtr("ООО Ромашка Москва"), "Покупка цветов", strPtr("ООО Вектор Москва"), "Строительные материалы", MerchantContradictory},
			{"Unrelated cross-script ВкусВилл vs Starbucks", strPtr("ВкусВилл"), "", strPtr("Starbucks"), "", MerchantContradictory},
			{"Substring trap Bar vs Barclays", strPtr("Bar"), "Bar 100 Co.", strPtr("Barclays"), "Barclays Bank Fee", MerchantContradictory},
			{"Pure stop-word identical Bar vs Bar", strPtr("Bar"), "Bar", strPtr("Bar"), "Bar", MerchantAmbiguous},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := ClassifyMerchantMatch(tc.stM, tc.stD, tc.candM, tc.candD)
				if got != tc.expect {
					t.Errorf("[%s] got classification %d, want %d", tc.name, got, tc.expect)
				}
			})
		}
	})

	// 2. Full PostgreSQL-backed integration tests for Priority 3 & Preview
	pool := getAppPool(t)
	defer pool.Close()
	ctx := context.Background()
	parsers := NewDefaultParserRegistry()
	svc := NewService(pool, testCryptoKey, parsers)

	header := `"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма в валюте счёта";"Валюта счёта";"Кэшбэк";"Категория";"MCC";"Описание";"Бонусы (включая кэшбэк)";"Округление на инвесткопилку";"Сумма операции с округлением"`

	stageAndCommitPending := func(t *testing.T, familyID, userID, accountID uuid.UUID, csvRow string) {
		t.Helper()
		csv := stringsJoin(header, csvRow)
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "pend.csv", bytes.NewReader([]byte(csv)), int64(len(csv)), nil)
		if err != nil {
			t.Fatalf("upload pending failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, userID, b.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve pending failed: %v", err)
		}
		if _, err := svc.PromoteBatch(ctx, familyID, userID, b.ID); err != nil {
			t.Fatalf("promote pending failed: %v", err)
		}
	}

	t.Run("Auchan_vs_Ашан_RequiresManualReview", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		stageAndCommitPending(t, familyID, userID, accountID,
			`"Primary Checking";"20.11.2026 14:00:00";"";"*1234";"В обработке";"-1500.00";"RUB";"-1500.00";"RUB";"0";"Супермаркеты";"5411";"Ашан";"0";"0";"1500.00"`)

		stmtPosted := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"22.11.2026 10:00:00";"*1234";"OK";"-1500.00";"RUB";"-1500.00";"RUB";"0";"Супермаркеты";"5411";"Auchan";"0";"0";"1500.00"`)
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "auchan.csv", bytes.NewReader([]byte(stmtPosted)), int64(len(stmtPosted)), nil)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		prev, _ := svc.GetImportPreview(ctx, familyID, b.ID)
		row := prev.Rows[0]
		if row.DuplicateStatus != DuplicateStatusPotential || row.ResolutionAction != ResolutionActionPending || !row.RequiresReview {
			t.Fatalf("expected Ашан/Auchan to require manual review (potential_duplicate/pending), got %s/%s requiresReview=%v",
				row.DuplicateStatus, row.ResolutionAction, row.RequiresReview)
		}
		if len(row.CandidatePendingTxIDs) != 1 {
			t.Fatalf("expected 1 visible pending candidate in preview, got %d", len(row.CandidatePendingTxIDs))
		}
	})

	t.Run("LeroyMerlin_vs_ЛеруаМерлен_RequiresManualReview", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		stageAndCommitPending(t, familyID, userID, accountID,
			`"Primary Checking";"20.11.2026 14:00:00";"";"*1234";"В обработке";"-3200.00";"RUB";"-3200.00";"RUB";"0";"Ремонт";"5200";"Леруа Мерлен";"0";"0";"3200.00"`)

		stmtPosted := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"22.11.2026 10:00:00";"*1234";"OK";"-3200.00";"RUB";"-3200.00";"RUB";"0";"Ремонт";"5200";"Leroy Merlin";"0";"0";"3200.00"`)
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "leroy.csv", bytes.NewReader([]byte(stmtPosted)), int64(len(stmtPosted)), nil)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		prev, _ := svc.GetImportPreview(ctx, familyID, b.ID)
		row := prev.Rows[0]
		if row.DuplicateStatus != DuplicateStatusPotential || row.ResolutionAction != ResolutionActionPending || !row.RequiresReview {
			t.Fatalf("expected Леруа Мерлен/Leroy Merlin to require manual review, got %s/%s",
				row.DuplicateStatus, row.ResolutionAction)
		}
	})

	t.Run("Yandex_vs_Яндекс_AutoSettles", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		stageAndCommitPending(t, familyID, userID, accountID,
			`"Primary Checking";"20.11.2026 14:00:00";"";"*1234";"В обработке";"-450.00";"RUB";"-450.00";"RUB";"0";"Такси";"4121";"Яндекс";"0";"0";"450.00"`)

		stmtPosted := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"21.11.2026 10:00:00";"*1234";"OK";"-450.00";"RUB";"-450.00";"RUB";"0";"Такси";"4121";"Yandex";"0";"0";"450.00"`)
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "yandex.csv", bytes.NewReader([]byte(stmtPosted)), int64(len(stmtPosted)), nil)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		prev, _ := svc.GetImportPreview(ctx, familyID, b.ID)
		if prev.Rows[0].DuplicateStatus != DuplicateStatusSettlementUpdate || prev.Rows[0].ResolutionAction != ResolutionActionApplySettlement {
			t.Fatalf("expected Яндекс/Yandex to auto-settle, got %s/%s",
				prev.Rows[0].DuplicateStatus, prev.Rows[0].ResolutionAction)
		}
	})

	t.Run("DifferentCardMasks_DoNotAutoSettle", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		stageAndCommitPending(t, familyID, userID, accountID,
			`"Primary Checking";"20.11.2026 14:00:00";"";"*1234";"В обработке";"-800.00";"RUB";"-800.00";"RUB";"0";"Супермаркеты";"5411";"ВкусВилл";"0";"0";"800.00"`)

		// Same merchant, same amount, same date, DIFFERENT card mask (*5678 vs *1234)
		stmtPosted := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"21.11.2026 10:00:00";"*5678";"OK";"-800.00";"RUB";"-800.00";"RUB";"0";"Супермаркеты";"5411";"ВкусВилл";"0";"0";"800.00"`)
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "diff_card.csv", bytes.NewReader([]byte(stmtPosted)), int64(len(stmtPosted)), nil)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		prev, _ := svc.GetImportPreview(ctx, familyID, b.ID)
		if prev.Rows[0].ResolutionAction == ResolutionActionApplySettlement {
			t.Fatalf("INTEGRITY VIOLATION: different card masks (*1234 vs *5678) auto-settled against each other!")
		}
	})

	t.Run("DifferentOperationCurrencies_DoNotAutoSettle", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		stageAndCommitPending(t, familyID, userID, accountID,
			`"Primary Checking";"20.11.2026 14:00:00";"";"*1234";"В обработке";"-10.00";"USD";"-1000.00";"RUB";"0";"Путешествия";"4511";"Airlines";"0";"0";"1000.00"`)

		// Same merchant, same account amount (-1000 RUB), DIFFERENT operation currency (EUR vs USD)
		stmtPosted := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"21.11.2026 10:00:00";"*1234";"OK";"-9.50";"EUR";"-1000.00";"RUB";"0";"Путешествия";"4511";"Airlines";"0";"0";"1000.00"`)
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "diff_curr.csv", bytes.NewReader([]byte(stmtPosted)), int64(len(stmtPosted)), nil)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		prev, _ := svc.GetImportPreview(ctx, familyID, b.ID)
		if prev.Rows[0].ResolutionAction == ResolutionActionApplySettlement {
			t.Fatalf("INTEGRITY VIOLATION: different operation currencies (USD vs EUR) auto-settled!")
		}
	})

	t.Run("OutsideSettlementDateWindow_DoesNotAutoSettle", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		stageAndCommitPending(t, familyID, userID, accountID,
			`"Primary Checking";"01.11.2026 14:00:00";"";"*1234";"В обработке";"-500.00";"RUB";"-500.00";"RUB";"0";"Кофе";"5814";"Coffee Bean";"0";"0";"500.00"`)

		// 20 days later (outside 14-day settlement window)
		stmtPosted := stringsJoin(header,
			`"Primary Checking";"21.11.2026 14:00:00";"21.11.2026 14:00:00";"*1234";"OK";"-500.00";"RUB";"-500.00";"RUB";"0";"Кофе";"5814";"Coffee Bean";"0";"0";"500.00"`)
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "outside_window.csv", bytes.NewReader([]byte(stmtPosted)), int64(len(stmtPosted)), nil)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		prev, _ := svc.GetImportPreview(ctx, familyID, b.ID)
		if prev.Rows[0].ResolutionAction == ResolutionActionApplySettlement {
			t.Fatalf("INTEGRITY VIOLATION: transaction outside 14-day settlement window auto-settled!")
		}
	})

	t.Run("SeveralPlausiblePendingCandidates_RequireManualReview", func(t *testing.T) {
		familyID, userID, accountID := setupStatementTenantFixture(t)
		// Two identical pending holds at ВкусВилл for -1200.00 on same day
		stageAndCommitPending(t, familyID, userID, accountID,
			`"Primary Checking";"20.11.2026 10:00:00";"";"*1234";"В обработке";"-1200.00";"RUB";"-1200.00";"RUB";"0";"Супермаркеты";"5411";"ВкусВилл";"0";"0";"1200.00"`)
		stageAndCommitPending(t, familyID, userID, accountID,
			`"Primary Checking";"20.11.2026 15:00:00";"";"*1234";"В обработке";"-1200.00";"RUB";"-1200.00";"RUB";"0";"Супермаркеты";"5411";"ВкусВилл";"0";"0";"1200.00"`)

		// 1 posted transaction arrives for -1200.00 at Vkusvill -> MUST fail closed into review with nil MatchedExistingTxID
		stmtPosted := stringsJoin(header,
			`"Primary Checking";"20.11.2026 12:00:00";"22.11.2026 10:00:00";"*1234";"OK";"-1200.00";"RUB";"-1200.00";"RUB";"0";"Супермаркеты";"5411";"Vkusvill";"0";"0";"1200.00"`)
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "multi_cand.csv", bytes.NewReader([]byte(stmtPosted)), int64(len(stmtPosted)), nil)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		prev, _ := svc.GetImportPreview(ctx, familyID, b.ID)
		row := prev.Rows[0]
		if row.DuplicateStatus != DuplicateStatusPotential || row.ResolutionAction != ResolutionActionPending || row.MatchedExistingTxID != nil {
			t.Fatalf("expected potential_duplicate/pending with nil MatchedExistingTxID for multiple plausible candidates, got %s/%s matched=%v",
				row.DuplicateStatus, row.ResolutionAction, row.MatchedExistingTxID)
		}
		if len(row.CandidatePendingTxIDs) != 2 {
			t.Fatalf("expected 2 visible pending candidates in preview, got %d", len(row.CandidatePendingTxIDs))
		}
	})
}
