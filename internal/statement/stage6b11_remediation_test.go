package statement

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/database"
)

// -----------------------------------------------------------------------------
// Stage 6B.11 / FINDING-6B10-001:
// Distinct non-empty external_ids sharing an identical fingerprint must NEVER
// be silently deduplicated in MatchStagedRows or PromoteBatch.
// Covers all 11 mandatory scenarios.
// -----------------------------------------------------------------------------
func TestStage6B11_Finding001_ExternalIDConflictAndMultiplicity(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	adminPool, err := pgxpool.New(context.Background(), getPGConnString())
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	ctx := context.Background()
	svc := NewService(appPool, testCryptoKey, NewDefaultParserRegistry())
	txTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	createApprovedBatchWithRows := func(t *testing.T, familyID, userID, accountID uuid.UUID, rows []StagedRowDTO, runMatcher bool) (uuid.UUID, []StagedBankTransaction) {
		t.Helper()
		bID := uuid.New()
		dID := uuid.New()
		var staged []StagedBankTransaction
		err := database.WithFamilyUserTx(ctx, appPool, familyID, userID, func(tx pgx.Tx) error {
			if runMatcher {
				var err error
				staged, err = MatchStagedRows(ctx, tx, familyID, accountID, bID, rows)
				if err != nil {
					return err
				}
			} else {
				staged = make([]StagedBankTransaction, len(rows))
				for i, r := range rows {
					fp := ComputeImportFingerprint(accountID, r.BookingStatus, r.SettledTime, r.TransactionTime, r.AccountAmountMinor, r.AccountCurrency, r.RawDescription)
					staged[i] = StagedBankTransaction{
						ID:                 uuid.New(),
						FamilyID:           familyID,
						BatchID:            bID,
						AccountID:          accountID,
						SourceExternalID:   r.SourceExternalID,
						CardMask:           r.CardMask,
						RowIndex:           r.RowIndex,
						TransactionTime:    r.TransactionTime,
						SettledTime:        r.SettledTime,
						AmountMinor:        r.AmountMinor,
						Currency:           r.Currency,
						AccountAmountMinor: r.AccountAmountMinor,
						AccountCurrency:    r.AccountCurrency,
						OperationType:      r.OperationType,
						BookingStatus:      r.BookingStatus,
						RawDescription:     r.RawDescription,
						MerchantName:       r.MerchantName,
						ImportFingerprint:  fp,
						DuplicateStatus:    DuplicateStatusNew,
						ResolutionAction:   ResolutionActionCommit,
					}
				}
			}
			hash := ComputeImportFingerprint(accountID, "doc", nil, time.Now().UTC(), int64(len(rows)), "RUB", bID.String())
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content)
				VALUES ($1,$2,$3,'f.csv',10,$4,'text/csv','enc')
			`, dID, familyID, userID, hash); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision, approved_batch_revision, approved_by_user_id, approved_at)
				VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','approved','reconciled',1,1,$5,NOW())
			`, bID, familyID, accountID, dID, userID); err != nil {
				return err
			}
			return svc.repo.InsertStagedTransactions(ctx, tx, staged)
		})
		if err != nil {
			t.Fatalf("createApprovedBatchWithRows failed: %v", err)
		}
		return bID, staged
	}

	makeRow := func(idx int, extID *string, desc string, amount int64) StagedRowDTO {
		return StagedRowDTO{
			RowIndex:           idx,
			SourceExternalID:   extID,
			TransactionTime:    txTime,
			SettledTime:        &txTime,
			AmountMinor:        amount,
			Currency:           "RUB",
			AccountAmountMinor: amount,
			AccountCurrency:    "RUB",
			OperationType:      "purchase",
			BookingStatus:      "posted",
			RawDescription:     desc,
			CardMask:           sptr("*1234"),
		}
	}

	assertLedger := func(t *testing.T, familyID uuid.UUID, wantTx int, wantSum int64) {
		t.Helper()
		var cnt int
		var sum int64
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.bank_transactions WHERE family_id = $1`, familyID).Scan(&cnt)
		_ = adminPool.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor), 0) FROM public.accounting_entries WHERE family_id = $1`, familyID).Scan(&sum)
		if cnt != wantTx || sum != wantSum {
			t.Fatalf("ledger mismatch: got tx=%d sum=%d, want tx=%d sum=%d", cnt, sum, wantTx, wantSum)
		}
	}

	// Scenarios 1, 3, 4, 5, 9: Sequential EXT-A, EXT-B, EXT-C, same EXT-A (same & diff fp), retry after success
	t.Run("SequentialDistinctAndSameExternalIDs", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)

		// 1. Commit EXT-A (-50000)
		bA, _ := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("EXT-A"), "Brew House", -50000)}, true)
		resA, err := svc.PromoteBatch(ctx, famID, usrID, bA)
		if err != nil || resA.TransactionsCommitted != 1 {
			t.Fatalf("promote EXT-A failed: res=%+v err=%v", resA, err)
		}
		// Retry after successful promotion -> idempotent (0 committed)
		resRetry, err := svc.PromoteBatch(ctx, famID, usrID, bA)
		if err != nil || resRetry.TransactionsCommitted != 0 || resRetry.TransactionsSkipped != 0 {
			t.Fatalf("retry after success expected idempotent no-op, got res=%+v err=%v", resRetry, err)
		}

		// 2. Sequential EXT-B with IDENTICAL fingerprint -> MUST stage as new/commit and commit!
		bB, stB := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("EXT-B"), "Brew House", -50000)}, true)
		if stB[0].DuplicateStatus != DuplicateStatusNew || stB[0].ResolutionAction != ResolutionActionCommit || stB[0].MatchedExistingTxID != nil {
			t.Fatalf("FINDING-6B10-001: EXT-B misclassified as duplicate of EXT-A: %s/%s matched=%v", stB[0].DuplicateStatus, stB[0].ResolutionAction, stB[0].MatchedExistingTxID)
		}
		resB, err := svc.PromoteBatch(ctx, famID, usrID, bB)
		if err != nil || resB.TransactionsCommitted != 1 || resB.TransactionsSkipped != 0 {
			t.Fatalf("promote EXT-B failed: res=%+v err=%v", resB, err)
		}
		assertLedger(t, famID, 2, -100000)

		// 3. MatchStagedRows for EXT-C with identical fingerprint -> new/commit
		_, stC := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("EXT-C"), "Brew House", -50000)}, true)
		if stC[0].DuplicateStatus != DuplicateStatusNew || stC[0].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("EXT-C expected new/commit, got %s/%s", stC[0].DuplicateStatus, stC[0].ResolutionAction)
		}

		// 4. Same non-empty EXT-A (identical transaction) -> confirmed_duplicate / skip_duplicate
		_, stSame := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("EXT-A"), "Brew House", -50000)}, true)
		if stSame[0].DuplicateStatus != DuplicateStatusConfirmed || stSame[0].ResolutionAction != ResolutionActionSkipDuplicate || stSame[0].MatchedExistingTxID == nil {
			t.Fatalf("same EXT-A expected confirmed_duplicate/skip_duplicate, got %s/%s", stSame[0].DuplicateStatus, stSame[0].ResolutionAction)
		}

		// 5. Same non-empty EXT-A with DIFFERENT amount & description/fingerprint -> Stage 6B.17 (FINDING-6B16-001)
		//    enforces financial & content identity on Priority 1 external_id matches, failing closed to
		//    potential_duplicate / pending (MatchedExistingTxID = nil) rather than silently discarding -77700.
		_, stDiffFP := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("EXT-A"), "Other Description", -77700)}, true)
		if stDiffFP[0].DuplicateStatus != DuplicateStatusPotential || stDiffFP[0].ResolutionAction != ResolutionActionPending || stDiffFP[0].MatchedExistingTxID != nil {
			t.Fatalf("same EXT-A diff amount/fp expected potential_duplicate/pending/nil, got %s/%s matched=%v", stDiffFP[0].DuplicateStatus, stDiffFP[0].ResolutionAction, stDiffFP[0].MatchedExistingTxID)
		}
	})

	// Scenario 2: Concurrent promotion of EXT-A and EXT-B with identical fingerprint -> BOTH commit!
	t.Run("ConcurrentPromotion_DistinctExternalIDs_BothCommit", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)
		// Stage both BEFORE either promotes (both new/commit)
		bA, _ := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("CONC-EXT-A"), "Same Spot", -40000)}, false)
		bB, _ := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("CONC-EXT-B"), "Same Spot", -40000)}, false)

		var wg sync.WaitGroup
		res := make([]*PromotionResult, 2)
		errs := make([]error, 2)
		ids := []uuid.UUID{bA, bB}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				res[idx], errs[idx] = svc.PromoteBatch(ctx, famID, usrID, ids[idx])
			}(i)
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("concurrent promote errors: %v | %v", errs[0], errs[1])
		}
		if res[0].TransactionsCommitted != 1 || res[1].TransactionsCommitted != 1 || res[0].TransactionsSkipped != 0 || res[1].TransactionsSkipped != 0 {
			t.Fatalf("FINDING-6B10-001: concurrent distinct external_id dropped! res0=%+v res1=%+v", res[0], res[1])
		}
		assertLedger(t, famID, 2, -80000)
	})

	// Scenarios 6, 7, 8: Empty vs non-empty, both empty, multiple distinct IDs + repeated identical fingerprints
	t.Run("EmptyVsNonEmpty_AndMultiplicityPreservation", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)

		// Commit 1 empty-ID tx, then import 1 non-empty EXT-1 with identical fp -> deduplicates cleanly (CSV vs API overlap)
		bEmpty, _ := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, nil, "Bakery One", -15000)}, true)
		if _, err := svc.PromoteBatch(ctx, famID, usrID, bEmpty); err != nil {
			t.Fatalf("promote empty-ID failed: %v", err)
		}
		_, stNonEmpty := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("EXT-1"), "Bakery One", -15000)}, true)
		if stNonEmpty[0].DuplicateStatus != DuplicateStatusConfirmed || stNonEmpty[0].ResolutionAction != ResolutionActionSkipDuplicate {
			t.Fatalf("expected non-empty EXT-1 matching existing empty-ID tx to deduplicate, got %s/%s", stNonEmpty[0].DuplicateStatus, stNonEmpty[0].ResolutionAction)
		}

		// Both empty: 2 identical rows against 1 existing empty-ID tx -> Row 1 skip_duplicate, Row 2 new/commit -> total 2
		bTwoEmpty, stTwoEmpty := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{
			makeRow(1, nil, "Bakery One", -15000),
			makeRow(2, nil, "Bakery One", -15000),
		}, true)
		if stTwoEmpty[0].ResolutionAction != ResolutionActionSkipDuplicate || stTwoEmpty[1].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("expected 1 skip + 1 commit for 2 empty-ID rows, got %s / %s", stTwoEmpty[0].ResolutionAction, stTwoEmpty[1].ResolutionAction)
		}
		if res, err := svc.PromoteBatch(ctx, famID, usrID, bTwoEmpty); err != nil || res.TransactionsCommitted != 1 || res.TransactionsSkipped != 1 {
			t.Fatalf("promote bTwoEmpty unexpected: res=%+v err=%v", res, err)
		}
		assertLedger(t, famID, 2, -30000)

		// Batch with 3 distinct external_ids sharing identical fingerprint -> ALL 3 commit cleanly!
		fam2, usr2, acc2 := setupStatementTenantFixture(t)
		bThreeExt, stThree := createApprovedBatchWithRows(t, fam2, usr2, acc2, []StagedRowDTO{
			makeRow(1, sptr("ID-1"), "Multi Same", -10000),
			makeRow(2, sptr("ID-2"), "Multi Same", -10000),
			makeRow(3, sptr("ID-3"), "Multi Same", -10000),
		}, true)
		for i, st := range stThree {
			if st.ResolutionAction != ResolutionActionCommit {
				t.Fatalf("row %d expected commit, got %s", i+1, st.ResolutionAction)
			}
		}
		if res, err := svc.PromoteBatch(ctx, fam2, usr2, bThreeExt); err != nil || res.TransactionsCommitted != 3 {
			t.Fatalf("promote 3 distinct external_ids failed: res=%+v err=%v", res, err)
		}
		assertLedger(t, fam2, 3, -30000)

		// Re-import the same 3 distinct IDs + 1 brand-new ID-4 with identical fingerprint -> 3 skipped, 1 committed!
		bReimport, stRe := createApprovedBatchWithRows(t, fam2, usr2, acc2, []StagedRowDTO{
			makeRow(1, sptr("ID-1"), "Multi Same", -10000),
			makeRow(2, sptr("ID-2"), "Multi Same", -10000),
			makeRow(3, sptr("ID-3"), "Multi Same", -10000),
			makeRow(4, sptr("ID-4"), "Multi Same", -10000),
		}, true)
		if stRe[0].ResolutionAction != ResolutionActionSkipDuplicate || stRe[1].ResolutionAction != ResolutionActionSkipDuplicate ||
			stRe[2].ResolutionAction != ResolutionActionSkipDuplicate || stRe[3].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("unexpected reimport multiplicity actions: %s, %s, %s, %s",
				stRe[0].ResolutionAction, stRe[1].ResolutionAction, stRe[2].ResolutionAction, stRe[3].ResolutionAction)
		}
		if res, err := svc.PromoteBatch(ctx, fam2, usr2, bReimport); err != nil || res.TransactionsCommitted != 1 || res.TransactionsSkipped != 3 {
			t.Fatalf("reimport promote failed: res=%+v err=%v", res, err)
		}
		assertLedger(t, fam2, 4, -40000)
	})

	// Scenario 10: Failure midway through promotion -> atomic rollback + fix + retry commits exact count
	t.Run("MidwayFailureRollbackAndCleanRetry", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)
		bSeed, _ := createApprovedBatchWithRows(t, famID, usrID, accID, []StagedRowDTO{makeRow(1, sptr("BASE-1"), "Base Tx", -20000)}, true)
		if _, err := svc.PromoteBatch(ctx, famID, usrID, bSeed); err != nil {
			t.Fatalf("seed promote failed: %v", err)
		}
		var postedTxID uuid.UUID
		_ = adminPool.QueryRow(ctx, `SELECT id FROM public.bank_transactions WHERE family_id = $1`, famID).Scan(&postedTxID)

		// Build batch: Row 1 valid new/commit, Row 2 invalid apply_settlement targeting already-posted tx
		bID, dID := uuid.New(), uuid.New()
		r1ID, r2ID := uuid.New(), uuid.New()
		fp1 := ComputeImportFingerprint(accID, "posted", &txTime, txTime, -25000, "RUB", "Good Row")
		fp2 := ComputeImportFingerprint(accID, "posted", &txTime, txTime, -30000, "RUB", "Bad Settle Row")
		err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1,$2,$3,'m.csv',10,$4,'text/csv','enc')`, dID, famID, usrID, fp1)
			_, _ = tx.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision, approved_batch_revision, approved_by_user_id, approved_at) VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','approved','reconciled',1,1,$5,NOW())`, bID, famID, accID, dID, usrID)
			_, _ = tx.Exec(ctx, `INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, settled_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ($1,$2,$3,$4,1,$5,$5,-25000,'RUB',-25000,'RUB','posted','purchase','Good Row',$6,'new','commit')`, r1ID, famID, bID, accID, txTime, fp1)
			_, _ = tx.Exec(ctx, `INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, settled_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action, matched_existing_tx_id) VALUES ($1,$2,$3,$4,2,$5,$5,-30000,'RUB',-30000,'RUB','posted','purchase','Bad Settle Row',$6,'settlement_update','apply_settlement',$7)`, r2ID, famID, bID, accID, txTime, fp2, postedTxID)
			return nil
		})
		if err != nil {
			t.Fatalf("seed failing batch failed: %v", err)
		}

		// Promote fails midway -> Row 1 MUST roll back completely
		if _, err := svc.PromoteBatch(ctx, famID, usrID, bID); err == nil {
			t.Fatalf("expected midway settlement failure")
		}
		assertLedger(t, famID, 1, -20000)

		// Fix Row 2 -> skip_duplicate, re-approve, retry -> Row 1 commits cleanly (total 2, -45000)
		skipAct := ResolutionActionSkipDuplicate
		if _, err := svc.UpdateStagedRow(ctx, famID, usrID, bID, r2ID, UpdateStagedRowRequest{ResolutionAction: &skipAct}); err != nil {
			t.Fatalf("fix row 2 failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, famID, usrID, bID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("re-approve failed: %v", err)
		}
		res, err := svc.PromoteBatch(ctx, famID, usrID, bID)
		if err != nil || res.TransactionsCommitted != 1 || res.TransactionsSkipped != 1 {
			t.Fatalf("retry promote failed: res=%+v err=%v", res, err)
		}
		assertLedger(t, famID, 2, -45000)
	})
}

