package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func TestStage43_P2Remediation_ADV001_To_ADV005_PG16(t *testing.T) {
	ensureStage41Migrated(t)
	ctx := context.Background()

	pool, err := database.NewPool(ctx, stage41AppConnStr())
	if err != nil {
		t.Fatalf("database.NewPool (family_app) failed: %v", err)
	}
	defer pool.Close()

	workerPool, err := database.NewWorkerPool(ctx, "postgres://family_worker:worker_secret_placeholder@localhost:5432/family_finance_migration_test?sslmode=disable")
	if err != nil {
		t.Fatalf("database.NewWorkerPool (family_worker) failed: %v", err)
	}
	defer workerPool.Close()

	adminPool, err := pgxpool.New(ctx, "postgres://postgres:postgres@localhost:5432/family_finance_migration_test?sslmode=disable")
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	var logBuf bytes.Buffer
	testLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	authCfg := auth.DefaultConfig()
	authCfg.JWTSecret = "stage43-p2-remediation-secret-key-at-least-32b!!"
	authCfg.RateLimits.RegisterPerIPLimit = 100

	router, err := setupRouter(pool, &authCfg, RouterOptions{Logger: testLogger})
	if err != nil {
		t.Fatalf("setupRouter failed: %v", err)
	}

	// Bootstrap Family A: actorOwner (starts owner, later downgraded for ADV-004), permanentOwner, partnerB, partnerC
	actorOwner := registerUserViaHTTP(t, router, "p2-actor")
	permanentOwner := registerUserViaHTTP(t, router, "p2-perm-owner")
	partnerB := registerUserViaHTTP(t, router, "p2-partnerB")
	partnerC := registerUserViaHTTP(t, router, "p2-partnerC")
	familyB := registerUserViaHTTP(t, router, "p2-famB")

	err = database.WithFamilyUserTx(ctx, pool, actorOwner.Family.ID, actorOwner.User.ID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'owner')`, actorOwner.Family.ID, permanentOwner.User.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'partner')`, actorOwner.Family.ID, partnerB.User.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'partner')`, actorOwner.Family.ID, partnerC.User.ID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed family members failed: %v", err)
	}

	famAHdr := actorOwner.Family.ID.String()
	t.Cleanup(func() {
		_, _ = adminPool.Exec(ctx, `DELETE FROM public.families WHERE id IN ($1, $2)`, actorOwner.Family.ID, familyB.Family.ID)
		_, _ = adminPool.Exec(ctx, `DELETE FROM public.users WHERE id IN ($1, $2, $3, $4, $5)`,
			actorOwner.User.ID, permanentOwner.User.ID, partnerB.User.ID, partnerC.User.ID, familyB.User.ID)
	})

	var (
		accPartnerB, accPartnerB2, accActorRUB, accPermRUB uuid.UUID
		sysCatExpID                                        uuid.UUID
		customCat1, customCatArch, customCatDel            uuid.UUID
		ruleLinkedID                                       uuid.UUID
		btPartnerSplitTarget, btTransferSrc, btTransferDst uuid.UUID
		tmAdv4ID                                           uuid.UUID
		btLegacySplitID                                    uuid.UUID
		btRestoreFullID, btRestoreExclID, btRestoreCatArch uuid.UUID
		btRestoreRuleDelID                                 uuid.UUID
	)

	tOrig := time.Date(2026, 5, 10, 14, 22, 33, 123456000, time.UTC)
	fromStr := "2026-05-01T00:00:00Z"
	toStr := "2026-05-31T23:59:59Z"

	err = database.WithFamilyUserTx(ctx, pool, actorOwner.Family.ID, actorOwner.User.ID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT id FROM public.categories WHERE family_id = $1 AND is_system = TRUE AND type = 'expense' ORDER BY name ASC LIMIT 1
		`, actorOwner.Family.ID).Scan(&sysCatExpID); err != nil {
			return err
		}
		for _, cDef := range []struct {
			name string
			dst  *uuid.UUID
		}{
			{"Custom Dining P2", &customCat1},
			{"ToArchive P2", &customCatArch},
			{"ToDelete P2", &customCatDel},
		} {
			if err := tx.QueryRow(ctx, `
				INSERT INTO public.categories (family_id, name, type, is_system)
				VALUES ($1, $2, 'expense', FALSE) RETURNING id
			`, actorOwner.Family.ID, cDef.name).Scan(cDef.dst); err != nil {
				return err
			}
		}

		for _, aDef := range []struct {
			owner uuid.UUID
			name  string
			dst   *uuid.UUID
		}{
			{partnerB.User.ID, "PartnerB Checking", &accPartnerB},
			{partnerB.User.ID, "PartnerB Savings", &accPartnerB2},
			{actorOwner.User.ID, "Actor Checking", &accActorRUB},
			{permanentOwner.User.ID, "PermOwner Checking", &accPermRUB},
		} {
			if err := tx.QueryRow(ctx, `
				INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
				VALUES ($1, $2, $3, 'checking', 'RUB', 500000, 'bank_api', NOW()) RETURNING id
			`, actorOwner.Family.ID, aDef.owner, aDef.name).Scan(aDef.dst); err != nil {
				return err
			}
		}

		if err := tx.QueryRow(ctx, `
			INSERT INTO public.categorization_rules (family_id, created_by_user_id, category_id, priority, rule_type, match_value)
			VALUES ($1, $2, $3, 25, 'merchant_name_contains', 'hotel_orig') RETURNING id
		`, actorOwner.Family.ID, permanentOwner.User.ID, customCat1).Scan(&ruleLinkedID); err != nil {
			return err
		}

		insertTxWithEntry := func(accID uuid.UUID, fp string, amt int64, cls string, catID *uuid.UUID, catSrc string, ruleID *uuid.UUID, reason *string, catAt *time.Time, payer *uuid.UUID, benef string, comment *string, ts time.Time, isSplit bool) (uuid.UUID, error) {
			var bID uuid.UUID
			if err := tx.QueryRow(ctx, `
				INSERT INTO public.bank_transactions (
					family_id, account_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time, raw_description
				) VALUES ($1, $2, $3, 1, $4, 'RUB', $4, 'RUB', 'posted', 'purchase', $5, $5, 'P2 Remediation Tx')
				RETURNING id
			`, actorOwner.Family.ID, accID, fp, amt, ts).Scan(&bID); err != nil {
				return uuid.Nil, err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					family_id, bank_transaction_id, account_id, category_id, category_source,
					categorized_by_rule_id, categorization_reason, categorized_at,
					amount_minor, currency, classification, payer_user_id, beneficiary_type,
					entry_time, user_comment, is_split, is_manual
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'RUB', $10, $11, $12, $13, $14, $15, FALSE)
			`, actorOwner.Family.ID, bID, accID, catID, catSrc, ruleID, reason, catAt, amt, cls, payer, benef, ts, comment, isSplit); err != nil {
				return uuid.Nil, err
			}
			return bID, nil
		}

		var err error
		btPartnerSplitTarget, err = insertTxWithEntry(accPartnerB, "p2_fp_adv4_split", -60000, "expense", nil, "none", nil, nil, nil, &partnerB.User.ID, "partner_b", nil, tOrig, false)
		if err != nil {
			return err
		}
		btTransferSrc, err = insertTxWithEntry(accPartnerB, "p2_fp_adv4_tr_src", -40000, "expense", nil, "none", nil, nil, nil, nil, "household", nil, tOrig, false)
		if err != nil {
			return err
		}
		btTransferDst, err = insertTxWithEntry(accPartnerB2, "p2_fp_adv4_tr_dst", 40000, "income", nil, "none", nil, nil, nil, nil, "household", nil, tOrig.Add(time.Minute), false)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.transfer_matches (
				family_id, source_bank_transaction_id, destination_bank_transaction_id,
				match_type, confidence_score, status, fee_minor, match_explanation
			) VALUES ($1, $2, $3, 'probable', 90.00, 'suggested', 0, '{"rule_version":"v1","tier":2,"scenario":"p2","evidence_codes":["exact_amount"],"summary":"p2"}'::jsonb)
			RETURNING id
		`, actorOwner.Family.ID, btTransferSrc, btTransferDst).Scan(&tmAdv4ID); err != nil {
			return err
		}

		// Legacy split (2 accounting entries with is_split=TRUE without bank_transaction_split_baselines row)
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.bank_transactions (
				family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, posted_time, raw_description
			) VALUES ($1, $2, 'p2_fp_legacy_split', 1, -20000, 'RUB', -20000, 'RUB', 'posted', 'purchase', $3, $3, 'Legacy Split Tx')
			RETURNING id
		`, actorOwner.Family.ID, accPermRUB, tOrig).Scan(&btLegacySplitID); err != nil {
			return err
		}
		for i := 0; i < 2; i++ {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (
					family_id, bank_transaction_id, account_id, category_id, category_source,
					amount_minor, currency, classification, beneficiary_type, entry_time, is_split, is_manual
				) VALUES ($1, $2, $3, $4, 'manual', -10000, 'RUB', 'expense', 'household', $5, TRUE, FALSE)
			`, actorOwner.Family.ID, btLegacySplitID, accPermRUB, &customCat1, tOrig); err != nil {
				return err
			}
		}

		// ADV-005 deterministic restoration targets
		ruleReason := "matched hotel_orig rule"
		origComment := "original hotel invoice #42"
		btRestoreFullID, err = insertTxWithEntry(accPermRUB, "p2_fp_restore_full", -100000, "expense", &customCat1, "rule", &ruleLinkedID, &ruleReason, &tOrig, &partnerB.User.ID, "partner_b", &origComment, tOrig, false)
		if err != nil {
			return err
		}
		exclReason := "excluded settlement adjustment"
		exclComment := "keep excluded state"
		btRestoreExclID, err = insertTxWithEntry(accPermRUB, "p2_fp_restore_excl", -50000, "excluded", &customCat1, "manual", nil, &exclReason, &tOrig, &partnerB.User.ID, "child", &exclComment, tOrig, false)
		if err != nil {
			return err
		}
		archComment := "original before archive"
		btRestoreCatArch, err = insertTxWithEntry(accPermRUB, "p2_fp_restore_arch", -30000, "expense", &customCatArch, "manual", nil, &exclReason, &tOrig, &partnerB.User.ID, "other", &archComment, tOrig, false)
		if err != nil {
			return err
		}
		btRestoreRuleDelID, err = insertTxWithEntry(accPermRUB, "p2_fp_restore_rdel", -35000, "expense", &customCat1, "rule", &ruleLinkedID, &ruleReason, &tOrig, &partnerB.User.ID, "partner_a", &origComment, tOrig, false)
		return err
	})
	if err != nil {
		t.Fatalf("seed Stage 4.3 P2 remediation fixtures failed: %v", err)
	}

	// =========================================================================
	// ADV-003: Consistent SYSTEM_CATEGORY_IMMUTABLE Error Codes
	// =========================================================================
	t.Run("ADV003_system_category_immutable_code", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPatch, "/api/v1/categories/" + sysCatExpID.String(), `{"name":"HackSys"}`},
			{http.MethodPost, "/api/v1/categories/" + sysCatExpID.String() + "/archive", ""},
			{http.MethodDelete, "/api/v1/categories/" + sysCatExpID.String(), ""},
		} {
			rr := doAuthJSONWithHeaders(router, tc.method, tc.path, permanentOwner.AccessToken, famAHdr, nil, tc.body)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("%s %s expected 403, got %d (%s)", tc.method, tc.path, rr.Code, rr.Body.String())
			}
			var prob api.Problem
			_ = json.Unmarshal(rr.Body.Bytes(), &prob)
			if prob.Code != api.CodeSystemCategoryImmutable {
				t.Fatalf("%s %s expected code %s, got %q (%s)", tc.method, tc.path, api.CodeSystemCategoryImmutable, prob.Code, rr.Body.String())
			}
		}
	})

	// =========================================================================
	// ADV-002: Rule Validation Bounds (Priority 1..10000, match_value <= 255 runes, Zero 22001/500)
	// =========================================================================
	t.Run("ADV002_rule_validation_and_zero_500", func(t *testing.T) {
		var rulesBefore, auditsBefore int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.categorization_rules WHERE family_id = $1`, actorOwner.Family.ID).Scan(&rulesBefore)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, actorOwner.Family.ID).Scan(&auditsBefore)

		longASCII := strings.Repeat("a", 256)
		longUTF8 := strings.Repeat("я", 256)
		maxUTF8 := strings.Repeat("я", 255)

		invalidCreatePayloads := []struct {
			name string
			body string
		}{
			{"priority_zero", fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":"cafe","priority":0}`, customCat1)},
			{"priority_negative", fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":"cafe","priority":-5}`, customCat1)},
			{"priority_over_max", fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":"cafe","priority":10001}`, customCat1)},
			{"match_256_ascii", fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":%q,"priority":10}`, customCat1, longASCII)},
			{"match_256_utf8", fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":%q,"priority":10}`, customCat1, longUTF8)},
			{"regex_invalid_bracket", fmt.Sprintf(`{"category_id":"%s","rule_type":"description_regex","match_value":"[unclosed","priority":10}`, customCat1)},
			{"regex_unclosed", fmt.Sprintf(`{"category_id":"%s","rule_type":"description_regex","match_value":"(abc","priority":10}`, customCat1)},
		}
		for idx, tc := range invalidCreatePayloads {
			rr := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", permanentOwner.AccessToken, famAHdr,
				map[string]string{api.HeaderIdempotencyKey: fmt.Sprintf("adv2-invalid-%d", idx)}, tc.body)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("create %s expected 422 (zero 500), got %d (%s)", tc.name, rr.Code, rr.Body.String())
			}
		}

		// Verify zero DB / audit side effects from failed validation requests
		var rulesAfterFail, auditsAfterFail int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.categorization_rules WHERE family_id = $1`, actorOwner.Family.ID).Scan(&rulesAfterFail)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, actorOwner.Family.ID).Scan(&auditsAfterFail)
		if rulesAfterFail != rulesBefore || auditsAfterFail != auditsBefore {
			t.Fatalf("failed create rule mutated DB/audit: rules %d->%d audits %d->%d", rulesBefore, rulesAfterFail, auditsBefore, auditsAfterFail)
		}

		// Boundary successes: priority=1, priority=10000, match_value=255 UTF-8 runes
		rrBoundMin := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv2-bound-min"},
			fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":%q,"priority":1}`, customCat1, maxUTF8))
		if rrBoundMin.Code != http.StatusCreated {
			t.Fatalf("boundary create rule (prio=1, 255 runes) expected 201, got %d (%s)", rrBoundMin.Code, rrBoundMin.Body.String())
		}
		var createdRule api.CategorizationRuleDTO
		_ = json.Unmarshal(rrBoundMin.Body.Bytes(), &createdRule)

		rrBoundMax := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv2-bound-max"},
			fmt.Sprintf(`{"category_id":"%s","rule_type":"merchant_name_contains","match_value":"maxprio","priority":10000}`, customCat1))
		if rrBoundMax.Code != http.StatusCreated {
			t.Fatalf("boundary create rule (prio=10000) expected 201, got %d (%s)", rrBoundMax.Code, rrBoundMax.Body.String())
		}

		// PATCH invalid priority & match_value bounds -> 422 without modifying rule or creating audit
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, actorOwner.Family.ID).Scan(&auditsBefore)
		for _, body := range []string{
			`{"priority":0}`,
			`{"priority":-1}`,
			`{"priority":10001}`,
			fmt.Sprintf(`{"match_value":%q}`, longASCII),
			fmt.Sprintf(`{"match_value":%q}`, longUTF8),
			`{"match_value":"   "}`,
		} {
			rrPatchBad := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/rules/"+createdRule.ID.String(), permanentOwner.AccessToken, famAHdr, nil, body)
			if rrPatchBad.Code != http.StatusUnprocessableEntity {
				t.Fatalf("patch rule %s expected 422, got %d (%s)", body, rrPatchBad.Code, rrPatchBad.Body.String())
			}
		}
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, actorOwner.Family.ID).Scan(&auditsAfterFail)
		if auditsAfterFail != auditsBefore {
			t.Fatalf("failed patch rule created unexpected audit log entries: %d -> %d", auditsBefore, auditsAfterFail)
		}

		// Valid PATCH priority=10000 & match_value=255 runes -> 200
		rrPatchOK := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/rules/"+createdRule.ID.String(), permanentOwner.AccessToken, famAHdr, nil,
			fmt.Sprintf(`{"priority":10000,"match_value":%q}`, maxUTF8))
		if rrPatchOK.Code != http.StatusOK {
			t.Fatalf("valid boundary patch expected 200, got %d (%s)", rrPatchOK.Code, rrPatchOK.Body.String())
		}
	})

	// =========================================================================
	// ADV-004: Replay Authorization Enforced on EVERY Request
	// =========================================================================
	t.Run("ADV004_replay_authorization_after_downgrade_or_transfer", func(t *testing.T) {
		// Step 1: While actorOwner is owner, execute idempotent operations targeting PartnerB's personal resources:
		//  a) PUT /transactions/{btPartnerSplitTarget}/splits
		//  b) POST /transfers/{tmAdv4ID}/confirm
		//  c) POST /manual-transactions on PartnerB's account
		//  d) POST /rules targeting PartnerB's account
		splitKey := "adv4-owner-split-partner-acc"
		splitBody := fmt.Sprintf(`{"splits":[{"amount_minor":-20000,"category_id":"%s"},{"amount_minor":-40000,"category_id":"%s"}]}`, customCat1, customCat1)
		rrSplit1 := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btPartnerSplitTarget.String()+"/splits", actorOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: splitKey}, splitBody)
		if rrSplit1.Code != http.StatusOK {
			t.Fatalf("initial owner split on partner account expected 200, got %d (%s)", rrSplit1.Code, rrSplit1.Body.String())
		}

		// Authorized retry BEFORE downgrade succeeds and sets Idempotency-Replayed: true
		rrSplitAuthReplay := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btPartnerSplitTarget.String()+"/splits", actorOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: splitKey}, splitBody)
		if rrSplitAuthReplay.Code != http.StatusOK || rrSplitAuthReplay.Header().Get(api.HeaderIdempotencyReplayed) != "true" {
			t.Fatalf("authorized replay expected 200+replayed, got %d replayed=%q", rrSplitAuthReplay.Code, rrSplitAuthReplay.Header().Get(api.HeaderIdempotencyReplayed))
		}

		confirmKey := "adv4-owner-confirm-partner-tr"
		rrConf1 := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/transfers/"+tmAdv4ID.String()+"/confirm", actorOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: confirmKey}, "")
		if rrConf1.Code != http.StatusOK {
			t.Fatalf("initial owner confirm on partner transfer expected 200, got %d (%s)", rrConf1.Code, rrConf1.Body.String())
		}

		manualKey := "adv4-owner-manual-partner"
		manualBody := fmt.Sprintf(`{"account_id":"%s","amount_minor":-12000,"currency":"RUB","classification":"expense","category_id":"%s","entry_time":"2026-05-11T10:00:00Z"}`, accPartnerB, customCat1)
		rrMan1 := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", actorOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: manualKey}, manualBody)
		if rrMan1.Code != http.StatusCreated {
			t.Fatalf("initial owner manual tx on partner account expected 201, got %d (%s)", rrMan1.Code, rrMan1.Body.String())
		}
		var manDTO api.EntryMutationDTO
		_ = json.Unmarshal(rrMan1.Body.Bytes(), &manDTO)

		ruleKey := "adv4-owner-rule-partner"
		ruleBody := fmt.Sprintf(`{"category_id":"%s","scope":"family","account_id":"%s","rule_type":"merchant_name_contains","match_value":"adv4shop","priority":15}`, customCat1, accPartnerB)
		rrRule1 := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/rules", actorOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: ruleKey}, ruleBody)
		if rrRule1.Code != http.StatusCreated {
			t.Fatalf("initial owner account rule on partner account expected 201, got %d (%s)", rrRule1.Code, rrRule1.Body.String())
		}
		var ruleDTO api.CategorizationRuleDTO
		_ = json.Unmarshal(rrRule1.Body.Bytes(), &ruleDTO)

		// Also create PartnerB's OWN manual transaction on accPartnerB2 (before ownership changes)
		partnerManKey := "adv4-partner-own-manual"
		partnerManBody := fmt.Sprintf(`{"account_id":"%s","amount_minor":-5000,"currency":"RUB","classification":"expense","category_id":"%s","entry_time":"2026-05-11T11:00:00Z"}`, accPartnerB2, customCat1)
		rrPartnerMan := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", partnerB.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: partnerManKey}, partnerManBody)
		if rrPartnerMan.Code != http.StatusCreated {
			t.Fatalf("partnerB initial manual tx expected 201, got %d (%s)", rrPartnerMan.Code, rrPartnerMan.Body.String())
		}

		// Record DB counts BEFORE replay attempts
		var entriesBefore, auditsBefore int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1`, actorOwner.Family.ID).Scan(&entriesBefore)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, actorOwner.Family.ID).Scan(&auditsBefore)

		// Step 2: Downgrade actorOwner from 'owner' -> 'partner' in PostgreSQL
		if _, err := adminPool.Exec(ctx, `
			UPDATE public.family_members SET role = 'partner' WHERE family_id = $1 AND user_id = $2
		`, actorOwner.Family.ID, actorOwner.User.ID); err != nil {
			t.Fatalf("downgrade actorOwner to partner failed: %v", err)
		}

		// Step 3: Replay exact same keys & payloads + mismatched payload probe
		// Every replay MUST return 403 Forbidden, NO Idempotency-Replayed header, and NOT leak cached DTO IDs!
		replayCases := []struct {
			name     string
			method   string
			path     string
			key      string
			body     string
			secretID string
		}{
			{"replay_split", http.MethodPut, "/api/v1/transactions/" + btPartnerSplitTarget.String() + "/splits", splitKey, splitBody, ""},
			{"replay_split_mismatched_body", http.MethodPut, "/api/v1/transactions/" + btPartnerSplitTarget.String() + "/splits", splitKey, `{"splits":[{"amount_minor":-30000},{"amount_minor":-30000}]}`, ""},
			{"replay_confirm_transfer", http.MethodPost, "/api/v1/transfers/" + tmAdv4ID.String() + "/confirm", confirmKey, "", "confidence_score"},
			{"replay_manual_tx", http.MethodPost, "/api/v1/manual-transactions", manualKey, manualBody, manDTO.ID.String()},
			{"replay_account_rule", http.MethodPost, "/api/v1/rules", ruleKey, ruleBody, ruleDTO.ID.String()},
		}
		for _, rc := range replayCases {
			rr := doAuthJSONWithHeaders(router, rc.method, rc.path, actorOwner.AccessToken, famAHdr,
				map[string]string{api.HeaderIdempotencyKey: rc.key}, rc.body)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("%s after owner->partner downgrade expected 403, got %d (%s)", rc.name, rr.Code, rr.Body.String())
			}
			if rr.Header().Get(api.HeaderIdempotencyReplayed) != "" {
				t.Fatalf("%s disclosed Idempotency-Replayed header on denied replay", rc.name)
			}
			if rc.secretID != "" && strings.Contains(rr.Body.String(), rc.secretID) {
				t.Fatalf("%s leaked cached resource UUID %s in denied replay response: %s", rc.name, rc.secretID, rr.Body.String())
			}
		}

		// Direct store.Execute test with STALE Principal (Role="owner") to prove Execute re-reads DB membership/role
		idempStore := api.NewIdempotencyStore(pool, api.DefaultIdempotencyTTL)
		mutSvc := api.NewMutationService(pool, nil, nil)
		keyHash := api.HashIdempotencyKey(ruleKey)
		staleP := api.Principal{UserID: actorOwner.User.ID, FamilyID: actorOwner.Family.ID, Role: api.RoleOwner}
		_, staleErr := idempStore.Execute(ctx, staleP, "POST /api/v1/rules", keyHash, strings.Repeat("0", 64),
			func(tx pgx.Tx, _ int, cachedBody json.RawMessage) error {
				return mutSvc.AuthorizeCreateRuleReplayTx(ctx, tx, staleP, &accPartnerB, cachedBody)
			},
			func(tx pgx.Tx) (int, any, error) {
				t.Fatal("stale replay must never invoke mutation closure")
				return 0, nil, nil
			})
		if staleErr == nil || api.MapDomainError(staleErr).Status != http.StatusForbidden {
			t.Fatalf("expected 403 from IdempotencyStore.Execute even with stale Principal, got %v", staleErr)
		}

		// Account ownership transfer: accPartnerB2 transferred from partnerB -> partnerC -> partnerB replay MUST return 403
		if _, err := adminPool.Exec(ctx, `UPDATE public.accounts SET owner_user_id = $1 WHERE id = $2`, partnerC.User.ID, accPartnerB2); err != nil {
			t.Fatalf("transfer account ownership failed: %v", err)
		}
		rrTransferredAcc := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", partnerB.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: partnerManKey}, partnerManBody)
		if rrTransferredAcc.Code != http.StatusForbidden {
			t.Fatalf("partnerB replay after losing account ownership expected 403, got %d (%s)", rrTransferredAcc.Code, rrTransferredAcc.Body.String())
		}

		// Downgrade actorOwner -> viewer: even non-account-scoped POST /categories replay MUST be denied (403)
		catKey := "adv4-partner-cat"
		catBody := `{"name":"BeforeViewerCat","type":"expense"}`
		rrCat1 := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", actorOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: catKey}, catBody)
		if rrCat1.Code != http.StatusCreated {
			t.Fatalf("create category as partner expected 201, got %d (%s)", rrCat1.Code, rrCat1.Body.String())
		}
		var createdCat api.CategoryDTO
		_ = json.Unmarshal(rrCat1.Body.Bytes(), &createdCat)

		if _, err := adminPool.Exec(ctx, `UPDATE public.family_members SET role = 'viewer' WHERE family_id = $1 AND user_id = $2`, actorOwner.Family.ID, actorOwner.User.ID); err != nil {
			t.Fatalf("downgrade actorOwner to viewer failed: %v", err)
		}
		var auditsBeforeViewerReplay int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, actorOwner.Family.ID).Scan(&auditsBeforeViewerReplay)
		rrCatViewerReplay := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", actorOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: catKey}, catBody)
		if rrCatViewerReplay.Code != http.StatusForbidden || strings.Contains(rrCatViewerReplay.Body.String(), createdCat.ID.String()) {
			t.Fatalf("viewer replay on POST /categories expected 403 without cached ID leak, got %d (%s)", rrCatViewerReplay.Code, rrCatViewerReplay.Body.String())
		}

		// Verify ZERO additional financial entries or duplicate audit logs were created during all denied replays
		var entriesAfter, auditsAfter int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1`, actorOwner.Family.ID).Scan(&entriesAfter)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, actorOwner.Family.ID).Scan(&auditsAfter)
		if entriesAfter != entriesBefore || auditsBeforeViewerReplay != auditsBefore+1 || auditsAfter != auditsBeforeViewerReplay {
			t.Fatalf("denied replays caused DB/audit side effects: entries %d->%d audits %d -> %d (after valid create) -> %d",
				entriesBefore, entriesAfter, auditsBefore, auditsBeforeViewerReplay, auditsAfter)
		}

		// Verify original mutations remain intact (manDTO exists, transfer match still confirmed, splits preserved)
		var origStatus string
		if err := adminPool.QueryRow(ctx, `SELECT status FROM public.transfer_matches WHERE id = $1`, tmAdv4ID).Scan(&origStatus); err != nil || origStatus != "confirmed" {
			t.Fatalf("expected original transfer confirm preserved, status=%q err=%v", origStatus, err)
		}
		var manExists bool
		if err := adminPool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.accounting_entries WHERE id = $1)`, manDTO.ID).Scan(&manExists); err != nil || !manExists {
			t.Fatalf("expected original manual entry %s preserved", manDTO.ID)
		}
	})

	// =========================================================================
	// ADV-001: Bounded Expired Idempotency Cleanup Scheduler + Least Privilege
	// =========================================================================
	t.Run("ADV001_cleanup_scheduler_and_worker_least_privilege", func(t *testing.T) {
		// Seed 9 expired idempotency keys across Family A and Family B + 2 unexpired keys
		for i := 0; i < 9; i++ {
			f, u := actorOwner.Family.ID, permanentOwner.User.ID
			if i%2 == 1 {
				f, u = familyB.Family.ID, familyB.User.ID
			}
			sum := sha256.Sum256([]byte(fmt.Sprintf("adv1-exp-%d", i)))
			h := hex.EncodeToString(sum[:])
			if _, err := adminPool.Exec(ctx, `
				INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, created_at, expires_at)
				VALUES ($1, $2, 'POST /api/v1/categories', $3, $3, 201, '{"ok":true}'::jsonb, NOW() - INTERVAL '2 hours', NOW() - ($4::int * INTERVAL '1 minute'))
			`, f, u, h, i+1); err != nil {
				t.Fatalf("seed expired key %d failed: %v", i, err)
			}
		}
		for i := 0; i < 2; i++ {
			sum := sha256.Sum256([]byte(fmt.Sprintf("adv1-live-%d", i)))
			h := hex.EncodeToString(sum[:])
			if _, err := adminPool.Exec(ctx, `
				INSERT INTO public.idempotency_keys (family_id, user_id, route_key, key_hash, request_hash, response_status, response_body, created_at, expires_at)
				VALUES ($1, $2, 'POST /api/v1/categories', $3, $3, 201, '{"live":true}'::jsonb, NOW(), NOW() + INTERVAL '6 hours')
			`, actorOwner.Family.ID, permanentOwner.User.ID, h); err != nil {
				t.Fatalf("seed live key %d failed: %v", i, err)
			}
		}

		sched := api.NewIdempotencyCleanupScheduler(workerPool, 20*time.Millisecond, 4, testLogger)
		schedCtx, schedCancel := context.WithCancel(ctx)
		sched.Start(schedCtx)
		// Calling Start again must be an idempotent no-op without spawning extra goroutines
		sched.Start(schedCtx)

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			var expLeft int
			_ = adminPool.QueryRow(ctx, `
				SELECT count(*) FROM public.idempotency_keys
				WHERE family_id IN ($1, $2) AND expires_at <= NOW()
			`, actorOwner.Family.ID, familyB.Family.ID).Scan(&expLeft)
			if expLeft == 0 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		sched.Stop()
		schedCancel()

		var expRemaining, liveRemaining int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.idempotency_keys WHERE family_id IN ($1, $2) AND expires_at <= NOW()`, actorOwner.Family.ID, familyB.Family.ID).Scan(&expRemaining)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.idempotency_keys WHERE family_id = $1 AND expires_at > NOW()`, actorOwner.Family.ID).Scan(&liveRemaining)
		if expRemaining != 0 || liveRemaining < 2 {
			t.Fatalf("cleanup scheduler failed: expired_remaining=%d live_remaining=%d", expRemaining, liveRemaining)
		}

		// Verify family_worker still has ZERO direct access to public.idempotency_keys
		var workerDirectCnt int
		if err := workerPool.QueryRow(ctx, `SELECT count(*) FROM public.idempotency_keys`).Scan(&workerDirectCnt); err == nil {
			t.Fatalf("expected permission denied for workerPool direct SELECT on idempotency_keys")
		}
	})

	// =========================================================================
	// ADV-005: Deterministic Restoration of Original Split Transaction State
	// =========================================================================
	t.Run("ADV005_deterministic_split_baseline_and_legacy_conflict", func(t *testing.T) {
		getMaySummary := func() (int64, int64, int64) {
			rr := doAuthJSONWithHeaders(router, http.MethodGet,
				fmt.Sprintf("/api/v1/analytics/summary?from=%s&to=%s", fromStr, toStr),
				permanentOwner.AccessToken, famAHdr, nil, "")
			if rr.Code != http.StatusOK {
				t.Fatalf("analytics summary failed: %d (%s)", rr.Code, rr.Body.String())
			}
			var dto struct {
				TotalsByCurrency []struct {
					Currency     string `json:"currency"`
					IncomeMinor  int64  `json:"income_minor"`
					ExpenseMinor int64  `json:"expense_minor"`
					TxCount      int64  `json:"transaction_count"`
				} `json:"totals_by_currency"`
			}
			_ = json.Unmarshal(rr.Body.Bytes(), &dto)
			for _, cur := range dto.TotalsByCurrency {
				if cur.Currency == "RUB" {
					return cur.IncomeMinor, cur.ExpenseMinor, cur.TxCount
				}
			}
			return 0, 0, 0
		}

		baseInc, baseExp, baseCnt := getMaySummary()

		// 1. Legacy split without baseline -> 409 SPLIT_BASELINE_MISSING without deleting entries or writing audit_logs
		var legacyCountBefore, auditsBefore int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE bank_transaction_id = $1`, btLegacySplitID).Scan(&legacyCountBefore)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE entity_id = $1`, btLegacySplitID).Scan(&auditsBefore)
		rrLegacy := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/transactions/"+btLegacySplitID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-legacy-conflict"}, "")
		if rrLegacy.Code != http.StatusConflict {
			t.Fatalf("legacy split removal expected 409, got %d (%s)", rrLegacy.Code, rrLegacy.Body.String())
		}
		var legProb api.Problem
		_ = json.Unmarshal(rrLegacy.Body.Bytes(), &legProb)
		if legProb.Code != api.CodeSplitBaselineMissing {
			t.Fatalf("legacy split removal expected code %s, got %q", api.CodeSplitBaselineMissing, legProb.Code)
		}
		var legacyCountAfter, auditsAfter int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE bank_transaction_id = $1`, btLegacySplitID).Scan(&legacyCountAfter)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE entity_id = $1`, btLegacySplitID).Scan(&auditsAfter)
		if legacyCountAfter != legacyCountBefore || auditsAfter != auditsBefore {
			t.Fatalf("409 SPLIT_BASELINE_MISSING modified entries/audit: entries %d->%d audits %d->%d", legacyCountBefore, legacyCountAfter, auditsBefore, auditsAfter)
		}

		// 2. Failed split replacement does NOT create baseline row
		rrFailSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btRestoreFullID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-fail-mismatch"},
			`{"splits":[{"amount_minor":-50000},{"amount_minor":-40000}]}`)
		if rrFailSplit.Code != http.StatusUnprocessableEntity {
			t.Fatalf("mismatched split expected 422, got %d", rrFailSplit.Code)
		}
		var failBaselineCnt int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.bank_transaction_split_baselines WHERE bank_transaction_id = $1`, btRestoreFullID).Scan(&failBaselineCnt)
		if failBaselineCnt != 0 {
			t.Fatalf("failed split created unexpected baseline row")
		}

		// 3. First split on btRestoreFullID creates baseline -> repeated split changes categories/payers/classifications -> RemoveSplits restores EXACT original baseline!
		rrFirstSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btRestoreFullID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-full-split-1"},
			fmt.Sprintf(`{"splits":[{"amount_minor":-30000,"category_id":"%s","classification":"excluded","payer_user_id":"%s","beneficiary_type":"household","user_comment":"sp1"},{"amount_minor":-70000,"category_id":"%s","classification":"excluded","payer_user_id":"%s","beneficiary_type":"partner_a","user_comment":"sp2"}]}`,
				sysCatExpID, permanentOwner.User.ID, sysCatExpID, permanentOwner.User.ID))
		if rrFirstSplit.Code != http.StatusOK {
			t.Fatalf("first split expected 200, got %d (%s)", rrFirstSplit.Code, rrFirstSplit.Body.String())
		}
		var baselineCreatedAt time.Time
		if err := adminPool.QueryRow(ctx, `SELECT created_at FROM public.bank_transaction_split_baselines WHERE bank_transaction_id = $1`, btRestoreFullID).Scan(&baselineCreatedAt); err != nil {
			t.Fatalf("expected baseline row after first split: %v", err)
		}

		// Repeated split replacement MUST NOT overwrite original baseline
		rrSecondSplit := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btRestoreFullID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-full-split-2"},
			fmt.Sprintf(`{"splits":[{"amount_minor":-40000,"category_id":"%s","classification":"expense","payer_user_id":"%s","beneficiary_type":"other","user_comment":"rep1"},{"amount_minor":-60000,"classification":"excluded","beneficiary_type":"other","user_comment":"rep2"}]}`,
				sysCatExpID, partnerC.User.ID))
		if rrSecondSplit.Code != http.StatusOK {
			t.Fatalf("repeated split expected 200, got %d (%s)", rrSecondSplit.Code, rrSecondSplit.Body.String())
		}
		var baseClassAfterSecond string
		var baseCreatedAtAfter time.Time
		if err := adminPool.QueryRow(ctx, `SELECT original_classification, created_at FROM public.bank_transaction_split_baselines WHERE bank_transaction_id = $1`, btRestoreFullID).Scan(&baseClassAfterSecond, &baseCreatedAtAfter); err != nil {
			t.Fatalf("read baseline after 2nd split failed: %v", err)
		}
		if baseClassAfterSecond != "expense" || !baseCreatedAtAfter.Equal(baselineCreatedAt) {
			t.Fatalf("repeated split modified baseline: class=%q created_at=%v vs %v", baseClassAfterSecond, baseCreatedAtAfter, baselineCreatedAt)
		}

		// RemoveSplits restores exact original entry & deletes baseline
		rrRemoveFull := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/transactions/"+btRestoreFullID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-full-remove"}, "")
		if rrRemoveFull.Code != http.StatusOK {
			t.Fatalf("remove splits expected 200, got %d (%s)", rrRemoveFull.Code, rrRemoveFull.Body.String())
		}
		var restoredFull api.TransactionSplitsDTO
		_ = json.Unmarshal(rrRemoveFull.Body.Bytes(), &restoredFull)
		if restoredFull.IsSplit || len(restoredFull.Entries) != 1 {
			t.Fatalf("unexpected restored shape: %+v", restoredFull)
		}
		re := restoredFull.Entries[0]
		if re.Classification != "expense" ||
			re.PayerUserID == nil || *re.PayerUserID != partnerB.User.ID ||
			re.BeneficiaryType != "partner_b" ||
			re.CategoryID == nil || *re.CategoryID != customCat1 ||
			re.CategorySource != "rule" ||
			re.CategorizedByRuleID == nil || *re.CategorizedByRuleID != ruleLinkedID ||
			re.UserComment == nil || *re.UserComment != "original hotel invoice #42" ||
			!re.EntryTime.Equal(tOrig) {
			t.Fatalf("baseline restoration mismatch! got=%+v (want payer=%s cat=%s rule=%s time=%v)", re, partnerB.User.ID, customCat1, ruleLinkedID, tOrig)
		}
		var baseLeftAfter int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.bank_transaction_split_baselines WHERE bank_transaction_id = $1`, btRestoreFullID).Scan(&baseLeftAfter)
		if baseLeftAfter != 0 {
			t.Fatalf("expected baseline deleted after restoration, got %d rows", baseLeftAfter)
		}

		// Re-check May RUB analytics reconciliation after split + remove cycle
		endInc, endExp, endCnt := getMaySummary()
		if endInc != baseInc || endExp != baseExp || endCnt != baseCnt {
			t.Fatalf("analytics drift after full split->remove cycle: got (%d,%d,%d) want (%d,%d,%d)", endInc, endExp, endCnt, baseInc, baseExp, baseCnt)
		}

		// 4. Excluded classification preserved even when splits used 'expense'
		rrSplitExcl := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btRestoreExclID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-excl-split"},
			fmt.Sprintf(`{"splits":[{"amount_minor":-20000,"classification":"expense","category_id":"%s"},{"amount_minor":-30000,"classification":"expense","category_id":"%s"}]}`, sysCatExpID, sysCatExpID))
		if rrSplitExcl.Code != http.StatusOK {
			t.Fatalf("split excluded tx expected 200, got %d (%s)", rrSplitExcl.Code, rrSplitExcl.Body.String())
		}
		rrRemExcl := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/transactions/"+btRestoreExclID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-excl-remove"}, "")
		if rrRemExcl.Code != http.StatusOK {
			t.Fatalf("remove splits on excluded tx expected 200, got %d (%s)", rrRemExcl.Code, rrRemExcl.Body.String())
		}
		var dtoExcl api.TransactionSplitsDTO
		_ = json.Unmarshal(rrRemExcl.Body.Bytes(), &dtoExcl)
		if len(dtoExcl.Entries) != 1 || dtoExcl.Entries[0].Classification != "excluded" || dtoExcl.Entries[0].BeneficiaryType != "child" ||
			dtoExcl.Entries[0].UserComment == nil || *dtoExcl.Entries[0].UserComment != "keep excluded state" {
			t.Fatalf("expected exact excluded restoration, got %+v", dtoExcl.Entries)
		}

		// 5. Archived original category -> conservative fallback (category_id=NULL, category_source='fallback') while keeping classification/payer/beneficiary/comment/time
		rrSplitArch := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btRestoreCatArch.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-arch-split"},
			fmt.Sprintf(`{"splits":[{"amount_minor":-15000,"category_id":"%s"},{"amount_minor":-15000,"category_id":"%s"}]}`, customCat1, customCat1))
		if rrSplitArch.Code != http.StatusOK {
			t.Fatalf("split arch-cat tx expected 200, got %d", rrSplitArch.Code)
		}
		rrArchCat := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories/"+customCatArch.String()+"/archive", permanentOwner.AccessToken, famAHdr, nil, "")
		if rrArchCat.Code != http.StatusOK {
			t.Fatalf("archive customCatArch expected 200, got %d", rrArchCat.Code)
		}
		rrRemArch := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/transactions/"+btRestoreCatArch.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-arch-remove"}, "")
		if rrRemArch.Code != http.StatusOK {
			t.Fatalf("remove splits after category archive expected 200, got %d (%s)", rrRemArch.Code, rrRemArch.Body.String())
		}
		var dtoArch api.TransactionSplitsDTO
		_ = json.Unmarshal(rrRemArch.Body.Bytes(), &dtoArch)
		if len(dtoArch.Entries) != 1 || dtoArch.Entries[0].CategoryID != nil || dtoArch.Entries[0].CategorySource != "fallback" ||
			dtoArch.Entries[0].BeneficiaryType != "other" || dtoArch.Entries[0].UserComment == nil || *dtoArch.Entries[0].UserComment != "original before archive" {
			t.Fatalf("expected conservative fallback when original category archived, got %+v", dtoArch.Entries)
		}

		// 6. Deleted rule while transaction is split -> ON DELETE SET NULL on baseline.original_categorized_by_rule_id, RemoveSplits succeeds preserving category_id/source
		rrSplitRDel := doAuthJSONWithHeaders(router, http.MethodPut, "/api/v1/transactions/"+btRestoreRuleDelID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-rdel-split"},
			fmt.Sprintf(`{"splits":[{"amount_minor":-15000,"category_id":"%s"},{"amount_minor":-20000,"category_id":"%s"}]}`, customCat1, customCat1))
		if rrSplitRDel.Code != http.StatusOK {
			t.Fatalf("split rdel tx expected 200, got %d", rrSplitRDel.Code)
		}
		rrDelRule := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/rules/"+ruleLinkedID.String(), permanentOwner.AccessToken, famAHdr, nil, "")
		if rrDelRule.Code != http.StatusNoContent {
			t.Fatalf("delete rule while tx split expected 204, got %d (%s)", rrDelRule.Code, rrDelRule.Body.String())
		}
		rrRemRDel := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/transactions/"+btRestoreRuleDelID.String()+"/splits", permanentOwner.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv5-rdel-remove"}, "")
		if rrRemRDel.Code != http.StatusOK {
			t.Fatalf("remove splits after rule delete expected 200, got %d (%s)", rrRemRDel.Code, rrRemRDel.Body.String())
		}
		var dtoRDel api.TransactionSplitsDTO
		_ = json.Unmarshal(rrRemRDel.Body.Bytes(), &dtoRDel)
		if len(dtoRDel.Entries) != 1 || dtoRDel.Entries[0].CategoryID == nil || *dtoRDel.Entries[0].CategoryID != customCat1 ||
			dtoRDel.Entries[0].CategorySource != "rule" || dtoRDel.Entries[0].CategorizedByRuleID != nil || dtoRDel.Entries[0].BeneficiaryType != "partner_a" {
			t.Fatalf("expected preserved category & NULL rule ID after rule deletion, got %+v", dtoRDel.Entries)
		}
	})
}

func TestStage44_P3Remediation_ADV006_ADV007_PG16(t *testing.T) {
	ensureStage41Migrated(t)
	ctx := context.Background()

	pool, err := database.NewPool(ctx, stage41AppConnStr())
	if err != nil {
		t.Fatalf("database.NewPool (family_app) failed: %v", err)
	}
	defer pool.Close()

	adminPool, err := pgxpool.New(ctx, "postgres://postgres:postgres@localhost:5432/family_finance_migration_test?sslmode=disable")
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	defer adminPool.Close()

	authCfg := auth.DefaultConfig()
	authCfg.JWTSecret = "stage44-p3-remediation-secret-key-at-least-32b!"
	authCfg.RateLimits.RegisterPerIPLimit = 100

	router, err := setupRouter(pool, &authCfg)
	if err != nil {
		t.Fatalf("setupRouter failed: %v", err)
	}

	ownerA := registerUserViaHTTP(t, router, "p3-ownerA")
	partnerA := registerUserViaHTTP(t, router, "p3-partnerA")
	ownerB := registerUserViaHTTP(t, router, "p3-ownerB")

	if err := database.WithFamilyUserTx(ctx, pool, ownerA.Family.ID, ownerA.User.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'partner')`, ownerA.Family.ID, partnerA.User.ID)
		return err
	}); err != nil {
		t.Fatalf("add partnerA failed: %v", err)
	}

	famAHdr := ownerA.Family.ID.String()
	t.Cleanup(func() {
		_, _ = adminPool.Exec(ctx, `DELETE FROM public.families WHERE id IN ($1, $2)`, ownerA.Family.ID, ownerB.Family.ID)
		_, _ = adminPool.Exec(ctx, `DELETE FROM public.users WHERE id IN ($1, $2, $3)`, ownerA.User.ID, partnerA.User.ID, ownerB.User.ID)
	})

	var (
		accOwnerRUB, accPartnerRUB           uuid.UUID
		ownerBankEntryID, partnerBankEntryID uuid.UUID
		ruleID, customCatID                  uuid.UUID
	)
	err = database.WithFamilyUserTx(ctx, pool, ownerA.Family.ID, ownerA.User.ID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'P3 Owner RUB', 'checking', 'RUB', 500000, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID).Scan(&accOwnerRUB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'P3 Partner RUB', 'checking', 'RUB', 200000, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, partnerA.User.ID).Scan(&accPartnerRUB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.categories (family_id, name, type, is_system)
			VALUES ($1, 'P3 Rule Cat', 'expense', FALSE) RETURNING id
		`, ownerA.Family.ID).Scan(&customCatID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.categorization_rules (family_id, created_by_user_id, category_id, priority, rule_type, match_value)
			VALUES ($1, $2, $3, 50, 'merchant_name_contains', 'p3merchant') RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID, customCatID).Scan(&ruleID); err != nil {
			return err
		}
		seedBankEntry := func(accID uuid.UUID, fp string, payer *uuid.UUID) (uuid.UUID, error) {
			var btID, eID uuid.UUID
			if err := tx.QueryRow(ctx, `
				INSERT INTO public.bank_transactions (
					family_id, account_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time, raw_description
				) VALUES ($1, $2, $3, 1, -25000, 'RUB', -25000, 'RUB', 'posted', 'purchase', NOW(), NOW(), 'P3 Bank Entry')
				RETURNING id
			`, ownerA.Family.ID, accID, fp).Scan(&btID); err != nil {
				return uuid.Nil, err
			}
			if err := tx.QueryRow(ctx, `
				INSERT INTO public.accounting_entries (
					family_id, bank_transaction_id, account_id, amount_minor, currency, classification, payer_user_id, entry_time
				) VALUES ($1, $2, $3, -25000, 'RUB', 'expense', $4, NOW()) RETURNING id
			`, ownerA.Family.ID, btID, accID, payer).Scan(&eID); err != nil {
				return uuid.Nil, err
			}
			return eID, nil
		}
		var e error
		ownerBankEntryID, e = seedBankEntry(accOwnerRUB, "p3_fp_owner_bank", &ownerA.User.ID)
		if e != nil {
			return e
		}
		partnerBankEntryID, e = seedBankEntry(accPartnerRUB, "p3_fp_partner_bank", &partnerA.User.ID)
		return e
	})
	if err != nil {
		t.Fatalf("seed Stage 4.4 P3 fixtures failed: %v", err)
	}

	// =========================================================================
	// ADV-006: Active Child Rename Under Archived Parent + Explicit JSON Nulls
	// =========================================================================
	t.Run("ADV006_category_nullable_fields_and_child_rename_under_archived_parent", func(t *testing.T) {
		rrParent := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv6-parent"},
			`{"name":"P3 Parent","type":"expense","icon":"folder","color":"#112233"}`)
		if rrParent.Code != http.StatusCreated {
			t.Fatalf("create parent expected 201, got %d (%s)", rrParent.Code, rrParent.Body.String())
		}
		var parentDTO api.CategoryDTO
		_ = json.Unmarshal(rrParent.Body.Bytes(), &parentDTO)

		rrOtherArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv6-other-arch"},
			`{"name":"P3 Other Archived","type":"expense"}`)
		if rrOtherArch.Code != http.StatusCreated {
			t.Fatalf("create other archived expected 201, got %d", rrOtherArch.Code)
		}
		var otherArchDTO api.CategoryDTO
		_ = json.Unmarshal(rrOtherArch.Body.Bytes(), &otherArchDTO)

		rrChild := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv6-child"},
			fmt.Sprintf(`{"parent_id":"%s","name":"P3 Child","type":"expense","icon":"apple","color":"#2E7D32"}`, parentDTO.ID))
		if rrChild.Code != http.StatusCreated {
			t.Fatalf("create child expected 201, got %d (%s)", rrChild.Code, rrChild.Body.String())
		}
		var childDTO api.CategoryDTO
		_ = json.Unmarshal(rrChild.Body.Bytes(), &childDTO)

		// Archive both parents
		for _, pid := range []uuid.UUID{parentDTO.ID, otherArchDTO.ID} {
			rrArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories/"+pid.String()+"/archive", ownerA.AccessToken, famAHdr, nil, "")
			if rrArch.Code != http.StatusOK {
				t.Fatalf("archive parent %s expected 200, got %d", pid, rrArch.Code)
			}
		}

		// Archived category itself remains immutable (409 CATEGORY_ARCHIVED)
		rrMutArch := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+parentDTO.ID.String(), ownerA.AccessToken, famAHdr, nil, `{"name":"HackArchived"}`)
		if rrMutArch.Code != http.StatusConflict {
			t.Fatalf("updating archived parent expected 409, got %d", rrMutArch.Code)
		}

		// Active child under archived parent CAN be renamed while omitting parent_id (preserving icon & color)
		rrRename := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+childDTO.ID.String(), ownerA.AccessToken, famAHdr, nil, `{"name":"P3 Child Renamed"}`)
		if rrRename.Code != http.StatusOK {
			t.Fatalf("renaming active child under archived parent expected 200, got %d (%s)", rrRename.Code, rrRename.Body.String())
		}
		var renamed api.CategoryDTO
		_ = json.Unmarshal(rrRename.Body.Bytes(), &renamed)
		if renamed.Name != "P3 Child Renamed" || renamed.ParentID == nil || *renamed.ParentID != parentDTO.ID ||
			renamed.Icon == nil || *renamed.Icon != "apple" || renamed.Color == nil || *renamed.Color != "#2E7D32" {
			t.Fatalf("unexpected child state after rename: %+v", renamed)
		}

		// Passing the SAME archived parent_id explicitly succeeds; assigning a DIFFERENT archived parent MUST still fail (409 CATEGORY_ARCHIVED)
		rrSameParent := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+childDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			fmt.Sprintf(`{"parent_id":"%s","name":"P3 Child SameParent"}`, parentDTO.ID))
		if rrSameParent.Code != http.StatusOK {
			t.Fatalf("patching child with unchanged archived parent expected 200, got %d (%s)", rrSameParent.Code, rrSameParent.Body.String())
		}
		rrNewArchParent := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+childDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			fmt.Sprintf(`{"parent_id":"%s"}`, otherArchDTO.ID))
		if rrNewArchParent.Code != http.StatusConflict {
			t.Fatalf("assigning DIFFERENT archived parent expected 409 CATEGORY_ARCHIVED, got %d (%s)", rrNewArchParent.Code, rrNewArchParent.Body.String())
		}
		var archProb api.Problem
		_ = json.Unmarshal(rrNewArchParent.Body.Bytes(), &archProb)
		if archProb.Code != api.CodeCategoryArchived {
			t.Fatalf("expected code %s, got %q", api.CodeCategoryArchived, archProb.Code)
		}

		// Explicit JSON nulls clear icon, color, and parent_id
		rrClearNulls := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+childDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			`{"icon":null,"color":null,"parent_id":null}`)
		if rrClearNulls.Code != http.StatusOK {
			t.Fatalf("clearing nullable category fields with null expected 200, got %d (%s)", rrClearNulls.Code, rrClearNulls.Body.String())
		}
		var cleared api.CategoryDTO
		_ = json.Unmarshal(rrClearNulls.Body.Bytes(), &cleared)
		if cleared.Icon != nil || cleared.Color != nil || cleared.ParentID != nil || cleared.Name != "P3 Child SameParent" {
			t.Fatalf("expected icon, color, and parent_id cleared to nil, got %+v", cleared)
		}

		// Re-assign icon/color & re-parent child cleanly, then verify omitting preserves while empty string clears icon
		rrSetMeta := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+childDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			`{"icon":"star","color":"#123456"}`)
		if rrSetMeta.Code != http.StatusOK {
			t.Fatalf("set icon/color expected 200, got %d (%s)", rrSetMeta.Code, rrSetMeta.Body.String())
		}
		rrOmitKeep := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+childDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			`{"name":"P3 Child KeepMeta"}`)
		if rrOmitKeep.Code != http.StatusOK {
			t.Fatalf("omitted PATCH expected 200, got %d", rrOmitKeep.Code)
		}
		var keptDTO api.CategoryDTO
		_ = json.Unmarshal(rrOmitKeep.Body.Bytes(), &keptDTO)
		if keptDTO.Icon == nil || *keptDTO.Icon != "star" || keptDTO.Color == nil || *keptDTO.Color != "#123456" {
			t.Fatalf("expected omitted PATCH fields to preserve icon/color, got %+v", keptDTO)
		}
		rrBlankIcon := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+childDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			`{"icon":"   "}`)
		if rrBlankIcon.Code != http.StatusOK {
			t.Fatalf("whitespace icon PATCH expected 200, got %d", rrBlankIcon.Code)
		}
		var blankIconDTO api.CategoryDTO
		_ = json.Unmarshal(rrBlankIcon.Body.Bytes(), &blankIconDTO)
		if blankIconDTO.Icon != nil || blankIconDTO.Color == nil || *blankIconDTO.Color != "#123456" {
			t.Fatalf("expected whitespace icon cleared while keeping color, got %+v", blankIconDTO)
		}

		// Creating a NEW child under archived parent MUST still return 409 CATEGORY_ARCHIVED
		rrNewChildUnderArch := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/categories", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv6-new-child-under-arch"},
			fmt.Sprintf(`{"parent_id":"%s","name":"Forbidden Child","type":"expense"}`, parentDTO.ID))
		if rrNewChildUnderArch.Code != http.StatusConflict {
			t.Fatalf("POST child under archived parent expected 409 CATEGORY_ARCHIVED, got %d", rrNewChildUnderArch.Code)
		}

		// GET /api/v1/categories default omits archived parent and includes renamed child; ?include_archived=true shows both; cross-family PATCH returns 404
		rrListActive := doAuthJSONWithHeaders(router, http.MethodGet, "/api/v1/categories", ownerA.AccessToken, famAHdr, nil, "")
		if rrListActive.Code != http.StatusOK || strings.Contains(rrListActive.Body.String(), parentDTO.ID.String()) || !strings.Contains(rrListActive.Body.String(), "P3 Child KeepMeta") {
			t.Fatalf("active GET /categories mismatch: code=%d body=%s", rrListActive.Code, rrListActive.Body.String())
		}
		rrCrossCatPatch := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/categories/"+childDTO.ID.String(), ownerB.AccessToken, "", nil, `{"name":"CrossHack"}`)
		if rrCrossCatPatch.Code != http.StatusNotFound {
			t.Fatalf("cross-family PATCH /categories expected 404, got %d", rrCrossCatPatch.Code)
		}

		// Also verify nullable PATCH fields on manual transactions (category_id: null, payer_user_id: null, user_comment: null)
		rrManCreate := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv6-man-create"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-15000,"currency":"RUB","classification":"expense","category_id":"%s","payer_user_id":"%s","entry_time":"2026-06-10T10:00:00Z","user_comment":"initial note"}`,
				accOwnerRUB, customCatID, partnerA.User.ID))
		if rrManCreate.Code != http.StatusCreated {
			t.Fatalf("create manual tx expected 201, got %d (%s)", rrManCreate.Code, rrManCreate.Body.String())
		}
		var manDTO api.EntryMutationDTO
		_ = json.Unmarshal(rrManCreate.Body.Bytes(), &manDTO)

		rrManClearNulls := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+manDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			`{"category_id":null,"payer_user_id":null,"user_comment":null}`)
		if rrManClearNulls.Code != http.StatusOK {
			t.Fatalf("patch manual tx with nulls expected 200, got %d (%s)", rrManClearNulls.Code, rrManClearNulls.Body.String())
		}
		var manCleared api.EntryMutationDTO
		_ = json.Unmarshal(rrManClearNulls.Body.Bytes(), &manCleared)
		if manCleared.CategoryID != nil || manCleared.CategorySource != "none" || manCleared.PayerUserID != nil || manCleared.UserComment != nil {
			t.Fatalf("expected manual tx category_id, payer_user_id, and user_comment cleared to nil, got %+v", manCleared)
		}
	})

	// =========================================================================
	// ADV-007: Authorization Error Precedence (403 Before 409) & Rule Preservation
	// =========================================================================
	t.Run("ADV007_manual_endpoint_authz_before_bank_immutability_and_rule_id_preserved", func(t *testing.T) {
		var entriesBefore, auditsBefore int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1`, ownerA.Family.ID).Scan(&entriesBefore)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, ownerA.Family.ID).Scan(&auditsBefore)

		// Partner targeting owner's bank-backed entry MUST receive 403 FORBIDDEN (NOT 409 BANK_TRANSACTION_IMMUTABLE)
		rrPartnerPatch := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+ownerBankEntryID.String(), partnerA.AccessToken, famAHdr, nil,
			`{"user_comment":"unauthorized probe"}`)
		if rrPartnerPatch.Code != http.StatusForbidden {
			t.Fatalf("partner PATCH owner bank entry expected 403 FORBIDDEN before 409, got %d (%s)", rrPartnerPatch.Code, rrPartnerPatch.Body.String())
		}
		var patchProb api.Problem
		_ = json.Unmarshal(rrPartnerPatch.Body.Bytes(), &patchProb)
		if patchProb.Code != api.CodeForbidden || strings.Contains(rrPartnerPatch.Body.String(), "BANK_TRANSACTION_IMMUTABLE") || strings.Contains(strings.ToLower(rrPartnerPatch.Body.String()), "bank") {
			t.Fatalf("partner PATCH leaked bank-backed status: %s", rrPartnerPatch.Body.String())
		}

		rrPartnerDelete := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+ownerBankEntryID.String(), partnerA.AccessToken, famAHdr, nil, "")
		if rrPartnerDelete.Code != http.StatusForbidden {
			t.Fatalf("partner DELETE owner bank entry expected 403 FORBIDDEN before 409, got %d (%s)", rrPartnerDelete.Code, rrPartnerDelete.Body.String())
		}
		var delProb api.Problem
		_ = json.Unmarshal(rrPartnerDelete.Body.Bytes(), &delProb)
		if delProb.Code != api.CodeForbidden || strings.Contains(rrPartnerDelete.Body.String(), "BANK_TRANSACTION_IMMUTABLE") || strings.Contains(strings.ToLower(rrPartnerDelete.Body.String()), "bank") {
			t.Fatalf("partner DELETE leaked bank-backed status: %s", rrPartnerDelete.Body.String())
		}

		// Cross-family user remains non-disclosing 404
		rrCrossPatch := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+ownerBankEntryID.String(), ownerB.AccessToken, "", nil, `{"user_comment":"cross"}`)
		if rrCrossPatch.Code != http.StatusNotFound {
			t.Fatalf("cross-family PATCH expected 404, got %d (%s)", rrCrossPatch.Code, rrCrossPatch.Body.String())
		}
		rrCrossDelete := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+ownerBankEntryID.String(), ownerB.AccessToken, "", nil, "")
		if rrCrossDelete.Code != http.StatusNotFound {
			t.Fatalf("cross-family DELETE expected 404, got %d (%s)", rrCrossDelete.Code, rrCrossDelete.Body.String())
		}

		// Verify ZERO financial or audit mutations from unauthorized/cross-family probes
		var entriesAfter, auditsAfter int
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1`, ownerA.Family.ID).Scan(&entriesAfter)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, ownerA.Family.ID).Scan(&auditsAfter)
		if entriesAfter != entriesBefore || auditsAfter != auditsBefore {
			t.Fatalf("unauthorized probes modified DB/audit: entries %d->%d audits %d->%d", entriesBefore, entriesAfter, auditsBefore, auditsAfter)
		}

		// Owner targeting own bank entry AND partner targeting own bank entry STILL get 409 BANK_TRANSACTION_IMMUTABLE
		for _, tc := range []struct {
			name, tok, method, body string
			id                      uuid.UUID
		}{
			{"owner_patch_bank", ownerA.AccessToken, http.MethodPatch, `{"user_comment":"imm"}`, ownerBankEntryID},
			{"owner_delete_bank", ownerA.AccessToken, http.MethodDelete, "", ownerBankEntryID},
			{"partner_patch_own_bank", partnerA.AccessToken, http.MethodPatch, `{"user_comment":"imm"}`, partnerBankEntryID},
			{"partner_delete_own_bank", partnerA.AccessToken, http.MethodDelete, "", partnerBankEntryID},
		} {
			rr := doAuthJSONWithHeaders(router, tc.method, "/api/v1/manual-transactions/"+tc.id.String(), tc.tok, famAHdr, nil, tc.body)
			if rr.Code != http.StatusConflict {
				t.Fatalf("%s expected 409 BANK_TRANSACTION_IMMUTABLE, got %d (%s)", tc.name, rr.Code, rr.Body.String())
			}
			var p api.Problem
			_ = json.Unmarshal(rr.Body.Bytes(), &p)
			if p.Code != api.CodeBankTxImmutable {
				t.Fatalf("%s expected %s, got %q", tc.name, api.CodeBankTxImmutable, p.Code)
			}
		}

		// Rule-categorized manual entry preserves categorized_by_rule_id when category_id is untouched,
		// and clears it cleanly when category_id IS updated.
		rrManRule := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", ownerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv7-man-rule"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-9000,"currency":"RUB","classification":"expense","entry_time":"2026-06-11T10:00:00Z","user_comment":"pre-rule"}`, accOwnerRUB))
		if rrManRule.Code != http.StatusCreated {
			t.Fatalf("create manual tx for rule check expected 201, got %d (%s)", rrManRule.Code, rrManRule.Body.String())
		}
		var manRuleDTO api.EntryMutationDTO
		_ = json.Unmarshal(rrManRule.Body.Bytes(), &manRuleDTO)

		if _, err := adminPool.Exec(ctx, `
			UPDATE public.accounting_entries
			SET category_id = $1,
			    category_source = 'rule',
			    categorized_by_rule_id = $2,
			    categorization_reason = 'matched p3merchant rule',
			    categorized_at = NOW()
			WHERE id = $3
		`, customCatID, ruleID, manRuleDTO.ID); err != nil {
			t.Fatalf("assign rule metadata on manual entry failed: %v", err)
		}

		rrPreserveRule := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+manRuleDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			`{"user_comment":"updated note only"}`)
		if rrPreserveRule.Code != http.StatusOK {
			t.Fatalf("patch comment on rule-categorized manual tx expected 200, got %d (%s)", rrPreserveRule.Code, rrPreserveRule.Body.String())
		}
		var preservedDTO api.EntryMutationDTO
		_ = json.Unmarshal(rrPreserveRule.Body.Bytes(), &preservedDTO)
		if preservedDTO.CategorySource != "rule" || preservedDTO.CategoryID == nil || *preservedDTO.CategoryID != customCatID ||
			preservedDTO.CategorizedByRuleID == nil || *preservedDTO.CategorizedByRuleID != ruleID ||
			preservedDTO.UserComment == nil || *preservedDTO.UserComment != "updated note only" {
			t.Fatalf("expected categorized_by_rule_id preserved on non-category PATCH, got %+v", preservedDTO)
		}

		// Partner + nonexistent UUID -> 404 NOT_FOUND; Partner + чужой manual entry -> 403 FORBIDDEN (zero DB/audit side effects)
		missingID := uuid.New()
		for _, path := range []string{"/api/v1/manual-transactions/" + missingID.String()} {
			rrM1 := doAuthJSONWithHeaders(router, http.MethodPatch, path, partnerA.AccessToken, famAHdr, nil, `{"user_comment":"missing"}`)
			if rrM1.Code != http.StatusNotFound {
				t.Fatalf("partner PATCH missing ID expected 404, got %d", rrM1.Code)
			}
			rrM2 := doAuthJSONWithHeaders(router, http.MethodDelete, path, partnerA.AccessToken, famAHdr, nil, "")
			if rrM2.Code != http.StatusNotFound {
				t.Fatalf("partner DELETE missing ID expected 404, got %d", rrM2.Code)
			}
		}

		// Partner + own manual transaction -> 200 PATCH & 204 DELETE; Owner + partner's manual transaction -> 200 PATCH & 204 DELETE
		rrPManCreate := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv7-partner-own-man-1"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-4500,"currency":"RUB","classification":"expense","entry_time":"2026-06-12T10:00:00Z","user_comment":"p-own"}`, accPartnerRUB))
		if rrPManCreate.Code != http.StatusCreated {
			t.Fatalf("partner create own manual tx expected 201, got %d (%s)", rrPManCreate.Code, rrPManCreate.Body.String())
		}
		var pMan1 api.EntryMutationDTO
		_ = json.Unmarshal(rrPManCreate.Body.Bytes(), &pMan1)

		if rr := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+pMan1.ID.String(), partnerA.AccessToken, famAHdr, nil, `{"user_comment":"p-own-updated"}`); rr.Code != http.StatusOK {
			t.Fatalf("partner PATCH own manual tx expected 200, got %d (%s)", rr.Code, rr.Body.String())
		}
		if rr := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+pMan1.ID.String(), partnerA.AccessToken, famAHdr, nil, ""); rr.Code != http.StatusNoContent {
			t.Fatalf("partner DELETE own manual tx expected 204, got %d (%s)", rr.Code, rr.Body.String())
		}

		rrPManCreate2 := doAuthJSONWithHeaders(router, http.MethodPost, "/api/v1/manual-transactions", partnerA.AccessToken, famAHdr,
			map[string]string{api.HeaderIdempotencyKey: "adv7-partner-own-man-2"},
			fmt.Sprintf(`{"account_id":"%s","amount_minor":-5500,"currency":"RUB","classification":"expense","entry_time":"2026-06-12T11:00:00Z","user_comment":"p2"}`, accPartnerRUB))
		if rrPManCreate2.Code != http.StatusCreated {
			t.Fatalf("partner create 2nd manual tx expected 201, got %d", rrPManCreate2.Code)
		}
		var pMan2 api.EntryMutationDTO
		_ = json.Unmarshal(rrPManCreate2.Body.Bytes(), &pMan2)
		if rr := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+pMan2.ID.String(), ownerA.AccessToken, famAHdr, nil, `{"user_comment":"owner-edited-partner-tx"}`); rr.Code != http.StatusOK {
			t.Fatalf("owner PATCH partner manual tx expected 200, got %d (%s)", rr.Code, rr.Body.String())
		}
		if rr := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+pMan2.ID.String(), ownerA.AccessToken, famAHdr, nil, ""); rr.Code != http.StatusNoContent {
			t.Fatalf("owner DELETE partner manual tx expected 204, got %d (%s)", rr.Code, rr.Body.String())
		}

		// Explicitly changing category_id switches category_source -> 'manual' and clears categorized_by_rule_id
		rrChangeCat := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+manRuleDTO.ID.String(), ownerA.AccessToken, famAHdr, nil,
			fmt.Sprintf(`{"category_id":"%s"}`, customCatID))
		if rrChangeCat.Code != http.StatusOK {
			t.Fatalf("patch category_id on manual tx expected 200, got %d (%s)", rrChangeCat.Code, rrChangeCat.Body.String())
		}
		var changedCatDTO api.EntryMutationDTO
		_ = json.Unmarshal(rrChangeCat.Body.Bytes(), &changedCatDTO)
		if changedCatDTO.CategorySource != "manual" || changedCatDTO.CategorizedByRuleID != nil {
			t.Fatalf("expected category_source='manual' and nil rule ID when category explicitly changed, got %+v", changedCatDTO)
		}

		// Partner targeting owner's manual entry (non-bank) MUST receive 403 FORBIDDEN without mutating entries/audit
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1`, ownerA.Family.ID).Scan(&entriesBefore)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, ownerA.Family.ID).Scan(&auditsBefore)
		if rr := doAuthJSONWithHeaders(router, http.MethodPatch, "/api/v1/manual-transactions/"+manRuleDTO.ID.String(), partnerA.AccessToken, famAHdr, nil, `{"user_comment":"hack"}`); rr.Code != http.StatusForbidden {
			t.Fatalf("partner PATCH owner manual entry expected 403, got %d", rr.Code)
		}
		if rr := doAuthJSONWithHeaders(router, http.MethodDelete, "/api/v1/manual-transactions/"+manRuleDTO.ID.String(), partnerA.AccessToken, famAHdr, nil, ""); rr.Code != http.StatusForbidden {
			t.Fatalf("partner DELETE owner manual entry expected 403, got %d", rr.Code)
		}
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.accounting_entries WHERE family_id = $1`, ownerA.Family.ID).Scan(&entriesAfter)
		_ = adminPool.QueryRow(ctx, `SELECT count(*) FROM public.audit_logs WHERE family_id = $1`, ownerA.Family.ID).Scan(&auditsAfter)
		if entriesAfter != entriesBefore || auditsAfter != auditsBefore {
			t.Fatalf("denied partner manual entry access modified DB/audit: entries %d->%d audits %d->%d", entriesBefore, entriesAfter, auditsBefore, auditsAfter)
		}
	})
}
