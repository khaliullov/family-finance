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
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/transaction"
)

func isDeadlock40P01(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// TestStage6B19_Finding001_SafePendingLifecycleMatching verifies all 17 required Stage 6B.19 Section 1.8
// regression cases for Priority 1 pending -> posted and pending -> cancelled lifecycle matching
// and independent promotion-time revalidation, asserting actual final database state.
func TestStage6B19_Finding001_SafePendingLifecycleMatching(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool := getAppPool(t)
	defer pool.Close()

	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("admin pool failed: %v", err)
	}
	defer adminPool.Close()

	svc := NewService(pool, testCryptoKey, nil)
	jan1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	jan3 := jan1.Add(48 * time.Hour)
	aug1 := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)

	type pendingSeed struct {
		extID     *string
		opAmount  int64
		opCur     string
		accAmount int64
		accCur    string
		txTime    time.Time
		merchant  *string
		rawDesc   string
		cardMask  *string
		mcc       *int
	}

	seedPending := func(t *testing.T, familyID, userID, accountID uuid.UUID, s pendingSeed) uuid.UUID {
		t.Helper()
		id := uuid.New()
		fp := ComputeImportFingerprint(accountID, "pending", nil, s.txTime, s.accAmount, s.accCur, s.rawDesc)
		if err := database.WithFamilyUserTx(ctx, pool, familyID, userID, func(tx pgx.Tx) error {
			var maxSeq int
			_ = tx.QueryRow(ctx, `SELECT COALESCE(MAX(fingerprint_sequence),0) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2 AND fingerprint_hash=$3`,
				familyID, accountID, fp).Scan(&maxSeq)
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask, mcc
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'pending','purchase',$11,$12,$13,$14,$15)
			`, id, familyID, accountID, s.extID, fp, maxSeq+1,
				s.opAmount, s.opCur, s.accAmount, s.accCur,
				s.txTime, s.merchant, s.rawDesc, s.cardMask, s.mcc); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1,$2,$3,$4,$5,$6,'expense',$7,'household',$8,FALSE,FALSE)
			`, uuid.New(), familyID, id, accountID, s.accAmount, s.accCur, userID, s.txTime)
			return err
		}); err != nil {
			t.Fatalf("seedPending failed: %v", err)
		}
		return id
	}

	stageBatch := func(t *testing.T, familyID, userID, accountID uuid.UUID, rows []StagedRowDTO) (*StatementImportBatch, *ImportPreviewResponse) {
		t.Helper()
		p := &StubParser{ParsedData: &ParsedStatementDTO{ParserVersion: "1.0", Rows: rows}}
		body := []byte("6b19-f1-" + uuid.NewString())
		b, err := svc.UploadAndStage(ctx, familyID, userID, accountID, "f1.csv", bytes.NewReader(body), int64(len(body)), p)
		if err != nil {
			t.Fatalf("UploadAndStage failed: %v", err)
		}
		prev, err := svc.GetImportPreview(ctx, familyID, b.ID)
		if err != nil {
			t.Fatalf("GetImportPreview failed: %v", err)
		}
		return b, prev
	}

	assertPendingUntouched := func(t *testing.T, familyID, txID uuid.UUID, wantAmount int64, wantDesc string) {
		t.Helper()
		var status, desc string
		var accAmt int64
		var aeClass string
		var aeAmt int64
		var aeCnt int
		if err := database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `
				SELECT booking_status, account_amount_minor, raw_description
				FROM public.bank_transactions WHERE family_id=$1 AND id=$2
			`, familyID, txID).Scan(&status, &accAmt, &desc); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT COUNT(*), MAX(classification), COALESCE(SUM(amount_minor), 0)
				FROM public.accounting_entries WHERE family_id=$1 AND bank_transaction_id=$2
			`, familyID, txID).Scan(&aeCnt, &aeClass, &aeAmt)
		}); err != nil {
			t.Fatalf("assertPendingUntouched query failed: %v", err)
		}
		if status != "pending" || accAmt != wantAmount || desc != wantDesc || aeCnt != 1 || aeClass != "expense" || aeAmt != wantAmount {
			t.Fatalf("pending hold was mutated! got status=%s amt=%d desc=%q ae=(cnt=%d class=%s amt=%d), want pending/%d/%q/expense",
				status, accAmt, desc, aeCnt, aeClass, aeAmt, wantAmount, wantDesc)
		}
	}

	assertFailedClosedToReview := func(t *testing.T, familyID, userID, batchID uuid.UUID, r StagedRowPreview) {
		t.Helper()
		if r.DuplicateStatus != DuplicateStatusPotential || r.ResolutionAction != ResolutionActionPending || r.MatchedExistingTxID != nil {
			t.Fatalf("expected fail-closed potential_duplicate/pending/nil, got %s/%s/%v",
				r.DuplicateStatus, r.ResolutionAction, r.MatchedExistingTxID)
		}
		notes := "try-approve"
		if _, err := svc.ApproveBatch(ctx, familyID, userID, batchID, ApproveBatchRequest{Notes: &notes}); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ApproveBatch to reject with ErrUnresolvedStagedRows, got: %v", err)
		}
	}

	// 1. Same external ID, same merchant, legitimate settlement (exact, bounded tip, cross-currency FX)
	t.Run("01_SameExtID_SameMerchant_LegitimateSettlement", func(t *testing.T) {
		// 1a. Legitimate same-currency tip settlement under documented cafe MCC (5814)
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-LEGIT-1-" + uuid.NewString()[:8]
		cafeMCC := 5814
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -4500, opCur: "RUB", accAmount: -4500, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"), mcc: &cafeMCC,
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -4750, Currency: "RUB", AccountAmountMinor: -4750, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("****1234"), MCC: &cafeMCC,
		}})
		if prev.Rows[0].DuplicateStatus != DuplicateStatusSettlementUpdate || prev.Rows[0].ResolutionAction != ResolutionActionApplySettlement ||
			prev.Rows[0].MatchedExistingTxID == nil || *prev.Rows[0].MatchedExistingTxID != txID {
			t.Fatalf("legitimate tip settlement should auto-match, got %+v", prev.Rows[0])
		}
		if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("ApproveBatch failed: %v", err)
		}
		res, err := svc.PromoteBatch(ctx, fam, usr, b.ID)
		if err != nil || res.TransactionsSettled != 1 {
			t.Fatalf("PromoteBatch failed: res=%+v err=%v", res, err)
		}
		var status string
		var accAmt, aeSum int64
		_ = database.WithFamilyTx(ctx, pool, fam, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE id=$1`, txID).Scan(&status, &accAmt)
			return tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE bank_transaction_id=$1`, txID).Scan(&aeSum)
		})
		if status != "posted" || accAmt != -4750 || aeSum != -4750 {
			t.Fatalf("unexpected settled DB state: status=%s accAmt=%d aeSum=%d", status, accAmt, aeSum)
		}

		// 1b. Cross-currency FX settlement (USD charged to RUB account, 5.26% FX shift, exact USD amount)
		famFX, usrFX, accFX := setupStatementTenantFixture(t)
		extFX := "EXT-6B19-LEGIT-FX-" + uuid.NewString()[:8]
		txFX := seedPending(t, famFX, usrFX, accFX, pendingSeed{
			extID: &extFX, opAmount: -1000, opCur: "USD", accAmount: -95000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Apple Store"), rawDesc: "APPLE.COM/BILL", cardMask: sptr("*5555"),
		})
		bFX, prevFX := stageBatch(t, famFX, usrFX, accFX, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &extFX, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -1000, Currency: "USD", AccountAmountMinor: -100000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Apple Store"), RawDescription: "APPLE.COM/BILL", CardMask: sptr("*5555"),
		}})
		if prevFX.Rows[0].DuplicateStatus != DuplicateStatusSettlementUpdate || prevFX.Rows[0].ResolutionAction != ResolutionActionApplySettlement {
			t.Fatalf("legitimate FX settlement should auto-match, got %+v", prevFX.Rows[0])
		}
		_, _ = svc.ApproveBatch(ctx, famFX, usrFX, bFX.ID, ApproveBatchRequest{})
		resFX, err := svc.PromoteBatch(ctx, famFX, usrFX, bFX.ID)
		if err != nil || resFX.TransactionsSettled != 1 {
			t.Fatalf("FX PromoteBatch failed: res=%+v err=%v", resFX, err)
		}
		_ = database.WithFamilyTx(ctx, pool, famFX, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE id=$1`, txFX).Scan(&status, &accAmt)
		})
		if status != "posted" || accAmt != -100000 {
			t.Fatalf("unexpected FX settled DB state: status=%s accAmt=%d", status, accAmt)
		}
	})

	// 2. Same external ID, contradictory merchant (including exact Stage 6B.18 Starbucks vs Aeroflot reproduction)
	t.Run("02_SameExtID_ContradictoryMerchant_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-CONTRA-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -500, opCur: "RUB", accAmount: -500, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		// 2a. Full Stage 6B.18 reproduction (Aeroflot -5,000,000 Aug 1 *9999)
		b1, p1 := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: aug1, SettledTime: &aug1,
			AmountMinor: -5000000, Currency: "RUB", AccountAmountMinor: -5000000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Aeroflot Airlines"), RawDescription: "AEROFLOT TICKET 999", CardMask: sptr("*9999"),
		}})
		assertFailedClosedToReview(t, fam, usr, b1.ID, p1.Rows[0])
		assertPendingUntouched(t, fam, txID, -500, "STARBUCKS COFFEE MOSCOW")

		// 2b. Isolated contradictory merchant (same amount, same date, same card)
		b2, p2 := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -500, Currency: "RUB", AccountAmountMinor: -500, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Aeroflot Airlines"), RawDescription: "AEROFLOT TICKET 999", CardMask: sptr("*1234"),
		}})
		assertFailedClosedToReview(t, fam, usr, b2.ID, p2.Rows[0])
		assertPendingUntouched(t, fam, txID, -500, "STARBUCKS COFFEE MOSCOW")
	})

	// 3. Same external ID, different card mask
	t.Run("03_SameExtID_DifferentCardMask_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-CARD-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -500, opCur: "RUB", accAmount: -500, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -500, Currency: "RUB", AccountAmountMinor: -500, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*9999"),
		}})
		assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
		assertPendingUntouched(t, fam, txID, -500, "STARBUCKS COFFEE MOSCOW")
	})

	// 4. Same external ID, missing card on one side (both directions) & both missing without merchant evidence
	t.Run("04_SameExtID_MissingCardOnOneSide_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		extA := "EXT-6B19-CARD1-" + uuid.NewString()[:8]
		txA := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &extA, opAmount: -500, opCur: "RUB", accAmount: -500, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		b1, p1 := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &extA, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -500, Currency: "RUB", AccountAmountMinor: -500, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: nil,
		}})
		assertFailedClosedToReview(t, fam, usr, b1.ID, p1.Rows[0])
		assertPendingUntouched(t, fam, txA, -500, "STARBUCKS COFFEE MOSCOW")

		extB := "EXT-6B19-CARD2-" + uuid.NewString()[:8]
		txB := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &extB, opAmount: -600, opCur: "RUB", accAmount: -600, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW 2", cardMask: nil,
		})
		b2, p2 := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &extB, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -600, Currency: "RUB", AccountAmountMinor: -600, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW 2", CardMask: sptr("*1234"),
		}})
		assertFailedClosedToReview(t, fam, usr, b2.ID, p2.Rows[0])
		assertPendingUntouched(t, fam, txB, -600, "STARBUCKS COFFEE MOSCOW 2")

		// Both cards absent AND both merchants absent/stop-word-only -> MUST NOT treat absent card/merchant as positive evidence!
		extC := "EXT-6B19-NOMERCH-" + uuid.NewString()[:8]
		txC := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &extC, opAmount: -700, opCur: "RUB", accAmount: -700, accCur: "RUB",
			txTime: jan1, merchant: nil, rawDesc: "Payment Card", cardMask: nil,
		})
		b3, p3 := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &extC, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -700, Currency: "RUB", AccountAmountMinor: -700, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: nil, RawDescription: "Payment Card", CardMask: nil,
		}})
		assertFailedClosedToReview(t, fam, usr, b3.ID, p3.Rows[0])
		assertPendingUntouched(t, fam, txC, -700, "Payment Card")
	})

	// 5. Same external ID, 10,000x amount increase (plus micro-hold, >20% delta, and math.MinInt64 overflow check)
	t.Run("05_SameExtID_10000xAmountIncrease_AndOverflowSafety", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-AMT-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -500, opCur: "RUB", accAmount: -500, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -5000000, Currency: "RUB", AccountAmountMinor: -5000000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
		}})
		assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
		assertPendingUntouched(t, fam, txID, -500, "STARBUCKS COFFEE MOSCOW")

		// Overflow & micro-hold unit boundary checks (pure integer arithmetic)
		if isSettlementAmountWithinBounds(-50, -55, "RUB", "RUB", -50, -55, "RUB", "RUB", nil, nil) {
			t.Errorf("micro-hold (<100 minor units) must require exact match")
		}
		if isSettlementAmountWithinBounds(-10000, -12500, "RUB", "RUB", -10000, -12500, "RUB", "RUB", nil, nil) {
			t.Errorf("25%% same-currency delta must fail closed (>20%%)")
		}
		if isSettlementAmountWithinBounds(-10000000, -10600000, "RUB", "RUB", -10000000, -10600000, "RUB", "RUB", nil, nil) {
			t.Errorf("600,000 minor-unit same-currency delta must fail closed (>500,000 ceiling)")
		}
		if isSettlementAmountWithinBounds(math.MinInt64, -100, "RUB", "RUB", math.MinInt64, -100, "RUB", "RUB", nil, nil) {
			t.Errorf("math.MinInt64 -> -100 must fail closed without overflow")
		}
		if !isSettlementAmountWithinBounds(math.MinInt64, math.MinInt64, "RUB", "RUB", math.MinInt64, math.MinInt64, "RUB", "RUB", nil, nil) {
			t.Errorf("exact math.MinInt64 match must succeed without overflow")
		}
	})

	// 6. Same external ID, opposite sign
	t.Run("06_SameExtID_OppositeSign_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-SIGN-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -10000, opCur: "RUB", accAmount: -10000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: 10000, Currency: "RUB", AccountAmountMinor: 10000, AccountCurrency: "RUB",
			OperationType: "refund", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
		}})
		assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
		assertPendingUntouched(t, fam, txID, -10000, "STARBUCKS COFFEE MOSCOW")
	})

	// 7. Same external ID, different original currency
	t.Run("07_SameExtID_DifferentOriginalCurrency_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-CUR-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -1000, opCur: "USD", accAmount: -95000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Apple Store"), rawDesc: "APPLE.COM/BILL", cardMask: sptr("*1234"),
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -900, Currency: "EUR", AccountAmountMinor: -95000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Apple Store"), RawDescription: "APPLE.COM/BILL", CardMask: sptr("*1234"),
		}})
		assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
		assertPendingUntouched(t, fam, txID, -95000, "APPLE.COM/BILL")
	})

	// 8. Same external ID, date seven months later
	t.Run("08_SameExtID_SevenMonthsLater_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-7M-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -500, opCur: "RUB", accAmount: -500, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: aug1, SettledTime: &aug1,
			AmountMinor: -500, Currency: "RUB", AccountAmountMinor: -500, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
		}})
		assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
		assertPendingUntouched(t, fam, txID, -500, "STARBUCKS COFFEE MOSCOW")
	})

	// 9. Same external ID, just inside/outside time bounds (including same-day, shortly after, timezone-earlier, exact boundaries)
	t.Run("09_SameExtID_TimeBoundsInsideAndOutside", func(t *testing.T) {
		timeCases := []struct {
			name        string
			txDelta     time.Duration
			settleDelta time.Duration
			wantAuto    bool
		}{
			{"SameDay", 0, 0, true},
			{"ShortlyAfterAuth_6h", 0, 6 * time.Hour, true},
			{"TimezoneEarlier_-24h", -24 * time.Hour, -24 * time.Hour, true},
			{"ExactLowerBound_-48h", -48 * time.Hour, -48 * time.Hour, true},
			{"JustOutsideLower_-48h1s", -48*time.Hour - time.Second, -48*time.Hour - time.Second, false},
			{"ExactUpperBound_+14d", 0, 14 * 24 * time.Hour, true},
			{"JustOutsideUpper_+14d1s", 0, 14*24*time.Hour + time.Second, false},
			{"StaleTxTimeWithValidSettleTime", 20 * 24 * time.Hour, 2 * 24 * time.Hour, false},
		}
		for _, tc := range timeCases {
			t.Run(tc.name, func(t *testing.T) {
				fam, usr, acc := setupStatementTenantFixture(t)
				ext := "EXT-6B19-TB-" + uuid.NewString()[:8]
				txID := seedPending(t, fam, usr, acc, pendingSeed{
					extID: &ext, opAmount: -5000, opCur: "RUB", accAmount: -5000, accCur: "RUB",
					txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
				})
				stTime := jan1.Add(tc.settleDelta)
				b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1.Add(tc.txDelta), SettledTime: &stTime,
					AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted",
					MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
				}})
				if tc.wantAuto {
					if prev.Rows[0].DuplicateStatus != DuplicateStatusSettlementUpdate || prev.Rows[0].ResolutionAction != ResolutionActionApplySettlement {
						t.Fatalf("%s: expected auto-settlement, got %s/%s", tc.name, prev.Rows[0].DuplicateStatus, prev.Rows[0].ResolutionAction)
					}
				} else {
					assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
					assertPendingUntouched(t, fam, txID, -5000, "STARBUCKS COFFEE MOSCOW")
				}
			})
		}
	})

	// 10. Missing and malformed timestamps
	t.Run("10_MissingAndMalformedTimestamps_FailClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-BADTS-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -5000, opCur: "RUB", accAmount: -5000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		zeroTime := time.Time{}
		ancient := time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC)
		farFuture := time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
		settledWayEarlier := jan1.Add(-72 * time.Hour)

		badRows := []struct {
			name string
			txT  time.Time
			stT  *time.Time
		}{
			{"ZeroTransactionTime", zeroTime, &jan3},
			{"ZeroSettledTimePointer", jan1, &zeroTime},
			{"PreEpochTransactionTime", ancient, &jan3},
			{"FarFutureSettledTime", jan1, &farFuture},
			{"SettledEarlierThanOwnTxTime", jan3, &settledWayEarlier},
		}
		for _, tc := range badRows {
			t.Run(tc.name, func(t *testing.T) {
				b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
					RowIndex: 1, SourceExternalID: &ext, TransactionTime: tc.txT, SettledTime: tc.stT,
					AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted",
					MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
				}})
				assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
				assertPendingUntouched(t, fam, txID, -5000, "STARBUCKS COFFEE MOSCOW")
			})
		}
	})

	// 11. Pending-to-cancelled unrelated merchant (including exact Stage 6B.18 Aeroflot cancellation reproduction)
	t.Run("11_PendingToCancelled_UnrelatedMerchant_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-CANC-M-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -500, opCur: "RUB", accAmount: -500, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: aug1,
			AmountMinor: -5000000, Currency: "RUB", AccountAmountMinor: -5000000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled",
			MerchantName: sptr("Aeroflot Airlines"), RawDescription: "AEROFLOT TICKET 999", CardMask: sptr("*9999"),
		}})
		assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
		assertPendingUntouched(t, fam, txID, -500, "STARBUCKS COFFEE MOSCOW")
	})

	// 12. Pending-to-cancelled contradictory card & one-sided card
	t.Run("12_PendingToCancelled_ContradictoryAndOneSidedCard_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-CANC-C-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -5000, opCur: "RUB", accAmount: -5000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		for _, cm := range []*string{sptr("*9999"), nil} {
			b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
				RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1,
				AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "cancelled",
				MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: cm,
			}})
			assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
			assertPendingUntouched(t, fam, txID, -5000, "STARBUCKS COFFEE MOSCOW")
		}
	})

	// 13. Pending-to-cancelled amount variance (cancellation does NOT inherit settlement variance!)
	t.Run("13_PendingToCancelled_AmountVariance_FailsClosed_ExactSucceeds", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-CANC-A-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -10000, opCur: "RUB", accAmount: -10000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		// Even 5% variance (allowed for settlement) MUST fail closed for cancellation!
		for _, amt := range []int64{-10500, -5000000} {
			b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
				RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1,
				AmountMinor: amt, Currency: "RUB", AccountAmountMinor: amt, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "cancelled",
				MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
			}})
			assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
			assertPendingUntouched(t, fam, txID, -10000, "STARBUCKS COFFEE MOSCOW")
		}
		// Exact cancellation succeeds and releases the hold cleanly
		bOK, prevOK := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1,
			AmountMinor: -10000, Currency: "RUB", AccountAmountMinor: -10000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
		}})
		if prevOK.Rows[0].DuplicateStatus != DuplicateStatusCancellationUpdate || prevOK.Rows[0].ResolutionAction != ResolutionActionReleasePending {
			t.Fatalf("expected exact cancellation to auto-release, got %+v", prevOK.Rows[0])
		}
		_, _ = svc.ApproveBatch(ctx, fam, usr, bOK.ID, ApproveBatchRequest{})
		res, err := svc.PromoteBatch(ctx, fam, usr, bOK.ID)
		if err != nil || res.TransactionsCancelled != 1 {
			t.Fatalf("exact cancellation PromoteBatch failed: res=%+v err=%v", res, err)
		}
		var finalStatus, aeClass string
		_ = database.WithFamilyTx(ctx, pool, fam, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, txID).Scan(&finalStatus)
			return tx.QueryRow(ctx, `SELECT classification FROM public.accounting_entries WHERE bank_transaction_id=$1`, txID).Scan(&aeClass)
		})
		if finalStatus != "cancelled" || aeClass != "excluded" {
			t.Fatalf("expected cancelled/excluded after exact release, got %s/%s", finalStatus, aeClass)
		}
	})

	// 14. Multiple pending candidates -> fails closed (neither hold settled)
	t.Run("14_MultiplePendingCandidates_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		p1 := seedPending(t, fam, usr, acc, pendingSeed{
			extID: nil, opAmount: -5000, opCur: "RUB", accAmount: -5000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		p2 := seedPending(t, fam, usr, acc, pendingSeed{
			extID: nil, opAmount: -5000, opCur: "RUB", accAmount: -5000, accCur: "RUB",
			txTime: jan1.Add(10 * time.Minute), merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: nil, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
		}})
		assertFailedClosedToReview(t, fam, usr, b.ID, prev.Rows[0])
		assertPendingUntouched(t, fam, p1, -5000, "STARBUCKS COFFEE MOSCOW")
		assertPendingUntouched(t, fam, p2, -5000, "STARBUCKS COFFEE MOSCOW")
	})

	// 15. Multiple posted candidates (duplicate incoming posted rows targeting same pending external_id)
	t.Run("15_MultiplePostedCandidates_BlocksApproval", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-MULTIP-" + uuid.NewString()[:8]
		txID := seedPending(t, fam, usr, acc, pendingSeed{
			extID: &ext, opAmount: -5000, opCur: "RUB", accAmount: -5000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		b, prev := stageBatch(t, fam, usr, acc, []StagedRowDTO{
			{
				RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
				AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted",
				MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
			},
			{
				RowIndex: 2, SourceExternalID: &ext, TransactionTime: jan1, SettledTime: &jan3,
				AmountMinor: -5200, Currency: "RUB", AccountAmountMinor: -5200, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted",
				MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
			},
		})
		if prev.Rows[1].DuplicateStatus != DuplicateStatusPotential || prev.Rows[1].ResolutionAction != ResolutionActionPending || prev.Rows[1].MatchedExistingTxID != nil {
			t.Fatalf("row 2 must fail closed to potential_duplicate/pending/nil, got %+v", prev.Rows[1])
		}
		if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ApproveBatch to fail with ErrUnresolvedStagedRows, got %v", err)
		}
		assertPendingUntouched(t, fam, txID, -5000, "STARBUCKS COFFEE MOSCOW")
	})

	// 16. Concurrent promotion and external-ID reuse
	t.Run("16_ConcurrentPromotion_ExternalIDReuse_FailsClosed", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-CONC-REUSE-" + uuid.NewString()[:8]

		// Both batches staged while DB is empty -> both initially new/commit
		b1, _ := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: jan1,
			AmountMinor: -500, Currency: "RUB", AccountAmountMinor: -500, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "pending",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
		}})
		b2, _ := stageBatch(t, fam, usr, acc, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &ext, TransactionTime: aug1, SettledTime: &aug1,
			AmountMinor: -5000000, Currency: "RUB", AccountAmountMinor: -5000000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Aeroflot Airlines"), RawDescription: "AEROFLOT TICKET 999", CardMask: sptr("*9999"),
		}})
		_, _ = svc.ApproveBatch(ctx, fam, usr, b1.ID, ApproveBatchRequest{})
		_, _ = svc.ApproveBatch(ctx, fam, usr, b2.ID, ApproveBatchRequest{})

		// Promote b1 first (commits pending Starbucks hold), then b2 MUST fail closed with ErrUnresolvedStagedRows
		res1, err1 := svc.PromoteBatch(ctx, fam, usr, b1.ID)
		if err1 != nil || res1.TransactionsCommitted != 1 {
			t.Fatalf("b1 promote failed: res=%+v err=%v", res1, err1)
		}
		if _, err2 := svc.PromoteBatch(ctx, fam, usr, b2.ID); !errors.Is(err2, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ErrUnresolvedStagedRows on conflicting concurrent external_id reuse, got %v", err2)
		}
		var txID uuid.UUID
		_ = database.WithFamilyTx(ctx, pool, fam, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT id FROM public.bank_transactions WHERE family_id=$1 AND external_id=$2`, fam, ext).Scan(&txID)
		})
		assertPendingUntouched(t, fam, txID, -500, "STARBUCKS COFFEE MOSCOW")
	})

	// 17. Promotion-time revalidation after staged data OR existing transaction state changes
	t.Run("17_PromotionTimeRevalidation_AfterStagedOrExistingMutation", func(t *testing.T) {
		// 17a. Staged row tampered after approval -> PromoteBatch MUST fail closed with ErrUnresolvedStagedRows!
		famA, usrA, accA := setupStatementTenantFixture(t)
		extA := "EXT-6B19-REVAL-STAGED-" + uuid.NewString()[:8]
		txA := seedPending(t, famA, usrA, accA, pendingSeed{
			extID: &extA, opAmount: -500, opCur: "RUB", accAmount: -500, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		bA, prevA := stageBatch(t, famA, usrA, accA, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &extA, TransactionTime: jan1, SettledTime: &jan3,
			AmountMinor: -500, Currency: "RUB", AccountAmountMinor: -500, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "posted",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
		}})
		if _, err := svc.ApproveBatch(ctx, famA, usrA, bA.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve bA failed: %v", err)
		}
		// Tamper staged row in DB to Aeroflot -5,000,000 *9999 Aug 1 after staging & approval
		if _, err := adminPool.Exec(ctx, `
			UPDATE public.staged_bank_transactions
			SET account_amount_minor = -5000000, amount_minor = -5000000,
			    merchant_name = 'Aeroflot Airlines', raw_description = 'AEROFLOT TICKET 999',
			    card_mask = '*9999', transaction_time = $1, settled_time = $1
			WHERE id = $2
		`, aug1, prevA.Rows[0].ID); err != nil {
			t.Fatalf("tamper staged row failed: %v", err)
		}
		if _, err := svc.PromoteBatch(ctx, famA, usrA, bA.ID); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ErrUnresolvedStagedRows when staged row drifted after approval, got: %v", err)
		}
		assertPendingUntouched(t, famA, txA, -500, "STARBUCKS COFFEE MOSCOW")

		// 17b. Existing pending hold state changed (amount/merchant/status) between staging & promotion -> fail closed!
		famB, usrB, accB := setupStatementTenantFixture(t)
		extB := "EXT-6B19-REVAL-EXIST-" + uuid.NewString()[:8]
		txB := seedPending(t, famB, usrB, accB, pendingSeed{
			extID: &extB, opAmount: -5000, opCur: "RUB", accAmount: -5000, accCur: "RUB",
			txTime: jan1, merchant: sptr("Starbucks Coffee"), rawDesc: "STARBUCKS COFFEE MOSCOW", cardMask: sptr("*1234"),
		})
		bB, _ := stageBatch(t, famB, usrB, accB, []StagedRowDTO{{
			RowIndex: 1, SourceExternalID: &extB, TransactionTime: jan1,
			AmountMinor: -5000, Currency: "RUB", AccountAmountMinor: -5000, AccountCurrency: "RUB",
			OperationType: "purchase", BookingStatus: "cancelled",
			MerchantName: sptr("Starbucks Coffee"), RawDescription: "STARBUCKS COFFEE MOSCOW", CardMask: sptr("*1234"),
		}})
		if _, err := svc.ApproveBatch(ctx, famB, usrB, bB.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve bB failed: %v", err)
		}
		// Existing pending hold gets settled externally before bB promotes
		fpPosted := ComputeImportFingerprint(accB, "posted", &jan3, jan1, -5000, "RUB", "STARBUCKS COFFEE MOSCOW")
		if err := database.WithFamilyUserTx(ctx, pool, famB, usrB, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT public.settle_pending_bank_transaction($1,$2,$3,$4,$5,$6,$7)`,
				famB, accB, txB, jan3, int64(-5000), &extB, fpPosted)
			return err
		}); err != nil {
			t.Fatalf("external settle failed: %v", err)
		}
		if _, err := svc.PromoteBatch(ctx, famB, usrB, bB.ID); !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ErrUnresolvedStagedRows when target hold became posted before cancellation promotion, got: %v", err)
		}
		var finalStatus string
		_ = database.WithFamilyTx(ctx, pool, famB, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, txB).Scan(&finalStatus)
		})
		if finalStatus != "posted" {
			t.Fatalf("expected posted transaction to remain posted, got %s", finalStatus)
		}
	})
}

