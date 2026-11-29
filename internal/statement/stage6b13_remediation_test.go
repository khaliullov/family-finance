package statement

import (
	"context"
	"encoding/json"
	"errors"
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
// Stage 6B.13 / FINDING-6B12-001:
// Unicode normalization (NFC/NFD Cyrillic Ё/Й + Latin diacritics) and blocking
// accented generic category words from bypassing settlement eligibility.
// -----------------------------------------------------------------------------
func TestStage6B13_Finding001_UnicodeNormalizationAndCategoryBypass(t *testing.T) {
	// 1. Canonicalization & Tokenizer Consistency across NFC/NFD, Latin accents, Cyrillic, digits
	t.Run("CanonicalUnicodeAndTokenizerConsistency", func(t *testing.T) {
		// All listed accented Latin characters must fold cleanly to ASCII base letters
		accentPairs := [][2]string{
			{"Á", "a"}, {"á", "a"}, {"À", "a"}, {"à", "a"}, {"Â", "a"}, {"â", "a"}, {"Ä", "a"}, {"ä", "a"},
			{"É", "e"}, {"é", "e"}, {"È", "e"}, {"è", "e"}, {"Ê", "e"}, {"ê", "e"}, {"Ë", "e"}, {"ë", "e"},
			{"Í", "i"}, {"í", "i"}, {"Ì", "i"}, {"ì", "i"}, {"Î", "i"}, {"î", "i"}, {"Ï", "i"}, {"ï", "i"},
			{"Ó", "o"}, {"ó", "o"}, {"Ò", "o"}, {"ò", "o"}, {"Ô", "o"}, {"ô", "o"}, {"Ö", "o"}, {"ö", "o"},
			{"Ú", "u"}, {"ú", "u"}, {"Ù", "u"}, {"ù", "u"}, {"Û", "u"}, {"û", "u"}, {"Ü", "u"}, {"ü", "u"},
			{"Ñ", "n"}, {"ñ", "n"}, {"Ç", "c"}, {"ç", "c"},
			{"Caf\u00e9", "cafe"}, {"Cafe\u0301", "cafe"}, {"Cafè", "cafe"}, {"Cafê", "cafe"}, {"Cafë", "cafe"},
		}
		for _, pair := range accentPairs {
			got := CanonicalizeUnicodeForMatching(pair[0])
			if got != pair[1] {
				t.Fatalf("CanonicalizeUnicodeForMatching(%q) = %q, want %q", pair[0], got, pair[1])
			}
		}

		// NFC and NFD equivalents MUST yield identical tokens across ALL wrappers
		equivCases := []struct {
			name    string
			a, b    string
			wantSig map[string]struct{}
			wantAll map[string]struct{}
		}{
			{"Cafe_NFC_vs_NFD", "Caf\u00e9", "Cafe\u0301", map[string]struct{}{}, map[string]struct{}{"cafe": {}}},
			{"CafePushkin_NFC_vs_NFD", "Caf\u00e9 Pushkin", "Cafe\u0301 Pushkin", map[string]struct{}{"pushkin": {}}, map[string]struct{}{"cafe": {}, "pushkin": {}}},
			{"Elka_NFC_vs_NFD", "\u0401лка", "\u0415\u0308лка", map[string]struct{}{"elka": {}}, map[string]struct{}{"elka": {}}},
			{"Yogurt_NFC_vs_NFD", "\u0419огурт", "\u0418\u0306огурт", map[string]struct{}{"yogurt": {}}, map[string]struct{}{"yogurt": {}}},
			{"Wildberries_NFC_vs_NFD", "Вайлдберриз", "Ваи\u0306лдберриз", map[string]struct{}{"vayldberriz": {}}, map[string]struct{}{"vayldberriz": {}}},
			{"Hotel_Accented", "H\u00f4tel Ritz", "Ho\u0302tel Ritz", map[string]struct{}{"ritz": {}}, map[string]struct{}{"hotel": {}, "ritz": {}}},
			{"MixedCyrLatDigits_NFD", "А585 \u0415\u0308лка 000585", "А585 \u0401лка 000585", map[string]struct{}{"a585": {}, "elka": {}, "000585": {}}, map[string]struct{}{"a585": {}, "elka": {}, "000585": {}}},
			{"DigitsAndPunct", "585 36.6 24/7 A585", "585, 36.6 / 24-7 (A585)", map[string]struct{}{"585": {}, "36": {}, "24": {}, "a585": {}}, map[string]struct{}{"585": {}, "36": {}, "24": {}, "a585": {}}},
		}
		for _, tc := range equivCases {
			t.Run(tc.name, func(t *testing.T) {
				sigA, sigB := TokenizeSignificantMerchant(tc.a), TokenizeSignificantMerchant(tc.b)
				allA, allB := AllTokensExtract(tc.a), AllTokensExtract(tc.b)
				tokA, tokB := TokenizeMerchant(tc.a), TokenizeMerchant(tc.b)
				infoA, infoB := ExtractSignificantTokenInfos(tc.a), ExtractSignificantTokenInfos(tc.b)

				if !reflect.DeepEqual(sigA, tc.wantSig) || !reflect.DeepEqual(sigB, tc.wantSig) {
					t.Fatalf("TokenizeSignificantMerchant mismatch: A=%v B=%v want=%v", sigA, sigB, tc.wantSig)
				}
				if !reflect.DeepEqual(allA, tc.wantAll) || !reflect.DeepEqual(allB, tc.wantAll) {
					t.Fatalf("AllTokensExtract mismatch: A=%v B=%v want=%v", allA, allB, tc.wantAll)
				}
				if !reflect.DeepEqual(tokA, tokB) {
					t.Fatalf("TokenizeMerchant NFC/NFD diverged: A=%v B=%v", tokA, tokB)
				}
				if !reflect.DeepEqual(infoA, infoB) {
					t.Fatalf("ExtractSignificantTokenInfos NFC/NFD diverged: A=%+v B=%+v", infoA, infoB)
				}
			})
		}

		// Verify exact Stage 6B.12 reproduction: EvaluateMerchantMatch("Café", "Café", "Café Pushkin", "Café Pushkin")
		for _, pair := range [][2]string{
			{"Caf\u00e9", "Caf\u00e9 Pushkin"},
			{"Cafe\u0301", "Caf\u00e9 Pushkin"},
			{"Caf\u00e9", "Cafe\u0301 Pushkin"},
			{"Cafè", "Cafè Pushkin"},
			{"Hôtel", "Hôtel Ritz"},
		} {
			ev := EvaluateMerchantMatch(sptr(pair[0]), pair[0], sptr(pair[1]), pair[1])
			if ev.AutoSettleEligible || ev.Classification >= MerchantProbableMatch {
				t.Fatalf("FINDING-6B12-001 REGRESSION: (%q vs %q) produced %+v (must not be auto-settle eligible)", pair[0], pair[1], ev)
			}
		}

		// Positive NFC vs NFD controls must be MerchantExactMatch and AutoSettleEligible=true
		for _, pair := range [][2]string{
			{"Caf\u00e9 Pushkin", "Cafe\u0301 Pushkin"},
			{"\u0401лка", "\u0415\u0308лка"},
			{"\u0419огурт", "\u0418\u0306огурт"},
		} {
			ev := EvaluateMerchantMatch(sptr(pair[0]), pair[0], sptr(pair[1]), pair[1])
			if ev.Classification != MerchantExactMatch || !ev.AutoSettleEligible {
				t.Fatalf("expected NFC/NFD identical merchant (%q vs %q) to be MerchantExactMatch+AutoSettleEligible, got %+v", pair[0], pair[1], ev)
			}
		}
	})

	// 2. Downstream PostgreSQL Staging & Settlement Pipeline Tests for Unicode NFC/NFD & Accented Category Bypass
	t.Run("DownstreamSettlement_UnicodeAndAccentedCategory", func(t *testing.T) {
		appPool := getAppPool(t)
		defer appPool.Close()
		ctx := context.Background()
		txTime := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
		settledTime := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)

		runDownstream := func(t *testing.T, pM, pD, sM, sD string) StagedBankTransaction {
			t.Helper()
			famID, usrID, accID := setupStatementTenantFixture(t)
			var out StagedBankTransaction
			err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
				pID := uuid.New()
				fp := ComputeImportFingerprint(accID, "pending", nil, txTime, -45000, "RUB", pD)
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.bank_transactions (
						id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
						amount_minor, currency, account_amount_minor, account_currency,
						booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
					) VALUES ($1,$2,$3,$4,1,-45000,'RUB',-45000,'RUB','pending','purchase',$5,$6,$7,'*1234')
				`, pID, famID, accID, fp, txTime, sptr(pM), pD); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
					VALUES ($1,$2,$3,$4,-45000,'RUB','expense',$5,'household',$6,FALSE,FALSE)
				`, uuid.New(), famID, pID, accID, usrID, txTime); err != nil {
					return err
				}
				staged, err := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{
					{
						RowIndex: 1, TransactionTime: txTime, SettledTime: &settledTime,
						AmountMinor: -45000, Currency: "RUB", AccountAmountMinor: -45000, AccountCurrency: "RUB",
						BookingStatus: "posted", OperationType: "purchase",
						MerchantName: sptr(sM), RawDescription: sD, CardMask: sptr("*1234"),
					},
				})
				if err != nil {
					return err
				}
				out = staged[0]
				return nil
			})
			if err != nil {
				t.Fatalf("downstream match failed: %v", err)
			}
			return out
		}

		// Accented generic category word MUST NOT auto-settle against distinct merchant
		for _, tc := range []struct {
			name       string
			pM, pD     string
			sM, sD     string
			wantSettle bool
		}{
			{"NFC_Cafe_vs_CafePushkin_Blocked", "Caf\u00e9 Pushkin", "Caf\u00e9 Pushkin", "Caf\u00e9", "Caf\u00e9", false},
			{"NFD_Cafe_vs_NFC_CafePushkin_Blocked", "Caf\u00e9 Pushkin", "Caf\u00e9 Pushkin", "Cafe\u0301", "Cafe\u0301", false},
			{"NFC_Cafe_vs_NFD_CafePushkin_Blocked", "Cafe\u0301 Pushkin", "Cafe\u0301 Pushkin", "Caf\u00e9", "Caf\u00e9", false},
			{"Accented_Hotel_vs_HotelRitz_Blocked", "H\u00f4tel Ritz", "H\u00f4tel Ritz", "H\u00f4tel", "H\u00f4tel", false},
			{"SafeControl_NFC_vs_NFD_CafePushkin_Settles", "Caf\u00e9 Pushkin", "Caf\u00e9 Pushkin", "Cafe\u0301 Pushkin", "Cafe\u0301 Pushkin", true},
			{"SafeControl_NFC_vs_NFD_Elka_Settles", "\u0401лка", "\u0401лка", "\u0415\u0308лка", "\u0415\u0308лка", true},
			{"SafeControl_NFC_vs_NFD_Yogurt_Settles", "\u0419огурт", "\u0419огурт", "\u0418\u0306огурт", "\u0418\u0306огурт", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st := runDownstream(t, tc.pM, tc.pD, tc.sM, tc.sD)
				gotSettle := st.ResolutionAction == ResolutionActionApplySettlement
				if gotSettle != tc.wantSettle {
					t.Fatalf("[%s] got apply_settlement=%v (%s/%s matched=%v), want %v",
						tc.name, gotSettle, st.DuplicateStatus, st.ResolutionAction, st.MatchedExistingTxID, tc.wantSettle)
				}
			})
		}
	})
}

