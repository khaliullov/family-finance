package statement

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
)

func seedPendingForR5(
	t *testing.T,
	ctx context.Context,
	tx pgx.Tx,
	familyID, ownerUserID, accountID uuid.UUID,
	extID *string,
	txTime time.Time,
	amtMinor int64,
	merchant *string,
	rawDesc string,
	cardMask *string,
) uuid.UUID {
	t.Helper()
	btID := uuid.New()
	fp := ComputeImportFingerprint(accountID, "pending", nil, txTime, amtMinor, "RUB", rawDesc)
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.bank_transactions (
			id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, transaction_time, merchant_name, raw_description, card_mask
		) VALUES (
			$1, $2, $3, $4, $5, 1,
			$6, 'RUB', $6, 'RUB',
			'pending', 'purchase', $7, $8, $9, $10
		)
	`, btID, familyID, accountID, extID, fp, amtMinor, txTime.UTC(), merchant, rawDesc, cardMask); err != nil {
		t.Fatalf("insert pending bank_transaction failed: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.accounting_entries (
			id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification,
			payer_user_id, beneficiary_type, entry_time, is_split, is_manual
		) VALUES (
			gen_random_uuid(), $1, $2, $3, $4, 'RUB', 'expense',
			$5, 'household', $6, FALSE, FALSE
		)
	`, familyID, btID, accountID, amtMinor, ownerUserID, txTime.UTC()); err != nil {
		t.Fatalf("insert pending accounting_entry failed: %v", err)
	}
	return btID
}

