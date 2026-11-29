package transaction

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/khaliullov/family-finance/internal/account"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/database"
)

type stage6B23CardSyncConnector struct {
	mu       sync.Mutex
	accounts []connector.AccountDTO
}

func (c *stage6B23CardSyncConnector) ProviderCode() string { return "s6b23_card_mock" }
func (c *stage6B23CardSyncConnector) HealthCheck(ctx context.Context, enc []byte) error {
	return nil
}
func (c *stage6B23CardSyncConnector) FetchCards(ctx context.Context, enc []byte, id string) ([]connector.CardDTO, error) {
	return nil, nil
}
func (c *stage6B23CardSyncConnector) FetchAccounts(ctx context.Context, enc []byte) ([]connector.AccountDTO, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]connector.AccountDTO, len(c.accounts))
	copy(out, c.accounts)
	return out, nil
}
func (c *stage6B23CardSyncConnector) FetchBalances(ctx context.Context, enc []byte, ids []string) ([]connector.BalanceDTO, error) {
	return nil, nil
}
func (c *stage6B23CardSyncConnector) FetchTransactions(ctx context.Context, enc []byte, p connector.SyncParams) (*connector.SyncResult, error) {
	return &connector.SyncResult{}, nil
}

// TestStage6B23_Limitation005_SyncConnectionNullExternalIDPrimaryCard verifies NULL-safe
// primary-card clearing (external_id IS DISTINCT FROM $3), manual card metadata preservation,
// unrelated account isolation, provider primary switches, and concurrent safety.
func TestStage6B23_Limitation005_SyncConnectionNullExternalIDPrimaryCard(t *testing.T) {
	ctx := context.Background()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()
	appPool := getAppPool(t)
	defer appPool.Close()
	accRepo := account.NewRepository(appPool)

	// 1-9. Manual NULL external_id primary card cleared cleanly, preserved with metadata,
	//      provider primary promoted, unrelated account untouched, and multi-provider primary switches work.
	t.Run("01_ManualNullExternalID_ClearedPreserved_Isolated_AndProviderSwitches", func(t *testing.T) {
		famID, usrID, connID := setupTenantFixture(t, "s6b23_card_mock")
		syncedAccID := uuid.New()
		unrelatedAccID := uuid.New()
		syncedExtID := "ext_synced_" + uuid.NewString()[:8]

		if err := database.WithFamilyUserTx(ctx, workerPool, famID, usrID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, bank_connection_id, owner_user_id, external_id, name, type, currency, current_balance_minor)
				VALUES ($1,$2,$3,$4,$5,'Synced Account','checking','RUB',100000)
			`, syncedAccID, famID, connID, usrID, syncedExtID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor)
				VALUES ($1,$2,$3,'Unrelated Manual Account','checking','RUB',50000)
			`, unrelatedAccID, famID, usrID)
			return err
		}); err != nil {
			t.Fatalf("seed accounts failed: %v", err)
		}

		// Create manual primary card with external_id = NULL on synced account
		manualCard, err := accRepo.CreateCard(ctx, famID, account.Card{
			AccountID: syncedAccID, OwnerUserID: usrID, ExternalID: nil,
			MaskedPAN: "*4321", DisplayName: "My Manual Primary",
			PaymentSystem: account.PaymentSystemMir, IsPrimary: true, Status: account.CardStatusActive,
		})
		if err != nil {
			t.Fatalf("create manual card failed: %v", err)
		}

		// Create unrelated account manual primary card (external_id = NULL) — MUST remain untouched!
		unrelatedCard, err := accRepo.CreateCard(ctx, famID, account.Card{
			AccountID: unrelatedAccID, OwnerUserID: usrID, ExternalID: nil,
			MaskedPAN: "*7777", DisplayName: "Unrelated Primary",
			PaymentSystem: account.PaymentSystemVisa, IsPrimary: true, Status: account.CardStatusActive,
		})
		if err != nil {
			t.Fatalf("create unrelated card failed: %v", err)
		}

		mockConn := &stage6B23CardSyncConnector{
			accounts: []connector.AccountDTO{{
				ExternalID: syncedExtID, Name: "Synced Account", Type: "checking", Currency: "RUB",
				Balance: &connector.CurrencyAmount{MinorUnits: 120000, Currency: "RUB"},
				Cards: []connector.CardDTO{
					{ExternalID: "prov_card_1", MaskedPAN: "*1111", DisplayName: "Provider Primary 1", PaymentSystem: "MIR", Status: "ACTIVE", IsPrimary: true},
					{ExternalID: "prov_card_2", MaskedPAN: "*2222", DisplayName: "Provider Secondary 2", PaymentSystem: "MIR", Status: "ACTIVE", IsPrimary: false},
				},
			}},
		}
		reg := connector.NewRegistry()
		reg.Register(mockConn)
		svc := NewService(workerPool, reg)

		// First sync: MUST succeed without SQLSTATE 23505!
		if _, err := svc.SyncConnection(ctx, famID, connID, SyncOptions{}); err != nil {
			t.Fatalf("SyncConnection with manual NULL external_id primary card failed: %v", err)
		}

		// Verify DB state on synced account:
		// - Exactly 1 primary card (prov_card_1)
		// - Manual card preserved with original metadata and is_primary=FALSE
		var primaryCount int
		var manualPrimary bool
		var manualDisplay, manualPAN, manualStatus string
		var prov1Primary bool
		var unrelatedPrimary bool
		if err := database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.cards WHERE family_id=$1 AND account_id=$2 AND is_primary=TRUE`, famID, syncedAccID).Scan(&primaryCount); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT is_primary, display_name, masked_pan, status FROM public.cards WHERE family_id=$1 AND id=$2`, famID, manualCard.ID).Scan(&manualPrimary, &manualDisplay, &manualPAN, &manualStatus); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT is_primary FROM public.cards WHERE family_id=$1 AND account_id=$2 AND external_id='prov_card_1'`, famID, syncedAccID).Scan(&prov1Primary); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT is_primary FROM public.cards WHERE family_id=$1 AND id=$2`, famID, unrelatedCard.ID).Scan(&unrelatedPrimary)
		}); err != nil {
			t.Fatalf("verify DB state failed: %v", err)
		}
		if primaryCount != 1 || manualPrimary || manualDisplay != "My Manual Primary" || manualPAN != "*4321" || manualStatus != "ACTIVE" || !prov1Primary || !unrelatedPrimary {
			t.Fatalf("post-sync card state mismatch: primaryCnt=%d manual=(prim=%v name=%q pan=%q st=%s) prov1Prim=%v unrelatedPrim=%v",
				primaryCount, manualPrimary, manualDisplay, manualPAN, manualStatus, prov1Primary, unrelatedPrimary)
		}

		// Second sync: switch primary from prov_card_1 -> prov_card_2
		mockConn.mu.Lock()
		mockConn.accounts[0].Cards = []connector.CardDTO{
			{ExternalID: "prov_card_1", MaskedPAN: "*1111", DisplayName: "Provider Primary 1", PaymentSystem: "MIR", Status: "ACTIVE", IsPrimary: false},
			{ExternalID: "prov_card_2", MaskedPAN: "*2222", DisplayName: "Provider Primary 2", PaymentSystem: "MIR", Status: "ACTIVE", IsPrimary: true},
		}
		mockConn.mu.Unlock()
		if _, err := svc.SyncConnection(ctx, famID, connID, SyncOptions{}); err != nil {
			t.Fatalf("second SyncConnection (primary switch) failed: %v", err)
		}

		var prov2Primary bool
		_ = database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
			_ = tx.QueryRow(ctx, `SELECT count(*) FROM public.cards WHERE family_id=$1 AND account_id=$2 AND is_primary=TRUE`, famID, syncedAccID).Scan(&primaryCount)
			_ = tx.QueryRow(ctx, `SELECT is_primary FROM public.cards WHERE family_id=$1 AND account_id=$2 AND external_id='prov_card_1'`, famID, syncedAccID).Scan(&prov1Primary)
			return tx.QueryRow(ctx, `SELECT is_primary FROM public.cards WHERE family_id=$1 AND account_id=$2 AND external_id='prov_card_2'`, famID, syncedAccID).Scan(&prov2Primary)
		})
		if primaryCount != 1 || prov1Primary || !prov2Primary {
			t.Fatalf("primary switch mismatch: cnt=%d prov1=%v prov2=%v", primaryCount, prov1Primary, prov2Primary)
		}
	})

	// 10. Barrier concurrency: SyncConnection vs SetPrimaryCard on manual NULL external_id card (15 rounds, 0 deadlocks, 0 23505)
	t.Run("02_BarrierConcurrent_SyncConnection_Vs_SetPrimaryCard_NullExternalID", func(t *testing.T) {
		famID, usrID, connID := setupTenantFixture(t, "s6b23_card_mock")
		accLow := uuid.MustParse("00000030-0000-4000-8000-000000000001")
		accHigh := uuid.MustParse("ffffff30-0000-4000-8000-ffffffffffff")
		sfx := uuid.New()
		copy(accLow[12:], sfx[12:])
		copy(accHigh[12:], sfx[12:])
		extLow := "ext_c_lo_" + uuid.NewString()[:8]
		extHigh := "ext_c_hi_" + uuid.NewString()[:8]

		if err := database.WithFamilyUserTx(ctx, workerPool, famID, usrID, func(tx pgx.Tx) error {
			for _, a := range []struct {
				id  uuid.UUID
				ext string
			}{{accLow, extLow}, {accHigh, extHigh}} {
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.accounts (id, family_id, bank_connection_id, owner_user_id, external_id, name, type, currency, current_balance_minor)
					VALUES ($1,$2,$3,$4,$5,'Acc','checking','RUB',100000)
				`, a.id, famID, connID, usrID, a.ext); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed accounts: %v", err)
		}

		// Both accounts have manual primary cards with external_id = NULL!
		manualHi, err := accRepo.CreateCard(ctx, famID, account.Card{
			AccountID: accHigh, OwnerUserID: usrID, ExternalID: nil,
			MaskedPAN: "*7777", DisplayName: "Manual Hi", PaymentSystem: account.PaymentSystemMir, IsPrimary: true, Status: account.CardStatusActive,
		})
		if err != nil {
			t.Fatal(err)
		}
		manualLo, err := accRepo.CreateCard(ctx, famID, account.Card{
			AccountID: accLow, OwnerUserID: usrID, ExternalID: nil,
			MaskedPAN: "*8888", DisplayName: "Manual Lo", PaymentSystem: account.PaymentSystemMir, IsPrimary: true, Status: account.CardStatusActive,
		})
		if err != nil {
			t.Fatal(err)
		}

		mockConn := &stage6B23CardSyncConnector{}
		reg := connector.NewRegistry()
		reg.Register(mockConn)
		svc := NewService(workerPool, reg)

		const rounds = 15
		for r := 0; r < rounds; r++ {
			mockConn.mu.Lock()
			mockConn.accounts = []connector.AccountDTO{
				{
					ExternalID: extHigh, Name: "Hi", Type: "checking", Currency: "RUB",
					Balance: &connector.CurrencyAmount{MinorUnits: int64(200000 + r), Currency: "RUB"},
					Cards:   []connector.CardDTO{{ExternalID: "sync_hi_1", MaskedPAN: "*9999", DisplayName: "Sync Hi", PaymentSystem: "MIR", Status: "ACTIVE", IsPrimary: true}},
				},
				{
					ExternalID: extLow, Name: "Lo", Type: "checking", Currency: "RUB",
					Balance: &connector.CurrencyAmount{MinorUnits: int64(150000 + r), Currency: "RUB"},
					Cards:   []connector.CardDTO{{ExternalID: "sync_lo_1", MaskedPAN: "*1111", DisplayName: "Sync Lo", PaymentSystem: "MIR", Status: "ACTIVE", IsPrimary: true}},
				},
			}
			mockConn.mu.Unlock()

			ready := make(chan struct{})
			goCh := make(chan struct{})
			var once sync.Once
			svc.BeforeInitialWriteHook = func(_ uuid.UUID) {
				once.Do(func() { close(ready) })
				<-goCh
			}

			var wg sync.WaitGroup
			var eSync, eHi, eLo error
			wg.Add(3)
			go func() {
				defer wg.Done()
				defer once.Do(func() { close(ready) })
				_, eSync = svc.SyncConnection(ctx, famID, connID, SyncOptions{})
			}()
			go func() {
				defer wg.Done()
				<-ready
				close(goCh)
				eHi = accRepo.SetPrimaryCard(ctx, famID, accHigh, manualHi.ID)
			}()
			go func() {
				defer wg.Done()
				<-goCh
				eLo = accRepo.SetPrimaryCard(ctx, famID, accLow, manualLo.ID)
			}()
			wg.Wait()
			svc.BeforeInitialWriteHook = nil

			for lbl, e := range map[string]error{"sync": eSync, "setPrimHi": eHi, "setPrimLo": eLo} {
				if e != nil {
					var pgErr *pgconn.PgError
					if errors.As(e, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "23505") {
						t.Fatalf("round %d %s failed with SQLSTATE %s: %v", r, lbl, pgErr.Code, e)
					}
					t.Fatalf("round %d %s error: %v", r, lbl, e)
				}
			}

			// Verify invariant: exactly 1 primary card per account after every round
			for _, accID := range []uuid.UUID{accLow, accHigh} {
				var cnt int
				_ = database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
					return tx.QueryRow(ctx, `SELECT count(*) FROM public.cards WHERE family_id=$1 AND account_id=$2 AND is_primary=TRUE`, famID, accID).Scan(&cnt)
				})
				if cnt != 1 {
					t.Fatalf("round %d account %s primary card count=%d (want 1)", r, accID, cnt)
				}
			}
		}
		_ = fmt.Sprintf("verified %d rounds", rounds)
	})
}
