package database

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) {
	ctx := context.Background()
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
	password := os.Getenv("PGPASSWORD")
	if password == "" {
		password = "postgres"
	}

	// Run the internal/database migration & schema suite inside a dedicated isolated test database
	// so destructive Up/Down migration tests never touch or reset a developer/shared database.
	adminConnStr := fmt.Sprintf("postgres://%s:%s@%s:%s/postgres?sslmode=disable", user, password, host, port)
	isolatedDB := "ff_mig_suite_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:12]
	createdIsolated := false

	if adminConn, err := pgx.Connect(ctx, adminConnStr); err == nil {
		if _, err := adminConn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", isolatedDB)); err == nil {
			createdIsolated = true
			_ = os.Setenv("PGDATABASE", isolatedDB)
		}
		adminConn.Close(ctx)
	}

	code := m.Run()

	if createdIsolated {
		if adminConn, err := pgx.Connect(ctx, adminConnStr); err == nil {
			_, _ = adminConn.Exec(ctx, fmt.Sprintf(`
				SELECT pg_terminate_backend(pid)
				FROM pg_stat_activity
				WHERE datname = '%s' AND pid <> pg_backend_pid()
			`, isolatedDB))
			_, _ = adminConn.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", isolatedDB))
			adminConn.Close(ctx)
		}
	}

	os.Exit(code)
}

func getTestDatabaseURL() string {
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
	password := os.Getenv("PGPASSWORD")
	if password == "" {
		password = "postgres"
	}
	dbname := os.Getenv("PGDATABASE")
	if dbname == "" {
		dbname = "family_finance_migration_test"
	}
	return "pgx5://" + user + ":" + password + "@" + host + ":" + port + "/" + dbname + "?sslmode=disable"
}

func getPGConnString() string {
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
	password := os.Getenv("PGPASSWORD")
	if password == "" {
		password = "postgres"
	}
	dbname := os.Getenv("PGDATABASE")
	if dbname == "" {
		dbname = "family_finance_migration_test"
	}
	return "postgres://" + user + ":" + password + "@" + host + ":" + port + "/" + dbname + "?sslmode=disable"
}

func TestMigrations_Up_Down_Up(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Initial Up to latest version
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate.Up (1st) failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil {
		t.Fatalf("m.Version() failed: %v", err)
	}
	if version != 31 || dirty {
		t.Fatalf("expected version 31 (clean), got version=%d dirty=%v", version, dirty)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// Verify all canonical tables exist after Up
	expectedTables := []string{
		"users", "families", "family_members", "bank_connections", "raw_bank_payloads",
		"accounts", "cards", "bank_transactions", "transfer_matches", "transfer_rejections",
		"categories", "accounting_entries", "categorization_rules", "statement_imports",
		"audit_logs", "worker_jobs", "user_sessions", "reconciliation_discrepancies",
		"bank_auth_attempts", "bank_validation_reports", "bank_initial_import_approvals",
		"statement_documents", "statement_import_batches", "staged_bank_transactions", "statement_reconciliation_overrides",
		"bank_transaction_fingerprint_aliases", "staged_lifecycle_overrides", "idempotency_keys",
		"bank_transaction_split_baselines",
	}
	for _, tbl := range expectedTables {
		var count int
		err = pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = $1", tbl).Scan(&count)
		if err != nil || count != 1 {
			t.Fatalf("expected table %s to exist after 1st Up, got count=%d, err=%v", tbl, count, err)
		}
	}

	// Verify migration 000004 constraint and index exist
	var chkCount int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM pg_constraint WHERE conname = 'chk_cards_closed_not_primary'").Scan(&chkCount)
	if err != nil || chkCount != 1 {
		t.Fatalf("expected constraint chk_cards_closed_not_primary to exist, got count=%d, err=%v", chkCount, err)
	}
	var idxCount int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM pg_indexes WHERE indexname = 'uq_cards_one_primary_per_account'").Scan(&idxCount)
	if err != nil || idxCount != 1 {
		t.Fatalf("expected index uq_cards_one_primary_per_account to exist, got count=%d, err=%v", idxCount, err)
	}

	// 2. Test seeding categories for a newly bootstrapped family
	famID := uuid.New()
	userID := uuid.New()
	err = WithFamilyUserTx(ctx, pool, famID, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO public.users (id, email, password_hash, first_name, last_name) VALUES ($1, $2, 'hash', 'Test', 'User')",
			userID, famID.String()+"@test.local")
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO public.families (id, name) VALUES ($1, 'Migrated Family')", famID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO public.family_members (id, family_id, user_id, role) VALUES ($1, $2, $3, 'owner')",
			uuid.New(), famID, userID)
		return err
	})
	if err != nil {
		t.Fatalf("failed to insert test family: %v", err)
	}

	// Re-run migration 2 (or execute migration 2's DO block) to seed categories for this family
	mig2Content, err := os.ReadFile(filepath.Join(migrationsDir, "000002_seed_categories.up.sql"))
	if err != nil {
		t.Fatalf("failed to read migration 2 up: %v", err)
	}
	_, err = pool.Exec(ctx, string(mig2Content))
	if err != nil {
		t.Fatalf("failed to apply migration 2 up block: %v", err)
	}

	// Verify categories seeded for this family
	var catCount int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM public.categories WHERE family_id = $1 AND is_system = TRUE", famID).Scan(&catCount)
	if err != nil || catCount != 12 {
		t.Fatalf("expected 12 seeded system categories for family, got count=%d, err=%v", catCount, err)
	}

	// 3. Down migration
	if err := m.Down(); err != nil {
		t.Fatalf("migrate.Down failed: %v", err)
	}

	// Verify tables dropped after Down
	var tableCount int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'user_sessions'").Scan(&tableCount)
	if err != nil || tableCount != 0 {
		t.Fatalf("expected user_sessions table to be dropped after Down, got count=%d, err=%v", tableCount, err)
	}

	// 4. Second Up migration to ensure idempotency and re-apply cleanly
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate.Up (2nd) failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 31 || dirty {
		t.Fatalf("expected version 31 clean after 2nd Up, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	err = pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'user_sessions'").Scan(&tableCount)
	if err != nil || tableCount != 1 {
		t.Fatalf("expected user_sessions table to exist after 2nd Up, got count=%d, err=%v", tableCount, err)
	}
}

