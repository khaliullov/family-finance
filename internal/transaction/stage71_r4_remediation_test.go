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

func TestStage71R4_ADV71R3001_SameStatusCommentBridgeProtections(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	cases := []struct {
		name    string
		exDesc  string
		exMerch *string
		inDesc  string
		inMerch string
	}{
		{"PurchaseNil_vs_PurchaseHotelEmpty", "Purchase", nil, "Purchase - Hotel", ""},
		{"PurchaseNil_vs_PurchaseVkusVillEmpty", "Purchase", nil, "Purchase - VkusVill", ""},
		{"PurchaseHotelNil_vs_PurchaseVkusVillEmpty", "Purchase - Hotel", nil, "Purchase - VkusVill", ""},
		{"PurchaseShop_vs_PurchaseVkusVillShop", "Purchase", sptr("Shop"), "Purchase - VkusVill", "Shop"},
		{"CoffeeShopHotelNil_vs_CoffeeShopVkusVillNil", "Coffee Shop - Hotel", nil, "Coffee Shop - VkusVill", ""},
		{"PurchaseHotelMerch_vs_PurchaseVkusVillMerch", "Purchase - Hotel", sptr("Hotel"), "Purchase - VkusVill", "VkusVill"},
		{"TransactionNil_vs_TransactionVkusVill", "Transaction", nil, "Transaction - VkusVill", "VkusVill"},
		{"Reversed_PurchaseVkusVill_vs_PurchaseNil", "Purchase - VkusVill", sptr("VkusVill"), "Purchase", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
			accID := uuid.New()
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
					VALUES ($1, $2, $3, 'acc_r4_ss', 'Card', 'checking', 'RUB')
				`, accID, familyID, ownerUserID); err != nil {
					return err
				}
				fp := domain.ComputeCrossSourceFingerprint(accID, "posted", &settledTime, txTime, -50000, "RUB", tc.exDesc)
				seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, txTime, &settledTime, fp, -50000, nil, tc.exDesc, tc.exMerch)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			batch := []connector.CanonicalBankTransaction{
				{
					ExternalID:        "op_r4_" + tc.name,
					AccountExternalID: "acc_r4_ss",
					Amount:            amtRUB(-50000),
					AccountAmount:     amtRUB(-50000),
					OperationType:     "purchase",
					BookingStatus:     "posted",
					TransactionTime:   txTime.Add(300 * time.Millisecond),
					SettledTime:       &settledTime,
					MerchantName:      tc.inMerch,
					RawDescription:    tc.inDesc,
				},
			}
			stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r4_ss": accID})
			if stats.TransactionsIngested != 1 || stats.TransactionsSkipped != 0 {
				t.Fatalf("%s: generic same-status bridge suppressed conflicting/insufficient tx! stats=%+v", tc.name, stats)
			}

			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				var txCnt, entryCnt int
				var entrySum int64
				if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2`, familyID, accID).Scan(&txCnt); err != nil {
					return err
				}
				if err := tx.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1 AND account_id=$2`, familyID, accID).Scan(&entryCnt, &entrySum); err != nil {
					return err
				}
				if txCnt != 2 || entryCnt != 2 || entrySum != -100000 {
					t.Fatalf("%s: ledger mismatch tx=%d entries=%d sum=%d", tc.name, txCnt, entryCnt, entrySum)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// Duplicate retry remains strictly idempotent
			statsRetry := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r4_ss": accID})
			if statsRetry.TransactionsIngested != 0 || statsRetry.TransactionsSkipped != 1 {
				t.Fatalf("%s: expected idempotent retry, got %+v", tc.name, statsRetry)
			}
		})
	}
}

func TestStage71R4_ADV71R3003_TransactionStopword_ExactAmountPendingBlocked(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 5, 2, 14, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC)

	t.Run("PendingToPosted_Exact_-45000_TransactionAndPOSTransaction_BlockedWithDiscrepancy", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			pendDesc  string
			postDesc  string
			postMerch string
		}{
			{"Transaction_vs_TransactionVkusVill", "Transaction", "Transaction - VkusVill", "VkusVill"},
			{"POSTransaction_vs_POSPushkin", "POS transaction", "POS transaction - Pushkin", "Pushkin"},
			{"Transaction_vs_TransactionVkusVillNoMerch", "Transaction", "Transaction - VkusVill", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				var holdID uuid.UUID
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_tx_sw', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					holdID = seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -45000, nil, tc.pendDesc, nil)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID:        "op_exact_" + tc.name,
						AccountExternalID: "acc_tx_sw",
						Amount:            amtRUB(-45000),
						AccountAmount:     amtRUB(-45000),
						OperationType:     "purchase",
						BookingStatus:     "posted",
						TransactionTime:   txTime,
						SettledTime:       &settledTime,
						MerchantName:      tc.postMerch,
						RawDescription:    tc.postDesc,
					},
				}, map[string]uuid.UUID{"acc_tx_sw": accID})

				if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 || stats.DiscrepanciesDetected != 1 {
					t.Fatalf("%s: expected 0 updated, 1 ingested, 1 discrepancy; got %+v", tc.name, stats)
				}
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var pendStatus string
					var txCnt, entryCnt, discCnt int
					var entrySum int64
					if err := tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, holdID).Scan(&pendStatus); err != nil {
						return err
					}
					if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2`, familyID, accID).Scan(&txCnt); err != nil {
						return err
					}
					if err := tx.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1 AND account_id=$2`, familyID, accID).Scan(&entryCnt, &entrySum); err != nil {
						return err
					}
					if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.reconciliation_discrepancies WHERE family_id=$1 AND bank_transaction_id=$2`, familyID, holdID).Scan(&discCnt); err != nil {
						return err
					}
					if pendStatus != "pending" || txCnt != 2 || entryCnt != 2 || entrySum != -90000 || discCnt != 1 {
						t.Fatalf("%s: unexpected ledger status=%q tx=%d ent=%d sum=%d disc=%d", tc.name, pendStatus, txCnt, entryCnt, entrySum, discCnt)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})

	t.Run("PendingToCancelled_Exact_-45000_TransactionAndPOSTransaction_NeverCancelled", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			pendDesc    string
			cancelDesc  string
			cancelMerch string
		}{
			{"Cancel_Transaction_vs_TransactionVkusVill", "Transaction", "Transaction - VkusVill", "VkusVill"},
			{"Cancel_POSTransaction_vs_POSPushkin", "POS transaction", "POS transaction - Pushkin", "Pushkin"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				var holdID uuid.UUID
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_tx_can', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					holdID = seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -45000, nil, tc.pendDesc, nil)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID:        "op_can_" + tc.name,
						AccountExternalID: "acc_tx_can",
						Amount:            amtRUB(-45000),
						AccountAmount:     amtRUB(-45000),
						OperationType:     "purchase",
						BookingStatus:     "cancelled",
						TransactionTime:   txTime,
						MerchantName:      tc.cancelMerch,
						RawDescription:    tc.cancelDesc,
					},
				}, map[string]uuid.UUID{"acc_tx_can": accID})

				if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 {
					t.Fatalf("%s: expected 0 cancelled updates + 1 excluded record; got %+v", tc.name, stats)
				}
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var pendStatus string
					if err := tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, holdID).Scan(&pendStatus); err != nil {
						return err
					}
					if pendStatus != "pending" {
						t.Fatalf("%s: hold falsely cancelled! status=%q", tc.name, pendStatus)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}
