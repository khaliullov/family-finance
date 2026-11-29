package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/account"
	"github.com/khaliullov/family-finance/internal/api"
	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/connector/fixture"
	"github.com/khaliullov/family-finance/internal/database"
)

var stage41MigrateOnce sync.Once

func stage41AppConnStr() string {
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

func stage41MigrateURL() string {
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

func ensureStage41Migrated(t *testing.T) {
	t.Helper()
	stage41MigrateOnce.Do(func() {
		dir, err := filepath.Abs("../../migrations")
		if err != nil {
			t.Fatalf("abs migrations dir: %v", err)
		}
		m, err := migrate.New("file://"+dir, stage41MigrateURL())
		if err != nil {
			t.Fatalf("migrate.New failed: %v", err)
		}
		defer m.Close()
		if err := m.Up(); err != nil && err != migrate.ErrNoChange {
			t.Fatalf("migrate.Up failed: %v", err)
		}
	})
}

func registerUserViaHTTP(t *testing.T, router http.Handler, label string) auth.AuthResponse {
	t.Helper()
	payload, _ := json.Marshal(auth.RegisterRequest{
		Email:      fmt.Sprintf("stage41-%s-%s@example.test", label, uuid.NewString()[:8]),
		Password:   "Stage41SecurePass!",
		FirstName:  "User",
		FamilyName: "Family " + label,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = fmt.Sprintf("10.0.%d.%d:12345", uuid.New()[0]%250+1, uuid.New()[1]%250+1)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register %s expected 201, got %d: %s", label, rec.Code, rec.Body.String())
	}
	var out auth.AuthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal register response: %v", err)
	}
	return out
}

func assertRFC7807(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) httpx.Problem {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("expected status %d, got %d; body=%s", wantStatus, rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/problem+json") {
		t.Errorf("expected application/problem+json, got %q", rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get(api.HeaderRequestID) == "" {
		t.Errorf("missing X-Request-ID header")
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("missing security headers on error response: %+v", rec.Header())
	}
	var p httpx.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("failed to decode RFC 7807 problem: %v (body=%s)", err, rec.Body.String())
	}
	if p.Status != wantStatus || p.Type == "" || p.Title == "" || p.Code == "" || p.RequestID == "" {
		t.Errorf("incomplete RFC 7807 problem: %+v", p)
	}
	if wantCode != "" && p.Code != wantCode {
		t.Errorf("expected error code %q, got %q (problem=%+v)", wantCode, p.Code, p)
	}
	// Never leak PostgreSQL / SQL internals
	bodyLower := strings.ToLower(rec.Body.String())
	for _, forbidden := range []string{"sqlstate", "pg_catalog", "select ", "insert into", "update public.", "constraint "} {
		if strings.Contains(bodyLower, forbidden) {
			t.Errorf("error response leaked internal SQL string %q: %s", forbidden, rec.Body.String())
		}
	}
	return p
}

func makeMultipartStatementReq(t *testing.T, url, accountID, accountName string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("account_id", accountID)
	part, err := mw.CreateFormFile("file", "stmt.csv")
	if err != nil {
		t.Fatal(err)
	}
	csvData := "\"Имя счёта\";\"Дата операции\";\"Дата платежа\";\"Номер карты\";\"Статус\";\"Сумма операции\";\"Валюта операции\";\"Сумма в валюте счёта\";\"Валюта счёта\";\"Кэшбэк\";\"Категория\";\"MCC\";\"Описание\";\"Бонусы (включая кэшбэк)\";\"Округление на инвесткопилку\";\"Сумма операции с округлением\"\n" +
		"\"" + accountName + "\";\"01.03.2026 12:00:00\";\"01.03.2026 12:00:00\";\"*1234\";\"OK\";\"-100.00\";\"RUB\";\"-100.00\";\"RUB\";\"0\";\"Супермаркеты\";\"5411\";\"Synthetic Coffee\";\"0\";\"0\";\"100.00\"\n"
	_, _ = part.Write([]byte(csvData))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, url, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestStage41_LegacySecurityHardening_RBAC_IDOR_StrictJSON_PG16(t *testing.T) {
	ensureStage41Migrated(t)
	ctx := context.Background()

	// Connect strictly as family_app (enforces FORCE RLS and role privileges fail-closed)
	pool, err := database.NewPool(ctx, stage41AppConnStr())
	if err != nil {
		t.Fatalf("database.NewPool (family_app) failed: %v", err)
	}
	defer pool.Close()

	authCfg := auth.DefaultConfig()
	authCfg.JWTSecret = "stage41-integration-secret-key-at-least-32-bytes!!"
	authCfg.RateLimits.LoginPerIPLimit = 3
	authCfg.RateLimits.LoginPerAccountLimit = 100
	authCfg.RateLimits.RegisterPerIPLimit = 100

	cryptoKey := []byte("0123456789abcdef0123456789abcdef")
	reg := connector.NewRegistry()
	reg.Register(fixture.NewFixtureConnector())

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	router, err := setupRouter(pool, &authCfg, RouterOptions{
		Registry:       reg,
		CryptoKey:      cryptoKey,
		Logger:         logger,
		AllowedOrigins: []string{"*", "https://app.familyfinance.local"},
	})
	if err != nil {
		t.Fatalf("setupRouter failed: %v", err)
	}

	// Bootstrap Family A (ownerA + partnerA + viewerA) and Family B (ownerB)
	ownerA := registerUserViaHTTP(t, router, "ownerA")
	partnerUser := registerUserViaHTTP(t, router, "partnerA")
	viewerUser := registerUserViaHTTP(t, router, "viewerA")
	ownerB := registerUserViaHTTP(t, router, "ownerB")

	// Add partnerA and viewerA into Family A with explicit DB roles
	err = database.WithFamilyUserTx(ctx, pool, ownerA.Family.ID, ownerA.User.ID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'partner')`, ownerA.Family.ID, partnerUser.User.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'viewer')`, ownerA.Family.ID, viewerUser.User.ID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed family A members failed: %v", err)
	}

	// Create real resources in Family A and Family B (account, card, connection, staged import batch + row)
	createFixtures := func(owner auth.AuthResponse, label string) (accID, cardID, connID, batchID, rowID uuid.UUID) {
		// 1. Account
		accReq := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", strings.NewReader(`{"name":"Checking `+label+`","type":"checking","currency":"RUB"}`))
		accReq.Header.Set("Authorization", "Bearer "+owner.AccessToken)
		accReq.Header.Set("Content-Type", "application/json")
		accRec := httptest.NewRecorder()
		router.ServeHTTP(accRec, accReq)
		if accRec.Code != http.StatusCreated {
			t.Fatalf("create account %s failed: %d %s", label, accRec.Code, accRec.Body.String())
		}
		var acc account.Account
		_ = json.Unmarshal(accRec.Body.Bytes(), &acc)
		accID = acc.ID

		// 2. Card
		cardReq := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+accID.String()+"/cards", strings.NewReader(`{"masked_pan":"*1234","display_name":"Card `+label+`","payment_system":"MIR","is_primary":true}`))
		cardReq.Header.Set("Authorization", "Bearer "+owner.AccessToken)
		cardReq.Header.Set("Content-Type", "application/json")
		cardRec := httptest.NewRecorder()
		router.ServeHTTP(cardRec, cardReq)
		if cardRec.Code != http.StatusCreated {
			t.Fatalf("create card %s failed: %d %s", label, cardRec.Code, cardRec.Body.String())
		}
		var card account.Card
		_ = json.Unmarshal(cardRec.Body.Bytes(), &card)
		cardID = card.ID

		// 3. Bank Connection
		connReq := httptest.NewRequest(http.MethodPost, "/api/v1/connections", strings.NewReader(`{"provider":"fixture","name":"Conn `+label+`"}`))
		connReq.Header.Set("Authorization", "Bearer "+owner.AccessToken)
		connReq.Header.Set("Content-Type", "application/json")
		connRec := httptest.NewRecorder()
		router.ServeHTTP(connRec, connReq)
		if connRec.Code != http.StatusCreated {
			t.Fatalf("create connection %s failed: %d %s", label, connRec.Code, connRec.Body.String())
		}
		var connResp struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(connRec.Body.Bytes(), &connResp)
		connID = connResp.ID

		// 4. Staged Statement Import + Row
		impReq := makeMultipartStatementReq(t, "/api/v1/imports", accID.String(), "Checking "+label)
		impReq.Header.Set("Authorization", "Bearer "+owner.AccessToken)
		impRec := httptest.NewRecorder()
		router.ServeHTTP(impRec, impReq)
		if impRec.Code != http.StatusCreated {
			t.Fatalf("upload statement %s failed: %d %s", label, impRec.Code, impRec.Body.String())
		}
		var impResp struct {
			ImportID uuid.UUID `json:"import_id"`
			ID       uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(impRec.Body.Bytes(), &impResp)
		batchID = impResp.ImportID
		if batchID == uuid.Nil {
			batchID = impResp.ID
		}

		prevReq := httptest.NewRequest(http.MethodGet, "/api/v1/imports/"+batchID.String()+"/preview", nil)
		prevReq.Header.Set("Authorization", "Bearer "+owner.AccessToken)
		prevRec := httptest.NewRecorder()
		router.ServeHTTP(prevRec, prevReq)
		if prevRec.Code != http.StatusOK {
			t.Fatalf("preview %s failed: %d %s", label, prevRec.Code, prevRec.Body.String())
		}
		var prevResp struct {
			Rows []struct {
				ID uuid.UUID `json:"id"`
			} `json:"rows"`
		}
		_ = json.Unmarshal(prevRec.Body.Bytes(), &prevResp)
		if len(prevResp.Rows) > 0 {
			rowID = prevResp.Rows[0].ID
		} else {
			rowID = uuid.New()
		}
		return
	}

	accA, cardA, connA, batchA, rowA := createFixtures(ownerA, "A")
	accB, cardB, connB, batchB, rowB := createFixtures(ownerB, "B")

	// =========================================================================
	// 1. RBAC Matrix: Viewer CANNOT mutate ANY legacy financial/security route
	// =========================================================================
	t.Run("rbac_viewer_blocked_on_all_write_routes", func(t *testing.T) {
		writeRoutes := []struct {
			method string
			path   string
			body   string
		}{
			// Accounts & Cards (versioned + legacy unprefixed)
			{http.MethodPost, "/api/v1/accounts", `{"name":"Hack","type":"checking","currency":"RUB"}`},
			{http.MethodPost, "/accounts", `{"name":"Hack","type":"checking","currency":"RUB"}`},
			{http.MethodPatch, "/api/v1/accounts/" + accA.String(), `{"name":"Renamed"}`},
			{http.MethodPost, "/api/v1/accounts/" + accA.String() + "/archive", ``},
			{http.MethodDelete, "/api/v1/accounts/" + accA.String(), ``},
			{http.MethodPost, "/api/v1/accounts/" + accA.String() + "/cards", `{"masked_pan":"*9999","display_name":"Hack","payment_system":"MIR"}`},
			{http.MethodPatch, "/api/v1/cards/" + cardA.String(), `{"display_name":"Hacked"}`},
			{http.MethodPost, "/api/v1/cards/" + cardA.String() + "/close", ``},
			{http.MethodDelete, "/api/v1/cards/" + cardA.String(), ``},
			// Bank Connections (versioned + legacy unprefixed)
			{http.MethodPost, "/api/v1/connections", `{"provider":"fixture","name":"Hack"}`},
			{http.MethodPost, "/connections", `{"provider":"fixture","name":"Hack"}`},
			{http.MethodDelete, "/api/v1/connections/" + connA.String(), ``},
			{http.MethodPost, "/api/v1/connections/" + connA.String() + "/auth/start", ``},
			{http.MethodPost, "/api/v1/connections/" + connA.String() + "/auth/session", `{}`},
			{http.MethodPost, "/api/v1/connections/" + connA.String() + "/auth/cancel", ``},
			{http.MethodPost, "/api/v1/connections/" + connA.String() + "/validate", ``},
			{http.MethodPost, "/api/v1/connections/" + connA.String() + "/reconnect", ``},
			{http.MethodPost, "/api/v1/connections/" + connA.String() + "/approve-initial-import", ``},
			{http.MethodPost, "/api/v1/connections/" + connA.String() + "/sync", `{}`},
			// Statement Imports
			{http.MethodPatch, "/api/v1/imports/" + batchA.String() + "/rows/" + rowA.String(), `{"resolution_action":"commit"}`},
			{http.MethodPost, "/api/v1/imports/" + batchA.String() + "/approve", `{}`},
			{http.MethodPost, "/api/v1/imports/" + batchA.String() + "/promote", ``},
			{http.MethodPost, "/api/v1/imports/" + batchA.String() + "/confirm", ``},
			{http.MethodPost, "/api/v1/imports/" + batchA.String() + "/cancel", ``},
			{http.MethodPost, "/api/v1/imports/" + batchA.String() + "/override", `{"reason":"viewer override attempt"}`},
		}

		for _, tc := range writeRoutes {
			t.Run(tc.method+"_"+tc.path, func(t *testing.T) {
				var bodyReader io.Reader
				if tc.body != "" {
					bodyReader = strings.NewReader(tc.body)
				}
				req := httptest.NewRequest(tc.method, tc.path, bodyReader)
				req.Header.Set("Authorization", "Bearer "+viewerUser.AccessToken)
				req.Header.Set("X-Family-ID", ownerA.Family.ID.String())
				if tc.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				assertRFC7807(t, rec, http.StatusForbidden, httpx.CodeForbidden)
			})
		}

		// Viewer multipart upload also blocked with 403
		upReq := makeMultipartStatementReq(t, "/api/v1/imports", accA.String(), "Checking A")
		upReq.Header.Set("Authorization", "Bearer "+viewerUser.AccessToken)
		upReq.Header.Set("X-Family-ID", ownerA.Family.ID.String())
		upRec := httptest.NewRecorder()
		router.ServeHTTP(upRec, upReq)
		assertRFC7807(t, upRec, http.StatusForbidden, httpx.CodeForbidden)
	})

	// =========================================================================
	// 2. RBAC Matrix: Viewer CAN read family data; forged owner JWT still fails!
	// =========================================================================
	t.Run("rbac_viewer_reads_allowed_and_forged_jwt_role_ignored", func(t *testing.T) {
		readPaths := []string{
			"/api/v1/accounts",
			"/api/v1/accounts/" + accA.String(),
			"/api/v1/accounts/" + accA.String() + "/balance",
			"/api/v1/accounts/" + accA.String() + "/cards",
			"/api/v1/cards/" + cardA.String(),
			"/api/v1/connections/providers",
			"/api/v1/connections",
			"/api/v1/connections/" + connA.String(),
			"/api/v1/connections/" + connA.String() + "/auth/status",
			"/api/v1/connections/" + connA.String() + "/validation/status",
			"/api/v1/connections/" + connA.String() + "/validation/reports",
			"/api/v1/imports",
			"/api/v1/imports/" + batchA.String(),
			"/api/v1/imports/" + batchA.String() + "/preview",
			"/api/v1/categories",
			"/api/v1/rules",
			"/api/v1/transfers/suggested",
			"/api/v1/auth/me",
			"/api/v1/auth/sessions",
		}
		for _, p := range readPaths {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			req.Header.Set("Authorization", "Bearer "+viewerUser.AccessToken)
			req.Header.Set("X-Family-ID", ownerA.Family.ID.String())
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("viewer GET %s expected 200, got %d: %s", p, rec.Code, rec.Body.String())
			}
		}

		// Mint a valid-signature JWT for viewerUser claiming role="owner" in claims:
		// AuthMiddleware MUST overwrite role from DB public.family_members ("viewer") -> 403!
		jwtMgr, _ := auth.NewJWTManagerWithLeeway(authCfg.JWTSecret, authCfg.AccessTokenTTL, authCfg.ClockSkew)
		forgedOwnerClaimTok, _, err := jwtMgr.GenerateToken(viewerUser.User.ID, ownerA.Family.ID, viewerUser.User.Email, "owner")
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", strings.NewReader(`{"name":"Escalated","type":"checking","currency":"RUB"}`))
		req.Header.Set("Authorization", "Bearer "+forgedOwnerClaimTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		assertRFC7807(t, rec, http.StatusForbidden, httpx.CodeForbidden)
	})

	// =========================================================================
	// 3. FINDING-4.1-002 Regression: Partner cannot assign owner_user_id to another user
	// =========================================================================
	t.Run("rbac_partner_owner_user_id_escalation_blocked", func(t *testing.T) {
		// Partner creating account attributed to ownerA -> 403 FORBIDDEN
		reqAcc := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", strings.NewReader(fmt.Sprintf(`{"name":"Spoofed","type":"checking","currency":"RUB","owner_user_id":"%s"}`, ownerA.User.ID)))
		reqAcc.Header.Set("Authorization", "Bearer "+partnerUser.AccessToken)
		reqAcc.Header.Set("X-Family-ID", ownerA.Family.ID.String())
		reqAcc.Header.Set("Content-Type", "application/json")
		recAcc := httptest.NewRecorder()
		router.ServeHTTP(recAcc, reqAcc)
		assertRFC7807(t, recAcc, http.StatusForbidden, httpx.CodeForbidden)

		// Partner creating card attributed to ownerA -> 403 FORBIDDEN
		reqCard := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/"+accA.String()+"/cards", strings.NewReader(fmt.Sprintf(`{"masked_pan":"*4321","display_name":"Spoofed","payment_system":"VISA","owner_user_id":"%s"}`, ownerA.User.ID)))
		reqCard.Header.Set("Authorization", "Bearer "+partnerUser.AccessToken)
		reqCard.Header.Set("X-Family-ID", ownerA.Family.ID.String())
		reqCard.Header.Set("Content-Type", "application/json")
		recCard := httptest.NewRecorder()
		router.ServeHTTP(recCard, reqCard)
		assertRFC7807(t, recCard, http.StatusForbidden, httpx.CodeForbidden)

		// Partner creating own account succeeds (201)
		reqOwn := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", strings.NewReader(`{"name":"Partner Own","type":"cash","currency":"RUB"}`))
		reqOwn.Header.Set("Authorization", "Bearer "+partnerUser.AccessToken)
		reqOwn.Header.Set("X-Family-ID", ownerA.Family.ID.String())
		reqOwn.Header.Set("Content-Type", "application/json")
		recOwn := httptest.NewRecorder()
		router.ServeHTTP(recOwn, reqOwn)
		if recOwn.Code != http.StatusCreated {
			t.Fatalf("partner creating own account expected 201, got %d: %s", recOwn.Code, recOwn.Body.String())
		}
	})

	// =========================================================================
	// 4. Adversarial IDOR/BOLA Suite: Family A attacking Family B resources
	// =========================================================================
	t.Run("idor_bola_cross_family_blocked_across_all_entities", func(t *testing.T) {
		crossTenant404s := []struct {
			method string
			path   string
			body   string
		}{
			// Accounts & Cards
			{http.MethodGet, "/api/v1/accounts/" + accB.String(), ``},
			{http.MethodPatch, "/api/v1/accounts/" + accB.String(), `{"name":"Stolen"}`},
			{http.MethodPost, "/api/v1/accounts/" + accB.String() + "/archive", ``},
			{http.MethodDelete, "/api/v1/accounts/" + accB.String(), ``},
			{http.MethodGet, "/api/v1/accounts/" + accB.String() + "/balance", ``},
			{http.MethodPost, "/api/v1/accounts/" + accB.String() + "/cards", `{"masked_pan":"*7777","display_name":"Stolen","payment_system":"MIR"}`},
			{http.MethodGet, "/api/v1/cards/" + cardB.String(), ``},
			{http.MethodPatch, "/api/v1/cards/" + cardB.String(), `{"display_name":"Stolen"}`},
			{http.MethodPost, "/api/v1/cards/" + cardB.String() + "/close", ``},
			{http.MethodDelete, "/api/v1/cards/" + cardB.String(), ``},
			// Bank Connections
			{http.MethodGet, "/api/v1/connections/" + connB.String(), ``},
			{http.MethodDelete, "/api/v1/connections/" + connB.String(), ``},
			{http.MethodPost, "/api/v1/connections/" + connB.String() + "/auth/start", ``},
			{http.MethodGet, "/api/v1/connections/" + connB.String() + "/auth/status", ``},
			{http.MethodPost, "/api/v1/connections/" + connB.String() + "/auth/session", `{}`},
			{http.MethodPost, "/api/v1/connections/" + connB.String() + "/auth/cancel", ``},
			{http.MethodPost, "/api/v1/connections/" + connB.String() + "/validate", ``},
			{http.MethodGet, "/api/v1/connections/" + connB.String() + "/validation/status", ``},
			{http.MethodGet, "/api/v1/connections/" + connB.String() + "/validation/reports/" + uuid.NewString(), ``},
			{http.MethodPost, "/api/v1/connections/" + connB.String() + "/reconnect", ``},
			{http.MethodPost, "/api/v1/connections/" + connB.String() + "/approve-initial-import", ``},
			{http.MethodPost, "/api/v1/connections/" + connB.String() + "/sync", `{}`},
			// Statement Imports
			{http.MethodGet, "/api/v1/imports/" + batchB.String(), ``},
			{http.MethodGet, "/api/v1/imports/" + batchB.String() + "/preview", ``},
			{http.MethodPatch, "/api/v1/imports/" + batchB.String() + "/rows/" + rowB.String(), `{"resolution_action":"commit"}`},
			{http.MethodPost, "/api/v1/imports/" + batchB.String() + "/approve", `{}`},
			{http.MethodPost, "/api/v1/imports/" + batchB.String() + "/promote", ``},
			{http.MethodPost, "/api/v1/imports/" + batchB.String() + "/cancel", ``},
			{http.MethodPost, "/api/v1/imports/" + batchB.String() + "/override", `{"reason":"cross tenant override"}`},
		}

		for _, tc := range crossTenant404s {
			t.Run(tc.method+"_"+tc.path, func(t *testing.T) {
				var bodyReader io.Reader
				if tc.body != "" {
					bodyReader = strings.NewReader(tc.body)
				}
				req := httptest.NewRequest(tc.method, tc.path, bodyReader)
				req.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
				if tc.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				assertRFC7807(t, rec, http.StatusNotFound, httpx.CodeNotFound)
			})
		}

		// Cross-family account_id on statement upload returns 400
		upCross := makeMultipartStatementReq(t, "/api/v1/imports", accB.String(), "Checking B")
		upCross.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		upRec := httptest.NewRecorder()
		router.ServeHTTP(upRec, upCross)
		assertRFC7807(t, upRec, http.StatusBadRequest, httpx.CodeValidationError)

		// Cross-family X-Family-ID header returns 403
		reqHdr := httptest.NewRequest(http.MethodGet, "/api/v1/accounts", nil)
		reqHdr.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		reqHdr.Header.Set("X-Family-ID", ownerB.Family.ID.String())
		recHdr := httptest.NewRecorder()
		router.ServeHTTP(recHdr, reqHdr)
		assertRFC7807(t, recHdr, http.StatusForbidden, httpx.CodeForbidden)

		// Nil UUID X-Family-ID returns 400 INVALID_UUID
		reqNil := httptest.NewRequest(http.MethodGet, "/api/v1/accounts", nil)
		reqNil.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		reqNil.Header.Set("X-Family-ID", uuid.Nil.String())
		recNil := httptest.NewRecorder()
		router.ServeHTTP(recNil, reqNil)
		assertRFC7807(t, recNil, http.StatusBadRequest, httpx.CodeInvalidUUID)

		// Cross-user session revocation returns 404 (ownerB session untouched)
		sessReqB := httptest.NewRequest(http.MethodGet, "/api/v1/auth/sessions", nil)
		sessReqB.Header.Set("Authorization", "Bearer "+ownerB.AccessToken)
		sessRecB := httptest.NewRecorder()
		router.ServeHTTP(sessRecB, sessReqB)
		var sessionsB []auth.SessionDTO
		_ = json.Unmarshal(sessRecB.Body.Bytes(), &sessionsB)
		if len(sessionsB) == 0 {
			t.Fatal("expected active session for ownerB")
		}
		delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/auth/sessions/"+sessionsB[0].ID.String(), nil)
		delReq.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		delRec := httptest.NewRecorder()
		router.ServeHTTP(delRec, delReq)
		assertRFC7807(t, delRec, http.StatusNotFound, httpx.CodeNotFound)
	})

	// =========================================================================
	// 5. Strict JSON Decoding on Legacy Mutation Routes (Unknown/Duplicate/Null/413/415)
	// =========================================================================
	t.Run("strict_json_decoding_across_legacy_mutations", func(t *testing.T) {
		// Unknown forged family_id on POST /api/v1/accounts -> 400 UNKNOWN_FIELD
		reqUnk := httptest.NewRequest(http.MethodPost, "/api/v1/accounts", strings.NewReader(`{"name":"X","type":"checking","currency":"RUB","family_id":"`+ownerB.Family.ID.String()+`"}`))
		reqUnk.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		reqUnk.Header.Set("Content-Type", "application/json")
		recUnk := httptest.NewRecorder()
		router.ServeHTTP(recUnk, reqUnk)
		assertRFC7807(t, recUnk, http.StatusBadRequest, httpx.CodeUnknownField)

		// Case-colliding duplicate key on POST /api/v1/connections -> 400 DUPLICATE_KEY
		reqDup := httptest.NewRequest(http.MethodPost, "/api/v1/connections", strings.NewReader(`{"provider":"fixture","Provider":"tbank","name":"Dup"}`))
		reqDup.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		reqDup.Header.Set("Content-Type", "application/json")
		recDup := httptest.NewRecorder()
		router.ServeHTTP(recDup, reqDup)
		assertRFC7807(t, recDup, http.StatusBadRequest, httpx.CodeDuplicateKey)

		// Literal null on POST /api/v1/imports/{id}/override -> 400 BAD_REQUEST
		reqNull := httptest.NewRequest(http.MethodPost, "/api/v1/imports/"+batchA.String()+"/override", strings.NewReader(`null`))
		reqNull.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		reqNull.Header.Set("Content-Type", "application/json")
		recNull := httptest.NewRecorder()
		router.ServeHTTP(recNull, reqNull)
		assertRFC7807(t, recNull, http.StatusBadRequest, httpx.CodeBadRequest)

		// Non-empty unknown field on optional-body POST /api/v1/imports/{id}/approve -> 400 UNKNOWN_FIELD
		reqOptBad := httptest.NewRequest(http.MethodPost, "/api/v1/imports/"+batchA.String()+"/approve", strings.NewReader(`{"force_bypass":true}`))
		reqOptBad.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		reqOptBad.Header.Set("Content-Type", "application/json")
		recOptBad := httptest.NewRecorder()
		router.ServeHTTP(recOptBad, reqOptBad)
		assertRFC7807(t, recOptBad, http.StatusBadRequest, httpx.CodeUnknownField)

		// Excessive lookback_days on POST /api/v1/connections/{id}/sync -> 400 VALIDATION_ERROR
		reqSyncBad := httptest.NewRequest(http.MethodPost, "/api/v1/connections/"+connA.String()+"/sync", strings.NewReader(`{"lookback_days":99999}`))
		reqSyncBad.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		reqSyncBad.Header.Set("Content-Type", "application/json")
		recSyncBad := httptest.NewRecorder()
		router.ServeHTTP(recSyncBad, reqSyncBad)
		assertRFC7807(t, recSyncBad, http.StatusBadRequest, httpx.CodeValidationError)

		// Unsupported Content-Type on POST /api/v1/auth/login -> 415
		reqCT := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"a@b.c","password":"Password123!"}`))
		reqCT.Header.Set("Content-Type", "text/plain")
		reqCT.RemoteAddr = "10.99.0.1:1111"
		recCT := httptest.NewRecorder()
		router.ServeHTTP(recCT, reqCT)
		assertRFC7807(t, recCT, http.StatusUnsupportedMediaType, httpx.CodeUnsupportedMediaType)

		// Oversized body (> 1 MiB) on PATCH /api/v1/accounts/{id} -> 413
		bigBody := `{"name":"` + strings.Repeat("A", 1024*1024+100) + `"}`
		reqBig := httptest.NewRequest(http.MethodPatch, "/api/v1/accounts/"+accA.String(), strings.NewReader(bigBody))
		reqBig.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		reqBig.Header.Set("Content-Type", "application/json")
		recBig := httptest.NewRecorder()
		router.ServeHTTP(recBig, reqBig)
		assertRFC7807(t, recBig, http.StatusRequestEntityTooLarge, httpx.CodePayloadTooLarge)

		// Logout idempotency: empty body -> 204, unknown field -> 400
		reqLogoutEmpty := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		recLogoutEmpty := httptest.NewRecorder()
		router.ServeHTTP(recLogoutEmpty, reqLogoutEmpty)
		if recLogoutEmpty.Code != http.StatusNoContent {
			t.Errorf("empty logout expected 204, got %d", recLogoutEmpty.Code)
		}
		reqLogoutBad := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", strings.NewReader(`{"extra":"bad"}`))
		reqLogoutBad.Header.Set("Content-Type", "application/json")
		recLogoutBad := httptest.NewRecorder()
		router.ServeHTTP(recLogoutBad, reqLogoutBad)
		assertRFC7807(t, recLogoutBad, http.StatusBadRequest, httpx.CodeUnknownField)
	})

	// =========================================================================
	// 6. Rate Limiting Anti-Spoofing (X-Forwarded-For ignored without trusted proxy)
	// =========================================================================
	t.Run("rate_limit_spoofed_xff_cannot_bypass", func(t *testing.T) {
		for i := 1; i <= 4; i++ {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"nobody@example.test","password":"WrongPassword123!"}`))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "198.51.100.77:5555"
			// Attacker rotates X-Forwarded-For on every attempt
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if i <= 3 {
				assertRFC7807(t, rec, http.StatusUnauthorized, httpx.CodeUnauthorized)
			} else {
				assertRFC7807(t, rec, http.StatusTooManyRequests, httpx.CodeRateLimited)
				if rec.Header().Get("Retry-After") == "" {
					t.Error("expected Retry-After header on 429 response")
				}
			}
		}
	})

	// =========================================================================
	// 7. Concurrent Barrier-Synchronized Multi-Tenant & RBAC Stress under -race
	// =========================================================================
	t.Run("concurrent_barrier_rbac_and_tenant_isolation", func(t *testing.T) {
		const workers = 12
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				switch idx % 3 {
				case 0: // ownerA reads accounts -> must only see Family A accounts
					req := httptest.NewRequest(http.MethodGet, "/api/v1/accounts", nil)
					req.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						errCh <- fmt.Errorf("ownerA list accounts status=%d", rec.Code)
						return
					}
					var accs []account.Account
					if err := json.Unmarshal(rec.Body.Bytes(), &accs); err != nil {
						errCh <- err
						return
					}
					for _, a := range accs {
						if a.FamilyID != ownerA.Family.ID {
							errCh <- fmt.Errorf("tenant bleed: ownerA saw family %s", a.FamilyID)
						}
					}
				case 1: // ownerB reads accounts -> must only see Family B accounts
					req := httptest.NewRequest(http.MethodGet, "/api/v1/accounts", nil)
					req.Header.Set("Authorization", "Bearer "+ownerB.AccessToken)
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						errCh <- fmt.Errorf("ownerB list accounts status=%d", rec.Code)
						return
					}
					var accs []account.Account
					if err := json.Unmarshal(rec.Body.Bytes(), &accs); err != nil {
						errCh <- err
						return
					}
					for _, a := range accs {
						if a.FamilyID != ownerB.Family.ID {
							errCh <- fmt.Errorf("tenant bleed: ownerB saw family %s", a.FamilyID)
						}
					}
				case 2: // viewerA tries write -> must always get 403
					req := httptest.NewRequest(http.MethodPatch, "/api/v1/accounts/"+accA.String(), strings.NewReader(`{"name":"RaceHack"}`))
					req.Header.Set("Authorization", "Bearer "+viewerUser.AccessToken)
					req.Header.Set("X-Family-ID", ownerA.Family.ID.String())
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != http.StatusForbidden {
						errCh <- fmt.Errorf("viewer write expected 403, got %d", rec.Code)
					}
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})

	// =========================================================================
	// 8. Verify Zero Sensitive Material Leaked into Structured Logs
	// =========================================================================
	t.Run("structured_logs_never_leak_tokens_or_passwords", func(t *testing.T) {
		logs := logBuf.String()
		for _, secret := range []string{ownerA.AccessToken, ownerB.AccessToken, "Stage41SecurePass!", "WrongPassword123!"} {
			if strings.Contains(logs, secret) {
				t.Errorf("structured logs leaked sensitive secret %q", secret)
			}
		}
	})
}
