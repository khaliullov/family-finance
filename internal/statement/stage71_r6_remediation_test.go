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

func TestStage71R6_ADV71R5001_CSVPriority2And3_RussianBoilerplate_PG16(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()
	svc := NewService(appPool, testCryptoKey, NewDefaultParserRegistry())

	txTime := time.Date(2026, 6, 3, 10, 0, 0, 0, time.UTC)
	settled := time.Date(2026, 6, 4, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	t.Run("Priority2_SameStatus_NeverFalselySuppressesGenericRussianPhrases", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			exDesc  string
			exMerch *string
			inDesc  string
			inMerch *string
		}{
			{"OplataZhKU_vs_Mosenergosbyt", "Оплата ЖКУ", nil, "Оплата ЖКУ - Мосэнергосбыт", nil},
			{"SpisanieSredstv_vs_MTS", "Списание средств", nil, "Списание средств - МТС", nil},
			{"SnyatieNalichnykh_vs_VTB", "Снятие наличных", nil, "Снятие наличных - ВТБ", nil},
			{"VkhodyashchiyPerevod_vs_Ivan", "Входящий перевод", nil, "Входящий перевод - Иван", nil},
			{"IskhodyashchiyPerevod_vs_Petr", "Исходящий перевод", nil, "Исходящий перевод - Петр", nil},
			{"VozvratPokupki_vs_Ozon", "Возврат покупки", nil, "Возврат покупки - Ozon", nil},
			{"KomissiyaBanka_vs_VTB", "Комиссия банка", nil, "Комиссия банка - ВТБ", nil},
			{"OplataTovarov_vs_Pyaterochka", "Оплата товаров", nil, "Оплата товаров - Пятёрочка", nil},
			{"PerevodMezhduSchetami_vs_Ivan", "Перевод между счетами", nil, "Перевод между счетами - Иван", nil},
			{"Reversed_VTB_vs_KomissiyaBanka", "Комиссия банка - ВТБ", sptr("ВТБ"), "Комиссия банка", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					seedStatementPostedWithMerchantAndAliases(
						t, ctx, tx, familyID, ownerUserID, accountID,
						sptr("ext_"+tc.name), txTime, &settled, -50000, tc.exMerch, tc.exDesc, true,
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
							AmountMinor: -50000, Currency: "RUB", AccountAmountMinor: -50000, AccountCurrency: "RUB",
							OperationType: "purchase", BookingStatus: "posted", MerchantName: tc.inMerch, RawDescription: tc.inDesc,
						},
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if staged[0].DuplicateStatus != DuplicateStatusNew || staged[0].ResolutionAction != ResolutionActionCommit {
					t.Fatalf("%s: expected new/commit (no suppression), got %s/%s",
						tc.name, staged[0].DuplicateStatus, staged[0].ResolutionAction)
				}
			})
		}
	})

	t.Run("Priority3_PendingSettlementAndCancellation_NeverTriggeredByGenericRussianPhrases", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			pendDesc string
			inDesc   string
			inMerch  *string
			status   string
		}{
			{"Settle_OplataZhKU", "Оплата ЖКУ", "Оплата ЖКУ - Мосэнергосбыт", sptr("Мосэнергосбыт"), "posted"},
			{"Settle_SpisanieSredstv", "Списание средств", "Списание средств - МТС", sptr("МТС"), "posted"},
			{"Settle_SnyatieNalichnykh", "Снятие наличных", "Снятие наличных - ВТБ", sptr("ВТБ"), "posted"},
			{"Settle_VkhodyashchiyPerevod", "Входящий перевод", "Входящий перевод - Иван", nil, "posted"},
			{"Settle_VozvratPokupki", "Возврат покупки", "Возврат покупки - Ozon", sptr("Ozon"), "posted"},
			{"Settle_KomissiyaBanka", "Комиссия банка", "Комиссия банка - ВТБ", nil, "posted"},
			{"Cancel_OplataZhKU", "Оплата ЖКУ", "Оплата ЖКУ - Мосэнергосбыт", nil, "cancelled"},
			{"Cancel_SnyatieNalichnykh", "Снятие наличных", "Снятие наличных - ВТБ", nil, "cancelled"},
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
					t.Fatalf("%s: CSV Priority 3 falsely settled/cancelled! got %+v", tc.name, staged[0])
				}
			})
		}
	})

	t.Run("E2E_PromoteBatch_TwoDistinctOplataZhKU_TransactionsBothPersist", func(t *testing.T) {
		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		mskLoc := time.FixedZone("MSK", 3*3600)
		tUTC := time.Date(2026, 6, 3, 13, 0, 0, 0, mskLoc).UTC()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			seedStatementPostedWithMerchantAndAliases(
				t, ctx, tx, familyID, ownerUserID, accountID,
				sptr("ext_zhku_1"), tUTC, &tUTC, -50000, nil, "Оплата ЖКУ", true,
			)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		csvData := strings.Join([]string{
			`"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма платежа";"Валюта платежа";"Кэшбэк";"Категория";"MCC";"Описание";"Сообщение"`,
			`"Primary Checking";"03.06.2026 13:00:00";"04.06.2026";"*1234";"OK";"-500.00";"RUB";"-500.00";"RUB";"0";"Коммунальные услуги";"4900";"Оплата ЖКУ";"Мосэнергосбыт"`,
		}, "\n")
		batch, err := svc.UploadAndStage(ctx, familyID, ownerUserID, accountID, "zhku.csv", bytes.NewReader([]byte(csvData)), int64(len(csvData)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, ownerUserID, batch.ID, ApproveBatchRequest{}); err != nil {
			t.Fatal(err)
		}
		promRes, err := svc.PromoteBatch(ctx, familyID, ownerUserID, batch.ID)
		if err != nil || promRes.TransactionsCommitted != 1 || promRes.TransactionsSkipped != 0 {
			t.Fatalf("expected 1 committed / 0 skipped on Oplata ZhKU vs Mosenergosbyt, got res=%+v err=%v", promRes, err)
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
}
