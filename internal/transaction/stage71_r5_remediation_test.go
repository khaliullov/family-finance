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

func TestStage71R5_ADV71R4001_002_PG16NumericAndRussianBoilerplate(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 5, 11, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	t.Run("SameStatus_BlockedForNumericPrefixAndRussianGeneric", func(t *testing.T) {
		cases := []struct {
			name    string
			exDesc  string
			exMerch *string
			inDesc  string
			inMerch string
			opType  string
		}{
			// ADV-71R4-001 reproductions & boundary vectors
			{"Numeric_12345_vs_12345Hotel", "12345", nil, "12345 - Hotel", "", "purchase"},
			{"Numeric_366_vs_366Card", "36.6", nil, "36.6 - Card", "", "purchase"},
			{"Numeric_366_vs_366Hotel", "36.6", nil, "36.6 - Hotel", "Hotel", "purchase"},
			{"Numeric_Pharmacy366_vs_Card", "Pharmacy 36.6", sptr("Pharmacy 36.6"), "Pharmacy 36.6 - Card", "Pharmacy 36.6", "purchase"},
			{"Numeric_DecimalPayment500", "Payment 500.00", nil, "Payment 500.00 - Card", "", "purchase"},
			{"Numeric_CardSuffix366", "36.6", nil, "36.6 - *1234", "", "purchase"},
			// ADV-71R4-002 reproductions & boundary vectors
			{"Russian_OplataUslug_vs_MTS", "Оплата услуг", nil, "Оплата услуг - МТС", "МТС", "purchase"},
			{"Russian_Perevod_vs_Ivan", "Перевод", nil, "Перевод - Иван", "", "transfer_out"},
			{"Russian_PerevodSBP_vs_Ivan", "Перевод по СБП", nil, "Перевод по СБП - Иван", "", "transfer_out"},
			{"Russian_Popolnenie_vs_Tinkoff", "Пополнение", nil, "Пополнение - Тинькофф", "", "transfer_in"},
			{"Russian_PlatezhYo_vs_ZhKU", "Платёж", nil, "Платёж - ЖКУ", "", "purchase"},
			{"Russian_Vozvrat_vs_Ozon", "Возврат", nil, "Возврат - Ozon", "Ozon", "refund"},
			{"Translit_OplataUslug_vs_MTS", "Oplata uslug", nil, "Оплата услуг - МТС", "MTS", "purchase"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				signedAmt, err := NormalizeSignedAmount(tc.opType, 50000)
				if err != nil {
					t.Fatal(err)
				}
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_r5_ss', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					fp := domain.ComputeCrossSourceFingerprint(accID, "posted", &settledTime, txTime, signedAmt, "RUB", tc.exDesc)
					seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", tc.opType, nil, txTime, &settledTime, fp, signedAmt, nil, tc.exDesc, tc.exMerch)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				batch := []connector.CanonicalBankTransaction{
					{
						ExternalID:        "op_r5_" + tc.name,
						AccountExternalID: "acc_r5_ss",
						Amount:            amtRUB(signedAmt),
						AccountAmount:     amtRUB(signedAmt),
						OperationType:     tc.opType,
						BookingStatus:     "posted",
						TransactionTime:   txTime.Add(300 * time.Millisecond),
						SettledTime:       &settledTime,
						MerchantName:      tc.inMerch,
						RawDescription:    tc.inDesc,
					},
				}
				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r5_ss": accID})
				if stats.TransactionsIngested != 1 || stats.TransactionsSkipped != 0 {
					t.Fatalf("%s: expected independent ingest (1/0), got %+v", tc.name, stats)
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
					if txCnt != 2 || entryCnt != 2 || entrySum != 2*signedAmt {
						t.Fatalf("%s: ledger mismatch tx=%d entries=%d sum=%d (want 2, 2, %d)", tc.name, txCnt, entryCnt, entrySum, 2*signedAmt)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				// Retry remains strictly idempotent
				statsRetry := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r5_ss": accID})
				if statsRetry.TransactionsIngested != 0 || statsRetry.TransactionsSkipped != 1 {
					t.Fatalf("%s: expected idempotent retry (0/1), got %+v", tc.name, statsRetry)
				}
			})
		}
	})

	t.Run("PendingSettlementAndCancellation_BlockedForNumericAndRussianGeneric", func(t *testing.T) {
		cases := []struct {
			name     string
			pendDesc string
			inDesc   string
			inMerch  string
			status   string
		}{
			{"Settle_12345_vs_12345Hotel", "12345", "12345 - Hotel", "Hotel", "posted"},
			{"Settle_366_vs_366Card", "36.6", "36.6 - Card", "", "posted"},
			{"Settle_366_vs_366Hotel", "36.6", "36.6 - Hotel", "Hotel", "posted"},
			{"Settle_OplataUslug_vs_MTS", "Оплата услуг", "Оплата услуг - МТС", "МТС", "posted"},
			{"Settle_Perevod_vs_Ivan", "Перевод", "Перевод - Иван", "", "posted"},
			{"Settle_Platezh_vs_ZhKU", "Платёж", "Платёж - ЖКУ", "", "posted"},
			{"Cancel_12345_vs_12345Hotel", "12345", "12345 - Hotel", "Hotel", "cancelled"},
			{"Cancel_OplataUslug_vs_MTS", "Оплата услуг", "Оплата услуг - МТС", "МТС", "cancelled"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				var holdID uuid.UUID
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_r5_pend', 'Card', 'checking', 'RUB')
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
						ExternalID:        "op_r5_pend_" + tc.name,
						AccountExternalID: "acc_r5_pend",
						Amount:            amtRUB(-45000),
						AccountAmount:     amtRUB(-45000),
						OperationType:     "purchase",
						BookingStatus:     tc.status,
						TransactionTime:   txTime,
						SettledTime:       &settledTime,
						MerchantName:      tc.inMerch,
						RawDescription:    tc.inDesc,
					},
				}, map[string]uuid.UUID{"acc_r5_pend": accID})

				if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 {
					t.Fatalf("%s: expected 0 updated + 1 ingested, got %+v", tc.name, stats)
				}
				if tc.status == "posted" && stats.DiscrepanciesDetected != 1 {
					t.Fatalf("%s: expected 1 discrepancy on blocked pending settlement, got %+v", tc.name, stats)
				}
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var pendStatus string
					var txCnt int
					if err := tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, holdID).Scan(&pendStatus); err != nil {
						return err
					}
					if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2`, familyID, accID).Scan(&txCnt); err != nil {
						return err
					}
					if pendStatus != "pending" || txCnt != 2 {
						t.Fatalf("%s: unexpected hold status=%q txCnt=%d (want pending, 2)", tc.name, pendStatus, txCnt)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})

	t.Run("PositiveControl_TextPlusNumericDeduplicatesCleanly", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			exDesc string
			inDesc string
		}{
			{"Rigla366_vs_Receipt42", "Rigla 36.6", "Rigla 36.6 - Receipt 42"},
			{"A585_vs_Card", "A585", "A585 - Card"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_r5_pos', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					fp := domain.ComputeCrossSourceFingerprint(accID, "posted", &settledTime, txTime, -42000, "RUB", tc.exDesc)
					seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, txTime, &settledTime, fp, -42000, nil, tc.exDesc, nil)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID:        "op_r5_pos_" + tc.name,
						AccountExternalID: "acc_r5_pos",
						Amount:            amtRUB(-42000),
						AccountAmount:     amtRUB(-42000),
						OperationType:     "purchase",
						BookingStatus:     "posted",
						TransactionTime:   txTime,
						SettledTime:       &settledTime,
						RawDescription:    tc.inDesc,
					},
				}, map[string]uuid.UUID{"acc_r5_pos": accID})
				if stats.TransactionsIngested != 0 || stats.TransactionsSkipped != 1 {
					t.Fatalf("%s: expected clean duplicate skip (0/1), got %+v", tc.name, stats)
				}
			})
		}
	})
}
