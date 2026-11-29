package categorizer

import (
	"context"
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
	"github.com/khaliullov/family-finance/internal/database"
)

var catMigrateOnce sync.Once

func getCatAppConnStr() string {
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

func getCatWorkerConnStr() string {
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

func getCatMigrateURL() string {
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

func ensureCatMigrated(t *testing.T) {
	t.Helper()
	catMigrateOnce.Do(func() {
		dir, err := filepath.Abs("../../migrations")
		if err != nil {
			t.Fatalf("abs migrations dir: %v", err)
		}
		m, err := migrate.New("file://"+dir, getCatMigrateURL())
		if err != nil {
			t.Fatalf("migrate.New failed: %v", err)
		}
		defer m.Close()
		if err := m.Up(); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("migrate.Up failed: %v", err)
		}
	})
}

func openCatPools(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	ensureCatMigrated(t)
	ctx := context.Background()
	appPool, err := pgxpool.New(ctx, getCatAppConnStr())
	if err != nil {
		t.Fatalf("connect appPool: %v", err)
	}
	workerPool, err := pgxpool.New(ctx, getCatWorkerConnStr())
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

type catTenantFixture struct {
	famID  uuid.UUID
	userID uuid.UUID
	accID  uuid.UUID
	cats   map[string]uuid.UUID
}

func setupCatTenant(t *testing.T, appPool *pgxpool.Pool, suffix string) catTenantFixture {
	t.Helper()
	ctx := context.Background()
	famID := uuid.New()
	userID := uuid.New()
	accID := uuid.New()

	err := database.WithFamilyUserTx(ctx, appPool, famID, userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'hash', 'User')`, userID, fmt.Sprintf("cat_%s_%s@test.local", suffix, userID.String()[:8])); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.families (id, name, default_currency) VALUES ($1, $2, 'RUB')`, famID, "CatFam_"+suffix); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, famID, userID); err != nil {
			return err
		}
		if err := database.SeedDefaultCategories(ctx, tx, famID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ($1, $2, $3, 'Main Debit', 'checking', 'RUB')`, accID, famID, userID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("setupCatTenant failed: %v", err)
	}

	cats := make(map[string]uuid.UUID)
	err = database.WithFamilyTx(ctx, appPool, famID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, name FROM public.categories WHERE family_id = $1`, famID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				return err
			}
			cats[name] = id
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("load categories failed: %v", err)
	}

	return catTenantFixture{famID: famID, userID: userID, accID: accID, cats: cats}
}

func seedBankTxAndEntry(
	t *testing.T,
	appPool *pgxpool.Pool,
	f catTenantFixture,
	amountMinor int64,
	currency, opType, merchant, desc string,
	mcc *int,
	extID *string,
	initialCatID *uuid.UUID,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	txID := uuid.New()
	entryID := uuid.New()
	now := time.Now().UTC()

	err := database.WithFamilyUserTx(ctx, appPool, f.famID, f.userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, posted_time,
				merchant_name, raw_description, mcc
			) VALUES (
				$1, $2, $3, $4, $5, 1,
				$6, $7, $6, $7,
				'posted', $8, $9, $9,
				$10, $11, $12
			)
		`, txID, f.famID, f.accID, extID, "fp_"+txID.String()[:16], amountMinor, currency, opType, now, merchant, desc, mcc); err != nil {
			return err
		}
		classif := "expense"
		if amountMinor > 0 {
			classif = "income"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id, category_id,
				amount_minor, currency, classification, payer_user_id, entry_time
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`, entryID, f.famID, txID, f.accID, initialCatID, amountMinor, currency, classif, f.userID, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedBankTxAndEntry failed: %v", err)
	}
	return txID, entryID
}