// TestStage6B19_Finding002_GlobalAccountFirstLockOrderAndDeadlockPrevention verifies all 8 required
// Stage 6B.19 Section 2.5 cross-package PostgreSQL concurrency scenarios using barriers, lock-wait
// verification, final DB state assertions, and ZERO SQLSTATE 40P01 deadlocks.
func TestStage6B19_Finding002_GlobalAccountFirstLockOrderAndDeadlockPrevention(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("worker pool failed: %v", err)
	}
	defer workerPool.Close()
	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("admin pool failed: %v", err)
	}
	defer adminPool.Close()

	svc := NewService(appPool, testCryptoKey, nil)
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	settled := now.Add(24 * time.Hour)

	createExtraAccount := func(t *testing.T, famID, usrID uuid.UUID, name string) uuid.UUID {
		t.Helper()
		accID := uuid.New()
		if err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency)
				VALUES ($1, $2, $3, $4, 'checking', 'RUB')
			`, accID, famID, usrID, name)
			return err
		}); err != nil {
			t.Fatalf("createExtraAccount failed: %v", err)
		}
		return accID
	}

	seedPendingHold := func(t *testing.T, famID, usrID, accID uuid.UUID, extID string, amount int64, desc string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		fp := ComputeImportFingerprint(accID, "pending", nil, now, amount, "RUB", desc)
		if err := database.WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, raw_description
				) VALUES ($1,$2,$3,$4,$5,1,$6,'RUB',$6,'RUB','pending','purchase',$7,$8)
			`, id, famID, accID, extID, fp, amount, now, desc); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					id, family_id, bank_transaction_id, account_id, amount_minor, currency,
					classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1,$2,$3,$4,$5,'RUB','expense',$6,'household',$7,FALSE,FALSE)
			`, uuid.New(), famID, id, accID, amount, usrID, now)
			return err
		}); err != nil {
			t.Fatalf("seedPendingHold failed: %v", err)
		}
		return id
	}

	// 1. Original AB-BA sequence: IngestBatch vs direct cancel_pending_bank_transaction_atomic
	//    Verify lock serialization (TxB blocks on accounts FOR UPDATE until TxA commits) and ZERO 40P01!
	t.Run("1_IngestBatchVsDirectCancellation_OriginalABBA_ZeroDeadlock", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		extHold := "EXT-6B19-DL1-" + uuid.NewString()[:8]
		holdID := seedPendingHold(t, fam, usr, acc, extHold, -1000, "DEADLOCK HOLD 1")

		txALocked := make(chan struct{})
		txBStarted := make(chan struct{})
		txBCompleted := make(chan struct{})
		var wg sync.WaitGroup
		var errA, errB error
		var txBCancelled bool
		wg.Add(2)

		go func() {
			defer wg.Done()
			var once sync.Once
			sig := func() { once.Do(func() { close(txALocked) }) }
			defer sig()
			errA = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
				// Step 1: IngestBatch locks accounts FOR UPDATE first, then bank_transactions FOR UPDATE
				if _, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{{
					ExternalID: extHold, AccountExternalID: "acc1",
					Amount:        connector.CurrencyAmount{MinorUnits: -1000, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -1000, Currency: "RUB"},
					BookingStatus: "pending", OperationType: "purchase", TransactionTime: now, RawDescription: "DEADLOCK HOLD 1",
				}}, map[string]uuid.UUID{"acc1": acc}, nil, usr); err != nil {
					return err
				}
				sig()
				<-txBStarted
				// Wait briefly to confirm TxB is genuinely blocked waiting for accounts FOR UPDATE
				select {
				case <-txBCompleted:
					return errors.New("lock-order violation: TxB completed while TxA held accounts FOR UPDATE")
				case <-time.After(150 * time.Millisecond):
				}
				// Step 2: Insert new tx into same account (previously caused AB-BA 40P01!)
				_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{{
					ExternalID: "EXT-NEW-1-" + uuid.NewString()[:8], AccountExternalID: "acc1",
					Amount:        connector.CurrencyAmount{MinorUnits: -2000, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -2000, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Minute), RawDescription: "NEW TX 1",
				}}, map[string]uuid.UUID{"acc1": acc}, nil, usr)
				return err
			})
		}()

		go func() {
			defer wg.Done()
			defer close(txBCompleted)
			<-txALocked
			close(txBStarted)
			errB = database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, fam, acc, holdID).Scan(&txBCancelled)
			})
		}()

		wg.Wait()
		if isDeadlock40P01(errA) || isDeadlock40P01(errB) || errA != nil || errB != nil {
			t.Fatalf("expected clean serialization with ZERO 40P01, got errA=%v errB=%v", errA, errB)
		}
		if !txBCancelled {
			t.Fatalf("expected TxB to cancel hold cleanly after TxA committed")
		}
		// Assert final DB state: 2 bank_txs (1 cancelled -1000 excluded, 1 posted -2000 expense), active ledger sum = -2000
		var totalTx int
		var holdStatus string
		var activeSum int64
		_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, fam).Scan(&totalTx)
			_ = tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, holdID).Scan(&holdStatus)
			return tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1 AND classification != 'excluded'`, fam).Scan(&activeSum)
		})
		if totalTx != 2 || holdStatus != "cancelled" || activeSum != -2000 {
			t.Fatalf("unexpected final DB state: totalTx=%d holdStatus=%s activeSum=%d", totalTx, holdStatus, activeSum)
		}
	})

	// 2. IngestBatch vs direct settle_pending_bank_transaction behind barrier
	t.Run("2_IngestBatchVsDirectSettlement_Barrier", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		extHold := "EXT-6B19-DL2-" + uuid.NewString()[:8]
		holdID := seedPendingHold(t, fam, usr, acc, extHold, -3000, "HOLD SETTLE RACE")

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var errIngest, errSettle error
		wg.Add(2)

		go func() {
			defer wg.Done()
			<-barrier
			errIngest = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
				_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{
					{
						ExternalID: extHold, AccountExternalID: "acc1",
						Amount:        connector.CurrencyAmount{MinorUnits: -3000, Currency: "RUB"},
						AccountAmount: connector.CurrencyAmount{MinorUnits: -3000, Currency: "RUB"},
						BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, SettledTime: &settled, RawDescription: "HOLD SETTLE RACE",
					},
					{
						ExternalID: "EXT-EXTRA-2-" + uuid.NewString()[:8], AccountExternalID: "acc1",
						Amount:        connector.CurrencyAmount{MinorUnits: -500, Currency: "RUB"},
						AccountAmount: connector.CurrencyAmount{MinorUnits: -500, Currency: "RUB"},
						BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Minute), RawDescription: "EXTRA TX 2",
					},
				}, map[string]uuid.UUID{"acc1": acc}, nil, usr)
				return err
			})
		}()

		go func() {
			defer wg.Done()
			<-barrier
			fpPosted := ComputeImportFingerprint(acc, "posted", &settled, now, -3000, "RUB", "HOLD SETTLE RACE")
			errSettle = database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `SELECT public.settle_pending_bank_transaction($1,$2,$3,$4,$5,$6,$7)`,
					fam, acc, holdID, settled, int64(-3000), &extHold, fpPosted)
				return err
			})
		}()

		close(barrier)
		wg.Wait()
		if isDeadlock40P01(errIngest) || isDeadlock40P01(errSettle) {
			t.Fatalf("deadlock 40P01 detected: ingest=%v settle=%v", errIngest, errSettle)
		}
		// IngestBatch always succeeds (either settles hold or skips already-posted hold); direct settle succeeds if first, errors if already posted
		if errIngest != nil {
			t.Fatalf("IngestBatch unexpected error: %v", errIngest)
		}
		var status string
		var aeSum int64
		_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, holdID).Scan(&status)
			return tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1`, fam).Scan(&aeSum)
		})
		if status != "posted" || aeSum != -3500 {
			t.Fatalf("unexpected final state: status=%s aeSum=%d (want posted/-3500)", status, aeSum)
		}
	})

	// 3. IngestBatch vs PromoteBatch behind barrier
	t.Run("3_IngestBatchVsPromoteBatch_Barrier", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		extHold := "EXT-6B19-DL3-" + uuid.NewString()[:8]
		holdID := seedPendingHold(t, fam, usr, acc, extHold, -4000, "HOLD PROMOTE RACE")

		p := &StubParser{ParsedData: &ParsedStatementDTO{
			ParserVersion: "1.0",
			Rows: []StagedRowDTO{{
				RowIndex: 1, SourceExternalID: &extHold, TransactionTime: now, SettledTime: &settled,
				AmountMinor: -4000, Currency: "RUB", AccountAmountMinor: -4000, AccountCurrency: "RUB",
				OperationType: "purchase", BookingStatus: "posted", RawDescription: "HOLD PROMOTE RACE",
			}},
		}}
		body := []byte("dl3-" + uuid.NewString())
		b, err := svc.UploadAndStage(ctx, fam, usr, acc, "dl3.csv", bytes.NewReader(body), int64(len(body)), p)
		if err != nil {
			t.Fatalf("stage failed: %v", err)
		}
		if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); err != nil {
			t.Fatalf("approve failed: %v", err)
		}

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var errIngest, errPromote error
		wg.Add(2)

		go func() {
			defer wg.Done()
			<-barrier
			errIngest = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
				_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{
					{
						ExternalID: extHold, AccountExternalID: "acc1",
						Amount:        connector.CurrencyAmount{MinorUnits: -4000, Currency: "RUB"},
						AccountAmount: connector.CurrencyAmount{MinorUnits: -4000, Currency: "RUB"},
						BookingStatus: "cancelled", OperationType: "purchase", TransactionTime: now, RawDescription: "HOLD PROMOTE RACE",
					},
					{
						ExternalID: "EXT-NEW-3-" + uuid.NewString()[:8], AccountExternalID: "acc1",
						Amount:        connector.CurrencyAmount{MinorUnits: -1000, Currency: "RUB"},
						AccountAmount: connector.CurrencyAmount{MinorUnits: -1000, Currency: "RUB"},
						BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Minute), RawDescription: "NEW TX 3",
					},
				}, map[string]uuid.UUID{"acc1": acc}, nil, usr)
				return err
			})
		}()

		go func() {
			defer wg.Done()
			<-barrier
			_, errPromote = svc.PromoteBatch(ctx, fam, usr, b.ID)
		}()

		close(barrier)
		wg.Wait()
		if isDeadlock40P01(errIngest) || isDeadlock40P01(errPromote) {
			t.Fatalf("deadlock 40P01 detected: ingest=%v promote=%v", errIngest, errPromote)
		}
		if errIngest != nil {
			t.Fatalf("IngestBatch unexpected error: %v", errIngest)
		}
		var holdStatus string
		_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, holdID).Scan(&holdStatus)
		})
		if holdStatus != "posted" && holdStatus != "cancelled" {
			t.Fatalf("expected terminal hold status, got %s", holdStatus)
		}
	})

	// 4. Two concurrent IngestBatch calls on the same account (idempotent overlap + distinct)
	t.Run("4_TwoIngestBatchSameAccount_IdempotentAndSerialized", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		sharedExt := "EXT-6B19-SHARED-" + uuid.NewString()[:8]
		txA := connector.CanonicalBankTransaction{
			ExternalID: sharedExt, AccountExternalID: "acc1",
			Amount:        connector.CurrencyAmount{MinorUnits: -2500, Currency: "RUB"},
			AccountAmount: connector.CurrencyAmount{MinorUnits: -2500, Currency: "RUB"},
			BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, RawDescription: "SHARED TX",
		}
		txOnly1 := connector.CanonicalBankTransaction{
			ExternalID: "EXT-6B19-ONLY1-" + uuid.NewString()[:8], AccountExternalID: "acc1",
			Amount:        connector.CurrencyAmount{MinorUnits: -1100, Currency: "RUB"},
			AccountAmount: connector.CurrencyAmount{MinorUnits: -1100, Currency: "RUB"},
			BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Minute), RawDescription: "ONLY 1",
		}
		txOnly2 := connector.CanonicalBankTransaction{
			ExternalID: "EXT-6B19-ONLY2-" + uuid.NewString()[:8], AccountExternalID: "acc1",
			Amount:        connector.CurrencyAmount{MinorUnits: -1200, Currency: "RUB"},
			AccountAmount: connector.CurrencyAmount{MinorUnits: -1200, Currency: "RUB"},
			BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(2 * time.Minute), RawDescription: "ONLY 2",
		}

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var s1, s2 *transaction.SyncStats
		var e1, e2 error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-barrier
			e1 = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
				var err error
				s1, err = transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{txA, txOnly1}, map[string]uuid.UUID{"acc1": acc}, nil, usr)
				return err
			})
		}()
		go func() {
			defer wg.Done()
			<-barrier
			e2 = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
				var err error
				s2, err = transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{txA, txOnly2}, map[string]uuid.UUID{"acc1": acc}, nil, usr)
				return err
			})
		}()
		close(barrier)
		wg.Wait()

		if e1 != nil || e2 != nil || isDeadlock40P01(e1) || isDeadlock40P01(e2) {
			t.Fatalf("concurrent same-account ingest failed: e1=%v e2=%v", e1, e2)
		}
		if s1.TransactionsIngested+s2.TransactionsIngested != 3 || s1.TransactionsSkipped+s2.TransactionsSkipped != 1 {
			t.Fatalf("unexpected stats: s1=%+v s2=%+v", s1, s2)
		}
		var cnt int
		var sum int64
		_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, fam).Scan(&cnt)
			return tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1`, fam).Scan(&sum)
		})
		if cnt != 3 || sum != -4800 {
			t.Fatalf("expected 3 txs sum -4800, got cnt=%d sum=%d", cnt, sum)
		}
	})

	// 5. Two concurrent IngestBatch calls on overlapping multiple accounts in OPPOSITE input order!
	t.Run("5_TwoIngestBatchMultiAccountOppositeOrder_ZeroDeadlock", func(t *testing.T) {
		fam, usr, acc1 := setupStatementTenantFixture(t)
		acc2 := createExtraAccount(t, fam, usr, "Second Checking")
		accMap := map[string]uuid.UUID{"a1": acc1, "a2": acc2}

		for round := 0; round < 5; round++ {
			barrier := make(chan struct{})
			var wg sync.WaitGroup
			var e1, e2 error
			wg.Add(2)
			rTag := fmt.Sprintf("R%d-%s", round, uuid.NewString()[:6])

			go func() {
				defer wg.Done()
				<-barrier
				e1 = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
					_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{
						{
							ExternalID: "EXT-MA-1A-" + rTag, AccountExternalID: "a1",
							Amount:        connector.CurrencyAmount{MinorUnits: -100, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -100, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Duration(round) * time.Minute), RawDescription: "MA 1A",
						},
						{
							ExternalID: "EXT-MA-1B-" + rTag, AccountExternalID: "a2",
							Amount:        connector.CurrencyAmount{MinorUnits: -200, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -200, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Duration(round) * time.Minute), RawDescription: "MA 1B",
						},
					}, accMap, nil, usr)
					return err
				})
			}()

			go func() {
				defer wg.Done()
				<-barrier
				e2 = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
					// Deliberately opposite order: a2 first, a1 second!
					_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{
						{
							ExternalID: "EXT-MA-2B-" + rTag, AccountExternalID: "a2",
							Amount:        connector.CurrencyAmount{MinorUnits: -300, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -300, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Duration(round) * time.Minute), RawDescription: "MA 2B",
						},
						{
							ExternalID: "EXT-MA-2A-" + rTag, AccountExternalID: "a1",
							Amount:        connector.CurrencyAmount{MinorUnits: -400, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -400, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Duration(round) * time.Minute), RawDescription: "MA 2A",
						},
					}, accMap, nil, usr)
					return err
				})
			}()

			close(barrier)
			wg.Wait()
			if e1 != nil || e2 != nil || isDeadlock40P01(e1) || isDeadlock40P01(e2) {
				t.Fatalf("round %d opposite-order multi-account ingest failed: e1=%v e2=%v", round, e1, e2)
			}
		}

		var cnt int
		var sum int64
		_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, fam).Scan(&cnt)
			return tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1`, fam).Scan(&sum)
		})
		if cnt != 20 || sum != -5000 {
			t.Fatalf("expected 20 txs sum -5000, got cnt=%d sum=%d", cnt, sum)
		}
	})

	// 6. Two IngestBatch calls on separate accounts proceed concurrently without blocking each other
	t.Run("6_TwoIngestBatchSeparateAccounts_NoContention", func(t *testing.T) {
		fam, usr, acc1 := setupStatementTenantFixture(t)
		acc2 := createExtraAccount(t, fam, usr, "Disjoint Checking")

		tx1Locked := make(chan struct{})
		tx2Done := make(chan struct{})
		var wg sync.WaitGroup
		var e1, e2 error
		wg.Add(2)

		go func() {
			defer wg.Done()
			e1 = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
				_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{{
					ExternalID: "EXT-SEP-1-" + uuid.NewString()[:8], AccountExternalID: "a1",
					Amount:        connector.CurrencyAmount{MinorUnits: -700, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -700, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, RawDescription: "SEP 1",
				}}, map[string]uuid.UUID{"a1": acc1}, nil, usr)
				close(tx1Locked)
				if err != nil {
					return err
				}
				// Wait for tx2 on separate account to COMPLETE while tx1 still holds lock on acc1!
				select {
				case <-tx2Done:
					return nil
				case <-time.After(5 * time.Second):
					return errors.New("separate account tx2 was unexpectedly blocked by tx1")
				}
			})
		}()

		go func() {
			defer wg.Done()
			defer close(tx2Done)
			<-tx1Locked
			e2 = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
				_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{{
					ExternalID: "EXT-SEP-2-" + uuid.NewString()[:8], AccountExternalID: "a2",
					Amount:        connector.CurrencyAmount{MinorUnits: -800, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -800, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, RawDescription: "SEP 2",
				}}, map[string]uuid.UUID{"a2": acc2}, nil, usr)
				return err
			})
		}()

		wg.Wait()
		if e1 != nil || e2 != nil {
			t.Fatalf("separate accounts concurrency failed: e1=%v e2=%v", e1, e2)
		}
	})

	// 7. Rollback and retry (zero duplicates, accurate accounting entries)
	t.Run("7_IngestBatchRollbackAndIdempotentRetry", func(t *testing.T) {
		fam, usr, acc := setupStatementTenantFixture(t)
		ext := "EXT-6B19-RB-" + uuid.NewString()[:8]
		batch := []connector.CanonicalBankTransaction{{
			ExternalID: ext, AccountExternalID: "a1",
			Amount:        connector.CurrencyAmount{MinorUnits: -9000, Currency: "RUB"},
			AccountAmount: connector.CurrencyAmount{MinorUnits: -9000, Currency: "RUB"},
			BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, RawDescription: "ROLLBACK RETRY TX",
		}}

		// Attempt 1: ingest then roll back
		rbErr := database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
			if _, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, batch, map[string]uuid.UUID{"a1": acc}, nil, usr); err != nil {
				return err
			}
			return errors.New("simulated_rollback")
		})
		if rbErr == nil {
			t.Fatal("expected rollback error")
		}

		// Attempt 2: retry commits cleanly
		var st1 *transaction.SyncStats
		if err := database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
			var err error
			st1, err = transaction.IngestBatch(ctx, tx, fam, nil, nil, batch, map[string]uuid.UUID{"a1": acc}, nil, usr)
			return err
		}); err != nil || st1.TransactionsIngested != 1 {
			t.Fatalf("retry commit failed: st=%+v err=%v", st1, err)
		}

		// Attempt 3: idempotent replay skips cleanly
		var st2 *transaction.SyncStats
		if err := database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
			var err error
			st2, err = transaction.IngestBatch(ctx, tx, fam, nil, nil, batch, map[string]uuid.UUID{"a1": acc}, nil, usr)
			return err
		}); err != nil || st2.TransactionsIngested != 0 || st2.TransactionsSkipped != 1 {
			t.Fatalf("idempotent replay failed: st=%+v err=%v", st2, err)
		}
		var cnt int
		var sum int64
		_ = database.WithFamilyTx(ctx, appPool, fam, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, fam).Scan(&cnt)
			return tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1`, fam).Scan(&sum)
		})
		if cnt != 1 || sum != -9000 {
			t.Fatalf("expected 1 tx sum -9000, got cnt=%d sum=%d", cnt, sum)
		}
	})

	// 8. Repeated deadlock stress across ALL lock paths simultaneously
	t.Run("8_RepeatedDeadlockStress_AllLockPaths_Zero40P01", func(t *testing.T) {
		fam, usr, acc1 := setupStatementTenantFixture(t)
		acc2 := createExtraAccount(t, fam, usr, "Stress Account 2")
		accMap := map[string]uuid.UUID{"a1": acc1, "a2": acc2}

		for round := 0; round < 5; round++ {
			tag := fmt.Sprintf("S%d-%s", round, uuid.NewString()[:6])
			extPromote := "EXT-STR-P-" + tag
			extSettle := "EXT-STR-S-" + tag
			extCancel := "EXT-STR-C-" + tag

			_ = seedPendingHold(t, fam, usr, acc1, extPromote, -1000, "STRESS PROMOTE "+tag)
			idSettle := seedPendingHold(t, fam, usr, acc1, extSettle, -2000, "STRESS SETTLE "+tag)
			idCancel := seedPendingHold(t, fam, usr, acc2, extCancel, -3000, "STRESS CANCEL "+tag)

			p := &StubParser{ParsedData: &ParsedStatementDTO{
				ParserVersion: "1.0",
				Rows: []StagedRowDTO{{
					RowIndex: 1, SourceExternalID: &extPromote, TransactionTime: now, SettledTime: &settled,
					AmountMinor: -1000, Currency: "RUB", AccountAmountMinor: -1000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: "posted", RawDescription: "STRESS PROMOTE " + tag,
				}},
			}}
			body := []byte("stress-" + tag)
			b, err := svc.UploadAndStage(ctx, fam, usr, acc1, "stress.csv", bytes.NewReader(body), int64(len(body)), p)
			if err != nil {
				t.Fatalf("round %d stage failed: %v", round, err)
			}
			if _, err := svc.ApproveBatch(ctx, fam, usr, b.ID, ApproveBatchRequest{}); err != nil {
				t.Fatalf("round %d approve failed: %v", round, err)
			}

			barrier := make(chan struct{})
			errs := make([]error, 5)
			var wg sync.WaitGroup
			wg.Add(5)

			// Worker 0: PromoteBatch on acc1
			go func() {
				defer wg.Done()
				<-barrier
				_, errs[0] = svc.PromoteBatch(ctx, fam, usr, b.ID)
			}()
			// Worker 1: Direct settle_pending_bank_transaction on acc1
			go func() {
				defer wg.Done()
				<-barrier
				fpS := ComputeImportFingerprint(acc1, "posted", &settled, now, -2000, "RUB", "STRESS SETTLE "+tag)
				errs[1] = database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `SELECT public.settle_pending_bank_transaction($1,$2,$3,$4,$5,$6,$7)`,
						fam, acc1, idSettle, settled, int64(-2000), &extSettle, fpS)
					return err
				})
			}()
			// Worker 2: Direct cancel_pending_bank_transaction_atomic on acc2
			go func() {
				defer wg.Done()
				<-barrier
				errs[2] = database.WithFamilyUserTx(ctx, appPool, fam, usr, func(tx pgx.Tx) error {
					var ok bool
					return tx.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1,$2,$3)`, fam, acc2, idCancel).Scan(&ok)
				})
			}()
			// Worker 3: IngestBatch touching [a2, a1] (reverse order)
			go func() {
				defer wg.Done()
				<-barrier
				errs[3] = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
					_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{
						{
							ExternalID: "EXT-STR-ING3A-" + tag, AccountExternalID: "a2",
							Amount:        connector.CurrencyAmount{MinorUnits: -400, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -400, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Duration(round) * time.Minute), RawDescription: "ING 3A " + tag,
						},
						{
							ExternalID: "EXT-STR-ING3B-" + tag, AccountExternalID: "a1",
							Amount:        connector.CurrencyAmount{MinorUnits: -500, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -500, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Duration(round) * time.Minute), RawDescription: "ING 3B " + tag,
						},
					}, accMap, nil, usr)
					return err
				})
			}()
			// Worker 4: IngestBatch touching [a1, a2] (forward order)
			go func() {
				defer wg.Done()
				<-barrier
				errs[4] = database.WithFamilyTx(ctx, workerPool, fam, func(tx pgx.Tx) error {
					_, err := transaction.IngestBatch(ctx, tx, fam, nil, nil, []connector.CanonicalBankTransaction{
						{
							ExternalID: "EXT-STR-ING4A-" + tag, AccountExternalID: "a1",
							Amount:        connector.CurrencyAmount{MinorUnits: -600, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -600, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Duration(round) * time.Minute), RawDescription: "ING 4A " + tag,
						},
						{
							ExternalID: "EXT-STR-ING4B-" + tag, AccountExternalID: "a2",
							Amount:        connector.CurrencyAmount{MinorUnits: -700, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -700, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Duration(round) * time.Minute), RawDescription: "ING 4B " + tag,
						},
					}, accMap, nil, usr)
					return err
				})
			}()

			close(barrier)
			wg.Wait()
			for i, e := range errs {
				if e != nil {
					t.Fatalf("round %d worker %d failed (40P01=%v): %v", round, i, isDeadlock40P01(e), e)
				}
			}
		}

		// Verify final ledger invariants across all 5 stress rounds:
		// Per round: 2 settled (-1000, -2000), 1 cancelled (-3000 excluded), 4 ingested (-400, -500, -600, -700)
		// Active sum per round = -5200 -> 5 rounds = -26000; total bank_tx = 35
		var totalTx int
		var activeSum int64
		_ = adminPool.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, fam).Scan(&totalTx)
		_ = adminPool.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1 AND classification != 'excluded'`, fam).Scan(&activeSum)
		if totalTx != 35 || activeSum != -26000 {
			t.Fatalf("stress final ledger mismatch: totalTx=%d activeSum=%d (want 35, -26000)", totalTx, activeSum)
		}
	})
}

