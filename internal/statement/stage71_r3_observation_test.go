package statement

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
)

// TestStage71R3_ADV71R2002_P3BoundedObservation reproduces and documents P3 observation ADV-71R2-002:
// when DB holds two posted 10:00 siblings carrying distinct external_ids ('ext_1', 'ext_2') sharing
// a settled_time fingerprint, and an incoming CSV batch has [nil external_id, 'ext_3_new'] at 10:00,
// row 0's batch multiplicity count includes row 1 because externalIDsConflict('ext_3_new', nil) is false,
// even though 'ext_3_new' conflicts with DB siblings 'ext_1' and 'ext_2'.
func TestStage71R3_ADV71R2002_P3BoundedObservation(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	ctx := context.Background()

	midnight := time.Date(2026, 4, 26, 0, 0, 0, 0, time.UTC)
	morning := time.Date(2026, 4, 25, 10, 0, 0, 0, time.UTC)
	sptr := func(s string) *string { return &s }

	familyID, ownerUserID, accountID := setupStatementTenantFixture(t)
	if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		fp := ComputeImportFingerprint(accountID, "posted", &midnight, morning, -50000, "RUB", "Coffee Spot")
		seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, sptr("ext_1"), morning, &midnight, fp, -50000, "Coffee Spot")
		seedStatementPostedRow(t, ctx, tx, familyID, ownerUserID, accountID, sptr("ext_2"), morning, &midnight, fp, -50000, "Coffee Spot")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var res []StagedBankTransaction
	if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		var err error
		res, err = MatchStagedRows(ctx, tx, familyID, accountID, uuid.New(), []StagedRowDTO{
			{RowIndex: 1, TransactionTime: morning, SettledTime: &midnight, AmountMinor: -50000, Currency: "RUB", AccountAmountMinor: -50000, AccountCurrency: "RUB", OperationType: "purchase", BookingStatus: "posted", RawDescription: "Coffee Spot"},
			{RowIndex: 2, SourceExternalID: sptr("ext_3_new"), TransactionTime: morning, SettledTime: &midnight, AmountMinor: -50000, Currency: "RUB", AccountAmountMinor: -50000, AccountCurrency: "RUB", OperationType: "purchase", BookingStatus: "posted", RawDescription: "Coffee Spot"},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Bounded P3 observation: all 3 distinct operations are preserved (row0 matches ext_1, row1 commits ext_3_new; no data loss),
	// while row0 skips against ext_1 rather than pausing for manual selection between ext_1 and ext_2.
	if res[0].ResolutionAction != ResolutionActionSkipDuplicate || res[1].ResolutionAction != ResolutionActionCommit {
		t.Fatalf("unexpected P3 observation behavior: row0=%s row1=%s", res[0].ResolutionAction, res[1].ResolutionAction)
	}
}