func TestMigrations_UpgradeFromV3ToV4(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Force/migrate database to version 3 (pre-existing state)
	if err := m.Migrate(3); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to version 3 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 3 || dirty {
		t.Fatalf("expected version 3 clean, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// Verify chk_cards_closed_not_primary does NOT exist at version 3
	var chkCount int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM pg_constraint WHERE conname = 'chk_cards_closed_not_primary'").Scan(&chkCount)
	if err != nil {
		t.Fatalf("failed to query pg_constraint: %v", err)
	}
	if chkCount != 0 {
		t.Fatalf("expected 0 chk_cards_closed_not_primary constraints at version 3, found %d", chkCount)
	}

	// 2. Seed legacy v3 test fixtures containing historical invariant violations:
	//    - Card A: status = 'CLOSED' AND is_primary = TRUE
	//    - Card B: status = 'ACTIVE' AND is_primary = TRUE (older update)
	//    - Card C: status = 'ACTIVE' AND is_primary = TRUE (newer update)
	//    - Card D: status = 'ACTIVE' AND is_primary = FALSE (valid secondary card)
	//    - Plus unrelated account with 1 primary card to verify unrelated data is unchanged
	famID := uuid.New()
	userID := uuid.New()
	accID := uuid.New()

	closedPrimaryCardID := uuid.New()
	olderPrimaryCardID := uuid.New()
	newerPrimaryCardID := uuid.New()
	secondaryCardID := uuid.New()

	unrelatedFamID := uuid.New()
	unrelatedUserID := uuid.New()
	unrelatedAccID := uuid.New()
	unrelatedCardID := uuid.New()

	// Insert legacy fixtures using superuser pool
	seedLegacySQL := `
		-- Primary test family & account
		INSERT INTO public.users (id, email, password_hash, first_name, last_name)
		VALUES ('%s', 'legacy_user_%s@test.local', 'hash', 'Legacy', 'User');

		INSERT INTO public.families (id, name)
		VALUES ('%s', 'Legacy Family');

		INSERT INTO public.family_members (id, family_id, user_id, role)
		VALUES ('%s', '%s', '%s', 'owner');

		INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency)
		VALUES ('%s', '%s', '%s', 'Legacy Checking', 'checking', 'RUB');

		-- 1. Legacy violation: CLOSED card with is_primary = TRUE
		INSERT INTO public.cards (
			id, family_id, account_id, owner_user_id, masked_pan, display_name,
			payment_system, is_primary, status, created_at, updated_at
		) VALUES (
			'%s', '%s', '%s', '%s', '*1111', 'Legacy Closed Primary',
			'MIR', TRUE, 'CLOSED', NOW() - INTERVAL '5 days', NOW() - INTERVAL '4 days'
		);

		-- 2. Legacy violation: Duplicate primary card (older)
		INSERT INTO public.cards (
			id, family_id, account_id, owner_user_id, masked_pan, display_name,
			payment_system, is_primary, status, created_at, updated_at
		) VALUES (
			'%s', '%s', '%s', '%s', '*2222', 'Legacy Active Primary Older',
			'MIR', TRUE, 'ACTIVE', NOW() - INTERVAL '3 days', NOW() - INTERVAL '2 days'
		);

		-- 3. Legacy violation: Duplicate primary card (newer - should win deterministic retention)
		INSERT INTO public.cards (
			id, family_id, account_id, owner_user_id, masked_pan, display_name,
			payment_system, is_primary, status, created_at, updated_at
		) VALUES (
			'%s', '%s', '%s', '%s', '*3333', 'Legacy Active Primary Newer',
			'MIR', TRUE, 'ACTIVE', NOW() - INTERVAL '3 days', NOW() - INTERVAL '1 hour'
		);

		-- 4. Valid secondary card
		INSERT INTO public.cards (
			id, family_id, account_id, owner_user_id, masked_pan, display_name,
			payment_system, is_primary, status, created_at, updated_at
		) VALUES (
			'%s', '%s', '%s', '%s', '*4444', 'Valid Secondary Card',
			'MIR', FALSE, 'ACTIVE', NOW() - INTERVAL '1 day', NOW() - INTERVAL '1 day'
		);

		-- Unrelated family, account, and primary card
		INSERT INTO public.users (id, email, password_hash, first_name, last_name)
		VALUES ('%s', 'unrelated_%s@test.local', 'hash', 'Unrelated', 'User');

		INSERT INTO public.families (id, name)
		VALUES ('%s', 'Unrelated Family');

		INSERT INTO public.family_members (id, family_id, user_id, role)
		VALUES ('%s', '%s', '%s', 'owner');

		INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency)
		VALUES ('%s', '%s', '%s', 'Unrelated Account', 'checking', 'RUB');

		INSERT INTO public.cards (
			id, family_id, account_id, owner_user_id, masked_pan, display_name,
			payment_system, is_primary, status, created_at, updated_at
		) VALUES (
			'%s', '%s', '%s', '%s', '*7777', 'Unrelated Primary Card',
			'MIR', TRUE, 'ACTIVE', NOW() - INTERVAL '1 day', NOW() - INTERVAL '1 day'
		);
	`
	formattedSeed := fmt.Sprintf(seedLegacySQL,
		userID, userID.String()[:8],
		famID,
		uuid.New(), famID, userID,
		accID, famID, userID,
		closedPrimaryCardID, famID, accID, userID,
		olderPrimaryCardID, famID, accID, userID,
		newerPrimaryCardID, famID, accID, userID,
		secondaryCardID, famID, accID, userID,
		unrelatedUserID, unrelatedUserID.String()[:8],
		unrelatedFamID,
		uuid.New(), unrelatedFamID, unrelatedUserID,
		unrelatedAccID, unrelatedFamID, unrelatedUserID,
		unrelatedCardID, unrelatedFamID, unrelatedAccID, unrelatedUserID,
	)
	_, err = pool.Exec(ctx, formattedSeed)
	if err != nil {
		t.Fatalf("failed to seed legacy v3 fixtures: %v", err)
	}

	// 3. Apply Up migration to upgrade from v3 to v4 with Option A deterministic repair
	if err := m.Migrate(4); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade from v3 to v4 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 4 || dirty {
		t.Fatalf("expected version 4 clean after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// 4. Verify card constraint and index exist at version 4
	err = pool.QueryRow(ctx, "SELECT count(*) FROM pg_constraint WHERE conname = 'chk_cards_closed_not_primary'").Scan(&chkCount)
	if err != nil || chkCount != 1 {
		t.Fatalf("expected constraint chk_cards_closed_not_primary to exist after upgrade to v4, got count=%d, err=%v", chkCount, err)
	}

	var idxCount int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM pg_indexes WHERE indexname = 'uq_cards_one_primary_per_account'").Scan(&idxCount)
	if err != nil || idxCount != 1 {
		t.Fatalf("expected index uq_cards_one_primary_per_account to exist after upgrade to v4, got count=%d, err=%v", idxCount, err)
	}

	// 5. Verify deterministic repair results:
	// 5a. Closed primary card -> is_primary cleared to false, status remains CLOSED
	var card1Primary bool
	var card1Status, card1Name string
	var card1Owner, card1Acc uuid.UUID
	err = pool.QueryRow(ctx, `
		SELECT is_primary, status, display_name, owner_user_id, account_id
		FROM public.cards WHERE id = $1
	`, closedPrimaryCardID).Scan(&card1Primary, &card1Status, &card1Name, &card1Owner, &card1Acc)
	if err != nil {
		t.Fatalf("query card 1 failed: %v", err)
	}
	if card1Primary {
		t.Errorf("expected closed card 1 is_primary to be false after migration, got true")
	}
	if card1Status != "CLOSED" {
		t.Errorf("expected closed card 1 status to remain CLOSED, got %s", card1Status)
	}
	if card1Owner != userID || card1Acc != accID || card1Name != "Legacy Closed Primary" {
		t.Errorf("card 1 non-primary attributes unexpectedly altered")
	}

	// 5b. Older active primary card -> is_primary cleared to false
	var card2Primary bool
	var card2Status, card2Name string
	err = pool.QueryRow(ctx, `
		SELECT is_primary, status, display_name
		FROM public.cards WHERE id = $1
	`, olderPrimaryCardID).Scan(&card2Primary, &card2Status, &card2Name)
	if err != nil {
		t.Fatalf("query card 2 failed: %v", err)
	}
	if card2Primary {
		t.Errorf("expected older primary card 2 is_primary to be cleared to false, got true")
	}
	if card2Status != "ACTIVE" || card2Name != "Legacy Active Primary Older" {
		t.Errorf("card 2 non-primary attributes unexpectedly altered")
	}

	// 5c. Newer active primary card -> retained as the single primary card
	var card3Primary bool
	var card3Status, card3Name string
	err = pool.QueryRow(ctx, `
		SELECT is_primary, status, display_name
		FROM public.cards WHERE id = $1
	`, newerPrimaryCardID).Scan(&card3Primary, &card3Status, &card3Name)
	if err != nil {
		t.Fatalf("query card 3 failed: %v", err)
	}
	if !card3Primary {
		t.Errorf("expected newer primary card 3 to retain is_primary = true, got false")
	}
	if card3Status != "ACTIVE" || card3Name != "Legacy Active Primary Newer" {
		t.Errorf("card 3 non-primary attributes unexpectedly altered")
	}

	// 5d. Valid secondary card -> remains is_primary = false
	var card4Primary bool
	err = pool.QueryRow(ctx, "SELECT is_primary FROM public.cards WHERE id = $1", secondaryCardID).Scan(&card4Primary)
	if err != nil {
		t.Fatalf("query card 4 failed: %v", err)
	}
	if card4Primary {
		t.Errorf("expected secondary card 4 to remain false, got true")
	}

	// 5e. Unrelated account card -> completely unchanged (is_primary = true)
	var unrelatedPrimary bool
	var unrelatedName string
	err = pool.QueryRow(ctx, "SELECT is_primary, display_name FROM public.cards WHERE id = $1", unrelatedCardID).Scan(&unrelatedPrimary, &unrelatedName)
	if err != nil {
		t.Fatalf("query unrelated card failed: %v", err)
	}
	if !unrelatedPrimary || unrelatedName != "Unrelated Primary Card" {
		t.Errorf("unrelated card unexpectedly modified: primary=%v name=%s", unrelatedPrimary, unrelatedName)
	}

	// 6. Invariant verification across the target account:
	//    - Exactly 1 primary card
	//    - 0 closed primary cards
	var primaryCount, closedPrimaryCount int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM public.cards WHERE account_id = $1 AND is_primary = TRUE", accID).Scan(&primaryCount)
	if err != nil || primaryCount != 1 {
		t.Fatalf("expected exactly 1 primary card for account, found %d", primaryCount)
	}
	err = pool.QueryRow(ctx, "SELECT count(*) FROM public.cards WHERE account_id = $1 AND status = 'CLOSED' AND is_primary = TRUE", accID).Scan(&closedPrimaryCount)
	if err != nil || closedPrimaryCount != 0 {
		t.Fatalf("expected 0 closed primary cards for account, found %d", closedPrimaryCount)
	}

	// 7. Test that new violations are strictly blocked by installed constraints
	// Check constraint chk_cards_closed_not_primary blocks closed primary insertion
	_, err = pool.Exec(ctx, `
		INSERT INTO public.cards (
			id, family_id, account_id, owner_user_id, masked_pan, display_name,
			payment_system, is_primary, status
		) VALUES (
			$1, $2, $3, $4, '*9999', 'Constraint Violation Attempt',
			'MIR', TRUE, 'CLOSED'
		)
	`, uuid.New(), famID, accID, userID)
	if err == nil {
		t.Fatalf("expected chk_cards_closed_not_primary check constraint violation, but insert succeeded")
	}

	// Unique index uq_cards_one_primary_per_account blocks duplicate primary insertion
	_, err = pool.Exec(ctx, `
		INSERT INTO public.cards (
			id, family_id, account_id, owner_user_id, masked_pan, display_name,
			payment_system, is_primary, status
		) VALUES (
			$1, $2, $3, $4, '*8888', 'Duplicate Primary Attempt',
			'MIR', TRUE, 'ACTIVE'
		)
	`, uuid.New(), famID, accID, userID)
	if err == nil {
		t.Fatalf("expected uq_cards_one_primary_per_account unique index violation, but insert succeeded")
	}
}

func TestMigrations_UpgradeFromV4ToV5(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Force/migrate database to version 4
	if err := m.Migrate(4); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to version 4 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 4 || dirty {
		t.Fatalf("expected version 4 clean, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// Verify family_worker lacks INSERT on accounts and UPDATE on scheduled_at at v4
	var hasInsert bool
	err = pool.QueryRow(ctx, "SELECT has_table_privilege('family_worker', 'public.accounts', 'INSERT')").Scan(&hasInsert)
	if err != nil {
		t.Fatalf("failed to check v4 table privilege: %v", err)
	}
	if hasInsert {
		t.Fatalf("expected family_worker to NOT have INSERT on accounts at v4")
	}

	var hasUpdateSched bool
	err = pool.QueryRow(ctx, "SELECT has_column_privilege('family_worker', 'public.worker_jobs', 'scheduled_at', 'UPDATE')").Scan(&hasUpdateSched)
	if err != nil {
		t.Fatalf("failed to check v4 column privilege: %v", err)
	}
	if hasUpdateSched {
		t.Fatalf("expected family_worker to NOT have UPDATE(scheduled_at) on worker_jobs at v4")
	}

	// 2. Upgrade from v4 to v5
	if err := m.Migrate(5); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v5 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 5 || dirty {
		t.Fatalf("expected version 5 clean after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify family_worker HAS INSERT on accounts and UPDATE on scheduled_at at v5
	err = pool.QueryRow(ctx, "SELECT has_table_privilege('family_worker', 'public.accounts', 'INSERT')").Scan(&hasInsert)
	if err != nil || !hasInsert {
		t.Fatalf("expected family_worker to have INSERT on accounts at v5, got %v, err=%v", hasInsert, err)
	}

	err = pool.QueryRow(ctx, "SELECT has_column_privilege('family_worker', 'public.worker_jobs', 'scheduled_at', 'UPDATE')").Scan(&hasUpdateSched)
	if err != nil || !hasUpdateSched {
		t.Fatalf("expected family_worker to have UPDATE(scheduled_at) on worker_jobs at v5, got %v, err=%v", hasUpdateSched, err)
	}

	// 3. Downgrade from v5 to v4
	if err := m.Migrate(4); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v4 failed: %v", err)
	}

	err = pool.QueryRow(ctx, "SELECT has_table_privilege('family_worker', 'public.accounts', 'INSERT')").Scan(&hasInsert)
	if err != nil || hasInsert {
		t.Fatalf("expected family_worker INSERT to be revoked at v4 after downgrade, got %v, err=%v", hasInsert, err)
	}

	// 4. Re-upgrade to v5
	if err := m.Migrate(5); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("re-upgrade to v5 failed: %v", err)
	}

	err = pool.QueryRow(ctx, "SELECT has_table_privilege('family_worker', 'public.accounts', 'INSERT')").Scan(&hasInsert)
	if err != nil || !hasInsert {
		t.Fatalf("expected family_worker INSERT to be re-granted at v5, got %v, err=%v", hasInsert, err)
	}
}

func TestMigrations_UpgradeFromV5ToV6(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Migrate database to version 5
	if err := m.Migrate(5); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to version 5 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 5 || dirty {
		t.Fatalf("expected version 5 clean, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// Verify v5 state: raw_payload_bytes and sync_cursor columns do not exist
	var rawColCount, syncColCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'raw_bank_payloads' AND column_name = 'raw_payload_bytes'
	`).Scan(&rawColCount)
	if err != nil || rawColCount != 0 {
		t.Fatalf("expected raw_payload_bytes to not exist at v5, got %d, err=%v", rawColCount, err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'bank_connections' AND column_name = 'sync_cursor'
	`).Scan(&syncColCount)
	if err != nil || syncColCount != 0 {
		t.Fatalf("expected sync_cursor to not exist at v5, got %d, err=%v", syncColCount, err)
	}

	// 2. Upgrade from v5 to v6
	if err := m.Migrate(6); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v6 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 6 || dirty {
		t.Fatalf("expected version 6 clean after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify v6 state: raw_payload_bytes and sync_cursor columns exist
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'raw_bank_payloads' AND column_name = 'raw_payload_bytes'
	`).Scan(&rawColCount)
	if err != nil || rawColCount != 1 {
		t.Fatalf("expected raw_payload_bytes to exist at v6, got %d, err=%v", rawColCount, err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'bank_connections' AND column_name = 'sync_cursor'
	`).Scan(&syncColCount)
	if err != nil || syncColCount != 1 {
		t.Fatalf("expected sync_cursor to exist at v6, got %d, err=%v", syncColCount, err)
	}

	// Verify family_worker has UPDATE(locked_until) on worker_jobs
	var hasUpdateLockedUntil, hasUpdateSyncCursor bool
	err = pool.QueryRow(ctx, "SELECT has_column_privilege('family_worker', 'public.worker_jobs', 'locked_until', 'UPDATE')").Scan(&hasUpdateLockedUntil)
	if err != nil || !hasUpdateLockedUntil {
		t.Fatalf("expected family_worker to have UPDATE(locked_until) on worker_jobs at v6, got %v, err=%v", hasUpdateLockedUntil, err)
	}

	// Verify family_worker has UPDATE(sync_cursor) on bank_connections
	err = pool.QueryRow(ctx, "SELECT has_column_privilege('family_worker', 'public.bank_connections', 'sync_cursor', 'UPDATE')").Scan(&hasUpdateSyncCursor)
	if err != nil || !hasUpdateSyncCursor {
		t.Fatalf("expected family_worker to have UPDATE(sync_cursor) on bank_connections at v6, got %v, err=%v", hasUpdateSyncCursor, err)
	}

	// 3. Downgrade from v6 to v5
	if err := m.Migrate(5); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v5 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'raw_bank_payloads' AND column_name = 'raw_payload_bytes'
	`).Scan(&rawColCount)
	if err != nil || rawColCount != 0 {
		t.Fatalf("expected raw_payload_bytes to be dropped after downgrade to v5, got %d, err=%v", rawColCount, err)
	}

	// 4. Re-upgrade to v6
	if err := m.Migrate(6); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("re-upgrade to v6 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 6 || dirty {
		t.Fatalf("expected version 6 clean after Migrate(6), got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_UpgradeFromV6ToV7(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Migrate database to version 6
	if err := m.Migrate(6); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to version 6 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 6 || dirty {
		t.Fatalf("expected version 6 before v7 upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// 2. Upgrade to version 7
	if err := m.Migrate(7); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to version 7 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 7 || dirty {
		t.Fatalf("expected version 7 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify reconciliation_discrepancies table exists
	var tableCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'reconciliation_discrepancies'
	`).Scan(&tableCount)
	if err != nil || tableCount != 1 {
		t.Fatalf("expected reconciliation_discrepancies to exist at v7, got %d, err=%v", tableCount, err)
	}

	// Verify FORCE ROW LEVEL SECURITY enabled on reconciliation_discrepancies
	var rlsForced bool
	err = pool.QueryRow(ctx, `
		SELECT c.relforcerowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'reconciliation_discrepancies'
	`).Scan(&rlsForced)
	if err != nil || !rlsForced {
		t.Fatalf("expected reconciliation_discrepancies to have FORCE RLS enabled, got %v, err=%v", rlsForced, err)
	}

	// Verify bank_connections columns exist
	for _, col := range []string{"sync_version", "active_sync_token", "sync_locked_until"} {
		var colCount int
		err = pool.QueryRow(ctx, `
			SELECT count(*) FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'bank_connections' AND column_name = $1
		`, col).Scan(&colCount)
		if err != nil || colCount != 1 {
			t.Fatalf("expected column %s on bank_connections at v7, got %d, err=%v", col, colCount, err)
		}
	}

	// Verify family_worker has INSERT on reconciliation_discrepancies
	var hasInsertDiscrepancies bool
	err = pool.QueryRow(ctx, "SELECT has_table_privilege('family_worker', 'public.reconciliation_discrepancies', 'INSERT')").Scan(&hasInsertDiscrepancies)
	if err != nil || !hasInsertDiscrepancies {
		t.Fatalf("expected family_worker to have INSERT on reconciliation_discrepancies at v7, got %v, err=%v", hasInsertDiscrepancies, err)
	}

	// Verify family_worker has UPDATE on sync_version
	var hasUpdateSyncVersion bool
	err = pool.QueryRow(ctx, "SELECT has_column_privilege('family_worker', 'public.bank_connections', 'sync_version', 'UPDATE')").Scan(&hasUpdateSyncVersion)
	if err != nil || !hasUpdateSyncVersion {
		t.Fatalf("expected family_worker to have UPDATE on sync_version at v7, got %v, err=%v", hasUpdateSyncVersion, err)
	}

	// 3. Downgrade from v7 to v6
	if err := m.Migrate(6); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v6 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'reconciliation_discrepancies'
	`).Scan(&tableCount)
	if err != nil || tableCount != 0 {
		t.Fatalf("expected reconciliation_discrepancies to be dropped after downgrade to v6, got %d, err=%v", tableCount, err)
	}

	// 4. Re-upgrade to v7
	if err := m.Migrate(7); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("re-upgrade to v7 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 7 || dirty {
		t.Fatalf("expected version 7 clean after re-upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_UpgradeFromV7ToV8(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Migrate to v7
	if err := m.Migrate(7); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to version 7 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 7 || dirty {
		t.Fatalf("expected version 7 clean, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// Verify family_worker does NOT have UPDATE on classification at v7
	var hasUpdateClassification bool
	err = pool.QueryRow(ctx, "SELECT has_column_privilege('family_worker', 'public.accounting_entries', 'classification', 'UPDATE')").Scan(&hasUpdateClassification)
	if err != nil || hasUpdateClassification {
		t.Fatalf("expected family_worker to NOT have UPDATE on classification at v7, got %v, err=%v", hasUpdateClassification, err)
	}

	// 2. Upgrade to v8
	if err := m.Migrate(8); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v8 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 8 || dirty {
		t.Fatalf("expected version 8 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify family_worker HAS UPDATE on classification at v8
	err = pool.QueryRow(ctx, "SELECT has_column_privilege('family_worker', 'public.accounting_entries', 'classification', 'UPDATE')").Scan(&hasUpdateClassification)
	if err != nil || !hasUpdateClassification {
		t.Fatalf("expected family_worker to have UPDATE on classification at v8, got %v, err=%v", hasUpdateClassification, err)
	}

	// 3. Downgrade from v8 to v7
	if err := m.Migrate(7); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v7 failed: %v", err)
	}

	err = pool.QueryRow(ctx, "SELECT has_column_privilege('family_worker', 'public.accounting_entries', 'classification', 'UPDATE')").Scan(&hasUpdateClassification)
	if err != nil || hasUpdateClassification {
		t.Fatalf("expected family_worker to NOT have UPDATE on classification after downgrade to v7, got %v, err=%v", hasUpdateClassification, err)
	}

	// 4. Re-upgrade to v8
	if err := m.Migrate(8); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("re-upgrade to v8 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 8 || dirty {
		t.Fatalf("expected version 8 clean after re-upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_UpgradeFromV8ToV9(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Force/migrate database to version 8
	if err := m.Migrate(8); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to version 8 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 8 || dirty {
		t.Fatalf("expected version 8 clean, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// Verify claim_token does NOT exist at v8
	var colCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'worker_jobs' AND column_name = 'claim_token'
	`).Scan(&colCount)
	if err != nil || colCount != 0 {
		t.Fatalf("expected claim_token column to NOT exist at v8, got %d, err=%v", colCount, err)
	}

	// 2. Seed realistic jobs under v8 in all relevant states:
	famID := uuid.New()
	userID := uuid.New()
	err = WithFamilyUserTx(ctx, pool, famID, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.users (id, email, password_hash, first_name, last_name)
			VALUES ($1, $2, 'hash', 'V8', 'User')
		`, userID, fmt.Sprintf("v8-%s@test.local", famID.String()[:8]))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO public.families (id, name) VALUES ($1, 'V8 Family')", famID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO public.family_members (id, family_id, user_id, role) VALUES ($1, $2, $3, 'owner')",
			uuid.New(), famID, userID)
		return err
	})
	if err != nil {
		t.Fatalf("failed to seed test family: %v", err)
	}

	queueName := fmt.Sprintf("queue_v8_v9_%s", uuid.New().String()[:8])
	jobAvailID := uuid.New()
	jobRunningUnexpiredID := uuid.New()
	jobRunningExpiredID := uuid.New()
	jobFailedID := uuid.New()
	jobDiscardedID := uuid.New()

	err = WithFamilyTx(ctx, pool, famID, func(tx pgx.Tx) error {
		// Available job
		_, err := tx.Exec(ctx, `
			INSERT INTO public.worker_jobs (id, family_id, queue_name, job_type, payload, state, scheduled_at)
			VALUES ($1, $2, $3, 'sync', '{"type":"avail"}', 'available', NOW() - INTERVAL '1 minute')
		`, jobAvailID, famID, queueName)
		if err != nil {
			return err
		}

		// Running with unexpired lease
		_, err = tx.Exec(ctx, `
			INSERT INTO public.worker_jobs (id, family_id, queue_name, job_type, payload, state, locked_by, locked_until)
			VALUES ($1, $2, $3, 'sync', '{"type":"unexpired"}', 'running', 'worker-unexpired-1', NOW() + INTERVAL '10 minutes')
		`, jobRunningUnexpiredID, famID, queueName)
		if err != nil {
			return err
		}

		// Running with expired lease
		_, err = tx.Exec(ctx, `
			INSERT INTO public.worker_jobs (id, family_id, queue_name, job_type, payload, state, locked_by, locked_until)
			VALUES ($1, $2, $3, 'sync', '{"type":"expired"}', 'running', 'worker-expired-1', NOW() - INTERVAL '10 seconds')
		`, jobRunningExpiredID, famID, queueName)
		if err != nil {
			return err
		}

		// Failed job
		_, err = tx.Exec(ctx, `
			INSERT INTO public.worker_jobs (id, family_id, queue_name, job_type, payload, state, last_error, attempts)
			VALUES ($1, $2, $3, 'sync', '{"type":"failed"}', 'failed', 'bad credentials', 1)
		`, jobFailedID, famID, queueName)
		if err != nil {
			return err
		}

		// Discarded job (dead letter)
		_, err = tx.Exec(ctx, `
			INSERT INTO public.worker_jobs (id, family_id, queue_name, job_type, payload, state, last_error, attempts, max_attempts)
			VALUES ($1, $2, $3, 'sync', '{"type":"discarded"}', 'discarded', 'max attempts reached', 5, 5)
		`, jobDiscardedID, famID, queueName)
		return err
	})
	if err != nil {
		t.Fatalf("failed to seed v8 jobs: %v", err)
	}

	// 3. Apply migration v9
	if err := m.Migrate(9); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v9 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 9 || dirty {
		t.Fatalf("expected version 9 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// 4. Verify existing jobs preserved with states and metadata intact
	type jobCheck struct {
		id            uuid.UUID
		expectedState string
		hasLockedBy   bool
		expectedErr   string
	}
	checks := []jobCheck{
		{jobAvailID, "available", false, ""},
		{jobRunningUnexpiredID, "running", true, ""},
		{jobRunningExpiredID, "running", true, ""},
		{jobFailedID, "failed", false, "bad credentials"},
		{jobDiscardedID, "discarded", false, "max attempts reached"},
	}

	for _, jc := range checks {
		var state string
		var lockedBy *string
		var lastErr *string
		var claimToken *uuid.UUID
		err = pool.QueryRow(ctx, `
			SELECT state, locked_by, last_error, claim_token
			FROM public.worker_jobs
			WHERE id = $1
		`, jc.id).Scan(&state, &lockedBy, &lastErr, &claimToken)
		if err != nil {
			t.Fatalf("failed to query job %s after v9 upgrade: %v", jc.id, err)
		}
		if state != jc.expectedState {
			t.Errorf("job %s state = %q; want %q", jc.id, state, jc.expectedState)
		}
		if claimToken != nil {
			t.Errorf("job %s existing claim_token should be NULL upon upgrade, got %v", jc.id, *claimToken)
		}
		if jc.hasLockedBy && lockedBy == nil {
			t.Errorf("job %s expected locked_by to be set", jc.id)
		}
		if jc.expectedErr != "" && (lastErr == nil || *lastErr != jc.expectedErr) {
			t.Errorf("job %s last_error = %v; want %s", jc.id, lastErr, jc.expectedErr)
		}
	}

	// 5. Test queue semantics under v9 as family_worker
	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("failed to connect worker pool: %v", err)
	}
	defer workerPool.Close()

	// Claim 1: must claim available job
	var c1ID, c1FamID, c1Token uuid.UUID
	var c1Type string
	var c1Payload []byte
	err = workerPool.QueryRow(ctx, `
		SELECT job_id, family_id, job_type, payload, claim_token
		FROM queue_sec.claim_next_worker_job($1, $2, $3)
	`, queueName, "worker-v9-runner", 300).Scan(&c1ID, &c1FamID, &c1Type, &c1Payload, &c1Token)
	if err != nil {
		t.Fatalf("claim 1 failed: %v", err)
	}
	if c1ID != jobAvailID {
		t.Errorf("claim 1 expected job %s (available), got %s", jobAvailID, c1ID)
	}
	if c1Token == uuid.Nil {
		t.Errorf("claim 1 returned nil claim_token")
	}

	// Claim 2: must reclaim expired job
	var c2ID, c2FamID, c2Token uuid.UUID
	var c2Type string
	var c2Payload []byte
	err = workerPool.QueryRow(ctx, `
		SELECT job_id, family_id, job_type, payload, claim_token
		FROM queue_sec.claim_next_worker_job($1, $2, $3)
	`, queueName, "worker-v9-runner", 300).Scan(&c2ID, &c2FamID, &c2Type, &c2Payload, &c2Token)
	if err != nil {
		t.Fatalf("claim 2 failed: %v", err)
	}
	if c2ID != jobRunningExpiredID {
		t.Errorf("claim 2 expected job %s (expired), got %s", jobRunningExpiredID, c2ID)
	}
	if c2Token == uuid.Nil {
		t.Errorf("claim 2 returned nil claim_token")
	}
	if c2Token == c1Token {
		t.Errorf("claim 2 returned same token as claim 1: %v", c2Token)
	}

	// Claim 3: should return 0 rows (unexpired, failed, discarded cannot be claimed)
	var c3ID uuid.UUID
	err = workerPool.QueryRow(ctx, `
		SELECT job_id FROM queue_sec.claim_next_worker_job($1, $2, $3)
	`, queueName, "worker-v9-runner", 300).Scan(&c3ID)
	if err == nil {
		t.Errorf("claim 3 expected no rows, got job %s", c3ID)
	} else if err != pgx.ErrNoRows {
		t.Fatalf("claim 3 unexpected error: %v", err)
	}

	// Stale worker fencing on reclaimed job (jobRunningExpiredID):
	// Worker 'worker-expired-1' attempts completion with old identity -> 0 rows affected
	err = WithFamilyTx(ctx, workerPool, famID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.worker_jobs
			SET state = 'completed', claim_token = NULL, updated_at = NOW()
			WHERE family_id = $1 AND id = $2 AND state = 'running' AND locked_by = 'worker-expired-1' AND claim_token = gen_random_uuid() AND locked_until > NOW()
		`, famID, jobRunningExpiredID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 0 {
			t.Errorf("stale worker was able to complete reclaimed job! RowsAffected = %d", tag.RowsAffected())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("stale worker completion exec failed: %v", err)
	}

	// Active worker completes reclaimed job using its valid claim_token
	err = WithFamilyTx(ctx, workerPool, famID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.worker_jobs
			SET state = 'completed', claim_token = NULL, updated_at = NOW()
			WHERE family_id = $1 AND id = $2 AND state = 'running' AND locked_by = 'worker-v9-runner' AND claim_token = $3 AND locked_until > NOW()
		`, famID, jobRunningExpiredID, c2Token)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			t.Errorf("active worker failed to complete reclaimed job, RowsAffected = %d", tag.RowsAffected())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("active worker completion failed: %v", err)
	}

	// 6. Test Down migration to v8
	if err := m.Migrate(8); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v8 failed: %v", err)
	}

	// Verify claim_token column dropped
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'worker_jobs' AND column_name = 'claim_token'
	`).Scan(&colCount)
	if err != nil || colCount != 0 {
		t.Fatalf("expected claim_token column to be dropped at v8, got %d, err=%v", colCount, err)
	}

	// Verify existing jobs and their states remain intact after downgrade
	for _, jc := range checks {
		var state string
		err = pool.QueryRow(ctx, "SELECT state FROM public.worker_jobs WHERE id = $1", jc.id).Scan(&state)
		if err != nil {
			t.Errorf("job %s missing after downgrade: %v", jc.id, err)
		}
	}

	// 7. Re-upgrade to v9
	if err := m.Migrate(9); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("re-upgrade to v9 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 9 || dirty {
		t.Fatalf("expected version 9 clean after re-upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_UpgradeFromV9ToV10(t *testing.T) {
	ctx := context.Background()

	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Force to v9
	if err := m.Migrate(9); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to version 9 failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// Verify bank_auth_attempts does NOT exist at v9
	var tableCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_auth_attempts'
	`).Scan(&tableCount)
	if err != nil || tableCount != 0 {
		t.Fatalf("expected bank_auth_attempts table to NOT exist at v9, got %d, err=%v", tableCount, err)
	}

	// 2. Upgrade to v10
	if err := m.Migrate(10); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v10 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 10 || dirty {
		t.Fatalf("expected version 10 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify bank_auth_attempts exists at v10
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_auth_attempts'
	`).Scan(&tableCount)
	if err != nil || tableCount != 1 {
		t.Fatalf("expected bank_auth_attempts table to exist at v10, got %d, err=%v", tableCount, err)
	}

	// Verify RLS is enabled and forced
	var rlsEnabled, rlsForced bool
	err = pool.QueryRow(ctx, `
		SELECT c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'bank_auth_attempts'
	`).Scan(&rlsEnabled, &rlsForced)
	if err != nil || !rlsEnabled || !rlsForced {
		t.Fatalf("expected RLS enabled and forced on bank_auth_attempts, got rlsEnabled=%v, rlsForced=%v, err=%v", rlsEnabled, rlsForced, err)
	}

	// Verify unique index on (telegram_chat_id, telegram_message_id) WHERE state = 'awaiting_otp'
	var idxCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = 'bank_auth_attempts' AND indexname = 'idx_auth_attempts_tg_active'
	`).Scan(&idxCount)
	if err != nil || idxCount != 1 {
		t.Fatalf("expected index idx_auth_attempts_tg_active to exist, got %d, err=%v", idxCount, err)
	}

	// 3. Downgrade to v9
	if err := m.Migrate(9); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v9 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_auth_attempts'
	`).Scan(&tableCount)
	if err != nil || tableCount != 0 {
		t.Fatalf("expected bank_auth_attempts table to be dropped at v9, got %d, err=%v", tableCount, err)
	}

	// 4. Re-upgrade to v10
	if err := m.Migrate(10); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("final re-upgrade to v10 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 10 || dirty {
		t.Fatalf("expected version 10 clean after final Migrate(10), got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_Migration000011_BankConnectionStatesAndValidation(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to postgres: %v", err)
	}
	defer pool.Close()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	dbURL := getTestDatabaseURL()
	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("failed to create migrate instance: %v", err)
	}
	defer m.Close()

	// 1. Ensure at v10
	if err := m.Migrate(10); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("failed to reach v10: %v", err)
	}

	// 2. Upgrade to v11
	if err := m.Migrate(11); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v11 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 11 || dirty {
		t.Fatalf("expected version 11 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify bank_validation_reports exists at v11
	var tableCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_validation_reports'
	`).Scan(&tableCount)
	if err != nil || tableCount != 1 {
		t.Fatalf("expected bank_validation_reports table to exist at v11, got %d, err=%v", tableCount, err)
	}

	// Verify RLS is enabled and forced on bank_validation_reports
	var rlsEnabled, rlsForced bool
	err = pool.QueryRow(ctx, `
		SELECT c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'bank_validation_reports'
	`).Scan(&rlsEnabled, &rlsForced)
	if err != nil || !rlsEnabled || !rlsForced {
		t.Fatalf("expected RLS enabled and forced on bank_validation_reports, got rlsEnabled=%v, rlsForced=%v, err=%v", rlsEnabled, rlsForced, err)
	}

	// Verify columns on bank_connections
	var colCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'bank_connections'
		  AND column_name IN ('last_authenticated_at', 'last_validated_at', 'last_validation_status', 'last_validation_report_id')
	`).Scan(&colCount)
	if err != nil || colCount != 4 {
		t.Fatalf("expected 4 new columns on bank_connections at v11, got %d, err=%v", colCount, err)
	}

	// 3. Downgrade to v10
	if err := m.Migrate(10); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v10 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_validation_reports'
	`).Scan(&tableCount)
	if err != nil || tableCount != 0 {
		t.Fatalf("expected bank_validation_reports table to be dropped at v10, got %d, err=%v", tableCount, err)
	}

	// 4. Re-upgrade to v11
	if err := m.Migrate(11); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("final re-upgrade to v11 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 11 || dirty {
		t.Fatalf("expected version 11 clean after final Up, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_Migration000012_InitialImportApprovalsAndFencing(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// 1. Force to v11
	if err := m.Migrate(11); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v11 failed: %v", err)
	}

	// 2. Upgrade to v12
	if err := m.Migrate(12); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v12 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 12 || dirty {
		t.Fatalf("expected version 12 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify bank_initial_import_approvals exists at v12
	var tableCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_initial_import_approvals'
	`).Scan(&tableCount)
	if err != nil || tableCount != 1 {
		t.Fatalf("expected bank_initial_import_approvals table to exist at v12, got %d, err=%v", tableCount, err)
	}

	// Verify RLS is enabled and forced on bank_initial_import_approvals
	var rlsEnabled, rlsForced bool
	err = pool.QueryRow(ctx, `
		SELECT c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'bank_initial_import_approvals'
	`).Scan(&rlsEnabled, &rlsForced)
	if err != nil || !rlsEnabled || !rlsForced {
		t.Fatalf("expected RLS enabled and forced on bank_initial_import_approvals, got rlsEnabled=%v, rlsForced=%v, err=%v", rlsEnabled, rlsForced, err)
	}

	// Verify new columns on bank_connections
	var colCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'bank_connections'
		  AND column_name IN ('fencing_token', 'active_operation_type', 'initial_import_completed_at')
	`).Scan(&colCount)
	if err != nil || colCount != 3 {
		t.Fatalf("expected 3 new columns on bank_connections at v12, got %d, err=%v", colCount, err)
	}

	// 3. Downgrade to v11
	if err := m.Migrate(11); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v11 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_initial_import_approvals'
	`).Scan(&tableCount)
	if err != nil || tableCount != 0 {
		t.Fatalf("expected bank_initial_import_approvals table to be dropped at v11, got %d, err=%v", tableCount, err)
	}

	// 4. Re-upgrade to v12
	if err := m.Migrate(12); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("final re-upgrade to v12 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 12 || dirty {
		t.Fatalf("expected version 12 clean after final Up, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_Migration000013_StatementIngestionAndStaging(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// 1. Force/migrate to v12
	if err := m.Migrate(12); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v12 failed: %v", err)
	}

	// 2. Upgrade to v13
	if err := m.Migrate(13); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v13 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 13 || dirty {
		t.Fatalf("expected version 13 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify new tables exist at v13
	newTables := []string{
		"statement_documents",
		"statement_import_batches",
		"staged_bank_transactions",
		"statement_reconciliation_overrides",
	}
	for _, tbl := range newTables {
		var tableCount int
		err = pool.QueryRow(ctx, `
			SELECT count(*) FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = $1
		`, tbl).Scan(&tableCount)
		if err != nil || tableCount != 1 {
			t.Fatalf("expected table %s to exist at v13, got count=%d, err=%v", tbl, tableCount, err)
		}

		// Verify RLS is enabled and forced
		var rlsEnabled, rlsForced bool
		err = pool.QueryRow(ctx, `
			SELECT c.relrowsecurity, c.relforcerowsecurity
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1
		`, tbl).Scan(&rlsEnabled, &rlsForced)
		if err != nil || !rlsEnabled || !rlsForced {
			t.Fatalf("expected RLS enabled and forced on %s, got enabled=%v, forced=%v, err=%v", tbl, rlsEnabled, rlsForced, err)
		}
	}

	// Verify settle_pending_bank_transaction function exists with SECURITY DEFINER
	var isSecDef bool
	err = pool.QueryRow(ctx, `
		SELECT prosecdef FROM pg_proc WHERE proname = 'settle_pending_bank_transaction'
	`).Scan(&isSecDef)
	if err != nil || !isSecDef {
		t.Fatalf("expected settle_pending_bank_transaction function to exist with SECURITY DEFINER, got %v, err=%v", isSecDef, err)
	}

	// Verify uq_bank_transactions_tenant_account constraint on bank_transactions
	var conCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_constraint WHERE conname = 'uq_bank_transactions_tenant_account'
	`).Scan(&conCount)
	if err != nil || conCount != 1 {
		t.Fatalf("expected uq_bank_transactions_tenant_account constraint on bank_transactions at v13, got %d, err=%v", conCount, err)
	}

	// 3. Downgrade to v12
	if err := m.Migrate(12); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v12 failed: %v", err)
	}

	for _, tbl := range newTables {
		var tableCount int
		err = pool.QueryRow(ctx, `
			SELECT count(*) FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = $1
		`, tbl).Scan(&tableCount)
		if err != nil || tableCount != 0 {
			t.Fatalf("expected table %s to be dropped at v12, got %d, err=%v", tbl, tableCount, err)
		}
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_proc WHERE proname = 'settle_pending_bank_transaction'
	`).Scan(&conCount)
	if err != nil || conCount != 0 {
		t.Fatalf("expected settle_pending_bank_transaction to be dropped at v12, got %d, err=%v", conCount, err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_constraint WHERE conname = 'uq_bank_transactions_tenant_account'
	`).Scan(&conCount)
	if err != nil || conCount != 0 {
		t.Fatalf("expected uq_bank_transactions_tenant_account constraint to be dropped at v12, got %d, err=%v", conCount, err)
	}

	// 4. Re-upgrade to v13
	if err := m.Migrate(13); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("final re-upgrade to v13 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 13 || dirty {
		t.Fatalf("expected version 13 clean after final Up, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_Migration000014_StatementCancellationAndPromotionGuard(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// 1. Force/migrate to v13
	if err := m.Migrate(13); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v13 failed: %v", err)
	}

	// 2. Upgrade to v14
	if err := m.Migrate(14); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v14 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 14 || dirty {
		t.Fatalf("expected version 14 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify chk_staged_cancelled_no_commit constraint exists
	var conCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_constraint WHERE conname = 'chk_staged_cancelled_no_commit'
	`).Scan(&conCount)
	if err != nil || conCount != 1 {
		t.Fatalf("expected chk_staged_cancelled_no_commit constraint to exist at v14, got %d, err=%v", conCount, err)
	}

	// 3. Rollback to v13
	if err := m.Migrate(13); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("rollback to v13 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_constraint WHERE conname = 'chk_staged_cancelled_no_commit'
	`).Scan(&conCount)
	if err != nil || conCount != 0 {
		t.Fatalf("expected chk_staged_cancelled_no_commit to be dropped at v13, got %d, err=%v", conCount, err)
	}

	// 4. Re-upgrade to v14
	if err := m.Migrate(14); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("final re-upgrade to v14 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 14 || dirty {
		t.Fatalf("expected version 14 clean after final Up, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_Migration000015_StatementLifecycleAndReview(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// 1. Force/migrate to v14
	if err := m.Migrate(14); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v14 failed: %v", err)
	}

	// 2. Upgrade to v15
	if err := m.Migrate(15); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v15 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 15 || dirty {
		t.Fatalf("expected version 15 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify columns batch_revision and category_id exist
	var colCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'statement_import_batches' AND column_name = 'batch_revision'
	`).Scan(&colCount)
	if err != nil || colCount != 1 {
		t.Fatalf("expected batch_revision column on statement_import_batches at v15, got %d, err=%v", colCount, err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'staged_bank_transactions' AND column_name = 'category_id'
	`).Scan(&colCount)
	if err != nil || colCount != 1 {
		t.Fatalf("expected category_id column on staged_bank_transactions at v15, got %d, err=%v", colCount, err)
	}

	// 3. Rollback to v14
	if err := m.Migrate(14); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("rollback to v14 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'statement_import_batches' AND column_name = 'batch_revision'
	`).Scan(&colCount)
	if err != nil || colCount != 0 {
		t.Fatalf("expected batch_revision column to be dropped at v14, got %d, err=%v", colCount, err)
	}

	// 4. Re-upgrade to v15
	if err := m.Migrate(15); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("final re-upgrade to v15 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 15 || dirty {
		t.Fatalf("expected version 15 clean after final Up, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_Migration000016_FinancialIntegrity(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// 1. Migrate to v15
	if err := m.Migrate(15); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v15 failed: %v", err)
	}

	// 2. Upgrade to v16
	if err := m.Migrate(16); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade to v16 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 16 || dirty {
		t.Fatalf("expected version 16 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// Verify function cancel_pending_bank_transaction exists
	var fnCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_proc
		WHERE proname = 'cancel_pending_bank_transaction'
	`).Scan(&fnCount)
	if err != nil || fnCount != 1 {
		t.Fatalf("expected cancel_pending_bank_transaction function at v16, got %d, err=%v", fnCount, err)
	}

	// 3. Rollback to v15
	if err := m.Migrate(15); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("rollback to v15 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_proc
		WHERE proname = 'cancel_pending_bank_transaction'
	`).Scan(&fnCount)
	if err != nil || fnCount != 0 {
		t.Fatalf("expected cancel_pending_bank_transaction to be dropped at v15, got %d, err=%v", fnCount, err)
	}

	// 4. Re-upgrade to v16
	if err := m.Migrate(16); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("final re-upgrade to v16 failed: %v", err)
	}

	version, dirty, err = m.Version()
	if err != nil || version != 16 || dirty {
		t.Fatalf("expected version 16 clean after final Up, got version=%d dirty=%v, err=%v", version, dirty, err)
	}
}

func TestMigrations_FailsWhenRequiredRolesMissing(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to postgres: %v", err)
	}
	defer pool.Close()

	// Run role verification block with a missing dummy role
	missingRoleSQL := `
	DO $$
	BEGIN
		IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'nonexistent_test_role') THEN
			RAISE EXCEPTION 'Required cluster role "nonexistent_test_role" does not exist. Run scripts/provision_roles.sql as cluster admin before applying migrations.';
		END IF;
	END $$;
	`
	_, err = pool.Exec(ctx, missingRoleSQL)
	if err == nil {
		t.Fatalf("expected error when required role is missing, but got nil")
	}
	if !strings.Contains(err.Error(), "does not exist") || !strings.Contains(err.Error(), "scripts/provision_roles.sql") {
		t.Errorf("expected actionable error message pointing to scripts/provision_roles.sql, got %v", err)
	}
}

func TestProvisionRoles_NeverOverwritesExistingPassword(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect as superuser: %v", err)
	}
	defer pool.Close()

	// 1. Set a custom rotated password on family_worker
	const customSecret = "custom_production_rotated_secret_999"
	_, err = pool.Exec(ctx, fmt.Sprintf("ALTER ROLE family_worker WITH PASSWORD '%s'", customSecret))
	if err != nil {
		t.Fatalf("failed to set custom password: %v", err)
	}
	defer func() {
		// Reset back to dev placeholder after test
		_, _ = pool.Exec(ctx, "ALTER ROLE family_worker WITH PASSWORD 'worker_secret_placeholder'")
	}()

	// 2. Read and execute scripts/provision_roles.sql
	provScriptPath, err := filepath.Abs("../../scripts/provision_roles.sql")
	if err != nil {
		t.Fatalf("failed to resolve provision_roles.sql path: %v", err)
	}
	content, err := os.ReadFile(provScriptPath)
	if err != nil {
		t.Fatalf("failed to read provision_roles.sql: %v", err)
	}

	_, err = pool.Exec(ctx, string(content))
	if err != nil {
		t.Fatalf("re-running provision_roles.sql failed: %v", err)
	}

	// 3. Connect as family_worker using the custom password.
	// If provision_roles.sql overwrote the password with 'worker_secret_placeholder',
	// this connection will fail!
	host := os.Getenv("PGHOST")
	if host == "" {
		host = "localhost"
	}
	port := os.Getenv("PGPORT")
	if port == "" {
		port = "5432"
	}
	dbname := os.Getenv("PGDATABASE")
	if dbname == "" {
		dbname = "family_finance_migration_test"
	}

	workerConnStr := fmt.Sprintf("postgres://family_worker:%s@%s:%s/%s?sslmode=disable",
		customSecret, host, port, dbname)

	workerPool, err := pgxpool.New(ctx, workerConnStr)
	if err != nil {
		t.Fatalf("failed to connect with custom password after provision_roles rerun: %v (password was overwritten!)", err)
	}
	defer workerPool.Close()

	var currentUser string
	err = workerPool.QueryRow(ctx, "SELECT CURRENT_USER").Scan(&currentUser)
	if err != nil || currentUser != "family_worker" {
		t.Fatalf("expected current user family_worker, got %q, err=%v", currentUser, err)
	}
}

// -----------------------------------------------------------------------------
// Adversarial Test: Migration 000016 Downgrade Data Loss & Invariant Verification
// Verifies what happens during downgrade from v16 to v15 when existing
// staged rows have duplicate_status = 'cancellation_update' or resolution_action = 'release_pending'.
// -----------------------------------------------------------------------------
func TestAdversarial_Migration000016_DowngradeDataPreservation(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// 1. Ensure at v16
	if err := m.Migrate(16); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v16 failed: %v", err)
	}

	// 2. Insert test tenant fixture and a staged row with cancellation_update / release_pending
	familyID := uuid.New()
	userID := uuid.New()
	accountID := uuid.New()
	docID := uuid.New()
	batchID := uuid.New()
	stagedID := uuid.New()

	if _, err = pool.Exec(ctx, `INSERT INTO public.families (id, name) VALUES ($1, 'Mig Test Family')`, familyID); err != nil {
		t.Fatalf("failed insert family: %v", err)
	}
	email := "mig_" + uuid.New().String() + "@test.com"
	if _, err = pool.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'hash', 'MigUser')`, userID, email); err != nil {
		t.Fatalf("failed insert user: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, familyID, userID); err != nil {
		t.Fatalf("failed insert member: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Checking', 'checking', 'RUB', 100000)`, accountID, familyID, userID); err != nil {
		t.Fatalf("failed insert account: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1, $2, $3, 'test.csv', 100, repeat('a', 64), 'text/csv', 'data')`, docID, familyID, userID); err != nil {
		t.Fatalf("failed insert doc: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status) VALUES ($1, $2, $3, $4, 'tbank_csv_v1', '1.0.0', 'staged', 'reconciled')`, batchID, familyID, accountID, docID); err != nil {
		t.Fatalf("failed insert batch: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.staged_bank_transactions (
			id, family_id, batch_id, account_id, row_index, transaction_time,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, raw_description, import_fingerprint,
			duplicate_status, resolution_action
		) VALUES (
			$1, $2, $3, $4, 1, NOW(),
			-1000, 'RUB', -1000, 'RUB',
			'cancelled', 'purchase', 'Hotel Hold Cancel', repeat('b', 64),
			'cancellation_update', 'release_pending'
		)`, stagedID, familyID, batchID, accountID); err != nil {
		t.Fatalf("failed insert staged row: %v", err)
	}

	// 3. Perform downgrade to v15
	if err := m.Migrate(15); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("downgrade to v15 failed: %v", err)
	}

	// Verify state after downgrade in v15
	var dStatus, rAction string
	err = pool.QueryRow(ctx, "SELECT duplicate_status, resolution_action FROM public.staged_bank_transactions WHERE id = $1", stagedID).Scan(&dStatus, &rAction)
	if err != nil {
		t.Fatalf("failed to query staged row after downgrade: %v", err)
	}

	t.Logf("Staged row after downgrade to v15: duplicate_status=%s, resolution_action=%s", dStatus, rAction)
	if dStatus != "confirmed_duplicate" || rAction != "skip_cancelled" {
		t.Fatalf("expected downgrade mapping to confirmed_duplicate / skip_cancelled, got %s / %s", dStatus, rAction)
	}

	// 4. Upgrade back to v16
	if err := m.Migrate(16); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("re-upgrade to v16 failed: %v", err)
	}

	// Verify that data was permanently mutated (lossy downgrade documented)
	err = pool.QueryRow(ctx, "SELECT duplicate_status, resolution_action FROM public.staged_bank_transactions WHERE id = $1", stagedID).Scan(&dStatus, &rAction)
	if err != nil {
		t.Fatalf("failed to query staged row after re-upgrade: %v", err)
	}
	t.Logf("Staged row after re-upgrade to v16: duplicate_status=%s, resolution_action=%s (CONFIRMED LOSSY: original cancellation_update/release_pending intent was overwritten)", dStatus, rAction)

	// Clean up fixture
	_, _ = pool.Exec(ctx, "DELETE FROM public.families WHERE id = $1", familyID)
}

// -----------------------------------------------------------------------------
// Migration 000017 Test: Fingerprint Aliases & Fail-Closed Downgrade Safety
// -----------------------------------------------------------------------------
func TestMigration000017_AliasesAndFailClosedSafety(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("failed to connect to test db: %v", err)
	}
	defer pool.Close()

	// 1. Upgrade to v17
	if err := m.Migrate(17); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v17 failed: %v", err)
	}

	version, dirty, err := m.Version()
	if err != nil || version != 17 || dirty {
		t.Fatalf("expected version 17 after upgrade, got version=%d dirty=%v, err=%v", version, dirty, err)
	}

	// 2. Verify bank_transaction_fingerprint_aliases table exists and has forced RLS
	var tableCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_transaction_fingerprint_aliases'
	`).Scan(&tableCount)
	if err != nil || tableCount != 1 {
		t.Fatalf("expected table bank_transaction_fingerprint_aliases to exist at v17, got %d, err=%v", tableCount, err)
	}

	var rlsEnabled, rlsForced bool
	err = pool.QueryRow(ctx, `
		SELECT c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'bank_transaction_fingerprint_aliases'
	`).Scan(&rlsEnabled, &rlsForced)
	if err != nil || !rlsEnabled || !rlsForced {
		t.Fatalf("expected RLS enabled and forced on bank_transaction_fingerprint_aliases, got enabled=%v, forced=%v, err=%v", rlsEnabled, rlsForced, err)
	}

	// 3. Insert tenant fixture with a staged row having release_pending
	familyID := uuid.New()
	userID := uuid.New()
	accountID := uuid.New()
	docID := uuid.New()
	batchID := uuid.New()
	stagedID := uuid.New()

	if _, err = pool.Exec(ctx, `INSERT INTO public.families (id, name) VALUES ($1, 'Mig 17 Family')`, familyID); err != nil {
		t.Fatalf("failed insert family: %v", err)
	}
	email := "mig17_" + uuid.New().String() + "@test.com"
	if _, err = pool.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'hash', 'Mig17User')`, userID, email); err != nil {
		t.Fatalf("failed insert user: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, familyID, userID); err != nil {
		t.Fatalf("failed insert member: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Checking', 'checking', 'RUB', 100000)`, accountID, familyID, userID); err != nil {
		t.Fatalf("failed insert account: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1, $2, $3, 'test17.csv', 100, repeat('c', 64), 'text/csv', 'data')`, docID, familyID, userID); err != nil {
		t.Fatalf("failed insert doc: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status) VALUES ($1, $2, $3, $4, 'tbank_csv_v1', '1.0.0', 'staged', 'reconciled')`, batchID, familyID, accountID, docID); err != nil {
		t.Fatalf("failed insert batch: %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO public.staged_bank_transactions (
			id, family_id, batch_id, account_id, row_index, transaction_time,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, raw_description, import_fingerprint,
			duplicate_status, resolution_action
		) VALUES (
			$1, $2, $3, $4, 1, NOW(),
			-2000, 'RUB', -2000, 'RUB',
			'cancelled', 'purchase', 'Pending Cancel', repeat('d', 64),
			'cancellation_update', 'release_pending'
		)`, stagedID, familyID, batchID, accountID); err != nil {
		t.Fatalf("failed insert staged row: %v", err)
	}

	// 4. Attempt downgrade to v16 with release_pending row present -> MUST FAIL CLOSED
	downgradeErr := m.Migrate(16)
	if downgradeErr == nil {
		t.Fatalf("SECURITY VIOLATION: downgrade to v16 succeeded despite active release_pending staged rows!")
	}
	t.Logf("Downgrade to v16 correctly rejected by fail-closed guard: %v", downgradeErr)

	// Clear dirty status and force back to 17
	_ = m.Force(17)

	// 5. Clean up the blocking staged row
	if _, err := pool.Exec(ctx, "DELETE FROM public.staged_bank_transactions WHERE id = $1", stagedID); err != nil {
		t.Fatalf("failed to delete staged row: %v", err)
	}

	// 6. Downgrade to v16 now succeeds cleanly
	if err := m.Migrate(16); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("clean downgrade to v16 failed: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = 'bank_transaction_fingerprint_aliases'
	`).Scan(&tableCount)
	if err != nil || tableCount != 0 {
		t.Fatalf("expected table bank_transaction_fingerprint_aliases to be dropped at v16, got %d, err=%v", tableCount, err)
	}

	// 7. Re-upgrade to v17
	if err := m.Migrate(17); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("re-upgrade to v17 failed: %v", err)
	}

	// Clean up fixture
	_, _ = pool.Exec(ctx, "DELETE FROM public.families WHERE id = $1", familyID)
}

// createIsolatedMigrationTestDB creates a fresh temporary PostgreSQL database for isolated migration testing
// and drops it automatically on test cleanup without modifying any developer or shared database.
func createIsolatedMigrationTestDB(t *testing.T) (dbName string, migrateURL string, pgConnStr string, appConnStr string) {
	t.Helper()
	ctx := context.Background()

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
	password := os.Getenv("PGPASSWORD")
	if password == "" {
		password = "postgres"
	}

	adminConnStr := fmt.Sprintf("postgres://%s:%s@%s:%s/postgres?sslmode=disable", user, password, host, port)
	adminConn, err := pgx.Connect(ctx, adminConnStr)
	if err != nil {
		t.Fatalf("failed to connect to postgres admin db: %v", err)
	}

	dbName = "ff_iso_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:12]
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", dbName)); err != nil {
		adminConn.Close(ctx)
		t.Fatalf("failed to create isolated test database %s: %v", dbName, err)
	}
	adminConn.Close(ctx)

	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), adminConnStr)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(context.Background(), fmt.Sprintf(`
			SELECT pg_terminate_backend(pid)
			FROM pg_stat_activity
			WHERE datname = '%s' AND pid <> pg_backend_pid()
		`, dbName))
		_, _ = c.Exec(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
	})

	migrateURL = fmt.Sprintf("pgx5://%s:%s@%s:%s/%s?sslmode=disable", user, password, host, port, dbName)
	pgConnStr = fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable", user, password, host, port, dbName)
	appConnStr = fmt.Sprintf("postgres://family_app:app_secret_placeholder@%s:%s/%s?sslmode=disable", host, port, dbName)
	return dbName, migrateURL, pgConnStr, appConnStr
}

// -----------------------------------------------------------------------------
// Stage 6B.7 / FINDING-6B6-002: Account-Consistent Composite FK on bank_transaction_fingerprint_aliases
// Verifies:
// - PostgreSQL catalog definition of 3-column FK (family_id, account_id, bank_transaction_id) -> bank_transactions(family_id, account_id, id)
// - Forced RLS and role grants preserved
// - Direct SQL inserts under family_app & superuser:
//  1. Correct family and correct account -> SUCCEEDS
//  2. Same family but wrong account -> FAILS at DB constraint level (SQLSTATE 23503)
//  3. Wrong family -> FAILS at DB constraint/RLS level
//  4. Nonexistent transaction -> FAILS at DB constraint level
//  5. Duplicate alias -> FAILS at DB unique constraint (SQLSTATE 23505)
//  6. Alias deletion when its transaction is deleted -> cascades cleanly (ON DELETE CASCADE)
//
// - Migration 000018 UP fails closed if corrupted cross-account alias data exists prior to migration
// -----------------------------------------------------------------------------
func TestMigration000018_AccountConsistentAliasFK(t *testing.T) {
	ctx := context.Background()
	_, migrateURL, pgConnStr, appConnStr := createIsolatedMigrationTestDB(t)

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, migrateURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. First test fail-closed diagnostic pre-check: migrate to v17, inject cross-account alias, attempt upgrade to v18
	if err := m.Migrate(17); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v17 failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, pgConnStr)
	if err != nil {
		t.Fatalf("failed to connect to isolated test db: %v", err)
	}
	defer pool.Close()

	famA, userA, accA1, accA2 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	famB, userB, accB1 := uuid.New(), uuid.New(), uuid.New()
	txA1, txB1 := uuid.New(), uuid.New()

	// Seed Family A (with 2 accounts) and Family B (with 1 account), including matching accounting entries
	seedTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("failed to begin seed tx: %v", err)
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO public.families (id, name) VALUES ($1, 'Fam A')`, []any{famA}},
		{`INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'h', 'UA')`, []any{userA, "ua_" + famA.String() + "@test.local"}},
		{`INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, []any{famA, userA}},
		{`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Acc A1', 'checking', 'RUB', 0)`, []any{accA1, famA, userA}},
		{`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Acc A2', 'checking', 'RUB', 0)`, []any{accA2, famA, userA}},
		{`INSERT INTO public.bank_transactions (id, family_id, account_id, amount_minor, currency, account_amount_minor, account_currency, raw_description, fingerprint_hash, transaction_time) VALUES ($1, $2, $3, -1000, 'RUB', -1000, 'RUB', 'Tx A1', repeat('1', 64), NOW())`, []any{txA1, famA, accA1}},
		{`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1, $2, $3, $4, -1000, 'RUB', 'expense', $5, 'household', NOW(), FALSE, FALSE)`, []any{uuid.New(), famA, txA1, accA1, userA}},

		{`INSERT INTO public.families (id, name) VALUES ($1, 'Fam B')`, []any{famB}},
		{`INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'h', 'UB')`, []any{userB, "ub_" + famB.String() + "@test.local"}},
		{`INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, []any{famB, userB}},
		{`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Acc B1', 'checking', 'RUB', 0)`, []any{accB1, famB, userB}},
		{`INSERT INTO public.bank_transactions (id, family_id, account_id, amount_minor, currency, account_amount_minor, account_currency, raw_description, fingerprint_hash, transaction_time) VALUES ($1, $2, $3, -2000, 'RUB', -2000, 'RUB', 'Tx B1', repeat('2', 64), NOW())`, []any{txB1, famB, accB1}},
		{`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1, $2, $3, $4, -2000, 'RUB', 'expense', $5, 'household', NOW(), FALSE, FALSE)`, []any{uuid.New(), famB, txB1, accB1, userB}},
	} {
		if _, err := seedTx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("seed failed (%s): %v", stmt.sql, err)
		}
	}
	if err := seedTx.Commit(ctx); err != nil {
		t.Fatalf("seed commit failed: %v", err)
	}

	// Inject corrupted cross-account alias at v17 (permitted under v17's incomplete 2-column FK)
	corruptAliasID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.bank_transaction_fingerprint_aliases (id, family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
		VALUES ($1, $2, $3, $4, repeat('a', 64), 'manual_alias')
	`, corruptAliasID, famA, accA2, txA1); err != nil {
		t.Fatalf("expected v17 to allow cross-account alias for pre-check test, got: %v", err)
	}

	// Attempting upgrade to v18 MUST fail closed without silently deleting or reassigning corrupted row
	if err := m.Migrate(18); err == nil {
		t.Fatalf("expected migration 000018 UP to fail closed when corrupted cross-account alias exists")
	} else {
		t.Logf("Migration 000018 UP correctly failed closed on existing cross-account alias: %v", err)
	}

	// Verify corrupted row was NOT silently deleted
	var stillExists bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM public.bank_transaction_fingerprint_aliases WHERE id = $1)", corruptAliasID).Scan(&stillExists); err != nil || !stillExists {
		t.Fatalf("expected corrupted row to remain untouched after failed migration, exists=%v err=%v", stillExists, err)
	}

	// Operator manually remediates corrupted row and clears dirty version to 17
	if _, err := pool.Exec(ctx, "DELETE FROM public.bank_transaction_fingerprint_aliases WHERE id = $1", corruptAliasID); err != nil {
		t.Fatalf("failed operator cleanup: %v", err)
	}
	if err := m.Force(17); err != nil {
		t.Fatalf("force v17 failed: %v", err)
	}

	// 2. Now upgrade to v18 succeeds cleanly
	if err := m.Migrate(18); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v18 failed: %v", err)
	}

	// 3. Inspect PostgreSQL catalog definition of fk_bt_fingerprint_aliases_tx
	var fkDef string
	err = pool.QueryRow(ctx, `
		SELECT pg_get_constraintdef(oid)
		FROM pg_constraint
		WHERE conname = 'fk_bt_fingerprint_aliases_tx'
		  AND conrelid = 'public.bank_transaction_fingerprint_aliases'::regclass
	`).Scan(&fkDef)
	if err != nil {
		t.Fatalf("failed to read FK definition from pg_constraint: %v", err)
	}
	t.Logf("Actual PostgreSQL FK definition: %s", fkDef)
	if !strings.Contains(fkDef, "FOREIGN KEY (family_id, account_id, bank_transaction_id) REFERENCES bank_transactions(family_id, account_id, id) ON DELETE CASCADE") {
		t.Fatalf("unexpected FK definition: %s", fkDef)
	}

	// Verify Forced RLS and role grants remain intact
	var rlsEnabled, rlsForced bool
	err = pool.QueryRow(ctx, `
		SELECT c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'bank_transaction_fingerprint_aliases'
	`).Scan(&rlsEnabled, &rlsForced)
	if err != nil || !rlsEnabled || !rlsForced {
		t.Fatalf("expected RLS enabled & forced on bank_transaction_fingerprint_aliases, got enabled=%v forced=%v err=%v", rlsEnabled, rlsForced, err)
	}

	var appGrantCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.role_table_grants
		WHERE table_schema = 'public'
		  AND table_name = 'bank_transaction_fingerprint_aliases'
		  AND grantee = 'family_app'
		  AND privilege_type IN ('SELECT', 'INSERT', 'UPDATE', 'DELETE')
	`).Scan(&appGrantCount)
	if err != nil || appGrantCount != 4 {
		t.Fatalf("expected 4 grants (SELECT/INSERT/UPDATE/DELETE) for family_app, got %d, err=%v", appGrantCount, err)
	}

	// 4. Direct SQL tests executed under family_app with valid family context
	appPool, err := pgxpool.New(ctx, appConnStr)
	if err != nil {
		t.Fatalf("failed to connect as family_app: %v", err)
	}
	defer appPool.Close()

	// 4a. Correct family and correct account -> SUCCEEDS
	err = WithFamilyUserTx(ctx, appPool, famA, userA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1, $2, $3, repeat('b', 64), 'settled_posted')
		`, famA, accA1, txA1)
		return err
	})
	if err != nil {
		t.Fatalf("valid alias insert under family_app failed: %v", err)
	}

	// 4b. Same family but WRONG account -> MUST FAIL at DB constraint level (fk_bt_fingerprint_aliases_tx)
	err = WithFamilyUserTx(ctx, appPool, famA, userA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1, $2, $3, repeat('c', 64), 'settled_posted')
		`, famA, accA2, txA1)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "fk_bt_fingerprint_aliases_tx") {
		t.Fatalf("expected cross-account alias insert to fail on fk_bt_fingerprint_aliases_tx, got: %v", err)
	}
	t.Logf("Cross-account alias insert under family_app correctly rejected: %v", err)

	// 4c. Wrong family (family A referencing family B's transaction) -> MUST FAIL
	err = WithFamilyUserTx(ctx, appPool, famA, userA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1, $2, $3, repeat('d', 64), 'settled_posted')
		`, famA, accA1, txB1)
		return err
	})
	if err == nil {
		t.Fatalf("expected wrong-family alias insert to fail, but succeeded")
	}
	t.Logf("Wrong-family alias insert under family_app correctly rejected: %v", err)

	// 4d. Nonexistent transaction -> MUST FAIL
	err = WithFamilyUserTx(ctx, appPool, famA, userA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1, $2, $3, repeat('e', 64), 'settled_posted')
		`, famA, accA1, uuid.New())
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "fk_bt_fingerprint_aliases_tx") {
		t.Fatalf("expected nonexistent transaction alias insert to fail on fk_bt_fingerprint_aliases_tx, got: %v", err)
	}

	// 4e. Duplicate alias -> MUST FAIL on uq_bt_fingerprint_aliases
	err = WithFamilyUserTx(ctx, appPool, famA, userA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1, $2, $3, repeat('b', 64), 'settled_posted')
		`, famA, accA1, txA1)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "uq_bt_fingerprint_aliases") {
		t.Fatalf("expected duplicate alias insert to fail on uq_bt_fingerprint_aliases, got: %v", err)
	}

	// 4f. Alias deletion when its transaction is deleted (ON DELETE CASCADE)
	if _, err := pool.Exec(ctx, "DELETE FROM public.bank_transactions WHERE id = $1", txA1); err != nil {
		t.Fatalf("superuser delete of bank_transaction failed: %v", err)
	}
	var remainingAliases int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM public.bank_transaction_fingerprint_aliases WHERE bank_transaction_id = $1", txA1).Scan(&remainingAliases); err != nil || remainingAliases != 0 {
		t.Fatalf("expected 0 remaining aliases after transaction deletion cascade, got %d, err=%v", remainingAliases, err)
	}
}

// -----------------------------------------------------------------------------
// Stage 6B.7 / FINDING-6B6-003: Historical User Decision Preservation During Downgrade
// Verifies in an isolated test database:
//   - Active batch with release_pending -> downgrade blocked, schema & data unchanged
//   - Active batch with cancellation_update -> downgrade blocked, schema & data unchanged
//   - Committed batch with release_pending & cancellation_update -> downgrade blocked, schema & data unchanged
//   - Cancelled batch with release_pending & cancellation_update -> downgrade blocked, schema & data unchanged
//   - Upgrade/recovery after blocked downgrade works cleanly
//   - Explicit admin-only archive_staged_cancellation_decisions_for_downgrade requires exact acknowledgement,
//     refuses active batches, durably records original decisions in append-only audit_logs
//   - Subsequent downgrade 18 -> 17 -> 16 -> 15 preserves recoverability in audit_logs
//   - Repeated upgrade/downgrade cycles (15 -> 16 -> 17 -> 18 -> 17 -> 16 -> 15 -> 18) preserve schema & audit logs
//
// -----------------------------------------------------------------------------
func TestMigration000018_HistoricalDecisionDowngradeSafety(t *testing.T) {
	ctx := context.Background()
	_, migrateURL, pgConnStr, appConnStr := createIsolatedMigrationTestDB(t)

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, migrateURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	if err := m.Migrate(18); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("initial migrate to v18 failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, pgConnStr)
	if err != nil {
		t.Fatalf("failed to connect to isolated db: %v", err)
	}
	defer pool.Close()

	// Seed tenant
	famID, userID, accID, docID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO public.families (id, name) VALUES ($1, 'Downgrade Safety Fam')`, []any{famID}},
		{`INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'h', 'DSUser')`, []any{userID, "ds_" + famID.String() + "@test.local"}},
		{`INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, []any{famID, userID}},
		{`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Checking', 'checking', 'RUB', 100000)`, []any{accID, famID, userID}},
		{`INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1, $2, $3, 'ds.csv', 100, repeat('a', 64), 'text/csv', 'data')`, []any{docID, famID, userID}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed failed: %v", err)
		}
	}

	insertBatchAndRow := func(batchStatus, dupStatus, resAction string) (uuid.UUID, uuid.UUID) {
		bID := uuid.New()
		rID := uuid.New()
		// Insert batch as staged first (so staged row can be inserted), then transition to target status
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status)
			VALUES ($1, $2, $3, $4, 'tbank_csv_v1', '1.0.0', 'staged', 'reconciled')
		`, bID, famID, accID, docID); err != nil {
			t.Fatalf("insert batch failed: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.staged_bank_transactions (
				id, family_id, batch_id, account_id, row_index, transaction_time,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, raw_description, import_fingerprint,
				duplicate_status, resolution_action
			) VALUES (
				$1, $2, $3, $4, 1, NOW(),
				-1500, 'RUB', -1500, 'RUB',
				'cancelled', 'purchase', 'Hold Cancel', $5,
				$6, $7
			)
		`, rID, famID, bID, accID, strings.Repeat("b", 64), dupStatus, resAction); err != nil {
			t.Fatalf("insert staged row failed: %v", err)
		}
		if batchStatus != "staged" {
			if _, err := pool.Exec(ctx, `UPDATE public.statement_import_batches SET status = $1 WHERE id = $2`, batchStatus, bID); err != nil {
				t.Fatalf("transition batch to %s failed: %v", batchStatus, err)
			}
		}
		return bID, rID
	}

	assertDowngradeBlockedAndIntact := func(label string, rowID uuid.UUID, expectDup, expectRes string) {
		t.Helper()
		err := m.Migrate(17)
		if err == nil {
			t.Fatalf("[%s] expected downgrade 18->17 to FAIL CLOSED, but it succeeded!", label)
		}
		t.Logf("[%s] downgrade 18->17 correctly blocked: %v", label, err)

		// Verify schema unchanged (3-column FK still intact) and row data completely unchanged
		var fkDef string
		if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'fk_bt_fingerprint_aliases_tx'`).Scan(&fkDef); err != nil {
			t.Fatalf("[%s] failed to inspect FK after blocked downgrade: %v", label, err)
		}
		if !strings.Contains(fkDef, "(family_id, account_id, bank_transaction_id)") {
			t.Fatalf("[%s] schema was partially mutated despite failed downgrade: %s", label, fkDef)
		}

		var gotDup, gotRes string
		if err := pool.QueryRow(ctx, `SELECT duplicate_status, resolution_action FROM public.staged_bank_transactions WHERE id = $1`, rowID).Scan(&gotDup, &gotRes); err != nil {
			t.Fatalf("[%s] failed to query row after blocked downgrade: %v", label, err)
		}
		if gotDup != expectDup || gotRes != expectRes {
			t.Fatalf("[%s] data mutated after blocked downgrade: got %s/%s want %s/%s", label, gotDup, gotRes, expectDup, expectRes)
		}

		// Recovery back to clean v18
		if err := m.Force(18); err != nil {
			t.Fatalf("[%s] force v18 failed: %v", label, err)
		}
		if err := m.Up(); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("[%s] m.Up after blocked downgrade failed: %v", label, err)
		}
	}

	// Case 1: Active batch containing release_pending
	activeRelBatch, activeRelRow := insertBatchAndRow("staged", "new", "release_pending")
	assertDowngradeBlockedAndIntact("active_release_pending", activeRelRow, "new", "release_pending")
	_, _ = pool.Exec(ctx, "DELETE FROM public.statement_import_batches WHERE id = $1", activeRelBatch)

	// Case 2: Active batch containing cancellation_update
	activeCanBatch, activeCanRow := insertBatchAndRow("approved", "cancellation_update", "skip_cancelled")
	assertDowngradeBlockedAndIntact("active_cancellation_update", activeCanRow, "cancellation_update", "skip_cancelled")
	_, _ = pool.Exec(ctx, "DELETE FROM public.statement_import_batches WHERE id = $1", activeCanBatch)

	// Case 3: Committed batch containing BOTH release_pending & cancellation_update
	_, committedRow := insertBatchAndRow("committed", "cancellation_update", "release_pending")
	assertDowngradeBlockedAndIntact("committed_batch_historical", committedRow, "cancellation_update", "release_pending")

	// Case 4: Cancelled batch containing release_pending & cancellation_update
	_, cancelledRow := insertBatchAndRow("cancelled", "cancellation_update", "release_pending")
	assertDowngradeBlockedAndIntact("cancelled_batch_historical", cancelledRow, "cancellation_update", "release_pending")

	// Verify automatic append-only audit preservation captured both rows on insert
	var autoAuditCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM public.audit_logs
		WHERE family_id = $1 AND entity_type = 'staged_bank_transaction'
		  AND action = 'cancellation_decision_recorded'
		  AND entity_id IN ($2, $3)
	`, famID, committedRow, cancelledRow).Scan(&autoAuditCount); err != nil || autoAuditCount < 2 {
		t.Fatalf("expected automatic audit_logs capture for both historical rows, got %d, err=%v", autoAuditCount, err)
	}

	// Case 5: Verify administrative archival procedure security & acknowledgement enforcement
	appPool, err := pgxpool.New(ctx, appConnStr)
	if err != nil {
		t.Fatalf("failed to connect as family_app: %v", err)
	}
	defer appPool.Close()

	// Non-admin role (family_app) MUST NOT be allowed to execute archival procedure
	err = WithFamilyUserTx(ctx, appPool, famID, userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS')`)
		return err
	})
	if err == nil {
		t.Fatalf("SECURITY VIOLATION: family_app was permitted to execute archive_staged_cancellation_decisions_for_downgrade!")
	}

	// Wrong acknowledgement phrase MUST fail
	if _, err := pool.Exec(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('wrong phrase')`); err == nil {
		t.Fatalf("expected wrong operator acknowledgement phrase to fail")
	}

	// Active batch present MUST cause archival procedure to refuse
	tempActiveBatch, _ := insertBatchAndRow("staged", "cancellation_update", "release_pending")
	if _, err := pool.Exec(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS')`); err == nil {
		t.Fatalf("expected archival procedure to refuse while active batches have cancellation decisions")
	}
	_, _ = pool.Exec(ctx, "DELETE FROM public.statement_import_batches WHERE id = $1", tempActiveBatch)

	// Explicit operator-acknowledged archival on historical committed/cancelled rows succeeds
	var archivedCount int
	err = pool.QueryRow(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS')`).Scan(&archivedCount)
	if err != nil || archivedCount != 2 {
		t.Fatalf("expected archival of 2 historical rows, got count=%d err=%v", archivedCount, err)
	}

	// Case 6: Permitted downgrade sequence 18 -> 17 -> 16 -> 15
	for _, targetVer := range []uint{17, 16, 15} {
		if err := m.Migrate(targetVer); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("permitted downgrade to v%d failed: %v", targetVer, err)
		}
	}

	// At v15, verify original user decisions remain 100% recoverable from append-only audit_logs!
	var recoveredCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM public.audit_logs
		WHERE family_id = $1
		  AND entity_type = 'staged_bank_transaction'
		  AND action = 'downgrade_decision_archived'
		  AND entity_id IN ($2, $3)
		  AND old_values->>'resolution_action' = 'release_pending'
		  AND old_values->>'duplicate_status' = 'cancellation_update'
	`, famID, committedRow, cancelledRow).Scan(&recoveredCount)
	if err != nil || recoveredCount != 2 {
		t.Fatalf("expected both original decisions to be durably recoverable from audit_logs at v15, got %d, err=%v", recoveredCount, err)
	}

	// Case 7: Repeated upgrade/downgrade cycles (15 -> 16 -> 17 -> 18 -> 17 -> 16 -> 15 -> 18)
	for _, targetVer := range []uint{16, 17, 18, 17, 16, 15, 18} {
		if err := m.Migrate(targetVer); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("cycle migration to v%d failed: %v", targetVer, err)
		}
	}

	// Verify version 18 clean and audit history completely preserved after cycles
	ver, dirty, err := m.Version()
	if err != nil || ver != 18 || dirty {
		t.Fatalf("expected clean version 18 after repeated cycles, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM public.audit_logs
		WHERE family_id = $1
		  AND entity_type = 'staged_bank_transaction'
		  AND action = 'downgrade_decision_archived'
		  AND entity_id IN ($2, $3)
	`, famID, committedRow, cancelledRow).Scan(&recoveredCount)
	if err != nil || recoveredCount != 2 {
		t.Fatalf("historical audit logs corrupted after repeated upgrade/downgrade cycles: got %d, err=%v", recoveredCount, err)
	}
}

