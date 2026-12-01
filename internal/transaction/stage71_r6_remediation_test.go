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

func TestStage71R6_ADV71R5001_RussianGenericBoilerplate_PG16(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	t.Run("SameStatus_NeverFalselySuppressesReportedAndRelatedPhrases", func(t *testing.T) {
		cases := []struct {
			name    string
			exDesc  string
			exMerch *string
			inDesc  string
			inMerch string
			opType  string
		}{
			{"OplataZhKU_vs_Mosenergosbyt", "Оплата ЖКУ", nil, "Оплата ЖКУ - Мосэнергосбыт", "", "purchase"},
			{"SpisanieSredstv_vs_MTS", "Списание средств", nil, "Списание средств - МТС", "МТС", "purchase"},
			{"SnyatieNalichnykh_vs_VTB", "Снятие наличных", nil, "Снятие наличных - ВТБ", "", "atm_cash"},
			{"VkhodyashchiyPerevod_vs_Ivan", "Входящий перевод", nil, "Входящий перевод - Иван", "", "transfer_in"},
			{"IskhodyashchiyPerevod_vs_Petr", "Исходящий перевод", nil, "Исходящий перевод - Петр", "", "transfer_out"},
			{"VozvratPokupki_vs_Ozon", "Возврат покупки", nil, "Возврат покупки - Ozon", "Ozon", "refund"},
			{"KomissiyaBanka_vs_VTB", "Комиссия банка", nil, "Комиссия банка - ВТБ", "", "fee"},
			{"OplataTovarov_vs_Pyaterochka", "Оплата товаров", nil, "Оплата товаров - Пятёрочка", "Пятёрочка", "purchase"},
			{"PerevodMezhduSchetami_vs_Ivan", "Перевод между счетами", nil, "Перевод между счетами - Иван", "", "transfer_out"},
			{"NachislenieProtsentov_vs_Alfa", "Начисление процентов", nil, "Начисление процентов - Альфа", "", "transfer_in"},
			{"Reversed_Mosenergosbyt_vs_OplataZhKU", "Оплата ЖКУ - Мосэнергосбыт", sptr("Мосэнергосбыт"), "Оплата ЖКУ", "", "purchase"},
			{"ContradictoryMerchants_OplataZhKU", "Оплата ЖКУ", sptr("Мосэнергосбыт"), "Оплата ЖКУ - Ростелеком", "Ростелеком", "purchase"},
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
						VALUES ($1, $2, $3, 'acc_r6_ru', 'Card', 'checking', 'RUB')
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
						ExternalID:        "op_r6_" + tc.name,
						AccountExternalID: "acc_r6_ru",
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
				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r6_ru": accID})
				if stats.TransactionsIngested != 1 || stats.TransactionsSkipped != 0 {
					t.Fatalf("%s: expected 1 ingested / 0 skipped, got %+v", tc.name, stats)
				}

				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var txCnt, entCnt int
					var entSum int64
					_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, familyID).Scan(&txCnt)
					_ = tx.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1`, familyID).Scan(&entCnt, &entSum)
					if txCnt != 2 || entCnt != 2 || entSum != 2*signedAmt {
						t.Fatalf("%s: DB ledger tx=%d ent=%d sum=%d (want 2, 2, %d)", tc.name, txCnt, entCnt, entSum, 2*signedAmt)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				statsRetry := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r6_ru": accID})
				if statsRetry.TransactionsIngested != 0 || statsRetry.TransactionsSkipped != 1 {
					t.Fatalf("%s: expected idempotent retry (0/1), got %+v", tc.name, statsRetry)
				}
			})
		}
	})

	t.Run("PendingSettlement_NeverSettlesOnGenericRussianBoilerplate", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			pendDesc string
			inDesc   string
			inMerch  string
		}{
			{"Settle_OplataZhKU_vs_Mosenergosbyt", "Оплата ЖКУ", "Оплата ЖКУ - Мосэнергосбыт", "Мосэнергосбыт"},
			{"Settle_SpisanieSredstv_vs_MTS", "Списание средств", "Списание средств - МТС", "МТС"},
			{"Settle_SnyatieNalichnykh_vs_VTB", "Снятие наличных", "Снятие наличных - ВТБ", "ВТБ"},
			{"Settle_VkhodyashchiyPerevod_vs_Ivan", "Входящий перевод", "Входящий перевод - Иван", "Иван"},
			{"Settle_VozvratPokupki_vs_Ozon", "Возврат покупки", "Возврат покупки - Ozon", "Ozon"},
			{"Settle_KomissiyaBanka_vs_VTB", "Комиссия банка", "Комиссия банка - ВТБ", "ВТБ"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				var holdID uuid.UUID
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_r6_ps', 'Card', 'checking', 'RUB')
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
						ExternalID:        "op_r6_ps_" + tc.name,
						AccountExternalID: "acc_r6_ps",
						Amount:            amtRUB(-45000),
						AccountAmount:     amtRUB(-45000),
						OperationType:     "purchase",
						BookingStatus:     "posted",
						TransactionTime:   txTime,
						SettledTime:       &settledTime,
						MerchantName:      tc.inMerch,
						RawDescription:    tc.inDesc,
					},
				}, map[string]uuid.UUID{"acc_r6_ps": accID})

				if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 || stats.DiscrepanciesDetected != 1 {
					t.Fatalf("%s: expected 0 updated, 1 ingested, 1 discrepancy; got %+v", tc.name, stats)
				}
				_ = database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var st string
					var cnt int
					_ = tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id=$1`, holdID).Scan(&st)
					_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, familyID).Scan(&cnt)
					if st != "pending" || cnt != 2 {
						t.Fatalf("%s: hold status=%q txCnt=%d (want pending, 2)", tc.name, st, cnt)
					}
					return nil
				})
			})
		}
	})
}

