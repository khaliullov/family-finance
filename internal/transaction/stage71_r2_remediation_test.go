package transaction

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
)

func seedCSVPendingHoldWithCard(
	t *testing.T,
	ctx context.Context,
	tx pgx.Tx,
	familyID, ownerUserID, accountID uuid.UUID,
	cardID *uuid.UUID,
	cardMask *string,
	txTime time.Time,
	amtMinor int64,
	mcc *int,
	rawDesc string,
	merchant *string,
) uuid.UUID {
	t.Helper()
	btID := uuid.New()
	fp := domain.ComputeCrossSourceFingerprint(accountID, "pending", nil, txTime, amtMinor, "RUB", rawDesc)
	var maxSeq int
	_ = tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(fingerprint_sequence), 0)
		FROM public.bank_transactions
		WHERE family_id = $1 AND account_id = $2 AND fingerprint_hash = $3
	`, familyID, accountID, fp).Scan(&maxSeq)

	if _, err := tx.Exec(ctx, `
		INSERT INTO public.bank_transactions (
			id, family_id, account_id, card_id, card_mask,
			fingerprint_hash, fingerprint_sequence,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, transaction_time, mcc, raw_description, merchant_name
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7,
			$8, 'RUB', $8, 'RUB',
			'pending', 'purchase', $9, $10, $11, $12
		)
	`, btID, familyID, accountID, cardID, cardMask, fp, maxSeq+1, amtMinor, txTime.UTC(), mcc, rawDesc, merchant); err != nil {
		t.Fatalf("seed pending hold failed: %v", err)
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
		t.Fatalf("seed accounting entry failed: %v", err)
	}
	return btID
}

func TestStage71R2_ADV71R1001_AmountVarianceAndUnresolvedDiscrepancy(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 4, 21, 9, 0, 0, 0, time.UTC)

	t.Run("HotelDeposit_OutOfBoundsWithoutMCCOrAuthID_FlagsDiscrepancyAndPreservesBoth", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		var pendingID uuid.UUID
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_hotel_poc', 'Card', 'checking', 'RUB')
			`, accID, familyID, ownerUserID); err != nil {
				return err
			}
			m := "Hotel Deposit"
			pendingID = seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -45000, nil, "Hotel Deposit", &m)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		batch := []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_hotel_var_40000",
				AccountExternalID: "acc_hotel_poc",
				Amount:            amtRUB(-40000),
				AccountAmount:     amtRUB(-40000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   txTime,
				SettledTime:       &settledTime,
				MerchantName:      "Hotel Deposit",
				RawDescription:    "Hotel Deposit",
			},
		}

		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_hotel_poc": accID})
		if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 || stats.DiscrepanciesDetected != 1 {
			t.Fatalf("expected unresolved discrepancy + preserved posted tx without forced auto-settle, got %+v", stats)
		}

		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var pendingStatus string
			if err := tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE id = $1`, pendingID).Scan(&pendingStatus); err != nil {
				return err
			}
			if pendingStatus != "pending" {
				t.Fatalf("expected original hold to remain pending, got %q", pendingStatus)
			}

			var discCount int
			var recVal string
			if err := tx.QueryRow(ctx, `
				SELECT COUNT(*), MIN(recorded_value)
				FROM public.reconciliation_discrepancies
				WHERE family_id = $1 AND bank_transaction_id = $2 AND field = 'cross_source_identity'
			`, familyID, pendingID).Scan(&discCount, &recVal); err != nil {
				return err
			}
			if discCount != 1 || recVal != "pending_settlement_unresolved:amount_out_of_bounds" {
				t.Fatalf("expected 1 amount_out_of_bounds discrepancy, got count=%d rec=%q", discCount, recVal)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Re-running must remain idempotent without creating duplicate rows or discrepancies.
		stats2 := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, batch, map[string]uuid.UUID{"acc_hotel_poc": accID})
		if stats2.TransactionsIngested != 0 || stats2.TransactionsUpdated != 0 || stats2.TransactionsSkipped != 1 {
			t.Fatalf("expected idempotent retry, got %+v", stats2)
		}
	})

	t.Run("ThresholdBoundary_200BpsSettles_201BpsUnresolvedWithDiscrepancy", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			postedMinor  int64
			wantUpdated  int
			wantIngested int
			wantDisc     int
		}{
			{"Within2PctCap_-102000", -102000, 1, 0, 0},
			{"Outside2PctCap_-102001", -102001, 0, 1, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
				accID := uuid.New()
				if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `
						INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
						VALUES ($1, $2, $3, 'acc_cap', 'Card', 'checking', 'RUB')
					`, accID, familyID, ownerUserID); err != nil {
						return err
					}
					m := "Store Boundary"
					seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -100000, nil, "Store Boundary", &m)
					return nil
				}); err != nil {
					t.Fatal(err)
				}

				stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
					{
						ExternalID:        "op_" + tc.name,
						AccountExternalID: "acc_cap",
						Amount:            amtRUB(tc.postedMinor),
						AccountAmount:     amtRUB(tc.postedMinor),
						OperationType:     "purchase",
						BookingStatus:     "posted",
						TransactionTime:   txTime,
						SettledTime:       &settledTime,
						MerchantName:      "Store Boundary",
						RawDescription:    "Store Boundary",
					},
				}, map[string]uuid.UUID{"acc_cap": accID})
				if stats.TransactionsUpdated != tc.wantUpdated || stats.TransactionsIngested != tc.wantIngested || stats.DiscrepanciesDetected != tc.wantDisc {
					t.Fatalf("%s: got %+v, want upd=%d ing=%d disc=%d", tc.name, stats, tc.wantUpdated, tc.wantIngested, tc.wantDisc)
				}
			})
		}
	})
}

func TestStage71R2_ADV71R1001_CardIdentityMatrix(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 4, 20, 14, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 4, 21, 9, 0, 0, 0, time.UTC)

	setupAccountCards := func(t *testing.T, multi bool) (uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		card1 := uuid.New()
		card2 := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_cards', 'Family Card Account', 'checking', 'RUB')
			`, accID, familyID, ownerUserID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.cards (id, family_id, owner_user_id, account_id, external_id, masked_pan, display_name, payment_system, status)
				VALUES ($1, $2, $3, $4, 'ext_card_1', '*1111', 'Card 1', 'MIR', 'ACTIVE')
			`, card1, familyID, ownerUserID, accID); err != nil {
				return err
			}
			if multi {
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.cards (id, family_id, owner_user_id, account_id, external_id, masked_pan, display_name, payment_system, status)
					VALUES ($1, $2, $3, $4, 'ext_card_2', '*2222', 'Card 2', 'MIR', 'ACTIVE')
				`, card2, familyID, ownerUserID, accID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return familyID, ownerUserID, connID, accID, card1, card2
	}

	sptr := func(s string) *string { return &s }

	t.Run("SameNonNilCardID_SettlesCleanly", func(t *testing.T) {
		familyID, ownerUserID, connID, accID, card1, _ := setupAccountCards(t, true)
		err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, &card1, sptr("*1111"), txTime, -25000, nil, "VkusVill", sptr("VkusVill"))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var stats *SyncStats
		err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			var err error
			stats, err = IngestBatch(ctx, tx, familyID, &connID, nil, []connector.CanonicalBankTransaction{
				{
					ExternalID: "op_card_same", AccountExternalID: "acc_cards",
					CardExternalID: sptr("ext_card_1"),
					Amount:         amtRUB(-25000), AccountAmount: amtRUB(-25000),
					OperationType: "purchase", BookingStatus: "posted",
					TransactionTime: txTime, SettledTime: &settledTime,
					MerchantName: "VkusVill", RawDescription: "VkusVill",
				},
			}, map[string]uuid.UUID{"acc_cards": accID}, map[string]uuid.UUID{"ext_card_1": card1}, ownerUserID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if stats.TransactionsUpdated != 1 || stats.DiscrepanciesDetected != 0 {
			t.Fatalf("expected clean settlement, got %+v", stats)
		}
	})

	t.Run("DifferentNonNilCardIDs_NeverSettleAndBothPreserved", func(t *testing.T) {
		familyID, ownerUserID, connID, accID, card1, card2 := setupAccountCards(t, true)
		err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, &card1, sptr("*1111"), txTime, -25000, nil, "VkusVill", sptr("VkusVill"))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var stats *SyncStats
		err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			var err error
			stats, err = IngestBatch(ctx, tx, familyID, &connID, nil, []connector.CanonicalBankTransaction{
				{
					ExternalID: "op_card_diff_id", AccountExternalID: "acc_cards",
					CardExternalID: sptr("ext_card_2"),
					Amount:         amtRUB(-25000), AccountAmount: amtRUB(-25000),
					OperationType: "purchase", BookingStatus: "posted",
					TransactionTime: txTime, SettledTime: &settledTime,
					MerchantName: "VkusVill", RawDescription: "VkusVill",
				},
			}, map[string]uuid.UUID{"acc_cards": accID}, map[string]uuid.UUID{"ext_card_2": card2}, ownerUserID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 {
			t.Fatalf("expected 0 updates + 1 new tx across distinct cards, got %+v", stats)
		}
	})

	t.Run("CSVMask1111WithNilCardID_vs_OnlineCard2222_HardMaskConflictNeverSettles", func(t *testing.T) {
		familyID, ownerUserID, connID, accID, _, card2 := setupAccountCards(t, true)
		err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			// Simulate CSV pending hold carrying card_mask=*1111 with card_id=NULL
			seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, sptr("*1111"), txTime, -25000, nil, "VkusVill", sptr("VkusVill"))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var stats *SyncStats
		err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			var err error
			stats, err = IngestBatch(ctx, tx, familyID, &connID, nil, []connector.CanonicalBankTransaction{
				{
					ExternalID: "op_mask_conflict", AccountExternalID: "acc_cards",
					CardExternalID: sptr("ext_card_2"),
					Amount:         amtRUB(-25000), AccountAmount: amtRUB(-25000),
					OperationType: "purchase", BookingStatus: "posted",
					TransactionTime: txTime, SettledTime: &settledTime,
					MerchantName: "VkusVill", RawDescription: "VkusVill",
				},
			}, map[string]uuid.UUID{"acc_cards": accID}, map[string]uuid.UUID{"ext_card_2": card2}, ownerUserID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 {
			t.Fatalf("expected CSV *1111 hold NOT to match Online *2222 tx, got %+v", stats)
		}
	})

	t.Run("CSVMask1111WithNilCardID_vs_OnlineCard1111_MatchesAndPreservesMask", func(t *testing.T) {
		familyID, ownerUserID, connID, accID, card1, _ := setupAccountCards(t, true)
		var holdID uuid.UUID
		err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			holdID = seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, sptr("*1111"), txTime, -25000, nil, "VkusVill", sptr("VkusVill"))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var stats *SyncStats
		err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			var err error
			stats, err = IngestBatch(ctx, tx, familyID, &connID, nil, []connector.CanonicalBankTransaction{
				{
					ExternalID: "op_mask_match_1111", AccountExternalID: "acc_cards",
					CardExternalID: sptr("ext_card_1"),
					Amount:         amtRUB(-25000), AccountAmount: amtRUB(-25000),
					OperationType: "purchase", BookingStatus: "posted",
					TransactionTime: txTime, SettledTime: &settledTime,
					MerchantName: "VkusVill", RawDescription: "VkusVill",
				},
			}, map[string]uuid.UUID{"acc_cards": accID}, map[string]uuid.UUID{"ext_card_1": card1}, ownerUserID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if stats.TransactionsUpdated != 1 {
			t.Fatalf("expected CSV *1111 to settle cleanly with Online *1111, got %+v", stats)
		}
		err = database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var status string
			var mask *string
			if err := tx.QueryRow(ctx, `SELECT booking_status, card_mask FROM public.bank_transactions WHERE id = $1`, holdID).Scan(&status, &mask); err != nil {
				return err
			}
			if status != "posted" || mask == nil || *mask != "*1111" {
				t.Fatalf("expected status=posted card_mask=*1111 preserved, got status=%q mask=%v", status, mask)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("SingleCardAccount_OneSidedMissingMask_SettlesCleanly", func(t *testing.T) {
		familyID, ownerUserID, connID, accID, card1, _ := setupAccountCards(t, false)
		err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -25000, nil, "VkusVill", sptr("VkusVill"))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var stats *SyncStats
		err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			var err error
			stats, err = IngestBatch(ctx, tx, familyID, &connID, nil, []connector.CanonicalBankTransaction{
				{
					ExternalID: "op_single_card", AccountExternalID: "acc_cards",
					CardExternalID: sptr("ext_card_1"),
					Amount:         amtRUB(-25000), AccountAmount: amtRUB(-25000),
					OperationType: "purchase", BookingStatus: "posted",
					TransactionTime: txTime, SettledTime: &settledTime,
					MerchantName: "VkusVill", RawDescription: "VkusVill",
				},
			}, map[string]uuid.UUID{"acc_cards": accID}, map[string]uuid.UUID{"ext_card_1": card1}, ownerUserID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if stats.TransactionsUpdated != 1 || stats.DiscrepanciesDetected != 0 {
			t.Fatalf("expected clean single-card settlement, got %+v", stats)
		}
	})

	t.Run("MultiCardAccount_OneSidedMissingMask_FailsClosedWithDiscrepancy", func(t *testing.T) {
		familyID, ownerUserID, connID, accID, _, _ := setupAccountCards(t, true)
		err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, sptr("*1111"), txTime, -25000, nil, "VkusVill", sptr("VkusVill"))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID: "op_multi_missing_card", AccountExternalID: "acc_cards",
				Amount: amtRUB(-25000), AccountAmount: amtRUB(-25000),
				OperationType: "purchase", BookingStatus: "posted",
				TransactionTime: txTime, SettledTime: &settledTime,
				MerchantName: "VkusVill", RawDescription: "VkusVill",
			},
		}, map[string]uuid.UUID{"acc_cards": accID})
		if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 || stats.DiscrepanciesDetected != 1 {
			t.Fatalf("expected fail-closed card ambiguity + discrepancy on multi-card account, got %+v", stats)
		}
	})

	t.Run("InternalDBCardInconsistency_CardIDvsMaskMismatch_NeverSettlesAndFlagsDiscrepancy", func(t *testing.T) {
		familyID, ownerUserID, connID, accID, card1, _ := setupAccountCards(t, true)
		var holdID uuid.UUID
		err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			// Corrupt DB state: card1 points to *1111, but bt.card_mask says *2222
			holdID = seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, &card1, sptr("*2222"), txTime, -25000, nil, "VkusVill", sptr("VkusVill"))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var stats *SyncStats
		err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			var err error
			stats, err = IngestBatch(ctx, tx, familyID, &connID, nil, []connector.CanonicalBankTransaction{
				{
					ExternalID: "op_internal_corrupt", AccountExternalID: "acc_cards",
					CardExternalID: sptr("ext_card_1"),
					Amount:         amtRUB(-25000), AccountAmount: amtRUB(-25000),
					OperationType: "purchase", BookingStatus: "posted",
					TransactionTime: txTime, SettledTime: &settledTime,
					MerchantName: "VkusVill", RawDescription: "VkusVill",
				},
			}, map[string]uuid.UUID{"acc_cards": accID}, map[string]uuid.UUID{"ext_card_1": card1}, ownerUserID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 || stats.DiscrepanciesDetected != 1 {
			t.Fatalf("expected internal_card_inconsistency fail-closed + discrepancy, got %+v", stats)
		}

		err = database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var rec string
			if err := tx.QueryRow(ctx, `
				SELECT recorded_value FROM public.reconciliation_discrepancies
				WHERE family_id = $1 AND bank_transaction_id = $2
			`, familyID, holdID).Scan(&rec); err != nil {
				return err
			}
			if !strings.Contains(rec, "internal_card_inconsistency") {
				t.Fatalf("expected internal_card_inconsistency discrepancy, got %q", rec)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestStage71R2_ADV71R1001_MerchantIdentityMatrix(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	txTime := time.Date(2026, 4, 20, 15, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 4, 21, 9, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	cases := []struct {
		name         string
		pendMerch    *string
		pendDesc     string
		postMerch    string
		postDesc     string
		wantUpdated  int
		wantIngested int
		wantDisc     int
	}{
		{
			name:         "UnrelatedMerchants_RomashkaVsVektor",
			pendMerch:    sptr("ООО Ромашка"),
			pendDesc:     "Оплата Ромашка",
			postMerch:    "ООО Вектор",
			postDesc:     "Оплата Вектор",
			wantUpdated:  0,
			wantIngested: 1,
			wantDisc:     0,
		},
		{
			name:         "GenericParentBrandConflict_YandexMarketVsYandexTaxi",
			pendMerch:    sptr("Yandex"),
			pendDesc:     "Yandex.Market",
			postMerch:    "Yandex",
			postDesc:     "Yandex.Taxi",
			wantUpdated:  0,
			wantIngested: 1,
			wantDisc:     1,
		},
		{
			name:         "ProductLineConflict_YandexGoVsYandexMarket",
			pendMerch:    sptr("Yandex Go"),
			pendDesc:     "Yandex Go",
			postMerch:    "Yandex Market",
			postDesc:     "Yandex Market",
			wantUpdated:  0,
			wantIngested: 1,
			wantDisc:     1,
		},
		{
			name:         "SafeTransliteration_VkusVill",
			pendMerch:    sptr("ВкусВилл"),
			pendDesc:     "Покупка ВкусВилл",
			postMerch:    "Vkusvill",
			postDesc:     "Purchase Vkusvill",
			wantUpdated:  1,
			wantIngested: 0,
			wantDisc:     0,
		},
		{
			name:         "AmbiguousTranslation_AshanVsAuchan",
			pendMerch:    sptr("Ашан"),
			pendDesc:     "Ашан Москва",
			postMerch:    "Auchan",
			postDesc:     "AUCHAN MOSCOW",
			wantUpdated:  0,
			wantIngested: 1,
			wantDisc:     1,
		},
		{
			name:         "MixedScriptHomoglyph_BlocksAutoSettle",
			pendMerch:    nil,
			pendDesc:     "Oplata M\u0430gnit", // Cyrillic 'а' inside Latin token
			postMerch:    "",
			postDesc:     "Magnit",
			wantUpdated:  0,
			wantIngested: 1,
			wantDisc:     1,
		},
		{
			name:         "NumericOnlySharedToken_BlocksAutoSettle",
			pendMerch:    nil,
			pendDesc:     "Payment 12345",
			postMerch:    "",
			postDesc:     "Purchase 12345 Rigla",
			wantUpdated:  0,
			wantIngested: 1,
			wantDisc:     1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
			accID := uuid.New()
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
					VALUES ($1, $2, $3, 'acc_merch', 'Card', 'checking', 'RUB')
				`, accID, familyID, ownerUserID); err != nil {
					return err
				}
				seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -30000, nil, tc.pendDesc, tc.pendMerch)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
				{
					ExternalID:        "op_" + tc.name,
					AccountExternalID: "acc_merch",
					Amount:            amtRUB(-30000),
					AccountAmount:     amtRUB(-30000),
					OperationType:     "purchase",
					BookingStatus:     "posted",
					TransactionTime:   txTime,
					SettledTime:       &settledTime,
					MerchantName:      tc.postMerch,
					RawDescription:    tc.postDesc,
				},
			}, map[string]uuid.UUID{"acc_merch": accID})

			if stats.TransactionsUpdated != tc.wantUpdated || stats.TransactionsIngested != tc.wantIngested || stats.DiscrepanciesDetected != tc.wantDisc {
				t.Fatalf("%s: got %+v, want upd=%d ing=%d disc=%d", tc.name, stats, tc.wantUpdated, tc.wantIngested, tc.wantDisc)
			}
		})
	}

	t.Run("SameStatus_SharedParentYandex_NeverFalseDedupsDifferentSubmerchants", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_same_ym', 'Card', 'checking', 'RUB')
			`, accID, familyID, ownerUserID); err != nil {
				return err
			}
			fp := domain.ComputeCrossSourceFingerprint(accID, "posted", nil, txTime, -30000, "RUB", "Yandex.Market")
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, txTime, &txTime, fp, -30000, nil, "Yandex.Market", sptr("Yandex"))
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_same_status_ytaxi",
				AccountExternalID: "acc_same_ym",
				Amount:            amtRUB(-30000),
				AccountAmount:     amtRUB(-30000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   txTime,
				SettledTime:       &settledTime,
				MerchantName:      "Yandex",
				RawDescription:    "Yandex.Taxi",
			},
		}, map[string]uuid.UUID{"acc_same_ym": accID})
		if stats.TransactionsIngested != 1 || stats.TransactionsSkipped != 0 {
			t.Fatalf("expected Yandex.Taxi same-status tx ingested without suppressing Yandex.Market, got %+v", stats)
		}
	})
}