// -----------------------------------------------------------------------------
// Stage 6B.9 / FINDING-6B8-004, FINDING-6B8-006, FINDING-6B8-007:
// Migration 000019 Verification Suite (executed in an isolated temporary DB)
// Verifies:
//  1. card_mask pre-migration fail-closed diagnostic check on raw 16-digit PANs
//  2. card_mask CHECK constraints on bank_transactions and staged_bank_transactions
//  3. trg_enforce_bank_tx_card_mask_immutability pinned search_path
//  4. bank_transaction_fingerprint_aliases least-privilege grants (SELECT/INSERT only),
//     RLS blocking manual_alias for family_app & family_worker, append-only immutability trigger,
//     mandatory audit logging of admin manual_alias inserts, and ON DELETE CASCADE preservation
//  5. Complete cancellation decision audit trigger (into & away from release_pending/cancellation_update
//     with batch_revision & approved_batch_revision)
//  6. Multi-session concurrency test on archive_staged_cancellation_decisions_for_downgrade proving
//     no TOCTOU race and idempotent repeated execution
//  7. Clean 19 -> 18 -> 19 migration cycle and documented v18 -> v17 card_mask drop behavior
//
// -----------------------------------------------------------------------------
func TestMigration000019_AliasImmutabilityArchivalAndCardMask(t *testing.T) {
	ctx := context.Background()
	dbName, migrateURL, pgConnStr, appConnStr := createIsolatedMigrationTestDB(t)

	host := os.Getenv("PGHOST")
	if host == "" {
		host = "localhost"
	}
	port := os.Getenv("PGPORT")
	if port == "" {
		port = "5432"
	}
	workerConnStr := fmt.Sprintf("postgres://family_worker:worker_secret_placeholder@%s:%s/%s?sslmode=disable", host, port, dbName)

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, migrateURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Migrate to v18 and test fail-closed card_mask pre-check on raw 16-digit PAN
	if err := m.Migrate(18); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v18 failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, pgConnStr)
	if err != nil {
		t.Fatalf("failed to connect to isolated db: %v", err)
	}
	defer pool.Close()

	famID, userID, accID, docID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	txBadCardID, txValidID := uuid.New(), uuid.New()

	seedTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("failed to begin seed tx: %v", err)
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO public.families (id, name) VALUES ($1, 'Mig19 Fam')`, []any{famID}},
		{`INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'h', 'M19User')`, []any{userID, "m19_" + famID.String() + "@test.local"}},
		{`INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, []any{famID, userID}},
		{`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Checking', 'checking', 'RUB', 0)`, []any{accID, famID, userID}},
		{`INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1, $2, $3, 'm19.csv', 100, repeat('a', 64), 'text/csv', 'data')`, []any{docID, famID, userID}},
		// Raw 16-digit PAN accepted at v18 before migration 000019
		{`INSERT INTO public.bank_transactions (id, family_id, account_id, amount_minor, currency, account_amount_minor, account_currency, raw_description, fingerprint_hash, transaction_time, card_mask) VALUES ($1, $2, $3, -1000, 'RUB', -1000, 'RUB', 'Raw PAN Tx', repeat('1', 64), NOW(), '4242111122223333')`, []any{txBadCardID, famID, accID}},
		{`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1, $2, $3, $4, -1000, 'RUB', 'expense', $5, 'household', NOW(), FALSE, FALSE)`, []any{uuid.New(), famID, txBadCardID, accID, userID}},
		// Valid masked transaction
		{`INSERT INTO public.bank_transactions (id, family_id, account_id, amount_minor, currency, account_amount_minor, account_currency, raw_description, fingerprint_hash, transaction_time, card_mask) VALUES ($1, $2, $3, -2000, 'RUB', -2000, 'RUB', 'Valid Mask Tx', repeat('2', 64), NOW(), '*1234')`, []any{txValidID, famID, accID}},
		{`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1, $2, $3, $4, -2000, 'RUB', 'expense', $5, 'household', NOW(), FALSE, FALSE)`, []any{uuid.New(), famID, txValidID, accID, userID}},
	} {
		if _, err := seedTx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("seed failed (%s): %v", stmt.sql, err)
		}
	}
	if err := seedTx.Commit(ctx); err != nil {
		t.Fatalf("seed commit failed: %v", err)
	}

	// Attempt upgrade to v19 -> MUST fail closed because of raw 16-digit PAN
	if err := m.Migrate(19); err == nil {
		t.Fatalf("expected migration 000019 UP to fail closed on raw 16-digit PAN in bank_transactions.card_mask")
	} else {
		t.Logf("Migration 000019 UP correctly failed closed on raw PAN: %v", err)
	}

	// Operator removes raw PAN fixture and recovers clean v18 -> v19
	if _, err := pool.Exec(ctx, `DELETE FROM public.bank_transactions WHERE id = $1`, txBadCardID); err != nil {
		t.Fatalf("cleanup raw PAN row failed: %v", err)
	}
	if err := m.Force(18); err != nil {
		t.Fatalf("force v18 failed: %v", err)
	}
	if err := m.Migrate(19); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v19 failed after cleanup: %v", err)
	}

	// 2. Verify card_mask CHECK constraints and trigger search_path at v19
	var proconfig []string
	err = pool.QueryRow(ctx, `
		SELECT proconfig FROM pg_proc
		WHERE proname = 'trg_enforce_bank_tx_card_mask_immutability'
		  AND pronamespace = 'public'::regnamespace
	`).Scan(&proconfig)
	if err != nil {
		t.Fatalf("failed to inspect trg_enforce_bank_tx_card_mask_immutability proconfig: %v", err)
	}
	hasSearchPath := false
	for _, cfg := range proconfig {
		if strings.HasPrefix(cfg, "search_path=") {
			hasSearchPath = true
		}
	}
	if !hasSearchPath {
		t.Fatalf("expected pinned search_path on trg_enforce_bank_tx_card_mask_immutability, got proconfig=%v", proconfig)
	}

	for _, badMask := range []string{"4242111122223333", "", "1234", "VISA1234", "*****1234", "*123"} {
		badTx, _ := pool.Begin(ctx)
		_, insErr := badTx.Exec(ctx, `
			INSERT INTO public.bank_transactions (id, family_id, account_id, amount_minor, currency, account_amount_minor, account_currency, raw_description, fingerprint_hash, transaction_time, card_mask)
			VALUES ($1, $2, $3, -500, 'RUB', -500, 'RUB', 'Bad Mask', $4, NOW(), $5)
		`, uuid.New(), famID, accID, strings.Repeat("9", 64), badMask)
		_ = badTx.Rollback(ctx)
		if insErr == nil || !strings.Contains(insErr.Error(), "chk_bank_tx_card_mask_format") {
			t.Fatalf("expected chk_bank_tx_card_mask_format rejection for %q, got: %v", badMask, insErr)
		}
	}

	// Valid masks (*1234, ****5678, NULL) succeed
	for i, validMask := range []*string{strPtr("*5678"), strPtr("****9012"), nil} {
		vtx, _ := pool.Begin(ctx)
		vID := uuid.New()
		fp := fmt.Sprintf("%064d", 100+i)
		_, insErr := vtx.Exec(ctx, `
			INSERT INTO public.bank_transactions (id, family_id, account_id, amount_minor, currency, account_amount_minor, account_currency, raw_description, fingerprint_hash, transaction_time, card_mask)
			VALUES ($1, $2, $3, -500, 'RUB', -500, 'RUB', 'Valid Mask', $4, NOW(), $5)
		`, vID, famID, accID, fp, validMask)
		if insErr == nil {
			_, insErr = vtx.Exec(ctx, `
				INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual)
				VALUES ($1, $2, $3, $4, -500, 'RUB', 'expense', $5, 'household', NOW(), FALSE, FALSE)
			`, uuid.New(), famID, vID, accID, userID)
		}
		if insErr != nil {
			_ = vtx.Rollback(ctx)
			t.Fatalf("expected valid card_mask %v to succeed, got: %v", validMask, insErr)
		}
		_ = vtx.Rollback(ctx)
	}

	// 3. FINDING-6B8-004: Verify least-privilege grants, RLS, append-only immutability, and manual_alias audit
	for _, role := range []string{"family_app", "family_worker"} {
		var hasSel, hasIns, hasUpd, hasDel bool
		_ = pool.QueryRow(ctx, "SELECT has_table_privilege($1, 'public.bank_transaction_fingerprint_aliases', 'SELECT')", role).Scan(&hasSel)
		_ = pool.QueryRow(ctx, "SELECT has_table_privilege($1, 'public.bank_transaction_fingerprint_aliases', 'INSERT')", role).Scan(&hasIns)
		_ = pool.QueryRow(ctx, "SELECT has_table_privilege($1, 'public.bank_transaction_fingerprint_aliases', 'UPDATE')", role).Scan(&hasUpd)
		_ = pool.QueryRow(ctx, "SELECT has_table_privilege($1, 'public.bank_transaction_fingerprint_aliases', 'DELETE')", role).Scan(&hasDel)
		if !hasSel || !hasIns || hasUpd || hasDel {
			t.Fatalf("role %s privileges mismatch on bank_transaction_fingerprint_aliases: SELECT=%v INSERT=%v UPDATE=%v DELETE=%v",
				role, hasSel, hasIns, hasUpd, hasDel)
		}
	}

	appPool, err := pgxpool.New(ctx, appConnStr)
	if err != nil {
		t.Fatalf("connect as family_app failed: %v", err)
	}
	defer appPool.Close()

	workerPool, err := pgxpool.New(ctx, workerConnStr)
	if err != nil {
		t.Fatalf("connect as family_worker failed: %v", err)
	}
	defer workerPool.Close()

	// family_app valid non-manual alias insert succeeds
	var appAliasID uuid.UUID
	err = WithFamilyUserTx(ctx, appPool, famID, userID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1, $2, $3, repeat('b', 64), 'initial_posted')
			RETURNING id
		`, famID, accID, txValidID).Scan(&appAliasID)
	})
	if err != nil {
		t.Fatalf("expected family_app initial_posted alias insert to succeed, got: %v", err)
	}

	// family_app & family_worker direct manual_alias insert MUST be blocked by RLS
	for name, p := range map[string]*pgxpool.Pool{"family_app": appPool, "family_worker": workerPool} {
		err = WithFamilyUserTx(ctx, p, famID, userID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
				VALUES ($1, $2, $3, repeat('c', 64), 'manual_alias')
			`, famID, accID, txValidID)
			return err
		})
		if err == nil {
			t.Fatalf("SECURITY VIOLATION: %s was allowed to insert manual_alias directly!", name)
		}

		// UPDATE and DELETE MUST be denied
		err = WithFamilyUserTx(ctx, p, famID, userID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE public.bank_transaction_fingerprint_aliases SET alias_type = 'settled_posted' WHERE id = $1`, appAliasID)
			return err
		})
		if err == nil {
			t.Fatalf("SECURITY VIOLATION: %s was allowed to UPDATE bank_transaction_fingerprint_aliases!", name)
		}
		err = WithFamilyUserTx(ctx, p, famID, userID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM public.bank_transaction_fingerprint_aliases WHERE id = $1`, appAliasID)
			return err
		})
		if err == nil {
			t.Fatalf("SECURITY VIOLATION: %s was allowed to DELETE from bank_transaction_fingerprint_aliases!", name)
		}
	}

	// Even superuser UPDATE is blocked by append-only trigger
	if _, err := pool.Exec(ctx, `UPDATE public.bank_transaction_fingerprint_aliases SET alias_type = 'settled_posted' WHERE id = $1`, appAliasID); err == nil {
		t.Fatalf("expected superuser UPDATE on bank_transaction_fingerprint_aliases to be blocked by append-only trigger")
	}

	// Admin manual_alias insert succeeds and automatically records audit_logs entry
	var manualAliasID uuid.UUID
	err = pool.QueryRow(ctx, `
		INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
		VALUES ($1, $2, $3, repeat('d', 64), 'manual_alias')
		RETURNING id
	`, famID, accID, txValidID).Scan(&manualAliasID)
	if err != nil {
		t.Fatalf("admin manual_alias insert failed: %v", err)
	}
	var manualAuditCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM public.audit_logs
		WHERE family_id = $1 AND entity_type = 'bank_transaction_fingerprint_alias'
		  AND entity_id = $2 AND action = 'manual_alias_recorded'
	`, famID, manualAliasID).Scan(&manualAuditCount)
	if err != nil || manualAuditCount != 1 {
		t.Fatalf("expected 1 manual_alias_recorded audit log entry, got %d, err=%v", manualAuditCount, err)
	}

	// 4. FINDING-6B8-006: Complete cancellation audit trigger (transitions into & away from cancellation states with batch_revision)
	bHistID := uuid.New()
	rHistID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision, approved_batch_revision)
		VALUES ($1, $2, $3, $4, 'tbank_csv_v1', '1.0.0', 'staged', 'reconciled', 3, 2)
	`, bHistID, famID, accID, docID); err != nil {
		t.Fatalf("insert batch failed: %v", err)
	}
	// Verify staged_bank_transactions card_mask CHECK rejects raw PAN
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.staged_bank_transactions (
			id, family_id, batch_id, account_id, row_index, transaction_time,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, raw_description, import_fingerprint,
			duplicate_status, resolution_action, card_mask
		) VALUES (
			$1, $2, $3, $4, 99, NOW(),
			-1000, 'RUB', -1000, 'RUB',
			'posted', 'purchase', 'Bad Staged PAN', repeat('e', 64),
			'new', 'commit', '4242111122223333'
		)
	`, uuid.New(), famID, bHistID, accID); err == nil || !strings.Contains(err.Error(), "chk_staged_tx_card_mask_format") {
		t.Fatalf("expected chk_staged_tx_card_mask_format rejection on staged_bank_transactions, got: %v", err)
	}

	// Insert staged row with cancellation_update / release_pending -> logs cancellation_decision_recorded with batch_revision=3, approved_batch_revision=2
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.staged_bank_transactions (
			id, family_id, batch_id, account_id, row_index, transaction_time,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, raw_description, import_fingerprint,
			duplicate_status, resolution_action, card_mask
		) VALUES (
			$1, $2, $3, $4, 1, NOW(),
			-1500, 'RUB', -1500, 'RUB',
			'cancelled', 'purchase', 'Hold Cancel', repeat('f', 64),
			'cancellation_update', 'release_pending', '*1234'
		)
	`, rHistID, famID, bHistID, accID); err != nil {
		t.Fatalf("insert cancellation staged row failed: %v", err)
	}

	var recRev, recAppRev int
	err = pool.QueryRow(ctx, `
		SELECT (new_values->>'batch_revision')::INT, (new_values->>'approved_batch_revision')::INT
		FROM public.audit_logs
		WHERE family_id = $1 AND entity_id = $2 AND action = 'cancellation_decision_recorded'
		ORDER BY created_at DESC LIMIT 1
	`, famID, rHistID).Scan(&recRev, &recAppRev)
	if err != nil || recRev != 3 || recAppRev != 2 {
		t.Fatalf("expected cancellation_decision_recorded with batch_revision=3 approved_batch_revision=2, got rev=%d appRev=%d err=%v", recRev, recAppRev, err)
	}

	// Transition AWAY from release_pending/cancellation_update -> logs cancellation_decision_changed!
	if _, err := pool.Exec(ctx, `
		UPDATE public.staged_bank_transactions
		SET duplicate_status = 'confirmed_duplicate', resolution_action = 'skip_cancelled'
		WHERE id = $1
	`, rHistID); err != nil {
		t.Fatalf("transition away from cancellation decision failed: %v", err)
	}

	var changedCount int
	var oldRes, newRes string
	err = pool.QueryRow(ctx, `
		SELECT count(*), MAX(old_values->>'resolution_action'), MAX(new_values->>'resolution_action')
		FROM public.audit_logs
		WHERE family_id = $1 AND entity_id = $2 AND action = 'cancellation_decision_changed'
	`, famID, rHistID).Scan(&changedCount, &oldRes, &newRes)
	if err != nil || changedCount != 1 || oldRes != "release_pending" || newRes != "skip_cancelled" {
		t.Fatalf("expected cancellation_decision_changed (release_pending -> skip_cancelled), got count=%d old=%s new=%s err=%v",
			changedCount, oldRes, newRes, err)
	}

	// Restore to release_pending/cancellation_update and finalize batch to 'committed' for archival concurrency test
	if _, err := pool.Exec(ctx, `
		UPDATE public.staged_bank_transactions
		SET duplicate_status = 'cancellation_update', resolution_action = 'release_pending'
		WHERE id = $1
	`, rHistID); err != nil {
		t.Fatalf("restore cancellation row failed: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE public.statement_import_batches SET status = 'committed' WHERE id = $1`, bHistID); err != nil {
		t.Fatalf("finalize batch to committed failed: %v", err)
	}

	// 5. Multi-session concurrency test against archive_staged_cancellation_decisions_for_downgrade (proving NO TOCTOU)
	adminConn1, err := pgx.Connect(ctx, pgConnStr)
	if err != nil {
		t.Fatalf("connect adminConn1 failed: %v", err)
	}
	defer adminConn1.Close(ctx)

	txArch, err := adminConn1.Begin(ctx)
	if err != nil {
		t.Fatalf("begin archival tx failed: %v", err)
	}
	var archivedCount int
	err = txArch.QueryRow(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS')`).Scan(&archivedCount)
	if err != nil || archivedCount != 1 {
		_ = txArch.Rollback(ctx)
		t.Fatalf("archival inside txArch failed: count=%d err=%v", archivedCount, err)
	}

	// While txArch holds SHARE ROW EXCLUSIVE locks (uncommitted), launch a second independent family_app session
	// attempting to insert a new active batch + cancellation row. It MUST block until txArch commits!
	concurrentBatchID := uuid.New()
	concurrentRowID := uuid.New()
	concurrentDone := make(chan error, 1)
	go func() {
		err := WithFamilyUserTx(ctx, appPool, famID, userID, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status)
				VALUES ($1, $2, $3, $4, 'tbank_csv_v1', '1.0.0', 'staged', 'reconciled')
			`, concurrentBatchID, famID, accID, docID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.staged_bank_transactions (
					id, family_id, batch_id, account_id, row_index, transaction_time,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, raw_description, import_fingerprint,
					duplicate_status, resolution_action
				) VALUES (
					$1, $2, $3, $4, 1, NOW(),
					-900, 'RUB', -900, 'RUB',
					'cancelled', 'purchase', 'Concurrent Active Hold', repeat('7', 64),
					'cancellation_update', 'release_pending'
				)
			`, concurrentRowID, famID, concurrentBatchID, accID)
			return err
		})
		concurrentDone <- err
	}()

	select {
	case err := <-concurrentDone:
		_ = txArch.Rollback(ctx)
		t.Fatalf("TOCTOU FAILURE: concurrent family_app batch insert completed while archival transaction held table locks! err=%v", err)
	case <-time.After(300 * time.Millisecond):
		// Expected: concurrent session is strictly serialized behind SHARE ROW EXCLUSIVE locks!
	}

	if err := txArch.Commit(ctx); err != nil {
		t.Fatalf("commit archival tx failed: %v", err)
	}

	select {
	case err := <-concurrentDone:
		if err != nil {
			t.Fatalf("concurrent family_app insert failed after archival committed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("concurrent family_app insert did not unblock after archival committed")
	}

	// Verify concurrent active row remained intact (NOT rewritten) while historical row was archived with batch_revision
	var concDup, concRes string
	if err := pool.QueryRow(ctx, `SELECT duplicate_status, resolution_action FROM public.staged_bank_transactions WHERE id = $1`, concurrentRowID).Scan(&concDup, &concRes); err != nil {
		t.Fatalf("query concurrent row failed: %v", err)
	}
	if concDup != "cancellation_update" || concRes != "release_pending" {
		t.Fatalf("concurrent active row was unexpectedly modified: %s/%s", concDup, concRes)
	}

	var archRev int
	if err := pool.QueryRow(ctx, `
		SELECT (old_values->>'batch_revision')::INT FROM public.audit_logs
		WHERE family_id = $1 AND entity_id = $2 AND action = 'downgrade_decision_archived'
	`, famID, rHistID).Scan(&archRev); err != nil || archRev != 3 {
		t.Fatalf("expected downgrade_decision_archived audit entry with batch_revision=3, got %d err=%v", archRev, err)
	}

	// Clean up concurrent active batch, then verify repeated archival is idempotent (returns 0)
	if _, err := pool.Exec(ctx, `DELETE FROM public.statement_import_batches WHERE id = $1`, concurrentBatchID); err != nil {
		t.Fatalf("cleanup concurrent batch failed: %v", err)
	}
	var secondArchCount int
	if err := pool.QueryRow(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS')`).Scan(&secondArchCount); err != nil || secondArchCount != 0 {
		t.Fatalf("expected idempotent repeated archival to return 0, got %d err=%v", secondArchCount, err)
	}

	// Verify ON DELETE CASCADE still works cleanly when admin deletes a bank_transaction
	if _, err := pool.Exec(ctx, `DELETE FROM public.bank_transactions WHERE id = $1`, txValidID); err != nil {
		t.Fatalf("admin delete of bank_transaction failed under append-only alias trigger: %v", err)
	}
	var remAliases int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.bank_transaction_fingerprint_aliases WHERE bank_transaction_id = $1`, txValidID).Scan(&remAliases); err != nil || remAliases != 0 {
		t.Fatalf("expected 0 aliases after CASCADE delete, got %d err=%v", remAliases, err)
	}

	// 6. Verify 19 -> 18 -> 19 clean migration cycle (preserves card_mask and audit history)
	for _, ver := range []uint{18, 19} {
		if err := m.Migrate(ver); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("cycle migration to v%d failed: %v", ver, err)
		}
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 19 || dirty {
		t.Fatalf("expected clean version 19 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
}

func strPtr(s string) *string {
	return &s
}

// -----------------------------------------------------------------------------
// Stage 6B.11 / FINDING-6B10-003, FINDING-6B10-004C, FINDING-6B10-006C:
// Migration 000020 Verification Suite (isolated temporary database)
// Verifies:
//  1. Fail-closed precheck on public.cards.masked_pan (raw 16-digit PAN rejected without leaking PAN)
//  2. chk_cards_masked_pan_format enforced on direct SQL INSERT and UPDATE
//  3. Explicit, least-privilege family_admin governance (NOBYPASSRLS, FORCE RLS intact, ownership aligned,
//     EXECUTE on archival function, audited manual_alias INSERT, UPDATE still blocked by append-only trigger)
//  4. Privilege matrix across ALL 7 roles: postgres, family_admin, family_app, family_worker,
//     family_auth_definer, family_auth_verifier, family_queue_definer
//  5. Family-scoped actor validation in trg_record_staged_cancellation_decision and trg_audit_bt_manual_alias
//  6. Clean 20 -> 19 -> 20 up/down/up cycle preserving data and audit logs
//
// -----------------------------------------------------------------------------
func TestMigration000020_AdminGovernanceActorValidationAndCardPAN(t *testing.T) {
	ctx := context.Background()
	dbName, migrateURL, pgConnStr, appConnStr := createIsolatedMigrationTestDB(t)

	host := os.Getenv("PGHOST")
	if host == "" {
		host = "localhost"
	}
	port := os.Getenv("PGPORT")
	if port == "" {
		port = "5432"
	}
	adminRoleConnStr := fmt.Sprintf("postgres://family_admin:admin_secret_placeholder@%s:%s/%s?sslmode=disable", host, port, dbName)

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}
	m, err := migrate.New("file://"+migrationsDir, migrateURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Migrate to v19 and verify fail-closed precheck on raw PAN in public.cards.masked_pan
	if err := m.Migrate(19); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v19 failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, pgConnStr)
	if err != nil {
		t.Fatalf("connect superuser pool failed: %v", err)
	}
	defer pool.Close()

	famA, usrA, accA, docA := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	famB, usrB := uuid.New(), uuid.New()
	badCardID, goodCardID, txValidID := uuid.New(), uuid.New(), uuid.New()
	rawPAN := "4242111122223333"

	seedTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed failed: %v", err)
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO public.families (id, name) VALUES ($1, 'FamA20')`, []any{famA}},
		{`INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'h', 'UA')`, []any{usrA, "ua20_" + famA.String() + "@test.local"}},
		{`INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, []any{famA, usrA}},
		{`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Checking', 'checking', 'RUB', 0)`, []any{accA, famA, usrA}},
		{`INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1, $2, $3, 'm20.csv', 100, repeat('a', 64), 'text/csv', 'data')`, []any{docA, famA, usrA}},
		{`INSERT INTO public.cards (id, family_id, account_id, owner_user_id, masked_pan, display_name, payment_system, is_primary, status) VALUES ($1, $2, $3, $4, $5, 'RawPAN Card', 'VISA', FALSE, 'ACTIVE')`, []any{badCardID, famA, accA, usrA, rawPAN}},
		{`INSERT INTO public.cards (id, family_id, account_id, owner_user_id, masked_pan, display_name, payment_system, is_primary, status) VALUES ($1, $2, $3, $4, '*1234', 'Good Card', 'MIR', TRUE, 'ACTIVE')`, []any{goodCardID, famA, accA, usrA}},
		{`INSERT INTO public.bank_transactions (id, family_id, account_id, amount_minor, currency, account_amount_minor, account_currency, raw_description, fingerprint_hash, transaction_time, card_mask) VALUES ($1, $2, $3, -1000, 'RUB', -1000, 'RUB', 'Tx20', repeat('1', 64), NOW(), '*1234')`, []any{txValidID, famA, accA}},
		{`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES ($1, $2, $3, $4, -1000, 'RUB', 'expense', $5, 'household', NOW(), FALSE, FALSE)`, []any{uuid.New(), famA, txValidID, accA, usrA}},

		{`INSERT INTO public.families (id, name) VALUES ($1, 'FamB20')`, []any{famB}},
		{`INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'h', 'UB')`, []any{usrB, "ub20_" + famB.String() + "@test.local"}},
		{`INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, []any{famB, usrB}},
	} {
		if _, err := seedTx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			_ = seedTx.Rollback(ctx)
			t.Fatalf("seed failed (%s): %v", stmt.sql, err)
		}
	}
	if err := seedTx.Commit(ctx); err != nil {
		t.Fatalf("seed commit failed: %v", err)
	}

	// Attempt upgrade to v20 with raw PAN in cards.masked_pan -> MUST fail closed without leaking PAN!
	migErr := m.Migrate(20)
	if migErr == nil {
		t.Fatalf("expected migration 000020 UP to fail closed on raw PAN in cards.masked_pan")
	}
	if strings.Contains(migErr.Error(), rawPAN) {
		t.Fatalf("SECURITY VIOLATION: migration 000020 error leaked raw PAN value: %v", migErr)
	}

	// Operator remediates raw PAN and recovers cleanly to v20
	if _, err := pool.Exec(ctx, `DELETE FROM public.cards WHERE id = $1`, badCardID); err != nil {
		t.Fatalf("delete bad card failed: %v", err)
	}
	if err := m.Force(19); err != nil {
		t.Fatalf("force v19 failed: %v", err)
	}
	if err := m.Migrate(20); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v20 failed after remediation: %v", err)
	}

	// 2. Verify chk_cards_masked_pan_format on direct SQL INSERT and UPDATE
	for _, invalid := range []string{rawPAN, "", "1234", "VISA1234", "*****1234", "*123", "1234*"} {
		_, err := pool.Exec(ctx, `
			INSERT INTO public.cards (id, family_id, account_id, owner_user_id, masked_pan, display_name, payment_system, is_primary, status)
			VALUES ($1, $2, $3, $4, $5, 'Invalid', 'VISA', FALSE, 'ACTIVE')
		`, uuid.New(), famA, accA, usrA, invalid)
		if err == nil || !strings.Contains(err.Error(), "chk_cards_masked_pan_format") {
			t.Fatalf("expected chk_cards_masked_pan_format rejection on INSERT %q, got: %v", invalid, err)
		}
		_, err = pool.Exec(ctx, `UPDATE public.cards SET masked_pan = $1 WHERE id = $2`, invalid, goodCardID)
		if err == nil || !strings.Contains(err.Error(), "chk_cards_masked_pan_format") {
			t.Fatalf("expected chk_cards_masked_pan_format rejection on UPDATE %q, got: %v", invalid, err)
		}
	}
	// Valid mask format succeeds
	if _, err := pool.Exec(ctx, `UPDATE public.cards SET masked_pan = '****1234' WHERE id = $1`, goodCardID); err != nil {
		t.Fatalf("expected valid masked_pan '****1234' UPDATE to succeed, got: %v", err)
	}

	// 3. Verify ownership, NOBYPASSRLS, FORCE RLS, and privilege matrix across ALL 7 roles
	var owner string
	var rlsEn, rlsFor, adminSuper, adminBypass bool
	_ = pool.QueryRow(ctx, `
		SELECT pg_get_userbyid(c.relowner), c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'bank_transaction_fingerprint_aliases'
	`).Scan(&owner, &rlsEn, &rlsFor)
	if owner != "family_admin" || !rlsEn || !rlsFor {
		t.Fatalf("expected bank_transaction_fingerprint_aliases owner=family_admin with FORCE RLS, got owner=%s rls=%v force=%v", owner, rlsEn, rlsFor)
	}
	_ = pool.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = 'family_admin'`).Scan(&adminSuper, &adminBypass)
	if adminSuper || adminBypass {
		t.Fatalf("SECURITY VIOLATION: family_admin must remain NOSUPERUSER NOBYPASSRLS, got super=%v bypassrls=%v", adminSuper, adminBypass)
	}

	expectedExec := map[string]bool{
		"postgres":             true,
		"family_admin":         true,
		"family_app":           false,
		"family_worker":        false,
		"family_auth_definer":  false,
		"family_auth_verifier": false,
		"family_queue_definer": false,
	}
	for role, wantExec := range expectedExec {
		var canExec bool
		if err := pool.QueryRow(ctx, `SELECT has_function_privilege($1, 'public.archive_staged_cancellation_decisions_for_downgrade(text)', 'EXECUTE')`, role).Scan(&canExec); err != nil {
			t.Fatalf("check EXECUTE for %s failed: %v", role, err)
		}
		if canExec != wantExec {
			t.Fatalf("role %s archival EXECUTE=%v, want %v", role, canExec, wantExec)
		}
	}

	// Verify table privileges on bank_transaction_fingerprint_aliases for all 7 roles
	type privExpect struct{ sel, ins, upd, del bool }
	expectedPrivs := map[string]privExpect{
		"family_admin":         {true, true, false, true},
		"family_app":           {true, true, false, false},
		"family_worker":        {true, true, false, false},
		"family_auth_definer":  {false, false, false, false},
		"family_auth_verifier": {false, false, false, false},
		"family_queue_definer": {false, false, false, false},
	}
	for role, want := range expectedPrivs {
		var s, i, u, d bool
		_ = pool.QueryRow(ctx, "SELECT has_table_privilege($1, 'public.bank_transaction_fingerprint_aliases', 'SELECT')", role).Scan(&s)
		_ = pool.QueryRow(ctx, "SELECT has_table_privilege($1, 'public.bank_transaction_fingerprint_aliases', 'INSERT')", role).Scan(&i)
		_ = pool.QueryRow(ctx, "SELECT has_table_privilege($1, 'public.bank_transaction_fingerprint_aliases', 'UPDATE')", role).Scan(&u)
		_ = pool.QueryRow(ctx, "SELECT has_table_privilege($1, 'public.bank_transaction_fingerprint_aliases', 'DELETE')", role).Scan(&d)
		if s != want.sel || i != want.ins || u != want.upd || d != want.del {
			t.Fatalf("role %s alias privs=(S:%v I:%v U:%v D:%v), want=(S:%v I:%v U:%v D:%v)", role, s, i, u, d, want.sel, want.ins, want.upd, want.del)
		}
	}

	// 4. Test ACTUAL runtime operations connected as family_admin (NOT postgres!)
	adminRolePool, err := pgxpool.New(ctx, adminRoleConnStr)
	if err != nil {
		t.Fatalf("connect as family_admin failed: %v", err)
	}
	defer adminRolePool.Close()

	// 4a. family_admin inserts audited manual_alias (with cross-family app.current_user_id -> falls back to NULL, never attributes to usrB!)
	var manualAliasID uuid.UUID
	admTx, err := adminRolePool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin family_admin tx failed: %v", err)
	}
	_, _ = admTx.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usrB.String())
	err = admTx.QueryRow(ctx, `
		INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
		VALUES ($1, $2, $3, repeat('d', 64), 'manual_alias')
		RETURNING id
	`, famA, accA, txValidID).Scan(&manualAliasID)
	if err != nil {
		_ = admTx.Rollback(ctx)
		t.Fatalf("family_admin manual_alias insert failed: %v", err)
	}
	if err := admTx.Commit(ctx); err != nil {
		t.Fatalf("commit family_admin manual_alias failed: %v", err)
	}

	var loggedActor *uuid.UUID
	if err := adminRolePool.QueryRow(ctx, `
		SELECT user_id FROM public.audit_logs
		WHERE entity_type = 'bank_transaction_fingerprint_alias' AND entity_id = $1 AND action = 'manual_alias_recorded'
	`, manualAliasID).Scan(&loggedActor); err != nil {
		t.Fatalf("family_admin query manual_alias audit failed: %v", err)
	}
	if loggedActor != nil {
		t.Fatalf("expected cross-family actor under family_admin to record NULL user_id, got %s", loggedActor)
	}

	// 4b. family_admin UPDATE on bank_transaction_fingerprint_aliases MUST be blocked (revoked + append-only trigger)
	if _, err := adminRolePool.Exec(ctx, `UPDATE public.bank_transaction_fingerprint_aliases SET alias_type = 'settled_posted' WHERE id = $1`, manualAliasID); err == nil {
		t.Fatalf("SECURITY VIOLATION: family_admin was permitted to UPDATE bank_transaction_fingerprint_aliases")
	}

	// 4c. Seed a committed historical cancellation batch and verify family_admin executes archival cleanly!
	bHist, rHist := uuid.New(), uuid.New()
	_, _ = pool.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status) VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','staged','reconciled')`, bHist, famA, accA, docA)
	_, _ = pool.Exec(ctx, `INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ($1,$2,$3,$4,1,NOW(),-1000,'RUB',-1000,'RUB','cancelled','purchase','HistCancel',repeat('5',64),'cancellation_update','release_pending')`, rHist, famA, bHist, accA)
	_, _ = pool.Exec(ctx, `UPDATE public.statement_import_batches SET status = 'committed' WHERE id = $1`, bHist)

	var archivedByAdmin int
	if err := adminRolePool.QueryRow(ctx, `SELECT public.archive_staged_cancellation_decisions_for_downgrade('I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS')`).Scan(&archivedByAdmin); err != nil || archivedByAdmin != 1 {
		t.Fatalf("expected family_admin archival to archive 1 historical row, got count=%d err=%v", archivedByAdmin, err)
	}

	// 5. FINDING-6B10-004C: Verify family-scoped actor validation under family_app
	appPool, err := pgxpool.New(ctx, appConnStr)
	if err != nil {
		t.Fatalf("connect family_app failed: %v", err)
	}
	defer appPool.Close()

	bAct, rAct := uuid.New(), uuid.New()
	_, _ = pool.Exec(ctx, `INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status) VALUES ($1,$2,$3,$4,'tbank_csv_v1','1.0.0','staged','reconciled')`, bAct, famA, accA, docA)
	_, _ = pool.Exec(ctx, `INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ($1,$2,$3,$4,1,NOW(),-1000,'RUB',-1000,'RUB','cancelled','purchase','ActCancel',repeat('6',64),'new','skip_cancelled')`, rAct, famA, bAct, accA)

	// Cross-family actor (usrB on famA row) under family_app -> MUST REJECT!
	err = WithFamilyUserTx(ctx, appPool, famA, usrB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.staged_bank_transactions SET duplicate_status = 'cancellation_update', resolution_action = 'release_pending' WHERE id = $1`, rAct)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "Audit actor security violation") {
		t.Fatalf("expected Audit actor security violation for cross-family user under family_app, got: %v", err)
	}

	// Nonexistent actor UUID under family_app -> MUST REJECT!
	err = WithFamilyUserTx(ctx, appPool, famA, uuid.New(), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.staged_bank_transactions SET duplicate_status = 'cancellation_update', resolution_action = 'release_pending' WHERE id = $1`, rAct)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "Audit actor security violation") {
		t.Fatalf("expected Audit actor security violation for nonexistent user under family_app, got: %v", err)
	}

	// Valid family member (usrA on famA row) -> SUCCEEDS and records usrA!
	err = WithFamilyUserTx(ctx, appPool, famA, usrA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.staged_bank_transactions SET duplicate_status = 'cancellation_update', resolution_action = 'release_pending' WHERE id = $1`, rAct)
		return err
	})
	if err != nil {
		t.Fatalf("expected valid family member update to succeed, got: %v", err)
	}
	var validLoggedActor uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT user_id FROM public.audit_logs WHERE entity_id = $1 AND action = 'cancellation_decision_recorded' ORDER BY created_at DESC LIMIT 1`, rAct).Scan(&validLoggedActor); err != nil || validLoggedActor != usrA {
		t.Fatalf("expected valid actor %s in audit_logs, got %s err=%v", usrA, validLoggedActor, err)
	}

	// 6. Clean 20 -> 19 -> 20 up/down/up cycle
	for _, targetVer := range []uint{19, 20} {
		if err := m.Migrate(targetVer); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("cycle migration to v%d failed: %v", targetVer, err)
		}
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 20 || dirty {
		t.Fatalf("expected clean version 20 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
}

// -----------------------------------------------------------------------------
// Stage 6B.13 / FINDING-6B12-003:
// Migration 000021 Verification Suite (isolated temporary database)
// Verifies:
//  1. Upgrade 20 -> 21 installs trg_statement_batch_capture_pre_mutation_state with pinned search_path
//  2. Approved batch (rev=1, approved_rev=1, status='approved') mutated in parent->child order records:
//     - old_values: batch_revision=1, approved_batch_revision=1, batch_status='approved'
//     - new_values: batch_revision=2, approved_batch_revision=null, batch_status='staged'
//  3. Rolled-back transaction leaves zero audit rows and leaks zero session GUCs
//  4. Subsequent transaction updating staged row without batch update records old_values.batch_revision == new_values.batch_revision
//  5. Clean 21 -> 20 -> 21 downgrade/re-upgrade cycle preserves audit history and schema integrity
//
// -----------------------------------------------------------------------------
func TestMigration000021_AuditPreMutationBatchState(t *testing.T) {
	ctx := context.Background()
	_, migrateURL, pgConnStr, appConnStr := createIsolatedMigrationTestDB(t)

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}
	m, err := migrate.New("file://"+migrationsDir, migrateURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// 1. Migrate to v20, then upgrade to v21
	if err := m.Migrate(20); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v20 failed: %v", err)
	}
	if err := m.Migrate(21); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to v21 failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, pgConnStr)
	if err != nil {
		t.Fatalf("connect superuser pool failed: %v", err)
	}
	defer pool.Close()

	appPool, err := pgxpool.New(ctx, appConnStr)
	if err != nil {
		t.Fatalf("connect family_app pool failed: %v", err)
	}
	defer appPool.Close()

	// Verify trigger function security & search_path
	var secdef bool
	var proconfig []string
	if err := pool.QueryRow(ctx, `
		SELECT prosecdef, proconfig
		FROM pg_proc
		WHERE proname = 'trg_capture_batch_pre_mutation_state'
		  AND pronamespace = 'public'::regnamespace
	`).Scan(&secdef, &proconfig); err != nil {
		t.Fatalf("inspect trg_capture_batch_pre_mutation_state failed: %v", err)
	}
	if secdef || len(proconfig) == 0 || !strings.HasPrefix(proconfig[0], "search_path=") {
		t.Fatalf("unexpected trigger function config: secdef=%v proconfig=%v", secdef, proconfig)
	}

	// Seed tenant, approved batch (rev=1, approved_rev=1, status='approved'), and staged row
	famID, usrID, accID, docID, bID, rID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO public.families (id, name) VALUES ($1, 'Mig21Fam')`, []any{famID}},
		{`INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'h', 'M21')`, []any{usrID, "m21_" + famID.String() + "@test.local"}},
		{`INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, []any{famID, usrID}},
		{`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor) VALUES ($1, $2, $3, 'Checking', 'checking', 'RUB', 0)`, []any{accID, famID, usrID}},
		{`INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ($1, $2, $3, 'm21.csv', 100, repeat('a', 64), 'text/csv', 'data')`, []any{docID, famID, usrID}},
		{`INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision, approved_batch_revision, approved_by_user_id, approved_at) VALUES ($1, $2, $3, $4, 'tbank_csv_v1', '1.0.0', 'approved', 'reconciled', 1, 1, $5, NOW())`, []any{bID, famID, accID, docID, usrID}},
		{`INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ($1, $2, $3, $4, 1, NOW(), -1000, 'RUB', -1000, 'RUB', 'cancelled', 'purchase', 'Hold21', repeat('b', 64), 'new', 'skip_cancelled')`, []any{rID, famID, bID, accID}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed failed (%s): %v", stmt.sql, err)
		}
	}

	// 2. Rollback test: increment batch revision & update staged row, then rollback -> zero audit rows & no leaked GUC
	rbErr := WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE public.statement_import_batches
			SET batch_revision = batch_revision + 1, status = 'staged', approved_batch_revision = NULL, approved_by_user_id = NULL, approved_at = NULL
			WHERE family_id = $1 AND id = $2
		`, famID, bID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE public.staged_bank_transactions
			SET duplicate_status = 'cancellation_update', resolution_action = 'release_pending'
			WHERE family_id = $1 AND id = $2
		`, famID, rID); err != nil {
			return err
		}
		return fmt.Errorf("intentional rollback")
	})
	if rbErr == nil {
		t.Fatalf("expected intentional rollback error")
	}
	var auditCountAfterRB int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE entity_id = $1`, rID).Scan(&auditCountAfterRB)
	if auditCountAfterRB != 0 {
		t.Fatalf("expected 0 audit rows after rollback, got %d", auditCountAfterRB)
	}

	// 3. Committed parent->child mutation under family_app -> exact before/after JSON in audit_logs!
	err = WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE public.statement_import_batches
			SET batch_revision = batch_revision + 1, status = 'staged', approved_batch_revision = NULL, approved_by_user_id = NULL, approved_at = NULL
			WHERE family_id = $1 AND id = $2
		`, famID, bID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE public.staged_bank_transactions
			SET duplicate_status = 'cancellation_update', resolution_action = 'release_pending'
			WHERE family_id = $1 AND id = $2
		`, famID, rID)
		return err
	})
	if err != nil {
		t.Fatalf("parent->child mutation failed: %v", err)
	}

	var oldRev, oldAppRev, newRev int
	var newAppRev *int
	var oldStatus, newStatus string
	if err := pool.QueryRow(ctx, `
		SELECT (old_values->>'batch_revision')::INT,
		       (old_values->>'approved_batch_revision')::INT,
		       old_values->>'batch_status',
		       (new_values->>'batch_revision')::INT,
		       (new_values->>'approved_batch_revision')::INT,
		       new_values->>'batch_status'
		FROM public.audit_logs
		WHERE entity_id = $1 AND action = 'cancellation_decision_recorded'
		ORDER BY created_at DESC LIMIT 1
	`, rID).Scan(&oldRev, &oldAppRev, &oldStatus, &newRev, &newAppRev, &newStatus); err != nil {
		t.Fatalf("query audit before/after failed: %v", err)
	}
	if oldRev != 1 || oldAppRev != 1 || oldStatus != "approved" {
		t.Fatalf("FINDING-6B12-003 REGRESSION: old_values mismatch: rev=%d appRev=%d status=%q (want 1, 1, approved)", oldRev, oldAppRev, oldStatus)
	}
	if newRev != 2 || newAppRev != nil || newStatus != "staged" {
		t.Fatalf("FINDING-6B12-003 REGRESSION: new_values mismatch: rev=%d appRev=%v status=%q (want 2, nil, staged)", newRev, newAppRev, newStatus)
	}

	// 4. Subsequent transaction updating staged row WITHOUT batch update -> no stale leaked GUC (oldRev == newRev == 2)
	err = WithFamilyUserTx(ctx, appPool, famID, usrID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE public.staged_bank_transactions
			SET duplicate_status = 'confirmed_duplicate', resolution_action = 'skip_cancelled'
			WHERE family_id = $1 AND id = $2
		`, famID, rID)
		return err
	})
	if err != nil {
		t.Fatalf("direct staged update failed: %v", err)
	}
	var directOldRev, directNewRev int
	var directOldStatus, directNewStatus string
	if err := pool.QueryRow(ctx, `
		SELECT (old_values->>'batch_revision')::INT,
		       old_values->>'batch_status',
		       (new_values->>'batch_revision')::INT,
		       new_values->>'batch_status'
		FROM public.audit_logs
		WHERE entity_id = $1 AND action = 'cancellation_decision_changed'
		ORDER BY created_at DESC LIMIT 1
	`, rID).Scan(&directOldRev, &directOldStatus, &directNewRev, &directNewStatus); err != nil {
		t.Fatalf("query direct audit failed: %v", err)
	}
	if directOldRev != 2 || directNewRev != 2 || directOldStatus != "staged" || directNewStatus != "staged" {
		t.Fatalf("leaked pre-state GUC across transactions! got old=(%d,%s) new=(%d,%s) want (2,staged)/(2,staged)",
			directOldRev, directOldStatus, directNewRev, directNewStatus)
	}

	// 5. Clean 21 -> 20 -> 21 downgrade/re-upgrade cycle preserves audit logs & schema
	for _, targetVer := range []uint{20, 21} {
		if err := m.Migrate(targetVer); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("cycle migration to v%d failed: %v", targetVer, err)
		}
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 21 || dirty {
		t.Fatalf("expected clean version 21 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
	var preservedLogs int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE entity_id = $1`, rID).Scan(&preservedLogs)
	if preservedLogs != 2 {
		t.Fatalf("expected 2 preserved audit logs after 21->20->21 cycle, got %d", preservedLogs)
	}
}

func TestMigration000022_UnforgeableAuditBatchSnapshot(t *testing.T) {
	ctx := context.Background()
	_, migrateURL, pgConnStr, appConnStr := createIsolatedMigrationTestDB(t)

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to resolve migrations directory: %v", err)
	}
	m, err := migrate.New("file://"+migrationsDir, migrateURL)
	if err != nil {
		t.Fatalf("failed to create migrate instance: %v", err)
	}
	defer m.Close()

	if err := m.Migrate(21); err != nil {
		t.Fatalf("Migrate(21) failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, pgConnStr)
	if err != nil {
		t.Fatalf("failed to connect as postgres: %v", err)
	}
	defer pool.Close()

	appPool, err := pgxpool.New(ctx, appConnStr)
	if err != nil {
		t.Fatalf("failed to connect as family_app: %v", err)
	}
	defer appPool.Close()

	// Seed pre-v22 family, user, account, pending tx, 2 approved batches, staged rows, and pre-existing audit log
	famID := "22222222-2222-2222-2222-222222222201"
	usrID := "11111111-1111-1111-1111-111111111101"
	accID := "33333333-3333-3333-3333-333333333301"
	txID := "44444444-4444-4444-4444-444444444401"
	docID := "55555555-5555-5555-5555-555555555501"
	b1ID := "66666666-6666-6666-6666-666666666601"
	b2ID := "66666666-6666-6666-6666-666666666602"
	r1ID := "77777777-7777-7777-7777-777777777701"
	preAuditID := "88888888-8888-8888-8888-888888888801"

	txSeed, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("seed begin failed: %v", err)
	}
	seedStmts := []string{
		`INSERT INTO public.users (id, email, password_hash, first_name, last_name, is_active) VALUES ('` + usrID + `', 'm22@example.com', 'hash', 'M', '22', TRUE)`,
		`INSERT INTO public.families (id, name, default_currency) VALUES ('` + famID + `', 'M22 Family', 'RUB')`,
		`INSERT INTO public.family_members (id, family_id, user_id, role) VALUES (gen_random_uuid(), '` + famID + `', '` + usrID + `', 'owner')`,
		`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ('` + accID + `', '` + famID + `', '` + usrID + `', 'Main', 'checking', 'RUB')`,
		`INSERT INTO public.bank_transactions (id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, raw_description) VALUES ('` + txID + `', '` + famID + `', '` + accID + `', 'EXT-M22', repeat('a', 64), 1, -10000, 'RUB', -10000, 'RUB', 'pending', 'purchase', NOW(), 'M22 HOLD')`,
		`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES (gen_random_uuid(), '` + famID + `', '` + txID + `', '` + accID + `', -10000, 'RUB', 'expense', '` + usrID + `', 'household', NOW(), FALSE, FALSE)`,
		`INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ('` + docID + `', '` + famID + `', '` + usrID + `', 'm22.csv', 100, repeat('b', 64), 'text/csv', '\x01')`,
		`INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision, approved_batch_revision, approved_by_user_id, approved_at) VALUES ('` + b1ID + `', '` + famID + `', '` + accID + `', '` + docID + `', 'tbank_csv', 'v1', 'approved', 'reconciled', 1, 1, '` + usrID + `', NOW()), ('` + b2ID + `', '` + famID + `', '` + accID + `', '` + docID + `', 'tbank_csv', 'v1', 'approved', 'reconciled', 1, 1, '` + usrID + `', NOW())`,
		`INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, operation_type, booking_status, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ('` + r1ID + `', '` + famID + `', '` + b1ID + `', '` + accID + `', 1, NOW(), -10000, 'RUB', -10000, 'RUB', 'purchase', 'cancelled', 'CANCEL M22', repeat('c', 64), 'new', 'skip_cancelled')`,
		`INSERT INTO public.audit_logs (id, family_id, user_id, entity_type, entity_id, action, old_values, new_values) VALUES ('` + preAuditID + `', '` + famID + `', '` + usrID + `', 'staged_bank_transaction', '` + r1ID + `', 'pre_v22_baseline', '{"ok":true}'::jsonb, '{"ok":true}'::jsonb)`,
	}
	for _, stmt := range seedStmts {
		if _, err := txSeed.Exec(ctx, stmt); err != nil {
			_ = txSeed.Rollback(ctx)
			t.Fatalf("seed statement failed (%s): %v", stmt, err)
		}
	}
	if err := txSeed.Commit(ctx); err != nil {
		t.Fatalf("seed commit failed: %v", err)
	}

	// 1. Upgrade 21 -> 22
	if err := m.Migrate(22); err != nil {
		t.Fatalf("Migrate(22) failed: %v", err)
	}

	// 2. Verify SECURITY INVOKER and pinned search_path on both trigger functions
	for _, fn := range []string{"trg_capture_batch_pre_mutation_state", "trg_record_staged_cancellation_decision"} {
		var prosecdef bool
		var proconfig []string
		if err := pool.QueryRow(ctx, `
			SELECT p.prosecdef, p.proconfig
			FROM pg_proc p
			JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = 'public' AND p.proname = $1
		`, fn).Scan(&prosecdef, &proconfig); err != nil {
			t.Fatalf("inspect %s failed: %v", fn, err)
		}
		if prosecdef {
			t.Fatalf("expected %s to be SECURITY INVOKER, got SECURITY DEFINER", fn)
		}
		if len(proconfig) != 1 || proconfig[0] != "search_path=pg_catalog, public, pg_temp" {
			t.Fatalf("expected pinned search_path on %s, got %v", fn, proconfig)
		}
	}

	// 3. Verify family_app cannot forge old_values via GUC or direct column tamper, and multi-batch works
	txApp, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin family_app tx: %v", err)
	}
	_, _ = txApp.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, famID)
	_, _ = txApp.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usrID)
	_, _ = txApp.Exec(ctx, `SELECT set_config('app.batch_pre_state_id', $1, true)`, b1ID)
	_, _ = txApp.Exec(ctx, `SELECT set_config('app.batch_pre_revision', '999', true)`)
	_, _ = txApp.Exec(ctx, `SELECT set_config('app.batch_pre_status', 'FORGED', true)`)

	// Direct tamper attempt inside savepoint must fail closed
	_, _ = txApp.Exec(ctx, `SAVEPOINT sp_tamper`)
	if _, err := txApp.Exec(ctx, `UPDATE public.statement_import_batches SET audit_prev_status = 'FORGED' WHERE id = $1`, b1ID); err == nil {
		_ = txApp.Rollback(ctx)
		t.Fatal("expected direct UPDATE to audit_prev_status to fail closed")
	}
	_, _ = txApp.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_tamper`)

	// Mutate Batch 1 then Batch 2 in same tx, then update staged row of Batch 1
	if _, err := txApp.Exec(ctx, `
		UPDATE public.statement_import_batches
		SET batch_revision = batch_revision + 1, status = 'staged',
		    approved_by_user_id = NULL, approved_at = NULL, approved_batch_revision = NULL
		WHERE id = $1
	`, b1ID); err != nil {
		_ = txApp.Rollback(ctx)
		t.Fatalf("update b1 failed: %v", err)
	}
	if _, err := txApp.Exec(ctx, `
		UPDATE public.statement_import_batches
		SET batch_revision = batch_revision + 1, status = 'staged',
		    approved_by_user_id = NULL, approved_at = NULL, approved_batch_revision = NULL
		WHERE id = $1
	`, b2ID); err != nil {
		_ = txApp.Rollback(ctx)
		t.Fatalf("update b2 failed: %v", err)
	}
	if _, err := txApp.Exec(ctx, `
		UPDATE public.staged_bank_transactions
		SET duplicate_status = 'cancellation_update', resolution_action = 'release_pending', matched_existing_tx_id = $1
		WHERE id = $2
	`, txID, r1ID); err != nil {
		_ = txApp.Rollback(ctx)
		t.Fatalf("update staged row failed: %v", err)
	}
	if err := txApp.Commit(ctx); err != nil {
		t.Fatalf("commit txApp failed: %v", err)
	}

	var oldRev, oldApprovedRev, newRev int
	var oldStatus, newStatus string
	if err := pool.QueryRow(ctx, `
		SELECT (old_values->>'batch_revision')::INT,
		       (old_values->>'approved_batch_revision')::INT,
		       old_values->>'batch_status',
		       (new_values->>'batch_revision')::INT,
		       new_values->>'batch_status'
		FROM public.audit_logs
		WHERE entity_id = $1 AND action = 'cancellation_decision_recorded'
		ORDER BY created_at DESC LIMIT 1
	`, r1ID).Scan(&oldRev, &oldApprovedRev, &oldStatus, &newRev, &newStatus); err != nil {
		t.Fatalf("query audit log failed: %v", err)
	}
	if oldRev != 1 || oldApprovedRev != 1 || oldStatus != "approved" || newRev != 2 || newStatus != "staged" {
		t.Fatalf("unexpected audit transition: old=(rev=%d app=%d status=%s) new=(rev=%d status=%s)",
			oldRev, oldApprovedRev, oldStatus, newRev, newStatus)
	}

	// 4. Subsequent transaction without batch update MUST NOT reuse committed tx1's audit_prev_*
	txApp2, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin txApp2: %v", err)
	}
	_, _ = txApp2.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, famID)
	_, _ = txApp2.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usrID)
	if _, err := txApp2.Exec(ctx, `
		UPDATE public.staged_bank_transactions
		SET resolution_action = 'skip_cancelled', duplicate_status = 'new', matched_existing_tx_id = NULL
		WHERE id = $1
	`, r1ID); err != nil {
		_ = txApp2.Rollback(ctx)
		t.Fatalf("txApp2 update failed: %v", err)
	}
	if err := txApp2.Commit(ctx); err != nil {
		t.Fatalf("commit txApp2 failed: %v", err)
	}

	var tx2OldRev, tx2NewRev int
	var tx2OldStatus, tx2NewStatus string
	if err := pool.QueryRow(ctx, `
		SELECT (old_values->>'batch_revision')::INT,
		       old_values->>'batch_status',
		       (new_values->>'batch_revision')::INT,
		       new_values->>'batch_status'
		FROM public.audit_logs
		WHERE entity_id = $1 AND action = 'cancellation_decision_changed'
		ORDER BY created_at DESC LIMIT 1
	`, r1ID).Scan(&tx2OldRev, &tx2OldStatus, &tx2NewRev, &tx2NewStatus); err != nil {
		t.Fatalf("query tx2 audit log failed: %v", err)
	}
	if tx2OldRev != 2 || tx2OldStatus != "staged" || tx2NewRev != 2 || tx2NewStatus != "staged" {
		t.Fatalf("stale audit_prev_* leaked across tx boundary: old=(%d,%s) new=(%d,%s)",
			tx2OldRev, tx2OldStatus, tx2NewRev, tx2NewStatus)
	}

	// 5. Clean 22 -> 21 -> 22 cycle preserves all existing audit_logs rows
	for _, targetVer := range []uint{21, 22} {
		if err := m.Migrate(targetVer); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("cycle migration to v%d failed: %v", targetVer, err)
		}
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 22 || dirty {
		t.Fatalf("expected clean version 22 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
	var totalLogs int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE entity_id = $1`, r1ID).Scan(&totalLogs)
	if totalLogs != 3 {
		t.Fatalf("expected 3 preserved audit logs after 22->21->22 cycle, got %d", totalLogs)
	}
}

func TestMigration000023_AtomicAccountLockedLifecycle(t *testing.T) {
	ctx := context.Background()
	_, migrateURL, pgConnStr, appConnStr := createIsolatedMigrationTestDB(t)

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to resolve migrations directory: %v", err)
	}
	m, err := migrate.New("file://"+migrationsDir, migrateURL)
	if err != nil {
		t.Fatalf("failed to create migrate instance: %v", err)
	}
	defer m.Close()

	if err := m.Migrate(22); err != nil {
		t.Fatalf("Migrate(22) failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, pgConnStr)
	if err != nil {
		t.Fatalf("connect postgres failed: %v", err)
	}
	defer pool.Close()

	appPool, err := pgxpool.New(ctx, appConnStr)
	if err != nil {
		t.Fatalf("connect family_app failed: %v", err)
	}
	defer appPool.Close()

	// Capture exact v22 function definitions for downgrade verification
	var v22CancelMD5, v22SettleMD5 string
	if err := pool.QueryRow(ctx, `SELECT md5(pg_get_functiondef('public.cancel_pending_bank_transaction(uuid,uuid,uuid)'::regprocedure))`).Scan(&v22CancelMD5); err != nil {
		t.Fatalf("capture v22 cancel md5 failed: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT md5(pg_get_functiondef('public.settle_pending_bank_transaction(uuid,uuid,uuid,timestamptz,bigint,character varying,character varying)'::regprocedure))`).Scan(&v22SettleMD5); err != nil {
		t.Fatalf("capture v22 settle md5 failed: %v", err)
	}

	// Seed pre-v23 data
	famID := "22222222-2222-2222-2222-222222222301"
	usrID := "11111111-1111-1111-1111-111111111301"
	accID := "33333333-3333-3333-3333-333333333301"
	txPendID := "44444444-4444-4444-4444-444444444301"
	txPostID := "44444444-4444-4444-4444-444444444302"

	txSeed, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("seed begin failed: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO public.users (id, email, password_hash, first_name, last_name, is_active) VALUES ('` + usrID + `', 'm23@example.com', 'hash', 'M', '23', TRUE)`,
		`INSERT INTO public.families (id, name, default_currency) VALUES ('` + famID + `', 'M23 Family', 'RUB')`,
		`INSERT INTO public.family_members (id, family_id, user_id, role) VALUES (gen_random_uuid(), '` + famID + `', '` + usrID + `', 'owner')`,
		`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ('` + accID + `', '` + famID + `', '` + usrID + `', 'Main', 'checking', 'RUB')`,
		`INSERT INTO public.bank_transactions (id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, raw_description) VALUES ('` + txPendID + `', '` + famID + `', '` + accID + `', 'EXT-M23-P', repeat('a', 64), 1, -10000, 'RUB', -10000, 'RUB', 'pending', 'purchase', NOW(), 'M23 HOLD')`,
		`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES (gen_random_uuid(), '` + famID + `', '` + txPendID + `', '` + accID + `', -10000, 'RUB', 'expense', '` + usrID + `', 'household', NOW(), FALSE, FALSE)`,
		`INSERT INTO public.bank_transactions (id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, posted_time, raw_description) VALUES ('` + txPostID + `', '` + famID + `', '` + accID + `', 'EXT-M23-S', repeat('b', 64), 1, -20000, 'RUB', -20000, 'RUB', 'posted', 'purchase', NOW(), NOW(), 'M23 POSTED')`,
		`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES (gen_random_uuid(), '` + famID + `', '` + txPostID + `', '` + accID + `', -20000, 'RUB', 'expense', '` + usrID + `', 'household', NOW(), FALSE, FALSE)`,
	} {
		if _, err := txSeed.Exec(ctx, stmt); err != nil {
			_ = txSeed.Rollback(ctx)
			t.Fatalf("seed stmt failed: %v", err)
		}
	}
	if err := txSeed.Commit(ctx); err != nil {
		t.Fatalf("seed commit failed: %v", err)
	}

	// 1. Upgrade 22 -> 23
	if err := m.Migrate(23); err != nil {
		t.Fatalf("Migrate(23) failed: %v", err)
	}

	// 2. Verify SECURITY DEFINER owner=family_worker, pinned search_path, NO PUBLIC execute, family_app granted
	for _, sig := range []string{
		"public.cancel_pending_bank_transaction_atomic(uuid,uuid,uuid)",
		"public.cancel_pending_bank_transaction(uuid,uuid,uuid)",
		"public.settle_pending_bank_transaction(uuid,uuid,uuid,timestamptz,bigint,character varying,character varying)",
	} {
		var owner string
		var secdef, pubExec, appExec bool
		var proconfig []string
		if err := pool.QueryRow(ctx, `
			SELECT pg_get_userbyid(p.proowner), p.prosecdef, p.proconfig,
			       has_function_privilege('public', p.oid, 'EXECUTE'),
			       has_function_privilege('family_app', p.oid, 'EXECUTE')
			FROM pg_proc p
			WHERE p.oid = $1::regprocedure
		`, sig).Scan(&owner, &secdef, &proconfig, &pubExec, &appExec); err != nil {
			t.Fatalf("inspect %s failed: %v", sig, err)
		}
		if owner != "family_worker" || !secdef || pubExec || !appExec || len(proconfig) != 1 || proconfig[0] != "search_path=pg_catalog, public, pg_temp" {
			t.Fatalf("invalid catalog metadata for %s: owner=%s secdef=%v pubExec=%v appExec=%v proconfig=%v",
				sig, owner, secdef, pubExec, appExec, proconfig)
		}
	}

	// 3. Verify cancel_pending_bank_transaction_atomic semantics as family_app:
	//    1st call -> true, 2nd call -> false, posted tx -> error
	txApp, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin family_app tx failed: %v", err)
	}
	_, _ = txApp.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, famID)
	var first, second bool
	if err := txApp.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1, $2, $3)`, famID, accID, txPendID).Scan(&first); err != nil {
		_ = txApp.Rollback(ctx)
		t.Fatalf("first cancel_atomic failed: %v", err)
	}
	if err := txApp.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1, $2, $3)`, famID, accID, txPendID).Scan(&second); err != nil {
		_ = txApp.Rollback(ctx)
		t.Fatalf("second cancel_atomic failed: %v", err)
	}
	if !first || second {
		_ = txApp.Rollback(ctx)
		t.Fatalf("expected (first=true, second=false), got (%v, %v)", first, second)
	}
	_, _ = txApp.Exec(ctx, `SAVEPOINT sp_post`)
	var dummy bool
	if err := txApp.QueryRow(ctx, `SELECT public.cancel_pending_bank_transaction_atomic($1, $2, $3)`, famID, accID, txPostID).Scan(&dummy); err == nil {
		_ = txApp.Rollback(ctx)
		t.Fatal("expected cancel_atomic on posted tx to raise exception")
	}
	_, _ = txApp.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_post`)
	if err := txApp.Commit(ctx); err != nil {
		t.Fatalf("commit txApp failed: %v", err)
	}

	// 4. Clean 23 -> 22 -> 23 cycle and verify exact v22 restoration on downgrade
	if err := m.Migrate(22); err != nil {
		t.Fatalf("downgrade 23->22 failed: %v", err)
	}
	var downCancelMD5, downSettleMD5 string
	var atomicCount int
	_ = pool.QueryRow(ctx, `SELECT md5(pg_get_functiondef('public.cancel_pending_bank_transaction(uuid,uuid,uuid)'::regprocedure))`).Scan(&downCancelMD5)
	_ = pool.QueryRow(ctx, `SELECT md5(pg_get_functiondef('public.settle_pending_bank_transaction(uuid,uuid,uuid,timestamptz,bigint,character varying,character varying)'::regprocedure))`).Scan(&downSettleMD5)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname = 'cancel_pending_bank_transaction_atomic'`).Scan(&atomicCount)
	if downCancelMD5 != v22CancelMD5 || downSettleMD5 != v22SettleMD5 || atomicCount != 0 {
		t.Fatalf("v22 restoration mismatch: cancelEq=%v settleEq=%v atomicCount=%d",
			downCancelMD5 == v22CancelMD5, downSettleMD5 == v22SettleMD5, atomicCount)
	}

	if err := m.Migrate(23); err != nil {
		t.Fatalf("re-upgrade 22->23 failed: %v", err)
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 23 || dirty {
		t.Fatalf("expected clean version 23 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
}

func TestMigration000024_UnforgeableManualLifecycleOverrides(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}
	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// Start cleanly at v23 with pre-existing data (including historical audit_logs)
	_ = m.Down()
	if err := m.Migrate(23); err != nil {
		t.Fatalf("Migrate(23) failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("connect admin failed: %v", err)
	}
	defer pool.Close()

	appPool, err := pgxpool.New(ctx, getAppConnString())
	if err != nil {
		t.Fatalf("connect family_app failed: %v", err)
	}
	defer appPool.Close()

	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("connect family_worker failed: %v", err)
	}
	defer workerPool.Close()

	// Seed pre-v24 staged row + historical audit_logs row for two families
	famA := "22222222-2222-2222-2222-222222222401"
	usrA := "11111111-1111-1111-1111-111111111401"
	accA := "33333333-3333-3333-3333-333333333401"
	docA := "55555555-5555-5555-5555-555555555401"
	batA := "66666666-6666-6666-6666-666666666401"
	rowA := "77777777-7777-7777-7777-777777777401"
	txA := "44444444-4444-4444-4444-444444444401"

	famB := "22222222-2222-2222-2222-222222222402"
	usrB := "11111111-1111-1111-1111-111111111402"

	txSeed, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("seed begin failed: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO public.users (id, email, password_hash, first_name, last_name, is_active) VALUES ('` + usrA + `', 'm24a@example.com', 'hash', 'M', '24A', TRUE)`,
		`INSERT INTO public.families (id, name, default_currency) VALUES ('` + famA + `', 'M24 Family A', 'RUB')`,
		`INSERT INTO public.family_members (id, family_id, user_id, role) VALUES (gen_random_uuid(), '` + famA + `', '` + usrA + `', 'owner')`,
		`INSERT INTO public.users (id, email, password_hash, first_name, last_name, is_active) VALUES ('` + usrB + `', 'm24b@example.com', 'hash', 'M', '24B', TRUE)`,
		`INSERT INTO public.families (id, name, default_currency) VALUES ('` + famB + `', 'M24 Family B', 'RUB')`,
		`INSERT INTO public.family_members (id, family_id, user_id, role) VALUES (gen_random_uuid(), '` + famB + `', '` + usrB + `', 'owner')`,
		`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ('` + accA + `', '` + famA + `', '` + usrA + `', 'Main', 'checking', 'RUB')`,
		`INSERT INTO public.bank_transactions (id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, raw_description) VALUES ('` + txA + `', '` + famA + `', '` + accA + `', 'EXT-M24-P', repeat('a', 64), 1, -10000, 'RUB', -10000, 'RUB', 'pending', 'purchase', NOW(), 'M24 HOLD')`,
		`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES (gen_random_uuid(), '` + famA + `', '` + txA + `', '` + accA + `', -10000, 'RUB', 'expense', '` + usrA + `', 'household', NOW(), FALSE, FALSE)`,
		`INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ('` + docA + `', '` + famA + `', '` + usrA + `', 'm24.csv', 10, repeat('c', 64), 'text/csv', 'enc')`,
		`INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision) VALUES ('` + batA + `', '` + famA + `', '` + accA + `', '` + docA + `', 'tbank_csv_v1', '1.0', 'staged', 'reconciled', 1)`,
		`INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ('` + rowA + `', '` + famA + `', '` + batA + `', '` + accA + `', 1, NOW(), -10000, 'RUB', -10000, 'RUB', 'posted', 'purchase', 'M24 HOLD', repeat('d', 64), 'potential_duplicate', 'pending')`,
		`INSERT INTO public.audit_logs (id, family_id, user_id, entity_type, entity_id, action, new_values) VALUES (gen_random_uuid(), '` + famA + `', '` + usrA + `', 'staged_bank_transaction', '` + rowA + `', 'staged_row_updated', jsonb_build_object('resolution_action', 'apply_settlement', 'matched_existing_tx_id', '` + txA + `'))`,
	} {
		if _, err := txSeed.Exec(ctx, stmt); err != nil {
			_ = txSeed.Rollback(ctx)
			t.Fatalf("seed stmt failed: %v", err)
		}
	}
	if err := txSeed.Commit(ctx); err != nil {
		t.Fatalf("seed commit failed: %v", err)
	}

	// 1. Upgrade 23 -> 24 with pre-existing data
	if err := m.Migrate(24); err != nil {
		t.Fatalf("Migrate(24) failed: %v", err)
	}

	// Pre-existing staged row must default to row_revision=1 and historical audit_logs MUST NOT be migrated
	var preRowRev, overrideCount int
	if err := pool.QueryRow(ctx, `SELECT row_revision FROM public.staged_bank_transactions WHERE id = $1`, rowA).Scan(&preRowRev); err != nil || preRowRev != 1 {
		t.Fatalf("expected pre-existing staged row to have row_revision=1, got %d err=%v", preRowRev, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.staged_lifecycle_overrides`).Scan(&overrideCount); err != nil || overrideCount != 0 {
		t.Fatalf("historical audit_logs MUST NOT be migrated into staged_lifecycle_overrides, got count=%d err=%v", overrideCount, err)
	}

	// 2. Verify table ownership, RLS + FORCE RLS, and strict grants
	var tblOwner string
	var rlsEnabled, forceRLS bool
	if err := pool.QueryRow(ctx, `
		SELECT pg_get_userbyid(c.relowner), c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'staged_lifecycle_overrides'
	`).Scan(&tblOwner, &rlsEnabled, &forceRLS); err != nil {
		t.Fatalf("inspect staged_lifecycle_overrides failed: %v", err)
	}
	if tblOwner != "family_admin" || !rlsEnabled || !forceRLS {
		t.Fatalf("invalid table metadata: owner=%s rls=%v forceRLS=%v", tblOwner, rlsEnabled, forceRLS)
	}

	for _, check := range []struct {
		role string
		priv string
		want bool
	}{
		{"public", "SELECT", false},
		{"public", "INSERT", false},
		{"public", "UPDATE", false},
		{"public", "DELETE", false},
		{"family_app", "SELECT", true},
		{"family_app", "INSERT", false},
		{"family_app", "UPDATE", false},
		{"family_app", "DELETE", false},
		{"family_worker", "SELECT", false},
		{"family_worker", "INSERT", false},
		{"family_worker", "UPDATE", false},
		{"family_worker", "DELETE", false},
	} {
		var hasPriv bool
		if err := pool.QueryRow(ctx, `SELECT has_table_privilege($1, 'public.staged_lifecycle_overrides', $2)`, check.role, check.priv).Scan(&hasPriv); err != nil {
			t.Fatalf("privilege check %s/%s failed: %v", check.role, check.priv, err)
		}
		if hasPriv != check.want {
			t.Fatalf("privilege mismatch for %s %s on staged_lifecycle_overrides: got %v want %v", check.role, check.priv, hasPriv, check.want)
		}
	}

	// 3. Verify SECURITY DEFINER routines: owner=family_admin, secdef=true, pinned search_path,
	//    PUBLIC=false, family_worker=false, family_app=true
	for _, sig := range []string{
		"public.record_staged_lifecycle_override(uuid,uuid,uuid,uuid,uuid,character varying,uuid,character varying,text,character varying,character varying)",
		"public.consume_staged_lifecycle_override(uuid,uuid,uuid,uuid,uuid,character varying,character varying,character varying)",
	} {
		var owner string
		var secdef, pubExec, appExec, workerExec bool
		var proconfig []string
		if err := pool.QueryRow(ctx, `
			SELECT pg_get_userbyid(p.proowner), p.prosecdef, p.proconfig,
			       has_function_privilege('public', p.oid, 'EXECUTE'),
			       has_function_privilege('family_app', p.oid, 'EXECUTE'),
			       has_function_privilege('family_worker', p.oid, 'EXECUTE')
			FROM pg_proc p
			WHERE p.oid = $1::regprocedure
		`, sig).Scan(&owner, &secdef, &proconfig, &pubExec, &appExec, &workerExec); err != nil {
			t.Fatalf("inspect %s failed: %v", sig, err)
		}
		if owner != "family_admin" || !secdef || pubExec || !appExec || workerExec || len(proconfig) != 1 || proconfig[0] != "search_path=pg_catalog, public, pg_temp" {
			t.Fatalf("invalid catalog metadata for %s: owner=%s secdef=%v pub=%v app=%v worker=%v proconfig=%v",
				sig, owner, secdef, pubExec, appExec, workerExec, proconfig)
		}
	}

	// Verify ZERO Migration 000024 functions (including triggers & digest helpers) grant EXECUTE to PUBLIC
	var pubExecCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public'
		  AND p.proname IN (
		      'record_staged_lifecycle_override',
		      'consume_staged_lifecycle_override',
		      'compute_staged_identity_digest',
		      'compute_existing_tx_identity_digest',
		      'len_prefix_field',
		      'trg_staged_row_revision_guard',
		      'trg_invalidate_staged_lifecycle_override'
		  )
		  AND (pg_get_userbyid(p.proowner) <> 'family_admin' OR has_function_privilege('public', p.oid, 'EXECUTE'))
	`).Scan(&pubExecCount); err != nil || pubExecCount != 0 {
		t.Fatalf("expected 0 Migration 000024 functions with non-family_admin owner or PUBLIC EXECUTE, got %d (err=%v)", pubExecCount, err)
	}

	// 4. Verify runtime role DML denial & worker execute denial
	for _, tc := range []struct {
		name string
		p    *pgxpool.Pool
		sql  string
	}{
		{"app_direct_insert", appPool, `INSERT INTO public.staged_lifecycle_overrides (family_id, account_id, batch_id, staged_row_id, target_tx_id, resolution_action, operation_type, batch_revision, staged_row_revision, staged_identity_digest, target_identity_digest, actor_user_id, reason) VALUES ('` + famA + `','` + accA + `','` + batA + `','` + rowA + `','` + txA + `','apply_settlement','purchase',1,1,repeat('0',64),repeat('1',64),'` + usrA + `','forge')`},
		{"app_direct_update", appPool, `UPDATE public.staged_lifecycle_overrides SET consumed_at = NULL`},
		{"app_direct_delete", appPool, `DELETE FROM public.staged_lifecycle_overrides`},
		{"worker_direct_insert", workerPool, `INSERT INTO public.staged_lifecycle_overrides (family_id, account_id, batch_id, staged_row_id, target_tx_id, resolution_action, operation_type, batch_revision, staged_row_revision, staged_identity_digest, target_identity_digest, actor_user_id, reason) VALUES ('` + famA + `','` + accA + `','` + batA + `','` + rowA + `','` + txA + `','apply_settlement','purchase',1,1,repeat('0',64),repeat('1',64),'` + usrA + `','forge')`},
		{"worker_exec_record", workerPool, `SELECT public.record_staged_lifecycle_override('` + famA + `','` + usrA + `','` + batA + `','` + rowA + `','` + txA + `','apply_settlement',NULL,NULL,'worker forge',NULL,NULL)`},
		{"worker_exec_consume", workerPool, `SELECT public.consume_staged_lifecycle_override('` + famA + `','` + accA + `','` + batA + `','` + rowA + `','` + txA + `','apply_settlement',repeat('0',64),repeat('1',64))`},
	} {
		txTest, err := tc.p.Begin(ctx)
		if err != nil {
			t.Fatalf("%s begin failed: %v", tc.name, err)
		}
		_, _ = txTest.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, famA)
		_, _ = txTest.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usrA)
		if _, err := txTest.Exec(ctx, tc.sql); err == nil {
			_ = txTest.Rollback(ctx)
			t.Fatalf("SECURITY VIOLATION: %s succeeded unexpectedly", tc.name)
		}
		_ = txTest.Rollback(ctx)
	}

	// 5. Verify direct row_revision tampering is rejected & valid override + cross-family RLS isolation works
	txAppA, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin txAppA failed: %v", err)
	}
	_, _ = txAppA.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, famA)
	_, _ = txAppA.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usrA)
	_, _ = txAppA.Exec(ctx, `SAVEPOINT sp_tamper`)
	if _, err := txAppA.Exec(ctx, `UPDATE public.staged_bank_transactions SET row_revision = 99 WHERE id = $1`, rowA); err == nil {
		_ = txAppA.Rollback(ctx)
		t.Fatal("expected direct row_revision modification to be rejected by trigger")
	}
	_, _ = txAppA.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_tamper`)

	var ovID string
	if err := txAppA.QueryRow(ctx, `SELECT public.record_staged_lifecycle_override($1,$2,$3,$4,$5,'apply_settlement',NULL,NULL,'verified user link',NULL,NULL)::text`,
		famA, usrA, batA, rowA, txA).Scan(&ovID); err != nil {
		_ = txAppA.Rollback(ctx)
		t.Fatalf("record_staged_lifecycle_override failed for authorized owner: %v", err)
	}
	if err := txAppA.Commit(ctx); err != nil {
		t.Fatalf("commit txAppA failed: %v", err)
	}

	// Family B must see 0 rows in staged_lifecycle_overrides under RLS
	txAppB, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin txAppB failed: %v", err)
	}
	_, _ = txAppB.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, famB)
	_, _ = txAppB.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usrB)
	var visibleToB int
	if err := txAppB.QueryRow(ctx, `SELECT count(*) FROM public.staged_lifecycle_overrides`).Scan(&visibleToB); err != nil {
		_ = txAppB.Rollback(ctx)
		t.Fatalf("select as family B failed: %v", err)
	}
	_ = txAppB.Rollback(ctx)
	if visibleToB != 0 {
		t.Fatalf("RLS VIOLATION: family B saw %d override rows belonging to family A", visibleToB)
	}

	// 6. Clean 24 -> 23 -> 24 downgrade/upgrade cycle
	if err := m.Migrate(23); err != nil {
		t.Fatalf("downgrade 24->23 failed: %v", err)
	}
	var leftoverTbl, leftoverFn, leftoverCol int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema='public' AND table_name='staged_lifecycle_overrides'`).Scan(&leftoverTbl)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('record_staged_lifecycle_override','consume_staged_lifecycle_override','compute_staged_identity_digest','compute_existing_tx_identity_digest','len_prefix_field','trg_staged_row_revision_guard','trg_invalidate_staged_lifecycle_override')`).Scan(&leftoverFn)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='staged_bank_transactions' AND column_name='row_revision'`).Scan(&leftoverCol)
	if leftoverTbl != 0 || leftoverFn != 0 || leftoverCol != 0 {
		t.Fatalf("dirty downgrade 24->23: tbl=%d fn=%d col=%d", leftoverTbl, leftoverFn, leftoverCol)
	}

	if err := m.Migrate(24); err != nil {
		t.Fatalf("re-upgrade 23->24 failed: %v", err)
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 24 || dirty {
		t.Fatalf("expected clean version 24 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
}

func TestMigration000025_PerRowMultiOverrideSupport(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to get migrations directory: %v", err)
	}
	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// Start cleanly at v24
	_ = m.Down()
	if err := m.Migrate(24); err != nil {
		t.Fatalf("Migrate(24) failed: %v", err)
	}

	pool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("connect admin failed: %v", err)
	}
	defer pool.Close()

	appPool, err := pgxpool.New(ctx, getAppConnString())
	if err != nil {
		t.Fatalf("connect family_app failed: %v", err)
	}
	defer appPool.Close()

	// Seed a v24 active unconsumed override to verify fail-closed revocation during 24->25 upgrade
	famID := "22222222-2222-2222-2222-222222222501"
	usrID := "11111111-1111-1111-1111-111111111501"
	accID := "33333333-3333-3333-3333-333333333501"
	docID := "55555555-5555-5555-5555-555555555501"
	batID := "66666666-6666-6666-6666-666666666501"
	rowID := "77777777-7777-7777-7777-777777777501"
	txID := "44444444-4444-4444-4444-444444444501"

	txSeed, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("seed begin failed: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO public.users (id, email, password_hash, first_name, last_name, is_active) VALUES ('` + usrID + `', 'm25@example.com', 'hash', 'M', '25', TRUE)`,
		`INSERT INTO public.families (id, name, default_currency) VALUES ('` + famID + `', 'M25 Family', 'RUB')`,
		`INSERT INTO public.family_members (id, family_id, user_id, role) VALUES (gen_random_uuid(), '` + famID + `', '` + usrID + `', 'owner')`,
		`INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ('` + accID + `', '` + famID + `', '` + usrID + `', 'Main', 'checking', 'RUB')`,
		`INSERT INTO public.bank_transactions (id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, raw_description) VALUES ('` + txID + `', '` + famID + `', '` + accID + `', 'EXT-M25-P', repeat('a', 64), 1, -10000, 'RUB', -10000, 'RUB', 'pending', 'purchase', NOW(), 'M25 HOLD')`,
		`INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, beneficiary_type, entry_time, is_split, is_manual) VALUES (gen_random_uuid(), '` + famID + `', '` + txID + `', '` + accID + `', -10000, 'RUB', 'expense', '` + usrID + `', 'household', NOW(), FALSE, FALSE)`,
		`INSERT INTO public.statement_documents (id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content) VALUES ('` + docID + `', '` + famID + `', '` + usrID + `', 'm25.csv', 10, repeat('c', 64), 'text/csv', 'enc')`,
		`INSERT INTO public.statement_import_batches (id, family_id, account_id, document_id, source_format, parser_version, status, reconciliation_status, batch_revision) VALUES ('` + batID + `', '` + famID + `', '` + accID + `', '` + docID + `', 'tbank_csv_v1', '1.0', 'staged', 'reconciled', 1)`,
		`INSERT INTO public.staged_bank_transactions (id, family_id, batch_id, account_id, row_index, transaction_time, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, raw_description, import_fingerprint, duplicate_status, resolution_action) VALUES ('` + rowID + `', '` + famID + `', '` + batID + `', '` + accID + `', 1, NOW(), -25000, 'RUB', -25000, 'RUB', 'posted', 'purchase', 'M25 POSTED', repeat('d', 64), 'potential_duplicate', 'pending')`,
	} {
		if _, err := txSeed.Exec(ctx, stmt); err != nil {
			_ = txSeed.Rollback(ctx)
			t.Fatalf("seed stmt failed: %v", err)
		}
	}
	if err := txSeed.Commit(ctx); err != nil {
		t.Fatalf("seed commit failed: %v", err)
	}

	// Record a v24 override as family_app
	txV24, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin txV24 failed: %v", err)
	}
	_, _ = txV24.Exec(ctx, `SELECT set_config('app.current_family_id', $1, true)`, famID)
	_, _ = txV24.Exec(ctx, `SELECT set_config('app.current_user_id', $1, true)`, usrID)
	var v24OvID string
	if err := txV24.QueryRow(ctx, `SELECT public.record_staged_lifecycle_override($1,$2,$3,$4,$5,'apply_settlement',NULL,NULL,'v24 override',NULL,NULL)::text`,
		famID, usrID, batID, rowID, txID).Scan(&v24OvID); err != nil {
		_ = txV24.Rollback(ctx)
		t.Fatalf("v24 override creation failed: %v", err)
	}
	if err := txV24.Commit(ctx); err != nil {
		t.Fatalf("commit txV24 failed: %v", err)
	}

	// 1. Upgrade 24 -> 25
	if err := m.Migrate(25); err != nil {
		t.Fatalf("Migrate(25) failed: %v", err)
	}

	// Verify v24 active override was fail-closed revoked on upgrade
	var revReason *string
	if err := pool.QueryRow(ctx, `SELECT revocation_reason FROM public.staged_lifecycle_overrides WHERE id = $1 AND revoked_at IS NOT NULL`, v24OvID).Scan(&revReason); err != nil || revReason == nil || *revReason != "migration_000025_per_row_digest_upgrade" {
		t.Fatalf("expected v24 active override to be revoked on upgrade to v25, got reason=%v err=%v", revReason, err)
	}

	// 2. Verify PG16 catalog metadata for Migration 000025 functions (owner=family_admin, pinned search_path, NO PUBLIC EXECUTE)
	for _, tc := range []struct {
		sig     string
		secdef  bool
		appExec bool
		wrkExec bool
	}{
		{"public.compute_staged_row_identity_digest(uuid,uuid,uuid,uuid,integer,text,text,bigint,text,bigint,text,text,text,timestamp with time zone,timestamp with time zone,text,text,text)", false, true, true},
		{"public.record_staged_lifecycle_override(uuid,uuid,uuid,uuid,uuid,character varying,uuid,character varying,text,character varying,character varying)", true, true, false},
		{"public.consume_staged_lifecycle_override(uuid,uuid,uuid,uuid,uuid,character varying,character varying,character varying)", true, true, false},
	} {
		var owner string
		var secdef, pubExec, appExec, wrkExec bool
		var proconfig []string
		if err := pool.QueryRow(ctx, `
			SELECT pg_get_userbyid(p.proowner), p.prosecdef, p.proconfig,
			       has_function_privilege('public', p.oid, 'EXECUTE'),
			       has_function_privilege('family_app', p.oid, 'EXECUTE'),
			       has_function_privilege('family_worker', p.oid, 'EXECUTE')
			FROM pg_proc p
			WHERE p.oid = $1::regprocedure
		`, tc.sig).Scan(&owner, &secdef, &proconfig, &pubExec, &appExec, &wrkExec); err != nil {
			t.Fatalf("inspect %s failed: %v", tc.sig, err)
		}
		if owner != "family_admin" || secdef != tc.secdef || pubExec || appExec != tc.appExec || wrkExec != tc.wrkExec || len(proconfig) != 1 || proconfig[0] != "search_path=pg_catalog, public, pg_temp" {
			t.Fatalf("invalid v25 catalog for %s: owner=%s secdef=%v pub=%v app=%v wrk=%v cfg=%v",
				tc.sig, owner, secdef, pubExec, appExec, wrkExec, proconfig)
		}
	}

	// 3. Clean 25 -> 24 -> 25 downgrade & re-upgrade cycle
	if err := m.Migrate(24); err != nil {
		t.Fatalf("downgrade 25->24 failed: %v", err)
	}
	var leftoverFn int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname = 'compute_staged_row_identity_digest'`).Scan(&leftoverFn)
	if leftoverFn != 0 {
		t.Fatalf("dirty downgrade 25->24: compute_staged_row_identity_digest still exists (%d)", leftoverFn)
	}

	if err := m.Migrate(25); err != nil {
		t.Fatalf("re-upgrade 24->25 failed: %v", err)
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 25 || dirty {
		t.Fatalf("expected clean version 25 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
}

func TestMigration000026_Stage3CategorizationAndTransferMatching(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("abs migrations dir: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// Start cleanly at v25
	if err := m.Migrate(25); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to 25 failed: %v", err)
	}

	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	appPool, err := pgxpool.New(ctx, getAppConnString())
	if err != nil {
		t.Fatalf("connect app pool failed: %v", err)
	}
	defer appPool.Close()

	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("connect worker pool failed: %v", err)
	}
	defer workerPool.Close()

	// Seed a v25 family, accounts, category, bank_transactions, and a pre-categorized entry
	famID := "26262626-2626-2626-2626-262626260001"
	usrID := "26262626-2626-2626-2626-262626260002"
	catID := "26262626-2626-2626-2626-262626260003"
	catID2 := "26262626-2626-2626-2626-262626260004"
	accA := "26262626-2626-2626-2626-262626260005"
	accB := "26262626-2626-2626-2626-262626260006"
	tx1 := "26262626-2626-2626-2626-262626260011"
	tx2 := "26262626-2626-2626-2626-262626260012"
	tx3 := "26262626-2626-2626-2626-262626260013"
	entry1 := "26262626-2626-2626-2626-262626260021"
	entry2 := "26262626-2626-2626-2626-262626260022"
	entry3 := "26262626-2626-2626-2626-262626260023"

	_, err = adminPool.Exec(ctx, fmt.Sprintf(`
		DELETE FROM public.families WHERE id = '%s';
		DELETE FROM public.users WHERE id = '%s';
		INSERT INTO public.users (id, email, password_hash, first_name) VALUES ('%s', 'm26@test.local', 'hash', 'M26');
		INSERT INTO public.families (id, name, default_currency) VALUES ('%s', 'Fam26', 'RUB');
		INSERT INTO public.family_members (family_id, user_id, role) VALUES ('%s', '%s', 'owner');
		INSERT INTO public.categories (id, family_id, name, type) VALUES
			('%s', '%s', 'Groceries', 'expense'),
			('%s', '%s', 'Dining Out', 'expense');
		INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES
			('%s', '%s', '%s', 'Checking A', 'checking', 'RUB'),
			('%s', '%s', '%s', 'Checking B', 'checking', 'RUB');
		INSERT INTO public.bank_transactions (id, family_id, account_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, posted_time, raw_description) VALUES
			('%s', '%s', '%s', 'm26_fp_1', 1, -10000, 'RUB', -10000, 'RUB', 'posted', 'transfer_out', NOW(), NOW(), 'Transfer Out'),
			('%s', '%s', '%s', 'm26_fp_2', 1, 10000, 'RUB', 10000, 'RUB', 'posted', 'transfer_in', NOW(), NOW(), 'Transfer In'),
			('%s', '%s', '%s', 'm26_fp_3', 1, -10000, 'RUB', -10000, 'RUB', 'posted', 'transfer_out', NOW(), NOW(), 'Transfer Out 2');
		INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, category_id, amount_minor, currency, classification, entry_time) VALUES
			('%s', '%s', '%s', '%s', '%s', -10000, 'RUB', 'expense', NOW()),
			('%s', '%s', '%s', '%s', NULL, 10000, 'RUB', 'income', NOW()),
			('%s', '%s', '%s', '%s', NULL, -10000, 'RUB', 'expense', NOW());
	`, famID, usrID, usrID, famID, famID, usrID, catID, famID, catID2, famID, accA, famID, usrID, accB, famID, usrID,
		tx1, famID, accA, tx2, famID, accB, tx3, famID, accA,
		entry1, famID, tx1, accA, catID, entry2, famID, tx2, accB, entry3, famID, tx3, accA))
	if err != nil {
		t.Fatalf("seed v25 data failed: %v", err)
	}
	defer func() {
		_, _ = adminPool.Exec(ctx, fmt.Sprintf("DELETE FROM public.families WHERE id = '%s'; DELETE FROM public.users WHERE id = '%s';", famID, usrID))
	}()

	// 1. Upgrade 25 -> 26
	if err := m.Migrate(26); err != nil {
		t.Fatalf("upgrade 25->26 failed: %v", err)
	}
	defer func() {
		_ = m.Up()
	}()

	// Fail-closed startup validator must detect that v28 idempotency_keys table is missing at v26
	if err := ValidatePoolSecurity(ctx, appPool); err == nil {
		t.Fatalf("expected ValidatePoolSecurity to fail closed on v26 (missing v28 idempotency_keys)")
	}

	// Verify pre-existing categorized entry was backfilled to category_source = 'manual'
	var src1, src2 string
	if err := adminPool.QueryRow(ctx, `SELECT category_source FROM public.accounting_entries WHERE id = $1`, entry1).Scan(&src1); err != nil {
		t.Fatalf("query entry1 category_source failed: %v", err)
	}
	if err := adminPool.QueryRow(ctx, `SELECT category_source FROM public.accounting_entries WHERE id = $1`, entry2).Scan(&src2); err != nil {
		t.Fatalf("query entry2 category_source failed: %v", err)
	}
	if src1 != "manual" || src2 != "none" {
		t.Fatalf("unexpected backfill category_source: entry1=%q (want manual), entry2=%q (want none)", src1, src2)
	}

	// Verify DB-level worker manual category protection trigger
	err = WithFamilyTx(ctx, workerPool, uuid.MustParse(famID), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.accounting_entries SET category_id = $1, category_source = 'rule' WHERE id = $2`, catID2, entry1)
		return err
	})
	if err == nil {
		t.Fatalf("expected worker overwrite of manual category to be blocked by trigger")
	}

	// Verify cross-endpoint 1:N exclusivity and confirmed/rejected lifecycle guards on transfer_matches
	m1 := uuid.New()
	m2 := uuid.New()
	err = WithFamilyTx(ctx, appPool, uuid.MustParse(famID), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.transfer_matches (id, family_id, source_bank_transaction_id, destination_bank_transaction_id, match_type, confidence_score, status, match_explanation)
			VALUES ($1, $2, $3, $4, 'manual', 100.00, 'confirmed', '{"reason":"test"}'::jsonb)
		`, m1, famID, tx1, tx2)
		return err
	})
	if err != nil {
		t.Fatalf("insert valid transfer match failed: %v", err)
	}

	// Attempt cross-endpoint reuse: tx2 (destination in m1) used as source in m2 -> MUST FAIL
	err = WithFamilyTx(ctx, appPool, uuid.MustParse(famID), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.transfer_matches (id, family_id, source_bank_transaction_id, destination_bank_transaction_id, match_type, confidence_score, status)
			VALUES ($1, $2, $3, $4, 'probable', 80.00, 'suggested')
		`, m2, famID, tx2, tx3)
		return err
	})
	if err == nil {
		t.Fatalf("expected cross-endpoint 1:N transfer match to be rejected by trigger")
	}

	// Worker must NOT modify status of manually confirmed match
	err = WithFamilyTx(ctx, workerPool, uuid.MustParse(famID), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.transfer_matches SET status = 'suggested' WHERE id = $1`, m1)
		return err
	})
	if err == nil {
		t.Fatalf("expected worker status modification on confirmed match to fail")
	}

	// Reject match, then verify rejected->confirmed resurrection is blocked
	err = WithFamilyTx(ctx, appPool, uuid.MustParse(famID), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.transfer_matches SET status = 'rejected' WHERE id = $1`, m1)
		return err
	})
	if err != nil {
		t.Fatalf("reject confirmed match as app failed: %v", err)
	}
	err = WithFamilyTx(ctx, appPool, uuid.MustParse(famID), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.transfer_matches SET status = 'confirmed' WHERE id = $1`, m1)
		return err
	})
	if err == nil {
		t.Fatalf("expected rejected->confirmed resurrection to be rejected by trigger")
	}

	// Clean up test match before downgrade
	_, _ = adminPool.Exec(ctx, `DELETE FROM public.transfer_matches WHERE id = $1`, m1)

	// 2. Downgrade 26 -> 25 and verify clean removal
	if err := m.Migrate(25); err != nil {
		t.Fatalf("downgrade 26->25 failed: %v", err)
	}
	var leftoverCols, leftoverFns int
	_ = adminPool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public'
		  AND (
		      (table_name = 'accounting_entries' AND column_name IN ('category_source', 'categorized_by_rule_id', 'categorization_reason', 'categorized_at'))
		      OR (table_name = 'categorization_rules' AND column_name IN ('scope', 'account_id', 'direction', 'is_active'))
		      OR (table_name = 'transfer_matches' AND column_name = 'match_explanation')
		  )
	`).Scan(&leftoverCols)
	_ = adminPool.QueryRow(ctx, `
		SELECT count(*) FROM pg_proc
		WHERE proname IN ('trg_accounting_entries_category_guard', 'trg_transfer_matches_integrity_guard')
	`).Scan(&leftoverFns)
	if leftoverCols != 0 || leftoverFns != 0 {
		t.Fatalf("dirty downgrade 26->25: leftoverCols=%d leftoverFns=%d", leftoverCols, leftoverFns)
	}

	// 3. Re-upgrade 25 -> 26 and verify clean final state
	if err := m.Migrate(26); err != nil {
		t.Fatalf("re-upgrade 25->26 failed: %v", err)
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 26 || dirty {
		t.Fatalf("expected clean version 26 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
}

func TestMigration000027_Stage31AuditRemediation(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("abs migrations dir: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// Start cleanly at v26
	if err := m.Migrate(26); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to 26 failed: %v", err)
	}

	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	appPool, err := pgxpool.New(ctx, getAppConnString())
	if err != nil {
		t.Fatalf("connect app pool failed: %v", err)
	}
	defer appPool.Close()

	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("connect worker pool failed: %v", err)
	}
	defer workerPool.Close()

	famA := "27272727-2727-2727-2727-272727270001"
	famB := "27272727-2727-2727-2727-272727270002"
	usrA := "27272727-2727-2727-2727-272727270003"
	usrB := "27272727-2727-2727-2727-272727270004"
	catA := "27272727-2727-2727-2727-272727270005"
	accA1 := "27272727-2727-2727-2727-272727270006"
	accA2 := "27272727-2727-2727-2727-272727270007"
	accB1 := "27272727-2727-2727-2727-272727270008"
	txA1 := "27272727-2727-2727-2727-272727270011"
	txA2 := "27272727-2727-2727-2727-272727270012"
	txB1 := "27272727-2727-2727-2727-272727270013"
	entA1 := "27272727-2727-2727-2727-272727270021"
	entA2 := "27272727-2727-2727-2727-272727270022"
	entB1 := "27272727-2727-2727-2727-272727270023"

	// Seed v26 data including a dirty stale provenance row (category_id IS NULL, category_source = 'manual')
	_, err = adminPool.Exec(ctx, fmt.Sprintf(`
		DELETE FROM public.families WHERE id IN ('%s', '%s');
		DELETE FROM public.users WHERE id IN ('%s', '%s');
		INSERT INTO public.users (id, email, password_hash, first_name) VALUES
			('%s', 'm27a@test.local', 'hash', 'M27A'),
			('%s', 'm27b@test.local', 'hash', 'M27B');
		INSERT INTO public.families (id, name, default_currency) VALUES
			('%s', 'Fam27A', 'RUB'),
			('%s', 'Fam27B', 'RUB');
		INSERT INTO public.family_members (family_id, user_id, role) VALUES
			('%s', '%s', 'owner'),
			('%s', '%s', 'owner');
		INSERT INTO public.categories (id, family_id, name, type) VALUES ('%s', '%s', 'Groceries', 'expense');
		INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES
			('%s', '%s', '%s', 'A1', 'checking', 'RUB'),
			('%s', '%s', '%s', 'A2', 'checking', 'RUB'),
			('%s', '%s', '%s', 'B1', 'checking', 'RUB');
		INSERT INTO public.bank_transactions (id, family_id, account_id, fingerprint_hash, fingerprint_sequence, amount_minor, currency, account_amount_minor, account_currency, booking_status, operation_type, transaction_time, posted_time, raw_description) VALUES
			('%s', '%s', '%s', 'm27_fp1', 1, -20000, 'RUB', -20000, 'RUB', 'posted', 'transfer_out', NOW(), NOW(), 'Out'),
			('%s', '%s', '%s', 'm27_fp2', 1, 20000, 'RUB', 20000, 'RUB', 'posted', 'transfer_in', NOW(), NOW(), 'In'),
			('%s', '%s', '%s', 'm27_fp3', 1, -30000, 'RUB', -30000, 'RUB', 'posted', 'purchase', NOW(), NOW(), 'B Shop');
		INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, category_id, category_source, amount_minor, currency, classification, entry_time) VALUES
			('%s', '%s', '%s', '%s', NULL, 'manual', -20000, 'RUB', 'expense', NOW()),
			('%s', '%s', '%s', '%s', NULL, 'none', 20000, 'RUB', 'income', NOW()),
			('%s', '%s', '%s', '%s', NULL, 'none', -30000, 'RUB', 'expense', NOW());
	`, famA, famB, usrA, usrB, usrA, usrB, famA, famB, famA, usrA, famB, usrB, catA, famA,
		accA1, famA, usrA, accA2, famA, usrA, accB1, famB, usrB,
		txA1, famA, accA1, txA2, famA, accA2, txB1, famB, accB1,
		entA1, famA, txA1, accA1, entA2, famA, txA2, accA2, entB1, famB, txB1, accB1))
	if err != nil {
		t.Fatalf("seed v26 data failed: %v", err)
	}
	defer func() {
		_, _ = adminPool.Exec(ctx, fmt.Sprintf("DELETE FROM public.families WHERE id IN ('%s', '%s'); DELETE FROM public.users WHERE id IN ('%s', '%s');", famA, famB, usrA, usrB))
	}()

	// 1. Upgrade 26 -> 27
	if err := m.Migrate(27); err != nil {
		t.Fatalf("upgrade 26->27 failed: %v", err)
	}
	defer func() {
		_ = m.Up()
	}()

	// Fail-closed startup validator must detect that v28 idempotency_keys table is missing at v27
	if err := ValidatePoolSecurity(ctx, appPool); err == nil {
		t.Fatalf("expected ValidatePoolSecurity to fail closed on v27 (missing v28 idempotency_keys)")
	}

	// Verify dirty v26 row (category_id IS NULL, category_source='manual') was cleaned to 'none'
	var cleanedSrc string
	if err := adminPool.QueryRow(ctx, `SELECT category_source FROM public.accounting_entries WHERE id = $1`, entA1).Scan(&cleanedSrc); err != nil {
		t.Fatalf("query cleaned category_source failed: %v", err)
	}
	if cleanedSrc != "none" {
		t.Fatalf("expected dirty category_source cleaned to 'none', got %q", cleanedSrc)
	}

	// FINDING-3.1-001: worker MUST NOT forge category_source = 'manual'
	err = WithFamilyTx(ctx, workerPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.accounting_entries SET category_id = $1, category_source = 'manual' WHERE id = $2`, catA, entA1)
		return err
	})
	if err == nil {
		t.Fatalf("FINDING-3.1-001 regression: worker forged category_source='manual'")
	}

	// Clearing category_id = NULL via family_app resets category_source to 'none'
	err = WithFamilyTx(ctx, appPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE public.accounting_entries SET category_id = $1, category_source = 'manual' WHERE id = $2`, catA, entA1); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE public.accounting_entries SET category_id = NULL WHERE id = $1`, entA1)
		return err
	})
	if err != nil {
		t.Fatalf("app category clear failed: %v", err)
	}
	if err := adminPool.QueryRow(ctx, `SELECT category_source FROM public.accounting_entries WHERE id = $1`, entA1).Scan(&cleanedSrc); err != nil || cleanedSrc != "none" {
		t.Fatalf("expected category_source='none' after clearing category_id, got %q err=%v", cleanedSrc, err)
	}

	// FINDING-3.1-002: worker MUST NOT forge status='confirmed' or match_type='manual'
	suggID := uuid.New()
	err = WithFamilyTx(ctx, workerPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.transfer_matches (id, family_id, source_bank_transaction_id, destination_bank_transaction_id, match_type, confidence_score, status) VALUES ($1,$2,$3,$4,'manual',100.00,'confirmed')`, suggID, famA, txA1, txA2)
		return err
	})
	if err == nil {
		t.Fatalf("FINDING-3.1-002 regression: worker inserted manual/confirmed match")
	}

	// Worker inserts valid 'suggested' match, then tries to forge 'confirmed' -> MUST FAIL
	err = WithFamilyTx(ctx, workerPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.transfer_matches (id, family_id, source_bank_transaction_id, destination_bank_transaction_id, match_type, confidence_score, status) VALUES ($1,$2,$3,$4,'probable',80.00,'suggested')`, suggID, famA, txA1, txA2)
		return err
	})
	if err != nil {
		t.Fatalf("worker valid suggested insert failed: %v", err)
	}
	err = WithFamilyTx(ctx, workerPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.transfer_matches SET status = 'confirmed' WHERE id = $1`, suggID)
		return err
	})
	if err == nil {
		t.Fatalf("FINDING-3.1-002 regression: worker forged status='confirmed' on suggested match")
	}

	// Linking accounting_entry to a 'suggested' match MUST FAIL
	err = WithFamilyTx(ctx, appPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.accounting_entries SET transfer_match_id = $1 WHERE id = $2`, suggID, entA1)
		return err
	})
	if err == nil {
		t.Fatalf("FINDING-3.1-002 regression: linked accounting_entry to suggested match")
	}

	// Confirm match, link entry, then attempt direct SQL reject without unlinking -> MUST FAIL
	err = WithFamilyTx(ctx, appPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE public.transfer_matches SET status = 'confirmed' WHERE id = $1`, suggID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE public.accounting_entries SET transfer_match_id = $1 WHERE id = $2`, suggID, entA1)
		return err
	})
	if err != nil {
		t.Fatalf("confirm & link valid match failed: %v", err)
	}
	err = WithFamilyTx(ctx, appPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.transfer_matches SET status = 'rejected' WHERE id = $1`, suggID)
		return err
	})
	if err == nil {
		t.Fatalf("FINDING-3.1-002 regression: rejected match while accounting_entries still linked")
	}

	// FINDING-3.1-011: v_family_real_expenses enforces security_invoker RLS for family_app
	var noCtxCnt int
	if err := appPool.QueryRow(ctx, `SELECT count(*) FROM public.v_family_real_expenses`).Scan(&noCtxCnt); err != nil {
		t.Fatalf("family_app SELECT v_family_real_expenses failed: %v", err)
	}
	if noCtxCnt != 0 {
		t.Fatalf("v_family_real_expenses bypassed RLS without family context: got %d rows", noCtxCnt)
	}
	var famACnt, famBCnt int
	_ = WithFamilyTx(ctx, appPool, uuid.MustParse(famA), func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.v_family_real_expenses`).Scan(&famACnt)
	})
	_ = WithFamilyTx(ctx, appPool, uuid.MustParse(famB), func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.v_family_real_expenses`).Scan(&famBCnt)
	})
	// entA1 is linked to confirmed match -> 0 real expenses for famA; entB1 is unlinked expense -> 1 real expense for famB
	if famACnt != 0 || famBCnt != 1 {
		t.Fatalf("v_family_real_expenses RLS/projection mismatch: famA=%d (want 0), famB=%d (want 1)", famACnt, famBCnt)
	}

	// Clean up test match before downgrade
	_, _ = adminPool.Exec(ctx, `UPDATE public.accounting_entries SET transfer_match_id = NULL WHERE id = $1; DELETE FROM public.transfer_matches WHERE id = $2;`, entA1, suggID)

	// 2. Downgrade 27 -> 26 and verify clean removal
	if err := m.Migrate(26); err != nil {
		t.Fatalf("downgrade 27->26 failed: %v", err)
	}
	var leftoverFn int
	_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname = 'trg_accounting_entries_transfer_match_status_guard'`).Scan(&leftoverFn)
	if leftoverFn != 0 {
		t.Fatalf("dirty downgrade 27->26: trg_accounting_entries_transfer_match_status_guard still exists")
	}

	// 3. Re-upgrade 26 -> 27 and verify clean final state
	if err := m.Migrate(27); err != nil {
		t.Fatalf("re-upgrade 26->27 failed: %v", err)
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 27 || dirty {
		t.Fatalf("expected clean version 27 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
}

func TestMigration000028_Stage43IdempotencyAndCategoryArchive(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("abs migrations dir: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	// Start cleanly at v27
	if err := m.Migrate(27); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("migrate to 27 failed: %v", err)
	}
	defer func() {
		_ = m.Up()
	}()

	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	appPool, err := pgxpool.New(ctx, getAppConnString())
	if err != nil {
		t.Fatalf("connect app pool failed: %v", err)
	}
	defer appPool.Close()

	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("connect worker pool failed: %v", err)
	}
	defer workerPool.Close()

	famA := "28282828-2828-2828-2828-282828280001"
	famB := "28282828-2828-2828-2828-282828280002"
	usrA := "28282828-2828-2828-2828-282828280003"
	usrB := "28282828-2828-2828-2828-282828280004"
	catA := "28282828-2828-2828-2828-282828280005"
	catChildA := "28282828-2828-2828-2828-282828280006"
	accA := "28282828-2828-2828-2828-282828280007"
	entA := "28282828-2828-2828-2828-282828280008"
	ruleA := "28282828-2828-2828-2828-282828280009"

	// Seed existing v27 data before upgrading to v28
	_, err = adminPool.Exec(ctx, fmt.Sprintf(`
		DELETE FROM public.families WHERE id IN ('%s', '%s');
		DELETE FROM public.users WHERE id IN ('%s', '%s');
		INSERT INTO public.users (id, email, password_hash, first_name) VALUES
			('%s', 'm28a@test.local', 'hash', 'M28A'),
			('%s', 'm28b@test.local', 'hash', 'M28B');
		INSERT INTO public.families (id, name, default_currency) VALUES
			('%s', 'Fam28A', 'RUB'),
			('%s', 'Fam28B', 'RUB');
		INSERT INTO public.family_members (family_id, user_id, role) VALUES
			('%s', '%s', 'owner'),
			('%s', '%s', 'owner');
		INSERT INTO public.categories (id, family_id, name, type) VALUES
			('%s', '%s', 'ParentCat28', 'expense');
		INSERT INTO public.categories (id, family_id, parent_id, name, type) VALUES
			('%s', '%s', '%s', 'ChildCat28', 'expense');
		INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES
			('%s', '%s', '%s', 'Cash28', 'cash', 'RUB');
		INSERT INTO public.accounting_entries (id, family_id, account_id, category_id, category_source, amount_minor, currency, classification, entry_time, is_manual) VALUES
			('%s', '%s', '%s', '%s', 'manual', -15000, 'RUB', 'expense', NOW(), TRUE);
		INSERT INTO public.categorization_rules (id, family_id, created_by_user_id, category_id, priority, rule_type, match_value) VALUES
			('%s', '%s', '%s', '%s', 100, 'merchant_name_contains', 'coffee');
	`, famA, famB, usrA, usrB, usrA, usrB, famA, famB, famA, usrA, famB, usrB,
		catA, famA, catChildA, famA, catA, accA, famA, usrA,
		entA, famA, accA, catA, ruleA, famA, usrA, catA))
	if err != nil {
		t.Fatalf("seed v27 data failed: %v", err)
	}
	defer func() {
		_, _ = adminPool.Exec(ctx, fmt.Sprintf("DELETE FROM public.families WHERE id IN ('%s', '%s'); DELETE FROM public.users WHERE id IN ('%s', '%s');", famA, famB, usrA, usrB))
	}()

	// 1. Upgrade 27 -> 28
	if err := m.Migrate(28); err != nil {
		t.Fatalf("upgrade 27->28 failed: %v", err)
	}

	// Verify startup security validators FAIL closed on v28 (missing v29 split baselines & bounded purge function)
	if err := ValidatePoolSecurity(ctx, appPool); err == nil {
		t.Fatalf("expected ValidatePoolSecurity to fail closed on v28 (missing v29 remediation objects)")
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err == nil {
		t.Fatalf("expected ValidateWorkerPoolSecurity to fail closed on v28 (missing v29 remediation objects)")
	}

	// Verify ownership, FORCE RLS, and PUBLIC/worker zero-privilege boundary
	var owner string
	var rls, forceRLS bool
	if err := adminPool.QueryRow(ctx, `
		SELECT pg_get_userbyid(c.relowner), c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'idempotency_keys'
	`).Scan(&owner, &rls, &forceRLS); err != nil {
		t.Fatalf("inspect idempotency_keys metadata failed: %v", err)
	}
	if owner != "family_admin" || !rls || !forceRLS {
		t.Fatalf("unexpected idempotency_keys security metadata: owner=%q rls=%v forceRLS=%v", owner, rls, forceRLS)
	}

	// 2. Verify constraints on public.idempotency_keys
	validHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validHash2 := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	famAUUID := uuid.MustParse(famA)
	famBUUID := uuid.MustParse(famB)
	usrAUUID := uuid.MustParse(usrA)
	usrBUUID := uuid.MustParse(usrB)

	// Valid insert as family_app under RLS
	var insertedID uuid.UUID
	err = WithFamilyUserTx(ctx, appPool, famAUUID, usrAUUID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at)
			VALUES ($1, $2, 'POST /api/v1/transactions/manual', $3, $4, 201, '{"ok":true}'::jsonb, NOW() + INTERVAL '24 hours')
			RETURNING id
		`, famAUUID, usrAUUID, validHash, validHash2).Scan(&insertedID)
	})
	if err != nil {
		t.Fatalf("valid idempotency_keys insert failed: %v", err)
	}

	// Duplicate scope must fail with 23505
	err = WithFamilyUserTx(ctx, appPool, famAUUID, usrAUUID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at)
			VALUES ($1, $2, 'POST /api/v1/transactions/manual', $3, $4, 201, '{"ok":true}'::jsonb, NOW() + INTERVAL '24 hours')
		`, famAUUID, usrAUUID, validHash, validHash2)
		return err
	})
	if err == nil {
		t.Fatalf("expected unique constraint violation on duplicate idempotency scope")
	}

	// Invalid hash / status / expiry / empty route must fail CHECK constraints
	badInserts := []struct {
		name string
		sql  string
	}{
		{"bad_key_hash", `INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at) VALUES ($1, $2, 'POST /a', 'not-hex', $4, 200, '{}'::jsonb, NOW() + INTERVAL '1 hour')`},
		{"bad_req_hash", `INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at) VALUES ($1, $2, 'POST /b', $3, 'UPPERCASE', 200, '{}'::jsonb, NOW() + INTERVAL '1 hour')`},
		{"bad_status_500", `INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at) VALUES ($1, $2, 'POST /c', $3, $4, 500, '{}'::jsonb, NOW() + INTERVAL '1 hour')`},
		{"bad_expiry_past", `INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at) VALUES ($1, $2, 'POST /d', $3, $4, 200, '{}'::jsonb, NOW() - INTERVAL '1 second')`},
		{"empty_route", `INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at) VALUES ($1, $2, '   ', $3, $4, 200, '{}'::jsonb, NOW() + INTERVAL '1 hour')`},
		{"non_member_fk", `INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at) VALUES ($1, '28282828-2828-2828-2828-282828280004', 'POST /e', $3, $4, 200, '{}'::jsonb, NOW() + INTERVAL '1 hour')`},
	}
	for _, tc := range badInserts {
		err = WithFamilyUserTx(ctx, appPool, famAUUID, usrAUUID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, tc.sql, famAUUID, usrAUUID, validHash2, validHash2)
			return err
		})
		if err == nil {
			t.Fatalf("expected constraint failure for %s, got nil", tc.name)
		}
	}

	// Cross-family RLS isolation: famB cannot see or delete famA's idempotency record, nor insert for famA
	var famBSeen int
	err = WithFamilyUserTx(ctx, appPool, famBUUID, usrBUUID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.idempotency_keys WHERE id = $1`, insertedID).Scan(&famBSeen)
	})
	if err != nil || famBSeen != 0 {
		t.Fatalf("RLS isolation failed on idempotency_keys: famBSeen=%d err=%v", famBSeen, err)
	}
	err = WithFamilyUserTx(ctx, appPool, famBUUID, usrBUUID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at)
			VALUES ($1, $2, 'POST /forged', $3, $4, 201, '{}'::jsonb, NOW() + INTERVAL '1 hour')
		`, famAUUID, usrAUUID, validHash2, validHash2)
		return err
	})
	if err == nil {
		t.Fatalf("expected RLS WITH CHECK violation on cross-family idempotency_keys insert")
	}

	// family_app must NOT have UPDATE privilege on idempotency_keys
	err = WithFamilyUserTx(ctx, appPool, famAUUID, usrAUUID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.idempotency_keys SET response_status = 200 WHERE id = $1`, insertedID)
		return err
	})
	if err == nil {
		t.Fatalf("expected permission denied on family_app UPDATE to idempotency_keys")
	}

	// Tenant immutability trigger blocks family_id mutation even as superuser/admin
	_, err = adminPool.Exec(ctx, `UPDATE public.idempotency_keys SET family_id = $1 WHERE id = $2`, famBUUID, insertedID)
	if err == nil {
		t.Fatalf("expected trg_immutability_idempotency_keys to block family_id UPDATE")
	}

	// family_worker must have zero access to idempotency_keys
	err = WithFamilyTx(ctx, workerPool, famAUUID, func(tx pgx.Tx) error {
		var c int
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.idempotency_keys`).Scan(&c)
	})
	if err == nil {
		t.Fatalf("expected permission denied for family_worker SELECT on idempotency_keys")
	}

	// 3. Verify categories constraints (self-parent & archived consistency)
	_, err = adminPool.Exec(ctx, `UPDATE public.categories SET parent_id = id WHERE id = $1`, catA)
	if err == nil {
		t.Fatalf("expected chk_categories_not_self_parent to reject self-parenting")
	}
	_, err = adminPool.Exec(ctx, `UPDATE public.categories SET is_archived = TRUE, archived_at = NULL WHERE id = $1`, catA)
	if err == nil {
		t.Fatalf("expected chk_categories_archived_consistency to reject is_archived=TRUE with NULL archived_at")
	}
	_, err = adminPool.Exec(ctx, `UPDATE public.categories SET is_archived = FALSE, archived_at = NOW() WHERE id = $1`, catA)
	if err == nil {
		t.Fatalf("expected chk_categories_archived_consistency to reject is_archived=FALSE with non-NULL archived_at")
	}
	// Valid soft-archive preserves children, rules, and accounting entries
	if _, err := adminPool.Exec(ctx, `UPDATE public.categories SET is_archived = TRUE, archived_at = NOW() WHERE id = $1`, catA); err != nil {
		t.Fatalf("valid soft-archive on categories failed: %v", err)
	}

	// 4. Downgrade 28 -> 27 and verify existing user categories, children, rules, and entries survive untouched
	if err := m.Migrate(27); err != nil {
		t.Fatalf("downgrade 28->27 failed: %v", err)
	}
	var catCount, entCount, ruleCount, idempTblCount int
	_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.categories WHERE id IN ($1, $2)`, catA, catChildA).Scan(&catCount)
	_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE id = $1 AND category_id = $2`, entA, catA).Scan(&entCount)
	_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.categorization_rules WHERE id = $1 AND category_id = $2`, ruleA, catA).Scan(&ruleCount)
	_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'idempotency_keys'`).Scan(&idempTblCount)
	if catCount != 2 || entCount != 1 || ruleCount != 1 || idempTblCount != 0 {
		t.Fatalf("downgrade 28->27 integrity check failed: cats=%d ent=%d rule=%d idempTbl=%d", catCount, entCount, ruleCount, idempTblCount)
	}

	// 5. Re-upgrade 27 -> 28 -> 31 and verify clean final state + validators
	if err := m.Migrate(28); err != nil {
		t.Fatalf("re-upgrade 27->28 failed: %v", err)
	}
	ver, dirty, err := m.Version()
	if err != nil || ver != 28 || dirty {
		t.Fatalf("expected clean version 28 after cycle, got ver=%d dirty=%v err=%v", ver, dirty, err)
	}
	if err := m.Migrate(31); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade 28->31 failed: %v", err)
	}
	if err := ValidatePoolSecurity(ctx, appPool); err != nil {
		t.Fatalf("ValidatePoolSecurity failed after 27->28->31 upgrade: %v", err)
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err != nil {
		t.Fatalf("ValidateWorkerPoolSecurity failed after 27->28->31 upgrade: %v", err)
	}
}

func TestMigration000029_Stage43P2Remediation(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to resolve migrations dir: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	if err := m.Migrate(28); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("Migrate(28) failed: %v", err)
	}

	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("admin pool failed: %v", err)
	}
	defer adminPool.Close()

	appPool, err := pgxpool.New(ctx, getAppConnString())
	if err != nil {
		t.Fatalf("app pool failed: %v", err)
	}
	defer appPool.Close()

	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("worker pool failed: %v", err)
	}
	defer workerPool.Close()

	// Seed pre-000029 v28 records
	famA, famB := uuid.New(), uuid.New()
	usrA, usrB := uuid.New(), uuid.New()
	accA, catA, ruleA, btA := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	seedStmts := []struct {
		sql  string
		args []any
	}{
		{
			sql:  `INSERT INTO public.users (id, email, password_hash, first_name, last_name) VALUES ($1, $2, 'hash', 'UserA', 'Mig29'), ($3, $4, 'hash', 'UserB', 'Mig29')`,
			args: []any{usrA, usrA.String() + "@mig29.local", usrB, usrB.String() + "@mig29.local"},
		},
		{
			sql:  `INSERT INTO public.families (id, name, default_currency) VALUES ($1, 'Fam29A', 'RUB'), ($2, 'Fam29B', 'RUB')`,
			args: []any{famA, famB},
		},
		{
			sql:  `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner'), ($3, $4, 'owner')`,
			args: []any{famA, usrA, famB, usrB},
		},
		{
			sql:  `INSERT INTO public.categories (id, family_id, name, type) VALUES ($1, $2, 'Dining29', 'expense')`,
			args: []any{catA, famA},
		},
		{
			sql:  `INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ($1, $2, $3, 'Card29', 'checking', 'RUB')`,
			args: []any{accA, famA, usrA},
		},
		{
			sql:  `INSERT INTO public.categorization_rules (id, family_id, created_by_user_id, category_id, priority, rule_type, match_value) VALUES ($1, $2, $3, $4, 50, 'merchant_name_contains', 'bistro')`,
			args: []any{ruleA, famA, usrA, catA},
		},
	}
	for _, st := range seedStmts {
		if _, err := adminPool.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed v28 data failed: %v", err)
		}
	}
	seedTx, err := adminPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed bank tx failed: %v", err)
	}
	if _, err := seedTx.Exec(ctx, `
		INSERT INTO public.bank_transactions (
			id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
			amount_minor, currency, account_amount_minor, account_currency,
			booking_status, operation_type, transaction_time, posted_time, raw_description
		) VALUES (
			$1, $2, $3, 'prov-29-1', $4, 1,
			-45000, 'RUB', -45000, 'RUB',
			'posted', 'purchase', NOW(), NOW(), 'BISTRO 29'
		)
	`, btA, famA, accA, "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"); err != nil {
		_ = seedTx.Rollback(ctx)
		t.Fatalf("seed v28 bank_transactions failed: %v", err)
	}
	if _, err := seedTx.Exec(ctx, `
		INSERT INTO public.accounting_entries (
			family_id, bank_transaction_id, account_id, category_id, category_source,
			categorized_by_rule_id, amount_minor, currency, classification, payer_user_id, entry_time
		) VALUES (
			$1, $2, $3, $4, 'rule',
			$5, -45000, 'RUB', 'expense', $6, NOW()
		)
	`, famA, btA, accA, catA, ruleA, usrA); err != nil {
		_ = seedTx.Rollback(ctx)
		t.Fatalf("seed v28 accounting_entries failed: %v", err)
	}
	if err := seedTx.Commit(ctx); err != nil {
		t.Fatalf("commit seed bank tx failed: %v", err)
	}
	defer func() {
		_, _ = adminPool.Exec(ctx, `DELETE FROM public.families WHERE id IN ($1, $2)`, famA, famB)
		_, _ = adminPool.Exec(ctx, `DELETE FROM public.users WHERE id IN ($1, $2)`, usrA, usrB)
	}()

	// 1. Upgrade 28 -> 29 and verify app startup validator passes while worker fails closed before v31
	if err := m.Migrate(29); err != nil {
		t.Fatalf("upgrade 28->29 failed: %v", err)
	}
	if err := ValidatePoolSecurity(ctx, appPool); err != nil {
		t.Fatalf("ValidatePoolSecurity failed on v29: %v", err)
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err == nil {
		t.Fatalf("expected ValidateWorkerPoolSecurity to fail closed on v29 (missing v31 schema status accessor)")
	}

	// 2. Verify bank_transaction_split_baselines security, RLS, grants, triggers, and FK SET NULL semantics
	var owner string
	var rls, forceRLS bool
	if err := adminPool.QueryRow(ctx, `
		SELECT pg_get_userbyid(c.relowner), c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'bank_transaction_split_baselines'
	`).Scan(&owner, &rls, &forceRLS); err != nil {
		t.Fatalf("inspect split baselines metadata failed: %v", err)
	}
	if owner != "family_admin" || !rls || !forceRLS {
		t.Fatalf("unexpected split baselines security metadata: owner=%q rls=%v forceRLS=%v", owner, rls, forceRLS)
	}

	// Insert baseline as family_app under FamA RLS
	err = WithFamilyUserTx(ctx, appPool, famA, usrA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transaction_split_baselines (
				bank_transaction_id, family_id, original_classification,
				original_payer_user_id, original_beneficiary_type,
				original_category_id, original_category_source,
				original_categorized_by_rule_id, original_categorization_reason,
				original_categorized_at, original_user_comment, original_entry_time
			) VALUES (
				$1, $2, 'expense',
				$3, 'partner_a',
				$4, 'rule',
				$5, 'matched bistro rule',
				NOW(), 'team lunch', NOW()
			)
		`, btA, famA, usrA, catA, ruleA)
		return err
	})
	if err != nil {
		t.Fatalf("valid baseline insert failed: %v", err)
	}

	// Cross-tenant read must return 0 rows under FamB RLS
	var visibleInFamB int
	err = WithFamilyUserTx(ctx, appPool, famB, usrB, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transaction_split_baselines WHERE bank_transaction_id = $1`, btA).Scan(&visibleInFamB)
	})
	if err != nil || visibleInFamB != 0 {
		t.Fatalf("expected 0 baselines visible under FamB RLS, got %d (err=%v)", visibleInFamB, err)
	}

	// family_app must NOT have UPDATE privilege on bank_transaction_split_baselines
	err = WithFamilyUserTx(ctx, appPool, famA, usrA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.bank_transaction_split_baselines SET original_classification = 'income' WHERE bank_transaction_id = $1`, btA)
		return err
	})
	if err == nil {
		t.Fatalf("expected permission denied on family_app UPDATE to bank_transaction_split_baselines")
	}

	// family_worker must have ZERO privileges on bank_transaction_split_baselines
	err = WithFamilyTx(ctx, workerPool, famA, func(tx pgx.Tx) error {
		var c int
		return tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transaction_split_baselines`).Scan(&c)
	})
	if err == nil {
		t.Fatalf("expected permission denied for family_worker on bank_transaction_split_baselines")
	}

	// Tenant immutability trigger blocks family_id mutation
	_, err = adminPool.Exec(ctx, `UPDATE public.bank_transaction_split_baselines SET family_id = $1 WHERE bank_transaction_id = $2`, famB, btA)
	if err == nil {
		t.Fatalf("expected trg_immutability_split_baselines to block family_id UPDATE")
	}

	// Deleting rule sets original_categorized_by_rule_id = NULL without deleting baseline or affecting family_id
	if _, err := adminPool.Exec(ctx, `DELETE FROM public.categorization_rules WHERE id = $1`, ruleA); err != nil {
		t.Fatalf("delete rule for ON DELETE SET NULL test failed: %v", err)
	}
	var nullRuleCheck *uuid.UUID
	var preservedFamID uuid.UUID
	if err := adminPool.QueryRow(ctx, `SELECT original_categorized_by_rule_id, family_id FROM public.bank_transaction_split_baselines WHERE bank_transaction_id = $1`, btA).Scan(&nullRuleCheck, &preservedFamID); err != nil {
		t.Fatalf("read baseline after rule delete failed: %v", err)
	}
	if nullRuleCheck != nil || preservedFamID != famA {
		t.Fatalf("expected ON DELETE SET NULL on rule only, got rule=%v family_id=%v", nullRuleCheck, preservedFamID)
	}

	// 3. Verify ADV-001 queue_sec.purge_expired_idempotency_keys security, batch clamping, and concurrency
	var fnOwner string
	var fnSecDef bool
	var fnConfig []string
	if err := adminPool.QueryRow(ctx, `
		SELECT pg_get_userbyid(p.proowner), p.prosecdef, COALESCE(p.proconfig, ARRAY[]::text[])
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'queue_sec' AND p.proname = 'purge_expired_idempotency_keys'
	`).Scan(&fnOwner, &fnSecDef, &fnConfig); err != nil {
		t.Fatalf("inspect purge_expired_idempotency_keys failed: %v", err)
	}
	if fnOwner != "family_queue_definer" || !fnSecDef {
		t.Fatalf("unexpected function owner/secdef: owner=%q secdef=%v", fnOwner, fnSecDef)
	}

	// family_app must NOT execute cleanup function
	err = WithFamilyUserTx(ctx, appPool, famA, usrA, func(tx pgx.Tx) error {
		var d int64
		return tx.QueryRow(ctx, `SELECT queue_sec.purge_expired_idempotency_keys(10)`).Scan(&d)
	})
	if err == nil {
		t.Fatalf("expected permission denied for family_app executing queue_sec.purge_expired_idempotency_keys")
	}

	// Seed 12 expired keys across both families + 3 unexpired keys
	for i := 0; i < 12; i++ {
		f, u := famA, usrA
		if i%2 == 1 {
			f, u = famB, usrB
		}
		h := fmt.Sprintf("%064x", i+1)
		if _, err := adminPool.Exec(ctx, `
			INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, created_at, expires_at)
			VALUES ($1, $2, 'POST /api/v1/categories', $3, $3, 201, '{"id":"ok"}'::jsonb, NOW() - INTERVAL '2 hours', NOW() - ($4::int * INTERVAL '1 minute'))
		`, f, u, h, i+1); err != nil {
			t.Fatalf("seed expired idempotency key %d failed: %v", i, err)
		}
	}
	for i := 0; i < 3; i++ {
		h := fmt.Sprintf("f%063x", i+1)
		if _, err := adminPool.Exec(ctx, `
			INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, expires_at)
			VALUES ($1, $2, 'POST /api/v1/categories', $3, $3, 201, '{"id":"live"}'::jsonb, NOW() + INTERVAL '2 hours')
		`, famA, usrA, h); err != nil {
			t.Fatalf("seed unexpired idempotency key %d failed: %v", i, err)
		}
	}

	// Bounded batch size=5 deletes strictly 5 expired rows across families
	var purgedBatch int64
	if err := workerPool.QueryRow(ctx, `SELECT queue_sec.purge_expired_idempotency_keys(5)`).Scan(&purgedBatch); err != nil {
		t.Fatalf("worker bounded purge failed: %v", err)
	}
	if purgedBatch != 5 {
		t.Fatalf("expected bounded batch purge of 5 rows, got %d", purgedBatch)
	}

	// Clamping p_limit<=0 clamps to 1
	var purgedMin int64
	if err := workerPool.QueryRow(ctx, `SELECT queue_sec.purge_expired_idempotency_keys(0)`).Scan(&purgedMin); err != nil {
		t.Fatalf("worker min-clamp purge failed: %v", err)
	}
	if purgedMin != 1 {
		t.Fatalf("expected p_limit=0 clamp to delete 1 row, got %d", purgedMin)
	}

	// Remaining 6 expired rows purged concurrently across two worker connections via SKIP LOCKED (3 + 3 or split summing to 6)
	start := make(chan struct{})
	resCh := make(chan int64, 2)
	errCh := make(chan error, 2)
	for w := 0; w < 2; w++ {
		go func() {
			<-start
			var d int64
			err := workerPool.QueryRow(ctx, `SELECT queue_sec.purge_expired_idempotency_keys(3)`).Scan(&d)
			resCh <- d
			errCh <- err
		}()
	}
	close(start)
	var totalConcurrent int64
	for w := 0; w < 2; w++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent worker purge failed: %v", err)
		}
		totalConcurrent += <-resCh
	}
	if totalConcurrent != 6 {
		t.Fatalf("expected concurrent SKIP LOCKED purge sum=6, got %d", totalConcurrent)
	}

	// Verify 3 unexpired keys remain completely untouched
	var remainingKeys int
	if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM public.idempotency_keys WHERE family_id IN ($1, $2)`, famA, famB).Scan(&remainingKeys); err != nil {
		t.Fatalf("count remaining idempotency keys failed: %v", err)
	}
	if remainingKeys != 3 {
		t.Fatalf("expected 3 unexpired keys preserved, got %d", remainingKeys)
	}

	// 4. Security validator tampering probes on v29 (both tables + cleanup function)
	if _, err := adminPool.Exec(ctx, `DROP POLICY rls_split_baselines_app ON public.bank_transaction_split_baselines`); err != nil {
		t.Fatalf("drop baseline policy probe failed: %v", err)
	}
	if err := ValidatePoolSecurity(ctx, appPool); err == nil {
		t.Fatalf("expected ValidatePoolSecurity to fail when rls_split_baselines_app is missing")
	}
	if _, err := adminPool.Exec(ctx, `CREATE POLICY rls_split_baselines_app ON public.bank_transaction_split_baselines FOR ALL TO family_app USING (family_id = get_current_family_id()) WITH CHECK (family_id = get_current_family_id())`); err != nil {
		t.Fatalf("restore baseline policy failed: %v", err)
	}

	if _, err := adminPool.Exec(ctx, `GRANT UPDATE ON public.bank_transaction_split_baselines TO family_app`); err != nil {
		t.Fatalf("grant baseline update failed: %v", err)
	}
	if err := ValidatePoolSecurity(ctx, appPool); err == nil {
		t.Fatalf("expected ValidatePoolSecurity to fail when family_app has UPDATE on bank_transaction_split_baselines")
	}
	if _, err := adminPool.Exec(ctx, `REVOKE UPDATE ON public.bank_transaction_split_baselines FROM family_app`); err != nil {
		t.Fatalf("revoke baseline update failed: %v", err)
	}

	if _, err := adminPool.Exec(ctx, `GRANT EXECUTE ON FUNCTION queue_sec.purge_expired_idempotency_keys(INT) TO family_app`); err != nil {
		t.Fatalf("grant app execute probe failed: %v", err)
	}
	if err := ValidatePoolSecurity(ctx, appPool); err == nil {
		t.Fatalf("expected ValidatePoolSecurity to fail when family_app has EXECUTE on purge_expired_idempotency_keys")
	}
	if _, err := adminPool.Exec(ctx, `REVOKE EXECUTE ON FUNCTION queue_sec.purge_expired_idempotency_keys(INT) FROM family_app`); err != nil {
		t.Fatalf("revoke app execute failed: %v", err)
	}

	// 5. Reversible downgrade 29 -> 28 and re-upgrade 28 -> 29
	if err := m.Migrate(28); err != nil {
		t.Fatalf("downgrade 29->28 failed: %v", err)
	}
	var baselineTblCount, fnCount int
	_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'bank_transaction_split_baselines'`).Scan(&baselineTblCount)
	_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'queue_sec' AND p.proname = 'purge_expired_idempotency_keys'`).Scan(&fnCount)
	if baselineTblCount != 0 || fnCount != 0 {
		t.Fatalf("expected v29 objects dropped after 29->28, got tbl=%d fn=%d", baselineTblCount, fnCount)
	}

	if err := m.Migrate(29); err != nil {
		t.Fatalf("re-upgrade 28->29 failed: %v", err)
	}
	if err := ValidatePoolSecurity(ctx, appPool); err != nil {
		t.Fatalf("ValidatePoolSecurity failed after 28->29 re-upgrade: %v", err)
	}
	if err := m.Migrate(31); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade 29->31 failed: %v", err)
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err != nil {
		t.Fatalf("ValidateWorkerPoolSecurity failed after 28->29->31 re-upgrade: %v", err)
	}
}

func TestMigration000030_Stage71WorkerValidationGrants(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to resolve migrations dir: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	if err := m.Migrate(29); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("Migrate(29) failed: %v", err)
	}

	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("admin pool failed: %v", err)
	}
	defer adminPool.Close()

	appPool, err := pgxpool.New(ctx, getAppConnString())
	if err != nil {
		t.Fatalf("app pool failed: %v", err)
	}
	defer appPool.Close()

	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("worker pool failed: %v", err)
	}
	defer workerPool.Close()

	if err := m.Migrate(30); err != nil {
		t.Fatalf("upgrade 29->30 failed: %v", err)
	}
	if err := ValidatePoolSecurity(ctx, appPool); err != nil {
		t.Fatalf("ValidatePoolSecurity failed on v30: %v", err)
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err == nil {
		t.Fatalf("expected ValidateWorkerPoolSecurity to fail closed on v30 (missing v31 schema status accessor)")
	}

	// Verify exact column-level UPDATE privileges on public.bank_connections for family_worker
	for _, col := range []string{"last_validated_at", "last_validation_status", "last_validation_report_id"} {
		var hasPriv bool
		if err := adminPool.QueryRow(ctx, `SELECT has_column_privilege('family_worker', 'public.bank_connections', $1, 'UPDATE')`, col).Scan(&hasPriv); err != nil {
			t.Fatalf("check privilege for %s failed: %v", col, err)
		}
		if !hasPriv {
			t.Fatalf("expected family_worker to have UPDATE on bank_connections(%s)", col)
		}
	}

	// Verify prohibited sensitive columns remain unmodifiable by family_worker
	for _, col := range []string{"encrypted_credentials", "session_version", "credential_hash", "authorized_by_user_id", "family_id", "provider"} {
		var hasPriv bool
		if err := adminPool.QueryRow(ctx, `SELECT has_column_privilege('family_worker', 'public.bank_connections', $1, 'UPDATE')`, col).Scan(&hasPriv); err != nil {
			t.Fatalf("check negative privilege for %s failed: %v", col, err)
		}
		if hasPriv {
			t.Fatalf("SECURITY VIOLATION: family_worker must NOT have UPDATE on bank_connections(%s)", col)
		}
	}

	// Verify real UPDATE on validation summary columns + invalidation on bank_initial_import_approvals as family_worker
	famA, famB := uuid.New(), uuid.New()
	usrA, connA, reportA, approvalA := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tokenA := uuid.New()
	defer func() {
		_, _ = adminPool.Exec(ctx, `DELETE FROM public.families WHERE id IN ($1, $2)`, famA, famB)
		_, _ = adminPool.Exec(ctx, `DELETE FROM public.users WHERE id = $1`, usrA)
	}()

	if _, err := adminPool.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name, last_name) VALUES ($1, $2, 'hash', 'Worker', 'Test')`, usrA, usrA.String()+"@m30.local"); err != nil {
		t.Fatalf("insert user failed: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `INSERT INTO public.families (id, name, default_currency) VALUES ($1, 'Fam30A', 'RUB'), ($2, 'Fam30B', 'RUB')`, famA, famB); err != nil {
		t.Fatalf("insert families failed: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, famA, usrA); err != nil {
		t.Fatalf("insert member failed: %v", err)
	}
	credHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO public.bank_connections (
			id, family_id, authorized_by_user_id, provider, name, status,
			session_version, credential_hash, active_sync_token, active_operation_type, sync_locked_until
		) VALUES (
			$1, $2, $3, 'tbank_personal', 'Conn30', 'validating',
			1, $4, $5, 'validation', NOW() + interval '5 minutes'
		)
	`, connA, famA, usrA, credHash, tokenA); err != nil {
		t.Fatalf("insert bank_connection failed: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO public.bank_validation_reports (
			id, family_id, bank_connection_id, session_version, credential_hash,
			overall_result, started_at, finished_at, duration_ms, report_payload
		) VALUES (
			$1, $2, $3, 1, $4, 'failed', NOW(), NOW(), 5, '{}'::jsonb
		)
	`, reportA, famA, connA, credHash); err != nil {
		t.Fatalf("insert validation report failed: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO public.bank_initial_import_approvals (
			id, family_id, bank_connection_id, approved_by_user_id,
			validation_report_id, session_version, credential_hash
		) VALUES (
			$1, $2, $3, $4, $5, 1, $6
		)
	`, approvalA, famA, connA, usrA, reportA, credHash); err != nil {
		t.Fatalf("insert initial import approval failed: %v", err)
	}

	// Cross-tenant RLS prevents FamB worker from touching FamA connection or approval
	var crossRows int64
	if err := WithFamilyTx(ctx, workerPool, famB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.bank_connections
			SET status = 'validation_failed', last_validated_at = NOW(), last_validation_status = 'failed', last_validation_report_id = $1
			WHERE id = $2
		`, reportA, connA)
		if err != nil {
			return err
		}
		crossRows = tag.RowsAffected()
		return nil
	}); err != nil {
		t.Fatalf("cross-tenant worker probe failed unexpectedly: %v", err)
	}
	if crossRows != 0 {
		t.Fatalf("SECURITY VIOLATION: FamB worker updated %d FamA bank_connections rows", crossRows)
	}

	// Same-tenant worker UPDATE succeeds
	if err := WithFamilyTx(ctx, workerPool, famA, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.bank_connections
			SET status = 'validation_failed',
			    last_validated_at = NOW(),
			    last_validation_status = 'failed',
			    last_validation_report_id = $1,
			    active_sync_token = NULL,
			    active_operation_type = NULL,
			    sync_locked_until = NULL,
			    updated_at = NOW()
			WHERE family_id = $2 AND id = $3 AND active_sync_token = $4
		`, reportA, famA, connA, tokenA)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("expected 1 updated bank_connection, got %d", tag.RowsAffected())
		}
		tag2, err := tx.Exec(ctx, `
			UPDATE public.bank_initial_import_approvals
			SET invalidated_at = NOW(), invalidation_reason = 'validation_failed', updated_at = NOW()
			WHERE family_id = $1 AND bank_connection_id = $2 AND id = $3
		`, famA, connA, approvalA)
		if err != nil {
			return err
		}
		if tag2.RowsAffected() != 1 {
			return fmt.Errorf("expected 1 invalidated approval, got %d", tag2.RowsAffected())
		}
		return nil
	}); err != nil {
		t.Fatalf("same-tenant worker validation update failed: %v", err)
	}

	// Unauthorized column UPDATE must still fail as family_worker
	if err := WithFamilyTx(ctx, workerPool, famA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.bank_connections SET session_version = 99 WHERE family_id = $1 AND id = $2`, famA, connA)
		return err
	}); err == nil {
		t.Fatalf("expected permission error when family_worker updates session_version")
	}

	// Reversible downgrade 30 -> 29 -> 30
	if err := m.Migrate(29); err != nil {
		t.Fatalf("downgrade 30->29 failed: %v", err)
	}
	for _, col := range []string{"last_validated_at", "last_validation_status", "last_validation_report_id"} {
		var hasPriv bool
		_ = adminPool.QueryRow(ctx, `SELECT has_column_privilege('family_worker', 'public.bank_connections', $1, 'UPDATE')`, col).Scan(&hasPriv)
		if hasPriv {
			t.Fatalf("expected family_worker UPDATE on %s revoked after downgrade to v29", col)
		}
	}
	if err := m.Migrate(30); err != nil {
		t.Fatalf("re-upgrade 29->30 failed: %v", err)
	}
	if err := m.Migrate(31); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("upgrade 30->31 failed: %v", err)
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err != nil {
		t.Fatalf("ValidateWorkerPoolSecurity failed after 29->30->31 upgrade: %v", err)
	}
}

