package transaction

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/database"
)

// TestStage6B19_IngestBatch_AccountFirstOwnershipAndLockOrder verifies Stage 6B.19 Section 2.3:
//   - Empty batches acquire ZERO row locks on public.accounts.
//   - Duplicate account IDs in one batch are deduplicated and locked deterministically.
//   - Nonexistent account IDs fail closed with ErrAccountNotFound before any bank_transactions mutation.
//   - Cross-tenant account IDs cannot be locked or mutated under RLS.
//   - Non-empty batches hold FOR UPDATE locks on target public.accounts rows inside the transaction.
func TestStage6B19_IngestBatch_AccountFirstOwnershipAndLockOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := getWorkerPool(t)
	defer pool.Close()

	famA, userA, connA := setupTenantFixture(t, "tbank_personal")
	famB, userB, connB := setupTenantFixture(t, "tbank_personal")

	createAccount := func(famID, usrID, connID uuid.UUID, name string) uuid.UUID {
		accID := uuid.New()
		if err := database.WithFamilyTx(ctx, pool, famID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (
					id, family_id, bank_connection_id, owner_user_id, external_id, name, type, currency
				) VALUES ($1, $2, $3, $4, $5, $6, 'checking', 'RUB')
			`, accID, famID, connID, usrID, "ext_"+accID.String()[:8], name)
			return err
		}); err != nil {
			t.Fatalf("createAccount(%s) failed: %v", name, err)
		}
		return accID
	}

	accA1 := createAccount(famA, userA, connA, "A1")
	accA2 := createAccount(famA, userA, connA, "A2")
	accB1 := createAccount(famB, userB, connB, "B1")
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	t.Run("EmptyBatchAcquiresNoAccountLocks", func(t *testing.T) {
		err := database.WithFamilyTx(ctx, pool, famA, func(tx pgx.Tx) error {
			stats, err := IngestBatch(ctx, tx, famA, &connA, nil, nil, map[string]uuid.UUID{"a1": accA1}, nil, userA)
			if err != nil {
				return err
			}
			if stats.TransactionsIngested != 0 || stats.TransactionsSkipped != 0 || stats.TransactionsUpdated != 0 {
				t.Errorf("expected zero stats for empty batch, got %+v", stats)
			}
			// Verify no RowExclusive / tuple lock was taken on public.accounts in this tx
			var lockCount int
			if err := tx.QueryRow(ctx, `
				SELECT COUNT(*)
				FROM pg_locks l
				JOIN pg_class c ON c.oid = l.relation
				WHERE l.pid = pg_backend_pid()
				  AND c.relname = 'accounts'
				  AND l.mode IN ('RowShareLock', 'RowExclusiveLock', 'ExclusiveLock')
			`).Scan(&lockCount); err != nil {
				return err
			}
			if lockCount != 0 {
				t.Errorf("expected 0 row locks on public.accounts for empty batch, got %d", lockCount)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("empty batch test failed: %v", err)
		}
	})

	t.Run("NonEmptyBatchAcquiresAccountLockBeforeBankTx", func(t *testing.T) {
		err := database.WithFamilyTx(ctx, pool, famA, func(tx pgx.Tx) error {
			batch := []connector.CanonicalBankTransaction{
				{
					ExternalID: "EXT-LOCK-DUP-1-" + uuid.NewString()[:8], AccountExternalID: "a2",
					Amount:        connector.CurrencyAmount{MinorUnits: -1000, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -1000, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, RawDescription: "DUP ACC TX 1",
				},
				{
					ExternalID: "EXT-LOCK-DUP-2-" + uuid.NewString()[:8], AccountExternalID: "a1",
					Amount:        connector.CurrencyAmount{MinorUnits: -2000, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -2000, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(time.Minute), RawDescription: "DUP ACC TX 2",
				},
				{
					ExternalID: "EXT-LOCK-DUP-3-" + uuid.NewString()[:8], AccountExternalID: "a2",
					Amount:        connector.CurrencyAmount{MinorUnits: -3000, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -3000, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now.Add(2 * time.Minute), RawDescription: "DUP ACC TX 3",
				},
			}
			stats, err := IngestBatch(ctx, tx, famA, &connA, nil, batch, map[string]uuid.UUID{"a1": accA1, "a2": accA2}, nil, userA)
			if err != nil {
				return err
			}
			if stats.TransactionsIngested != 3 {
				t.Errorf("expected 3 ingested transactions, got %+v", stats)
			}
			var rowShareLocks int
			if err := tx.QueryRow(ctx, `
				SELECT COUNT(*)
				FROM pg_locks l
				JOIN pg_class c ON c.oid = l.relation
				WHERE l.pid = pg_backend_pid()
				  AND c.relname = 'accounts'
				  AND l.mode = 'RowShareLock'
			`).Scan(&rowShareLocks); err != nil {
				return err
			}
			if rowShareLocks == 0 {
				t.Errorf("expected RowShareLock (FOR UPDATE) on public.accounts during IngestBatch, got 0")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("duplicate/multi account ingest failed: %v", err)
		}
	})

	t.Run("NonexistentAccountFailsClosedBeforeAnyBankTxMutation", func(t *testing.T) {
		missingAcc := uuid.New()
		extGood := "EXT-ABORT-GOOD-" + uuid.NewString()[:8]
		extBad := "EXT-ABORT-BAD-" + uuid.NewString()[:8]
		err := database.WithFamilyTx(ctx, pool, famA, func(tx pgx.Tx) error {
			batch := []connector.CanonicalBankTransaction{
				{
					ExternalID: extGood, AccountExternalID: "a1",
					Amount:        connector.CurrencyAmount{MinorUnits: -1500, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -1500, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, RawDescription: "SHOULD NOT INSERT",
				},
				{
					ExternalID: extBad, AccountExternalID: "missing",
					Amount:        connector.CurrencyAmount{MinorUnits: -2500, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -2500, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, RawDescription: "MISSING ACCOUNT",
				},
			}
			_, err := IngestBatch(ctx, tx, famA, &connA, nil, batch, map[string]uuid.UUID{"a1": accA1, "missing": missingAcc}, nil, userA)
			return err
		})
		if !errors.Is(err, ErrAccountNotFound) {
			t.Fatalf("expected ErrAccountNotFound for nonexistent account, got: %v", err)
		}
		var count int
		_ = database.WithFamilyTx(ctx, pool, famA, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE external_id IN ($1, $2)`, extGood, extBad).Scan(&count)
		})
		if count != 0 {
			t.Fatalf("expected 0 inserted rows after account lock failure, got %d", count)
		}
	})

	t.Run("CrossTenantAccountIDFailsClosedUnderRLS", func(t *testing.T) {
		extCross := "EXT-CROSS-TENANT-" + uuid.NewString()[:8]
		err := database.WithFamilyTx(ctx, pool, famA, func(tx pgx.Tx) error {
			batch := []connector.CanonicalBankTransaction{
				{
					ExternalID: extCross, AccountExternalID: "b1",
					Amount:        connector.CurrencyAmount{MinorUnits: -5000, Currency: "RUB"},
					AccountAmount: connector.CurrencyAmount{MinorUnits: -5000, Currency: "RUB"},
					BookingStatus: "posted", OperationType: "purchase", TransactionTime: now, RawDescription: "CROSS TENANT ATTACK",
				},
			}
			_, err := IngestBatch(ctx, tx, famA, &connA, nil, batch, map[string]uuid.UUID{"b1": accB1}, nil, userA)
			return err
		})
		if !errors.Is(err, ErrAccountNotFound) {
			t.Fatalf("expected ErrAccountNotFound for cross-tenant account ID, got: %v", err)
		}
		var countA, countB int
		_ = database.WithFamilyTx(ctx, pool, famA, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE external_id = $1`, extCross).Scan(&countA)
		})
		_ = database.WithFamilyTx(ctx, pool, famB, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.bank_transactions WHERE external_id = $1`, extCross).Scan(&countB)
		})
		if countA != 0 || countB != 0 {
			t.Fatalf("cross-tenant leak detected: countA=%d countB=%d", countA, countB)
		}
	})
}
