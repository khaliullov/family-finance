package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/api"
	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/database"
)

func TestStage42_ReadOnlyTransactionsTransfersAnalytics_PG16_Reconciliation_IDOR(t *testing.T) {
	ensureStage41Migrated(t)
	ctx := context.Background()

	// Connect strictly as non-superuser family_app (validates FORCE RLS fail-closed)
	pool, err := database.NewPool(ctx, stage41AppConnStr())
	if err != nil {
		t.Fatalf("database.NewPool (family_app) failed: %v", err)
	}
	defer pool.Close()

	authCfg := auth.DefaultConfig()
	authCfg.JWTSecret = "stage42-integration-secret-key-at-least-32-bytes!!"
	authCfg.RateLimits.RegisterPerIPLimit = 100

	router, err := setupRouter(pool, &authCfg)
	if err != nil {
		t.Fatalf("setupRouter failed: %v", err)
	}

	// Bootstrap Family A (ownerA + viewerA) and Family B (ownerB)
	ownerA := registerUserViaHTTP(t, router, "s42-ownerA")
	viewerA := registerUserViaHTTP(t, router, "s42-viewerA")
	ownerB := registerUserViaHTTP(t, router, "s42-ownerB")

	err = database.WithFamilyUserTx(ctx, pool, ownerA.Family.ID, ownerA.User.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'viewer')`, ownerA.Family.ID, viewerA.User.ID)
		return err
	})
	if err != nil {
		t.Fatalf("add viewerA failed: %v", err)
	}

	// Fixed deterministic UTC window: March 2026
	fromStr := "2026-03-01T00:00:00Z"
	toStr := "2026-03-31T23:59:59Z"
	tBase := time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)

	var (
		accCheckRUB, accSavRUB, accCCRUB, accCheckUSD, accArchRUB uuid.UUID
		catParentFood, catChildGroceries, catTransport, catSalary uuid.UUID
		btSplitID, splitEntry1ID, splitEntry2ID, manualEntryID    uuid.UUID
		btConfirmedSrc, btConfirmedDst, tmConfirmedID             uuid.UUID
		btSuggestedSrc, btSuggestedDst, tmSuggestedID             uuid.UUID
		btUnmatchedOutID                                          uuid.UUID
		accB, catB, btBID, tmBID                                  uuid.UUID
	)

	// Seed rich multi-currency, split, refund, transfer, pending, cancelled, archived dataset for Family A
	err = database.WithFamilyUserTx(ctx, pool, ownerA.Family.ID, ownerA.User.ID, func(tx pgx.Tx) error {
		// Accounts with distinct epistemic balance states
		balCheck := int64(5000000)
		balSav := int64(10000000)
		debtCC := int64(150000)
		balUSD := int64(200000)
		balArch := int64(50000)

		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'Main RUB', 'checking', 'RUB', $3, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID, balCheck).Scan(&accCheckRUB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'Savings RUB', 'savings', 'RUB', $3, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID, balSav).Scan(&accSavRUB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, debt_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'Credit RUB', 'credit_card', 'RUB', $3, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID, debtCC).Scan(&accCCRUB); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, 'USD Checking', 'checking', 'USD', $3, 'bank_api', NOW()) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID, balUSD).Scan(&accCheckUSD); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor, is_archived)
			VALUES ($1, $2, 'Old Archived RUB', 'checking', 'RUB', $3, TRUE) RETURNING id
		`, ownerA.Family.ID, ownerA.User.ID, balArch).Scan(&accArchRUB); err != nil {
			return err
		}

		// Categories (including parent -> child hierarchy to verify zero double-counting)
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.categories (family_id, name, type) VALUES ($1, 'Food Parent S42', 'expense') RETURNING id
		`, ownerA.Family.ID).Scan(&catParentFood); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.categories (family_id, parent_id, name, type) VALUES ($1, $2, 'Groceries Child S42', 'expense') RETURNING id
		`, ownerA.Family.ID, catParentFood).Scan(&catChildGroceries); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.categories (family_id, name, type) VALUES ($1, 'Transport S42', 'expense') RETURNING id
		`, ownerA.Family.ID).Scan(&catTransport); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.categories (family_id, name, type) VALUES ($1, 'Salary S42', 'income') RETURNING id
		`, ownerA.Family.ID).Scan(&catSalary); err != nil {
			return err
		}

		insertBankTx := func(accID uuid.UUID, amt int64, cur, status, opType, merch, desc string, ts time.Time) (uuid.UUID, error) {
			id := uuid.New()
			var posted *time.Time
			if status == "posted" {
				p := ts
				posted = &p
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time,
					merchant_name, raw_description
				) VALUES ($1, $2, $3, $4, 1, $5, $6, $5, $6, $7, $8, $9, $10, $11, $12)
			`, id, ownerA.Family.ID, accID, "s42fp_"+id.String()[:16], amt, cur, status, opType, ts, posted, merch, desc)
			return id, err
		}

		// 1. Salary income (+1,000,000 RUB)
		btSal, err := insertBankTx(accCheckRUB, 1000000, "RUB", "posted", "transfer_in", "Employer", "Monthly Salary", tBase)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, category_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, $4, 1000000, 'RUB', 'income', $5)
		`, ownerA.Family.ID, btSal, accCheckRUB, catSalary, tBase); err != nil {
			return err
		}

		// 2. Split purchase (-100,000 RUB = -60,000 Groceries Child + -40,000 Transport)
		btSplitID, err = insertBankTx(accCheckRUB, -100000, "RUB", "posted", "purchase", "SuperStore", "Big shopping split", tBase.Add(2*time.Hour))
		if err != nil {
			return err
		}
		splitEntry1ID = uuid.New()
		splitEntry2ID = uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, category_id, amount_minor, currency, classification, is_split, entry_time)
			VALUES
			($1, $3, $4, $5, $6, -60000, 'RUB', 'expense', TRUE, $8),
			($2, $3, $4, $5, $7, -40000, 'RUB', 'expense', TRUE, $8)
		`, splitEntry1ID, splitEntry2ID, ownerA.Family.ID, btSplitID, accCheckRUB, catChildGroceries, catTransport, tBase.Add(2*time.Hour)); err != nil {
			return err
		}

		// 3. Uncategorized purchase (-25,000 RUB)
		btUncat, err := insertBankTx(accCheckRUB, -25000, "RUB", "posted", "purchase", "Mystery Shop", "100%_literal_search_token", tBase.Add(24*time.Hour))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, category_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, NULL, -25000, 'RUB', 'expense', $4)
		`, ownerA.Family.ID, btUncat, accCheckRUB, tBase.Add(24*time.Hour)); err != nil {
			return err
		}

		// 4. Refund (+15,000 RUB, classification='expense' on Groceries Child — nets against -60,000 -> -45,000)
		btRef, err := insertBankTx(accCheckRUB, 15000, "RUB", "posted", "refund", "SuperStore", "Partial refund", tBase.Add(48*time.Hour))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, category_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, $4, 15000, 'RUB', 'expense', $5)
		`, ownerA.Family.ID, btRef, accCheckRUB, catChildGroceries, tBase.Add(48*time.Hour)); err != nil {
			return err
		}

		// 5. Manual cash expense (-10,000 RUB, Transport)
		manualEntryID = uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, category_id, amount_minor, currency, classification, is_manual, user_comment, entry_time)
			VALUES ($1, $2, NULL, $3, $4, -10000, 'RUB', 'expense', TRUE, 'Cash taxi ride', $5)
		`, manualEntryID, ownerA.Family.ID, accCheckRUB, catTransport, tBase.Add(72*time.Hour)); err != nil {
			return err
		}

		// 6. Auto-confirmed internal transfer (-300,000 Checking RUB -> +300,000 Savings RUB) -> EXCLUDED from real expenses & income
		btConfirmedSrc, err = insertBankTx(accCheckRUB, -300000, "RUB", "posted", "transfer_out", "Own Transfer", "To savings", tBase.Add(96*time.Hour))
		if err != nil {
			return err
		}
		btConfirmedDst, err = insertBankTx(accSavRUB, 300000, "RUB", "posted", "transfer_in", "Own Transfer", "From checking", tBase.Add(96*time.Hour+time.Minute))
		if err != nil {
			return err
		}
		tmConfirmedID = uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.transfer_matches (id, family_id, source_bank_transaction_id, destination_bank_transaction_id, match_type, confidence_score, status, fee_minor, is_credit_card_repayment, matched_at)
			VALUES ($1, $2, $3, $4, 'exact', 100.00, 'auto_confirmed', 0, FALSE, $5)
		`, tmConfirmedID, ownerA.Family.ID, btConfirmedSrc, btConfirmedDst, tBase.Add(96*time.Hour+time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, transfer_match_id, amount_minor, currency, classification, entry_time)
			VALUES
			($1, $2, $4, $6, -300000, 'RUB', 'expense', $7),
			($1, $3, $5, $6, 300000, 'RUB', 'income', $8)
		`, ownerA.Family.ID, btConfirmedSrc, btConfirmedDst, accCheckRUB, accSavRUB, tmConfirmedID, tBase.Add(96*time.Hour), tBase.Add(96*time.Hour+time.Minute)); err != nil {
			return err
		}

		// 7. Suggested (unconfirmed) transfer (-50,000 Checking RUB -> +50,000 Savings RUB) -> remains in real expenses until confirmed!
		btSuggestedSrc, err = insertBankTx(accCheckRUB, -50000, "RUB", "posted", "transfer_out", "Interbank", "Transfer maybe", tBase.Add(120*time.Hour))
		if err != nil {
			return err
		}
		btSuggestedDst, err = insertBankTx(accSavRUB, 50000, "RUB", "posted", "transfer_in", "Interbank", "Incoming maybe", tBase.Add(140*time.Hour))
		if err != nil {
			return err
		}
		tmSuggestedID = uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.transfer_matches (id, family_id, source_bank_transaction_id, destination_bank_transaction_id, match_type, confidence_score, status, fee_minor, is_credit_card_repayment, matched_at)
			VALUES ($1, $2, $3, $4, 'probable', 82.50, 'suggested', 0, FALSE, $5)
		`, tmSuggestedID, ownerA.Family.ID, btSuggestedSrc, btSuggestedDst, tBase.Add(140*time.Hour)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, transfer_match_id, amount_minor, currency, classification, entry_time)
			VALUES
			($1, $2, $4, NULL, -50000, 'RUB', 'expense', $6),
			($1, $3, $5, NULL, 50000, 'RUB', 'transfer', $7)
		`, ownerA.Family.ID, btSuggestedSrc, btSuggestedDst, accCheckRUB, accSavRUB, tBase.Add(120*time.Hour), tBase.Add(140*time.Hour)); err != nil {
			return err
		}

		// 8. One-sided unmatched transfer_out (-20,000 RUB, classification='transfer' -> excluded from expenses, shown in unmatched transfers)
		btUnmatchedOutID, err = insertBankTx(accCheckRUB, -20000, "RUB", "posted", "transfer_out", "External Bank", "Unmatched transfer out", tBase.Add(150*time.Hour))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, -20000, 'RUB', 'transfer', $4)
		`, ownerA.Family.ID, btUnmatchedOutID, accCheckRUB, tBase.Add(150*time.Hour)); err != nil {
			return err
		}

		// 9. Pending hold (-80,000 RUB) -> excluded from analytics, counted in pending_excluded_count
		btPend, err := insertBankTx(accCheckRUB, -80000, "RUB", "pending", "purchase", "Hotel Hold", "Pending auth", tBase.Add(160*time.Hour))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, -80000, 'RUB', 'expense', $4)
		`, ownerA.Family.ID, btPend, accCheckRUB, tBase.Add(160*time.Hour)); err != nil {
			return err
		}

		// 10. Cancelled hold (-90,000 RUB) -> excluded from analytics
		btCanc, err := insertBankTx(accCheckRUB, -90000, "RUB", "cancelled", "purchase", "Voided", "Cancelled auth", tBase.Add(165*time.Hour))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, -90000, 'RUB', 'expense', $4)
		`, ownerA.Family.ID, btCanc, accCheckRUB, tBase.Add(165*time.Hour)); err != nil {
			return err
		}

		// 11. Multi-currency USD purchase (-5,000 USD)
		btUSD, err := insertBankTx(accCheckUSD, -5000, "USD", "posted", "purchase", "Cloud Host", "USD SaaS", tBase.Add(170*time.Hour))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, -5000, 'USD', 'expense', $4)
		`, ownerA.Family.ID, btUSD, accCheckUSD, tBase.Add(170*time.Hour)); err != nil {
			return err
		}

		// 12. Archived account purchase (-7,000 RUB) -> excluded unless include_archived=true
		btArch, err := insertBankTx(accArchRUB, -7000, "RUB", "posted", "purchase", "Old Merchant", "Archived acct spend", tBase.Add(175*time.Hour))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, -7000, 'RUB', 'expense', $4)
		`, ownerA.Family.ID, btArch, accArchRUB, tBase.Add(175*time.Hour)); err != nil {
			return err
		}

		// 13. Prior-period RUB purchase (-40,000 RUB in Feb 2026) -> for compare_previous=true
		prevTime := time.Date(2026, 2, 15, 10, 0, 0, 0, time.UTC)
		btPrev, err := insertBankTx(accCheckRUB, -40000, "RUB", "posted", "purchase", "Feb Store", "Previous month", prevTime)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, category_id, amount_minor, currency, classification, entry_time)
			VALUES ($1, $2, $3, $4, -40000, 'RUB', 'expense', $5)
		`, ownerA.Family.ID, btPrev, accCheckRUB, catParentFood, prevTime); err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		t.Fatalf("seed Family A failed: %v", err)
	}

	// Seed Family B with distinct financial data to prove zero cross-tenant leakage
	err = database.WithFamilyUserTx(ctx, pool, ownerB.Family.ID, ownerB.User.ID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor)
			VALUES ($1, $2, 'FamilyB RUB', 'checking', 'RUB', 9999999) RETURNING id
		`, ownerB.Family.ID, ownerB.User.ID).Scan(&accB); err != nil {
			return err
		}
		var accB2 uuid.UUID
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency, current_balance_minor)
			VALUES ($1, $2, 'FamilyB Sav', 'savings', 'RUB', 100000) RETURNING id
		`, ownerB.Family.ID, ownerB.User.ID).Scan(&accB2); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO public.categories (family_id, name, type) VALUES ($1, 'SecretCatB', 'expense') RETURNING id
		`, ownerB.Family.ID).Scan(&catB); err != nil {
			return err
		}
		btBID = uuid.New()
		btB2 := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, posted_time,
				merchant_name, raw_description
			) VALUES
			($1, $3, $4, $6, 1, -777777, 'RUB', -777777, 'RUB', 'posted', 'transfer_out', $8, $8, 'SecretB', 'SecretB'),
			($2, $3, $5, $7, 1, 777777, 'RUB', 777777, 'RUB', 'posted', 'transfer_in', $8, $8, 'SecretB', 'SecretB')
		`, btBID, btB2, ownerB.Family.ID, accB, accB2, "bfp1_"+btBID.String()[:12], "bfp2_"+btB2.String()[:12], tBase); err != nil {
			return err
		}
		tmBID = uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.transfer_matches (id, family_id, source_bank_transaction_id, destination_bank_transaction_id, match_type, confidence_score, status, fee_minor, matched_at)
			VALUES ($1, $2, $3, $4, 'exact', 100.00, 'confirmed', 0, $5)
		`, tmBID, ownerB.Family.ID, btBID, btB2, tBase); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, category_id, transfer_match_id, amount_minor, currency, classification, entry_time)
			VALUES
			($1, $2, $4, $6, $7, -777777, 'RUB', 'expense', $8),
			($1, $3, $5, NULL, $7, 777777, 'RUB', 'income', $8)
		`, ownerB.Family.ID, btBID, btB2, accB, accB2, catB, tmBID, tBase); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed Family B failed: %v", err)
	}

	// Expected March 2026 RUB real expenses (excluding archived, pending, cancelled, confirmed transfer):
	// Split (-60,000 + -40,000) + Uncat (-25,000) + Refund (+15,000) + Manual (-10,000) + Suggested (-50,000) = -170,000 RUB
	const wantRUBExpense int64 = -170000
	const wantRUBIncome int64 = 1000000
	const wantRUBNet int64 = wantRUBIncome + wantRUBExpense // +830,000 RUB
	const wantUSDExpense int64 = -5000

	// =========================================================================
	// 1. P0 Financial Reconciliation vs PostgreSQL v_family_real_expenses & v_family_balance_summary
	// =========================================================================
	t.Run("analytics_reconciles_with_pg_views_and_each_other", func(t *testing.T) {
		// Verify directly against public.v_family_real_expenses in PostgreSQL 16
		var viewExpenseRUB int64
		var viewNetWorthRUB int64
		err := database.WithFamilyTx(ctx, pool, ownerA.Family.ID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `
				SELECT COALESCE(SUM(e.amount_minor), 0)::bigint
				FROM public.v_family_real_expenses e
				JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
				WHERE e.currency = 'RUB' AND e.entry_time >= $1 AND e.entry_time <= $2 AND a.is_archived = FALSE
			`, fromStr, toStr).Scan(&viewExpenseRUB); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT net_worth_minor FROM public.v_family_balance_summary WHERE currency = 'RUB'
			`).Scan(&viewNetWorthRUB)
		})
		if err != nil {
			t.Fatalf("query pg views failed: %v", err)
		}
		if viewExpenseRUB != wantRUBExpense {
			t.Fatalf("PG v_family_real_expenses=%d != expected %d", viewExpenseRUB, wantRUBExpense)
		}

		// A. GET /api/v1/analytics/summary?compare_previous=true
		reqSum := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/summary?from="+fromStr+"&to="+toStr+"&compare_previous=true", nil)
		reqSum.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recSum := httptest.NewRecorder()
		router.ServeHTTP(recSum, reqSum)
		if recSum.Code != http.StatusOK {
			t.Fatalf("summary failed: %d %s", recSum.Code, recSum.Body.String())
		}
		var sumResp api.AnalyticsSummaryResponseDTO
		if err := json.Unmarshal(recSum.Body.Bytes(), &sumResp); err != nil {
			t.Fatal(err)
		}
		if len(sumResp.Currencies) != 2 {
			t.Fatalf("expected 2 separate currencies (RUB, USD), got %d: %+v", len(sumResp.Currencies), sumResp.Currencies)
		}
		rubSum := sumResp.Currencies[0]
		usdSum := sumResp.Currencies[1]
		if rubSum.Currency != "RUB" || usdSum.Currency != "USD" {
			t.Fatalf("expected sorted [RUB, USD], got [%s, %s]", rubSum.Currency, usdSum.Currency)
		}
		if rubSum.TotalIncomeMinor != wantRUBIncome || rubSum.TotalExpenseMinor != wantRUBExpense || rubSum.NetCashflowMinor != wantRUBNet {
			t.Fatalf("RUB summary mismatch: got inc=%d exp=%d net=%d; want inc=%d exp=%d net=%d",
				rubSum.TotalIncomeMinor, rubSum.TotalExpenseMinor, rubSum.NetCashflowMinor, wantRUBIncome, wantRUBExpense, wantRUBNet)
		}
		if rubSum.ConfirmedTransferCount != 1 || rubSum.ConfirmedTransferOutMinor != 300000 || rubSum.PendingExcludedCount != 1 {
			t.Fatalf("unexpected RUB transfer/pending metadata: %+v", rubSum)
		}
		if rubSum.Comparison == nil || rubSum.Comparison.TotalExpenseMinor != -40000 {
			t.Fatalf("unexpected previous-period comparison: %+v", rubSum.Comparison)
		}
		if usdSum.TotalExpenseMinor != wantUSDExpense || usdSum.TotalIncomeMinor != 0 {
			t.Fatalf("USD summary mismatch: %+v", usdSum)
		}

		// Verify include_archived=true adds the -7,000 RUB archived account purchase
		reqSumArch := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/summary?from="+fromStr+"&to="+toStr+"&currency=RUB&include_archived=true", nil)
		reqSumArch.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recSumArch := httptest.NewRecorder()
		router.ServeHTTP(recSumArch, reqSumArch)
		var sumArch api.AnalyticsSummaryResponseDTO
		_ = json.Unmarshal(recSumArch.Body.Bytes(), &sumArch)
		if len(sumArch.Currencies) != 1 || sumArch.Currencies[0].TotalExpenseMinor != wantRUBExpense-7000 {
			t.Fatalf("include_archived=true expected %d, got %+v", wantRUBExpense-7000, sumArch.Currencies)
		}

		// B. GET /api/v1/analytics/cashflow across day, week, month reconciles 100% with summary
		for _, gran := range []string{"day", "week", "month"} {
			reqCF := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/cashflow?from="+fromStr+"&to="+toStr+"&granularity="+gran+"&currency=RUB", nil)
			reqCF.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
			recCF := httptest.NewRecorder()
			router.ServeHTTP(recCF, reqCF)
			if recCF.Code != http.StatusOK {
				t.Fatalf("cashflow(%s) failed: %d %s", gran, recCF.Code, recCF.Body.String())
			}
			var cfResp api.AnalyticsCashflowResponseDTO
			_ = json.Unmarshal(recCF.Body.Bytes(), &cfResp)
			if len(cfResp.Currencies) != 1 {
				t.Fatalf("cashflow(%s) expected 1 currency, got %d", gran, len(cfResp.Currencies))
			}
			var bucketInc, bucketExp int64
			for _, b := range cfResp.Currencies[0].Buckets {
				bucketInc += b.IncomeMinor
				bucketExp += b.ExpenseMinor
				if b.NetCashflowMinor != b.IncomeMinor+b.ExpenseMinor {
					t.Errorf("bucket net mismatch: %+v", b)
				}
			}
			if bucketInc != wantRUBIncome || bucketExp != wantRUBExpense {
				t.Fatalf("cashflow(%s) bucket sum (inc=%d, exp=%d) != summary (inc=%d, exp=%d)", gran, bucketInc, bucketExp, wantRUBIncome, wantRUBExpense)
			}
		}

		// C. GET /api/v1/analytics/categories reconciles 100% with summary (no parent/child double-counting + uncategorized bucket)
		reqCat := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/categories?from="+fromStr+"&to="+toStr+"&currency=RUB", nil)
		reqCat.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recCat := httptest.NewRecorder()
		router.ServeHTTP(recCat, reqCat)
		if recCat.Code != http.StatusOK {
			t.Fatalf("categories analytics failed: %d %s", recCat.Code, recCat.Body.String())
		}
		var catResp api.AnalyticsCategoriesResponseDTO
		_ = json.Unmarshal(recCat.Body.Bytes(), &catResp)
		if len(catResp.Currencies) != 1 {
			t.Fatalf("expected 1 RUB category group, got %d", len(catResp.Currencies))
		}
		rubCat := catResp.Currencies[0]
		var expCatSum, incCatSum int64
		var sawUncat, sawGroceriesChild bool
		for _, item := range rubCat.Expenses {
			expCatSum += item.TotalAmountMinor
			if item.IsUncategorized {
				sawUncat = true
				// Uncat (-25,000) + Suggested uncat (-50,000) = -75,000
				if item.TotalAmountMinor != -75000 {
					t.Errorf("expected uncategorized expense -75000, got %d", item.TotalAmountMinor)
				}
			}
			if item.CategoryID != nil && *item.CategoryID == catChildGroceries {
				sawGroceriesChild = true
				// Split (-60,000) + Refund (+15,000) = -45,000
				if item.TotalAmountMinor != -45000 {
					t.Errorf("expected Groceries Child net expense -45000, got %d", item.TotalAmountMinor)
				}
			}
		}
		for _, item := range rubCat.Income {
			incCatSum += item.TotalAmountMinor
		}
		if !sawUncat || !sawGroceriesChild {
			t.Fatalf("expected both Uncategorized and Groceries Child in breakdown: %+v", rubCat.Expenses)
		}
		if expCatSum != wantRUBExpense || incCatSum != wantRUBIncome {
			t.Fatalf("category sums (exp=%d, inc=%d) != summary (exp=%d, inc=%d)", expCatSum, incCatSum, wantRUBExpense, wantRUBIncome)
		}

		// D. GET /api/v1/analytics/accounts reconciles movement with summary & net worth with v_family_balance_summary
		reqAcc := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/accounts?from="+fromStr+"&to="+toStr, nil)
		reqAcc.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recAcc := httptest.NewRecorder()
		router.ServeHTTP(recAcc, reqAcc)
		if recAcc.Code != http.StatusOK {
			t.Fatalf("accounts analytics failed: %d %s", recAcc.Code, recAcc.Body.String())
		}
		var accResp api.AnalyticsAccountsResponseDTO
		_ = json.Unmarshal(recAcc.Body.Bytes(), &accResp)
		if len(accResp.Accounts) != 4 { // 4 active accounts (Archived excluded)
			t.Fatalf("expected 4 active accounts, got %d", len(accResp.Accounts))
		}
		var foundRUBTotal bool
		for _, ct := range accResp.CurrencyTotals {
			if ct.Currency == "RUB" {
				foundRUBTotal = true
				if ct.PeriodIncomeMinor != wantRUBIncome || ct.PeriodExpenseMinor != wantRUBExpense {
					t.Fatalf("accounts RUB period totals mismatch: %+v", ct)
				}
				if ct.KnownNetWorthMinor != viewNetWorthRUB {
					t.Fatalf("accounts RUB net worth %d != v_family_balance_summary %d", ct.KnownNetWorthMinor, viewNetWorthRUB)
				}
			}
		}
		if !foundRUBTotal {
			t.Fatal("missing RUB currency total in accounts analytics")
		}

		// E. Empty future period returns valid zero-valued JSON (no NaN/Inf/null)
		reqEmpty := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/summary?from=2028-01-01T00:00:00Z&to=2028-01-31T23:59:59Z", nil)
		reqEmpty.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recEmpty := httptest.NewRecorder()
		router.ServeHTTP(recEmpty, reqEmpty)
		if recEmpty.Code != http.StatusOK || !strings.Contains(recEmpty.Body.String(), `"currencies":[]`) {
			t.Fatalf("expected valid empty currencies array, got %d %s", recEmpty.Code, recEmpty.Body.String())
		}
	})

	// =========================================================================
	// 2. Transaction Detail: bt:<id>, raw bank_tx_id, raw split_entry_id, manual:<id>
	// =========================================================================
	t.Run("transaction_detail_resolves_all_id_forms_and_splits", func(t *testing.T) {
		for _, idStr := range []string{"bt:" + btSplitID.String(), btSplitID.String(), splitEntry1ID.String(), splitEntry2ID.String()} {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/transactions/"+idStr, nil)
			req.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /transactions/%s failed: %d %s", idStr, rec.Code, rec.Body.String())
			}
			var dto api.TransactionViewDTO
			if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
				t.Fatal(err)
			}
			if dto.ViewID != "bt:"+btSplitID.String() || !dto.IsSplit || len(dto.Entries) != 2 {
				t.Fatalf("unexpected split TransactionView for %s: %+v", idStr, dto)
			}
			if dto.Entries[0].AmountMinor+dto.Entries[1].AmountMinor != dto.AmountMinor {
				t.Fatalf("split sum mismatch: %d + %d != %d", dto.Entries[0].AmountMinor, dto.Entries[1].AmountMinor, dto.AmountMinor)
			}
			// Verify no sensitive internal DB columns leak
			for _, forbidden := range []string{"fingerprint_hash", "raw_payload_id", "external_auth_id", "card_mask", "encrypted_credentials"} {
				if strings.Contains(rec.Body.String(), forbidden) {
					t.Errorf("DTO leaked internal field %q", forbidden)
				}
			}
		}

		// Manual cash entry detail
		reqMan := httptest.NewRequest(http.MethodGet, "/api/v1/transactions/manual:"+manualEntryID.String(), nil)
		reqMan.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recMan := httptest.NewRecorder()
		router.ServeHTTP(recMan, reqMan)
		if recMan.Code != http.StatusOK {
			t.Fatalf("GET manual tx failed: %d %s", recMan.Code, recMan.Body.String())
		}
		var manDTO api.TransactionViewDTO
		_ = json.Unmarshal(recMan.Body.Bytes(), &manDTO)
		if manDTO.Source != "manual" || manDTO.AmountMinor != -10000 || len(manDTO.Entries) != 1 {
			t.Fatalf("unexpected manual DTO: %+v", manDTO)
		}
	})

	// =========================================================================
	// 3. Keyset Pagination, Search Escaping, Concurrent Insert Stability & Cross-Family Cursor Rejection
	// =========================================================================
	t.Run("transactions_pagination_concurrent_insert_and_cursor_security", func(t *testing.T) {
		// Literal LIKE escaping: search for "100%_" must match ONLY the row containing literal "100%_"
		reqSearch := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?search=100%25_", nil)
		reqSearch.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recSearch := httptest.NewRecorder()
		router.ServeHTTP(recSearch, reqSearch)
		if recSearch.Code != http.StatusOK {
			t.Fatalf("search failed: %d %s", recSearch.Code, recSearch.Body.String())
		}
		var sPage api.PageResponse[api.TransactionViewDTO]
		_ = json.Unmarshal(recSearch.Body.Bytes(), &sPage)
		if len(sPage.Items) != 1 || !strings.Contains(sPage.Items[0].Description, "100%_") {
			t.Fatalf("expected 1 literal search match, got %d", len(sPage.Items))
		}

		// Paginate page 1 with limit=3
		reqP1 := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?from="+fromStr+"&to="+toStr+"&limit=3", nil)
		reqP1.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recP1 := httptest.NewRecorder()
		router.ServeHTTP(recP1, reqP1)
		var p1 api.PageResponse[api.TransactionViewDTO]
		_ = json.Unmarshal(recP1.Body.Bytes(), &p1)
		if len(p1.Items) != 3 || !p1.HasMore || p1.NextCursor == nil {
			t.Fatalf("unexpected page 1: len=%d hasMore=%v", len(p1.Items), p1.HasMore)
		}

		// Cross-family cursor reuse: Family B trying Family A's cursor MUST get 400 INVALID_CURSOR
		reqCrossCur := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?from="+fromStr+"&to="+toStr+"&limit=3&cursor="+*p1.NextCursor, nil)
		reqCrossCur.Header.Set("Authorization", "Bearer "+ownerB.AccessToken)
		recCrossCur := httptest.NewRecorder()
		router.ServeHTTP(recCrossCur, reqCrossCur)
		assertRFC7807(t, recCrossCur, http.StatusBadRequest, httpx.CodeInvalidCursor)

		// Filter mismatch cursor reuse MUST get 400 INVALID_CURSOR
		reqDiffFilter := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?from="+fromStr+"&to="+toStr+"&status=posted&limit=3&cursor="+*p1.NextCursor, nil)
		reqDiffFilter.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recDiffFilter := httptest.NewRecorder()
		router.ServeHTTP(recDiffFilter, reqDiffFilter)
		assertRFC7807(t, recDiffFilter, http.StatusBadRequest, httpx.CodeInvalidCursor)

		// Insert a brand-new transaction AFTER page 1 (newer timestamp) -> keyset pagination MUST NOT duplicate any page 1 item!
		err := database.WithFamilyUserTx(ctx, pool, ownerA.Family.ID, ownerA.User.ID, func(tx pgx.Tx) error {
			newID := uuid.New()
			newTime := time.Date(2026, 3, 30, 12, 0, 0, 0, time.UTC)
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification, is_manual, user_comment, entry_time)
				VALUES ($1, $2, NULL, $3, -100, 'RUB', 'expense', TRUE, 'Concurrent insert', $4)
			`, newID, ownerA.Family.ID, accCheckRUB, newTime)
			return err
		})
		if err != nil {
			t.Fatalf("concurrent insert failed: %v", err)
		}

		seen := make(map[string]struct{})
		for _, item := range p1.Items {
			seen[item.ViewID] = struct{}{}
		}
		cursor := *p1.NextCursor
		for pageNum := 2; pageNum <= 15; pageNum++ {
			reqNext := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?from="+fromStr+"&to="+toStr+"&limit=3&cursor="+cursor, nil)
			reqNext.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
			recNext := httptest.NewRecorder()
			router.ServeHTTP(recNext, reqNext)
			if recNext.Code != http.StatusOK {
				t.Fatalf("page %d failed: %d %s", pageNum, recNext.Code, recNext.Body.String())
			}
			var pg api.PageResponse[api.TransactionViewDTO]
			_ = json.Unmarshal(recNext.Body.Bytes(), &pg)
			for _, item := range pg.Items {
				if _, dup := seen[item.ViewID]; dup {
					t.Fatalf("keyset pagination duplicated %s on page %d under concurrent insert", item.ViewID, pageNum)
				}
				seen[item.ViewID] = struct{}{}
			}
			if !pg.HasMore {
				break
			}
			cursor = *pg.NextCursor
		}
		// Should have traversed all active March transactions (13 bank+manual excluding archived & Feb) without duplicates
		if len(seen) < 10 {
			t.Fatalf("expected >= 10 unique March transactions across pages, got %d", len(seen))
		}
	})

	// =========================================================================
	// 4. Transfers Listing: Paired + One-Sided Unmatched + Zero Duplicates
	// =========================================================================
	t.Run("transfers_paired_and_unmatched_without_duplicates", func(t *testing.T) {
		// Paired only (default) -> exactly 2 matches (auto_confirmed + suggested), zero duplicate legs
		reqPaired := httptest.NewRequest(http.MethodGet, "/api/v1/transfers", nil)
		reqPaired.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recPaired := httptest.NewRecorder()
		router.ServeHTTP(recPaired, reqPaired)
		if recPaired.Code != http.StatusOK {
			t.Fatalf("GET /transfers failed: %d %s", recPaired.Code, recPaired.Body.String())
		}
		var paired api.PageResponse[api.TransferItemDTO]
		_ = json.Unmarshal(recPaired.Body.Bytes(), &paired)
		if len(paired.Items) != 2 {
			t.Fatalf("expected 2 paired transfers for Family A, got %d", len(paired.Items))
		}
		for _, tr := range paired.Items {
			if tr.IsOneSided || tr.SourceLeg == nil || tr.DestinationLeg == nil {
				t.Errorf("paired transfer missing legs: %+v", tr)
			}
			if tr.ID == tmBID {
				t.Fatal("tenant isolation breach: Family A saw Family B transfer!")
			}
		}

		// Unmatched one-sided only
		reqUnm := httptest.NewRequest(http.MethodGet, "/api/v1/transfers?status=unmatched", nil)
		reqUnm.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recUnm := httptest.NewRecorder()
		router.ServeHTTP(recUnm, reqUnm)
		var unm api.PageResponse[api.TransferItemDTO]
		_ = json.Unmarshal(recUnm.Body.Bytes(), &unm)
		if len(unm.Items) != 1 || !unm.Items[0].IsOneSided || unm.Items[0].SourceLeg == nil || unm.Items[0].DestinationLeg != nil || unm.Items[0].ID != btUnmatchedOutID {
			t.Fatalf("unexpected unmatched transfer response: %+v", unm.Items)
		}

		// Unified paired + unmatched with limit=2 keyset pagination
		reqAll1 := httptest.NewRequest(http.MethodGet, "/api/v1/transfers?include_unmatched=true&limit=2", nil)
		reqAll1.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recAll1 := httptest.NewRecorder()
		router.ServeHTTP(recAll1, reqAll1)
		var all1 api.PageResponse[api.TransferItemDTO]
		_ = json.Unmarshal(recAll1.Body.Bytes(), &all1)
		if len(all1.Items) != 2 || !all1.HasMore || all1.NextCursor == nil {
			t.Fatalf("expected page 1 of 3 total transfers, got %+v", all1)
		}
		reqAll2 := httptest.NewRequest(http.MethodGet, "/api/v1/transfers?include_unmatched=true&limit=2&cursor="+*all1.NextCursor, nil)
		reqAll2.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recAll2 := httptest.NewRecorder()
		router.ServeHTTP(recAll2, reqAll2)
		var all2 api.PageResponse[api.TransferItemDTO]
		_ = json.Unmarshal(recAll2.Body.Bytes(), &all2)
		if len(all2.Items) != 1 || all2.HasMore {
			t.Fatalf("expected final page with 1 transfer, got %+v", all2)
		}
	})

	// =========================================================================
	// 5. IDOR / BOLA, RBAC (Viewer Allowed, Unauth 401, Forged Family 403) & Concurrency
	// =========================================================================
	t.Run("idor_bola_rbac_and_concurrent_tenant_isolation", func(t *testing.T) {
		allStage42Endpoints := []string{
			"/api/v1/transactions",
			"/api/v1/transactions/bt:" + btSplitID.String(),
			"/api/v1/transfers",
			"/api/v1/analytics/summary?from=" + fromStr + "&to=" + toStr,
			"/api/v1/analytics/cashflow?from=" + fromStr + "&to=" + toStr,
			"/api/v1/analytics/categories?from=" + fromStr + "&to=" + toStr,
			"/api/v1/analytics/accounts?from=" + fromStr + "&to=" + toStr,
		}

		for _, ep := range allStage42Endpoints {
			// Unauthenticated -> 401
			recUnauth := httptest.NewRecorder()
			router.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, ep, nil))
			assertRFC7807(t, recUnauth, http.StatusUnauthorized, httpx.CodeUnauthorized)

			// Forged cross-family X-Family-ID -> 403
			reqForge := httptest.NewRequest(http.MethodGet, ep, nil)
			reqForge.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
			reqForge.Header.Set("X-Family-ID", ownerB.Family.ID.String())
			recForge := httptest.NewRecorder()
			router.ServeHTTP(recForge, reqForge)
			assertRFC7807(t, recForge, http.StatusForbidden, httpx.CodeForbidden)

			// Viewer in Family A -> 200 OK
			reqView := httptest.NewRequest(http.MethodGet, ep, nil)
			reqView.Header.Set("Authorization", "Bearer "+viewerA.AccessToken)
			reqView.Header.Set("X-Family-ID", ownerA.Family.ID.String())
			recView := httptest.NewRecorder()
			router.ServeHTTP(recView, reqView)
			if recView.Code != http.StatusOK {
				t.Errorf("viewer GET %s expected 200, got %d: %s", ep, recView.Code, recView.Body.String())
			}
		}

		// Family A accessing Family B's transaction detail -> 404 NOT_FOUND
		for _, foreignID := range []string{"bt:" + btBID.String(), btBID.String()} {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/transactions/"+foreignID, nil)
			req.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			assertRFC7807(t, rec, http.StatusNotFound, httpx.CodeNotFound)
		}

		// Family A filtering by Family B's account_id / category_id -> 0 items, zero leakage
		for _, url := range []string{
			"/api/v1/transactions?account_id=" + accB.String(),
			"/api/v1/transactions?category_id=" + catB.String(),
			"/api/v1/transfers?account_id=" + accB.String(),
		} {
			req := httptest.NewRequest(http.MethodGet, url, nil)
			req.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items":[]`) {
				t.Errorf("cross-family filter %s leaked data or failed: %d %s", url, rec.Code, rec.Body.String())
			}
		}

		// Family A analytics filtered by Family B's account_id -> empty currencies / accounts
		reqAnalCross := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/summary?from="+fromStr+"&to="+toStr+"&account_id="+accB.String(), nil)
		reqAnalCross.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
		recAnalCross := httptest.NewRecorder()
		router.ServeHTTP(recAnalCross, reqAnalCross)
		if recAnalCross.Code != http.StatusOK || !strings.Contains(recAnalCross.Body.String(), `"currencies":[]`) {
			t.Fatalf("cross-family analytics account_id leaked data: %d %s", recAnalCross.Code, recAnalCross.Body.String())
		}

		// Concurrent barrier-synchronized multi-tenant analytics & transactions stress under -race
		const workers = 16
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				if idx%2 == 0 {
					req := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/summary?from="+fromStr+"&to="+toStr+"&currency=RUB", nil)
					req.Header.Set("Authorization", "Bearer "+ownerA.AccessToken)
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "777777") {
						errCh <- fmt.Errorf("ownerA leaked or failed: %d %s", rec.Code, rec.Body.String())
					}
				} else {
					req := httptest.NewRequest(http.MethodGet, "/api/v1/transactions?from="+fromStr+"&to="+toStr, nil)
					req.Header.Set("Authorization", "Bearer "+ownerB.AccessToken)
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "SuperStore") {
						errCh <- fmt.Errorf("ownerB leaked or failed: %d %s", rec.Code, rec.Body.String())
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
	// 6. Audit Regression (FINDING-4.2-002): Exact `from` boundary timestamp is NOT double-counted in comparison
	// =========================================================================
	t.Run("comparison_boundary_microsecond_no_double_count", func(t *testing.T) {
		boundFam := registerUserViaHTTP(t, router, "s42-boundary")
		exactFrom := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		exactTo := time.Date(2026, 4, 30, 23, 59, 59, 0, time.UTC)

		err := database.WithFamilyUserTx(ctx, pool, boundFam.Family.ID, boundFam.User.ID, func(tx pgx.Tx) error {
			var accID uuid.UUID
			if err := tx.QueryRow(ctx, `
				INSERT INTO public.accounts (family_id, owner_user_id, name, type, currency)
				VALUES ($1, $2, 'Boundary RUB', 'checking', 'RUB') RETURNING id
			`, boundFam.Family.ID, boundFam.User.ID).Scan(&accID); err != nil {
				return err
			}
			// Manual entry landing EXACTLY on `from` (2026-04-01T00:00:00Z)
			_, err := tx.Exec(ctx, `
				INSERT INTO public.accounting_entries (family_id, bank_transaction_id, account_id, amount_minor, currency, classification, is_manual, entry_time)
				VALUES ($1, NULL, $2, -12345, 'RUB', 'expense', TRUE, $3)
			`, boundFam.Family.ID, accID, exactFrom)
			return err
		})
		if err != nil {
			t.Fatalf("seed boundary family failed: %v", err)
		}

		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/analytics/summary?from=%s&to=%s&compare_previous=true",
			exactFrom.Format(time.RFC3339), exactTo.Format(time.RFC3339)), nil)
		req.Header.Set("Authorization", "Bearer "+boundFam.AccessToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("boundary summary failed: %d %s", rec.Code, rec.Body.String())
		}
		var resp api.AnalyticsSummaryResponseDTO
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if len(resp.Currencies) != 1 {
			t.Fatalf("expected 1 currency, got %d", len(resp.Currencies))
		}
		c := resp.Currencies[0]
		if c.TotalExpenseMinor != -12345 {
			t.Fatalf("expected current period expense -12345, got %d", c.TotalExpenseMinor)
		}
		if c.Comparison == nil || c.Comparison.TotalExpenseMinor != 0 {
			t.Fatalf("boundary transaction at exact `from` leaked into previous period comparison: %+v", c.Comparison)
		}
	})
}
