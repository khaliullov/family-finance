package statement

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
)

func seedStatementPostedWithMerchantAndAliases(
	t *testing.T,
	ctx context.Context,
	tx pgx.Tx,
	familyID, ownerUserID, accountID uuid.UUID,
	extID *string,
	txTime time.Time,
	postedTime *time.Time,
	amtMinor int64,
	merchant *string,
	rawDesc string,
	withAliases bool,
) uuid.UUID {
	t.Helper()
	btID := uuid.New()
	fp := ComputeImportFingerprint(accountID, "posted", postedTime, txTime, amtMinor, "RUB", rawDesc)
	var maxSeq int
	_ = tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(fingerprint_sequence), 0)
		FROM public.bank_transactions
		WHERE family_id=$1 AND account_id=$2 AND fingerprint_hash=$3
	`, familyID, accountID, fp).Scan(&maxSeq)
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.bank_transactions (
			id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, transaction_time, posted_time, merchant_name, raw_description
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, 'RUB', $7, 'RUB',
			'posted', 'purchase', $8, $9, $10, $11
		)
	`, btID, familyID, accountID, extID, fp, maxSeq+1, amtMinor, txTime.UTC(), postedTime, merchant, rawDesc); err != nil {
		t.Fatalf("insert bank_transaction failed: %v", err)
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
		t.Fatalf("insert accounting_entry failed: %v", err)
	}
	if withAliases {
		crossFPs := domain.ComputeCrossSourceCandidateFingerprints(accountID, "posted", postedTime, txTime, amtMinor, "RUB", rawDesc)
		for _, afp := range crossFPs {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transaction_fingerprint_aliases (
					family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type
				) VALUES ($1, $2, $3, $4, 'initial_posted')
				ON CONFLICT DO NOTHING
			`, familyID, accountID, btID, afp); err != nil {
				t.Fatalf("insert alias failed: %v", err)
			}
		}
	}
	return btID
}

func TestStage71R4_ADV71R3002_CSVPriority2And4MerchantContradiction(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC)
	settled := time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	t.Run("CaseA_HotelVsVkusVill_WithAliases_Priority2_And_WithoutAliases_Priority4", func(t *testing.T) {
		for _, withAliases := range []bool{true, false} {
			subName := "Priority4_NoAliases"
			var extPtr *string
			if withAliases {
				subName = "Priority2_WithPrefixAliases"
				extPtr = sptr("online_hotel_ext")
			}
			t.Run(subName, func(t *testing.T) {
				familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					seedStatementPostedWithMerchantAndAliases(
						t, ctx, tx, familyID, ownerUserID, accountID,
						extPtr, txTime, &settled, -50000, sptr("Hotel"), "Purchase - Hotel", withAliases,
					)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				var result []StagedBankTransaction
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var err error
					result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
						{
							RowIndex:           1,
							TransactionTime:    txTime,
							SettledTime:        &settled,
							AmountMinor:        -50000,
							Currency:           "RUB",
							AccountAmountMinor: -50000,
							AccountCurrency:    "RUB",
							OperationType:      "purchase",
							BookingStatus:      "posted",
							MerchantName:       sptr("VkusVill"),
							RawDescription:     "Purchase - VkusVill",
						},
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if len(result) != 1 || result[0].DuplicateStatus != DuplicateStatusNew || result[0].ResolutionAction != ResolutionActionCommit {
					t.Fatalf("%s: expected new/commit (no suppression across Hotel vs VkusVill), got %+v", subName, result)
				}
			})
		}
	})

	t.Run("CaseB_PrefixAliasesAcrossGenericOperations_NeverCrossSuppress", func(t *testing.T) {
		pairs := []struct {
			name     string
			exMerch  *string
			exDesc   string
			stMerch  *string
			stDesc   string
			wantStat string
			wantAct  string
		}{
			{"Hotel_vs_VkusVill", sptr("Hotel"), "Purchase - Hotel", sptr("VkusVill"), "Purchase - VkusVill", DuplicateStatusNew, ResolutionActionCommit},
			{"YandexMarket_vs_YandexTaxi", sptr("Yandex"), "Purchase - Yandex.Market", sptr("Yandex"), "Purchase - Yandex.Taxi", DuplicateStatusPotential, ResolutionActionPending},
			{"NilHotel_vs_EmptyVkusVill", nil, "Purchase - Hotel", sptr(""), "Purchase - VkusVill", DuplicateStatusNew, ResolutionActionCommit},
			{"StopwordCategoryOnly_Bakery_vs_BakeryCard_NeverAutoSkips", nil, "Bakery", nil, "Bakery - Card", DuplicateStatusNew, ResolutionActionCommit},
			{"NumericBrand_Pharmacy366_vs_Receipt42_NeverAutoSkips", nil, "Pharmacy 36.6 - Receipt 42", nil, "Pharmacy 36.6", DuplicateStatusPotential, ResolutionActionPending},
			{"SafeSameMerchant_CoffeeSpot", nil, "Coffee Spot", nil, "Coffee Spot - CSV", DuplicateStatusConfirmed, ResolutionActionSkipDuplicate},
		}

		for _, tc := range pairs {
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

				var result []StagedBankTransaction
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					var err error
					result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
						{
							RowIndex:           1,
							TransactionTime:    txTime,
							SettledTime:        &settled,
							AmountMinor:        -50000,
							Currency:           "RUB",
							AccountAmountMinor: -50000,
							AccountCurrency:    "RUB",
							OperationType:      "purchase",
							BookingStatus:      "posted",
							MerchantName:       tc.stMerch,
							RawDescription:     tc.stDesc,
						},
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if result[0].DuplicateStatus != tc.wantStat || result[0].ResolutionAction != tc.wantAct {
					t.Fatalf("%s: got %s/%s, want %s/%s", tc.name, result[0].DuplicateStatus, result[0].ResolutionAction, tc.wantStat, tc.wantAct)
				}
			})
		}
	})

	t.Run("CaseC_And_CaseD_MissingMerchantAndReversedOrdering", func(t *testing.T) {
		combos := []struct {
			name    string
			exMerch *string
			exDesc  string
			stMerch *string
			stDesc  string
			wantAct string
		}{
			{"KnownBoth_PurchaseGeneric", sptr("Hotel"), "Purchase", sptr("VkusVill"), "Purchase", ResolutionActionCommit},
			{"MissingOne_PurchaseHotel_vs_Purchase", sptr("Hotel"), "Purchase - Hotel", nil, "Purchase", ResolutionActionCommit},
			{"MissingBoth_Purchase_vs_PurchaseVkusVill", nil, "Purchase", nil, "Purchase - VkusVill", ResolutionActionCommit},
			{"EmptyMerchant_Payment_vs_PaymentOzon", sptr(""), "Payment", sptr(""), "Payment - Ozon", ResolutionActionCommit},
			{"Transaction_vs_TransactionVkusVill", nil, "Transaction", sptr("VkusVill"), "Transaction - VkusVill", ResolutionActionCommit},
			{"POSTransaction_vs_POSPushkin", nil, "POS transaction", sptr("Pushkin"), "POS transaction - Pushkin", ResolutionActionCommit},
		}
		for _, tc := range combos {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					seedStatementPostedWithMerchantAndAliases(
						t, ctx, tx, familyID, ownerUserID, accountID,
						nil, txTime, &settled, -50000, tc.exMerch, tc.exDesc, true,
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
							OperationType: "purchase", BookingStatus: "posted", MerchantName: tc.stMerch, RawDescription: tc.stDesc,
						},
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if res[0].ResolutionAction != tc.wantAct {
					t.Fatalf("%s: got action=%s, want %s (status=%s)", tc.name, res[0].ResolutionAction, tc.wantAct, res[0].DuplicateStatus)
				}
			})
		}

		// Reversed order batch [VkusVill, Hotel] vs [Hotel, VkusVill] against DB Hotel: only matching row deduplicates.
		for _, order := range []string{"HotelThenVkusVill", "VkusVillThenHotel"} {
			familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				seedStatementPostedWithMerchantAndAliases(
					t, ctx, tx, familyID, ownerUserID, accountID,
					sptr("ext_h1"), txTime, &settled, -50000, sptr("Hotel"), "Purchase - Hotel", true,
				)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			hotelRow := StagedRowDTO{RowIndex: 1, TransactionTime: txTime, SettledTime: &settled, AmountMinor: -50000, Currency: "RUB", AccountAmountMinor: -50000, AccountCurrency: "RUB", OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("Hotel"), RawDescription: "Purchase - Hotel"}
			vkRow := StagedRowDTO{RowIndex: 2, TransactionTime: txTime, SettledTime: &settled, AmountMinor: -50000, Currency: "RUB", AccountAmountMinor: -50000, AccountCurrency: "RUB", OperationType: "purchase", BookingStatus: "posted", MerchantName: sptr("VkusVill"), RawDescription: "Purchase - VkusVill"}
			var batch []StagedRowDTO
			if order == "HotelThenVkusVill" {
				batch = []StagedRowDTO{hotelRow, vkRow}
			} else {
				batch = []StagedRowDTO{vkRow, hotelRow}
			}
			var res []StagedBankTransaction
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				var err error
				res, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), batch)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if order == "HotelThenVkusVill" {
				if res[0].ResolutionAction != ResolutionActionSkipDuplicate || res[1].ResolutionAction != ResolutionActionCommit {
					t.Fatalf("%s failed: row0=%s row1=%s", order, res[0].ResolutionAction, res[1].ResolutionAction)
				}
			} else {
				if res[0].ResolutionAction != ResolutionActionCommit || res[1].ResolutionAction != ResolutionActionSkipDuplicate {
					t.Fatalf("%s failed: row0=%s row1=%s", order, res[0].ResolutionAction, res[1].ResolutionAction)
				}
			}
		}
	})

	t.Run("ADV71R3003_Priority3_TransactionStopwordNeverAutoSettles", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			pendDesc string
			postDesc string
			postM    *string
		}{
			{"Transaction_vs_TransactionVkusVill", "Transaction", "Transaction - VkusVill", sptr("VkusVill")},
			{"POSTransaction_vs_POSPushkin", "POS transaction", "POS transaction - Pushkin", sptr("Pushkin")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					fp := ComputeImportFingerprint(accountID, "pending", nil, txTime, -45000, "RUB", tc.pendDesc)
					pendID := uuid.New()
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.bank_transactions (
							id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
							amount_minor, currency, account_amount_minor, account_currency,
							booking_status, operation_type, transaction_time, raw_description
						) VALUES ($1, $2, $3, $4, 1, -45000, 'RUB', -45000, 'RUB', 'pending', 'purchase', $5, $6)
					`, pendID, familyID, accountID, fp, txTime.UTC(), tc.pendDesc); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounting_entries (
							id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification,
							payer_user_id, beneficiary_type, entry_time, is_split, is_manual
						) VALUES (
							gen_random_uuid(), $1, $2, $3, -45000, 'RUB', 'expense',
							$4, 'household', $5, FALSE, FALSE
						)
					`, familyID, pendID, accountID, ownerUserID, txTime.UTC()); err != nil {
						return err
					}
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
							AmountMinor: -45000, Currency: "RUB", AccountAmountMinor: -45000, AccountCurrency: "RUB",
							OperationType: "purchase", BookingStatus: "posted", MerchantName: tc.postM, RawDescription: tc.postDesc,
						},
					})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				_ = ownerUserID
				if res[0].ResolutionAction == ResolutionActionApplySettlement || res[0].DuplicateStatus == DuplicateStatusSettlementUpdate {
					t.Fatalf("%s: generic stopword falsely auto-settled in CSV Priority 3! got %+v", tc.name, res[0])
				}
			})
		}
	})
}
