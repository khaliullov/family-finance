package transaction

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/database"
)

type stage6B21LockOrderConnector struct {
	mu       sync.Mutex
	accounts []connector.AccountDTO
}

func (c *stage6B21LockOrderConnector) ProviderCode() string { return "s6b21_lock_mock" }
func (c *stage6B21LockOrderConnector) HealthCheck(ctx context.Context, encryptedCredentials []byte) error {
	return nil
}
func (c *stage6B21LockOrderConnector) FetchCards(ctx context.Context, encryptedCredentials []byte, accountExternalID string) ([]connector.CardDTO, error) {
	return nil, nil
}
func (c *stage6B21LockOrderConnector) FetchAccounts(ctx context.Context, encryptedCredentials []byte) ([]connector.AccountDTO, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]connector.AccountDTO, len(c.accounts))
	copy(out, c.accounts)
	return out, nil
}
func (c *stage6B21LockOrderConnector) FetchBalances(ctx context.Context, encryptedCredentials []byte, accountExternalIDs []string) ([]connector.BalanceDTO, error) {
	return nil, nil
}
func (c *stage6B21LockOrderConnector) FetchTransactions(ctx context.Context, encryptedCredentials []byte, params connector.SyncParams) (*connector.SyncResult, error) {
	return &connector.SyncResult{}, nil
}

