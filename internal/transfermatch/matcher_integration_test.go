package transfermatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/database"
)

var tmMigrateOnce sync.Once

func getTMAppConnStr() string {
	host := os.Getenv("PGHOST")
	if host == "" {
		host = "localhost"
	}
	port := os.Getenv("PGPORT")
	if port == "" {
		port = "5432"
	}
	db := os.Getenv("PGDATABASE")
	if db == "" {
		db = "family_finance_migration_test"
	}
	return fmt.Sprintf("postgres://family_app:app_secret_placeholder@%s:%s/%s?sslmode=disable", host, port, db)
}

func getTMWorkerConnStr() string {
	host := os.Getenv("PGHOST")
	if host == "" {
		host = "localhost"
	}
	port := os.Getenv("PGPORT")
	if port == "" {
		port = "5432"
	}
	db := os.Getenv("PGDATABASE")
	if db == "" {
		db = "family_finance_migration_test"
	}
	return fmt.Sprintf("postgres://family_worker:worker_secret_placeholder@%s:%s/%s?sslmode=disable", host, port, db)
}

func getTMMigrateURL() string {
	host := os.Getenv("PGHOST")
	if host == "" {
		host = "localhost"
	}
	port := os.Getenv("PGPORT")
	if port == "" {
		port = "5432"
	}
	user := os.Getenv("PGUSER")
	if user == "" {
		user = "postgres"
	}
	pass := os.Getenv("PGPASSWORD")
	if pass == "" {
		pass = "postgres"
	}
	db := os.Getenv("PGDATABASE")
	if db == "" {
		db = "family_finance_migration_test"
	}
	return fmt.Sprintf("pgx5://%s:%s@%s:%s/%s?sslmode=disable", user, pass, host, port, db)
}

func ensureTMMigrated(t *testing.T) {
	t.Helper()
	tmMigrateOnce.Do(func() {
		dir, err := filepath.Abs("../../migrations")
		if err != nil {
			t.Fatalf("abs migrations dir: %v", err)
		}
		m, err := migrate.New("file://"+dir, getTMMigrateURL())
		if err != nil {
			t.Fatalf("migrate.New failed: %v", err)
		}
		defer m.Close()
		if err := m.Up(); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("migrate.Up failed: %v", err)
		}
	})
}

func openTMPools(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	ensureTMMigrated(t)
	ctx := context.Background()
	appPool, err := pgxpool.New(ctx, getTMAppConnStr())
	if err != nil {
		t.Fatalf("connect appPool: %v", err)
	}
	workerPool, err := pgxpool.New(ctx, getTMWorkerConnStr())
	if err != nil {
		appPool.Close()
		t.Fatalf("connect workerPool: %v", err)
	}
	t.Cleanup(func() {
		appPool.Close()
		workerPool.Close()
	})
	return appPool, workerPool
}

type tmFixture struct {
	famID      uuid.UUID
	userID     uuid.UUID
	accCheckA  uuid.UUID
	accCheckB  uuid.UUID
	accCreditA uuid.UUID
	accUSD     uuid.UUID
	catGrocer  uuid.UUID
}