// TestStage6B19_Finding003_UnicodeCompatibilityLigaturesAndScripts verifies Sections 3.1-3.5:
//   - Compatibility forms (Fullwidth Latin, Mathematical Alphanumerics, mixed compatibility/ASCII)
//     cannot bypass generic category stop words.
//   - Raw token length protection runs BEFORE all 1-to-many expansions (ß, æ, œ, þ, ĳ, ﬁ, ﬂ, ﬀ, ﬃ, ﬄ, ǆ, X, Я, Щ, Ж).
//   - Exact Unicode script classification eliminates scriptOtherLetter conflation (Cherokee+Devanagari,
//     Armenian+Hebrew, Greek+Cyrillic, Latin+Cherokee, Georgian+Arabic, Thai+Bengali, MathBold Greek+Latin).
//   - Legitimate multi-char ligatures, inter-token mixed scripts, Japanese Han+Kana+prolongation,
//     Turkish, German, Greek, Ukrainian, CJK, Non-BMP, combining marks, and invalid UTF-8 remain deterministic & safe.
//   - CanonicalizeDescription and ComputeImportFingerprint remain strictly separated and unchanged.
func TestStage6B19_Finding003_UnicodeCompatibilityLigaturesAndScripts(t *testing.T) {
	// 1. Section 3.2: Compatibility stop-word bypasses MUST NOT auto-settle
	compatBlocked := []struct {
		name, a, b string
	}{
		{"Fullwidth_Cafe_vs_CafePushkin", "Ｃａｆｅ", "Ｃａｆｅ Pushkin"},
		{"Fullwidth_Mixed_Cafe_vs_CafePushkin", "Ｃafe", "Ｃafe Pushkin"},
		{"Fullwidth_Hotel_vs_HotelRitz", "Ｈｏｔｅｌ", "Ｈｏｔｅｌ Ritz"},
		{"MathBold_Cafe_vs_CafePushkin", "𝐂𝐚𝐟𝐞", "𝐂𝐚𝐟𝐞 Pushkin"},
		{"MathItalic_Hotel_vs_HotelRitz", "𝐻𝑜𝑡𝑒𝑙", "𝐻𝑜𝑡𝑒𝑙 Ritz"},
		{"Mixed_Fullwidth_ASCII_Market", "Ｍａrket", "Market Express"},
		{"MathBold_Shop_vs_ShopAlpha", "𝐒𝐡𝐨𝐩", "𝐒𝐡𝐨𝐩 Alpha"},
		{"Fullwidth_Pharmacy_vs_PharmacyRigla", "Ｐｈａｒｍａｃｙ", "Pharmacy Rigla"},
		{"MathBold_Bank_vs_BankAlpha", "𝐁𝐚𝐧𝐤", "Bank Alpha"},
		{"Fullwidth_Restaurant_vs_RestaurantBistro", "Ｒｅｓｔａｕｒａｎｔ", "Restaurant Bistro"},
	}
	for _, tc := range compatBlocked {
		ev := EvaluateMerchantMatch(nil, tc.a, nil, tc.b)
		if ev.AutoSettleEligible {
			t.Errorf("3.2 %s: MUST return AutoSettleEligible=false, got cls=%d auto=%v", tc.name, ev.Classification, ev.AutoSettleEligible)
		}
	}

	// 2. Section 3.3: Pre-expansion single-character length guard across ALL 1-to-many mappings
	singleCharBlocked := []struct {
		name, a, b string
	}{
		{"OneChar_SharpS_vs_SS", "ß", "SS"},
		{"OneChar_CapitalSharpS_vs_SS", "ẞ", "SS"},
		{"OneChar_SharpS_CombiningMark_vs_SS", "ß\u0301", "SS"},
		{"OneChar_AE_vs_AE", "æ", "AE"},
		{"OneChar_OE_vs_OE", "œ", "OE"},
		{"OneChar_Thorn_vs_TH", "þ", "TH"},
		{"OneChar_IJ_vs_IJ", "ĳ", "IJ"},
		{"OneChar_Ligature_fi_vs_FI", "ﬁ", "FI"},
		{"OneChar_Ligature_fl_vs_FL", "ﬂ", "FL"},
		{"OneChar_Ligature_ff_vs_FF", "ﬀ", "FF"},
		{"OneChar_Ligature_ffi_vs_FFI", "ﬃ", "FFI"},
		{"OneChar_Ligature_ffl_vs_FFL", "ﬄ", "FFL"},
		{"OneChar_Digraph_dz_vs_DZ", "ǆ", "DZ"},
		{"OneChar_X_vs_KS", "X", "KS"},
		{"OneChar_Ya_vs_YA", "Я", "YA"},
		{"OneChar_Shch_vs_SHCH", "Щ", "SHCH"},
		{"OneChar_Zh_vs_ZH", "Ж", "ZH"},
		{"OneChar_Yu_vs_YU", "Ю", "YU"},
		{"OneChar_Kh_vs_KH", "Х", "KH"},
		{"OneChar_Ts_vs_TS", "Ц", "TS"},
		{"OneChar_Ch_vs_CH", "Ч", "CH"},
		{"OneChar_Sh_vs_SH", "Ш", "SH"},
	}
	for _, tc := range singleCharBlocked {
		ev := EvaluateMerchantMatch(nil, tc.a, nil, tc.b)
		if ev.AutoSettleEligible {
			t.Errorf("3.3 %s: single-char expansion MUST NOT auto-settle, got cls=%d auto=%v", tc.name, ev.Classification, ev.AutoSettleEligible)
		}
		if toks := TokenizeMerchant(tc.a); len(toks) != 0 {
			t.Errorf("3.3 %s: TokenizeMerchant(%q) should drop 1-rune token before expansion, got %v", tc.name, tc.a, toks)
		}
	}

	// 3. Section 3.4: Exact Unicode script classification (zero scriptOtherLetter conflation)
	mixedScriptBlocked := []struct {
		name, a, b string
	}{
		{"Cherokee_Devanagari", "Ꭺक", "Ꭺक Pushkin"},
		{"Cherokee_Devanagari_Exact", "Ꭺक", "Ꭺक"},
		{"Armenian_Hebrew", "Հא", "Հא Pushkin"},
		{"Greek_Cyrillic", "Кαфе", "Кαфе Пушкин"},
		{"Latin_Cherokee", "CᎪfe", "CᎪfe Pushkin"},
		{"Latin_Greek", "Cαfe", "Cαfe Pushkin"},
		{"Latin_MathBoldGreek", "C𝛂fe", "C𝛂fe Pushkin"},
		{"Georgian_Arabic", "აا", "აا Store"},
		{"Thai_Bengali", "กঅ", "กঅ Shop"},
		{"Latin_Cyrillic_Homoglyph", "Сafé", "Сafé Pushkin"},
	}
	for _, tc := range mixedScriptBlocked {
		ev := EvaluateMerchantMatch(nil, tc.a, nil, tc.b)
		if ev.AutoSettleEligible {
			t.Errorf("3.4 %s: mixed-script token MUST NOT auto-settle, got cls=%d auto=%v", tc.name, ev.Classification, ev.AutoSettleEligible)
		}
	}

	// 4. Positive controls: legitimate multi-char ligatures, fullwidth branded merchants, inter-token mixed scripts, Japanese, Turkish, Greek, Ukrainian
	allowed := []struct {
		name, a, b string
	}{
		{"Fullwidth_Branded_CafePushkin", "Ｃａｆｅ Pushkin", "Cafe Pushkin"},
		{"MathBold_Branded_Starbucks", "𝐒𝐭𝐚𝐫𝐛𝐮𝐜𝐤𝐬", "Starbucks"},
		{"German_Strasse_Lower", "Straße", "STRASSE"},
		{"German_Strasse_Upper", "STRAẞE", "STRASSE"},
		{"Latin_AE_Caesar", "Cæsar", "Caesar"},
		{"Latin_OE_Phoebe", "Phœbe", "Phoebe"},
		{"Latin_Ligature_Finance", "ﬁnance", "finance"},
		{"InterToken_OplataStarbucks", "Оплата STARBUCKS", "STARBUCKS"},
		{"InterToken_YandexGo", "Яндекс Go", "Yandex Go"},
		{"InterToken_OOOApple", "ООО Apple", "Apple"},
		{"Japanese_HanKana", "東京カフェ", "東京カフェ"},
		{"Japanese_KatakanaProlongation", "スターバックス", "スターバックス"},
		{"Turkish_ISIK", "IŞIK", "ışık"},
		{"Turkish_ISTANBUL", "İSTANBUL", "istanbul"},
		{"Turkish_NFD_ISTANBUL", "I\u0307STANBUL", "istanbul"},
		{"Greek_NFC_NFD", "Καφέ Αθήνα", "Καφε\u0301 Αθη\u0301να"},
		{"Ukrainian_Kyiv", "Київ", "Kiiv"},
	}
	for _, tc := range allowed {
		ev := EvaluateMerchantMatch(nil, tc.a, nil, tc.b)
		if !ev.AutoSettleEligible {
			t.Errorf("positive %s: expected AutoSettleEligible=true, got cls=%d auto=%v", tc.name, ev.Classification, ev.AutoSettleEligible)
		}
	}

	// 5. Fingerprint separation check: CanonicalizeDescription MUST NOT NFKD-fold fullwidth/Unicode
	if got := CanonicalizeDescription("  Ｃａｆｅ   Pushkin  "); got != "ｃａｆｅ pushkin" {
		t.Errorf("CanonicalizeDescription changed unexpectedly: got %q", got)
	}
	accID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	ts := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	fpFull := ComputeImportFingerprint(accID, "posted", &ts, ts, -1000, "RUB", "Ｃａｆｅ Pushkin")
	fpASCII := ComputeImportFingerprint(accID, "posted", &ts, ts, -1000, "RUB", "Cafe Pushkin")
	if fpFull == fpASCII {
		t.Errorf("ComputeImportFingerprint must remain strictly separate from matching NFKD normalization")
	}

	// 6. Invalid UTF-8 & combining-mark determinism and panic-freedom
	edgeInputs := []string{
		"\xff\xfe", "Cafe\xffPushkin", "Caf\xc3",
		"\u0301\u0308\u0306", "Cafe" + strings.Repeat("\u0301", 256),
		"ß" + strings.Repeat("\u0301", 64), "Cafe\u20dd", "Cafe\u0903",
	}
	for _, in := range edgeInputs {
		c1 := CanonicalizeUnicodeForMatching(in)
		c2 := CanonicalizeUnicodeForMatching(in)
		if c1 != c2 {
			t.Errorf("non-deterministic CanonicalizeUnicodeForMatching for %q", in)
		}
		ev1 := EvaluateMerchantMatch(nil, in, nil, "Pushkin")
		ev2 := EvaluateMerchantMatch(nil, in, nil, "Pushkin")
		if ev1 != ev2 {
			t.Errorf("non-deterministic EvaluateMerchantMatch for %q", in)
		}
	}
}