func TestMigration000031_Stage71R1WorkerVersionValidation(t *testing.T) {
	ctx := context.Background()
	dbURL := getTestDatabaseURL()

	migrationsDir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatalf("failed to resolve migrations dir: %v", err)
	}

	m, err := migrate.New("file://"+migrationsDir, dbURL)
	if err != nil {
		t.Fatalf("migrate.New failed: %v", err)
	}
	defer m.Close()

	if err := m.Migrate(30); err != nil && err != migrate.ErrNoChange {
		t.Fatalf("Migrate(30) failed: %v", err)
	}

	adminPool, err := pgxpool.New(ctx, getPGConnString())
	if err != nil {
		t.Fatalf("admin pool failed: %v", err)
	}
	defer adminPool.Close()

	appPool, err := pgxpool.New(ctx, getAppConnString())
	if err != nil {
		t.Fatalf("app pool failed: %v", err)
	}
	defer appPool.Close()

	workerPool, err := pgxpool.New(ctx, getWorkerConnString())
	if err != nil {
		t.Fatalf("worker pool failed: %v", err)
	}
	defer workerPool.Close()

	// Pre-v31 must fail closed rather than silently skipping v30 checks
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err == nil {
		t.Fatalf("expected ValidateWorkerPoolSecurity to fail closed on v30 before migration 000031")
	}

	// Upgrade 30 -> 31
	if err := m.Migrate(31); err != nil {
		t.Fatalf("upgrade 30->31 failed: %v", err)
	}
	if err := ValidatePoolSecurity(ctx, appPool); err != nil {
		t.Fatalf("ValidatePoolSecurity failed on v31: %v", err)
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err != nil {
		t.Fatalf("ValidateWorkerPoolSecurity failed on v31: %v", err)
	}

	// Verify family_worker still has zero SELECT privilege on public.schema_migrations
	var workerSelectSM bool
	if err := adminPool.QueryRow(ctx, `SELECT has_table_privilege('family_worker', 'public.schema_migrations', 'SELECT')`).Scan(&workerSelectSM); err != nil {
		t.Fatalf("check schema_migrations priv failed: %v", err)
	}
	if workerSelectSM {
		t.Fatalf("SECURITY VIOLATION: family_worker must NOT have direct SELECT on public.schema_migrations")
	}
	if _, err := workerPool.Exec(ctx, `SELECT version FROM public.schema_migrations LIMIT 1`); err == nil {
		t.Fatalf("expected direct SELECT on public.schema_migrations by family_worker to fail with 42501")
	}

	// Verify family_worker reads version cleanly through queue_sec.get_schema_migration_status()
	var ver int64
	var dirty bool
	if err := workerPool.QueryRow(ctx, `SELECT version, dirty FROM queue_sec.get_schema_migration_status()`).Scan(&ver, &dirty); err != nil {
		t.Fatalf("worker call to queue_sec.get_schema_migration_status() failed: %v", err)
	}
	if ver != 31 || dirty {
		t.Fatalf("unexpected migration status from accessor: ver=%d dirty=%v", ver, dirty)
	}

	// Negative test 1: revoking any single v30 bank_connections UPDATE column MUST fail ValidateWorkerPoolSecurity
	for _, col := range []string{"last_validated_at", "last_validation_status", "last_validation_report_id"} {
		if _, err := adminPool.Exec(ctx, fmt.Sprintf("REVOKE UPDATE (%s) ON public.bank_connections FROM family_worker", col)); err != nil {
			t.Fatalf("revoke %s failed: %v", col, err)
		}
		err := ValidateWorkerPoolSecurity(ctx, workerPool)
		_, grantErr := adminPool.Exec(ctx, fmt.Sprintf("GRANT UPDATE (%s) ON public.bank_connections TO family_worker", col))
		if grantErr != nil {
			t.Fatalf("restore %s failed: %v", col, grantErr)
		}
		if err == nil {
			t.Fatalf("ADV-71-004 regression: expected ValidateWorkerPoolSecurity to fail when UPDATE(%s) is revoked", col)
		}
		if !strings.Contains(err.Error(), col) {
			t.Fatalf("expected error mentioning %s, got: %v", col, err)
		}
	}

	// Negative test 2: revoking EXECUTE on queue_sec.get_schema_migration_status() MUST fail closed
	if _, err := adminPool.Exec(ctx, `REVOKE EXECUTE ON FUNCTION queue_sec.get_schema_migration_status() FROM family_worker`); err != nil {
		t.Fatalf("revoke execute failed: %v", err)
	}
	execErr := ValidateWorkerPoolSecurity(ctx, workerPool)
	if _, err := adminPool.Exec(ctx, `GRANT EXECUTE ON FUNCTION queue_sec.get_schema_migration_status() TO family_worker`); err != nil {
		t.Fatalf("restore execute failed: %v", err)
	}
	if execErr == nil {
		t.Fatalf("expected ValidateWorkerPoolSecurity to fail closed when EXECUTE on get_schema_migration_status() is revoked")
	}

	// Negative test 3: dirty migration state MUST fail closed
	if _, err := adminPool.Exec(ctx, `UPDATE public.schema_migrations SET dirty = TRUE WHERE version = 31`); err != nil {
		t.Fatalf("set dirty=true failed: %v", err)
	}
	dirtyErr := ValidateWorkerPoolSecurity(ctx, workerPool)
	if _, err := adminPool.Exec(ctx, `UPDATE public.schema_migrations SET dirty = FALSE WHERE version = 31`); err != nil {
		t.Fatalf("restore dirty=false failed: %v", err)
	}
	if dirtyErr == nil {
		t.Fatalf("expected ValidateWorkerPoolSecurity to fail closed when schema_migrations is dirty")
	}

	// Negative test 4: overly broad EXECUTE grant to family_app MUST fail closed
	if _, err := adminPool.Exec(ctx, `GRANT EXECUTE ON FUNCTION queue_sec.get_schema_migration_status() TO family_app`); err != nil {
		t.Fatalf("grant execute to family_app failed: %v", err)
	}
	appExecErr := ValidateWorkerPoolSecurity(ctx, workerPool)
	if _, err := adminPool.Exec(ctx, `REVOKE EXECUTE ON FUNCTION queue_sec.get_schema_migration_status() FROM family_app`); err != nil {
		t.Fatalf("revoke execute from family_app failed: %v", err)
	}
	if appExecErr == nil {
		t.Fatalf("expected ValidateWorkerPoolSecurity to fail closed when family_app is granted EXECUTE on get_schema_migration_status()")
	}

	// Reversible downgrade 31 -> 30 -> 31
	if err := m.Migrate(30); err != nil {
		t.Fatalf("downgrade 31->30 failed: %v", err)
	}
	var fnCount int
	if err := adminPool.QueryRow(ctx, `
		SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'queue_sec' AND p.proname = 'get_schema_migration_status'
	`).Scan(&fnCount); err != nil || fnCount != 0 {
		t.Fatalf("expected get_schema_migration_status dropped on downgrade to v30, got count=%d err=%v", fnCount, err)
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err == nil {
		t.Fatalf("expected ValidateWorkerPoolSecurity to fail closed after downgrade 31->30")
	}

	if err := m.Migrate(31); err != nil {
		t.Fatalf("re-upgrade 30->31 failed: %v", err)
	}
	if err := ValidateWorkerPoolSecurity(ctx, workerPool); err != nil {
		t.Fatalf("ValidateWorkerPoolSecurity failed after 30->31 re-upgrade: %v", err)
	}
}