// -----------------------------------------------------------------------------
// Stage 6B.11 / FINDING-6B10-002 & FINDING-6B10-005:
// Unified tokenizer (preserving digits/alphanumeric/leading zeros/Cyrillic/Latin)
// AND conservative merchant matching + downstream DB settlement verification.
// -----------------------------------------------------------------------------
func TestStage6B11_Finding002_And_005_MerchantMatchingAndUnifiedTokenizer(t *testing.T) {
	// 1. Unified Tokenizer Consistency Tests (FINDING-6B10-005)
	t.Run("UnifiedTokenizer_PreservesDigitsAndMatchesAcrossWrappers", func(t *testing.T) {
		inputs := []struct {
			input       string
			wantSigKeys map[string]struct{}
			wantAllKeys map[string]struct{}
		}{
			{"585", map[string]struct{}{"585": {}}, map[string]struct{}{"585": {}}},
			{"36.6", map[string]struct{}{"36": {}}, map[string]struct{}{"36": {}}},
			{"24/7", map[string]struct{}{"24": {}}, map[string]struct{}{"24": {}}},
			{"000585", map[string]struct{}{"000585": {}}, map[string]struct{}{"000585": {}}},
			{"585 Gold", map[string]struct{}{"585": {}, "gold": {}}, map[string]struct{}{"585": {}, "gold": {}}},
			{"585 Silver", map[string]struct{}{"585": {}, "silver": {}}, map[string]struct{}{"585": {}, "silver": {}}},
			{"A585", map[string]struct{}{"a585": {}}, map[string]struct{}{"a585": {}}},
			{"585A", map[string]struct{}{"585a": {}}, map[string]struct{}{"585a": {}}},
			{"A-585-B", map[string]struct{}{"585": {}}, map[string]struct{}{"585": {}}},
			{"А585 Ёлка", map[string]struct{}{"a585": {}, "elka": {}}, map[string]struct{}{"a585": {}, "elka": {}}},
			{"Такси 24/7 Moscow", map[string]struct{}{"24": {}}, map[string]struct{}{"taksi": {}, "24": {}, "moscow": {}}},
			{"   ---   ", map[string]struct{}{}, map[string]struct{}{}},
			{"", map[string]struct{}{}, map[string]struct{}{}},
		}

		for _, tc := range inputs {
			gotSig := TokenizeSignificantMerchant(tc.input)
			gotAll := AllTokensExtract(tc.input)
			gotInfos := ExtractSignificantTokenInfos(tc.input)
			infoSet := make(map[string]struct{}, len(gotInfos))
			for _, inf := range gotInfos {
				infoSet[inf.norm] = struct{}{}
			}
			if !reflect.DeepEqual(gotSig, tc.wantSigKeys) {
				t.Fatalf("TokenizeSignificantMerchant(%q) = %v, want %v", tc.input, gotSig, tc.wantSigKeys)
			}
			if !reflect.DeepEqual(gotAll, tc.wantAllKeys) {
				t.Fatalf("AllTokensExtract(%q) = %v, want %v", tc.input, gotAll, tc.wantAllKeys)
			}
			if !reflect.DeepEqual(infoSet, gotSig) {
				t.Fatalf("ExtractSignificantTokenInfos(%q) = %v diverged from TokenizeSignificantMerchant = %v", tc.input, infoSet, gotSig)
			}
		}
	})

	// 2. Full Downstream DB Pipeline Tests across ALL category, parent-brand, and numeric conflicts
	t.Run("DownstreamSettlement_BlocksAllUnrelatedMerchantsAndPreservesSafeMatches", func(t *testing.T) {
		appPool := getAppPool(t)
		defer appPool.Close()
		ctx := context.Background()
		txTime := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
		settledTime := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)

		mustNotAutoSettle := []struct {
			name   string
			pM, pD string
			sM, sD string
		}{
			// Generic category conflicts (EN, RU, transliterated, mixed-script)
			{"Taxi_RU_YandexVsCitymobil", "", "Такси Яндекс", "", "Такси Ситимобил"},
			{"Taxi_EN_UberVsBolt", "", "Taxi Uber", "", "Taxi Bolt"},
			{"Pharmacy_RU_366VsRigla", "", "Аптека 36.6", "", "Аптека Ригла"},
			{"Pharmacy_EN_CVSVsWalgreens", "", "Pharmacy CVS", "", "Pharmacy Walgreens"},
			{"Coffee_EN_HouseVsMania", "", "Coffee House", "", "Coffee Mania"},
			{"Coffee_RU_SurfVsSkuratov", "", "Кофейня Surf", "", "Кофейня Скуратов"},
			{"Hotel_EN_HiltonVsMarriott", "", "Hotel Hilton", "", "Hotel Marriott"},
			{"Hotel_RU_CosmosVsMetropol", "", "Отель Космос", "", "Отель Метрополь"},
			{"Supermarket_PerekrestokVsMagnit", "", "Supermarket Perekrestok", "", "Supermarket Magnit"},
			{"Delivery_ClubVsSamokat", "", "Delivery Club", "", "Доставка Самокат"},
			{"Fuel_AZS_LukoilVsGazprom", "", "АЗС Лукойл", "", "АЗС Газпромнефть"},
			{"Bakery_BusheVsVolkonsky", "", "Пекарня Буше", "", "Пекарня Волконский"},
			{"Service_AppleVsSamsung", "", "Сервис Apple", "", "Service Samsung"},
			{"Restaurant_WhiteRabbitVsSelfie", "Restaurant", "Restaurant White Rabbit", "Restaurant", "Restaurant Selfie"},
			// Parent-brand conflicts
			{"ParentBrand_YandexGoVsYandexMarket_SameMerchantName", "Yandex", "Yandex Go", "Yandex", "Yandex Market"},
			{"ParentBrand_SberBankVsSberMarket", "Sber", "Sber Bank", "Sber", "Sber Market"},
			{"ParentBrand_SberMarketVsSberApteka", "Sber", "Sber Prime", "Sber", "Sber Zvuk"},
			{"ParentBrand_TinkoffTravelVsTinkoffMobile", "", "Tinkoff Travel", "", "Tinkoff Mobile"},
			// Numeric conflicts
			{"Numeric_585GoldVs585Silver", "585", "585 Gold", "585", "585 Silver"},
			{"Numeric_366_vs_366Rigla", "", "36.6", "", "36.6 Rigla"},
			{"Numeric_247_vs_247Express", "", "24/7", "", "24/7 Express"},
			{"Numeric_LeadingZero_000585Vs585", "000585", "000585", "585", "585"},
		}

		for _, tc := range mustNotAutoSettle {
			t.Run(tc.name, func(t *testing.T) {
				famID, usrID, accID := setupStatementTenantFixture(t)
				err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
					pID := uuid.New()
					fp := ComputeImportFingerprint(accID, "pending", nil, txTime, -50000, "RUB", tc.pD)
					var pMp, sMp *string
					if tc.pM != "" {
						pMp = sptr(tc.pM)
					}
					if tc.sM != "" {
						sMp = sptr(tc.sM)
					}
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.bank_transactions (
							id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
							amount_minor, currency, account_amount_minor, account_currency,
							booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
						) VALUES ($1,$2,$3,$4,1,-50000,'RUB',-50000,'RUB','pending','purchase',$5,$6,$7,'*1234')
					`, pID, famID, accID, fp, txTime, pMp, tc.pD); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
						VALUES ($1,$2,$3,$4,-50000,'RUB','expense',$5,'household',$6,FALSE,FALSE)
					`, uuid.New(), famID, pID, accID, usrID, txTime); err != nil {
						return err
					}

					staged, err := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{
						{
							RowIndex:           1,
							TransactionTime:    txTime,
							SettledTime:        &settledTime,
							AmountMinor:        -50000,
							Currency:           "RUB",
							AccountAmountMinor: -50000,
							AccountCurrency:    "RUB",
							OperationType:      "purchase",
							BookingStatus:      "posted",
							MerchantName:       sMp,
							RawDescription:     tc.sD,
							CardMask:           sptr("*1234"),
						},
					})
					if err != nil {
						return err
					}
					if staged[0].ResolutionAction == ResolutionActionApplySettlement || staged[0].DuplicateStatus == DuplicateStatusSettlementUpdate {
						t.Fatalf("FINDING-6B10-002 REGRESSION [%s]: auto-settled unrelated merchants! status=%s action=%s matched=%v",
							tc.name, staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID)
					}
					// Verify pending transaction remained completely untouched
					var status string
					_ = tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id = $1`, pID).Scan(&status)
					if status != "pending" {
						t.Fatalf("pending hold mutated unexpectedly: status=%s", status)
					}
					return nil
				})
				if err != nil {
					t.Fatalf("case %s failed: %v", tc.name, err)
				}
			})
		}

		// Positive control: pure numeric exact match ("585" vs "585") without conflicting tokens DOES auto-settle
		t.Run("PositiveControl_PureNumericExact_585", func(t *testing.T) {
			famID, usrID, accID := setupStatementTenantFixture(t)
			err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
				pID := uuid.New()
				fp := ComputeImportFingerprint(accID, "pending", nil, txTime, -50000, "RUB", "585")
				_, _ = tx.Exec(ctx, `INSERT INTO public.bank_transactions (id, family_id, account_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask) VALUES ($1,$2,$3,$4,1,-50000,'RUB',-50000,'RUB','pending','purchase',$5,'585','585','*1234')`, pID, famID, accID, fp, txTime)
				_, _ = tx.Exec(ctx, `INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1,$2,$3,$4,-50000,'RUB','expense',$5,'household',$6,FALSE,FALSE)`, uuid.New(), famID, pID, accID, usrID, txTime)
				staged, err := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{
					{
						RowIndex: 1, TransactionTime: txTime, SettledTime: &settledTime,
						AmountMinor: -50000, Currency: "RUB", AccountAmountMinor: -50000, AccountCurrency: "RUB",
						OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("585"), RawDescription: "585", CardMask: sptr("*1234"),
					},
				})
				if err != nil {
					return err
				}
				if staged[0].ResolutionAction != ResolutionActionApplySettlement || staged[0].MatchedExistingTxID == nil || *staged[0].MatchedExistingTxID != pID {
					t.Fatalf("expected exact numeric merchant 585 to auto-settle, got %s/%s matched=%v", staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("positive control failed: %v", err)
			}
		})
	})
}

// -----------------------------------------------------------------------------
// Stage 6B.11 / FINDING-6B10-004:
// Global parent->child lock ordering (zero AB-BA deadlocks), post-increment audit
// revision correctness, user attribution, and rollback preservation.
// -----------------------------------------------------------------------------
func TestStage6B11_Finding004_LockOrderingConcurrencyAndAuditRevision(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	adminPool, err := pgxpool.New(context.Background(), getPGConnString())
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	ctx := context.Background()
	svc := NewService(appPool, testCryptoKey, NewDefaultParserRegistry())
	txTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	// 1. Audit Revision Accuracy on UpdateStagedRow & ResolveStagedTransactionAsUser + Rollback Preservation
	t.Run("AuditRevisionPostIncrement_AndRollbackPreservation", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)
		docID, bID, rID, pendID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

		// Seed pending tx + approved batch (rev=1, approved_rev=1, status='approved')
		pTx, _ := adminPool.Begin(ctx)
		_, _ = pTx.Exec(ctx, `INSERT INTO public.bank_transactions (id, family_id, account_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, raw_description) VALUES ($1,$2,$3,$4,1,-1000,'RUB',-1000,'RUB','pending','purchase',$5,'Hold')`, pendID, famID, accID, ComputeImportFingerprint(accID, "pending", nil, txTime, -1000, "RUB", "Hold"), txTime)
		_, _ = pTx.Exec(ctx, `INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1,$2,$3,$4,-1000,'RUB','expense',$5,'household',$6,FALSE,FALSE)`, uuid.New(), famID, pendID, accID, usrID, txTime)
		_, _ = pTx.Exec(ctx, `INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1,$2,$3,'rev.csv',10,$4,'text/csv','enc')`, docID, famID, usrID, strings.Repeat("a", 64))
		_, _ = pTx.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision, approved_batch_revision, approved_by_user_id, approved_at) VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','approved','reconciled',1,1,$5,NOW())`, bID, famID, accID, docID, usrID)
		_, _ = pTx.Exec(ctx, `INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ($1,$2,$3,$4,1,$5,-1000,'RUB',-1000,'RUB','cancelled','purchase','Hold',$6,'new','skip_cancelled')`, rID, famID, bID, accID, txTime, strings.Repeat("b", 64))
		if err := pTx.Commit(ctx); err != nil {
			t.Fatalf("seed failed: %v", err)
		}

		// Failed mutation (cannot commit cancelled) MUST roll back without incrementing revision or revoking approval!
		badCommit := ResolutionActionCommit
		if _, err := svc.UpdateStagedRow(ctx, famID, usrID, bID, rID, UpdateStagedRowRequest{ResolutionAction: &badCommit}); err == nil {
			t.Fatalf("expected ErrCannotCommitCancelled")
		}
		var revAfterFail int
		var appRevAfterFail *int
		var statusAfterFail string
		_ = adminPool.QueryRow(ctx, `SELECT batch_revision, approved_batch_revision, status FROM public.statement_import_batches WHERE id = $1`, bID).Scan(&revAfterFail, &appRevAfterFail, &statusAfterFail)
		if revAfterFail != 1 || appRevAfterFail == nil || *appRevAfterFail != 1 || statusAfterFail != BatchStatusApproved {
			t.Fatalf("failed UpdateStagedRow mutated batch revision/approval: rev=%d appRev=%v status=%s", revAfterFail, appRevAfterFail, statusAfterFail)
		}

		// Valid UpdateStagedRow -> release_pending: MUST log post-increment rev=2, approved_rev=NULL, status='staged', user_id=usrID!
		actRel := ResolutionActionReleasePending
		if _, err := svc.UpdateStagedRow(ctx, famID, usrID, bID, rID, UpdateStagedRowRequest{
			ResolutionAction:    &actRel,
			MatchedExistingTxID: &pendID,
		}); err != nil {
			t.Fatalf("UpdateStagedRow release_pending failed: %v", err)
		}
		var auditRev int
		var auditAppRev *int
		var auditStatus string
		var auditUserID *uuid.UUID
		if err := adminPool.QueryRow(ctx, `
			SELECT (new_values->>'batch_revision')::INT,
			       (new_values->>'approved_batch_revision')::INT,
			       new_values->>'batch_status',
			       user_id
			FROM public.audit_logs
			WHERE entity_id = $1 AND action = 'cancellation_decision_recorded'
			ORDER BY created_at DESC LIMIT 1
		`, rID).Scan(&auditRev, &auditAppRev, &auditStatus, &auditUserID); err != nil {
			t.Fatalf("query audit log failed: %v", err)
		}
		if auditRev != 2 || auditAppRev != nil || auditStatus != BatchStatusStaged || auditUserID == nil || *auditUserID != usrID {
			t.Fatalf("FINDING-6B10-004B REGRESSION: audit metadata mismatch: rev=%d appRev=%v status=%s user=%v (want 2, nil, staged, %s)",
				auditRev, auditAppRev, auditStatus, auditUserID, usrID)
		}

		// ResolveStagedTransactionAsUser -> skip_cancelled: rev=3, user_id=usrID
		if err := svc.ResolveStagedTransactionAsUser(ctx, famID, usrID, rID, ResolutionActionSkipCancelled); err != nil {
			t.Fatalf("ResolveStagedTransactionAsUser failed: %v", err)
		}
		var rev3 int
		var user3 *uuid.UUID
		_ = adminPool.QueryRow(ctx, `
			SELECT (new_values->>'batch_revision')::INT, user_id
			FROM public.audit_logs
			WHERE entity_id = $1 AND action = 'cancellation_decision_recorded'
			ORDER BY created_at DESC LIMIT 1
		`, rID).Scan(&rev3, &user3)
		if rev3 != 3 || user3 == nil || *user3 != usrID {
			t.Fatalf("ResolveStagedTransactionAsUser audit mismatch: rev=%d user=%v (want 3, %s)", rev3, user3, usrID)
		}

		// System ResolveStagedTransaction -> release_pending: rev=4, user_id=NULL (never spoofs user!)
		if err := svc.ResolveStagedTransaction(ctx, famID, rID, ResolutionActionReleasePending); err != nil {
			t.Fatalf("ResolveStagedTransaction failed: %v", err)
		}
		var rev4 int
		var user4 *uuid.UUID
		_ = adminPool.QueryRow(ctx, `
			SELECT (new_values->>'batch_revision')::INT, user_id
			FROM public.audit_logs
			WHERE entity_id = $1 AND action = 'cancellation_decision_recorded'
			ORDER BY created_at DESC LIMIT 1
		`, rID).Scan(&rev4, &user4)
		if rev4 != 4 || user4 != nil {
			t.Fatalf("ResolveStagedTransaction system audit mismatch: rev=%d user=%v (want 4, nil)", rev4, user4)
		}
	})

	// 2. Multi-Session Concurrency Stress: ResolveStagedTransaction & UpdateStagedRow concurrent with Archival
	//    + Same-batch & cross-batch concurrent mutations + Promotion concurrent with revision mutation
	t.Run("ConcurrentMutationsAndArchival_ZeroDeadlocks", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)
		docID := uuid.New()
		_, _ = adminPool.Exec(ctx, `INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1,$2,$3,'conc.csv',10,$4,'text/csv','enc')`, docID, famID, usrID, strings.Repeat("c", 64))

		// Seed 2 active batches (b1 with 2 staged rows, b2 with 1 staged row)
		b1, b2 := uuid.New(), uuid.New()
		r1a, r1b, r2a := uuid.New(), uuid.New(), uuid.New()
		_, _ = adminPool.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status) VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','staged','reconciled'), ($5,$2,$3,$4,'tbank_csv_v1','1.0.0','staged','reconciled')`, b1, famID, accID, docID, b2)
		_, _ = adminPool.Exec(ctx, `
			INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action)
			VALUES ($1,$2,$3,$4,1,$5,-1000,'RUB',-1000,'RUB','posted','purchase','R1A',$6,'new','commit'),
			       ($7,$2,$3,$4,2,$5,-1100,'RUB',-1100,'RUB','posted','purchase','R1B',$8,'new','commit'),
			       ($9,$2,$10,$4,1,$5,-1200,'RUB',-1200,'RUB','posted','purchase','R2A',$11,'new','commit')
		`, r1a, famID, b1, accID, txTime, strings.Repeat("1", 64), r1b, strings.Repeat("2", 64), r2a, b2, strings.Repeat("3", 64))

		// Run 10 rounds of concurrent ResolveStagedTransaction + UpdateStagedRow + cross-batch UpdateStagedRow + Archival!
		// Archival executes on committed rows (none exist -> returns 0 after acquiring SHARE ROW EXCLUSIVE locks).
		// Under canonical parent->child lock order, ZERO SQLSTATE 40P01 deadlocks may occur!
		var wg sync.WaitGroup
		errCh := make(chan error, 60)

		for iter := 0; iter < 10; iter++ {
			wg.Add(4)
			go func() {
				defer wg.Done()
				if err := svc.ResolveStagedTransaction(ctx, famID, r1a, ResolutionActionCommit); err != nil {
					errCh <- fmt.Errorf("ResolveStagedTransaction: %w", err)
				}
			}()
			go func() {
				defer wg.Done()
				act := ResolutionActionCommit
				if _, err := svc.UpdateStagedRow(ctx, famID, usrID, b1, r1b, UpdateStagedRowRequest{ResolutionAction: &act}); err != nil {
					errCh <- fmt.Errorf("UpdateStagedRow b1: %w", err)
				}
			}()
			go func() {
				defer wg.Done()
				act := ResolutionActionCommit
				if _, err := svc.UpdateStagedRow(ctx, famID, usrID, b2, r2a, UpdateStagedRowRequest{ResolutionAction: &act}); err != nil {
					errCh <- fmt.Errorf("UpdateStagedRow b2: %w", err)
				}
			}()
			go func() {
				defer wg.Done()
				var archived int
				if err := adminPool.QueryRow(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS')`).Scan(&archived); err != nil {
					// Active-batch error from another parallel test is irrelevant; ONLY a deadlock (40P01) is a failure here!
					if strings.Contains(err.Error(), "40P01") || strings.Contains(strings.ToLower(err.Error()), "deadlock") {
						errCh <- fmt.Errorf("DEADLOCK in archival: %w", err)
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)

		for e := range errCh {
			t.Fatalf("FINDING-6B10-004A CONCURRENCY FAILURE: %v", e)
		}

		// Verify exact revision increments on b1 (1 initial + 10 Resolve + 10 Update = 21) and b2 (1 + 10 = 11)
		var rev1, rev2 int
		_ = adminPool.QueryRow(ctx, `SELECT batch_revision FROM public.statement_import_batches WHERE id = $1`, b1).Scan(&rev1)
		_ = adminPool.QueryRow(ctx, `SELECT batch_revision FROM public.statement_import_batches WHERE id = $1`, b2).Scan(&rev2)
		if rev1 != 21 || rev2 != 11 {
			t.Fatalf("unexpected concurrent batch revisions: b1=%d (want 21), b2=%d (want 11)", rev1, rev2)
		}

		// Promotion concurrent with revision mutation on b2: approve b2, then race PromoteBatch vs UpdateStagedRow
		if _, err := svc.ApproveBatch(ctx, famID, usrID, b2, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve b2 failed: %v", err)
		}
		var pErr, uErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, pErr = svc.PromoteBatch(ctx, famID, usrID, b2)
		}()
		go func() {
			defer wg.Done()
			act := ResolutionActionSkipDuplicate
			_, uErr = svc.UpdateStagedRow(ctx, famID, usrID, b2, r2a, UpdateStagedRowRequest{ResolutionAction: &act})
		}()
		wg.Wait()
		// Exactly one must win cleanly: either Promote won (uErr = ErrBatchAlreadyCommitted) OR Update won (pErr = ErrBatchNotApproved / ErrRevisionMismatch)!
		if pErr == nil && uErr == nil {
			t.Fatalf("INVARIANT VIOLATION: both PromoteBatch and concurrent UpdateStagedRow succeeded on the same batch!")
		}
		if (pErr != nil && strings.Contains(pErr.Error(), "40P01")) || (uErr != nil && strings.Contains(uErr.Error(), "40P01")) {
			t.Fatalf("DEADLOCK between PromoteBatch and UpdateStagedRow: pErr=%v uErr=%v", pErr, uErr)
		}
	})
}

