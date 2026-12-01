package transaction

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/connector/tbank"
	"github.com/khaliullov/family-finance/internal/connector/tbank/personal"
	"github.com/khaliullov/family-finance/internal/crypto"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
)

func runTestIngestBatch(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	familyID, connID, ownerUserID uuid.UUID,
	txs []connector.CanonicalBankTransaction,
	accountMap map[string]uuid.UUID,
) *SyncStats {
	t.Helper()
	var stats *SyncStats
	err := database.WithFamilyTx(ctx, pool, familyID, func(tx pgx.Tx) error {
		var err error
		stats, err = IngestBatch(ctx, tx, familyID, &connID, nil, txs, accountMap, map[string]uuid.UUID{}, ownerUserID)
		return err
	})
	if err != nil {
		t.Fatalf("IngestBatch failed: %v", err)
	}
	return stats
}

func seedTestBankTxWithEntry(
	t *testing.T,
	ctx context.Context,
	tx pgx.Tx,
	familyID, ownerUserID, accountID uuid.UUID,
	status, opType string,
	extID *string,
	txTime time.Time,
	postedTime *time.Time,
	fp string,
	amtMinor int64,
	mcc *int,
	rawDesc string,
	merchant *string,
) uuid.UUID {
	t.Helper()
	btID := uuid.New()
	var maxSeq int
	_ = tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(fingerprint_sequence), 0)
		FROM public.bank_transactions
		WHERE family_id = $1 AND account_id = $2 AND fingerprint_hash = $3
	`, familyID, accountID, fp).Scan(&maxSeq)

	if _, err := tx.Exec(ctx, `
		INSERT INTO public.bank_transactions (
			id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, transaction_time, posted_time, mcc, raw_description, merchant_name
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, 'RUB', $7, 'RUB',
			$8, $9, $10, $11, $12, $13, $14
		)
	`, btID, familyID, accountID, extID, fp, maxSeq+1, amtMinor, status, opType, txTime.UTC(), postedTime, mcc, rawDesc, merchant); err != nil {
		t.Fatalf("seed bank_transaction failed: %v", err)
	}

	class := domain.ClassifyBankEntryAccounting(status, opType, amtMinor)
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.accounting_entries (
			id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification,
			payer_user_id, beneficiary_type, entry_time, is_split, is_manual
		) VALUES (
			gen_random_uuid(), $1, $2, $3, $4, 'RUB', $5,
			$6, 'household', $7, FALSE, FALSE
		)
	`, familyID, btID, accountID, amtMinor, class, ownerUserID, txTime.UTC()); err != nil {
		t.Fatalf("seed accounting_entry failed: %v", err)
	}

	aliasType := "initial_posted"
	if status == "pending" {
		aliasType = "initial_pending"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.bank_transaction_fingerprint_aliases (
			family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type
		) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (family_id, account_id, fingerprint_hash, bank_transaction_id) DO NOTHING
	`, familyID, accountID, btID, fp, aliasType); err != nil {
		t.Fatalf("seed alias failed: %v", err)
	}
	return btID
}

func TestStage71R1_ADV71001_NoFalseSuppressionOnSharedPostedTime(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	midnight := time.Date(2026, 4, 16, 0, 0, 0, 0, time.UTC)
	morning := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	afternoon := time.Date(2026, 4, 15, 14, 0, 0, 0, time.UTC)

	t.Run("CSV_Then_Online_SharedMidnightPostedTime_NoSuppression", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv001_a', 'Card A', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			// Even if the existing CSV row hashed its fingerprint from midnight settledTime:
			fpMidnight := domain.ComputeCrossSourceFingerprint(accID, "posted", &midnight, morning, -50000, "RUB", "Coffee Shop - Morning")
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, morning, &midnight, fpMidnight, -50000, nil, "Coffee Shop - Morning", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Afternoon online purchase 4 hours later shares the exact same midnight debitingTime, amount, and merchant
		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_afternoon_coffee",
				AccountExternalID: "acc_adv001_a",
				Amount:            amtRUB(-50000),
				AccountAmount:     amtRUB(-50000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   afternoon,
				SettledTime:       &midnight,
				RawDescription:    "Coffee Shop",
			},
		}, map[string]uuid.UUID{"acc_adv001_a": accID})
		if stats.TransactionsIngested != 1 || stats.TransactionsSkipped != 0 {
			t.Fatalf("ADV-71-001 regression: expected afternoon transaction inserted cleanly (ingested=1, skip=0), got %+v", stats)
		}

		var cnt int
		var totalMinor int64
		if err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT count(*), COALESCE(SUM(account_amount_minor), 0)
				FROM public.bank_transactions
				WHERE family_id = $1 AND account_id = $2
			`, familyID, accID).Scan(&cnt, &totalMinor)
		}); err != nil {
			t.Fatal(err)
		}
		if cnt != 2 || totalMinor != -100000 {
			t.Fatalf("expected 2 distinct transactions totaling -100000 RUB, got cnt=%d total=%d", cnt, totalMinor)
		}
	})

	t.Run("Online_Then_Online_NoMidnightAliasCollision", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv001_b', 'Card B', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Ingest morning tx first, verify midnight hash is NOT registered into alias table
		stats1 := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_morning_only",
				AccountExternalID: "acc_adv001_b",
				Amount:            amtRUB(-50000),
				AccountAmount:     amtRUB(-50000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   morning,
				SettledTime:       &midnight,
				RawDescription:    "Coffee Shop",
			},
		}, map[string]uuid.UUID{"acc_adv001_b": accID})
		if stats1.TransactionsIngested != 1 {
			t.Fatalf("expected 1 ingested, got %+v", stats1)
		}

		forbiddenMidnightHash := domain.ComputeCrossSourceFingerprint(accID, "posted", &midnight, morning, -50000, "RUB", "Coffee Shop")
		var midnightAliasCount int
		if err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT count(*) FROM public.bank_transaction_fingerprint_aliases
				WHERE family_id = $1 AND account_id = $2 AND fingerprint_hash = $3
			`, familyID, accID, forbiddenMidnightHash).Scan(&midnightAliasCount)
		}); err != nil {
			t.Fatal(err)
		}
		if midnightAliasCount != 0 {
			t.Fatalf("ADV-71-001 alias leak: settledTime midnight hash must NOT be stored as alias")
		}

		// Afternoon purchase arrives
		stats2 := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_afternoon_only",
				AccountExternalID: "acc_adv001_b",
				Amount:            amtRUB(-50000),
				AccountAmount:     amtRUB(-50000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   afternoon,
				SettledTime:       &midnight,
				RawDescription:    "Coffee Shop",
			},
		}, map[string]uuid.UUID{"acc_adv001_b": accID})
		if stats2.TransactionsIngested != 1 {
			t.Fatalf("expected second purchase ingested cleanly, got %+v", stats2)
		}
	})

	t.Run("TrueCrossSourceDuplicate_WithDifferentSettledTime_StillDeduplicates", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv001_c', 'Card C', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			fp := domain.ComputeCrossSourceFingerprint(accID, "posted", &morning, morning, -50000, "RUB", "Coffee Spot - CSV")
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, morning, &morning, fp, -50000, nil, "Coffee Spot - CSV", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_same_txtime",
				AccountExternalID: "acc_adv001_c",
				Amount:            amtRUB(-50000),
				AccountAmount:     amtRUB(-50000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   morning.Add(400 * time.Millisecond),
				SettledTime:       &midnight,
				RawDescription:    "Coffee Spot",
			},
		}, map[string]uuid.UUID{"acc_adv001_c": accID})
		if stats.TransactionsSkipped != 1 || stats.TransactionsIngested != 0 {
			t.Fatalf("expected true duplicate skipped cleanly, got %+v", stats)
		}
	})
}

func TestStage71R1_ADV71002_PendingToPostedVarianceSettlement(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	authTime := time.Date(2026, 4, 14, 18, 30, 0, 0, time.UTC)
	settledTime := time.Date(2026, 4, 15, 9, 0, 0, 0, time.UTC)
	mcc5812 := 5812

	t.Run("TippingMCC_AdjustedSettlement_SettlesWithoutDoubleCount", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		var pendingID uuid.UUID
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv002_a', 'Card 2A', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			fp := domain.ComputeCrossSourceFingerprint(accID, "pending", nil, authTime, -100000, "RUB", "Pushkin Cafe - Moscow")
			pendingID = seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "pending", "purchase", nil, authTime, nil, fp, -100000, &mcc5812, "Pushkin Cafe - Moscow", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Posted clearing includes 10% tip (-1100.00 RUB), well within 15% & 1500 RUB tipping cap
		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_tip_posted_1",
				AccountExternalID: "acc_adv002_a",
				Amount:            amtRUB(-110000),
				AccountAmount:     amtRUB(-110000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   authTime.Add(300 * time.Millisecond),
				SettledTime:       &settledTime,
				RawDescription:    "Pushkin Cafe",
				MCC:               &mcc5812,
			},
		}, map[string]uuid.UUID{"acc_adv002_a": accID})
		if stats.TransactionsUpdated != 1 || stats.TransactionsIngested != 0 {
			t.Fatalf("ADV-71-002 regression: expected updated=1 ingested=0, got %+v", stats)
		}

		var rowCount int
		var status string
		var extID *string
		var amtMinor, accAmtMinor, entryMinor int64
		if err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2`, familyID, accID).Scan(&rowCount); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `
				SELECT booking_status, external_id, amount_minor, account_amount_minor
				FROM public.bank_transactions WHERE family_id=$1 AND id=$2
			`, familyID, pendingID).Scan(&status, &extID, &amtMinor, &accAmtMinor); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT amount_minor FROM public.accounting_entries WHERE family_id=$1 AND bank_transaction_id=$2
			`, familyID, pendingID).Scan(&entryMinor)
		}); err != nil {
			t.Fatal(err)
		}
		if rowCount != 1 || status != "posted" || extID == nil || *extID != "op_tip_posted_1" || amtMinor != -100000 || accAmtMinor != -110000 || entryMinor != -110000 {
			t.Fatalf("unexpected settled state: rows=%d status=%q ext=%v amt=%d accAmt=%d entry=%d", rowCount, status, extID, amtMinor, accAmtMinor, entryMinor)
		}
	})

	t.Run("ExcessiveVariance_DoesNotAutoSettle", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		var pendingID uuid.UUID
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv002_b', 'Card 2B', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			fp := domain.ComputeCrossSourceFingerprint(accID, "pending", nil, authTime, -100000, "RUB", "Pushkin Cafe")
			pendingID = seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "pending", "purchase", nil, authTime, nil, fp, -100000, &mcc5812, "Pushkin Cafe", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// +80% delta exceeds 15% tipping cap -> fails closed without merging into pending hold
		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_excessive_80pct",
				AccountExternalID: "acc_adv002_b",
				Amount:            amtRUB(-180000),
				AccountAmount:     amtRUB(-180000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   authTime,
				SettledTime:       &settledTime,
				RawDescription:    "Pushkin Cafe",
				MCC:               &mcc5812,
			},
		}, map[string]uuid.UUID{"acc_adv002_b": accID})
		if stats.TransactionsUpdated != 0 || stats.TransactionsIngested != 1 {
			t.Fatalf("expected excessive variance not settled (upd=0, ins=1), got %+v", stats)
		}

		var holdStatus string
		if err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT booking_status FROM public.bank_transactions WHERE family_id=$1 AND id=$2`, familyID, pendingID).Scan(&holdStatus)
		}); err != nil {
			t.Fatal(err)
		}
		if holdStatus != "pending" {
			t.Fatalf("expected pending hold untouched, got %q", holdStatus)
		}
	})

	t.Run("AmbiguousPendingHoldsWithinVariance_FailsClosed", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv002_c', 'Card 2C', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			fp1 := domain.ComputeCrossSourceFingerprint(accID, "pending", nil, authTime, -100000, "RUB", "Pushkin Cafe")
			fp2 := domain.ComputeCrossSourceFingerprint(accID, "pending", nil, authTime.Add(2*time.Hour), -100000, "RUB", "Pushkin Cafe")
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "pending", "purchase", nil, authTime, nil, fp1, -100000, &mcc5812, "Pushkin Cafe", nil)
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "pending", "purchase", nil, authTime.Add(2*time.Hour), nil, fp2, -100000, &mcc5812, "Pushkin Cafe", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_ambig_tip",
				AccountExternalID: "acc_adv002_c",
				Amount:            amtRUB(-105000),
				AccountAmount:     amtRUB(-105000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   settledTime,
				SettledTime:       &settledTime,
				RawDescription:    "Pushkin Cafe",
				MCC:               &mcc5812,
			},
		}, map[string]uuid.UUID{"acc_adv002_c": accID})
		if stats.TransactionsUpdated != 0 || stats.DiscrepanciesDetected != 1 {
			t.Fatalf("expected fail-closed discrepancy on ambiguous holds (upd=0, disc=1), got %+v", stats)
		}
	})
}