// -----------------------------------------------------------------------------
// Stage 6B.13 / FINDING-6B12-002:
// Priority 1 claimed-target tracking (duplicate incoming external_ids targeting
// the same pending hold) AND pending-to-pending same external_id with same vs
// changed fingerprint + end-to-end approval & promotion verification.
// -----------------------------------------------------------------------------
func TestStage6B13_Finding002_Priority1DuplicateExternalIDAndPendingUpdate(t *testing.T) {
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
	settledTime := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	seedPendingWithExtID := func(t *testing.T, famID, usrID, accID uuid.UUID, extID string, amount int64, desc string) uuid.UUID {
		t.Helper()
		pID := uuid.New()
		fp := ComputeImportFingerprint(accID, "pending", nil, txTime, amount, "RUB", desc)
		tx, err := adminPool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin seed failed: %v", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, raw_description, card_mask
			) VALUES ($1,$2,$3,$4,$5,1,$6,'RUB',$6,'RUB','pending','purchase',$7,$8,'*1234')
		`, pID, famID, accID, extID, fp, amount, txTime, desc); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("insert pending failed: %v", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
			VALUES ($1,$2,$3,$4,$5,'RUB','expense',$6,'household',$7,FALSE,FALSE)
		`, uuid.New(), famID, pID, accID, amount, usrID, txTime); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("insert accounting entry failed: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit pending seed failed: %v", err)
		}
		return pID
	}

	// Cases 1, 2, 3, 6, 9, 10: Two & three posted rows sharing EXT-P1 + claimed followed by cancelled + approval & promotion!
	t.Run("DuplicateIncomingRowsTargetingSamePendingExternalID", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)
		pID := seedPendingWithExtID(t, famID, usrID, accID, "EXT-P1", -30000, "Nordic Shop")

		var staged3 []StagedBankTransaction
		bID, dID := uuid.New(), uuid.New()
		err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			var err error
			staged3, err = MatchStagedRows(ctx, tx, famID, accID, bID, []StagedRowDTO{
				{RowIndex: 1, SourceExternalID: sptr("EXT-P1"), CardMask: sptr("*1234"), TransactionTime: txTime, SettledTime: &settledTime, AmountMinor: -30000, Currency: "RUB", AccountAmountMinor: -30000, AccountCurrency: "RUB", BookingStatus: "posted", OperationType: "purchase", RawDescription: "Nordic Shop"},
				{RowIndex: 2, SourceExternalID: sptr("EXT-P1"), CardMask: sptr("*1234"), TransactionTime: txTime, SettledTime: &settledTime, AmountMinor: -30000, Currency: "RUB", AccountAmountMinor: -30000, AccountCurrency: "RUB", BookingStatus: "posted", OperationType: "purchase", RawDescription: "Nordic Shop"},
				{RowIndex: 3, SourceExternalID: sptr("EXT-P1"), CardMask: sptr("*1234"), TransactionTime: txTime, SettledTime: &settledTime, AmountMinor: -30000, Currency: "RUB", AccountAmountMinor: -30000, AccountCurrency: "RUB", BookingStatus: "cancelled", OperationType: "purchase", RawDescription: "Nordic Shop"},
			})
			if err != nil {
				return err
			}
			// Persist batch & staged rows to verify downstream ApproveBatch + PromoteBatch
			if _, err := tx.Exec(ctx, `INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1,$2,$3,'p1.csv',10,repeat('1',64),'text/csv','enc')`, dID, famID, usrID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status) VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','staged','reconciled')`, bID, famID, accID, dID); err != nil {
				return err
			}
			return svc.repo.InsertStagedTransactions(ctx, tx, staged3)
		})
		if err != nil {
			t.Fatalf("staging 3 rows failed: %v", err)
		}

		// Row 1 claims P1
		if staged3[0].DuplicateStatus != DuplicateStatusSettlementUpdate || staged3[0].ResolutionAction != ResolutionActionApplySettlement || staged3[0].MatchedExistingTxID == nil || *staged3[0].MatchedExistingTxID != pID {
			t.Fatalf("row 1 expected settlement_update/apply_settlement/%s, got %s/%s/%v", pID, staged3[0].DuplicateStatus, staged3[0].ResolutionAction, staged3[0].MatchedExistingTxID)
		}
		// Rows 2 & 3 MUST NOT claim P1 again -> potential_duplicate / pending / nil
		for idx := 1; idx <= 2; idx++ {
			if staged3[idx].DuplicateStatus != DuplicateStatusPotential || staged3[idx].ResolutionAction != ResolutionActionPending || staged3[idx].MatchedExistingTxID != nil {
				t.Fatalf("FINDING-6B12-002A REGRESSION: row %d claimed duplicate pending target! got %s/%s/%v",
					idx+1, staged3[idx].DuplicateStatus, staged3[idx].ResolutionAction, staged3[idx].MatchedExistingTxID)
			}
		}

		// ApproveBatch MUST reject while rows 2 & 3 remain pending review
		if _, err := svc.ApproveBatch(ctx, famID, usrID, bID, ApproveBatchRequest{}); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ErrUnresolvedStagedRows before review, got: %v", err)
		}

		// Resolve row 2 -> skip_duplicate, row 3 -> skip_cancelled, then approve & promote -> 1 settled posted tx, exact -30000 ledger sum!
		skipDup, skipCan := ResolutionActionSkipDuplicate, ResolutionActionSkipCancelled
		if _, err := svc.UpdateStagedRow(ctx, famID, usrID, bID, staged3[1].ID, UpdateStagedRowRequest{ResolutionAction: &skipDup}); err != nil {
			t.Fatalf("resolve row 2 failed: %v", err)
		}
		if _, err := svc.UpdateStagedRow(ctx, famID, usrID, bID, staged3[2].ID, UpdateStagedRowRequest{ResolutionAction: &skipCan}); err != nil {
			t.Fatalf("resolve row 3 failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, famID, usrID, bID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve batch failed: %v", err)
		}
		res, err := svc.PromoteBatch(ctx, famID, usrID, bID)
		if err != nil || res.TransactionsSettled != 1 || res.TransactionsSkipped != 2 || res.TransactionsCommitted != 0 {
			t.Fatalf("promote unexpected result: res=%+v err=%v", res, err)
		}

		var txCnt int
		var txStatus string
		var sumMinor int64
		_ = adminPool.QueryRow(ctx, `SELECT count(*), MAX(booking_status) FROM public.bank_transactions WHERE family_id = $1`, famID).Scan(&txCnt, &txStatus)
		_ = adminPool.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor), 0) FROM public.accounting_entries WHERE family_id = $1`, famID).Scan(&sumMinor)
		if txCnt != 1 || txStatus != "posted" || sumMinor != -30000 {
			t.Fatalf("ledger mismatch after Priority 1 settlement: cnt=%d status=%s sum=%d (want 1, posted, -30000)", txCnt, txStatus, sumMinor)
		}
	})

	// Cases 4, 5, 7, 8: Pending-to-pending same/changed fingerprint, different non-empty external_ids, empty external_id
	t.Run("PendingToPending_SameAndChangedFingerprint_AndDistinctIDs", func(t *testing.T) {
		famID, usrID, accID := setupStatementTenantFixture(t)
		pID := seedPendingWithExtID(t, famID, usrID, accID, "EXT-P1", -30000, "Nordic Shop")

		err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			// Case 4: Pending-to-pending, same EXT-P1, SAME fingerprint -> confirmed_duplicate / skip_duplicate
			stSame, err := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{
				{RowIndex: 1, SourceExternalID: sptr("EXT-P1"), TransactionTime: txTime, AmountMinor: -30000, Currency: "RUB", AccountAmountMinor: -30000, AccountCurrency: "RUB", BookingStatus: "pending", OperationType: "purchase", RawDescription: "Nordic Shop"},
			})
			if err != nil {
				return err
			}
			if stSame[0].DuplicateStatus != DuplicateStatusConfirmed || stSame[0].ResolutionAction != ResolutionActionSkipDuplicate || stSame[0].MatchedExistingTxID == nil || *stSame[0].MatchedExistingTxID != pID {
				t.Fatalf("pending-to-pending same fp expected confirmed_duplicate/skip_duplicate/%s, got %s/%s/%v", pID, stSame[0].DuplicateStatus, stSame[0].ResolutionAction, stSame[0].MatchedExistingTxID)
			}

			// Case 5: Pending-to-pending, same EXT-P1, CHANGED fingerprint -> potential_duplicate / pending / nil (NEVER new/commit!)
			stChanged, err := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{
				{RowIndex: 1, SourceExternalID: sptr("EXT-P1"), TransactionTime: txTime, AmountMinor: -31500, Currency: "RUB", AccountAmountMinor: -31500, AccountCurrency: "RUB", BookingStatus: "pending", OperationType: "purchase", RawDescription: "Nordic Shop Updated"},
			})
			if err != nil {
				return err
			}
			if stChanged[0].DuplicateStatus != DuplicateStatusPotential || stChanged[0].ResolutionAction != ResolutionActionPending || stChanged[0].MatchedExistingTxID != nil {
				t.Fatalf("FINDING-6B12-002B REGRESSION: pending-to-pending changed fp expected potential_duplicate/pending/nil, got %s/%s/%v",
					stChanged[0].DuplicateStatus, stChanged[0].ResolutionAction, stChanged[0].MatchedExistingTxID)
			}

			// Case 7: Different non-empty external_id EXT-P2 with IDENTICAL pending fingerprint -> new / commit (never merged!)
			stDistinct, err := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{
				{RowIndex: 1, SourceExternalID: sptr("EXT-P2"), TransactionTime: txTime, AmountMinor: -30000, Currency: "RUB", AccountAmountMinor: -30000, AccountCurrency: "RUB", BookingStatus: "pending", OperationType: "purchase", RawDescription: "Nordic Shop"},
			})
			if err != nil {
				return err
			}
			if stDistinct[0].DuplicateStatus != DuplicateStatusNew || stDistinct[0].ResolutionAction != ResolutionActionCommit || stDistinct[0].MatchedExistingTxID != nil {
				t.Fatalf("distinct EXT-P2 expected new/commit/nil, got %s/%s/%v", stDistinct[0].DuplicateStatus, stDistinct[0].ResolutionAction, stDistinct[0].MatchedExistingTxID)
			}

			// Case 8: Empty external_id with identical pending fingerprint -> deduplicates via Priority 2
			stEmpty, err := MatchStagedRows(ctx, tx, famID, accID, uuid.New(), []StagedRowDTO{
				{RowIndex: 1, SourceExternalID: nil, TransactionTime: txTime, AmountMinor: -30000, Currency: "RUB", AccountAmountMinor: -30000, AccountCurrency: "RUB", BookingStatus: "pending", OperationType: "purchase", RawDescription: "Nordic Shop"},
			})
			if err != nil {
				return err
			}
			if stEmpty[0].DuplicateStatus != DuplicateStatusConfirmed || stEmpty[0].ResolutionAction != ResolutionActionSkipDuplicate || stEmpty[0].MatchedExistingTxID == nil || *stEmpty[0].MatchedExistingTxID != pID {
				t.Fatalf("empty external_id same pending fp expected confirmed_duplicate/skip_duplicate/%s, got %s/%s/%v", pID, stEmpty[0].DuplicateStatus, stEmpty[0].ResolutionAction, stEmpty[0].MatchedExistingTxID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("pending-to-pending test failed: %v", err)
		}
	})
}

// -----------------------------------------------------------------------------
// Stage 6B.13 / FINDING-6B12-003:
// Exact before/after JSON verification in audit_logs (old_values vs new_values)
// on approved batch revision mutation + rollback + concurrency without deadlocks.
// -----------------------------------------------------------------------------
func TestStage6B13_Finding003_AuditOldNewBatchRevisionAndConcurrency(t *testing.T) {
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

	famID, usrID, accID := setupStatementTenantFixture(t)
	docID, bID, rID, pendID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	pTx, _ := adminPool.Begin(ctx)
	_, _ = pTx.Exec(ctx, `INSERT INTO public.bank_transactions (id, family_id, account_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, raw_description) VALUES ($1,$2,$3,$4,1,-1000,'RUB',-1000,'RUB','pending','purchase',$5,'AuditHold')`, pendID, famID, accID, ComputeImportFingerprint(accID, "pending", nil, txTime, -1000, "RUB", "AuditHold"), txTime)
	_, _ = pTx.Exec(ctx, `INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1,$2,$3,$4,-1000,'RUB','expense',$5,'household',$6,FALSE,FALSE)`, uuid.New(), famID, pendID, accID, usrID, txTime)
	_, _ = pTx.Exec(ctx, `INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1,$2,$3,'a13.csv',10,repeat('a',64),'text/csv','enc')`, docID, famID, usrID)
	_, _ = pTx.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision, approved_batch_revision, approved_by_user_id, approved_at) VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','approved','reconciled',1,1,$5,NOW())`, bID, famID, accID, docID, usrID)
	_, _ = pTx.Exec(ctx, `INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ($1,$2,$3,$4,1,$5,-1000,'RUB',-1000,'RUB','cancelled','purchase','AuditHold',repeat('b',64),'new','skip_cancelled')`, rID, famID, bID, accID, txTime)
	if err := pTx.Commit(ctx); err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	// 1. UpdateStagedRow on approved batch (rev=1, approved_rev=1, status='approved') -> release_pending
	actRel := ResolutionActionReleasePending
	if _, err := svc.UpdateStagedRow(ctx, famID, usrID, bID, rID, UpdateStagedRowRequest{
		ResolutionAction:    &actRel,
		MatchedExistingTxID: &pendID,
	}); err != nil {
		t.Fatalf("UpdateStagedRow failed: %v", err)
	}

	var oldJSONBytes, newJSONBytes []byte
	if err := adminPool.QueryRow(ctx, `
		SELECT old_values, new_values
		FROM public.audit_logs
		WHERE entity_id = $1 AND action = 'cancellation_decision_recorded'
		ORDER BY created_at DESC LIMIT 1
	`, rID).Scan(&oldJSONBytes, &newJSONBytes); err != nil {
		t.Fatalf("query audit JSON failed: %v", err)
	}

	var oldMap, newMap map[string]any
	if err := json.Unmarshal(oldJSONBytes, &oldMap); err != nil {
		t.Fatalf("unmarshal old_values failed: %v", err)
	}
	if err := json.Unmarshal(newJSONBytes, &newMap); err != nil {
		t.Fatalf("unmarshal new_values failed: %v", err)
	}
	t.Logf("Exact audit_logs old_values=%s | new_values=%s", string(oldJSONBytes), string(newJSONBytes))

	// Assert EXACT before-state in old_values (rev=1, approved_rev=1, status='approved')
	if oldMap["batch_revision"] != float64(1) || oldMap["approved_batch_revision"] != float64(1) || oldMap["batch_status"] != "approved" ||
		oldMap["resolution_action"] != "skip_cancelled" || oldMap["duplicate_status"] != "new" {
		t.Fatalf("FINDING-6B12-003 REGRESSION: old_values mismatch: %+v", oldMap)
	}
	// Assert EXACT after-state in new_values (rev=2, approved_rev=nil, status='staged')
	if newMap["batch_revision"] != float64(2) || newMap["approved_batch_revision"] != nil || newMap["batch_status"] != "staged" ||
		newMap["resolution_action"] != "release_pending" || newMap["duplicate_status"] != "cancellation_update" {
		t.Fatalf("FINDING-6B12-003 REGRESSION: new_values mismatch: %+v", newMap)
	}

	// 2. Subsequent ResolveStagedTransactionAsUser (rev 2 -> 3): old_values.batch_revision=2, new_values.batch_revision=3
	if err := svc.ResolveStagedTransactionAsUser(ctx, famID, usrID, rID, ResolutionActionSkipCancelled); err != nil {
		t.Fatalf("ResolveStagedTransactionAsUser failed: %v", err)
	}
	var old2, new2 []byte
	if err := adminPool.QueryRow(ctx, `
		SELECT old_values, new_values
		FROM public.audit_logs
		WHERE entity_id = $1 AND action = 'cancellation_decision_recorded'
		ORDER BY created_at DESC LIMIT 1
	`, rID).Scan(&old2, &new2); err != nil {
		t.Fatalf("query second audit failed: %v", err)
	}
	var o2, n2 map[string]any
	_ = json.Unmarshal(old2, &o2)
	_ = json.Unmarshal(new2, &n2)
	if o2["batch_revision"] != float64(2) || n2["batch_revision"] != float64(3) || o2["batch_status"] != "staged" || n2["batch_status"] != "staged" {
		t.Fatalf("second mutation before/after mismatch: old=%+v new=%+v", o2, n2)
	}

	// 3. Concurrent mutation vs archival with new pre-state trigger -> ZERO deadlocks!
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			act := ResolutionActionSkipCancelled
			if _, err := svc.UpdateStagedRow(ctx, famID, usrID, bID, rID, UpdateStagedRowRequest{ResolutionAction: &act}); err != nil {
				errCh <- fmt.Errorf("UpdateStagedRow: %w", err)
			}
		}()
		go func() {
			defer wg.Done()
			var n int
			if err := adminPool.QueryRow(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS')`).Scan(&n); err != nil {
				if strings.Contains(err.Error(), "40P01") || strings.Contains(strings.ToLower(err.Error()), "deadlock") {
					errCh <- fmt.Errorf("DEADLOCK: %w", err)
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrency failure with Migration 000021 trigger: %v", e)
	}
}
