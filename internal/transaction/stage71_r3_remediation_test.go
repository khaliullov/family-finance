package transaction

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
)

func TestStage71R3_ADV71R2001_ExactExploitAndRetryIdempotency(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 4, 25, 12, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 4, 26, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	// Verify canonical engine rejects generic stopword hold vs qualified merchant directly.
	if cls := domain.EvaluateMerchantMatch(sptr("Hotel"), "Purchase - Hotel", nil, "Purchase").Classification; cls != domain.MerchantContradictory {
		t.Fatalf("expected canonical MerchantContradictory, got %v", cls)
	}

	familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
	accID := uuid.New()
	var pendingID uuid.UUID
	if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
			VALUES ($1, $2, $3, 'acc_r3_exploit', 'Main Card', 'checking', 'RUB')
		`, accID, familyID, ownerUserID); err != nil {
			return err
		}
		pendingID = seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -45000, nil, "Purchase", nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	batch := []connector.CanonicalBankTransaction{
		{
			ExternalID:        "op_purchase_hotel_r3",
			AccountExternalID: "acc_r3_exploit",
			Amount:            amtRUB(-44500),
			AccountAmount:     amtRUB(-44500),
			OperationType:     "purchase",
			BookingStatus:     "posted",
			TransactionTime:   txTime,
			SettledTime:       &settledTime,
			MerchantName:      "Hotel",
			RawDescription:    "Purchase - Hotel",
		},
	}

	stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r3_exploit": accID})
	if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 || stats.DiscrepanciesDetected != 1 {
		t.Fatalf("expected 0 updates, 1 ingested, 1 discrepancy; got %+v", stats)
	}

	if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		var txCount, pendCount, postCount, entryCount, discCount int
		var sumMinor int64
		var pendStatus string
		var pendAmt int64
		if err := tx.QueryRow(ctx, `SELECT booking_status, account_amount_minor FROM public.bank_transactions WHERE id = $1`, pendingID).Scan(&pendStatus, &pendAmt); err != nil {
			return err
		}
		if pendStatus != "pending" || pendAmt != -45000 {
			t.Fatalf("pending hold mutated: status=%q amt=%d", pendStatus, pendAmt)
		}
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*),
			       COUNT(*) FILTER (WHERE booking_status = 'pending'),
			       COUNT(*) FILTER (WHERE booking_status = 'posted')
			FROM public.bank_transactions WHERE family_id = $1 AND account_id = $2
		`, familyID, accID).Scan(&txCount, &pendCount, &postCount); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(SUM(amount_minor), 0)
			FROM public.accounting_entries WHERE family_id = $1 AND account_id = $2
		`, familyID, accID).Scan(&entryCount, &sumMinor); err != nil {
			return err
		}
		var recVal string
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(MIN(recorded_value), '')
			FROM public.reconciliation_discrepancies
			WHERE family_id = $1 AND bank_transaction_id = $2
		`, familyID, pendingID).Scan(&discCount, &recVal); err != nil {
			return err
		}
		if txCount != 2 || pendCount != 1 || postCount != 1 || entryCount != 2 || sumMinor != -89500 || discCount != 1 {
			t.Fatalf("unexpected ledger state: tx=%d pend=%d post=%d entries=%d sum=%d disc=%d", txCount, pendCount, postCount, entryCount, sumMinor, discCount)
		}
		if recVal != "pending_settlement_unresolved:merchant_ambiguous_or_conflicting" {
			t.Fatalf("unexpected discrepancy recorded_value=%q", recVal)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Retry exact same batch: must be strictly idempotent
	stats2 := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r3_exploit": accID})
	if stats2.TransactionsUpdated != 0 || stats2.TransactionsIngested != 0 || stats2.TransactionsSkipped != 1 || stats2.DiscrepanciesDetected != 0 {
		t.Fatalf("expected idempotent retry, got %+v", stats2)
	}
	if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		var discCount int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.reconciliation_discrepancies WHERE family_id = $1`, familyID).Scan(&discCount); err != nil {
			return err
		}
		if discCount != 1 {
			t.Fatalf("expected 1 discrepancy after retry, got %d", discCount)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStage71R3_ADV71R2001_AdversarialMatrix(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 4, 25, 15, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 4, 26, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	t.Run("PendingToPosted_GenericAndSuffixAndContradictionBlocked", func(t *testing.T) {
		cases := []struct {
			name        string
			pendDesc    string
			pendMerch   *string
			pendAmt     int64
			postDesc    string
			postMerch   string
			postAmt     int64
			wantUpdated int
			wantIng     int
			wantDisc    int
		}{
			{"Generic_Purchase_vs_PurchaseHotel", "Purchase", nil, -45000, "Purchase - Hotel", "Hotel", -44500, 0, 1, 1},
			{"Generic_Payment_vs_PaymentOzon", "Payment", nil, -45000, "Payment - Ozon", "Ozon", -44500, 0, 1, 1},
			{"Generic_Transaction_vs_TransactionVkusVill", "Transaction", nil, -45000, "Transaction - VkusVill", "VkusVill", -44500, 0, 1, 1},
			{"Generic_CardPayment_vs_CardPaymentMagnit", "Card payment", nil, -45000, "Card payment - Magnit", "Magnit", -44500, 0, 1, 1},
			{"Generic_POSTransaction_vs_POSPushkin", "POS transaction", nil, -45000, "POS transaction - Pushkin", "Pushkin", -44500, 0, 1, 1},
			{"Generic_PurchaseNil_vs_HotelDeposit", "Purchase", nil, -45000, "Hotel Deposit", "Hotel Deposit", -44500, 0, 1, 0},
			{"Generic_SuffixWithoutMerchant_Payment_vs_PaymentOzon", "Payment", nil, -45000, "Payment - Ozon", "", -44500, 0, 1, 1},
			{"ReversedSuffix_PurchaseHotel_vs_Purchase", "Purchase - Hotel", sptr("Hotel"), -45000, "Purchase", "", -44500, 0, 1, 1},
			{"TwoDifferentSuffixes_PurchaseHotel_vs_PurchaseMagnit", "Purchase - Hotel", sptr("Hotel"), -45000, "Purchase - Magnit", "Magnit", -44500, 0, 1, 1},
			{"MalformedSuffix_LeadingAndTrailingHyphen", "Purchase - ", nil, -45000, " - Hotel", "Hotel", -44500, 0, 1, 0},
			{"SharedParent_YandexMarket_vs_YandexTaxi", "Yandex.Market", sptr("Yandex"), -30000, "Yandex.Taxi", "Yandex", -30000, 0, 1, 1},
			{"Unrelated_Alfa_vs_Beta", "ООО Альфа", sptr("Альфа"), -30000, "ООО Бета", "Бета", -30000, 0, 1, 0},
			{"SafeLegitimate_ExactHotelDeposit", "Hotel Deposit", sptr("Hotel Deposit"), -45000, "Hotel Deposit", "Hotel Deposit", -45000, 1, 0, 0},
			{"SafeLegitimate_NormalizedVkusVill_2Pct", "Покупка ВкусВилл", sptr("ВкусВилл"), -100000, "Purchase Vkusvill", "Vkusvill", -102000, 1, 0, 0},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_m', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, tc.pendAmt, nil, tc.pendDesc, tc.pendMerch)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID: "op_" + tc.name, AccountExternalID: "acc_m",
						Amount: amtRUB(tc.postAmt), AccountAmount: amtRUB(tc.postAmt),
						OperationType: "purchase", BookingStatus: "posted",
						TransactionTime: txTime, SettledTime: &settledTime,
						MerchantName: tc.postMerch, RawDescription: tc.postDesc,
					},
				}, map[string]uuid.UUID{"acc_m": accID})

				if stats.TransactionsUpdated != tc.wantUpdated || stats.TransactionsIngested != tc.wantIng || stats.DiscrepanciesDetected != tc.wantDisc {
					t.Fatalf("%s: got %+v, want upd=%d ing=%d disc=%d", tc.name, stats, tc.wantUpdated, tc.wantIng, tc.wantDisc)
				}
			})
		}
	})

	t.Run("PendingToCancelled_GenericSuffixBlocked_ValidExactCancelledAllowed", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			pendDesc    string
			pendMerch   *string
			cancelDesc  string
			cancelMerch string
			wantUpdated int
			wantIng     int
		}{
			{"BlockedSuffixCancel_Purchase_vs_PurchaseHotel", "Purchase", nil, "Purchase - Hotel", "Hotel", 0, 1},
			{"SafeExactCancel_VkusVill", "VkusVill", sptr("VkusVill"), "VkusVill", "VkusVill", 1, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_can', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -45000, nil, tc.pendDesc, tc.pendMerch)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID: "op_" + tc.name, AccountExternalID: "acc_can",
						Amount: amtRUB(-45000), AccountAmount: amtRUB(-45000),
						OperationType: "purchase", BookingStatus: "cancelled",
						TransactionTime: txTime, MerchantName: tc.cancelMerch, RawDescription: tc.cancelDesc,
					},
				}, map[string]uuid.UUID{"acc_can": accID})
				if stats.TransactionsUpdated != tc.wantUpdated || stats.TransactionsIngested != tc.wantIng {
					t.Fatalf("%s: got %+v, want upd=%d ing=%d", tc.name, stats, tc.wantUpdated, tc.wantIng)
				}
			})
		}
	})

	t.Run("SameStatusCommentSuffix_RestrictedToCompatibleMerchants", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			exDesc      string
			exMerch     *string
			inDesc      string
			inMerch     string
			wantSkipped int
			wantIng     int
		}{
			// Exact duplicate Coffee Spot - CSV vs Coffee Spot (contains non-stopword merchant "spot")
			{"ValidSameStatus_CoffeeSpotCSV_vs_CoffeeSpot", "Coffee Spot - CSV", nil, "Coffee Spot", "", 1, 0},
			// Blocked: generic stopwords-only Coffee Shop - CSV vs Coffee Shop must not match on comment bridge
			{"BlockedSameStatus_CoffeeShopCSV_vs_CoffeeShop", "Coffee Shop - CSV", nil, "Coffee Shop", "", 0, 1},
			// Blocked: unshared significant merchant_name "Hotel" vs nil even when exact amount & txTime
			{"BlockedSameStatus_Purchase_vs_PurchaseHotelWithMerchant", "Purchase", nil, "Purchase - Hotel", "Hotel", 0, 1},
			// Blocked: conflicting merchant names
			{"BlockedSameStatus_PurchaseYandex_vs_PurchaseVkusVill", "Purchase - Yandex", sptr("Yandex"), "Purchase - VkusVill", "VkusVill", 0, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_ss', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					fp := domain.ComputeCrossSourceFingerprint(accID, "posted", &txTime, txTime, -50000, "RUB", tc.exDesc)
					seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, txTime, &txTime, fp, -50000, nil, tc.exDesc, tc.exMerch)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID: "op_" + tc.name, AccountExternalID: "acc_ss",
						Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000),
						OperationType: "purchase", BookingStatus: "posted",
						TransactionTime: txTime.Add(400 * time.Millisecond), SettledTime: &settledTime,
						MerchantName: tc.inMerch, RawDescription: tc.inDesc,
					},
				}, map[string]uuid.UUID{"acc_ss": accID})
				if stats.TransactionsSkipped != tc.wantSkipped || stats.TransactionsIngested != tc.wantIng {
					t.Fatalf("%s: got %+v, want skip=%d ing=%d", tc.name, stats, tc.wantSkipped, tc.wantIng)
				}
			})
		}
	})
}