// TestStage6B21_Finding002_SyncConnectionVsIngestBatch_ZeroDeadlocks reproduces the exact
// Stage 6B.20 AB-BA deadlock scenario (SyncConnection receiving accounts in reverse/shuffled UUID
// order concurrently with IngestBatch locking accounts in ascending UUID order) and verifies
// ZERO SQLSTATE 40P01 deadlocks and 100% consistent final state across repeated barrier rounds.
func TestStage6B21_Finding002_SyncConnectionVsIngestBatch_ZeroDeadlocks(t *testing.T) {
	ctx := context.Background()
	pool := getWorkerPool(t)
	defer pool.Close()

	// Helper to set up a family, user, active bank connection, and N pre-existing accounts with deterministic ordered UUIDs.
	setupConnAndAccounts := func(t *testing.T, accIDs []uuid.UUID, accExtIDs []string) (uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		famID, usrID, connID := setupTenantFixture(t, "s6b21_lock_mock")
		err := database.WithFamilyUserTx(ctx, pool, famID, usrID, func(tx pgx.Tx) error {
			for i, accID := range accIDs {
				_, err := tx.Exec(ctx, `
					INSERT INTO public.accounts (
						id, family_id, bank_connection_id, owner_user_id,
						external_id, name, type, currency, current_balance_minor
					) VALUES ($1, $2, $3, $4, $5, $6, 'checking', 'RUB', 100000)
				`, accID, famID, connID, usrID, accExtIDs[i], fmt.Sprintf("Account %d", i))
				if err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("setupConnAndAccounts failed: %v", err)
		}
		return famID, usrID, connID
	}

	// 1. Exact Stage 6B.20 AB-BA probe: SyncConnection returns [accHigh, accLow] while IngestBatch targets [accHigh, accLow]
	t.Run("01_ReverseOrderTwoAccounts_25Rounds_ZeroDeadlocks", func(t *testing.T) {
		accLow := uuid.MustParse("00000001-0000-4000-8000-000000000001")
		accHigh := uuid.MustParse("ffffffff-0000-4000-8000-ffffffffffff")
		suffix := uuid.New()
		accLow[12], accLow[13], accLow[14], accLow[15] = suffix[12], suffix[13], suffix[14], suffix[15]
		accHigh[12], accHigh[13], accHigh[14], accHigh[15] = suffix[12], suffix[13], suffix[14], suffix[15]

		extLow := "ext_low_" + uuid.NewString()[:8]
		extHigh := "ext_high_" + uuid.NewString()[:8]
		famID, usrID, connID := setupConnAndAccounts(t, []uuid.UUID{accLow, accHigh}, []string{extLow, extHigh})

		mockConn := &stage6B21LockOrderConnector{}
		registry := connector.NewRegistry()
		registry.Register(mockConn)
		svc := NewService(pool, registry)

		accountMap := map[string]uuid.UUID{
			extLow:  accLow,
			extHigh: accHigh,
		}

		const rounds = 25
		for round := 0; round < rounds; round++ {
			balLow := int64(200000 + round*100)
			balHigh := int64(300000 + round*100)
			// Deliberately return accounts in REVERSE UUID order: [accHigh, accLow]!
			mockConn.mu.Lock()
			mockConn.accounts = []connector.AccountDTO{
				{
					ExternalID: extHigh, Name: "Account High", Type: "checking", Currency: "RUB",
					Balance: &connector.CurrencyAmount{MinorUnits: balHigh, Currency: "RUB"},
					Cards: []connector.CardDTO{{
						ExternalID: "card_high_1", MaskedPAN: "*9999", DisplayName: "High Card",
						PaymentSystem: "MIR", Status: "ACTIVE", IsPrimary: true,
					}},
				},
				{
					ExternalID: extLow, Name: "Account Low", Type: "checking", Currency: "RUB",
					Balance: &connector.CurrencyAmount{MinorUnits: balLow, Currency: "RUB"},
					Cards: []connector.CardDTO{{
						ExternalID: "card_low_1", MaskedPAN: "*1111", DisplayName: "Low Card",
						PaymentSystem: "MIR", Status: "ACTIVE", IsPrimary: true,
					}},
				},
			}
			mockConn.mu.Unlock()

			// Barrier hook: pause SyncConnection right before entering its account-upsert tx
			// so both SyncConnection and IngestBatch race directly on public.accounts locks!
			syncReady := make(chan struct{})
			releaseBoth := make(chan struct{})
			var closeOnce sync.Once
			svc.BeforeInitialWriteHook = func(_ uuid.UUID) {
				closeOnce.Do(func() { close(syncReady) })
				<-releaseBoth
			}

			var wg sync.WaitGroup
			var syncErr, ingestErr error
			wg.Add(2)

			go func() {
				defer wg.Done()
				defer closeOnce.Do(func() { close(syncReady) })
				_, syncErr = svc.SyncConnection(ctx, famID, connID, SyncOptions{})
			}()

			go func() {
				defer wg.Done()
				<-syncReady
				close(releaseBoth)
				txTime := time.Date(2026, 11, 1, 10, round, 0, 0, time.UTC)
				ingestErr = database.WithFamilyUserTx(ctx, pool, famID, usrID, func(tx pgx.Tx) error {
					_, err := IngestBatch(ctx, tx, famID, &connID, nil, []connector.CanonicalBankTransaction{
						{
							ExternalID: fmt.Sprintf("tx-high-%d-%s", round, uuid.NewString()[:6]), AccountExternalID: extHigh,
							Amount:        connector.CurrencyAmount{MinorUnits: -1500, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -1500, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: txTime,
							RawDescription: fmt.Sprintf("Race High %d", round),
						},
						{
							ExternalID: fmt.Sprintf("tx-low-%d-%s", round, uuid.NewString()[:6]), AccountExternalID: extLow,
							Amount:        connector.CurrencyAmount{MinorUnits: -1200, Currency: "RUB"},
							AccountAmount: connector.CurrencyAmount{MinorUnits: -1200, Currency: "RUB"},
							BookingStatus: "posted", OperationType: "purchase", TransactionTime: txTime,
							RawDescription: fmt.Sprintf("Race Low %d", round),
						},
					}, accountMap, nil, usrID)
					return err
				})
			}()

			wg.Wait()
			svc.BeforeInitialWriteHook = nil

			for label, err := range map[string]error{"SyncConnection": syncErr, "IngestBatch": ingestErr} {
				if err != nil {
					var pgErr *pgconn.PgError
					if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
						t.Fatalf("FINDING-6B20-002 DEADLOCK (SQLSTATE 40P01) on round %d in %s: %v", round, label, err)
					}
					t.Fatalf("unexpected error on round %d in %s: %v", round, label, err)
				}
			}
		}

		// Verify final consistent balances, cards, and ingested transactions
		var finalLowBal, finalHighBal int64
		var txCount, cardCount int
		if err := database.WithFamilyTx(ctx, pool, famID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT current_balance_minor FROM public.accounts WHERE id=$1`, accLow).Scan(&finalLowBal); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT current_balance_minor FROM public.accounts WHERE id=$1`, accHigh).Scan(&finalHighBal); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transactions WHERE family_id=$1`, famID).Scan(&txCount); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT count(*) FROM public.cards WHERE family_id=$1`, famID).Scan(&cardCount)
		}); err != nil {
			t.Fatalf("final verification query failed: %v", err)
		}
		wantLowBal := int64(200000 + (rounds-1)*100)
		wantHighBal := int64(300000 + (rounds-1)*100)
		if finalLowBal != wantLowBal || finalHighBal != wantHighBal || txCount != rounds*2 || cardCount != 2 {
			t.Fatalf("final state mismatch: lowBal=%d (want %d) highBal=%d (want %d) txCount=%d (want %d) cardCount=%d (want 2)",
				finalLowBal, wantLowBal, finalHighBal, wantHighBal, txCount, rounds*2, cardCount)
		}
	})

	// 2. Multi-account shuffled order (4 accounts, 20 concurrent rounds with 2 concurrent IngestBatch writers)
	t.Run("02_FourAccounts_ShuffledOrder_20Rounds_ZeroDeadlocks", func(t *testing.T) {
		suffix := uuid.New()
		accIDs := []uuid.UUID{
			uuid.MustParse("10000000-0000-4000-8000-000000000001"),
			uuid.MustParse("40000000-0000-4000-8000-000000000002"),
			uuid.MustParse("80000000-0000-4000-8000-000000000003"),
			uuid.MustParse("e0000000-0000-4000-8000-000000000004"),
		}
		extIDs := make([]string, len(accIDs))
		accountMap := make(map[string]uuid.UUID, len(accIDs))
		for i := range accIDs {
			accIDs[i][12], accIDs[i][13], accIDs[i][14], accIDs[i][15] = suffix[12], suffix[13], suffix[14], suffix[15]
			extIDs[i] = fmt.Sprintf("ext_shuf_%d_%s", i, uuid.NewString()[:6])
			accountMap[extIDs[i]] = accIDs[i]
		}
		famID, usrID, connID := setupConnAndAccounts(t, accIDs, extIDs)

		mockConn := &stage6B21LockOrderConnector{}
		registry := connector.NewRegistry()
		registry.Register(mockConn)
		svc := NewService(pool, registry)

		perms := [][]int{
			{3, 1, 2, 0},
			{2, 3, 0, 1},
			{3, 2, 1, 0},
			{1, 3, 0, 2},
		}

		for round := 0; round < 20; round++ {
			perm := perms[round%len(perms)]
			dtos := make([]connector.AccountDTO, 0, len(perm))
			for _, idx := range perm {
				dtos = append(dtos, connector.AccountDTO{
					ExternalID: extIDs[idx], Name: fmt.Sprintf("Acc %d", idx), Type: "checking", Currency: "RUB",
					Balance: &connector.CurrencyAmount{MinorUnits: int64(500000 + round*10 + idx), Currency: "RUB"},
				})
			}
			mockConn.mu.Lock()
			mockConn.accounts = dtos
			mockConn.mu.Unlock()

			start := make(chan struct{})
			var wg sync.WaitGroup
			errCh := make(chan error, 3)

			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				if _, err := svc.SyncConnection(ctx, famID, connID, SyncOptions{}); err != nil {
					errCh <- fmt.Errorf("SyncConnection: %w", err)
				}
			}()
			for w := 0; w < 2; w++ {
				go func(workerIdx int) {
					defer wg.Done()
					<-start
					txTime := time.Date(2026, 11, 2, workerIdx, round, 0, 0, time.UTC)
					err := database.WithFamilyUserTx(ctx, pool, famID, usrID, func(tx pgx.Tx) error {
						_, err := IngestBatch(ctx, tx, famID, &connID, nil, []connector.CanonicalBankTransaction{
							{
								ExternalID: fmt.Sprintf("shuf-%d-%d-a-%s", round, workerIdx, uuid.NewString()[:5]), AccountExternalID: extIDs[(workerIdx+3)%4],
								Amount:        connector.CurrencyAmount{MinorUnits: -1000, Currency: "RUB"},
								AccountAmount: connector.CurrencyAmount{MinorUnits: -1000, Currency: "RUB"},
								BookingStatus: "posted", OperationType: "purchase", TransactionTime: txTime, RawDescription: "Shuf A",
							},
							{
								ExternalID: fmt.Sprintf("shuf-%d-%d-b-%s", round, workerIdx, uuid.NewString()[:5]), AccountExternalID: extIDs[workerIdx],
								Amount:        connector.CurrencyAmount{MinorUnits: -2000, Currency: "RUB"},
								AccountAmount: connector.CurrencyAmount{MinorUnits: -2000, Currency: "RUB"},
								BookingStatus: "posted", OperationType: "purchase", TransactionTime: txTime, RawDescription: "Shuf B",
							},
						}, accountMap, nil, usrID)
						return err
					})
					if err != nil {
						errCh <- fmt.Errorf("IngestBatch[%d]: %w", workerIdx, err)
					}
				}(w)
			}
			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
					t.Fatalf("DEADLOCK (SQLSTATE 40P01) on shuffled round %d: %v", round, err)
				}
				t.Fatalf("shuffled round %d failed: %v", round, err)
			}
		}
	})

	// 3. Duplicate or empty provider account external_id fails closed cleanly without partial updates
	t.Run("03_DuplicateAndEmptyExternalID_FailClosed", func(t *testing.T) {
		accID := uuid.New()
		extID := "ext_valid_" + uuid.NewString()[:8]
		famID, _, connID := setupConnAndAccounts(t, []uuid.UUID{accID}, []string{extID})

		mockConn := &stage6B21LockOrderConnector{}
		registry := connector.NewRegistry()
		registry.Register(mockConn)
		svc := NewService(pool, registry)

		// Duplicate external_id
		mockConn.accounts = []connector.AccountDTO{
			{ExternalID: extID, Name: "A1", Type: "checking", Currency: "RUB", Balance: &connector.CurrencyAmount{MinorUnits: 999999, Currency: "RUB"}},
			{ExternalID: extID, Name: "A2", Type: "checking", Currency: "RUB", Balance: &connector.CurrencyAmount{MinorUnits: 888888, Currency: "RUB"}},
		}
		if _, err := svc.SyncConnection(ctx, famID, connID, SyncOptions{}); err == nil {
			t.Fatal("expected SyncConnection to reject duplicate provider account external_id")
		}

		// Empty external_id
		mockConn.accounts = []connector.AccountDTO{
			{ExternalID: "   ", Name: "Empty", Type: "checking", Currency: "RUB"},
		}
		if _, err := svc.SyncConnection(ctx, famID, connID, SyncOptions{}); err == nil {
			t.Fatal("expected SyncConnection to reject empty provider account external_id")
		}

		// Original balance must remain untouched (100000)
		var bal int64
		_ = database.WithFamilyTx(ctx, pool, famID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT current_balance_minor FROM public.accounts WHERE id=$1`, accID).Scan(&bal)
		})
		if bal != 100000 {
			t.Fatalf("partial account update leaked on failed sync! got bal=%d want 100000", bal)
		}
	})
}
