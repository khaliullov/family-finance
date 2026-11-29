package categorizer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/database"
)

func TestStage31_AuditRegressions_RuleValidationAndNormalization(t *testing.T) {
	famID, usrID, catID := uuid.New(), uuid.New(), uuid.New()

	// FINDING-3.1-010: Strict 4-digit ISO 18245 MCC validation
	for _, badMCC := range []string{"0", "0000", "54", "541", "+5411", "-5411", "00005411", "541a", " 541 "} {
		err := ValidateRule(Rule{
			FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID,
			RuleType: RuleTypeMCCCode, MatchValue: badMCC,
		})
		if err == nil {
			t.Fatalf("expected ValidateRule to reject malformed MCC %q", badMCC)
		}
	}
	for _, goodMCC := range []string{"0742", "5411", "5812", "9999"} {
		if err := ValidateRule(Rule{
			FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID,
			RuleType: RuleTypeMCCCode, MatchValue: goodMCC,
		}); err != nil {
			t.Fatalf("expected valid 4-digit MCC %q to pass, got %v", goodMCC, err)
		}
	}

	// FINDING-3.1-010: Reject empty-string-matching broad regexes
	for _, broadRe := range []string{".*", "a*", "^$", "(|foo)", "x?"} {
		err := ValidateRule(Rule{
			FamilyID: famID, CreatedByUserID: usrID, CategoryID: catID,
			RuleType: RuleTypeDescriptionRegex, MatchValue: broadRe,
		})
		if err == nil {
			t.Fatalf("expected ValidateRule to reject empty-string-matching regex %q", broadRe)
		}
	}

	// Cyrillic ё/е normalization consistency between rule creation and transaction evaluation
	if NormalizeForMatching("Пятёрочка #42") != NormalizeForMatching("ПЯТЕРОЧКА 42") {
		t.Fatalf("expected Cyrillic ё/е normalization parity: %q vs %q",
			NormalizeForMatching("Пятёрочка #42"), NormalizeForMatching("ПЯТЕРОЧКА 42"))
	}
}

func TestStage31_AuditRegressions_PG16_UserRuleOwnership_WorkerForgery_And_Concurrency(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openCatPools(t)
	appSvc := NewService(appPool)
	workerSvc := NewService(workerPool)

	famA := setupCatTenant(t, appPool, "s31A")
	famB := setupCatTenant(t, appPool, "s31B")

	// Add Partner B to famA
	partnerB := uuid.New()
	err := database.WithFamilyUserTx(ctx, appPool, famA.famID, famA.userID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name) VALUES ($1, $2, 'hash', 'PartnerB')`,
			partnerB, fmt.Sprintf("s31_pb_%s@test.local", partnerB.String()[:8])); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO public.family_members (family_id, user_id, role) VALUES ($1, $2, 'partner')`, famA.famID, partnerB)
		return err
	})
	if err != nil {
		t.Fatalf("seed Partner B failed: %v", err)
	}

	// FINDING-3.1-009: User-scoped rule ownership check
	grocID := famA.cats["Groceries"]
	diningID := famA.cats["Dining Out"]
	userRule, _, err := appSvc.CreateRule(ctx, famA.famID, famA.userID, CreateRuleRequest{
		CategoryID: grocID, Priority: 10, Scope: RuleScopeUser,
		RuleType: RuleTypeMerchantNameContains, MatchValue: "Пятерочка",
	})
	if err != nil {
		t.Fatalf("CreateRule user-scoped failed: %v", err)
	}

	// Partner B MUST NOT update or delete Partner A's personal rule
	if _, _, err := appSvc.UpdateRule(ctx, famA.famID, partnerB, userRule.ID, UpdateRuleRequest{
		CategoryID: diningID, Priority: 10, Scope: RuleScopeUser,
		RuleType: RuleTypeMerchantNameContains, MatchValue: "hijacked", IsActive: true,
	}); !errors.Is(err, ErrRuleForbidden) {
		t.Fatalf("expected ErrRuleForbidden when Partner B updates Partner A's user rule, got %v", err)
	}
	if err := appSvc.DeleteRule(ctx, famA.famID, partnerB, userRule.ID); !errors.Is(err, ErrRuleForbidden) {
		t.Fatalf("expected ErrRuleForbidden when Partner B deletes Partner A's user rule, got %v", err)
	}

	// Cross-family account_id in CreateRule MUST fail with ErrAccountNotFound
	if _, _, err := appSvc.CreateRule(ctx, famA.famID, famA.userID, CreateRuleRequest{
		CategoryID: grocID, AccountID: &famB.accID, Priority: 20, Scope: RuleScopeFamily,
		RuleType: RuleTypeMerchantNameContains, MatchValue: "test",
	}); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound for cross-family account_id, got %v", err)
	}

	// FINDING-3.1-001: Worker MUST NOT forge manual category_source directly in SQL
	ext := "s31_ext_" + uuid.NewString()[:8]
	_, entryID := seedBankTxAndEntry(t, appPool, famA, -42000, "RUB", "purchase", "Пятёрочка #1", "Оплата Пятёрочка", intPtr(5411), &ext, nil)
	err = database.WithFamilyTx(ctx, workerPool, famA.famID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.accounting_entries SET category_id = $1, category_source = 'manual' WHERE id = $2`, diningID, entryID)
		return err
	})
	if err == nil {
		t.Fatalf("FINDING-3.1-001 regression: worker was allowed to forge category_source='manual'")
	}

	// Concurrent SetManualCategory vs worker CategorizeFamilyEntries + UpdateRule(ApplyRetroactively: true)
	eduID := famA.cats["Education"]
	const workers = 6
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup

	// Goroutine 0 sets manual category; others run worker categorization and rule updates concurrently
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		errCh <- appSvc.SetManualCategory(ctx, famA.famID, famA.userID, entryID, eduID, "Manual user choice")
	}()
	for i := 1; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if idx%2 == 0 {
				_, _, err := appSvc.UpdateRule(ctx, famA.famID, famA.userID, userRule.ID, UpdateRuleRequest{
					CategoryID: grocID, Priority: 10 + idx, Scope: RuleScopeUser,
					RuleType: RuleTypeMerchantNameContains, MatchValue: "Пятерочка",
					IsActive: true, ApplyRetroactively: true,
				})
				errCh <- err
			} else {
				_, err := workerSvc.CategorizeFamilyEntries(ctx, famA.famID, CategorizeOptions{ReprocessAuto: true})
				errCh <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent SetManualCategory/UpdateRule/Categorize failed: %v", err)
		}
	}

	// After race settles, manual category MUST be preserved (never overwritten by worker or retroactive rule!)
	var finalCat uuid.UUID
	var finalSrc string
	if err := database.WithFamilyTx(ctx, appPool, famA.famID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT category_id, category_source FROM public.accounting_entries WHERE id = $1`, entryID).
			Scan(&finalCat, &finalSrc)
	}); err != nil {
		t.Fatalf("query final entry state failed: %v", err)
	}
	if finalCat != eduID || finalSrc != "manual" {
		t.Fatalf("manual category lost under concurrency! got cat=%s src=%q want cat=%s src='manual'", finalCat, finalSrc, eduID)
	}
}