func TestCategorizerService_PG16_ManualProtectionRulesReprocessAndIsolation(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openCatPools(t)
	appSvc := NewService(appPool)
	workerSvc := NewService(workerPool)

	famA := setupCatTenant(t, appPool, "famA")
	famB := setupCatTenant(t, appPool, "famB")

	ext1 := "ext_cat_1_" + uuid.NewString()[:8]
	ext2 := "ext_cat_2_" + uuid.NewString()[:8]
	ext3 := "ext_cat_3_" + uuid.NewString()[:8]
	extB := "ext_cat_b_" + uuid.NewString()[:8]

	// Entry 1: YANDEX.LAVKA uncategorized (will match keyword, then custom rule, then updated rule)
	_, entry1 := seedBankTxAndEntry(t, appPool, famA, -125000, "RUB", "purchase", "*YANDEX.LAVKA*", "Оплата *YANDEX.LAVKA*", intPtr(5411), &ext1, nil)
	// Entry 2: Pre-assigned manual category at insert time (simulating staged statement user edit -> trigger marks 'manual')
	manualCat := famA.cats["Education"]
	_, entry2 := seedBankTxAndEntry(t, appPool, famA, -125000, "RUB", "purchase", "*YANDEX.LAVKA*", "Оплата *YANDEX.LAVKA*", intPtr(5411), &ext2, &manualCat)
	// Entry 3: Unknown merchant, no MCC -> must stay uncategorized
	_, entry3 := seedBankTxAndEntry(t, appPool, famA, -99000, "RUB", "purchase", "UNKNOWN LLC", "PAYMENT 88421", nil, &ext3, nil)
	// Entry B: Family B identical merchant -> must NEVER be touched by Family A rules
	_, entryB := seedBankTxAndEntry(t, appPool, famB, -125000, "RUB", "purchase", "*YANDEX.LAVKA*", "Оплата *YANDEX.LAVKA*", nil, &extB, nil)

	// 1. Run worker categorization on Family A
	st1, err := workerSvc.CategorizeFamilyEntries(ctx, famA.famID, CategorizeOptions{})
	if err != nil {
		t.Fatalf("worker CategorizeFamilyEntries failed: %v", err)
	}
	if st1.SkippedManual != 1 {
		t.Fatalf("expected 1 skipped manual entry, got %+v", st1)
	}

	// Verify entry1 -> Groceries (mcc_default), entry2 -> Education (manual preserved!), entry3 -> NULL (fallback)
	assertEntryCat := func(pool *pgxpool.Pool, famID, entryID uuid.UUID, wantCat *uuid.UUID, wantSrc string) {
		t.Helper()
		var gotCat *uuid.UUID
		var gotSrc string
		var gotReason *string
		err := database.WithFamilyTx(ctx, pool, famID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT category_id, category_source, categorization_reason FROM public.accounting_entries WHERE id = $1`, entryID).
				Scan(&gotCat, &gotSrc, &gotReason)
		})
		if err != nil {
			t.Fatalf("query entry %s failed: %v", entryID, err)
		}
		if (wantCat == nil) != (gotCat == nil) || (wantCat != nil && *wantCat != *gotCat) {
			t.Fatalf("entry %s category mismatch: got=%v want=%v (src=%s reason=%v)", entryID, gotCat, wantCat, gotSrc, gotReason)
		}
		if gotSrc != wantSrc {
			t.Fatalf("entry %s source mismatch: got=%q want=%q", entryID, gotSrc, wantSrc)
		}
	}

	grocID := famA.cats["Groceries"]
	assertEntryCat(appPool, famA.famID, entry1, &grocID, "mcc_default")
	assertEntryCat(appPool, famA.famID, entry2, &manualCat, "manual")
	assertEntryCat(appPool, famA.famID, entry3, nil, "fallback")
	// Family B entry must remain untouched ('none')
	assertEntryCat(appPool, famB.famID, entryB, nil, "none")

	// 2. Idempotency: repeated run yields 0 updates
	st2, err := workerSvc.CategorizeFamilyEntries(ctx, famA.famID, CategorizeOptions{})
	if err != nil {
		t.Fatalf("repeated CategorizeFamilyEntries failed: %v", err)
	}
	if st2.Updated != 0 {
		t.Fatalf("expected 0 updates on repeated categorization run, got %d", st2.Updated)
	}

	// 3. Create Family A rule with ApplyRetroactively=true redirecting YANDEX.LAVKA -> Dining Out
	diningID := famA.cats["Dining Out"]
	rule, reprocessStats, err := appSvc.CreateRule(ctx, famA.famID, famA.userID, CreateRuleRequest{
		CategoryID:         diningID,
		Priority:           10,
		Scope:              RuleScopeFamily,
		Direction:          RuleDirectionDebit,
		RuleType:           RuleTypeMerchantNameContains,
		MatchValue:         "yandex lavka",
		ApplyRetroactively: true,
	})
	if err != nil {
		t.Fatalf("CreateRule failed: %v", err)
	}
	if reprocessStats == nil || reprocessStats.Updated < 1 || reprocessStats.SkippedManual != 1 {
		t.Fatalf("unexpected retroactive stats: %+v", reprocessStats)
	}
	// entry1 updated to Dining Out ('rule'), entry2 STILL manual Education!
	assertEntryCat(appPool, famA.famID, entry1, &diningID, "rule")
	assertEntryCat(appPool, famA.famID, entry2, &manualCat, "manual")
	// Family B STILL untouched!
	assertEntryCat(appPool, famB.famID, entryB, nil, "none")

	// 4. Cross-tenant rule creation using Family B's category MUST fail
	_, _, err = appSvc.CreateRule(ctx, famA.famID, famA.userID, CreateRuleRequest{
		CategoryID: famB.cats["Groceries"],
		Priority:   5,
		RuleType:   RuleTypeMerchantNameContains,
		MatchValue: "test",
	})
	if err == nil {
		t.Fatalf("expected cross-family category reference in CreateRule to fail")
	}

	// 5. Update rule to Healthcare and reprocess retroactively
	healthID := famA.cats["Healthcare"]
	_, _, err = appSvc.UpdateRule(ctx, famA.famID, famA.userID, rule.ID, UpdateRuleRequest{
		CategoryID:         healthID,
		Priority:           5,
		Scope:              RuleScopeFamily,
		Direction:          RuleDirectionDebit,
		RuleType:           RuleTypeMerchantNameContains,
		MatchValue:         "yandex lavka",
		IsActive:           true,
		ApplyRetroactively: true,
	})
	if err != nil {
		t.Fatalf("UpdateRule failed: %v", err)
	}
	assertEntryCat(appPool, famA.famID, entry1, &healthID, "rule")
	assertEntryCat(appPool, famA.famID, entry2, &manualCat, "manual")

	// 6. User explicitly sets manual category on entry1 -> subsequent worker reprocess preserves it!
	entID := famA.cats["Entertainment & Leisure"]
	if err := appSvc.SetManualCategory(ctx, famA.famID, famA.userID, entry1, entID, "User override"); err != nil {
		t.Fatalf("SetManualCategory failed: %v", err)
	}
	assertEntryCat(appPool, famA.famID, entry1, &entID, "manual")

	if _, err := workerSvc.CategorizeFamilyEntries(ctx, famA.famID, CategorizeOptions{ReprocessAuto: true}); err != nil {
		t.Fatalf("worker reprocess after SetManualCategory failed: %v", err)
	}
	assertEntryCat(appPool, famA.famID, entry1, &entID, "manual")
	assertEntryCat(appPool, famA.famID, entry2, &manualCat, "manual")
}

func TestCategorizerService_PG16_ConcurrentCategorizationZeroDeadlocks(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openCatPools(t)
	appSvc := NewService(appPool)
	workerSvc := NewService(workerPool)

	fam := setupCatTenant(t, appPool, "conc")
	for i := 0; i < 15; i++ {
		ext := fmt.Sprintf("ext_cc_%d_%s", i, uuid.NewString()[:8])
		seedBankTxAndEntry(t, appPool, fam, -10000*int64(i+1), "RUB", "purchase", "*YANDEX.LAVKA*", "Yandex Lavka", intPtr(5411), &ext, nil)
	}

	const workers = 8
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			svc := workerSvc
			if idx%2 == 0 {
				svc = appSvc
			}
			_, err := svc.CategorizeFamilyEntries(ctx, fam.famID, CategorizeOptions{ReprocessAuto: true})
			errCh <- err
		}(i)
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent categorization failed (possible deadlock/race): %v", err)
		}
	}
}
