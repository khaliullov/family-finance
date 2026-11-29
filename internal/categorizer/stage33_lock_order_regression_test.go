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

// TestStage33_UpdateRuleNonRetroactiveVsDeleteRule_ZeroDeadlocks verifies FINDING-3.3-002:
// UpdateRule (even with ApplyRetroactively=false and AccountID FK mutation), DeleteRule,
// CreateRule, and reversed multi-account CategorizeFamilyEntries all acquire canonical
// account-first locks, yielding zero PostgreSQL 16 AB-BA deadlocks (SQLSTATE 40P01).
func TestStage33_UpdateRuleNonRetroactiveVsDeleteRule_ZeroDeadlocks(t *testing.T) {
	ctx := context.Background()
	appPool, workerPool := openCatPools(t)
	appSvc := NewService(appPool)
	workerSvc := NewService(workerPool)
	fam := setupCatTenant(t, appPool, "s33lock")

	acc2 := uuid.New()
	if err := database.WithFamilyUserTx(ctx, appPool, fam.famID, fam.userID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency) VALUES ($1, $2, $3, 'Acc2', 'checking', 'RUB')`, acc2, fam.famID, fam.userID)
		return err
	}); err != nil {
		t.Fatalf("seed acc2: %v", err)
	}

	for round := 0; round < 30; round++ {
		rule, _, err := appSvc.CreateRule(ctx, fam.famID, fam.userID, CreateRuleRequest{
			CategoryID: fam.cats["Groceries"], Priority: 10, Scope: RuleScopeFamily,
			RuleType: RuleTypeMerchantNameContains, MatchValue: fmt.Sprintf("lock_%d", round),
		})
		if err != nil {
			t.Fatalf("round %d CreateRule: %v", round, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, 4)
		wg.Add(4)
		go func() {
			defer wg.Done()
			<-start
			errCh <- appSvc.DeleteRule(ctx, fam.famID, fam.userID, rule.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			errCh <- appSvc.DeleteRule(ctx, fam.famID, fam.userID, rule.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _, err := appSvc.UpdateRule(ctx, fam.famID, fam.userID, rule.ID, UpdateRuleRequest{
				CategoryID:         fam.cats["Dining Out"],
				AccountID:          &fam.accID,
				Priority:           15,
				Scope:              RuleScopeFamily,
				Direction:          RuleDirectionDebit,
				RuleType:           RuleTypeMerchantNameContains,
				MatchValue:         fmt.Sprintf("lock_%d", round),
				IsActive:           true,
				ApplyRetroactively: false,
			})
			errCh <- err
		}()
		go func() {
			defer wg.Done()
			<-start
			_, err := workerSvc.CategorizeFamilyEntries(ctx, fam.famID, CategorizeOptions{
				AccountIDs: []uuid.UUID{acc2, fam.accID},
			})
			errCh <- err
		}()
		close(start)
		wg.Wait()
		close(errCh)
		for e := range errCh {
			if e != nil && !errors.Is(e, ErrRuleNotFound) {
				t.Fatalf("round %d concurrent rule mutation error (possible deadlock/race): %v", round, e)
			}
		}
	}
}