// TestStage32_DeleteRuleVsCategorize_NoFKRace verifies FINDING-3.2-003:
// concurrent DeleteRule and worker CategorizeFamilyEntries serialize cleanly via
// canonical account-first locking with zero SQLSTATE 23503 FK errors and zero deadlocks.
func TestStage32_DeleteRuleVsCategorize_NoFKRace(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openCatPools(t)
	appSvc := NewService(appPool)
	workerSvc := NewService(workerPool)

	fam := setupCatTenant(t, appPool, "s32del")
	for round := 0; round < 10; round++ {
		_, ent := seedBankTxAndEntry(t, appPool, fam, -10000-int64(round), "RUB", "purchase",
			fmt.Sprintf("DelRaceShop_%d", round), "DelRaceShop", nil, nil, nil)
		rule, _, err := appSvc.CreateRule(ctx, fam.famID, fam.userID, CreateRuleRequest{
			CategoryID: fam.cats["Groceries"], Priority: 10, Scope: RuleScopeFamily,
			RuleType: RuleTypeMerchantNameContains, MatchValue: fmt.Sprintf("delraceshop_%d", round),
		})
		if err != nil {
			t.Fatalf("round %d CreateRule: %v", round, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, 3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			errCh <- appSvc.DeleteRule(ctx, fam.famID, fam.userID, rule.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, err := workerSvc.CategorizeFamilyEntries(ctx, fam.famID, CategorizeOptions{ReprocessAuto: true})
			errCh <- err
		}()
		go func() {
			defer wg.Done()
			<-start
			errCh <- appSvc.SetManualCategory(ctx, fam.famID, fam.userID, ent, fam.cats["Education"], "manual wins")
		}()
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("round %d DeleteRule vs Categorize race failed: %v", round, err)
			}
		}
		var gotCat uuid.UUID
		var gotSrc string
		if err := database.WithFamilyTx(ctx, appPool, fam.famID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT category_id, category_source FROM public.accounting_entries WHERE id = $1`, ent).
				Scan(&gotCat, &gotSrc)
		}); err != nil {
			t.Fatalf("round %d inspect entry: %v", round, err)
		}
		if gotCat != fam.cats["Education"] || gotSrc != "manual" {
			t.Fatalf("round %d manual category lost: cat=%s src=%q", round, gotCat, gotSrc)
		}
	}
}