// -----------------------------------------------------------------------------
// Stage 6B.11 / FINDING-6B10-006:
// Duplicate last-4 active cards fail closed on NULL incoming mask, AND all
// matching queries propagate DB errors fail-closed (never silently fall through).
// -----------------------------------------------------------------------------
func TestStage6B11_Finding006_DuplicateLast4CardsAndFailClosedQueryErrors(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()
	txTime := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)

	// 1. Two active cards with IDENTICAL last-4 digits (*1234 MIR and *1234 VISA) + NULL incoming mask -> manual review!
	t.Run("DuplicateLast4ActiveCards_NullMaskFailsClosed", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)
		err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.cards (id, family_id, account_id, owner_user_id, masked_pan, display_name, payment_system, is_primary, status)
				VALUES ($1,$2,$3,$4,'*1234','Mir 1234','MIR',TRUE,'ACTIVE'),
				       ($5,$2,$3,$4,'*1234','Visa 1234','VISA',FALSE,'ACTIVE')
			`, uuid.New(), famID, accID, usrID, uuid.New()); err != nil {
				return err
			}
			pID := uuid.New()
			fp := ComputeImportFingerprint(accID, "pending", nil, txTime, -18000, "RUB", "Corner Bakery")
			if _, err := tx.Exec(ctx, `INSERT INTO public.bank_transactions (id, family_id, account_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask) VALUES ($1,$2,$3,$4,1,-18000,'RUB',-18000,'RUB','pending','purchase',$5,'Corner Bakery','Corner Bakery','*1234')`, pID, famID, accID, fp, txTime); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1,$2,$3,$4,-18000,'RUB','expense',$5,'household',$6,FALSE,FALSE)`, uuid.New(), famID, pID, accID, usrID, txTime); err != nil {
				return err
			}

			staged, err := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{
				{
					RowIndex: 1, TransactionTime: txTime, SettledTime: &settledTime,
					AmountMinor: -18000, Currency: "RUB", AccountAmountMinor: -18000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted",
					MerchantName: sptr("Corner Bakery"), RawDescription: "Corner Bakery", CardMask: nil,
				},
			})
			if err != nil {
				return err
			}
			if staged[0].DuplicateStatus != DuplicateStatusPotential || staged[0].ResolutionAction != ResolutionActionPending || staged[0].MatchedExistingTxID != nil {
				t.Fatalf("FINDING-6B10-006A REGRESSION: duplicate last-4 active cards auto-settled NULL mask! got %s/%s matched=%v",
					staged[0].DuplicateStatus, staged[0].ResolutionAction, staged[0].MatchedExistingTxID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("duplicate last-4 test failed: %v", err)
		}
	})

	// 2. Fail-closed DB query error propagation in accountHasMultipleCards & MatchStagedRows
	t.Run("DatabaseErrorsFailClosed_NeverSwallowed", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)

		// Put a transaction into aborted state (25P02) so every query returns a real PostgreSQL error
		err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			// Intentionally force aborted transaction state
			_, _ = tx.Exec(ctx, `SELECT 1 / 0`)

			// accountHasMultipleCards MUST return an error (NOT false, nil!)
			if _, multiErr := accountHasMultipleCards(ctx, tx, famID, accID, nil); multiErr == nil {
				t.Fatalf("FINDING-6B10-006B REGRESSION: accountHasMultipleCards swallowed DB error and returned nil!")
			}

			// MatchStagedRows MUST return an error on posted, cancelled, and external_id rows!
			for _, tc := range []struct {
				name string
				row  StagedRowDTO
			}{
				{"PostedRow", StagedRowDTO{RowIndex: 1, TransactionTime: txTime, AmountMinor: -100, Currency: "RUB", AccountAmountMinor: -100, AccountCurrency: "RUB", BookingStatus: "posted", OperationType: "purchase", RawDescription: "ErrTest"}},
				{"CancelledRow", StagedRowDTO{RowIndex: 1, TransactionTime: txTime, AmountMinor: -100, Currency: "RUB", AccountAmountMinor: -100, AccountCurrency: "RUB", BookingStatus: "cancelled", OperationType: "purchase", RawDescription: "ErrTest"}},
				{"ExternalIDRow", StagedRowDTO{RowIndex: 1, SourceExternalID: sptr("EXT-ERR"), TransactionTime: txTime, AmountMinor: -100, Currency: "RUB", AccountAmountMinor: -100, AccountCurrency: "RUB", BookingStatus: "posted", OperationType: "purchase", RawDescription: "ErrTest"}},
			} {
				if _, matchErr := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{tc.row}); matchErr == nil {
					t.Fatalf("FINDING-6B10-006B REGRESSION: MatchStagedRows(%s) swallowed DB error!", tc.name)
				}
			}
			return nil
		})
		// Transaction rollback/commit returns error because tx was intentionally aborted — that's expected
		_ = err

		// Also verify cancelled context fails closed immediately
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		err = database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			_, matchErr := MatchStagedRows(canceledCtx, tx, famID, accID, uuid.New(), []StagedRowDTO{
				{RowIndex: 1, TransactionTime: txTime, AmountMinor: -100, Currency: "RUB", AccountAmountMinor: -100, AccountCurrency: "RUB", BookingStatus: "posted", OperationType: "purchase", RawDescription: "CtxCancel"},
			})
			if matchErr == nil {
				t.Fatalf("expected MatchStagedRows with canceled context to return error")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("canceled context wrapper failed: %v", err)
		}
	})

	// 3. Raw PAN in CSV UploadAndStage rejected without leaking raw PAN
	t.Run("RawPAN_RejectedWithoutLeak", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)
		svc := NewService(appPool, testCryptoKey, NewDefaultParserRegistry())
		header := `"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма в валюте счёта";"Валюта счёта";"Кэшбэк";"Категория";"MCC";"Описание";"Бонусы (включая кэшбэк)";"Округление на инвесткопилку";"Сумма операции с округлением"`
		rawPAN := "4242111122223333"
		csv := stringsJoin(header,
			`"Primary Checking";"20.11.2026 14:00:00";"20.11.2026 14:00:00";"`+rawPAN+`";"OK";"-100.00";"RUB";"-100.00";"RUB";"0";"Кофе";"5814";"Shop A";"0";"0";"100.00"`,
		)
		_, err := svc.UploadAndStage(ctx, famID, usrID, accID, "pan.csv", bytes.NewReader([]byte(csv)), int64(len(csv)), nil)
		if err == nil {
			t.Fatalf("expected raw PAN in CSV UploadAndStage to be rejected")
		}
		if strings.Contains(err.Error(), rawPAN) {
			t.Fatalf("SECURITY VIOLATION: error message leaked raw PAN: %v", err)
		}
	})
}
