package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

var apiMigrateOnce sync.Once

func getAPIAppConnStr() string {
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

func getAPIMigrateURL() string {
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

func ensureAPIMigrated(t *testing.T) {
	t.Helper()
	apiMigrateOnce.Do(func() {
		dir, err := filepath.Abs("../../migrations")
		if err != nil {
			t.Fatalf("abs migrations dir: %v", err)
		}
		m, err := migrate.New("file://"+dir, getAPIMigrateURL())
		if err != nil {
			t.Fatalf("migrate.New failed: %v", err)
		}
		defer m.Close()
		if err := m.Up(); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("migrate.Up failed: %v", err)
		}
	})
}

type apiTenantFixture struct {
	userID  uuid.UUID
	famID   uuid.UUID
	token   string
	accFrom uuid.UUID
	accTo   uuid.UUID
	catID   uuid.UUID
}

func bootstrapAPITenant(t *testing.T, ctx context.Context, pool *pgxpool.Pool, authSvc *auth.Service, label string) apiTenantFixture {
	t.Helper()
	email := fmt.Sprintf("api-stage40-%s-%s@example.test", label, uuid.NewString()[:8])
	regRes, err := authSvc.Register(ctx, auth.RegisterRequest{
		Email:      email,
		Password:   "Stage40SecurePass!",
		FirstName:  "Test",
		FamilyName: "Family " + label,
	}, "stage40-test", "127.0.0.1")
	if err != nil {
		t.Fatalf("register tenant %s failed: %v", label, err)
	}

	fix := apiTenantFixture{
		userID: regRes.User.ID,
		famID:  regRes.Family.ID,
		token:  regRes.AccessToken,
	}

	// Seed accounts, a custom category, rules, and a suggested transfer pair under family_app RLS.
	err = database.WithFamilyUserTx(ctx, pool, fix.famID, fix.userID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency)
			VALUES ($1, $2, $3, 'checking', 'RUB') RETURNING id
		`, fix.famID, fix.userID, "Main Checking "+label).Scan(&fix.accFrom); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency)
			VALUES ($1, $2, $3, 'savings', 'RUB') RETURNING id
		`, fix.famID, fix.userID, "Savings "+label).Scan(&fix.accTo); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			SELECT id FROM public.categories WHERE family_id = $1 AND name = 'Groceries' LIMIT 1
		`, fix.famID).Scan(&fix.catID); err != nil {
			return err
		}

		// Create 2 bank transactions with 18h delay (Tier 2 suggested transfer)
		now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
		srcTxID := uuid.New()
		dstTxID := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, posted_time,
				raw_description, merchant_name
			) VALUES
			($1, $3, $4, $6, 1, -500000, 'RUB', -500000, 'RUB', 'posted', 'transfer_out', $8, $8, 'Interbank transfer out', 'Own transfer'),
			($2, $3, $5, $7, 1, 500000, 'RUB', 500000, 'RUB', 'posted', 'transfer_in', $9, $9, 'Interbank transfer in', 'Own transfer')
		`, srcTxID, dstTxID, fix.famID, fix.accFrom, fix.accTo,
			"apifp_"+srcTxID.String()[:16],
			"apifp_"+dstTxID.String()[:16],
			now, now.Add(18*time.Hour),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, amount_minor, currency, entry_time)
			VALUES ($1, $2, $4, -500000, 'RUB', $6), ($1, $3, $5, 500000, 'RUB', $7)
		`, fix.famID, srcTxID, dstTxID, fix.accFrom, fix.accTo, now, now.Add(18*time.Hour)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed tenant %s failed: %v", label, err)
	}

	catSvc := categorizer.NewService(pool)
	for i := 1; i <= 4; i++ {
		if _, _, err := catSvc.CreateRule(ctx, fix.famID, fix.userID, categorizer.CreateRuleRequest{
			CategoryID: fix.catID,
			Priority:   i * 10,
			Scope:      categorizer.RuleScopeFamily,
			Direction:  categorizer.RuleDirectionDebit,
			RuleType:   categorizer.RuleTypeMerchantNameContains,
			MatchValue: fmt.Sprintf("MERCHANT_%s_%d", label, i),
		}); err != nil {
			t.Fatalf("create rule %d for %s failed: %v", i, label, err)
		}
	}

	tmSvc := transfermatch.NewService(pool, transfermatch.DefaultConfig())
	stats, err := tmSvc.MatchFamilyTransfers(ctx, fix.famID)
	if err != nil {
		t.Fatalf("MatchFamilyTransfers for %s failed: %v", label, err)
	}
	if stats.Suggested < 1 {
		t.Fatalf("expected >=1 suggested transfer for %s, got %+v", label, stats)
	}

	return fix
}

func TestStage40API_PG16_AuthTenantIsolationAndPagination(t *testing.T) {
	ensureAPIMigrated(t)
	ctx := context.Background()

	// Connect strictly as family_app (validates FORCE RLS and role privileges fail-closed)
	pool, err := database.NewPool(ctx, getAPIAppConnStr())
	if err != nil {
		t.Fatalf("database.NewPool (family_app) failed: %v", err)
	}
	defer pool.Close()

	jwtMgr, err := auth.NewJWTManagerWithLeeway("stage40-integration-secret-key-at-least-32-bytes!", 15*time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("NewJWTManager failed: %v", err)
	}
	authRepo := auth.NewRepository(pool)
	authSvc := auth.NewService(authRepo, jwtMgr)
	authMw := auth.AuthMiddleware(jwtMgr, authRepo)

	catSvc := categorizer.NewService(pool)
	tmSvc := transfermatch.NewService(pool, transfermatch.DefaultConfig())
	h := NewHandler(pool, NewPostgresCategoryReader(pool), catSvc, tmSvc)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux, authMw)
	router := Chain(
		mux,
		RequestIDMiddleware,
		SecurityHeadersMiddleware,
	)

	famA := bootstrapAPITenant(t, ctx, pool, authSvc, "A")
	famB := bootstrapAPITenant(t, ctx, pool, authSvc, "B")

	// 1. Health & Ready probes (no auth required, no infrastructure secrets)
	t.Run("health_and_ready", func(t *testing.T) {
		recH := httptest.NewRecorder()
		router.ServeHTTP(recH, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
		if recH.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/health expected 200, got %d", recH.Code)
		}
		if recH.Header().Get(HeaderRequestID) == "" || recH.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing security or request ID headers on /api/v1/health")
		}

		recR := httptest.NewRecorder()
		router.ServeHTTP(recR, httptest.NewRequest(http.MethodGet, "/api/v1/ready", nil))
		if recR.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/ready expected 200 with live PG16, got %d (%s)", recR.Code, recR.Body.String())
		}
		var ready ReadyResponse
		if err := json.Unmarshal(recR.Body.Bytes(), &ready); err != nil || ready.Status != "READY" || ready.Database != "UP" {
			t.Fatalf("unexpected ready response: %+v", ready)
		}
	})

	// 2. Unauthenticated & invalid JWT rejected with 401
	t.Run("unauthenticated_and_invalid_jwt", func(t *testing.T) {
		for _, path := range []string{"/api/v1/categories", "/api/v1/rules", "/api/v1/transfers/suggested"} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s without token expected 401, got %d", path, rec.Code)
			}

			reqBad := httptest.NewRequest(http.MethodGet, path, nil)
			reqBad.Header.Set("Authorization", "Bearer invalid.jwt.token")
			recBad := httptest.NewRecorder()
			router.ServeHTTP(recBad, reqBad)
			if recBad.Code != http.StatusUnauthorized {
				t.Errorf("%s with invalid token expected 401, got %d", path, recBad.Code)
			}
		}
	})

	// 3. Cross-family X-Family-ID spoofing blocked with 403
	t.Run("cross_family_header_blocked", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rules", nil)
		req.Header.Set("Authorization", "Bearer "+famA.token)
		req.Header.Set("X-Family-ID", famB.famID.String())
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-family X-Family-ID expected 403, got %d (%s)", rec.Code, rec.Body.String())
		}
	})

	// 4. Tenant isolation & keyset pagination for /api/v1/categories
	t.Run("categories_keyset_pagination_and_isolation", func(t *testing.T) {
		seen := make(map[uuid.UUID]struct{})
		var cursor string
		pages := 0
		for {
			url := "/api/v1/categories?limit=3&family_id=" + famB.famID.String() // forged query param must be ignored
			if cursor != "" {
				url += "&cursor=" + cursor
			}
			req := httptest.NewRequest(http.MethodGet, url, nil)
			req.Header.Set("Authorization", "Bearer "+famA.token)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("categories page %d failed with %d: %s", pages, rec.Code, rec.Body.String())
			}
			var page PageResponse[CategoryDTO]
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatalf("unmarshal categories page: %v", err)
			}
			for _, item := range page.Items {
				if _, dup := seen[item.ID]; dup {
					t.Fatalf("duplicate category ID %s across keyset pages", item.ID)
				}
				seen[item.ID] = struct{}{}
			}
			pages++
			if !page.HasMore {
				break
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				t.Fatal("has_more=true but next_cursor missing")
			}
			cursor = *page.NextCursor
			if pages > 20 {
				t.Fatal("pagination loop exceeded bound")
			}
		}
		if len(seen) < 12 {
			t.Fatalf("expected >=12 seeded system categories for Family A, got %d", len(seen))
		}
		if pages < 4 {
			t.Fatalf("expected multi-page traversal with limit=3, got %d pages", pages)
		}

		// Cross-endpoint cursor replay must return 400 INVALID_CURSOR
		reqReplay := httptest.NewRequest(http.MethodGet, "/api/v1/rules?cursor="+cursor, nil)
		reqReplay.Header.Set("Authorization", "Bearer "+famA.token)
		recReplay := httptest.NewRecorder()
		router.ServeHTTP(recReplay, reqReplay)
		if recReplay.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on cross-endpoint cursor replay, got %d", recReplay.Code)
		}
	})

	// 5. Tenant isolation & pagination for /api/v1/rules (zero Family B rule leakage)
	t.Run("rules_isolation_and_pagination", func(t *testing.T) {
		var collected []CategorizationRuleDTO
		var cursor string
		for {
			url := "/api/v1/rules?limit=2&scope=family&is_active=true"
			if cursor != "" {
				url += "&cursor=" + cursor
			}
			req := httptest.NewRequest(http.MethodGet, url, nil)
			req.Header.Set("Authorization", "Bearer "+famA.token)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/v1/rules failed: %d %s", rec.Code, rec.Body.String())
			}
			var page PageResponse[CategorizationRuleDTO]
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatalf("unmarshal rules page: %v", err)
			}
			collected = append(collected, page.Items...)
			if !page.HasMore {
				break
			}
			cursor = *page.NextCursor
		}
		if len(collected) != 4 {
			t.Fatalf("expected exactly 4 rules for Family A, got %d", len(collected))
		}
		for _, r := range collected {
			if r.CreatedByUserID != famA.userID {
				t.Fatalf("tenant isolation breach: Family A saw rule owned by %s", r.CreatedByUserID)
			}
		}
	})

	// 6. Suggested transfer matches isolation & exact decimal string confidence_score
	t.Run("suggested_transfers_isolation_and_dto", func(t *testing.T) {
		reqA := httptest.NewRequest(http.MethodGet, "/api/v1/transfers/suggested?limit=10", nil)
		reqA.Header.Set("Authorization", "Bearer "+famA.token)
		recA := httptest.NewRecorder()
		router.ServeHTTP(recA, reqA)
		if recA.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/transfers/suggested (A) failed: %d %s", recA.Code, recA.Body.String())
		}
		var pageA PageResponse[TransferMatchDTO]
		if err := json.Unmarshal(recA.Body.Bytes(), &pageA); err != nil {
			t.Fatalf("unmarshal suggested transfers A: %v", err)
		}
		if len(pageA.Items) != 1 {
			t.Fatalf("expected 1 suggested transfer for Family A, got %d", len(pageA.Items))
		}
		if pageA.Items[0].Status != "suggested" || pageA.Items[0].FeeMinor != 0 {
			t.Fatalf("unexpected suggested transfer DTO: %+v", pageA.Items[0])
		}
		if _, ok := parseConfidenceBps(pageA.Items[0].ConfidenceScore); !ok {
			t.Fatalf("expected exact NUMERIC(5,2) decimal string confidence_score, got %q", pageA.Items[0].ConfidenceScore)
		}

		reqB := httptest.NewRequest(http.MethodGet, "/api/v1/transfers/suggested?limit=10", nil)
		reqB.Header.Set("Authorization", "Bearer "+famB.token)
		recB := httptest.NewRecorder()
		router.ServeHTTP(recB, reqB)
		var pageB PageResponse[TransferMatchDTO]
		if err := json.Unmarshal(recB.Body.Bytes(), &pageB); err != nil {
			t.Fatalf("unmarshal suggested transfers B: %v", err)
		}
		if len(pageB.Items) != 1 || pageB.Items[0].ID == pageA.Items[0].ID {
			t.Fatalf("tenant isolation failure between Family A and Family B suggested transfers")
		}
	})

	// 7. Invalid filters return RFC 7807 400 with request_id
	t.Run("invalid_filters_rfc7807", func(t *testing.T) {
		badURLs := []string{
			"/api/v1/categories?type=crypto",
			"/api/v1/rules?scope=global",
			"/api/v1/rules?is_active=maybe",
			"/api/v1/rules?rule_type=sql_injection",
			"/api/v1/transfers/suggested?limit=500",
		}
		for _, u := range badURLs {
			req := httptest.NewRequest(http.MethodGet, u, nil)
			req.Header.Set("Authorization", "Bearer "+famA.token)
			req.Header.Set(HeaderRequestID, "req-filter-check")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s expected 400, got %d", u, rec.Code)
			}
			var p Problem
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
				t.Errorf("%s invalid RFC 7807 response: %v", u, err)
			}
			if p.RequestID != "req-filter-check" || len(p.InvalidParams) == 0 {
				t.Errorf("%s expected request_id and invalid_params, got %+v", u, p)
			}
		}
	})

	// 8. Fail-closed tenant context check (no GUC = 0 rows) and family_worker pool validation
	t.Run("fail_closed_tenant_context_and_worker_role", func(t *testing.T) {
		var catCount, ruleCount, tmCount int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.categories`).Scan(&catCount); err != nil {
			t.Fatalf("fail-closed query categories failed: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.categorization_rules`).Scan(&ruleCount); err != nil {
			t.Fatalf("fail-closed query categorization_rules failed: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.transfer_matches`).Scan(&tmCount); err != nil {
			t.Fatalf("fail-closed query transfer_matches failed: %v", err)
		}
		if catCount != 0 || ruleCount != 0 || tmCount != 0 {
			t.Fatalf("RLS fail-closed violation without app.current_family_id: categories=%d rules=%d matches=%d", catCount, ruleCount, tmCount)
		}

		// Verify family_worker role pool passes strict ValidateWorkerPoolSecurity
		workerHost := os.Getenv("PGHOST")
		if workerHost == "" {
			workerHost = "localhost"
		}
		workerPort := os.Getenv("PGPORT")
		if workerPort == "" {
			workerPort = "5432"
		}
		workerDB := os.Getenv("PGDATABASE")
		if workerDB == "" {
			workerDB = "family_finance_migration_test"
		}
		workerConn := fmt.Sprintf("postgres://family_worker:worker_secret_placeholder@%s:%s/%s?sslmode=disable", workerHost, workerPort, workerDB)
		wPool, err := database.NewWorkerPool(ctx, workerConn)
		if err != nil {
			t.Fatalf("database.NewWorkerPool (family_worker) failed: %v", err)
		}
		wPool.Close()
	})

	// 9. Viewer role enforcement end-to-end with AuthMiddleware + PostgreSQL family_members
	t.Run("viewer_role_read_only_enforcement", func(t *testing.T) {
		viewerReg, err := authSvc.Register(ctx, auth.RegisterRequest{
			Email:      fmt.Sprintf("api-stage40-viewer-%s@example.test", uuid.NewString()[:8]),
			Password:   "Stage40SecurePass!",
			FirstName:  "Viewer",
			FamilyName: "Viewer Temp Family",
		}, "stage40-test", "127.0.0.1")
		if err != nil {
			t.Fatalf("register viewer user failed: %v", err)
		}

		// Add viewer user to Family A with role = 'viewer' under Family A RLS context
		err = database.WithFamilyUserTx(ctx, pool, famA.famID, famA.userID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.family_members (family_id, user_id, role)
				VALUES ($1, $2, 'viewer')
			`, famA.famID, viewerReg.User.ID)
			return err
		})
		if err != nil {
			t.Fatalf("insert viewer membership failed: %v", err)
		}

		// Register a write-guarded route on the test mux to prove viewer is blocked by RBAC
		mux.Handle("POST /api/v1/_test_write", authMw(RequireRolesMiddleware(RoleOwner, RolePartner)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			WriteJSON(w, http.StatusOK, map[string]string{"ok": "true"})
		}))))

		// Viewer can read Family A categories via X-Family-ID
		reqRead := httptest.NewRequest(http.MethodGet, "/api/v1/categories?limit=5", nil)
		reqRead.Header.Set("Authorization", "Bearer "+viewerReg.AccessToken)
		reqRead.Header.Set("X-Family-ID", famA.famID.String())
		recRead := httptest.NewRecorder()
		router.ServeHTTP(recRead, reqRead)
		if recRead.Code != http.StatusOK {
			t.Fatalf("viewer GET /api/v1/categories expected 200, got %d (%s)", recRead.Code, recRead.Body.String())
		}

		// Viewer is blocked with 403 on write-guarded route
		reqWrite := httptest.NewRequest(http.MethodPost, "/api/v1/_test_write", nil)
		reqWrite.Header.Set("Authorization", "Bearer "+viewerReg.AccessToken)
		reqWrite.Header.Set("X-Family-ID", famA.famID.String())
		recWrite := httptest.NewRecorder()
		router.ServeHTTP(recWrite, reqWrite)
		if recWrite.Code != http.StatusForbidden {
			t.Fatalf("viewer POST write route expected 403, got %d (%s)", recWrite.Code, recWrite.Body.String())
		}
	})

	// 10. Concurrent multi-tenant HTTP requests under -race (zero GUC bleed across pool)
	t.Run("concurrent_multi_tenant_isolation", func(t *testing.T) {
		var wg sync.WaitGroup
		errCh := make(chan error, 40)
		for i := 0; i < 20; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodGet, "/api/v1/rules?limit=10", nil)
				req.Header.Set("Authorization", "Bearer "+famA.token)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("A status=%d", rec.Code)
					return
				}
				var page PageResponse[CategorizationRuleDTO]
				if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
					errCh <- err
					return
				}
				for _, r := range page.Items {
					if r.CreatedByUserID != famA.userID {
						errCh <- fmt.Errorf("GUC bleed: Family A saw user %s", r.CreatedByUserID)
					}
				}
			}()
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodGet, "/api/v1/rules?limit=10", nil)
				req.Header.Set("Authorization", "Bearer "+famB.token)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("B status=%d", rec.Code)
					return
				}
				var page PageResponse[CategorizationRuleDTO]
				if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
					errCh <- err
					return
				}
				for _, r := range page.Items {
					if r.CreatedByUserID != famB.userID {
						errCh <- fmt.Errorf("GUC bleed: Family B saw user %s", r.CreatedByUserID)
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}