func TestStage71R2_ADV71R1001_ConcurrentWorkersSameAccount(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
	accID := uuid.New()
	txTime := time.Date(2026, 4, 20, 16, 0, 0, 0, time.UTC)
	settledTime := time.Date(2026, 4, 21, 9, 0, 0, 0, time.UTC)

	if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
			VALUES ($1, $2, $3, 'acc_conc_r2', 'Card', 'checking', 'RUB')
		`, accID, familyID, ownerUserID); err != nil {
			return err
		}
		m := "Hotel Deposit"
		seedCSVPendingHoldWithCard(t, ctx, tx, familyID, ownerUserID, accID, nil, nil, txTime, -45000, nil, "Hotel Deposit", &m)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
				_, err := IngestBatch(ctx, tx, familyID, &connID, nil, []connector.CanonicalBankTransaction{
					{
						ExternalID:        "op_conc_hotel",
						AccountExternalID: "acc_conc_r2",
						Amount:            amtRUB(-40000),
						AccountAmount:     amtRUB(-40000),
						OperationType:     "purchase",
						BookingStatus:     "posted",
						TransactionTime:   txTime,
						SettledTime:       &settledTime,
						MerchantName:      "Hotel Deposit",
						RawDescription:    "Hotel Deposit",
					},
				}, map[string]uuid.UUID{"acc_conc_r2": accID}, map[string]uuid.UUID{}, ownerUserID)
				return err
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent worker failed: %v", err)
		}
	}

	if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		var txCount, pendingCount, discCount int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*),
			       COUNT(*) FILTER (WHERE booking_status = 'pending')
			FROM public.bank_transactions
			WHERE family_id = $1 AND account_id = $2
		`, familyID, accID).Scan(&txCount, &pendingCount); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.reconciliation_discrepancies WHERE family_id = $1`, familyID).Scan(&discCount); err != nil {
			return err
		}
		if txCount != 2 || pendingCount != 1 || discCount != 1 {
			t.Fatalf("expected 2 txs (1 pending, 1 posted) and 1 deduplicated discrepancy, got tx=%d pending=%d disc=%d", txCount, pendingCount, discCount)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
