package statement

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
)

func TestStage71R7_ADV71R6001_CSVAndPromoteBatch_RussianNarratives_PG16(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()
	svc := NewService(appPool, testCryptoKey, NewDefaultParserRegistry())

	txTime := time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)
	settled := time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	t.Run("CSVPriority2_NeverFalselySuppressesReportedAndUnseenNarratives", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			exDesc     string
			exMerch    *string
			inDesc     string
			inMerch    *string
			opType     string
			amt        int64
			wantStatus string
			wantAction string
		}{
			{"OplataZaInternet_vs_Rostelekom", "Оплата за интернет", sptr("Оплата за интернет"), "Оплата за интернет - Ростелеком", nil, "purchase", -50000, DuplicateStatusNew, ResolutionActionCommit},
			{"OplataMobilnoySvyazi_vs_MTS", "Оплата мобильной связи", sptr("Оплата мобильной связи"), "Оплата мобильной связи - МТС", sptr("МТС"), "purchase", -50000, DuplicateStatusNew, ResolutionActionCommit},
			{"ZachislenieZarplaty_vs_Alfa", "Зачисление зарплаты", nil, "Зачисление зарплаты - ООО Альфа", nil, "transfer_in", 1500000, DuplicateStatusNew, ResolutionActionCommit},
			{"PerevodPoNomeruTelefona_vs_Anna", "Перевод по номеру телефона", nil, "Перевод по номеру телефона - Анна", nil, "transfer_out", -50000, DuplicateStatusNew, ResolutionActionCommit},
			{"PlataZaObsluzhivanie_vs_Sber", "Плата за обслуживание", nil, "Плата за обслуживание - Сбер", nil, "fee", -9900, DuplicateStatusNew, ResolutionActionCommit},
			{"PogashenieKredita_vs_Alfa", "Погашение кредита", nil, "Погашение кредита - Альфа", sptr("Альфа"), "purchase", -250000, DuplicateStatusNew, ResolutionActionCommit},
			{"NachislenieKeshbeka_vs_Yandex", "Начисление кэшбэка", nil, "Начисление кэшбэка - ЯПэй", nil, "transfer_in", 5000, DuplicateStatusNew, ResolutionActionCommit},
			{"VyplataProtsentov_vs_VTB", "Выплата процентов", nil, "Выплата процентов - ВТБ", nil, "transfer_in", 12000, DuplicateStatusNew, ResolutionActionCommit},
			{"VkhodyashcheyOperatsii_vs_Ivan", "Входящей операции", nil, "Входящей операции - Иван", nil, "transfer_in", 50000, DuplicateStatusNew, ResolutionActionCommit},
			{"SpisaniemSredstv_vs_Ozon", "Списанием средств", nil, "Списанием средств - Ozon", nil, "purchase", -50000, DuplicateStatusNew, ResolutionActionCommit},
			{"KomissieyBanka_vs_Tinkoff", "Комиссией банка", nil, "Комиссией банка - Тинькофф", nil, "fee", -5900, DuplicateStatusNew, ResolutionActionCommit},
			{"PerevodMezhduSvoimiSchetami", "Перевод между своими счетами", nil, "Перевод между своими счетами - ВТБ", nil, "transfer_out", -50000, DuplicateStatusNew, ResolutionActionCommit},
			{"Unseen_OplataNeznakomogoSbora_WithMerch_ManualReview", "Оплата незнакомого сбора", sptr("Оплата незнакомого сбора"), "Оплата незнакомого сбора - Лукойл", sptr("Лукойл"), "purchase", -50000, DuplicateStatusPotential, ResolutionActionPending},
			{"Unseen_OplataNeznakomogoSbora_NoMerch_ManualReview", "Оплата незнакомого сбора", sptr("Оплата незнакомого сбора"), "Оплата незнакомого сбора - Лукойл", nil, "purchase", -50000, DuplicateStatusPotential, ResolutionActionPending},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					seedStatementPostedWithMerchantAndAliases(
						t, ctx, tx, familyID, ownerUserID, accountID,
						sptr("ext_r7_"+tc.name), txTime, &settled, tc.amt, tc.exMerch, tc.exDesc, true,
					)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				var staged []StagedBankTransaction
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var err error
					staged, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
						{
							RowIndex: 1, TransactionTime: txTime, SettledTime: &settled,
							AmountMinor: tc.amt, Currency: "RUB", AccountAmountMinor: tc.amt, AccountCurrency: "RUB",
							OperationType: tc.opType, BookingStatus: "posted", MerchantName: tc.inMerch, RawDescription: tc.inDesc,
						},
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if staged[0].DuplicateStatus != tc.wantStatus || staged[0].ResolutionAction != tc.wantAction {
					t.Fatalf("%s: expected %s/%s (never auto-skipped), got %s/%s",
						tc.name, tc.wantStatus, tc.wantAction, staged[0].DuplicateStatus, staged[0].ResolutionAction)
				}
			})
		}
	})

	t.Run("CSVPriority3_PendingSettlementAndCancellationFailClosed", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			pendDesc string
			inDesc   string
			inMerch  *string
			status   string
		}{
			{"Settle_OplataZaInternet", "Оплата за интернет", "Оплата за интернет - Ростелеком", sptr("Ростелеком"), "posted"},
			{"Settle_OplataMobilnoySvyazi", "Оплата мобильной связи", "Оплата мобильной связи - МТС", sptr("МТС"), "posted"},
			{"Settle_PogashenieKredita", "Погашение кредита", "Погашение кредита - Альфа", sptr("Альфа"), "posted"},
			{"Settle_OplataNeznakomogoSbora", "Оплата незнакомого сбора", "Оплата незнакомого сбора - Лукойл", sptr("Лукойл"), "posted"},
			{"Cancel_OplataZaInternet", "Оплата за интернет", "Оплата за интернет - Ростелеком", nil, "cancelled"},
			{"Cancel_OplataNeznakomogoSbora", "Оплата незнакомого сбора", "Оплата незнакомого сбора - Лукойл", nil, "cancelled"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					seedPendingForR5(t, ctx, tx, familyID, ownerUserID, accountID, nil, txTime, -45000, nil, tc.pendDesc, sptr("*1234"))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				inSettled := &settled
				if tc.status == "cancelled" {
					inSettled = nil
				}
				var staged []StagedBankTransaction
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var err error
					staged, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
						{
							RowIndex: 1, TransactionTime: txTime, SettledTime: inSettled,
							AmountMinor: -45000, Currency: "RUB", AccountAmountMinor: -45000, AccountCurrency: "RUB",
							OperationType: "purchase", BookingStatus: tc.status, MerchantName: tc.inMerch, RawDescription: tc.inDesc, CardMask: sptr("*1234"),
						},
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if staged[0].ResolutionAction == ResolutionActionApplySettlement ||
					staged[0].DuplicateStatus == DuplicateStatusSettlementUpdate ||
					staged[0].ResolutionAction == ResolutionActionReleasePending ||
					staged[0].DuplicateStatus == DuplicateStatusCancellationUpdate {
					t.Fatalf("%s: CSV Priority 3 falsely settled/cancelled: %+v", tc.name, staged[0])
				}
			})
		}
	})

	t.Run("E2E_UploadApprovePromote_OplataZaInternetAndInternetPlus_PG16", func(t *testing.T) {
		mskLoc := time.FixedZone("MSK", 3*3600)
		tUTC := time.Date(2026, 7, 3, 13, 0, 0, 0, mskLoc).UTC()

		t.Run("GenericOplataZaInternet_vs_BrandedRostelekom_BothPersist", func(t *testing.T) {
			familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				seedStatementPostedWithMerchantAndAliases(
					t, ctx, tx, familyID, ownerUserID, accountID,
					sptr("ext_net_1"), tUTC, &tUTC, -50000, sptr("Оплата за интернет"), "Оплата за интернет", true,
				)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			csvData := strings.Join([]string{
				`"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма платежа";"Валюта платежа";"Кэшбэк";"Категория";"MCC";"Описание";"Сообщение"`,
				`"Primary Checking";"03.07.2026 13:00:00";"04.07.2026";"*1234";"OK";"-500.00";"RUB";"-500.00";"RUB";"0";"Связь";"4814";"Оплата за интернет";"Ростелеком"`,
			}, "\n")
			batch, err := svc.UploadAndStage(ctx, familyID, ownerUserID, accountID, "net.csv", bytes.NewReader([]byte(csvData)), int64(len(csvData)), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ApproveBatch(ctx, familyID, ownerUserID, batch.ID, ApproveBatchRequest{}); err != nil {
				t.Fatal(err)
			}
			promRes, err := svc.PromoteBatch(ctx, familyID, ownerUserID, batch.ID)
			if err != nil || promRes.TransactionsCommitted != 1 || promRes.TransactionsSkipped != 0 {
				t.Fatalf("expected 1 committed / 0 skipped, got res=%+v err=%v", promRes, err)
			}
			var txCnt int
			var sumMinor int64
			_ = database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, familyID).Scan(&txCnt)
				_ = tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1`, familyID).Scan(&sumMinor)
				return nil
			})
			if txCnt != 2 || sumMinor != -100000 {
				t.Fatalf("ledger mismatch txCnt=%d sumMinor=%d (want 2, -100000)", txCnt, sumMinor)
			}
		})

		t.Run("PositiveControl_InternetPlus_vs_GenericOplataZaInternet_NoFalseMerge", func(t *testing.T) {
			familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				seedStatementPostedWithMerchantAndAliases(
					t, ctx, tx, familyID, ownerUserID, accountID,
					sptr("ext_iplus_1"), tUTC, &tUTC, -50000, sptr("Интернет Плюс"), "Интернет Плюс", true,
				)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			csvData := strings.Join([]string{
				`"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма платежа";"Валюта платежа";"Кэшбэк";"Категория";"MCC";"Описание";"Сообщение"`,
				`"Primary Checking";"03.07.2026 13:00:00";"04.07.2026";"*1234";"OK";"-500.00";"RUB";"-500.00";"RUB";"0";"Связь";"4814";"Оплата за интернет";""`,
			}, "\n")
			batch, err := svc.UploadAndStage(ctx, familyID, ownerUserID, accountID, "iplus.csv", bytes.NewReader([]byte(csvData)), int64(len(csvData)), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ApproveBatch(ctx, familyID, ownerUserID, batch.ID, ApproveBatchRequest{}); err != nil {
				t.Fatal(err)
			}
			promRes, err := svc.PromoteBatch(ctx, familyID, ownerUserID, batch.ID)
			if err != nil || promRes.TransactionsCommitted != 1 {
				t.Fatalf("expected 1 committed for generic CSV vs Internet Plus, got res=%+v err=%v", promRes, err)
			}
			var txCnt int
			_ = database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, familyID).Scan(&txCnt)
				return nil
			})
			if txCnt != 2 {
				t.Fatalf("expected 2 distinct transactions, got %d", txCnt)
			}
		})
	})
}