func TestStage71R5_CSVNumericRussianAndExternalIDPolicy(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()
	svc := NewService(appPool, testCryptoKey, NewDefaultParserRegistry())

	txTime := time.Date(2026, 5, 12, 10, 15, 30, 0, time.UTC)
	settled := time.Date(2026, 5, 13, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	t.Run("ADV71R4001_002_MatchStagedRows_NeverAutoSkipsNumericOrRussianBoilerplate", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			exDesc  string
			exMerch *string
			inDesc  string
			inMerch *string
			wantAct string
		}{
			{"Numeric_12345_vs_Hotel", "12345", nil, "12345 - Hotel", nil, ResolutionActionPending},
			{"Numeric_366_vs_Card", "36.6", nil, "36.6 - Card", nil, ResolutionActionPending},
			{"Numeric_Pharmacy366_vs_Card", "Pharmacy 36.6", sptr("Pharmacy 36.6"), "Pharmacy 36.6 - Card", sptr("Pharmacy 36.6"), ResolutionActionPending},
			{"Russian_OplataUslug_vs_MTS", "Оплата услуг", nil, "Оплата услуг - МТС", sptr("МТС"), ResolutionActionCommit},
			{"Russian_Perevod_vs_Ivan", "Перевод", nil, "Перевод - Иван", nil, ResolutionActionCommit},
			{"Russian_Platezh_vs_ZhKU", "Платёж", nil, "Платёж - ЖКУ", nil, ResolutionActionCommit},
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
				var res []StagedBankTransaction
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var err error
					res, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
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
				if res[0].ResolutionAction == ResolutionActionSkipDuplicate || res[0].DuplicateStatus == DuplicateStatusConfirmed {
					t.Fatalf("%s: falsely confirmed/skipped duplicate! got %+v", tc.name, res[0])
				}
				if res[0].ResolutionAction != tc.wantAct {
					t.Fatalf("%s: got action=%s, want %s", tc.name, res[0].ResolutionAction, tc.wantAct)
				}
			})
		}
	})

	t.Run("ADV71R4001_PromoteBatch_TOCTOU_Pharmacy366_Card_FailsClosed", func(t *testing.T) {
		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		// Upload & approve T-Bank CSV with "Pharmacy 36.6" + message "Card" before concurrent DB insert exists
		csvPayload := strings.Join([]string{
			`"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма платежа";"Валюта платежа";"Кэшбэк";"Категория";"MCC";"Описание";"Сообщение"`,
			`"Primary Checking";"12.05.2026 13:15:30";"13.05.2026";"*1234";"OK";"-720.00";"RUB";"-720.00";"RUB";"0";"Аптеки";"5912";"Pharmacy 36.6";"Card"`,
		}, "\n")
		batch, err := svc.UploadAndStage(ctx, familyID, ownerUserID, accountID, "ph366.csv", bytes.NewReader([]byte(csvPayload)), int64(len(csvPayload)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ApproveBatch(ctx, familyID, ownerUserID, batch.ID, ApproveBatchRequest{}); err != nil {
			t.Fatal(err)
		}

		// Concurrently insert posted "Pharmacy 36.6" with initial_posted alias matching CSV time
		mskLoc := time.FixedZone("MSK", 3*3600)
		csvTimeUTC := time.Date(2026, 5, 12, 13, 15, 30, 0, mskLoc).UTC()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			seedStatementPostedWithMerchantAndAliases(
				t, ctx, tx, familyID, ownerUserID, accountID,
				nil, csvTimeUTC, &csvTimeUTC, -72000, sptr("Pharmacy 36.6"), "Pharmacy 36.6", true,
			)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		_, err = svc.PromoteBatch(ctx, familyID, ownerUserID, batch.ID)
		if !errors.Is(err, ErrUnresolvedStagedRows) {
			t.Fatalf("expected ErrUnresolvedStagedRows on concurrent Pharmacy 36.6 vs Pharmacy 36.6 - Card, got %v", err)
		}
	})

	t.Run("ADV71R4003_ExternalID_PendingAndPosted_MerchantAndScopeMatrix", func(t *testing.T) {
		type matrixCase struct {
			name           string
			status         string
			sameAccount    bool
			exExtID        *string
			inExtID        *string
			exMerch        *string
			exDesc         string
			inMerch        *string
			inDesc         string
			exCard         *string
			inCard         *string
			seedExtraCard  bool
			wantStat       string
			wantAct        string
			wantPromoteErr bool
			wantSkipCount  int
		}

		cases := []matrixCase{
			{
				name:   "Pending_SameExtID_SameMerchant_ConfirmedSkip",
				status: "pending", sameAccount: true, exExtID: sptr("op_p1"), inExtID: sptr("op_p1"),
				exMerch: sptr("Hotel"), exDesc: "Purchase", inMerch: sptr("Hotel"), inDesc: "Purchase",
				wantStat: DuplicateStatusConfirmed, wantAct: ResolutionActionSkipDuplicate, wantSkipCount: 1,
			},
			{
				name:   "Pending_SameExtID_ConflictingMerchants_FailsClosed",
				status: "pending", sameAccount: true, exExtID: sptr("op_p2"), inExtID: sptr("op_p2"),
				exMerch: sptr("Hotel"), exDesc: "Purchase", inMerch: sptr("VkusVill"), inDesc: "Purchase",
				wantStat: DuplicateStatusPotential, wantAct: ResolutionActionPending, wantPromoteErr: true,
			},
			{
				name:   "Pending_SameExtID_GenericDescBothMissingMerchant_SafeRetry",
				status: "pending", sameAccount: true, exExtID: sptr("op_p3"), inExtID: sptr("op_p3"),
				exMerch: nil, exDesc: "Purchase", inMerch: nil, inDesc: "Purchase",
				wantStat: DuplicateStatusConfirmed, wantAct: ResolutionActionSkipDuplicate, wantSkipCount: 1,
			},
			{
				name:   "Pending_SameExtID_KnownVsMissingMerchant_FailsClosed",
				status: "pending", sameAccount: true, exExtID: sptr("op_p4"), inExtID: sptr("op_p4"),
				exMerch: sptr("VkusVill"), exDesc: "Purchase", inMerch: nil, inDesc: "Purchase",
				wantStat: DuplicateStatusPotential, wantAct: ResolutionActionPending, wantPromoteErr: true,
			},
			{
				name:   "Pending_SameExtID_MissingVsKnownMerchant_FailsClosed",
				status: "pending", sameAccount: true, exExtID: sptr("op_p5"), inExtID: sptr("op_p5"),
				exMerch: nil, exDesc: "Purchase", inMerch: sptr("Hotel"), inDesc: "Purchase",
				wantStat: DuplicateStatusPotential, wantAct: ResolutionActionPending, wantPromoteErr: true,
			},
			{
				name:   "Pending_SameExtID_ReversedConflictingMerchants_FailsClosed",
				status: "pending", sameAccount: true, exExtID: sptr("op_p6"), inExtID: sptr("op_p6"),
				exMerch: sptr("VkusVill"), exDesc: "Purchase - VkusVill", inMerch: sptr("Hotel"), inDesc: "Purchase - Hotel",
				wantStat: DuplicateStatusPotential, wantAct: ResolutionActionPending, wantPromoteErr: true,
			},
			{
				name:   "Pending_DifferentExtID_SameMerchant_NewCommit",
				status: "pending", sameAccount: true, exExtID: sptr("op_p7a"), inExtID: sptr("op_p7b"),
				exMerch: sptr("Hotel"), exDesc: "Hotel", inMerch: sptr("Hotel"), inDesc: "Hotel",
				wantStat: DuplicateStatusNew, wantAct: ResolutionActionCommit, wantSkipCount: 0,
			},
			{
				name:   "Pending_SameExtID_DifferentAccount_NewCommit",
				status: "pending", sameAccount: false, exExtID: sptr("op_shared"), inExtID: sptr("op_shared"),
				exMerch: sptr("Hotel"), exDesc: "Hotel", inMerch: sptr("Hotel"), inDesc: "Hotel",
				wantStat: DuplicateStatusNew, wantAct: ResolutionActionCommit, wantSkipCount: 0,
			},
			{
				name:   "Pending_SameExtID_DifferentCards_FailsClosed",
				status: "pending", sameAccount: true, exExtID: sptr("op_card"), inExtID: sptr("op_card"),
				exMerch: sptr("Hotel"), exDesc: "Hotel", inMerch: sptr("Hotel"), inDesc: "Hotel",
				exCard: sptr("*1111"), inCard: sptr("*2222"),
				wantStat: DuplicateStatusPotential, wantAct: ResolutionActionPending, wantPromoteErr: true,
			},
			{
				name:   "Pending_SameExtID_MultiCardOneSided_FailsClosed",
				status: "pending", sameAccount: true, exExtID: sptr("op_mc"), inExtID: sptr("op_mc"),
				exMerch: sptr("Hotel"), exDesc: "Hotel", inMerch: sptr("Hotel"), inDesc: "Hotel",
				exCard: sptr("*1111"), inCard: nil, seedExtraCard: true,
				wantStat: DuplicateStatusPotential, wantAct: ResolutionActionPending, wantPromoteErr: true,
			},
			{
				name:   "Posted_SameExtID_KnownVsMissingMerchant_FailsClosed",
				status: "posted", sameAccount: true, exExtID: sptr("op_post_miss"), inExtID: sptr("op_post_miss"),
				exMerch: sptr("VkusVill"), exDesc: "Purchase", inMerch: nil, inDesc: "Purchase",
				wantStat: DuplicateStatusPotential, wantAct: ResolutionActionPending, wantPromoteErr: true,
			},
			{
				name:   "Posted_SameExtID_ConflictingCards_FailsClosed",
				status: "posted", sameAccount: true, exExtID: sptr("op_post_card"), inExtID: sptr("op_post_card"),
				exMerch: sptr("Hotel"), exDesc: "Hotel", inMerch: sptr("Hotel"), inDesc: "Hotel",
				exCard: sptr("*1111"), inCard: sptr("*2222"),
				wantStat: DuplicateStatusPotential, wantAct: ResolutionActionPending, wantPromoteErr: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Part 1: Initial staging via MatchStagedRows
				familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
				targetAccountID := accountID
				if !tc.sameAccount {
					targetAccountID = uuid.New()
					if err := database.WithFamilyUserTx(ctx, appPool, familyID, ownerUserID, func(tx pgx.Tx) error {
						_, err := tx.Exec(ctx, `
							INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
							VALUES ($1, $2, $3, 'acc_second', 'Second Card', 'checking', 'RUB', 0, 'manual_initial', NOW())
						`, targetAccountID, familyID, ownerUserID)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				seedExisting := func(tx pgx.Tx) {
					if tc.seedExtraCard {
						if _, err := tx.Exec(ctx, `
							INSERT INTO public.cards (id, family_id, account_id, owner_user_id, masked_pan, display_name, payment_system, is_primary, status)
							VALUES (gen_random_uuid(), $1, $2, $3, '*1111', 'C1', 'MIR', TRUE, 'ACTIVE'),
							       (gen_random_uuid(), $1, $2, $3, '*2222', 'C2', 'MIR', FALSE, 'ACTIVE')
						`, familyID, accountID, ownerUserID); err != nil {
							t.Fatal(err)
						}
					}
					if tc.status == "pending" {
						seedPendingForR5(t, ctx, tx, familyID, ownerUserID, accountID, tc.exExtID, txTime, -50000, tc.exMerch, tc.exDesc, tc.exCard)
					} else {
						fp := ComputeImportFingerprint(accountID, "posted", &settled, txTime, -50000, "RUB", tc.exDesc)
						btID := uuid.New()
						if _, err := tx.Exec(ctx, `
							INSERT INTO public.bank_transactions (
								id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
								amount_minor, currency, account_amount_minor, account_currency,
								booking_status, operation_type, transaction_time, posted_time, merchant_name, raw_description, card_mask
							) VALUES ($1,$2,$3,$4,$5,1,-50000,'RUB',-50000,'RUB','posted','purchase',$6,$7,$8,$9,$10)
						`, btID, familyID, accountID, tc.exExtID, fp, txTime.UTC(), &settled, tc.exMerch, tc.exDesc, tc.exCard); err != nil {
							t.Fatal(err)
						}
						if _, err := tx.Exec(ctx, `
							INSERT INTO public.accounting_entries (
								id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification,
								payer_user_id, beneficiary_type, entry_time, is_split, is_manual
							) VALUES (gen_random_uuid(), $1, $2, $3, -50000, 'RUB', 'expense', $4, 'household', $5, FALSE, FALSE)
						`, familyID, btID, accountID, ownerUserID, txTime.UTC()); err != nil {
							t.Fatal(err)
						}
					}
				}
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					seedExisting(tx)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				inSettled := &settled
				if tc.status == "pending" {
					inSettled = nil
				}
				inRow := StagedRowDTO{
					RowIndex: 1, SourceExternalID: tc.inExtID, CardMask: tc.inCard,
					TransactionTime: txTime, SettledTime: inSettled,
					AmountMinor: -50000, Currency: "RUB", AccountAmountMinor: -50000, AccountCurrency: "RUB",
					OperationType: "purchase", BookingStatus: tc.status, MerchantName: tc.inMerch, RawDescription: tc.inDesc,
				}
				var staged []StagedBankTransaction
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var err error
					staged, err = MatchStagedRows(ctx, tx, familyID, targetAccountID, uuid.New(), []StagedRowDTO{inRow})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if staged[0].DuplicateStatus != tc.wantStat || staged[0].ResolutionAction != tc.wantAct {
					t.Fatalf("MatchStagedRows: got %s/%s, want %s/%s",
						staged[0].DuplicateStatus, staged[0].ResolutionAction, tc.wantStat, tc.wantAct)
				}

				// Part 2: PromoteBatch concurrent TOCTOU revalidation on an initially clean batch
				if !tc.sameAccount {
					return
				}
				fam2, usr2, acc2 := setupStatementTenantFixture(t)
				docID, bID := uuid.New(), uuid.New()
				var stRows []StagedBankTransaction
				if err := database.WithFamilyUserTx(ctx, appPool, fam2, usr2, func(tx pgx.Tx) error {
					var err error
					stRows, err = MatchStagedRows(ctx, tx, fam2, acc2, bID, []StagedRowDTO{inRow})
					if err != nil {
						return err
					}
					if tc.seedExtraCard {
						if _, err := tx.Exec(ctx, `
							INSERT INTO public.cards (id, family_id, account_id, owner_user_id, masked_pan, display_name, payment_system, is_primary, status)
							VALUES (gen_random_uuid(), $1, $2, $3, '*1111', 'C1', 'MIR', TRUE, 'ACTIVE'),
							       (gen_random_uuid(), $1, $2, $3, '*2222', 'C2', 'MIR', FALSE, 'ACTIVE')
						`, fam2, acc2, usr2); err != nil {
							return err
						}
					}
					if _, err := tx.Exec(ctx, `INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1,$2,$3,'r5.csv',10,repeat('5',64),'text/csv','enc')`, docID, fam2, usr2); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status) VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','staged','reconciled')`, bID, fam2, acc2, docID); err != nil {
						return err
					}
					return svc.repo.InsertStagedTransactions(ctx, tx, stRows)
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := svc.ApproveBatch(ctx, fam2, usr2, bID, ApproveBatchRequest{}); err != nil {
					t.Fatal(err)
				}

				// Concurrently insert the existing row AFTER staging+approval
				if err := database.WithFamilyTx(ctx, appPool, fam2, func(tx pgx.Tx) error {
					if tc.status == "pending" {
						seedPendingForR5(t, ctx, tx, fam2, usr2, acc2, tc.exExtID, txTime, -50000, tc.exMerch, tc.exDesc, tc.exCard)
					} else {
						fp := ComputeImportFingerprint(acc2, "posted", &settled, txTime, -50000, "RUB", tc.exDesc)
						btID := uuid.New()
						if _, err := tx.Exec(ctx, `
							INSERT INTO public.bank_transactions (
								id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
								amount_minor, currency, account_amount_minor, account_currency,
								booking_status, operation_type, transaction_time, posted_time, merchant_name, raw_description, card_mask
							) VALUES ($1,$2,$3,$4,$5,1,-50000,'RUB',-50000,'RUB','posted','purchase',$6,$7,$8,$9,$10)
						`, btID, fam2, acc2, tc.exExtID, fp, txTime.UTC(), &settled, tc.exMerch, tc.exDesc, tc.exCard); err != nil {
							return err
						}
						if _, err := tx.Exec(ctx, `
							INSERT INTO public.accounting_entries (
								id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification,
								payer_user_id, beneficiary_type, entry_time, is_split, is_manual
							) VALUES (gen_random_uuid(), $1, $2, $3, -50000, 'RUB', 'expense', $4, 'household', $5, FALSE, FALSE)
						`, fam2, btID, acc2, usr2, txTime.UTC()); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				promRes, promErr := svc.PromoteBatch(ctx, fam2, usr2, bID)
				if tc.wantPromoteErr {
					if !errors.Is(promErr, ErrUnresolvedStagedRows) {
						t.Fatalf("PromoteBatch TOCTOU: expected ErrUnresolvedStagedRows, got res=%+v err=%v", promRes, promErr)
					}
					// Verify ledger untouched (still 1 seeded tx & -50000 entry sum)
					var txCnt int
					var entrySum int64
					_ = database.WithFamilyTx(ctx, appPool, fam2, func(tx pgx.Tx) error {
						_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE family_id=$1`, fam2).Scan(&txCnt)
						_ = tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor),0) FROM public.accounting_entries WHERE family_id=$1`, fam2).Scan(&entrySum)
						return nil
					})
					if txCnt != 1 || entrySum != -50000 {
						t.Fatalf("PromoteBatch TOCTOU mutated ledger unexpectedly: txCnt=%d entrySum=%d", txCnt, entrySum)
					}
				} else {
					if promErr != nil {
						t.Fatalf("PromoteBatch unexpected err=%v", promErr)
					}
					if promRes.TransactionsSkipped != tc.wantSkipCount {
						t.Fatalf("PromoteBatch skipped=%d, want %d (res=%+v)", promRes.TransactionsSkipped, tc.wantSkipCount, promRes)
					}
					var _ = domain.StatusPending
				}
			})
		}
	})

	t.Run("ADV71R4001_002_CSV_Priority3_PendingSettlementAndCancellation_Blocked", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			pendDesc string
			inDesc   string
			inMerch  *string
			status   string
		}{
			{"CSV_Settle_12345_vs_12345Hotel", "12345", "12345 - Hotel", sptr("Hotel"), "posted"},
			{"CSV_Settle_366_vs_366Card", "36.6", "36.6 - Card", nil, "posted"},
			{"CSV_Settle_OplataUslug_vs_MTS", "Оплата услуг", "Оплата услуг - МТС", sptr("МТС"), "posted"},
			{"CSV_Settle_Perevod_vs_Ivan", "Перевод", "Перевод - Иван", nil, "posted"},
			{"CSV_Cancel_12345_vs_12345Hotel", "12345", "12345 - Hotel", sptr("Hotel"), "cancelled"},
			{"CSV_Cancel_OplataUslug_vs_MTS", "Оплата услуг", "Оплата услуг - МТС", sptr("МТС"), "cancelled"},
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
				var res []StagedBankTransaction
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var err error
					res, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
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
				if res[0].ResolutionAction == ResolutionActionApplySettlement ||
					res[0].DuplicateStatus == DuplicateStatusSettlementUpdate ||
					res[0].ResolutionAction == ResolutionActionReleasePending ||
					res[0].DuplicateStatus == DuplicateStatusCancellationUpdate {
					t.Fatalf("%s: CSV Priority 3 falsely settled/cancelled pending hold! got %+v", tc.name, res[0])
				}
			})
		}
	})
}