func TestStage71R1_ADV71003_DeterministicExactnessAndAmbiguity(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	tExact := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	tDrift := tExact.Add(1 * time.Second)
	mcc5812 := 5812
	mcc5411 := 5411

	t.Run("Exact0sBeats1sDriftEvenWhenInsertedLater", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		var idDrift, idExact uuid.UUID
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv003_a', 'Card 3A', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			// Insert 1s drift candidate FIRST so created_at is older
			fpDrift := domain.ComputeCrossSourceFingerprint(accID, "posted", &tDrift, tDrift, -42000, "RUB", "Metro Coffee")
			idDrift = seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, tDrift, &tDrift, fpDrift, -42000, nil, "Metro Coffee", nil)
			// Insert 0s exact candidate SECOND
			fpExact := domain.ComputeCrossSourceFingerprint(accID, "posted", &tExact, tExact, -42000, "RUB", "Metro Coffee")
			idExact = seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, tExact, &tExact, fpExact, -42000, nil, "Metro Coffee", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Sync only the 0s exact row -> must match idExact deterministically
		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_exact_metro",
				AccountExternalID: "acc_adv003_a",
				Amount:            amtRUB(-42000),
				AccountAmount:     amtRUB(-42000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   tExact,
				RawDescription:    "Metro Coffee",
			},
		}, map[string]uuid.UUID{"acc_adv003_a": accID})
		if stats.TransactionsSkipped != 1 || stats.DiscrepanciesDetected != 0 {
			t.Fatalf("expected deterministic exact match (skip=1, disc=0), got %+v", stats)
		}

		// Verify alias registration attached the online fp to idExact, NOT idDrift
		onlineFP := ComputeFingerprint(accID, tExact, -42000, "RUB", "Metro Coffee")
		var aliasedBT uuid.UUID
		if err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT bank_transaction_id
				FROM public.bank_transaction_fingerprint_aliases
				WHERE family_id = $1 AND account_id = $2 AND fingerprint_hash = $3 AND alias_type = 'initial_posted'
			`, familyID, accID, onlineFP).Scan(&aliasedBT)
		}); err != nil {
			t.Fatal(err)
		}
		if aliasedBT == idDrift || aliasedBT != idExact {
			t.Fatalf("ADV-71-003 ordering defect: selected %s (want exact %s, not drift %s)", aliasedBT, idExact, idDrift)
		}
	})

	t.Run("SingleOnlineAgainstTwoHomogeneousPostedCSV_FailsClosed", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv003_b', 'Card 3B', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			fp := domain.ComputeCrossSourceFingerprint(accID, "posted", &tExact, tExact, -30000, "RUB", "Bakery")
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, tExact, &tExact, fp, -30000, nil, "Bakery", nil)
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, tExact, &tExact, fp, -30000, nil, "Bakery", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Only 1 online tx vs 2 CSV posted -> cardinality mismatch must fail closed with discrepancy
		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_single_bakery",
				AccountExternalID: "acc_adv003_b",
				Amount:            amtRUB(-30000),
				AccountAmount:     amtRUB(-30000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   tExact,
				RawDescription:    "Bakery",
			},
		}, map[string]uuid.UUID{"acc_adv003_b": accID})
		if stats.DiscrepanciesDetected == 0 {
			t.Fatalf("expected fail-closed discrepancy when batch count 1 < DB multiplicity 2, got %+v", stats)
		}
	})

	t.Run("TwoHeterogeneousCSVPosted_FailsClosed", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv003_c', 'Card 3C', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			fp := domain.ComputeCrossSourceFingerprint(accID, "posted", &tExact, tExact, -30000, "RUB", "Corner Store")
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, tExact, &tExact, fp, -30000, &mcc5812, "Corner Store", nil)
			seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "posted", "purchase", nil, tExact, &tExact, fp, -30000, &mcc5411, "Corner Store", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		stats := runTestIngestBatch(t, ctx, workerPool, familyID, connID, ownerUserID, []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_het_1",
				AccountExternalID: "acc_adv003_c",
				Amount:            amtRUB(-30000),
				AccountAmount:     amtRUB(-30000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   tExact,
				RawDescription:    "Corner Store",
			},
			{
				ExternalID:        "op_het_2",
				AccountExternalID: "acc_adv003_c",
				Amount:            amtRUB(-30000),
				AccountAmount:     amtRUB(-30000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   tExact,
				RawDescription:    "Corner Store",
			},
		}, map[string]uuid.UUID{"acc_adv003_c": accID})
		if stats.DiscrepanciesDetected == 0 {
			t.Fatalf("expected heterogeneous MCC rows to fail closed with discrepancy, got %+v", stats)
		}
	})

	t.Run("ConcurrentWorkers_CrossSourceIngest_SerializedSafe", func(t *testing.T) {
		familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")
		accID := uuid.New()
		var holdID uuid.UUID
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
				VALUES ($1, $2, $3, 'acc_adv003_race', 'Race Card', 'checking', 'RUB')
			`, accID, familyID, ownerUserID)
			if err != nil {
				return err
			}
			fp := domain.ComputeCrossSourceFingerprint(accID, "pending", nil, tExact, -100000, "RUB", "Pushkin Bistro")
			holdID = seedTestBankTxWithEntry(t, ctx, tx, familyID, ownerUserID, accID, "pending", "purchase", nil, tExact, nil, fp, -100000, &mcc5812, "Pushkin Bistro", nil)
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		settledAt := tExact.Add(12 * time.Hour)
		batch := []connector.CanonicalBankTransaction{
			{
				ExternalID:        "op_race_settle",
				AccountExternalID: "acc_adv003_race",
				Amount:            amtRUB(-108000),
				AccountAmount:     amtRUB(-108000),
				OperationType:     "purchase",
				BookingStatus:     "posted",
				TransactionTime:   tExact,
				SettledTime:       &settledAt,
				RawDescription:    "Pushkin Bistro",
				MCC:               &mcc5812,
			},
		}

		var wg sync.WaitGroup
		var totalUpdated, totalIngested int32
		errs := make(chan error, 2)
		for w := 0; w < 2; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
					st, err := IngestBatch(ctx, tx, familyID, &connID, nil, batch, map[string]uuid.UUID{"acc_adv003_race": accID}, map[string]uuid.UUID{}, ownerUserID)
					if err != nil {
						return err
					}
					atomic.AddInt32(&totalUpdated, int32(st.TransactionsUpdated))
					atomic.AddInt32(&totalIngested, int32(st.TransactionsIngested))
					return nil
				})
				if err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatalf("concurrent worker failed: %v", e)
		}
		if totalUpdated != 1 || totalIngested != 0 {
			t.Fatalf("concurrent settlement race: want upd=1 ins=0, got upd=%d ins=%d", totalUpdated, totalIngested)
		}

		var cnt int
		var accAmt int64
		if err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT count(*), COALESCE(MAX(account_amount_minor), 0)
				FROM public.bank_transactions WHERE family_id = $1 AND id = $2
			`, familyID, holdID).Scan(&cnt, &accAmt)
		}); err != nil {
			t.Fatal(err)
		}
		if cnt != 1 || accAmt != -108000 {
			t.Fatalf("unexpected concurrent settled row: cnt=%d amt=%d", cnt, accAmt)
		}
	})
}

func TestStage71R1_ADV71005_ExpiredValidatingLeaseRecoveryAndConcurrency(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	ctx := context.Background()

	accountsFixture, err := os.ReadFile(filepath.Join("..", "connector", "tbank", "personal", "testdata", "accounts_light_ib.json"))
	if err != nil {
		t.Fatal(err)
	}
	opsFixture, err := os.ReadFile(filepath.Join("..", "connector", "tbank", "personal", "testdata", "operations_timeline.json"))
	if err != nil {
		t.Fatal(err)
	}

	var blockOnce sync.Once
	var gateActive atomic.Bool
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gateActive.Load() {
			blockOnce.Do(func() {
				close(firstEntered)
				<-releaseFirst
			})
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/common/v1/accounts_light_ib":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(accountsFixture)
		case "/mybank/api/operations/timeline/public/legacy/v1/operations":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(opsFixture)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cryptoKey, err := crypto.GenerateRandomKey()
	if err != nil {
		t.Fatal(err)
	}
	tbankConn, err := tbank.NewPersonalConnector(
		tbank.WithCryptoKey(cryptoKey),
		tbank.WithBaseURL(ts.URL),
	)
	if err != nil {
		t.Fatal(err)
	}
	registry := connector.NewRegistry()
	registry.Register(tbankConn)
	validator := NewValidator(workerPool, registry, cryptoKey)

	prepareStuckValidating := func(t *testing.T, lockedUntilOffset string) (uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		familyID, _, connID := setupTenantFixture(t, "tbank_personal")
		session := personal.NewSession(familyID, connID, []*http.Cookie{
			{Name: "sessionid", Value: "valid_recovery_session"},
		}, 24*time.Hour)
		ciphertext, err := session.Encrypt(cryptoKey)
		if err != nil {
			t.Fatal(err)
		}
		staleToken := uuid.New()
		if err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE public.bank_connections
				SET encrypted_credentials = $1,
				    status = 'validating',
				    active_sync_token = $2,
				    active_operation_type = 'validation',
				    sync_locked_until = NOW() + $3::INTERVAL,
				    updated_at = NOW()
				WHERE family_id = $4 AND id = $5
			`, ciphertext, staleToken, lockedUntilOffset, familyID, connID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return familyID, connID, staleToken
	}

	t.Run("ActiveValidatingLease_StillRejected", func(t *testing.T) {
		familyID, connID, _ := prepareStuckValidating(t, "5 minutes")
		if _, err := validator.ValidateConnection(ctx, familyID, connID); err == nil {
			t.Fatalf("expected active validating lease to reject concurrent validation")
		}
	})

	t.Run("ExpiredValidatingLease_RecoversAsWorkerWithoutManualSQL", func(t *testing.T) {
		familyID, connID, staleToken := prepareStuckValidating(t, "-2 minutes")
		report, err := validator.ValidateConnection(ctx, familyID, connID)
		if err != nil {
			t.Fatalf("ADV-71-005 regression: expected expired validating lease recovery to succeed, got: %v", err)
		}
		if report.OverallResult != ValidationResultPassed {
			t.Fatalf("expected passed validation report, got %s (errors=%+v)", report.OverallResult, report.Errors)
		}

		var dbStatus string
		var activeTok, reportID *uuid.UUID
		var lockedUntil *time.Time
		if err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT status, active_sync_token, sync_locked_until, last_validation_report_id
				FROM public.bank_connections WHERE family_id=$1 AND id=$2
			`, familyID, connID).Scan(&dbStatus, &activeTok, &lockedUntil, &reportID)
		}); err != nil {
			t.Fatal(err)
		}
		if dbStatus != ConnectionStateValidationPassed || activeTok != nil || lockedUntil != nil || reportID == nil || *reportID != report.ID || *reportID == staleToken {
			t.Fatalf("unexpected recovered state: status=%q tok=%v locked=%v reportID=%v (stale=%s)", dbStatus, activeTok, lockedUntil, reportID, staleToken)
		}
	})

	t.Run("CompetingWorkersAfterLeaseExpiry_And_StaleFinalizeCASRejected", func(t *testing.T) {
		familyID, connID, oldToken := prepareStuckValidating(t, "-2 minutes")

		gateActive.Store(true)
		defer gateActive.Store(false)

		var wg sync.WaitGroup
		var successCount, errCount int32
		var winnerReport *ValidationReport
		var mu sync.Mutex

		// Worker 1 reclaims the expired lease and pauses in-flight during HealthCheck
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep, err := validator.ValidateConnection(ctx, familyID, connID)
			if err != nil {
				atomic.AddInt32(&errCount, 1)
				return
			}
			atomic.AddInt32(&successCount, 1)
			mu.Lock()
			winnerReport = rep
			mu.Unlock()
		}()

		<-firstEntered

		// Worker 2 competes while Worker 1 holds the fresh active validation lease
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep, err := validator.ValidateConnection(ctx, familyID, connID)
			if err != nil {
				atomic.AddInt32(&errCount, 1)
				return
			}
			atomic.AddInt32(&successCount, 1)
			mu.Lock()
			winnerReport = rep
			mu.Unlock()
		}()

		// Give Worker 2 time to hit Step 1 FOR UPDATE mutual exclusion, then release Worker 1
		time.Sleep(50 * time.Millisecond)
		close(releaseFirst)
		wg.Wait()

		if successCount != 1 || errCount != 1 || winnerReport == nil {
			t.Fatalf("expected strictly 1 recovery winner and 1 rejection, got success=%d err=%d", successCount, errCount)
		}

		// Simulate late stale finalizeReport from crashed worker holding old token/fence -> MUST reject cleanly
		staleReport := &ValidationReport{
			ID:             oldToken,
			FamilyID:       familyID,
			ConnectionID:   connID,
			SessionVersion: 1,
			StartedAt:      time.Now().UTC().Add(-3 * time.Minute),
			OverallResult:  ValidationResultFailed,
		}
		if err := validator.finalizeReport(ctx, familyID, connID, 0, staleReport, staleReport.StartedAt); err == nil {
			t.Fatalf("expected stale finalizeReport CAS to reject late worker")
		}

		var dbStatus string
		var reportID *uuid.UUID
		if err := database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT status, last_validation_report_id
				FROM public.bank_connections WHERE family_id=$1 AND id=$2
			`, familyID, connID).Scan(&dbStatus, &reportID)
		}); err != nil {
			t.Fatal(err)
		}
		if dbStatus != ConnectionStateValidationPassed || reportID == nil || *reportID != winnerReport.ID {
			t.Fatalf("stale worker corrupted connection state: status=%q reportID=%v want=%s", dbStatus, reportID, winnerReport.ID)
		}
	})
}