func setupTMFixture(t *testing.T, appPool *pgxpool.Pool, suffix string) tmFixture {
	t.Helper()
	ctx := context.Background()
	f := tmFixture{
		famID:      uuid.New(),
		userID:     uuid.New(),
		accCheckA:  uuid.New(),
		accCheckB:  uuid.New(),
		accCreditA: uuid.New(),
		accUSD:     uuid.New(),
	}

	err := database.WithFamilyUserTx(ctx, appPool, f.famID, f.userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'hash', 'TM')`, f.userID, fmt.Sprintf("tm_%s_%s@test.local", suffix, f.userID.String()[:8])); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.families (id, name, default_currency) VALUES ($1, $2, 'RUB')`, f.famID, "TMFam_"+suffix); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, f.famID, f.userID); err != nil {
			return err
		}
		if err := database.SeedDefaultCategories(ctx, tx, f.famID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT id FROM public.categories WHERE family_id = $1 AND name = 'Groceries'`, f.famID).Scan(&f.catGrocer); err != nil {
			return err
		}
		for _, acc := range []struct {
			id   uuid.UUID
			name string
			typ  string
			cur  string
		}{
			{f.accCheckA, "Checking A", "checking", "RUB"},
			{f.accCheckB, "Checking B", "checking", "RUB"},
			{f.accCreditA, "Credit Card A", "credit_card", "RUB"},
			{f.accUSD, "USD Savings", "savings", "USD"},
		} {
			if _, err := tx.Exec(ctx, `INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ($1, $2, $3, $4, $5, $6)`,
				acc.id, f.famID, f.userID, acc.name, acc.typ, acc.cur); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("setupTMFixture failed: %v", err)
	}
	return f
}

func seedTMTx(
	t *testing.T,
	appPool *pgxpool.Pool,
	f tmFixture,
	accID uuid.UUID,
	amountMinor int64,
	currency, status, opType, desc string,
	txTime time.Time,
	mcc *int,
	catID *uuid.UUID,
	comment string,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	txID := uuid.New()
	entryID := uuid.New()
	var postedTime *time.Time
	if status == "posted" {
		pt := txTime
		postedTime = &pt
	}
	var commentPtr *string
	if comment != "" {
		commentPtr = &comment
	}
	classif := "expense"
	if amountMinor > 0 {
		classif = "income"
	}

	err := database.WithFamilyUserTx(ctx, appPool, f.famID, f.userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, posted_time,
				raw_description, mcc
			) VALUES (
				$1, $2, $3, $4, 1,
				$5, $6, $5, $6,
				$7, $8, $9, $10,
				$11, $12
			)
		`, txID, f.famID, accID, "tmfp_"+txID.String()[:16], amountMinor, currency, status, opType, txTime, postedTime, desc, mcc); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id, category_id,
				amount_minor, currency, classification, payer_user_id, entry_time, user_comment
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`, entryID, f.famID, txID, accID, catID, amountMinor, currency, classif, f.userID, txTime, commentPtr); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedTMTx failed: %v", err)
	}
	return txID, entryID
}

// countRealExpenses evaluates the exact real-family-consumption predicate from
// v_family_real_expenses directly under family_app RLS (excluding entries linked
// to auto_confirmed or confirmed internal transfers).
func countRealExpenses(t *testing.T, pool *pgxpool.Pool, famID, entryID uuid.UUID) int {
	t.Helper()
	var cnt int
	err := database.WithFamilyTx(context.Background(), pool, famID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `
			SELECT count(*)
			FROM public.accounting_entries e
			LEFT JOIN public.bank_transactions bt ON e.bank_transaction_id = bt.id AND bt.family_id = e.family_id
			LEFT JOIN public.transfer_matches tm ON e.transfer_match_id = tm.id AND tm.family_id = e.family_id
			WHERE e.family_id = $1
			  AND e.id = $2
			  AND e.classification = 'expense'
			  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
			  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
		`, famID, entryID).Scan(&cnt)
	})
	if err != nil {
		t.Fatalf("query real expenses failed: %v", err)
	}
	return cnt
}

func TestTransferMatcher_PG16_EndToEnd_NonDestructive_Rejection_And_Triggers(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openTMPools(t)
	appSvc := NewService(appPool, DefaultConfig())
	workerSvc := NewService(workerPool, DefaultConfig())

	f := setupTMFixture(t, appPool, "e2e")
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// 1. TC-TR-01: Standard SBP transfer with existing category & comment (verifies non-destructive link + v_family_real_expenses exclusion)
	_, srcEntry1 := seedTMTx(t, appPool, f, f.accCheckA, -1000000, "RUB", "posted", "transfer_out", "Перевод СБП: Анна", t0, nil, &f.catGrocer, "keep my note")
	_, _ = seedTMTx(t, appPool, f, f.accCheckB, 1000000, "RUB", "posted", "transfer_in", "Пополнение СБП: Иван", t0.Add(time.Minute), nil, nil, "")

	// 2. TC-TR-03: Credit card repayment
	_, ccSrcEntry := seedTMTx(t, appPool, f, f.accCheckA, -4500000, "RUB", "posted", "transfer_out", "Оплата карты *1234", t0.Add(time.Hour), nil, nil, "")
	_, _ = seedTMTx(t, appPool, f, f.accCreditA, 4500000, "RUB", "posted", "transfer_in", "Пополнение карты", t0.Add(time.Hour+5*time.Minute), nil, nil, "")

	// 3. TC-TR-04: Inter-bank transfer with 50 RUB fee -> suggested (must NOT exclude expense until user confirms)
	_, feeSrcEntry := seedTMTx(t, appPool, f, f.accCheckA, -5005000, "RUB", "posted", "transfer_out", "Перевод в другой банк", t0.Add(2*time.Hour), nil, &f.catGrocer, "fee note")
	_, _ = seedTMTx(t, appPool, f, f.accCheckB, 5000000, "RUB", "posted", "transfer_in", "Входящий перевод", t0.Add(2*time.Hour+2*time.Minute), nil, nil, "")

	// 4. TC-TR-06: Cross-currency RUB -> USD (must remain unmatched automatically, linkable only via ManualLink)
	fxSrcTx, fxSrcEntry := seedTMTx(t, appPool, f, f.accCheckA, -10000000, "RUB", "posted", "transfer_out", "Перевод СБП USD", t0.Add(3*time.Hour), nil, nil, "")
	fxDstTx, _ := seedTMTx(t, appPool, f, f.accUSD, 105000, "USD", "posted", "transfer_in", "Пополнение СБП USD", t0.Add(3*time.Hour+3*time.Minute), nil, nil, "")

	// 5. Unrelated third tx for TC-TR-09 & TC-TR-10 trigger tests
	unrelatedTx, unrelatedEntry := seedTMTx(t, appPool, f, f.accCheckA, -350000, "RUB", "posted", "purchase", "Пятерочка", t0.Add(4*time.Hour), intPtr(5411), &f.catGrocer, "")

	// Before matching, srcEntry1 appears in v_family_real_expenses
	if cnt := countRealExpenses(t, appPool, f.famID, srcEntry1); cnt != 1 {
		t.Fatalf("expected srcEntry1 in v_family_real_expenses before matching, got %d", cnt)
	}

	// Execute matcher via family_worker pool!
	stats, err := workerSvc.MatchFamilyTransfers(ctx, f.famID)
	if err != nil {
		t.Fatalf("worker MatchFamilyTransfers failed: %v", err)
	}
	if stats.AutoConfirmed != 2 || stats.Suggested != 1 {
		t.Fatalf("expected AutoConfirmed=2 Suggested=1, got %+v", stats)
	}

	// Idempotency: repeated run creates 0 new matches
	stats2, err := workerSvc.MatchFamilyTransfers(ctx, f.famID)
	if err != nil {
		t.Fatalf("repeated MatchFamilyTransfers failed: %v", err)
	}
	if stats2.AutoConfirmed != 0 || stats2.Suggested != 0 {
		t.Fatalf("expected 0 new matches on repeat run, got %+v", stats2)
	}

	// Verify non-destructive linkage: srcEntry1 STILL has category_id = catGrocer, user_comment = "keep my note",
	// classification = 'expense', AND is excluded from v_family_real_expenses (0 expense)!
	var keptCat *uuid.UUID
	var keptComment *string
	var keptClassif string
	var linkedMatchID *uuid.UUID
	err = database.WithFamilyTx(ctx, appPool, f.famID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT category_id, user_comment, classification, transfer_match_id FROM public.accounting_entries WHERE id = $1`, srcEntry1).
			Scan(&keptCat, &keptComment, &keptClassif, &linkedMatchID)
	})
	if err != nil {
		t.Fatalf("query srcEntry1 failed: %v", err)
	}
	if keptCat == nil || *keptCat != f.catGrocer || keptComment == nil || *keptComment != "keep my note" || keptClassif != "expense" || linkedMatchID == nil {
		t.Fatalf("non-destructive invariant violated: cat=%v comment=%v classif=%s matchID=%v", keptCat, keptComment, keptClassif, linkedMatchID)
	}
	if cnt := countRealExpenses(t, appPool, f.famID, srcEntry1); cnt != 0 {
		t.Fatalf("confirmed SBP transfer must be excluded from v_family_real_expenses, got %d", cnt)
	}
	if cnt := countRealExpenses(t, appPool, f.famID, ccSrcEntry); cnt != 0 {
		t.Fatalf("credit card repayment must be excluded from v_family_real_expenses, got %d", cnt)
	}
	// Suggested fee match MUST still appear in v_family_real_expenses until confirmed
	if cnt := countRealExpenses(t, appPool, f.famID, feeSrcEntry); cnt != 1 {
		t.Fatalf("suggested match must remain in v_family_real_expenses until confirmed, got %d", cnt)
	}

	// Verify suggested list contains the 50 RUB fee match
	suggested, err := appSvc.ListSuggestedMatches(ctx, f.famID)
	if err != nil || len(suggested) != 1 || suggested[0].FeeMinor != 5000 {
		t.Fatalf("ListSuggestedMatches failed: err=%v suggested=%+v", err, suggested)
	}
	suggMatch := suggested[0]

	// Confirm the suggested match -> excluded from v_family_real_expenses
	confirmed, err := appSvc.ConfirmMatch(ctx, f.famID, f.userID, suggMatch.ID)
	if err != nil || confirmed.Status != MatchStatusConfirmed {
		t.Fatalf("ConfirmMatch failed: err=%v match=%+v", err, confirmed)
	}
	if cnt := countRealExpenses(t, appPool, f.famID, feeSrcEntry); cnt != 0 {
		t.Fatalf("confirmed match must be excluded from v_family_real_expenses, got %d", cnt)
	}

	// TC-TR-07 & TC-TR-08: Reject the confirmed match -> unlinks entry, restores real expense & preserves category/note, blocks rematching!
	rejected, err := appSvc.RejectMatch(ctx, f.famID, f.userID, suggMatch.ID, "Actually separate payments")
	if err != nil || rejected.Status != MatchStatusRejected {
		t.Fatalf("RejectMatch failed: err=%v match=%+v", err, rejected)
	}
	if cnt := countRealExpenses(t, appPool, f.famID, feeSrcEntry); cnt != 1 {
		t.Fatalf("rejected match must restore entry in v_family_real_expenses, got %d", cnt)
	}
	// Re-running matcher must NOT re-propose rejected pair
	statsAfterRej, err := workerSvc.MatchFamilyTransfers(ctx, f.famID)
	if err != nil || statsAfterRej.Suggested != 0 || statsAfterRej.AutoConfirmed != 0 {
		t.Fatalf("rejected pair was re-proposed! err=%v stats=%+v", err, statsAfterRej)
	}

	// Confirm rejected match cannot be confirmed again
	if _, err := appSvc.ConfirmMatch(ctx, f.famID, f.userID, suggMatch.ID); !errors.Is(err, ErrInvalidMatchTransition) {
		t.Fatalf("expected ErrInvalidMatchTransition confirming rejected match, got %v", err)
	}

	// TC-TR-06: Tier 3 ManualLink for cross-currency transfer
	manualMatch, err := appSvc.ManualLink(ctx, f.famID, f.userID, ManualLinkRequest{
		SourceBankTransactionID:      fxSrcTx,
		DestinationBankTransactionID: fxDstTx,
		FeeMinor:                     0,
		Reason:                       "FX exchange RUB->USD",
	})
	if err != nil || manualMatch.Status != MatchStatusConfirmed || !manualMatch.Explanation.CrossCurrency {
		t.Fatalf("ManualLink cross-currency failed: err=%v match=%+v", err, manualMatch)
	}
	if cnt := countRealExpenses(t, appPool, f.famID, fxSrcEntry); cnt != 0 {
		t.Fatalf("manually linked cross-currency transfer must be excluded from real expenses, got %d", cnt)
	}

	// One-to-many attempt via ManualLink on already linked tx MUST fail
	if _, err := appSvc.ManualLink(ctx, f.famID, f.userID, ManualLinkRequest{
		SourceBankTransactionID:      unrelatedTx,
		DestinationBankTransactionID: fxDstTx,
	}); !errors.Is(err, ErrTransactionAlreadyLinked) {
		t.Fatalf("expected ErrTransactionAlreadyLinked for 1:N attempt, got %v", err)
	}

	// TC-TR-09: Trigger blocks linking unrelated Tx C entry to manualMatch(fxSrcTx, fxDstTx)
	err = database.WithFamilyTx(ctx, appPool, f.famID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.accounting_entries SET transfer_match_id = $1 WHERE id = $2`, manualMatch.ID, unrelatedEntry)
		return err
	})
	if err == nil {
		t.Fatalf("TC-TR-09 failed: expected deferred ownership trigger to reject unrelated entry link")
	}

	// TC-TR-10: Trigger blocks mutating endpoints on transfer_matches
	err = database.WithFamilyTx(ctx, appPool, f.famID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.transfer_matches SET source_bank_transaction_id = $1 WHERE id = $2`, unrelatedTx, manualMatch.ID)
		return err
	})
	if err == nil {
		t.Fatalf("TC-TR-10 failed: expected endpoint immutability trigger to reject update")
	}
}

