package statement

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
)

func TestStage71R2_CSV_ADV71R1002_Priority2BatchMultiplicity(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()

	midnight := time.Date(2026, 4, 16, 0, 0, 0, 0, time.UTC)
	morning := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	afternoon := time.Date(2026, 4, 15, 14, 0, 0, 0, time.UTC)

	makeRow := func(idx int, txTime time.Time, settled *time.Time) StagedRowDTO {
		return StagedRowDTO{
			RowIndex:           idx,
			TransactionTime:    txTime,
			SettledTime:        settled,
			AmountMinor:        -50000,
			Currency:           "RUB",
			AccountAmountMinor: -50000,
			AccountCurrency:    "RUB",
			OperationType:      "purchase",
			BookingStatus:      "posted",
			RawDescription:     "Coffee Spot",
		}
	}

	seedTwoMorningLegacyRows := func(t *testing.T, familyID, ownerUserID, accountID uuid.UUID) {
		t.Helper()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			fpSettled := ComputeImportFingerprint(accountID, "posted", &midnight, morning, -50000, "RUB", "Coffee Spot")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, morning, &midnight, fpSettled, -50000, "Coffee Spot")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, morning, &midnight, fpSettled, -50000, "Coffee Spot")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("ExactRepro_10AMPlus14PM_DoesNotConflateIntoMultiplicity2", func(t *testing.T) {
		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		seedTwoMorningLegacyRows(t, familyID, ownerUserID, accountID)

		var result []StagedBankTransaction
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var err error
			result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				makeRow(1, morning, &midnight),
				makeRow(2, afternoon, &midnight),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if len(result) != 2 {
			t.Fatalf("expected 2 results, got %d", len(result))
		}
		if result[0].DuplicateStatus != DuplicateStatusPotential || result[0].ResolutionAction != ResolutionActionPending {
			t.Fatalf("row 0 (10:00) expected potential_duplicate/pending (1 < 2 DB siblings), got %s/%s", result[0].DuplicateStatus, result[0].ResolutionAction)
		}
		if result[1].DuplicateStatus != DuplicateStatusNew || result[1].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("row 1 (14:00) expected new/commit, got %s/%s", result[1].DuplicateStatus, result[1].ResolutionAction)
		}
	})

	t.Run("OrderIndependent_14PMPlus10AM_IdenticalVerdicts", func(t *testing.T) {
		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		seedTwoMorningLegacyRows(t, familyID, ownerUserID, accountID)

		var result []StagedBankTransaction
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var err error
			result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				makeRow(1, afternoon, &midnight),
				makeRow(2, morning, &midnight),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if result[0].DuplicateStatus != DuplicateStatusNew || result[0].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("row 0 (14:00) expected new/commit, got %s/%s", result[0].DuplicateStatus, result[0].ResolutionAction)
		}
		if result[1].DuplicateStatus != DuplicateStatusPotential || result[1].ResolutionAction != ResolutionActionPending {
			t.Fatalf("row 1 (10:00) expected potential_duplicate/pending, got %s/%s", result[1].DuplicateStatus, result[1].ResolutionAction)
		}
	})

	t.Run("Strict2SecondBoundary_Within2sCountsAsSibling_Over2sDoesNot", func(t *testing.T) {
		t.Run("AtExact2Seconds_SkipDuplicate", func(t *testing.T) {
			familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
			seedTwoMorningLegacyRows(t, familyID, ownerUserID, accountID)

			var result []StagedBankTransaction
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				var err error
				result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
					makeRow(1, morning, &midnight),
					makeRow(2, morning.Add(2*time.Second), &midnight),
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if result[0].ResolutionAction != ResolutionActionSkipDuplicate || result[1].ResolutionAction != ResolutionActionSkipDuplicate {
				t.Fatalf("expected both <=2s rows to match 2 DB rows cleanly, got %+v", result)
			}
		})

		t.Run("Over2Seconds_2001ms_RefusesFalseMultiplicity", func(t *testing.T) {
			familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
			seedTwoMorningLegacyRows(t, familyID, ownerUserID, accountID)

			var result []StagedBankTransaction
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				var err error
				result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
					makeRow(1, morning, &midnight),
					makeRow(2, morning.Add(2001*time.Millisecond), &midnight),
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if result[0].ResolutionAction != ResolutionActionPending {
				t.Fatalf("row 0 expected pending when peer is 2001ms away, got %s", result[0].ResolutionAction)
			}
			if result[1].ResolutionAction != ResolutionActionCommit {
				t.Fatalf("row 1 (2001ms away) expected commit, got %s", result[1].ResolutionAction)
			}
		})
	})

	t.Run("TimezoneMSKvsUTC_And_DSTBoundary", func(t *testing.T) {
		mskLoc := time.FixedZone("MSK", 3*3600)
		nyLoc, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatal(err)
		}

		// 10:00:00.500 UTC == 13:00:00.500 MSK
		txMSK := time.Date(2026, 4, 15, 13, 0, 0, 500_000_000, mskLoc)
		// Spring-forward DST day transaction in NY vs UTC
		dstInstant := time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC)
		dstNY := dstInstant.In(nyLoc)
		dstMidnight := time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)

		familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			fpSettled := ComputeImportFingerprint(accountID, "posted", &midnight, morning, -50000, "RUB", "Coffee Spot")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, morning, &midnight, fpSettled, -50000, "Coffee Spot")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, morning, &midnight, fpSettled, -50000, "Coffee Spot")

			fpDST := ComputeImportFingerprint(accountID, "posted", &dstMidnight, dstInstant, -50000, "RUB", "Coffee Spot")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, dstInstant, &dstMidnight, fpDST, -50000, "Coffee Spot")
			seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, dstInstant, &dstMidnight, fpDST, -50000, "Coffee Spot")
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		var result []StagedBankTransaction
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			var err error
			result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
				makeRow(1, morning, &midnight),
				makeRow(2, txMSK, &midnight),
				makeRow(3, dstNY, &dstMidnight),
				makeRow(4, dstNY.Add(4*time.Hour), &dstMidnight),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if result[0].ResolutionAction != ResolutionActionSkipDuplicate || result[1].ResolutionAction != ResolutionActionSkipDuplicate {
			t.Fatalf("MSK/ms equivalents must match cleanly, got %+v", result[:2])
		}
		if result[2].ResolutionAction != ResolutionActionPending || result[3].ResolutionAction != ResolutionActionCommit {
			t.Fatalf("DST 4h-apart row must not inflate 07:30Z multiplicity: row2=%s row3=%s", result[2].ResolutionAction, result[3].ResolutionAction)
		}
	})

	t.Run("MultiplicityMixes_1vs2_2vs1_2vs2Plus1_And_RepeatedIdempotency", func(t *testing.T) {
		t.Run("1DB_vs_2SameBatch_DeduplicatesFirstCommitsSecond", func(t *testing.T) {
			familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				fp := ComputeImportFingerprint(accountID, "posted", &midnight, morning, -50000, "RUB", "Coffee Spot")
				seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, morning, &midnight, fp, -50000, "Coffee Spot")
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			var result []StagedBankTransaction
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				var err error
				result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
					makeRow(1, morning, &midnight),
					makeRow(2, morning, &midnight),
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if result[0].ResolutionAction != ResolutionActionSkipDuplicate || result[1].ResolutionAction != ResolutionActionCommit {
				t.Fatalf("expected 1 skip + 1 commit, got %s, %s", result[0].ResolutionAction, result[1].ResolutionAction)
			}
		})

		t.Run("2DB_vs_1Incoming_FailsClosedToPending", func(t *testing.T) {
			familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
			seedTwoMorningLegacyRows(t, familyID, ownerUserID, accountID)

			var result []StagedBankTransaction
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				var err error
				result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
					makeRow(1, morning, &midnight),
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if result[0].ResolutionAction != ResolutionActionPending {
				t.Fatalf("expected pending for 1-vs-2 multiplicity, got %s", result[0].ResolutionAction)
			}
		})

		t.Run("2DB_vs_2MorningPlus1Afternoon_And_RepeatedReingestion", func(t *testing.T) {
			familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
			seedTwoMorningLegacyRows(t, familyID, ownerUserID, accountID)

			var result []StagedBankTransaction
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				var err error
				result, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
					makeRow(1, morning, &midnight),
					makeRow(2, afternoon, &midnight),
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if result[0].ResolutionAction != ResolutionActionPending || result[1].ResolutionAction != ResolutionActionCommit {
				t.Fatalf("first run: expected pending/commit, got %s/%s", result[0].ResolutionAction, result[1].ResolutionAction)
			}

			// Commit the 14:00 row into DB and repeat ingestion of [10:00, 14:00]
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				fpAfternoon := ComputeImportFingerprint(accountID, "posted", &midnight, afternoon, -50000, "RUB", "Coffee Spot")
				seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, nil, afternoon, &midnight, fpAfternoon, -50000, "Coffee Spot")
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			var repeat []StagedBankTransaction
			if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				var err error
				repeat, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
					makeRow(1, morning, &midnight),
					makeRow(2, afternoon, &midnight),
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if repeat[0].ResolutionAction != ResolutionActionPending {
				t.Fatalf("repeat run: 10:00 must remain pending, got %s", repeat[0].ResolutionAction)
			}
			if repeat[1].ResolutionAction != ResolutionActionSkipDuplicate {
				t.Fatalf("repeat run: 14:00 must deduplicate 1:1 after commit, got %s", repeat[1].ResolutionAction)
			}
		})
	})
}
