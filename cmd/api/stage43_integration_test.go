package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/api"
	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/database"
)

func doAuthJSONWithHeaders(
	router http.Handler,
	method, path, token, familyHeader string,
	extraHeaders map[string]string,
	body string,
) *httptest.ResponseRecorder {
	var bodyReader *strings.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	} else {
		bodyReader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, bodyReader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if familyHeader != "" {
		req.Header.Set("X-Family-ID", familyHeader)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func TestStage43_FinancialMutations_Idempotency_CategoryArchive_Concurrency_Reconciliation(t *testing.T) {
	ensureStage41Migrated(t)
	ctx := context.Background()

	// Connect strictly as least-privilege family_app (fail-closed FORCE RLS + v28 idempotency_keys startup validation)
	pool, err := database.NewPool(ctx, stage41AppConnStr())
	if err != nil {
		t.Fatalf("database.NewPool (family_app) failed: %v", err)
	}
	defer pool.Close()

	// Admin pool strictly for test-only backdating expired_at and inspecting immutable DB evidence
	adminPool, err := pgxpool.New(ctx, "postgres://postgres:postgres@localhost:5432/family_finance_migration_test?sslmode=disable")
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	var logBuf bytes.Buffer
	testLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	authCfg := auth.DefaultConfig()
	authCfg.JWTSecret = "stage43-integration-secret-key-at-least-32-bytes!!"
	authCfg.RateLimits.RegisterPerIPLimit = 100

	router, err := setupRouter(pool, &authCfg, RouterOptions{Logger: testLogger})
	if err != nil {
		t.Fatalf("setupRouter failed: %v", err)
	}

	// Bootstrap Family A (ownerA, partnerA, viewerA) and Family B (ownerB)
	ownerA := registerUserViaHTTP(t, router, "s43-ownerA")
	partnerA := registerUserViaHTTP(t, router, "s43-partnerA")
	viewerA := registerUserViaHTTP(t, router, "s43-viewerA")
	ownerB := registerUserViaHTTP(t, router, "s43-ownerB")

	err = database.WithFamilyUserTx(ctx, pool, ownerA.Family.ID, ownerA.User.ID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'partner')`, ownerA.Family.ID, partnerA.User.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'viewer')`, ownerA.Family.ID, viewerA.User.ID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("add family A members failed: %v", err)
	}

	famAHdr := ownerA.Family.ID.String()
	famBHdr := ownerB.Family.ID.String()

	// Seed accounts, bank transactions, raw payloads, and system categories
	var (
		accOwnerRUB, accOwnerSavRUB, accOwnerUSD, accPartnerRUB, accArchRUB uuid.UUID
		sysCatExpenseID, sysCatIncomeID                                     uuid.UUID
		rawPayloadID                                                        uuid.UUID
		btPurchaseID, btPurchaseEntryID                                     uuid.UUID
		btPartnerPurchaseID, btPartnerEntryID                               uuid.UUID
		btTrSrc1, btTrDst1, tmSugg1ID                                       uuid.UUID
		btTrSrc2, btTrDst2, tmSugg2ID                                       uuid.UUID
		btLinkSrc, btLinkDst                                                uuid.UUID
		btRefundID                                                          uuid.UUID
		accB, btBID, entBID, catBID                                         uuid.UUID
	)
	tBase := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	fromStr := "2026-04-01T00:00:00Z"
	toStr := "2026-04-30T23:59:59Z"

	err = database.WithFamilyUserTx(ctx, pool, ownerA.Family.ID, ownerA.User.ID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT id FROM public.categories WHERE family_id = $1 AND is_system = TRUE AND type = 'expense' ORDER BY name ASC LIMIT 1
		`, ownerA.Family.ID).Scan(&sysCatExpenseID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			SELECT id FROM public.categories WHERE family_id = $1 AND is_system = TRUE AND type = 'income' ORDER BY name ASC LIMIT 1
		`, ownerA.Family.ID).Scan(&sysCatIncomeID); err != nil {
			return err
		}

		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'Owner Checking RUB', 'checking', 'RUB', 5000000, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID).Scan(&accOwnerRUB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'Owner Savings RUB', 'savings', 'RUB', 10000000, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID).Scan(&accOwnerSavRUB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'Owner USD', 'checking', 'USD', 200000, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID).Scan(&accOwnerUSD); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'Partner Cash RUB', 'cash', 'RUB', 100000, 'manual_initial', NOW()) RETURNING id
		`, ownerA.Family.ID, partnerA.User.ID).Scan(&accPartnerRUB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, is_archived)
			VALUES ($1, $2, 'Archived RUB', 'cash', 'RUB', TRUE) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID).Scan(&accArchRUB); err != nil {
			return err
		}

		// Raw payload for bank immutability proof
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.raw_bank_payloads (family_id, source, payload_hash, raw_json)
			VALUES ($1, 'fixture', 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', '{"raw":"immutable"}'::jsonb)
			RETURNING id
		`, ownerA.Family.ID).Scan(&rawPayloadID); err != nil {
			return err
		}

		insertBankTx := func(accID uuid.UUID, fp string, amt int64, opType, cls, desc string, ts time.Time) (uuid.UUID, uuid.UUID, error) {
			var bID, eID uuid.UUID
			if err := tx.QueryRow(ctx, `
				INSERT INTO public.bank_transactions (
					family_id, account_id, raw_payload_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time, merchant_name, raw_description
				) VALUES ($1, $2, $3, $4, 1, $5, 'RUB', $5, 'RUB', 'posted', $6, $7, $7, $8::varchar(255), $8::text)
				RETURNING id
			`, ownerA.Family.ID, accID, rawPayloadID, fp, amt, opType, ts, desc).Scan(&bID); err != nil {
				return uuid.Nil, uuid.Nil, err
			}
			if err := tx.QueryRow(ctx, `
				INSERT INTO public.accounting_entries (
					family_id, bank_transaction_id, account_id, amount_minor, currency, classification, entry_time
				) VALUES ($1, $2, $3, $4, 'RUB', $5, $6)
				RETURNING id
			`, ownerA.Family.ID, bID, accID, amt, cls, ts).Scan(&eID); err != nil {
				return uuid.Nil, uuid.Nil, err
			}
			return bID, eID, nil
		}

		var err error
		btPurchaseID, btPurchaseEntryID, err = insertBankTx(accOwnerRUB, "s43_fp_purchase_1", -100000, "purchase", "expense", "Supermarket Split Target", tBase)
		if err != nil {
			return err
		}
		btPartnerPurchaseID, btPartnerEntryID, err = insertBankTx(accPartnerRUB, "s43_fp_partner_1", -25000, "purchase", "expense", "Partner Coffee", tBase.Add(time.Hour))
		if err != nil {
			return err
		}
		btRefundID, _, err = insertBankTx(accOwnerRUB, "s43_fp_refund_1", 50000, "refund", "income", "Store Refund", tBase.Add(2*time.Hour))
		if err != nil {
			return err
		}

		// Suggested transfer match #1 (for confirm -> reject -> illegal re-confirm)
		btTrSrc1, _, err = insertBankTx(accOwnerRUB, "s43_fp_tr1_src", -300000, "transfer_out", "expense", "Transfer to Savings 1", tBase.Add(3*time.Hour))
		if err != nil {
			return err
		}
		btTrDst1, _, err = insertBankTx(accOwnerSavRUB, "s43_fp_tr1_dst", 300000, "transfer_in", "income", "Transfer from Checking 1", tBase.Add(3*time.Hour+time.Minute))
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.transfer_matches (
				family_id, source_bank_transaction_id, destination_bank_transaction_id,
				match_type, confidence_score, status, fee_minor, match_explanation
			) VALUES ($1, $2, $3, 'probable', 88.50, 'suggested', 0, '{"rule_version":"v1","tier":2,"scenario":"s43","evidence_codes":["exact_amount"],"summary":"test"}'::jsonb)
			RETURNING id
		`, ownerA.Family.ID, btTrSrc1, btTrDst1).Scan(&tmSugg1ID); err != nil {
			return err
		}

		// Suggested transfer match #2 (for concurrent confirm vs reject barrier)
		btTrSrc2, _, err = insertBankTx(accOwnerRUB, "s43_fp_tr2_src", -120000, "transfer_out", "expense", "Transfer to Savings 2", tBase.Add(4*time.Hour))
		if err != nil {
			return err
		}
		btTrDst2, _, err = insertBankTx(accOwnerSavRUB, "s43_fp_tr2_dst", 120000, "transfer_in", "income", "Transfer from Checking 2", tBase.Add(4*time.Hour+time.Minute))
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.transfer_matches (
				family_id, source_bank_transaction_id, destination_bank_transaction_id,
				match_type, confidence_score, status, fee_minor, match_explanation
			) VALUES ($1, $2, $3, 'probable', 85.00, 'suggested', 0, '{"rule_version":"v1","tier":2,"scenario":"s43","evidence_codes":["exact_amount"],"summary":"race"}'::jsonb)
			RETURNING id
		`, ownerA.Family.ID, btTrSrc2, btTrDst2).Scan(&tmSugg2ID); err != nil {
			return err
		}

		// Unmatched transfer pair for manual-link
		btLinkSrc, _, err = insertBankTx(accOwnerRUB, "s43_fp_link_src", -75000, "transfer_out", "expense", "Manual Link Out", tBase.Add(5*time.Hour))
		if err != nil {
			return err
		}
		btLinkDst, _, err = insertBankTx(accOwnerSavRUB, "s43_fp_link_dst", 75000, "transfer_in", "income", "Manual Link In", tBase.Add(5*time.Hour+2*time.Minute))
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		t.Fatalf("seed Family A failed: %v", err)
	}

	// Seed Family B for cross-family IDOR tests
	err = database.WithFamilyUserTx(ctx, pool, ownerB.Family.ID, ownerB.User.ID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT id FROM public.categories WHERE family_id = $1 AND is_system = TRUE LIMIT 1
		`, ownerB.Family.ID).Scan(&catBID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency)
			VALUES ($1, $2, 'FamB Checking', 'checking', 'RUB') RETURNING id
		`, ownerB.Family.ID, ownerB.User.ID).Scan(&accB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.bank_transactions (
				family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, posted_time, raw_description
			) VALUES ($1, $2, 's43_famB_fp1', 1, -50000, 'RUB', -50000, 'RUB', 'posted', 'purchase', $3, $3, 'FamB Purchase')
			RETURNING id
		`, ownerB.Family.ID, accB, tBase).Scan(&btBID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			INSERT INTO public.accounting_entries (
				family_id, bank_transaction_id, account_id, amount_minor, currency, classification, entry_time
			) VALUES ($1, $2, $3, -50000, 'RUB', 'expense', $4)
			RETURNING id
		`, ownerB.Family.ID, btBID, accB, tBase).Scan(&entBID)
	})
	if err != nil {
		t.Fatalf("seed Family B failed: %v", err)
	}

	// =========================================================================
	// 1. PERSISTENT IDEMPOTENCY PROTOCOL, CONCURRENCY, CRASH RECOVERY & AUTHZ
	// =========================================================================
	t.Run("idempotency_protocol_concurrency_crash_and_authz", func(t *testing.T) {
		validManualBody := fmt.Sprintf(`{"account_id":"%s","amount_minor":-35000,"currency":"RUB","classification":"expense","entry_time":"%s","user_comment":"Morning Coffee"}`,
			accOwnerRUB, tBase.Add(10*time.Minute).Format(time.RFC3339))

		// 1a. Missing Idempotency-Key -> 400 INVALID_IDEMPOTENCY_KEY
		rr := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr, nil, validManualBody)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("missing key: expected 400, got %d (%s)", rr.Code, rr.Body.String())
		}
		var prob httpx.Problem
		_ = json.Unmarshal(rr.Body.Bytes(), &prob)
		if prob.Code != api.CodeInvalidIdempotencyKey {
			t.Fatalf("expected %s, got %q", api.CodeInvalidIdempotencyKey, prob.Code)
		}

		// 1b. Invalid Idempotency-Key (whitespace/over-length) -> 400 INVALID_IDEMPOTENCY_KEY
		rr = doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "bad key with space"}, validManualBody)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("invalid key: expected 400, got %d", rr.Code)
		}

		// 1c. Boundary key lengths (1 and 128) succeed
		rrMin := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "k"}, validManualBody)
		if rrMin.Code != http.StatusCreated {
			t.Fatalf("len-1 key: expected 201, got %d (%s)", rrMin.Code, rrMin.Body.String())
		}
		var createdMin api.EntryMutationDTO
		_ = json.Unmarshal(rrMin.Body.Bytes(), &createdMin)

		maxKey := strings.Repeat("Z", 128)
		rrMax := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: maxKey}, validManualBody)
		if rrMax.Code != http.StatusCreated {
			t.Fatalf("len-128 key: expected 201, got %d (%s)", rrMax.Code, rrMax.Body.String())
		}

		// Clean up boundary entries so later reconciliation counts stay clean
		_ = doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+createdMin.ID.String(), ownerA.AccessToken, famAHdr, nil, "")
		var createdMax api.EntryMutationDTO
		_ = json.Unmarshal(rrMax.Body.Bytes(), &createdMax)
		_ = doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+createdMax.ID.String(), ownerA.AccessToken, famAHdr, nil, "")

		// 1d. Identical replay (different whitespace & key order) + simulated API process crash/restart (fresh router #2!)
		sentinelKey := "S43-CRASH-SENTINEL-KEY-987654"
		rr1 := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: sentinelKey}, validManualBody)
		if rr1.Code != http.StatusCreated {
			t.Fatalf("first create failed: %d (%s)", rr1.Code, rr1.Body.String())
		}
		if rr1.Header().Get(api.HeaderIdempotencyReplayed) != "" {
			t.Fatalf("first execution must not set Idempotency-Replayed header")
		}
		var firstCreated api.EntryMutationDTO
		_ = json.Unmarshal(rr1.Body.Bytes(), &firstCreated)

		// Construct brand-new router instance #2 (simulates full API process restart / lost response delivery)
		routerAfterRestart, err := setupRouter(pool, &authCfg, RouterOptions{Logger: testLogger})
		if err != nil {
			t.Fatalf("setupRouter after restart failed: %v", err)
		}
		// Semantically identical JSON with reordered keys and extra whitespace
		reorderedBody := fmt.Sprintf(`{ "user_comment" : "Morning Coffee" , "entry_time" : "%s" , "classification" : "expense" , "currency" : "RUB" , "amount_minor" : -35000 , "account_id" : "%s" }`,
			tBase.Add(10*time.Minute).Format(time.RFC3339), accOwnerRUB)
		rrReplay := doAuthJSONWithHeaders(routerAfterRestart, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: sentinelKey}, reorderedBody)
		if rrReplay.Code != http.StatusCreated {
			t.Fatalf("replayed create expected 201, got %d (%s)", rrReplay.Code, rrReplay.Body.String())
		}
		if rrReplay.Header().Get(api.HeaderIdempotencyReplayed) != "true" {
			t.Fatalf("expected Idempotency-Replayed: true on replay")
		}
		var replayed api.EntryMutationDTO
		_ = json.Unmarshal(rrReplay.Body.Bytes(), &replayed)
		if replayed.ID != firstCreated.ID {
			t.Fatalf("replay returned different entry ID: got %s, want %s", replayed.ID, firstCreated.ID)
		}

		// Verify raw sentinel key NEVER appeared in logs
		if strings.Contains(logBuf.String(), sentinelKey) {
			t.Fatalf("SECURITY VIOLATION: raw Idempotency-Key leaked into application logs")
		}

		// Verify cached response_body in DB contains no secrets / bearer tokens
		var cachedBodyStr string
		keyHash := api.HashIdempotencyKey(sentinelKey)
		if err := adminPool.QueryRow(ctx, `SELECT response_body::text FROM public.idempotency_keys WHERE family_id = $1 AND key_hash = $2`, ownerA.Family.ID, keyHash).Scan(&cachedBodyStr); err != nil {
			t.Fatalf("read cached idempotency body failed: %v", err)
		}
		if strings.Contains(cachedBodyStr, "Bearer") || strings.Contains(cachedBodyStr, ownerA.AccessToken) || strings.Contains(cachedBodyStr, "password") {
			t.Fatalf("SECURITY VIOLATION: cached idempotency response contains sensitive data")
		}

		// 1e. Same key + different payload -> 409 IDEMPOTENCY_CONFLICT
		diffBody := fmt.Sprintf(`{"account_id":"%s","amount_minor":-99000,"currency":"RUB","classification":"expense","entry_time":"%s","user_comment":"Different"}`,
			accOwnerRUB, tBase.Add(10*time.Minute).Format(time.RFC3339))
		rrConf := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: sentinelKey}, diffBody)
		if rrConf.Code != http.StatusConflict {
			t.Fatalf("mismatched payload expected 409, got %d (%s)", rrConf.Code, rrConf.Body.String())
		}
		_ = json.Unmarshal(rrConf.Body.Bytes(), &prob)
		if prob.Code != api.CodeIdempotencyConflict {
			t.Fatalf("expected %s, got %q", api.CodeIdempotencyConflict, prob.Code)
		}

		// 1f. Same key + different route -> independent execution (no cross-route replay)
		rrDiffRoute := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: sentinelKey}, `{"name":"IdempDiffRouteCat","type":"expense"}`)
		if rrDiffRoute.Code != http.StatusCreated {
			t.Fatalf("different route with same key expected 201, got %d (%s)", rrDiffRoute.Code, rrDiffRoute.Body.String())
		}
		if rrDiffRoute.Header().Get(api.HeaderIdempotencyReplayed) != "" {
			t.Fatalf("different route must not replay prior route's cached response")
		}

		// 1g. Same key + different user / different family -> isolated
		famBBody := fmt.Sprintf(`{"account_id":"%s","amount_minor":-10000,"currency":"RUB","classification":"expense","entry_time":"%s"}`,
			accB, tBase.Add(10*time.Minute).Format(time.RFC3339))
		rrFamB := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerB.AccessToken, famBHdr,
			map[string]string{api.HeaderIdempotencyKey: sentinelKey}, famBBody)
		if rrFamB.Code != http.StatusCreated || rrFamB.Header().Get(api.HeaderIdempotencyReplayed) != "" {
			t.Fatalf("family B with same key expected fresh 201, got %d replayed=%q", rrFamB.Code, rrFamB.Header().Get(api.HeaderIdempotencyReplayed))
		}

		// 1h. Transaction rollback on failed mutation -> no idempotency record persisted
		failKey := "s43-rollback-key"
		badCatBody := fmt.Sprintf(`{"account_id":"%s","amount_minor":-5000,"currency":"RUB","classification":"expense","category_id":"%s","entry_time":"%s"}`,
			accOwnerRUB, catBID, tBase.Add(11*time.Minute).Format(time.RFC3339)) // foreign family category -> 404
		rrFail := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: failKey}, badCatBody)
		if rrFail.Code != http.StatusNotFound {
			t.Fatalf("foreign category manual tx expected 404, got %d", rrFail.Code)
		}
		var failRowCnt int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.idempotency_keys WHERE family_id = $1 AND key_hash = $2`,
			ownerA.Family.ID, api.HashIdempotencyKey(failKey)).Scan(&failRowCnt)
		if failRowCnt != 0 {
			t.Fatalf("failed mutation must NOT persist idempotency record, found %d", failRowCnt)
		}
		// Retry same key with valid payload -> succeeds
		rrAfterFail := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: failKey}, validManualBody)
		if rrAfterFail.Code != http.StatusCreated {
			t.Fatalf("retry after failed tx expected 201, got %d (%s)", rrAfterFail.Code, rrAfterFail.Body.String())
		}
		var afterFailDTO api.EntryMutationDTO
		_ = json.Unmarshal(rrAfterFail.Body.Bytes(), &afterFailDTO)
		_ = doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+afterFailDTO.ID.String(), ownerA.AccessToken, famAHdr, nil, "")

		// 1i. Concurrent identical requests (5 goroutines behind start barrier) -> exactly 1 row created!
		concKey := "s43-concurrent-identical-key"
		concBody := fmt.Sprintf(`{"account_id":"%s","amount_minor":-12345,"currency":"RUB","classification":"expense","entry_time":"%s","user_comment":"ConcurrentCoffee"}`,
			accOwnerRUB, tBase.Add(15*time.Minute).Format(time.RFC3339))
		const workers = 5
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		type resRec struct {
			code     int
			replayed string
			id       uuid.UUID
		}
		results := make([]resRec, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				r := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
					map[string]string{api.HeaderIdempotencyKey: concKey}, concBody)
				var d api.EntryMutationDTO
				_ = json.Unmarshal(r.Body.Bytes(), &d)
				results[idx] = resRec{code: r.Code, replayed: r.Header().Get(api.HeaderIdempotencyReplayed), id: d.ID}
			}(i)
		}
		close(startCh)
		wg.Wait()

		var freshCount, replayCount int
		var sharedID uuid.UUID
		for i, res := range results {
			if res.code != http.StatusCreated {
				t.Fatalf("concurrent worker %d expected 201, got %d", i, res.code)
			}
			if sharedID == uuid.Nil {
				sharedID = res.id
			} else if res.id != sharedID {
				t.Fatalf("concurrent identical requests created duplicate IDs: %s vs %s", sharedID, res.id)
			}
			if res.replayed == "true" {
				replayCount++
			} else {
				freshCount++
			}
		}
		if freshCount != 1 || replayCount != workers-1 {
			t.Fatalf("expected 1 fresh and %d replayed, got fresh=%d replay=%d", workers-1, freshCount, replayCount)
		}
		var dbConcCnt int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1 AND user_comment = 'ConcurrentCoffee'`, ownerA.Family.ID).Scan(&dbConcCnt)
		if dbConcCnt != 1 {
			t.Fatalf("expected exactly 1 DB entry from 5 concurrent identical requests, got %d", dbConcCnt)
		}
		_ = doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+sharedID.String(), ownerA.AccessToken, famAHdr, nil, "")

		// 1j. Concurrent mismatched payloads with same key (barrier) -> 1 commits (201), 1 conflicts (409)
		raceKey := "s43-concurrent-mismatch-key"
		raceBody1 := fmt.Sprintf(`{"account_id":"%s","amount_minor":-11111,"currency":"RUB","classification":"expense","entry_time":"%s","user_comment":"RacePayload1"}`,
			accOwnerRUB, tBase.Add(16*time.Minute).Format(time.RFC3339))
		raceBody2 := fmt.Sprintf(`{"account_id":"%s","amount_minor":-22222,"currency":"RUB","classification":"expense","entry_time":"%s","user_comment":"RacePayload2"}`,
			accOwnerRUB, tBase.Add(16*time.Minute).Format(time.RFC3339))
		raceStart := make(chan struct{})
		raceCodes := make([]int, 2)
		raceIDs := make([]uuid.UUID, 2)
		var rwg sync.WaitGroup
		for i, b := range []string{raceBody1, raceBody2} {
			rwg.Add(1)
			go func(idx int, body string) {
				defer rwg.Done()
				<-raceStart
				r := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
					map[string]string{api.HeaderIdempotencyKey: raceKey}, body)
				raceCodes[idx] = r.Code
				var d api.EntryMutationDTO
				_ = json.Unmarshal(r.Body.Bytes(), &d)
				raceIDs[idx] = d.ID
			}(i, b)
		}
		close(raceStart)
		rwg.Wait()
		if !((raceCodes[0] == http.StatusCreated && raceCodes[1] == http.StatusConflict) ||
			(raceCodes[1] == http.StatusCreated && raceCodes[0] == http.StatusConflict)) {
			t.Fatalf("concurrent mismatched payloads expected one 201 and one 409, got %v", raceCodes)
		}
		for i, c := range raceCodes {
			if c == http.StatusCreated && raceIDs[i] != uuid.Nil {
				_ = doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+raceIDs[i].String(), ownerA.AccessToken, famAHdr, nil, "")
			}
		}

		// 1k. Expired-key replacement + bounded PurgeExpired
		if _, err := adminPool.Exec(ctx, `
			UPDATE public.idempotency_keys
			SET created_at = NOW() - INTERVAL '48 hours',
			    expires_at = NOW() - INTERVAL '1 hour'
			WHERE family_id = $1 AND key_hash = $2 AND route_key = 'POST /api/v1/manual-transactions'
		`, ownerA.Family.ID, keyHash); err != nil {
			t.Fatalf("backdate expires_at failed: %v", err)
		}
		rrExpired := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: sentinelKey}, validManualBody)
		if rrExpired.Code != http.StatusCreated {
			t.Fatalf("expired key replacement expected 201, got %d (%s)", rrExpired.Code, rrExpired.Body.String())
		}
		if rrExpired.Header().Get(api.HeaderIdempotencyReplayed) != "" {
			t.Fatalf("expired key must NEVER replay old response")
		}
		var freshAfterExpiry api.EntryMutationDTO
		_ = json.Unmarshal(rrExpired.Body.Bytes(), &freshAfterExpiry)
		if freshAfterExpiry.ID == firstCreated.ID {
			t.Fatalf("expired key unexpectedly replayed old entity ID %s", firstCreated.ID)
		}
		// Clean up both manual entries
		_ = doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+firstCreated.ID.String(), ownerA.AccessToken, famAHdr, nil, "")
		_ = doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+freshAfterExpiry.ID.String(), ownerA.AccessToken, famAHdr, nil, "")

		// Test bounded PurgeExpired
		if _, err := adminPool.Exec(ctx, `
			UPDATE public.idempotency_keys
			SET created_at = NOW() - INTERVAL '48 hours',
			    expires_at = NOW() - INTERVAL '1 minute'
			WHERE family_id = $1 AND key_hash = $2 AND route_key = 'POST /api/v1/categories'
		`, ownerA.Family.ID, keyHash); err != nil {
			t.Fatalf("backdate category key failed: %v", err)
		}
		store := api.NewIdempotencyStore(pool, api.DefaultIdempotencyTTL)
		purged, err := store.PurgeExpired(ctx, ownerA.Family.ID, 10)
		if err != nil || purged < 1 {
			t.Fatalf("PurgeExpired expected >=1 purged, got %d err=%v", purged, err)
		}

		// 1l. Replay MUST enforce current authorization: partner commits -> downgraded to viewer -> replay blocked 403!
		partnerKey := "s43-partner-authz-replay-key"
		partnerBody := fmt.Sprintf(`{"account_id":"%s","amount_minor":-7000,"currency":"RUB","classification":"expense","entry_time":"%s"}`,
			accPartnerRUB, tBase.Add(20*time.Minute).Format(time.RFC3339))
		rrP1 := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: partnerKey}, partnerBody)
		if rrP1.Code != http.StatusCreated {
			t.Fatalf("partner create expected 201, got %d (%s)", rrP1.Code, rrP1.Body.String())
		}
		var pEntry api.EntryMutationDTO
		_ = json.Unmarshal(rrP1.Body.Bytes(), &pEntry)

		// Downgrade partnerA to viewer in DB
		if _, err := adminPool.Exec(ctx, `UPDATE public.family_members SET role = 'viewer' WHERE family_id = $1 AND user_id = $2`, ownerA.Family.ID, partnerA.User.ID); err != nil {
			t.Fatalf("downgrade partnerA failed: %v", err)
		}
		rrPReplayDenied := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: partnerKey}, partnerBody)
		if rrPReplayDenied.Code != http.StatusForbidden {
			t.Fatalf("downgraded viewer replay MUST return 403, got %d (%s)", rrPReplayDenied.Code, rrPReplayDenied.Body.String())
		}
		// Unauthenticated replay -> 401
		rrUnauth := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", "", famAHdr,
			map[string]string{api.HeaderIdempotencyKey: partnerKey}, partnerBody)
		if rrUnauth.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated replay MUST return 401, got %d", rrUnauth.Code)
		}
		// Restore partnerA role and delete temporary manual entry
		_, _ = adminPool.Exec(ctx, `UPDATE public.family_members SET role = 'partner' WHERE family_id = $1 AND user_id = $2`, ownerA.Family.ID, partnerA.User.ID)
		_ = doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+pEntry.ID.String(), ownerA.AccessToken, famAHdr, nil, "")
	})

	// =========================================================================
	// 2. CUSTOM CATEGORIES, HIERARCHY, SOFT ARCHIVAL & CONCURRENCY
	// =========================================================================
	t.Run("categories_hierarchy_soft_archive_and_concurrency", func(t *testing.T) {
		// Create depth 1 (root), depth 2 (child), depth 3 (grandchild)
		rrRoot := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "cat-root-1"}, `{"name":"Custom Food","type":"expense","color":"#2ECC71"}`)
		if rrRoot.Code != http.StatusCreated {
			t.Fatalf("create root category expected 201, got %d (%s)", rrRoot.Code, rrRoot.Body.String())
		}
		var catRoot api.CategoryDTO
		_ = json.Unmarshal(rrRoot.Body.Bytes(), &catRoot)

		rrChild := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "cat-child-1"}, fmt.Sprintf(`{"name":"Organic","type":"expense","parent_id":"%s"}`, catRoot.ID))
		if rrChild.Code != http.StatusCreated {
			t.Fatalf("partner create child category expected 201, got %d (%s)", rrChild.Code, rrChild.Body.String())
		}
		var catChild api.CategoryDTO
		_ = json.Unmarshal(rrChild.Body.Bytes(), &catChild)

		rrGrand := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "cat-grand-1"}, fmt.Sprintf(`{"name":"Farmers Market","type":"expense","parent_id":"%s"}`, catChild.ID))
		if rrGrand.Code != http.StatusCreated {
			t.Fatalf("create depth-3 category expected 201, got %d (%s)", rrGrand.Code, rrGrand.Body.String())
		}
		var catGrand api.CategoryDTO
		_ = json.Unmarshal(rrGrand.Body.Bytes(), &catGrand)

		// Depth 4 rejected -> 422 CATEGORY_DEPTH_EXCEEDED
		rrD4 := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "cat-d4"}, fmt.Sprintf(`{"name":"TooDeep","type":"expense","parent_id":"%s"}`, catGrand.ID))
		if rrD4.Code != http.StatusUnprocessableEntity {
			t.Fatalf("depth 4 expected 422, got %d (%s)", rrD4.Code, rrD4.Body.String())
		}

		// Self-parent and cycle rejected -> 422 CATEGORY_CYCLE
		rrSelf := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+catRoot.ID.String(), ownerA.AccessToken, famAHdr,
			nil, fmt.Sprintf(`{"parent_id":"%s"}`, catRoot.ID))
		if rrSelf.Code != http.StatusUnprocessableEntity {
			t.Fatalf("self-parent expected 422, got %d", rrSelf.Code)
		}
		rrCycle := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+catRoot.ID.String(), ownerA.AccessToken, famAHdr,
			nil, fmt.Sprintf(`{"parent_id":"%s"}`, catGrand.ID))
		if rrCycle.Code != http.StatusUnprocessableEntity {
			t.Fatalf("ancestor cycle expected 422, got %d", rrCycle.Code)
		}

		// Cross-family parent rejected -> 404
		rrCrossParent := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "cat-cross-parent"}, fmt.Sprintf(`{"name":"CrossFam","type":"expense","parent_id":"%s"}`, catBID))
		if rrCrossParent.Code != http.StatusNotFound {
			t.Fatalf("cross-family parent expected 404, got %d", rrCrossParent.Code)
		}

		// System category protection -> 403
		rrSysPatch := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+sysCatExpenseID.String(), ownerA.AccessToken, famAHdr,
			nil, `{"name":"Hacked"}`)
		if rrSysPatch.Code != http.StatusForbidden {
			t.Fatalf("system category PATCH expected 403, got %d", rrSysPatch.Code)
		}
		rrSysArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories/"+sysCatExpenseID.String()+"/archive", ownerA.AccessToken, famAHdr, nil, "")
		if rrSysArch.Code != http.StatusForbidden {
			t.Fatalf("system category archive expected 403, got %d", rrSysArch.Code)
		}

		// Assign catRoot to a historical accounting entry and a categorization rule BEFORE archiving
		rrAssign := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/transactions/entries/"+btPurchaseEntryID.String()+"/category", ownerA.AccessToken, famAHdr,
			nil, fmt.Sprintf(`{"category_id":"%s","reason":"test archive preservation"}`, catRoot.ID))
		if rrAssign.Code != http.StatusOK {
			t.Fatalf("assign catRoot expected 200, got %d (%s)", rrAssign.Code, rrAssign.Body.String())
		}
		rrRule := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "rule-for-archive-cat"},
			fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":"organic_shop","priority":50}`, catRoot.ID))
		if rrRule.Code != http.StatusCreated {
			t.Fatalf("create rule for catRoot expected 201, got %d (%s)", rrRule.Code, rrRule.Body.String())
		}
		var ruleForArchive api.CategorizationRuleDTO
		_ = json.Unmarshal(rrRule.Body.Bytes(), &ruleForArchive)

		// Owner-only archival: viewer and partner MUST get 403!
		rrVArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories/"+catRoot.ID.String()+"/archive", viewerA.AccessToken, famAHdr, nil, "")
		if rrVArch.Code != http.StatusForbidden {
			t.Fatalf("viewer archive expected 403, got %d", rrVArch.Code)
		}
		rrPArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories/"+catRoot.ID.String()+"/archive", partnerA.AccessToken, famAHdr, nil, "")
		if rrPArch.Code != http.StatusForbidden {
			t.Fatalf("partner archive expected 403 (owner-only), got %d", rrPArch.Code)
		}
		rrPDel := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/categories/"+catRoot.ID.String(), partnerA.AccessToken, famAHdr, nil, "")
		if rrPDel.Code != http.StatusForbidden {
			t.Fatalf("partner DELETE category expected 403 (owner-only), got %d", rrPDel.Code)
		}

		// Owner archives catRoot -> 200, preserves children, rules, and historical entries!
		rrArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories/"+catRoot.ID.String()+"/archive", ownerA.AccessToken, famAHdr, nil, "")
		if rrArch.Code != http.StatusOK {
			t.Fatalf("owner archive expected 200, got %d (%s)", rrArch.Code, rrArch.Body.String())
		}
		var archivedCat api.CategoryDTO
		_ = json.Unmarshal(rrArch.Body.Bytes(), &archivedCat)
		if !archivedCat.IsArchived || archivedCat.ArchivedAt == nil {
			t.Fatalf("expected is_archived=true and non-nil archived_at, got %+v", archivedCat)
		}

		// Verify child category, rule, and historical accounting entry are 100% preserved
		rrGetChild := doAuthJSONWithHeaders(router, http.MethodGet, "/api/v1/categories/"+catChild.ID.String(), ownerA.AccessToken, famAHdr, nil, "")
		if rrGetChild.Code != http.StatusOK {
			t.Fatalf("child category was unexpectedly deleted on parent archive: %d", rrGetChild.Code)
		}
		rrGetRule := doAuthJSONWithHeaders(router, http.MethodGet, "/api/v1/rules/"+ruleForArchive.ID.String(), ownerA.AccessToken, famAHdr, nil, "")
		if rrGetRule.Code != http.StatusOK {
			t.Fatalf("rule referencing archived category was unexpectedly deleted: %d", rrGetRule.Code)
		}
		rrGetTx := doAuthJSONWithHeaders(router, http.MethodGet, "/api/v1/transactions/"+btPurchaseID.String(), ownerA.AccessToken, famAHdr, nil, "")
		if rrGetTx.Code != http.StatusOK || !strings.Contains(rrGetTx.Body.String(), catRoot.ID.String()) {
			t.Fatalf("historical transaction lost archived category reference: code=%d body=%s", rrGetTx.Code, rrGetTx.Body.String())
		}

		// Default active category list EXCLUDES archived category; ?include_archived=true & GET /{id} INCLUDE it
		rrActiveList := doAuthJSONWithHeaders(router, http.MethodGet, "/api/v1/categories?limit=100", ownerA.AccessToken, famAHdr, nil, "")
		if rrActiveList.Code != http.StatusOK {
			t.Fatalf("list active categories failed: %d", rrActiveList.Code)
		}
		var activePage struct {
			Items []api.CategoryDTO `json:"items"`
		}
		if err := json.Unmarshal(rrActiveList.Body.Bytes(), &activePage); err != nil {
			t.Fatalf("decode active categories: %v", err)
		}
		for _, item := range activePage.Items {
			if item.ID == catRoot.ID {
				t.Fatalf("archived category %s must NOT appear in default active GET /api/v1/categories", catRoot.ID)
			}
		}
		rrAllList := doAuthJSONWithHeaders(router, http.MethodGet, "/api/v1/categories?limit=100&include_archived=true", ownerA.AccessToken, famAHdr, nil, "")
		if rrAllList.Code != http.StatusOK {
			t.Fatalf("list include_archived categories failed: %d", rrAllList.Code)
		}
		var allPage struct {
			Items []api.CategoryDTO `json:"items"`
		}
		if err := json.Unmarshal(rrAllList.Body.Bytes(), &allPage); err != nil {
			t.Fatalf("decode all categories: %v", err)
		}
		foundArchivedInAll := false
		for _, item := range allPage.Items {
			if item.ID == catRoot.ID && item.IsArchived {
				foundArchivedInAll = true
				break
			}
		}
		if !foundArchivedInAll {
			t.Fatalf("archived category %s must appear with is_archived=true when include_archived=true", catRoot.ID)
		}
		rrDetailArch := doAuthJSONWithHeaders(router, http.MethodGet, "/api/v1/categories/"+catRoot.ID.String(), viewerA.AccessToken, famAHdr, nil, "")
		if rrDetailArch.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/categories/{id} must remain accessible for archived category, got %d", rrDetailArch.Code)
		}

		// Archived category rejected for new manual tx, category override, new rule, updated active rule, and new child
		rrNewChildArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "child-under-arch"}, fmt.Sprintf(`{"name":"UnderArchived","type":"expense","parent_id":"%s"}`, catRoot.ID))
		if rrNewChildArch.Code != http.StatusConflict {
			t.Fatalf("child under archived parent expected 409, got %d", rrNewChildArch.Code)
		}
		rrNewRuleArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "rule-on-arch"}, fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":"x"}`, catRoot.ID))
		if rrNewRuleArch.Code != http.StatusConflict {
			t.Fatalf("rule on archived category expected 409, got %d", rrNewRuleArch.Code)
		}
		rrOverrideArch := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/transactions/entries/"+btPurchaseEntryID.String()+"/category", ownerA.AccessToken, famAHdr,
			nil, fmt.Sprintf(`{"category_id":"%s"}`, catRoot.ID))
		if rrOverrideArch.Code != http.StatusConflict {
			t.Fatalf("override to archived category expected 409, got %d", rrOverrideArch.Code)
		}
		rrManualArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "manual-on-arch"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-1000,"currency":"RUB","classification":"expense","category_id":"%s","entry_time":"%s"}`,
				accOwnerRUB, catRoot.ID, tBase.Format(time.RFC3339)))
		if rrManualArch.Code != http.StatusConflict {
			t.Fatalf("manual tx on archived category expected 409, got %d", rrManualArch.Code)
		}

		// Disabling existing rule pointing to archived category is ALLOWED; re-enabling is REJECTED (409)
		rrDisableRule := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/rules/"+ruleForArchive.ID.String(), ownerA.AccessToken, famAHdr,
			nil, `{"is_active":false}`)
		if rrDisableRule.Code != http.StatusOK {
			t.Fatalf("disabling rule on archived category expected 200, got %d (%s)", rrDisableRule.Code, rrDisableRule.Body.String())
		}
		rrReenableRule := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/rules/"+ruleForArchive.ID.String(), ownerA.AccessToken, famAHdr,
			nil, `{"is_active":true}`)
		if rrReenableRule.Code != http.StatusConflict {
			t.Fatalf("re-enabling rule on archived category expected 409, got %d", rrReenableRule.Code)
		}

		// Concurrent child creation vs archive + Concurrent rule creation vs archive (real barriers, 0 deadlocks)
		for round := 0; round < 3; round++ {
			rrTmp := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
				map[string]string{api.HeaderIdempotencyKey: fmt.Sprintf("race-cat-%d", round)},
				fmt.Sprintf(`{"name":"RaceCat%d","type":"expense"}`, round))
			if rrTmp.Code != http.StatusCreated {
				t.Fatalf("create race cat failed: %d", rrTmp.Code)
			}
			var raceCat api.CategoryDTO
			_ = json.Unmarshal(rrTmp.Body.Bytes(), &raceCat)

			start := make(chan struct{})
			var wg sync.WaitGroup
			var childCode, ruleCode, archCode int
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				r := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
					map[string]string{api.HeaderIdempotencyKey: fmt.Sprintf("race-child-%d", round)},
					fmt.Sprintf(`{"name":"RaceChild%d","type":"expense","parent_id":"%s"}`, round, raceCat.ID))
				childCode = r.Code
			}()
			go func() {
				defer wg.Done()
				<-start
				r := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", ownerA.AccessToken, famAHdr,
					map[string]string{api.HeaderIdempotencyKey: fmt.Sprintf("race-rule-%d", round)},
					fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":"race_%d"}`, raceCat.ID, round))
				ruleCode = r.Code
			}()
			go func() {
				defer wg.Done()
				<-start
				r := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories/"+raceCat.ID.String()+"/archive", ownerA.AccessToken, famAHdr, nil, "")
				archCode = r.Code
			}()
			close(start)
			wg.Wait()

			if archCode != http.StatusOK {
				t.Fatalf("round %d: archive expected 200, got %d", round, archCode)
			}
			if childCode != http.StatusCreated && childCode != http.StatusConflict {
				t.Fatalf("round %d: concurrent child creation expected 201 or 409, got %d", round, childCode)
			}
			if ruleCode != http.StatusCreated && ruleCode != http.StatusConflict {
				t.Fatalf("round %d: concurrent rule creation expected 201 or 409, got %d", round, ruleCode)
			}
		}
	})

	// =========================================================================
	// 3. RBAC, IDOR, IMMUTABILITY, SPLITS, TRANSFERS, CONCURRENCY & RECONCILIATION
	// =========================================================================
	t.Run("mutations_rbac_idor_immutability_splits_transfers_reconciliation", func(t *testing.T) {
		// 3a. Viewer rejected (403) across EVERY mutation endpoint
		viewerProbes := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPatch, "/api/v1/transactions/entries/" + btPurchaseEntryID.String() + "/category", fmt.Sprintf(`{"category_id":"%s"}`, sysCatExpenseID)},
			{http.MethodDelete, "/api/v1/transactions/entries/" + btPurchaseEntryID.String() + "/category", ""},
			{http.MethodPost, "/api/v1/rules", fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":"v"}`, sysCatExpenseID)},
			{http.MethodPost, "/api/v1/manual-transactions", fmt.Sprintf(`{"account_id":"%s","amount_minor":-100,"currency":"RUB","classification":"expense","entry_time":"%s"}`, accOwnerRUB, tBase.Format(time.RFC3339))},
			{http.MethodPut, "/api/v1/transactions/" + btPurchaseID.String() + "/splits", `{"splits":[{"amount_minor":-50000},{"amount_minor":-50000}]}`},
			{http.MethodDelete, "/api/v1/transactions/" + btPurchaseID.String() + "/splits", ""},
			{http.MethodPost, "/api/v1/transfers/" + tmSugg1ID.String() + "/confirm", ""},
			{http.MethodPost, "/api/v1/transfers/" + tmSugg1ID.String() + "/reject", `{"reason":"no"}`},
			{http.MethodPost, "/api/v1/transfers/manual-link", fmt.Sprintf(`{"source_bank_transaction_id":"%s","destination_bank_transaction_id":"%s"}`, btLinkSrc, btLinkDst)},
			{http.MethodPost, "/api/v1/categories", `{"name":"ViewerCat","type":"expense"}`},
		}
		for _, vp := range viewerProbes {
			rr := doAuthJSONWithHeaders(router, vp.method, vp.path, viewerA.AccessToken, famAHdr,
				map[string]string{api.HeaderIdempotencyKey: "viewer-probe-key"}, vp.body)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("viewer %s %s expected 403, got %d (%s)", vp.method, vp.path, rr.Code, rr.Body.String())
			}
		}

		// 3b. Cross-account authorization: partnerA blocked (403) on ownerA's account, allowed on partnerA's own account!
		rrPartnerOnOwnerManual := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "p-on-owner-manual"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-5000,"currency":"RUB","classification":"expense","entry_time":"%s"}`, accOwnerRUB, tBase.Format(time.RFC3339)))
		if rrPartnerOnOwnerManual.Code != http.StatusForbidden {
			t.Fatalf("partner creating manual tx on owner account expected 403, got %d", rrPartnerOnOwnerManual.Code)
		}
		rrPartnerOnOwnerSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btPurchaseID.String()+"/splits", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "p-on-owner-split"},
			`{"splits":[{"amount_minor":-50000},{"amount_minor":-50000}]}`)
		if rrPartnerOnOwnerSplit.Code != http.StatusForbidden {
			t.Fatalf("partner splitting owner tx expected 403, got %d", rrPartnerOnOwnerSplit.Code)
		}
		rrPartnerOnOwnerCat := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/transactions/entries/"+btPurchaseEntryID.String()+"/category", partnerA.AccessToken, famAHdr,
			nil, fmt.Sprintf(`{"category_id":"%s"}`, sysCatExpenseID))
		if rrPartnerOnOwnerCat.Code != http.StatusForbidden {
			t.Fatalf("partner overriding owner entry category expected 403, got %d", rrPartnerOnOwnerCat.Code)
		}
		rrPartnerOnOwnerTr := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/"+tmSugg1ID.String()+"/confirm", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "p-on-owner-tr"}, "")
		if rrPartnerOnOwnerTr.Code != http.StatusForbidden {
			t.Fatalf("partner confirming owner transfer expected 403, got %d", rrPartnerOnOwnerTr.Code)
		}
		// Partner succeeds on partnerA's OWN account entry!
		rrPartnerOwnCat := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/transactions/entries/"+btPartnerEntryID.String()+"/category", partnerA.AccessToken, famAHdr,
			nil, fmt.Sprintf(`{"category_id":"%s","reason":"my coffee"}`, sysCatExpenseID))
		if rrPartnerOwnCat.Code != http.StatusOK {
			t.Fatalf("partner overriding own entry category expected 200, got %d (%s)", rrPartnerOwnCat.Code, rrPartnerOwnCat.Body.String())
		}
		// Partner clears own override via DELETE
		rrPartnerClearCat := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/transactions/entries/"+btPartnerEntryID.String()+"/category", partnerA.AccessToken, famAHdr, nil, "")
		if rrPartnerClearCat.Code != http.StatusOK {
			t.Fatalf("partner clearing own entry category expected 200, got %d (%s)", rrPartnerClearCat.Code, rrPartnerClearCat.Body.String())
		}
		// Partner splits & un-splits own account transaction
		rrPartnerOwnSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btPartnerPurchaseID.String()+"/splits", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "partner-own-split"}, `{"splits":[{"amount_minor":-10000},{"amount_minor":-15000}]}`)
		if rrPartnerOwnSplit.Code != http.StatusOK {
			t.Fatalf("partner splitting own tx expected 200, got %d (%s)", rrPartnerOwnSplit.Code, rrPartnerOwnSplit.Body.String())
		}
		rrPartnerOwnUnsplit := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/transactions/"+btPartnerPurchaseID.String()+"/splits", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "partner-own-unsplit"}, "")
		if rrPartnerOwnUnsplit.Code != http.StatusOK {
			t.Fatalf("partner removing own splits expected 200, got %d (%s)", rrPartnerOwnUnsplit.Code, rrPartnerOwnUnsplit.Body.String())
		}
		var collapsedPartner api.TransactionSplitsDTO
		_ = json.Unmarshal(rrPartnerOwnUnsplit.Body.Bytes(), &collapsedPartner)
		if len(collapsedPartner.Entries) == 1 {
			btPartnerEntryID = collapsedPartner.Entries[0].ID
		}

		// 3c. User-scope rule ownership: partner creates scope='user' rule -> owner CANNOT mutate or delete it (403)
		rrUserRule := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "partner-user-rule"},
			fmt.Sprintf(`{"category_id":"%s","scope":"user","rule_type":"merchant_name_contains","match_value":"latte","priority":20}`, sysCatExpenseID))
		if rrUserRule.Code != http.StatusCreated {
			t.Fatalf("partner user-scoped rule create expected 201, got %d (%s)", rrUserRule.Code, rrUserRule.Body.String())
		}
		var partnerRule api.CategorizationRuleDTO
		_ = json.Unmarshal(rrUserRule.Body.Bytes(), &partnerRule)

		rrOwnerHijack := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/rules/"+partnerRule.ID.String(), ownerA.AccessToken, famAHdr,
			nil, `{"priority":5}`)
		if rrOwnerHijack.Code != http.StatusForbidden {
			t.Fatalf("mutating another user's personal rule expected 403, got %d", rrOwnerHijack.Code)
		}
		rrOwnerDelHijack := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/rules/"+partnerRule.ID.String(), ownerA.AccessToken, famAHdr, nil, "")
		if rrOwnerDelHijack.Code != http.StatusForbidden {
			t.Fatalf("deleting another user's personal rule expected 403, got %d", rrOwnerDelHijack.Code)
		}
		// Partner updates & deletes their own personal rule -> succeeds
		rrPartnerPatchRule := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/rules/"+partnerRule.ID.String(), partnerA.AccessToken, famAHdr,
			nil, `{"is_active":false}`)
		if rrPartnerPatchRule.Code != http.StatusOK {
			t.Fatalf("partner updating own rule expected 200, got %d", rrPartnerPatchRule.Code)
		}
		// Partner deletes their own personal rule -> succeeds
		rrPartnerDelRule := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/rules/"+partnerRule.ID.String(), partnerA.AccessToken, famAHdr, nil, "")
		if rrPartnerDelRule.Code != http.StatusNoContent {
			t.Fatalf("partner deleting own rule expected 204, got %d", rrPartnerDelRule.Code)
		}

		// FINDING-4.3-001 regression: partner cannot strip account_id or delete owner's account-scoped family rule!
		rrOwnerAccRule := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "owner-acc-scoped-rule"},
			fmt.Sprintf(`{"category_id":"%s","scope":"family","account_id":"%s","rule_type":"merchant_name_contains","match_value":"owner_only_shop"}`, sysCatExpenseID, accOwnerRUB))
		if rrOwnerAccRule.Code != http.StatusCreated {
			t.Fatalf("owner account-scoped rule create expected 201, got %d", rrOwnerAccRule.Code)
		}
		var ownerAccRule api.CategorizationRuleDTO
		_ = json.Unmarshal(rrOwnerAccRule.Body.Bytes(), &ownerAccRule)
		rrPartnerStripAcc := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/rules/"+ownerAccRule.ID.String(), partnerA.AccessToken, famAHdr,
			nil, `{"clear_account_id":true}`)
		if rrPartnerStripAcc.Code != http.StatusForbidden {
			t.Fatalf("FINDING-4.3-001 regression: partner stripping owner account_id expected 403, got %d", rrPartnerStripAcc.Code)
		}
		rrPartnerDelOwnerAccRule := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/rules/"+ownerAccRule.ID.String(), partnerA.AccessToken, famAHdr, nil, "")
		if rrPartnerDelOwnerAccRule.Code != http.StatusForbidden {
			t.Fatalf("FINDING-4.3-001 regression: partner deleting owner account-scoped rule expected 403, got %d", rrPartnerDelOwnerAccRule.Code)
		}

		// FINDING-4.3-002 regression: PATCH /category omitting category_id returns 400; explicit null clears!
		rrOmittedCat := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/transactions/entries/"+btPartnerEntryID.String()+"/category", partnerA.AccessToken, famAHdr,
			nil, `{"reason":"missing category_id"}`)
		if rrOmittedCat.Code != http.StatusBadRequest {
			t.Fatalf("FINDING-4.3-002 regression: omitted category_id expected 400, got %d", rrOmittedCat.Code)
		}
		rrExplicitNullCat := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/transactions/entries/"+btPartnerEntryID.String()+"/category", partnerA.AccessToken, famAHdr,
			nil, `{"category_id":null,"reason":"explicit clear"}`)
		if rrExplicitNullCat.Code != http.StatusOK {
			t.Fatalf("explicit null category_id expected 200, got %d (%s)", rrExplicitNullCat.Code, rrExplicitNullCat.Body.String())
		}

		// Concurrent 2-cycle reparenting barrier (A->B vs B->A): one succeeds (200), one fails with 422 CATEGORY_CYCLE!
		rrCatA := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "cyc-cat-a"}, `{"name":"CycleA","type":"expense"}`)
		rrCatB := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "cyc-cat-b"}, `{"name":"CycleB","type":"expense"}`)
		var cycA, cycB api.CategoryDTO
		_ = json.Unmarshal(rrCatA.Body.Bytes(), &cycA)
		_ = json.Unmarshal(rrCatB.Body.Bytes(), &cycB)
		cycStart := make(chan struct{})
		var cycWG sync.WaitGroup
		cycCodes := make([]int, 2)
		cycWG.Add(2)
		go func() {
			defer cycWG.Done()
			<-cycStart
			r := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+cycA.ID.String(), ownerA.AccessToken, famAHdr,
				nil, fmt.Sprintf(`{"parent_id":"%s"}`, cycB.ID))
			cycCodes[0] = r.Code
		}()
		go func() {
			defer cycWG.Done()
			<-cycStart
			r := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+cycB.ID.String(), ownerA.AccessToken, famAHdr,
				nil, fmt.Sprintf(`{"parent_id":"%s"}`, cycA.ID))
			cycCodes[1] = r.Code
		}()
		close(cycStart)
		cycWG.Wait()
		if !((cycCodes[0] == http.StatusOK && cycCodes[1] == http.StatusUnprocessableEntity) ||
			(cycCodes[1] == http.StatusOK && cycCodes[0] == http.StatusUnprocessableEntity)) {
			t.Fatalf("concurrent 2-cycle reparenting expected one 200 and one 422, got %v", cycCodes)
		}

		// 3d. Cross-family IDOR -> non-leaking 404
		rrIDOREntry := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/transactions/entries/"+entBID.String()+"/category", ownerA.AccessToken, famAHdr,
			nil, fmt.Sprintf(`{"category_id":"%s"}`, sysCatExpenseID))
		if rrIDOREntry.Code != http.StatusNotFound {
			t.Fatalf("cross-family entry category override expected 404, got %d", rrIDOREntry.Code)
		}
		rrIDORSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btBID.String()+"/splits", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "idor-split"}, `{"splits":[{"amount_minor":-20000},{"amount_minor":-30000}]}`)
		if rrIDORSplit.Code != http.StatusNotFound {
			t.Fatalf("cross-family split expected 404, got %d", rrIDORSplit.Code)
		}
		rrIDORLink := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/manual-link", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "idor-link"},
			fmt.Sprintf(`{"source_bank_transaction_id":"%s","destination_bank_transaction_id":"%s"}`, btBID, btLinkDst))
		if rrIDORLink.Code != http.StatusNotFound {
			t.Fatalf("cross-family transfer manual-link expected 404, got %d", rrIDORLink.Code)
		}

		// 3e. Bank-backed transaction immutability proof
		rrEditBank := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+btPurchaseEntryID.String(), ownerA.AccessToken, famAHdr,
			nil, `{"amount_minor":-1}`)
		if rrEditBank.Code != http.StatusConflict {
			t.Fatalf("editing bank-backed entry via manual endpoint expected 409, got %d", rrEditBank.Code)
		}
		rrDelBank := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+btPurchaseEntryID.String(), ownerA.AccessToken, famAHdr, nil, "")
		if rrDelBank.Code != http.StatusConflict {
			t.Fatalf("deleting bank-backed entry via manual endpoint expected 409, got %d", rrDelBank.Code)
		}

		// Helper to read Stage 4.2 RUB summary totals
		getRUBSummary := func() (incomeMinor, expenseMinor int64, txCount int64) {
			t.Helper()
			r := doAuthJSONWithHeaders(router, http.MethodGet, fmt.Sprintf("/api/v1/analytics/summary?from=%s&to=%s&currency=RUB", fromStr, toStr), ownerA.AccessToken, famAHdr, nil, "")
			if r.Code != http.StatusOK {
				t.Fatalf("analytics summary failed: %d (%s)", r.Code, r.Body.String())
			}
			var resp struct {
				Currencies []struct {
					Currency          string `json:"currency"`
					TotalIncomeMinor  int64  `json:"total_income_minor"`
					TotalExpenseMinor int64  `json:"total_expense_minor"`
					TransactionCount  int64  `json:"transaction_count"`
				} `json:"currencies"`
			}
			if err := json.Unmarshal(r.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode summary: %v", err)
			}
			for _, c := range resp.Currencies {
				if c.Currency == "RUB" {
					return c.TotalIncomeMinor, c.TotalExpenseMinor, c.TransactionCount
				}
			}
			return 0, 0, 0
		}

		baseInc, baseExp, baseTxCnt := getRUBSummary()

		// 3f. Manual transaction create/update/delete + Stage 4.2 reconciliation + currency mismatch rejection
		rrBadCurr := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "manual-bad-curr"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-10000,"currency":"USD","classification":"expense","entry_time":"%s"}`, accOwnerRUB, tBase.Format(time.RFC3339)))
		if rrBadCurr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("currency mismatch expected 422, got %d", rrBadCurr.Code)
		}
		rrArchAcc := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "manual-arch-acc"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-10000,"currency":"RUB","classification":"expense","entry_time":"%s"}`, accArchRUB, tBase.Format(time.RFC3339)))
		if rrArchAcc.Code != http.StatusConflict {
			t.Fatalf("archived account manual tx expected 409, got %d", rrArchAcc.Code)
		}

		rrManCreate := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "manual-reconcile-1"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-45000,"currency":"RUB","classification":"expense","category_id":"%s","entry_time":"%s","user_comment":"Cash Taxi"}`,
				accOwnerRUB, sysCatExpenseID, tBase.Add(30*time.Minute).Format(time.RFC3339)))
		if rrManCreate.Code != http.StatusCreated {
			t.Fatalf("manual create failed: %d (%s)", rrManCreate.Code, rrManCreate.Body.String())
		}
		var manEntry api.EntryMutationDTO
		_ = json.Unmarshal(rrManCreate.Body.Bytes(), &manEntry)

		incAfterMan, expAfterMan, txCntAfterMan := getRUBSummary()
		if incAfterMan != baseInc || expAfterMan != baseExp-45000 || txCntAfterMan != baseTxCnt+1 {
			t.Fatalf("summary mismatch after manual create: inc=%d exp=%d cnt=%d (want inc=%d exp=%d cnt=%d)",
				incAfterMan, expAfterMan, txCntAfterMan, baseInc, baseExp-45000, baseTxCnt+1)
		}

		// Update manual entry amount (-45000 -> -60000)
		rrManPatch := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+manEntry.ID.String(), ownerA.AccessToken, famAHdr,
			nil, `{"amount_minor":-60000}`)
		if rrManPatch.Code != http.StatusOK {
			t.Fatalf("manual update failed: %d (%s)", rrManPatch.Code, rrManPatch.Body.String())
		}
		_, expAfterPatch, _ := getRUBSummary()
		if expAfterPatch != baseExp-60000 {
			t.Fatalf("summary mismatch after manual update: exp=%d, want %d", expAfterPatch, baseExp-60000)
		}

		// Delete manual entry -> restores exact baseline summary!
		rrManDel := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+manEntry.ID.String(), ownerA.AccessToken, famAHdr, nil, "")
		if rrManDel.Code != http.StatusNoContent {
			t.Fatalf("manual delete failed: %d", rrManDel.Code)
		}
		incAfterDel, expAfterDel, txCntAfterDel := getRUBSummary()
		if incAfterDel != baseInc || expAfterDel != baseExp || txCntAfterDel != baseTxCnt {
			t.Fatalf("summary mismatch after manual delete: got (%d,%d,%d) want (%d,%d,%d)",
				incAfterDel, expAfterDel, txCntAfterDel, baseInc, baseExp, baseTxCnt)
		}

		// 3g. Atomic Splits: invalid sum -> valid 2-way -> positive refund split -> concurrent split replacement -> remove splits
		rrBadSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btPurchaseID.String()+"/splits", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "split-bad-sum"},
			`{"splits":[{"amount_minor":-40000},{"amount_minor":-50000}]}`)
		if rrBadSplit.Code != http.StatusUnprocessableEntity {
			t.Fatalf("mismatched split sum expected 422, got %d", rrBadSplit.Code)
		}

		rrSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btPurchaseID.String()+"/splits", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "split-ok-1"},
			fmt.Sprintf(`{"splits":[{"amount_minor":-40000,"category_id":"%s","user_comment":"Food"},{"amount_minor":-60000,"user_comment":"Household"}]}`, sysCatExpenseID))
		if rrSplit.Code != http.StatusOK {
			t.Fatalf("valid split expected 200, got %d (%s)", rrSplit.Code, rrSplit.Body.String())
		}
		// Verify Stage 4.2 summary: total expense & transaction_count unchanged (zero split double counting!)
		incAfterSplit, expAfterSplit, txCntAfterSplit := getRUBSummary()
		if incAfterSplit != baseInc || expAfterSplit != baseExp || txCntAfterSplit != baseTxCnt {
			t.Fatalf("split corrupted Stage 4.2 reconciliation: got (%d,%d,%d) want (%d,%d,%d)",
				incAfterSplit, expAfterSplit, txCntAfterSplit, baseInc, baseExp, baseTxCnt)
		}

		// Positive refund split (+20000 + +30000 = +50000)
		rrRefundSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btRefundID.String()+"/splits", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "split-refund-1"},
			fmt.Sprintf(`{"splits":[{"amount_minor":20000,"category_id":"%s","classification":"income"},{"amount_minor":30000,"classification":"income"}]}`, sysCatIncomeID))
		if rrRefundSplit.Code != http.StatusOK {
			t.Fatalf("positive refund split expected 200, got %d (%s)", rrRefundSplit.Code, rrRefundSplit.Body.String())
		}

		// Concurrent split replacement barrier (2 competing valid split replacements with different keys)
		spStart := make(chan struct{})
		spCodes := make([]int, 2)
		var spWG sync.WaitGroup
		splitBodies := []string{
			`{"splits":[{"amount_minor":-30000},{"amount_minor":-70000}]}`,
			`{"splits":[{"amount_minor":-25000},{"amount_minor":-25000},{"amount_minor":-50000}]}`,
		}
		for i, sb := range splitBodies {
			spWG.Add(1)
			go func(idx int, body string) {
				defer spWG.Done()
				<-spStart
				r := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btPurchaseID.String()+"/splits", ownerA.AccessToken, famAHdr,
					map[string]string{api.HeaderIdempotencyKey: fmt.Sprintf("split-conc-%d", idx)}, body)
				spCodes[idx] = r.Code
			}(i, sb)
		}
		close(spStart)
		spWG.Wait()
		if spCodes[0] != http.StatusOK || spCodes[1] != http.StatusOK {
			t.Fatalf("concurrent split replacements expected 200/200 (zero deadlocks), got %v", spCodes)
		}
		_, expAfterConcSplit, txCntAfterConcSplit := getRUBSummary()
		if expAfterConcSplit != baseExp || txCntAfterConcSplit != baseTxCnt {
			t.Fatalf("concurrent split replacement broke reconciliation: exp=%d cnt=%d (want %d, %d)",
				expAfterConcSplit, txCntAfterConcSplit, baseExp, baseTxCnt)
		}

		// Remove splits -> collapses back to 1 unsplit entry
		rrRemoveSplit := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/transactions/"+btPurchaseID.String()+"/splits", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "split-remove-1"}, "")
		if rrRemoveSplit.Code != http.StatusOK {
			t.Fatalf("remove splits expected 200, got %d (%s)", rrRemoveSplit.Code, rrRemoveSplit.Body.String())
		}
		var collapsed api.TransactionSplitsDTO
		_ = json.Unmarshal(rrRemoveSplit.Body.Bytes(), &collapsed)
		if collapsed.IsSplit || len(collapsed.Entries) != 1 || collapsed.Entries[0].AmountMinor != -100000 {
			t.Fatalf("unexpected collapsed split state: %+v", collapsed)
		}

		// 3h. Transfer Confirm -> Reject -> Illegal Re-confirm + Manual Link + Concurrent Confirm vs Reject + Reconciliation
		rrConfirm := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/"+tmSugg1ID.String()+"/confirm", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "tr-confirm-1"}, "")
		if rrConfirm.Code != http.StatusOK {
			t.Fatalf("confirm transfer expected 200, got %d (%s)", rrConfirm.Code, rrConfirm.Body.String())
		}
		// Confirmed transfer (-300000 / +300000) MUST now be excluded from Stage 4.2 income & expense!
		incAfterConf, expAfterConf, _ := getRUBSummary()
		if incAfterConf != baseInc-300000 || expAfterConf != baseExp+300000 {
			t.Fatalf("confirmed transfer not excluded from analytics summary: got (%d,%d) want (%d,%d)",
				incAfterConf, expAfterConf, baseInc-300000, baseExp+300000)
		}
		// Splitting a confirmed transfer-linked transaction MUST fail (409)
		rrSplitConfirmedTr := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btTrSrc1.String()+"/splits", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "split-confirmed-tr"}, `{"splits":[{"amount_minor":-150000},{"amount_minor":-150000}]}`)
		if rrSplitConfirmedTr.Code != http.StatusConflict {
			t.Fatalf("splitting confirmed transfer expected 409, got %d", rrSplitConfirmedTr.Code)
		}

		// Reject confirmed transfer -> unlinks non-destructively and restores summary!
		rrReject := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/"+tmSugg1ID.String()+"/reject", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "tr-reject-1"}, `{"reason":"Not an internal transfer"}`)
		if rrReject.Code != http.StatusOK {
			t.Fatalf("reject transfer expected 200, got %d (%s)", rrReject.Code, rrReject.Body.String())
		}
		incAfterRej, expAfterRej, _ := getRUBSummary()
		if incAfterRej != baseInc || expAfterRej != baseExp {
			t.Fatalf("rejected transfer did not restore summary: got (%d,%d) want (%d,%d)", incAfterRej, expAfterRej, baseInc, baseExp)
		}

		// Illegal transition: confirm rejected transfer with new key -> 409
		rrIllegalConfirm := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/"+tmSugg1ID.String()+"/confirm", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "tr-confirm-rejected"}, "")
		if rrIllegalConfirm.Code != http.StatusConflict {
			t.Fatalf("confirming rejected match expected 409, got %d (%s)", rrIllegalConfirm.Code, rrIllegalConfirm.Body.String())
		}

		// Manual link (-75000 -> +75000) -> 201 + duplicate manual link with different key -> 409
		linkBody := fmt.Sprintf(`{"source_bank_transaction_id":"%s","destination_bank_transaction_id":"%s","fee_minor":0,"reason":"Manual link test"}`, btLinkSrc, btLinkDst)
		rrLink := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/manual-link", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "tr-manual-link-1"}, linkBody)
		if rrLink.Code != http.StatusCreated {
			t.Fatalf("manual link expected 201, got %d (%s)", rrLink.Code, rrLink.Body.String())
		}
		// Replay with SAME key -> 201 replayed!
		rrLinkReplay := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/manual-link", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "tr-manual-link-1"}, linkBody)
		if rrLinkReplay.Code != http.StatusCreated || rrLinkReplay.Header().Get(api.HeaderIdempotencyReplayed) != "true" {
			t.Fatalf("manual link idempotent replay expected 201 + replayed=true, got %d replayed=%q", rrLinkReplay.Code, rrLinkReplay.Header().Get(api.HeaderIdempotencyReplayed))
		}
		// Duplicate link with DIFFERENT key -> 409 (ErrTransactionAlreadyLinked)
		rrLinkDup := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/manual-link", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "tr-manual-link-2"}, linkBody)
		if rrLinkDup.Code != http.StatusConflict {
			t.Fatalf("duplicate manual link expected 409, got %d", rrLinkDup.Code)
		}
		// Self-link -> 422
		rrSelfLink := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/manual-link", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "tr-self-link"},
			fmt.Sprintf(`{"source_bank_transaction_id":"%s","destination_bank_transaction_id":"%s"}`, btPurchaseID, btPurchaseID))
		if rrSelfLink.Code != http.StatusUnprocessableEntity {
			t.Fatalf("self-link expected 422, got %d", rrSelfLink.Code)
		}

		// Concurrent confirm vs reject barrier on tmSugg2ID -> zero deadlocks, valid final state!
		trStart := make(chan struct{})
		var trWG sync.WaitGroup
		var cCode, rCode int
		trWG.Add(2)
		go func() {
			defer trWG.Done()
			<-trStart
			r := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/"+tmSugg2ID.String()+"/confirm", ownerA.AccessToken, famAHdr,
				map[string]string{api.HeaderIdempotencyKey: "tr-race-confirm"}, "")
			cCode = r.Code
		}()
		go func() {
			defer trWG.Done()
			<-trStart
			r := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/"+tmSugg2ID.String()+"/reject", ownerA.AccessToken, famAHdr,
				map[string]string{api.HeaderIdempotencyKey: "tr-race-reject"}, `{"reason":"race"}`)
			rCode = r.Code
		}()
		close(trStart)
		trWG.Wait()
		// Either confirm ran first (200) then reject ran (200 -> final status rejected), OR reject ran first (200) then confirm got 409!
		if rCode != http.StatusOK || (cCode != http.StatusOK && cCode != http.StatusConflict) {
			t.Fatalf("concurrent confirm vs reject unexpected outcomes: confirm=%d reject=%d", cCode, rCode)
		}

		// Verify bank_transactions & raw_bank_payloads remain 100% immutable!
		var fpAfter, rawAfter string
		var amtAfter int64
		if err := adminPool.QueryRow(ctx, `SELECT fingerprint_hash, account_amount_minor FROM public.bank_transactions WHERE id = $1`, btPurchaseID).Scan(&fpAfter, &amtAfter); err != nil {
			t.Fatalf("check bank_tx immutability failed: %v", err)
		}
		if err := adminPool.QueryRow(ctx, `SELECT raw_json::text FROM public.raw_bank_payloads WHERE id = $1`, rawPayloadID).Scan(&rawAfter); err != nil {
			t.Fatalf("check raw_payload immutability failed: %v", err)
		}
		if fpAfter != "s43_fp_purchase_1" || amtAfter != -100000 || !strings.Contains(rawAfter, "immutable") {
			t.Fatalf("bank evidence mutated: fp=%q amt=%d raw=%s", fpAfter, amtAfter, rawAfter)
		}

		// Verify audit_logs captured every mutation action!
		expectedActions := []string{
			"set_manual_category",
			"clear_manual_category",
			"create_rule",
			"update_rule",
			"delete_rule",
			"create_manual_transaction",
			"update_manual_transaction",
			"delete_manual_transaction",
			"replace_transaction_splits",
			"remove_transaction_splits",
			"confirm_transfer",
			"reject_transfer",
			"manual_link_transfer",
			"create_category",
			"archive_category",
		}
		for _, act := range expectedActions {
			var cnt int
			if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1 AND action = $2`, ownerA.Family.ID, act).Scan(&cnt); err != nil {
				t.Fatalf("query audit_logs for %s failed: %v", act, err)
			}
			if cnt < 1 {
				t.Errorf("missing required audit_logs entry for action %q", act)
			}
		}
	})
}