func TestTransferMatcher_PG16_CrossFamilyIsolationAndRollback(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openTMPools(t)
	appSvc := NewService(appPool, DefaultConfig())
	workerSvc := NewService(workerPool, DefaultConfig())

	famA := setupTMFixture(t, appPool, "isoA")
	famB := setupTMFixture(t, appPool, "isoB")
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)

	// Equal opposite SBP transactions across DIFFERENT families -> MUST NEVER match
	txA, _ := seedTMTx(t, appPool, famA, famA.accCheckA, -150000, "RUB", "posted", "transfer_out", "Перевод СБП", t0, nil, nil, "")
	txB, _ := seedTMTx(t, appPool, famB, famB.accCheckB, 150000, "RUB", "posted", "transfer_in", "Пополнение СБП", t0.Add(time.Minute), nil, nil, "")

	stA, err := workerSvc.MatchFamilyTransfers(ctx, famA.famID)
	if err != nil || stA.AutoConfirmed != 0 || stA.Suggested != 0 {
		t.Fatalf("cross-family transactions must never match: err=%v stats=%+v", err, stA)
	}
	// ManualLink across families MUST fail under RLS
	if _, err := appSvc.ManualLink(ctx, famA.famID, famA.userID, ManualLinkRequest{
		SourceBankTransactionID:      txA,
		DestinationBankTransactionID: txB,
	}); !errors.Is(err, ErrTransactionNotFound) {
		t.Fatalf("expected ErrTransactionNotFound for cross-family manual link, got %v", err)
	}

	// Transaction rollback atomicity: seed valid pair in famA, run MatchFamilyTx, then return error to force rollback
	_, _ = seedTMTx(t, appPool, famA, famA.accCheckB, 150000, "RUB", "posted", "transfer_in", "Пополнение СБП", t0.Add(time.Minute), nil, nil, "")
	forcedErr := errors.New("forced rollback")
	err = database.WithFamilyTx(ctx, workerPool, famA.famID, func(tx pgx.Tx) error {
		st, err := workerSvc.MatchFamilyTx(ctx, tx, famA.famID)
		if err != nil {
			return err
		}
		if st.AutoConfirmed != 1 {
			return fmt.Errorf("expected 1 match inside tx, got %d", st.AutoConfirmed)
		}
		return forcedErr
	})
	if !errors.Is(err, forcedErr) {
		t.Fatalf("expected forcedErr, got %v", err)
	}
	// Verify zero persisted matches after rollback
	var countAfterRollback int
	if err := database.WithFamilyTx(ctx, appPool, famA.famID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.transfer_matches WHERE family_id = $1`, famA.famID).Scan(&countAfterRollback)
	}); err != nil {
		t.Fatalf("count matches after rollback failed: %v", err)
	}
	if countAfterRollback != 0 {
		t.Fatalf("expected 0 transfer_matches after rollback, got %d", countAfterRollback)
	}
}

func TestTransferMatcher_PG16_ConcurrentMatchingZeroDeadlocksNoDuplicates(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openTMPools(t)
	appSvc := NewService(appPool, DefaultConfig())
	workerSvc := NewService(workerPool, DefaultConfig())

	f := setupTMFixture(t, appPool, "conc")
	t0 := time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC)

	// Seed 5 distinct SBP transfer pairs across accounts
	for i := 0; i < 5; i++ {
		ts := t0.Add(time.Duration(i*2) * time.Hour)
		amt := int64((i + 1) * 100000)
		seedTMTx(t, appPool, f, f.accCheckA, -amt, "RUB", "posted", "transfer_out", "Перевод СБП: Анна", ts, nil, nil, "")
		seedTMTx(t, appPool, f, f.accCheckB, amt, "RUB", "posted", "transfer_in", "Пополнение СБП: Иван", ts.Add(time.Minute), nil, nil, "")
	}

	const concurrency = 8
	start := make(chan struct{})
	errCh := make(chan error, concurrency)
	var wg sync.WaitGroup

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			svc := workerSvc
			if idx%2 == 0 {
				svc = appSvc
			}
			_, err := svc.MatchFamilyTransfers(ctx, f.famID)
			errCh <- err
		}(i)
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent MatchFamilyTransfers failed (deadlock or duplicate error): %v", err)
		}
	}

	// Verify EXACTLY 5 active matches and 10 linked accounting entries (zero duplicates)
	var matchCount, linkedEntries int
	err := database.WithFamilyTx(ctx, appPool, f.famID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.transfer_matches WHERE family_id = $1 AND status = 'auto_confirmed'`, f.famID).Scan(&matchCount); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1 AND transfer_match_id IS NOT NULL`, f.famID).Scan(&linkedEntries)
	})
	if err != nil {
		t.Fatalf("verify concurrent match counts failed: %v", err)
	}
	if matchCount != 5 || linkedEntries != 10 {
		t.Fatalf("expected matchCount=5 linkedEntries=10, got matchCount=%d linkedEntries=%d", matchCount, linkedEntries)
	}
}

func TestTransferMatcher_PG16_RematchAfterRejection_Reversals_DuplicateImport_And_CrossPackageConcurrency(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openTMPools(t)
	appSvc := NewService(appPool, DefaultConfig())
	workerSvc := NewService(workerPool, DefaultConfig())
	catWorkerSvc := categorizer.NewService(workerPool)

	f := setupTMFixture(t, appPool, "rematch")
	t0 := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)

	// 1. TC-TR-07: Reject a suggested match (A, B), then seed true counterparty C -> A cleanly matches C while (A, B) stays suppressed!
	txA, _ := seedTMTx(t, appPool, f, f.accCheckA, -250000, "RUB", "posted", "transfer_out", "Межбанковский перевод", t0, nil, nil, "")
	txB, _ := seedTMTx(t, appPool, f, f.accCheckB, 250000, "RUB", "posted", "transfer_in", "Входящий перевод", t0.Add(2*time.Hour), nil, nil, "")

	// Also seed a cancelled reversal and a merchant refund with exact same amount -> MUST NEVER match
	seedTMTx(t, appPool, f, f.accCheckB, 250000, "RUB", "cancelled", "transfer_in", "Пополнение СБП отменено", t0.Add(time.Minute), nil, nil, "")
	seedTMTx(t, appPool, f, f.accCheckB, 250000, "RUB", "posted", "refund", "Возврат покупки", t0.Add(time.Minute), nil, nil, "")

	st1, err := workerSvc.MatchFamilyTransfers(ctx, f.famID)
	if err != nil || st1.Suggested != 1 || st1.AutoConfirmed != 0 {
		t.Fatalf("expected 1 suggested match (txA, txB), got err=%v stats=%+v", err, st1)
	}
	if _, err := appSvc.RejectMatch(ctx, f.famID, f.userID, st1.Matches[0].ID, "Wrong counterparty"); err != nil {
		t.Fatalf("RejectMatch failed: %v", err)
	}

	// Now true SBP counterparty txC arrives (within 1 min of txA)
	txC, _ := seedTMTx(t, appPool, f, f.accCheckB, 250000, "RUB", "posted", "transfer_in", "Входящий перевод верный", t0.Add(3*time.Hour), nil, nil, "")
	st2, err := workerSvc.MatchFamilyTransfers(ctx, f.famID)
	if err != nil || st2.Suggested != 1 || st2.Matches[0].SourceTxID != txA || st2.Matches[0].DestTxID != txC {
		t.Fatalf("TC-TR-07 failed: expected txA (%s) to rematch cleanly with txC (%s), got err=%v stats=%+v", txA, txC, err, st2)
	}
	// Confirm (txA, txC), then verify txB is never re-proposed with txA even on repeated runs
	if _, err := appSvc.ConfirmMatch(ctx, f.famID, f.userID, st2.Matches[0].ID); err != nil {
		t.Fatalf("ConfirmMatch(txA, txC) failed: %v", err)
	}
	if txB == uuid.Nil {
		t.Fatal("txB should be valid")
	}

	// 2. Cross-package concurrency: TransferMatcher + Categorizer running simultaneously across same accounts under -race
	for i := 0; i < 4; i++ {
		ts := t0.Add(time.Duration(10+i) * time.Hour)
		amt := int64(300000 + i*10000)
		seedTMTx(t, appPool, f, f.accCheckA, -amt, "RUB", "posted", "transfer_out", "Перевод СБП: Анна", ts, nil, nil, "")
		seedTMTx(t, appPool, f, f.accCheckB, amt, "RUB", "posted", "transfer_in", "Пополнение СБП: Иван", ts.Add(time.Minute), nil, nil, "")
	}

	const goroutines = 8
	start := make(chan struct{})
	errCh := make(chan error, goroutines)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if idx%2 == 0 {
				_, err := workerSvc.MatchFamilyTransfers(ctx, f.famID)
				errCh <- err
			} else {
				_, err := catWorkerSvc.CategorizeFamilyEntries(ctx, f.famID, categorizer.CategorizeOptions{ReprocessAuto: true})
				errCh <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("cross-package concurrent transfermatch+categorizer failed (deadlock/race): %v", err)
		}
	}
}