func TestStage71R6_ADV71R5002_OnlinePriority1Identity_PG16(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 6, 5, 14, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 6, 6, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	seedCards := func(t *testing.T, familyID, ownerUserID, accID uuid.UUID) map[string]uuid.UUID {
		t.Helper()
		c1, c2 := uuid.New(), uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.cards (id, family_id, account_id, owner_user_id, external_id, masked_pan, display_name, payment_system, is_primary, status)
				VALUES ($1, $3, $4, $5, 'card_1', '*1111', 'C1', 'MIR', TRUE, 'ACTIVE'),
				       ($2, $3, $4, $5, 'card_2', '*2222', 'C2', 'MIR', FALSE, 'ACTIVE')
			`, c1, c2, familyID, accID, ownerUserID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return map[string]uuid.UUID{"card_1": c1, "card_2": c2}
	}

	makeEnv := func(t *testing.T) (uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, map[string]uuid.UUID, map[string]uuid.UUID) {
		t.Helper()
		famID, usrID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_p1', 'Main', 'checking', 'RUB')
			`, accID, famID, usrID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		cardMap := seedCards(t, famID, usrID, accID)
		return famID, usrID, connID, accID, map[string]uuid.UUID{"acc_p1": accID}, cardMap
	}

	runIngest := func(t *testing.T, famID, connID, usrID uuid.UUID, accMap, cardMap map[string]uuid.UUID, items []connector.CanonicalBankTransaction) *SyncStats {
		t.Helper()
		var stats *SyncStats
		err := database.WithFamilyTx(ctx, workerPool, famID, func(tx pgx.Tx) error {
			var err error
			stats, err = IngestBatch(ctx, tx, famID, &connID, nil, items, accMap, cardMap, usrID)
			return err
		})
		if err != nil {
			t.Fatalf("IngestBatch failed: %v", err)
		}
		return stats
	}

	t.Run("A_PendingToPending", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			first       connector.CanonicalBankTransaction
			second      connector.CanonicalBankTransaction
			wantDiffExt bool
			wantDisc    int
			wantIng     int
			wantSkip    int
		}{
			{
				name: "SameExtID_SameIdentity_SafeSkip",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_1", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_1", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				wantDisc: 0, wantIng: 0, wantSkip: 1,
			},
			{
				name: "SameExtID_ContradictoryMerchant_RecordsDiscrepancy",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_2", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Purchase",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_2", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "VkusVill", RawDescription: "Purchase",
				},
				wantDisc: 1, wantIng: 0, wantSkip: 1,
			},
			{
				name: "SameExtID_DifferentCard_RecordsDiscrepancy",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_3", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_3", AccountExternalID: "acc_p1", CardExternalID: sptr("card_2"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				wantDisc: 1, wantIng: 0, wantSkip: 1,
			},
			{
				name: "SameExtID_CurrencyMismatch_RecordsDiscrepancy",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_4", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_4", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: connector.CurrencyAmount{MinorUnits: -50000, Currency: "USD"}, AccountAmount: connector.CurrencyAmount{MinorUnits: -50000, Currency: "USD"},
					BookingStatus: "pending", OperationType: "purchase", TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				wantDisc: 1, wantIng: 0, wantSkip: 1,
			},
			{
				name: "SameExtID_IncompatibleAmount_RecordsDiscrepancy",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_5", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_5", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-99900), AccountAmount: amtRUB(-99900), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				wantDisc: 1, wantIng: 0, wantSkip: 1,
			},
			{
				name: "SameExtID_MissingMerchantOnOneSide_RecordsDiscrepancy",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_6", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "VkusVill", RawDescription: "Purchase",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_6", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "", RawDescription: "Purchase",
				},
				wantDisc: 1, wantIng: 0, wantSkip: 1,
			},
			{
				name: "DifferentExtID_SameMerchantAndFinancial_IngestsIndependently",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_7a", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_7b", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime.Add(5 * time.Second), MerchantName: "Hotel", RawDescription: "Hotel",
				},
				wantDiffExt: true, wantDisc: 0, wantIng: 1, wantSkip: 0,
			},
			{
				name: "SameExtID_GenericDescVsBranded_RecordsDiscrepancy",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_8", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "", RawDescription: "Оплата услуг",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_8", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "МТС", RawDescription: "Оплата услуг - МТС",
				},
				wantDisc: 1, wantIng: 0, wantSkip: 1,
			},
			{
				name: "SameExtID_ReversedOrder_VkusVillThenHotel_RecordsDiscrepancy",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_9", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "VkusVill", RawDescription: "Purchase",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pp_9", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel", RawDescription: "Purchase",
				},
				wantDisc: 1, wantIng: 0, wantSkip: 1,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				famID, usrID, connID, accID, accMap, cardMap := makeEnv(t)
				st1 := runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.first})
				if st1.TransactionsIngested != 1 {
					t.Fatalf("first ingest failed: %+v", st1)
				}
				st2 := runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.second})
				if st2.DiscrepanciesDetected != tc.wantDisc || st2.TransactionsIngested != tc.wantIng || st2.TransactionsSkipped != tc.wantSkip {
					t.Fatalf("second ingest = %+v, want disc=%d ing=%d skip=%d", st2, tc.wantDisc, tc.wantIng, tc.wantSkip)
				}
				// Verify pending DB hold remained untouched + idempotent retry
				st3 := runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.second})
				var dbDisc, txCnt int
				_ = database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
					_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2`, famID, accID).Scan(&txCnt)
					_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.reconciliation_discrepancies WHERE family_id=$1`, famID).Scan(&dbDisc)
					return nil
				})
				wantTx := 1
				if tc.wantDiffExt {
					wantTx = 2
					if st3.TransactionsSkipped != 1 || st3.TransactionsIngested != 0 {
						t.Fatalf("retry on diffExt = %+v", st3)
					}
				}
				if txCnt != wantTx || dbDisc != tc.wantDisc {
					t.Fatalf("DB mismatch txCnt=%d (want %d) dbDisc=%d (want %d)", txCnt, wantTx, dbDisc, tc.wantDisc)
				}
			})
		}
	})

	t.Run("B_PostedToPosted_MerchantCardCurrencyAndReversed", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			first    connector.CanonicalBankTransaction
			second   connector.CanonicalBankTransaction
			wantDisc int
		}{
			{
				name: "ExactRetry",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_1", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_1", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				wantDisc: 0,
			},
			{
				name: "ContradictoryMerchant_HotelVsVkusVill",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_2", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel", RawDescription: "Purchase",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_2", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "VkusVill", RawDescription: "Purchase",
				},
				wantDisc: 1,
			},
			{
				name: "DifferentCard_Card1VsCard2",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_3", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_3", AccountExternalID: "acc_p1", CardExternalID: sptr("card_2"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				wantDisc: 1,
			},
			{
				name: "CurrencyMismatch_RUBVsUSD",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_4", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_4", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: connector.CurrencyAmount{MinorUnits: -50000, Currency: "USD"}, AccountAmount: connector.CurrencyAmount{MinorUnits: -50000, Currency: "USD"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel", RawDescription: "Hotel",
				},
				wantDisc: 1,
			},
			{
				name: "MissingMerchant_RecordsMerchantDiscrepancy",
				first: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_5", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel", RawDescription: "Purchase",
				},
				second: connector.CanonicalBankTransaction{
					ExternalID: "op_pt_5", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "", RawDescription: "Purchase",
				},
				wantDisc: 1,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				famID, usrID, connID, _, accMap, cardMap := makeEnv(t)
				runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.first})
				st2 := runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.second})
				if st2.TransactionsSkipped != 1 || st2.TransactionsIngested != 0 || st2.DiscrepanciesDetected != tc.wantDisc {
					t.Fatalf("%s: got %+v, want skip=1 disc=%d", tc.name, st2, tc.wantDisc)
				}
			})
		}
	})

	t.Run("C_PendingToPosted_AllSafeAndUnsafeVectors", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			pend        connector.CanonicalBankTransaction
			post        connector.CanonicalBankTransaction
			wantSettled bool
		}{
			{
				name: "SafeLegitimateSettlement",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_ok", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				post: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_ok", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantSettled: true,
			},
			{
				name: "UnrelatedMerchant_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_m", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				post: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_m", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "VkusVill", RawDescription: "VkusVill",
				},
				wantSettled: false,
			},
			{
				name: "CardConflict_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_c", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				post: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_c", AccountExternalID: "acc_p1", CardExternalID: sptr("card_2"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantSettled: false,
			},
			{
				name: "CurrencyConflict_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_cur", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				post: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_cur", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: connector.CurrencyAmount{MinorUnits: -50000, Currency: "USD"}, AccountAmount: connector.CurrencyAmount{MinorUnits: -50000, Currency: "USD"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: txTime, SettledTime: &settledTime,
					MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantSettled: false,
			},
			{
				name: "AmountOutsideBounds_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_amt", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				post: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_amt", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-999999), AccountAmount: amtRUB(-999999), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantSettled: false,
			},
			{
				name: "GenericDescriptionOnly_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_gen", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "", RawDescription: "Оплата услуг",
				},
				post: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_gen", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "", RawDescription: "Оплата услуг",
				},
				wantSettled: false,
			},
			{
				name: "MissingMerchant_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_miss", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "VkusVill", RawDescription: "Purchase",
				},
				post: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_miss", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "posted", OperationType: "purchase",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "", RawDescription: "Purchase",
				},
				wantSettled: false,
			},
			{
				name: "RefundOppositeSign_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_ref", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				post: connector.CanonicalBankTransaction{
					ExternalID: "op_p2p_ref", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(50000), AccountAmount: amtRUB(50000), BookingStatus: "posted", OperationType: "refund",
					TransactionTime: txTime, SettledTime: &settledTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantSettled: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				famID, usrID, connID, accID, accMap, cardMap := makeEnv(t)
				runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.pend})
				st2 := runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.post})
				st3 := runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.post})

				var dbStatus string
				var entSum int64
				var dbDisc int
				_ = database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
					_ = tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2`, famID, accID).Scan(&dbStatus)
					_ = tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1`, famID).Scan(&entSum)
					_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.reconciliation_discrepancies WHERE family_id=$1`, famID).Scan(&dbDisc)
					return nil
				})
				if tc.wantSettled {
					if st2.TransactionsUpdated != 1 || dbStatus != "posted" || entSum != -50000 || dbDisc != 0 {
						t.Fatalf("expected clean settlement: st2=%+v status=%s sum=%d disc=%d", st2, dbStatus, entSum, dbDisc)
					}
				} else {
					if st2.TransactionsUpdated != 0 || st2.DiscrepanciesDetected == 0 || dbStatus != "pending" || entSum != -50000 || dbDisc == 0 {
						t.Fatalf("unsafe settlement was not blocked: st2=%+v status=%s sum=%d disc=%d", st2, dbStatus, entSum, dbDisc)
					}
					if st3.TransactionsUpdated != 0 {
						t.Fatalf("retry mutated hold: %+v", st3)
					}
				}
			})
		}
	})

	t.Run("D_PendingToCancelled_AllSafeAndUnsafeVectors", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			pend         connector.CanonicalBankTransaction
			can          connector.CanonicalBankTransaction
			wantCanceled bool
		}{
			{
				name: "SafeLegitimateCancellation",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_ok", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				can: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_ok", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "cancelled", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantCanceled: true,
			},
			{
				name: "UnrelatedMerchant_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_m", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				can: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_m", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "cancelled", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "VkusVill", RawDescription: "VkusVill",
				},
				wantCanceled: false,
			},
			{
				name: "CardConflict_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_c", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				can: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_c", AccountExternalID: "acc_p1", CardExternalID: sptr("card_2"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "cancelled", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantCanceled: false,
			},
			{
				name: "CurrencyMismatch_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_cur", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				can: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_cur", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: connector.CurrencyAmount{MinorUnits: -50000, Currency: "USD"}, AccountAmount: connector.CurrencyAmount{MinorUnits: -50000, Currency: "USD"},
					BookingStatus: "cancelled", OperationType: "purchase", TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantCanceled: false,
			},
			{
				name: "AmountMismatch_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_amt", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				can: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_amt", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-40000), AccountAmount: amtRUB(-40000), BookingStatus: "cancelled", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Hotel Plaza",
				},
				wantCanceled: false,
			},
			{
				name: "GenericDescriptionOnly_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_gen", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "", RawDescription: "Списание средств",
				},
				can: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_gen", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "cancelled", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "", RawDescription: "Списание средств",
				},
				wantCanceled: false,
			},
			{
				name: "MissingMerchant_Blocked",
				pend: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_miss", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "pending", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "Hotel Plaza", RawDescription: "Purchase",
				},
				can: connector.CanonicalBankTransaction{
					ExternalID: "op_p2c_miss", AccountExternalID: "acc_p1", CardExternalID: sptr("card_1"),
					Amount: amtRUB(-50000), AccountAmount: amtRUB(-50000), BookingStatus: "cancelled", OperationType: "purchase",
					TransactionTime: txTime, MerchantName: "", RawDescription: "Purchase",
				},
				wantCanceled: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				famID, usrID, connID, accID, accMap, cardMap := makeEnv(t)
				runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.pend})
				st2 := runIngest(t, famID, connID, usrID, accMap, cardMap, []connector.CanonicalBankTransaction{tc.can})

				var dbStatus, entClass string
				var dbDisc int
				_ = database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
					_ = tx.QueryRow(ctx, `SELECT bt.booking_status, ae.classification FROM public.bank_transactions bt JOIN public.accounting_entries ae ON ae.bank_transaction_id=bt.id WHERE bt.family_id=$1 AND bt.account_id=$2`, famID, accID).Scan(&dbStatus, &entClass)
					_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.reconciliation_discrepancies WHERE family_id=$1`, famID).Scan(&dbDisc)
					return nil
				})
				if tc.wantCanceled {
					if st2.TransactionsUpdated != 1 || dbStatus != "cancelled" || entClass != "excluded" || dbDisc != 0 {
						t.Fatalf("expected clean cancellation: st2=%+v status=%s class=%s disc=%d", st2, dbStatus, entClass, dbDisc)
					}
				} else {
					if st2.TransactionsUpdated != 0 || st2.DiscrepanciesDetected == 0 || dbStatus != "pending" || entClass != "expense" || dbDisc == 0 {
						t.Fatalf("unsafe cancellation was not blocked: st2=%+v status=%s class=%s disc=%d", st2, dbStatus, entClass, dbDisc)
					}
				}
			})
		}
	})
}
