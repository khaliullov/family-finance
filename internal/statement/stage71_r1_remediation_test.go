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

func seedStatementPostedRow(
	t *testing.T,
	ctx context.Context,
	tx pgx.Tx,
	familyID, ownerUserID, accountID uuid.UUID,
	extID *string,
	txTime time.Time,
	postedTime *time.Time,
	fp string,
	amtMinor int64,
	rawDesc string,
) uuid.UUID {
	t.Helper()
	btID := uuid.New()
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
			booking_status, operation_type, transaction_time, posted_time, raw_description
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, 'RUB', $7, 'RUB',
			'posted', 'purchase', $8, $9, $10
		)
	`, btID, familyID, accountID, extID, fp, maxSeq+1, amtMinor, txTime.UTC(), postedTime, rawDesc); err != nil {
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
	return btID
}

func TestStage71R1_CSV_ADV71001_NoFalseSuppressionOnSharedPostedTime(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()

	midnight := time.Date(2026, 4, 16, 0, 0, 0, 0, time.UTC)
	morning := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	afternoon := time.Date(2026, 4, 15, 14, 0, 0, 0, time.UTC)

	t.Run("Priority4_SharedMidnightPostedTime_DoesNotSuppressAfternoonCSV", func(t *testing.T) {
		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		extMorning := "online_morning_1"
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			fpMorning := domain.ComputeCrossSourceFingerprint(accountID, "posted", nil, morning, -50000, "RUB", "Coffee Spot")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, &extMorning, morning, &midnight, fpMorning, -50000, "Coffee Spot")
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// CSV afternoon purchase 4h later with identical amount, desc, and shared midnight settled_time
		var result []StagedBankTransaction
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var err error
			result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    afternoon,
					SettledTime:        &midnight,
					AmountMinor:        -50000,
					Currency:           "RUB",
					AccountAmountMinor: -50000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					RawDescription:     "Coffee Spot",
				},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// Pass 1 must NOT silently confirm/skip against the 10:00 morning tx via midnight settledTime;
		// Pass 2 routes external-ID cross-source candidate to explicit pending user review (not skipped duplicate).
		if len(result) != 1 || result[0].DuplicateStatus != DuplicateStatusPotential || result[0].ResolutionAction != ResolutionActionPending {
			t.Fatalf("ADV-71-001 Priority4 regression: want potential_duplicate/pending (not confirmed/skip), got %+v", result)
		}
	})

	t.Run("Priority2_LegacySettledTimeHashCollision_DoesNotSuppressAfternoonCSV", func(t *testing.T) {
		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			// Legacy row hashed by midnight settledTime
			fpSettled := ComputeImportFingerprint(accountID, "posted", &midnight, morning, -50000, "RUB", "Coffee Spot")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, morning, &midnight, fpSettled, -50000, "Coffee Spot")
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
					TransactionTime:    afternoon,
					SettledTime:        &midnight,
					AmountMinor:        -50000,
					Currency:           "RUB",
					AccountAmountMinor: -50000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					RawDescription:     "Coffee Spot",
				},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(result) != 1 || result[0].DuplicateStatus != DuplicateStatusNew || result[0].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("ADV-71-001 Priority2 regression: want new/commit, got %+v", result)
		}
	})
}

func TestStage71R1_CSV_ADV71003_Priority4ExactnessAndMultiplicity(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()

	tExact := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	tDrift := tExact.Add(1 * time.Second)

	t.Run("Exact0sBeats1sDriftInPriority4Pass1", func(t *testing.T) {
		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		var idDrift, idExact uuid.UUID
		extDrift, extExact := "ext_drift", "ext_exact"
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			// Insert 1s drift first, 0s exact second
			fpDrift := domain.ComputeCrossSourceFingerprint(accountID, "posted", &tDrift, tDrift, -42000, "RUB", "Metro Coffee")
			idDrift = seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, &extDrift, tDrift, &tDrift, fpDrift, -42000, "Metro Coffee")
			fpExact := domain.ComputeCrossSourceFingerprint(accountID, "posted", &tExact, tExact, -42000, "RUB", "Metro Coffee")
			idExact = seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, &extExact, tExact, &tExact, fpExact, -42000, "Metro Coffee")
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Force Priority 4 Pass 1 via CSV description suffix ("Metro Coffee - Bonus") so Priority 2 alias hash doesn't match verbatim if any
		var result []StagedBankTransaction
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var err error
			result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    tExact,
					SettledTime:        &tExact,
					AmountMinor:        -42000,
					Currency:           "RUB",
					AccountAmountMinor: -42000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					RawDescription:     "Metro Coffee - Paid by card",
				},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(result) != 1 || result[0].MatchedExistingTxID == nil || *result[0].MatchedExistingTxID != idExact {
			t.Fatalf("expected Priority4 to pick exact %s (not drift %s), got %+v", idExact, idDrift, result)
		}
	})

	t.Run("UncheckedMultiplicity_FailsClosedToPendingReview", func(t *testing.T) {
		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		ext1, ext2 := "ext_m1", "ext_m2"
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			fp := domain.ComputeCrossSourceFingerprint(accountID, "posted", &tExact, tExact, -30000, "RUB", "Nordic Bakery")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, &ext1, tExact, &tExact, fp, -30000, "Nordic Bakery")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, &ext2, tExact, &tExact, fp, -30000, "Nordic Bakery")
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Single CSV row against 2 DB rows at exact timestamp -> fail closed to pending review (not confirmed skip)
		var single []StagedBankTransaction
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var err error
			single, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    tExact,
					SettledTime:        &tExact,
					AmountMinor:        -30000,
					Currency:           "RUB",
					AccountAmountMinor: -30000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					RawDescription:     "Nordic Bakery - Card",
				},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(single) != 1 || single[0].DuplicateStatus != DuplicateStatusPotential || single[0].ResolutionAction != ResolutionActionPending {
			t.Fatalf("ADV-71-003 Priority4 multiplicity defect: want potential/pending, got %+v", single)
		}

		// Parity 2 CSV rows against 2 homogeneous DB rows -> both confirm cleanly
		var pair []StagedBankTransaction
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var err error
			pair, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				{
					RowIndex:           1,
					TransactionTime:    tExact,
					SettledTime:        &tExact,
					AmountMinor:        -30000,
					Currency:           "RUB",
					AccountAmountMinor: -30000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					RawDescription:     "Nordic Bakery - Card",
				},
				{
					RowIndex:           2,
					TransactionTime:    tExact,
					SettledTime:        &tExact,
					AmountMinor:        -30000,
					Currency:           "RUB",
					AccountAmountMinor: -30000,
					AccountCurrency:    "RUB",
					OperationType:      "purchase",
					BookingStatus:      "posted",
					RawDescription:     "Nordic Bakery - Card",
				},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(pair) != 2 || pair[0].DuplicateStatus != DuplicateStatusConfirmed || pair[1].DuplicateStatus != DuplicateStatusConfirmed {
			t.Fatalf("expected 2 homogeneous matches confirmed, got %+v", pair)
		}
	})
}
