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

func TestStage71R7_ADV71R6001_OnlineRussianNarratives_PG16(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	t.Run("Priority2_SameStatus_NeverFalselySuppressesR6AndUnseenGenericPhrases", func(t *testing.T) {
		cases := []struct {
			name    string
			exDesc  string
			exMerch *string
			inDesc  string
			inMerch string
			opType  string
		}{
			{"OplataZaInternet_vs_Rostelekom", "Оплата за интернет", nil, "Оплата за интернет - Ростелеком", "Ростелеком", "purchase"},
			{"OplataMobilnoySvyazi_vs_MTS", "Оплата мобильной связи", sptr("Оплата мобильной связи"), "Оплата мобильной связи - МТС", "МТС", "purchase"},
			{"ZachislenieZarplaty_vs_Alfa", "Зачисление зарплаты", nil, "Зачисление зарплаты - ООО Альфа", "", "transfer_in"},
			{"PerevodPoNomeruTelefona_vs_Anna", "Перевод по номеру телефона", nil, "Перевод по номеру телефона - Анна", "", "transfer_out"},
			{"PlataZaObsluzhivanie_vs_Sber", "Плата за обслуживание", nil, "Плата за обслуживание - Сбер", "", "fee"},
			{"VyplataProtsentov_vs_VTB", "Выплата процентов", nil, "Выплата процентов - ВТБ", "", "transfer_in"},
			{"NachislenieKeshbeka_vs_Yandex", "Начисление кэшбэка", nil, "Начисление кэшбэка - ЯПэй", "", "transfer_in"},
			{"PogashenieKredita_vs_Alfa", "Погашение кредита", nil, "Погашение кредита - Альфа", "Альфа", "purchase"},
			{"PerevodFizlitsu_vs_Petr", "Перевод физическому лицу", nil, "Перевод физическому лицу - Петр", "", "transfer_out"},
			{"VkhodyashcheyOperatsii_vs_Ivan", "Входящей операции", nil, "Входящей операции - Иван", "", "transfer_in"},
			{"SpisaniemSredstv_vs_Ozon", "Списанием средств", nil, "Списанием средств - Ozon", "Ozon", "purchase"},
			{"KomissieyBanka_vs_Tinkoff", "Комиссией банка", nil, "Комиссией банка - Тинькофф", "", "fee"},
			{"OplataPoQR_vs_VkusVill", "oplata po qr", nil, "Оплата по QR - ВкусВилл", "ВкусВилл", "purchase"},
			{"Unseen_OplataNeznakomogoSbora_vs_Lukoil", "Оплата незнакомого сбора", sptr("Оплата незнакомого сбора"), "Оплата незнакомого сбора - Лукойл", "Лукойл", "purchase"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				signedAmt, err := NormalizeSignedAmount(tc.opType, 75000)
				if err != nil {
					t.Fatal(err)
				}
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_r7_ru', 'Card', 'checking', 'RUB')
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
						ExternalID:        "op_r7_" + tc.name,
						AccountExternalID: "acc_r7_ru",
						Amount:            amtRUB(signedAmt),
						AccountAmount:     amtRUB(signedAmt),
						OperationType:     tc.opType,
						BookingStatus:     "posted",
						TransactionTime:   txTime.Add(250 * time.Millisecond),
						SettledTime:       &settledTime,
						MerchantName:      tc.inMerch,
						RawDescription:    tc.inDesc,
					},
				}
				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r7_ru": accID})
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

				// Exact ExternalID Priority 1 retry must remain idempotent
				statsRetry := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_r7_ru": accID})
				if statsRetry.TransactionsIngested != 0 || statsRetry.TransactionsSkipped != 1 {
					t.Fatalf("%s: expected Priority 1 retry (0/1), got %+v", tc.name, statsRetry)
				}
			})
		}
	})

	t.Run("PendingToPostedAndCancelled_FailClosedOnReportedAndUnseenNarratives", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			pendDesc  string
			pendMerch *string
			inDesc    string
			inMerch   string
			status    string
			opType    string
		}{
			{"Settle_OplataZaInternet", "Оплата за интернет", nil, "Оплата за интернет - Ростелеком", "Ростелеком", "posted", "purchase"},
			{"Settle_OplataMobilnoySvyazi", "Оплата мобильной связи", sptr("Оплата мобильной связи"), "Оплата мобильной связи - МТС", "МТС", "posted", "purchase"},
			{"Settle_PogashenieKredita", "Погашение кредита", nil, "Погашение кредита - Сбер", "Сбер", "posted", "purchase"},
			{"Settle_OplataNeznakomogoSbora", "Оплата незнакомого сбора", sptr("Оплата незнакомого сбора"), "Оплата незнакомого сбора - Лукойл", "Лукойл", "posted", "purchase"},
			{"Cancel_OplataZaInternet", "Оплата за интернет", nil, "Оплата за интернет - Ростелеком", "Ростелеком", "cancelled", "purchase"},
			{"Cancel_OplataNeznakomogoSbora", "Оплата незнакомого сбора", nil, "Оплата незнакомого сбора - Лукойл", "Лукойл", "cancelled", "purchase"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				var holdID uuid.UUID
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_r7_ps', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					holdID = seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -45000, nil, tc.pendDesc, tc.pendMerch)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				var inSettled *time.Time
				wantDisc := 1
				if tc.status == "posted" {
					inSettled = &settledTime
				} else {
					wantDisc = 0
				}
				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID:        "op_r7_ps_" + tc.name,
						AccountExternalID: "acc_r7_ps",
						Amount:            amtRUB(-45000),
						AccountAmount:     amtRUB(-45000),
						OperationType:     tc.opType,
						BookingStatus:     tc.status,
						TransactionTime:   txTime,
						SettledTime:       inSettled,
						MerchantName:      tc.inMerch,
						RawDescription:    tc.inDesc,
					},
				}, map[string]uuid.UUID{"acc_r7_ps": accID})

				if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 || stats.DiscrepanciesDetected != wantDisc {
					t.Fatalf("%s: expected 0 updated, 1 ingested, %d discrepancy; got %+v", tc.name, wantDisc, stats)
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

	t.Run("PositiveControls_MerchantsWithBankingWords_SettleAndPreservedInPG16", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			pendDesc  string
			pendMerch *string
			postDesc  string
			postMerch string
		}{
			{"InternetPlus", "Интернет Плюс", sptr("Интернет Плюс"), "Оплата за интернет - Интернет Плюс", "Интернет Плюс"},
			{"SvyazBank", "Покупка Связь Банк", sptr("Связь Банк"), "Связь Банк - Москва", "Связь Банк"},
			{"BystrayaOplata", "Быстрая Оплата", sptr("Быстрая Оплата"), "Быстрая Оплата - Москва", "Быстрая Оплата"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_r7_pos', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					_ = seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -32000, nil, tc.pendDesc, tc.pendMerch)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID:        "op_r7_pos_" + tc.name,
						AccountExternalID: "acc_r7_pos",
						Amount:            amtRUB(-32000),
						AccountAmount:     amtRUB(-32000),
						OperationType:     "purchase",
						BookingStatus:     "posted",
						TransactionTime:   txTime,
						SettledTime:       &settledTime,
						MerchantName:      tc.postMerch,
						RawDescription:    tc.postDesc,
					},
				}, map[string]uuid.UUID{"acc_r7_pos": accID})

				if stats.TransactionsUpdated != 1 || stats.TransactionsIngested != 0 || stats.DiscrepanciesDetected != 0 {
					t.Fatalf("%s: expected 1 updated / 0 ingested / 0 discrepancies, got %+v", tc.name, stats)
				}
			})
		}

		t.Run("Priority15_ExternalAuthID_SettlesVkusVill", func(t *testing.T) {
			familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
			accID := uuid.New()
			authID := "AUTH_R7_VKUS"
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `
					INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
					VALUES ($1, $2, $3, 'acc_r7_p15', 'Card', 'checking', 'RUB')
				`, accID, familyID, ownerUserID)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			statsHold := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
				{
					ExternalID:        "hold_r7_p15",
					ExternalAuthID:    &authID,
					AccountExternalID: "acc_r7_p15",
					Amount:            amtRUB(-41000),
					AccountAmount:     amtRUB(-41000),
					OperationType:     "purchase",
					BookingStatus:     "pending",
					TransactionTime:   txTime,
					MerchantName:      "ВкусВилл",
					RawDescription:    "Покупка ВкусВилл",
				},
			}, map[string]uuid.UUID{"acc_r7_p15": accID})
			if statsHold.TransactionsIngested != 1 {
				t.Fatalf("failed to ingest pending hold: %+v", statsHold)
			}

			stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
				{
					ExternalID:        "op_r7_p15",
					ExternalAuthID:    &authID,
					AccountExternalID: "acc_r7_p15",
					Amount:            amtRUB(-41000),
					AccountAmount:     amtRUB(-41000),
					OperationType:     "purchase",
					BookingStatus:     "posted",
					TransactionTime:   txTime,
					SettledTime:       &settledTime,
					MerchantName:      "VkusVill",
					RawDescription:    "VkusVill - Москва",
				},
			}, map[string]uuid.UUID{"acc_r7_p15": accID})

			if stats.TransactionsUpdated != 1 || stats.DiscrepanciesDetected != 0 {
				t.Fatalf("Priority 1.5 settlement failed: %+v", stats)
			}
		})
	})
}
