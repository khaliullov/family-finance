package categorizer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/database"
)

// Service orchestrates persistent categorization rules, explicit manual category updates,
// and concurrency-safe batch categorization under PostgreSQL 16 tenant RLS.
type Service struct {
	pool *pgxpool.Pool
}

// NewService constructs a Categorizer Service using dependency injection.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

const (
	// MinRulePriority is the inclusive lower bound for categorization rule priority.
	MinRulePriority = 1
	// MaxRulePriority is the inclusive upper bound for categorization rule priority.
	MaxRulePriority = 10000
	// MaxRuleMatchValueRunes matches public.categorization_rules.match_value VARCHAR(255).
	MaxRuleMatchValueRunes = 255
)

func buildNewRule(familyID, userID uuid.UUID, req CreateRuleRequest) (Rule, error) {
	priority := req.Priority
	if priority == 0 {
		priority = 100
	}
	if priority < MinRulePriority || priority > MaxRulePriority {
		return Rule{}, fmt.Errorf("%w: priority must be between %d and %d", ErrInvalidRule, MinRulePriority, MaxRulePriority)
	}
	scope := req.Scope
	if scope == "" {
		scope = RuleScopeFamily
	}
	dir := req.Direction
	if dir == "" {
		dir = RuleDirectionAny
	}
	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}

	var curPtr *string
	if req.Currency != nil && strings.TrimSpace(*req.Currency) != "" {
		up := strings.ToUpper(strings.TrimSpace(*req.Currency))
		curPtr = &up
	}

	mv := strings.TrimSpace(req.MatchValue)
	if len([]rune(mv)) > MaxRuleMatchValueRunes {
		return Rule{}, fmt.Errorf("%w: match_value exceeds maximum length of %d characters", ErrInvalidRule, MaxRuleMatchValueRunes)
	}

	rule := Rule{
		ID:              uuid.New(),
		FamilyID:        familyID,
		CreatedByUserID: userID,
		CategoryID:      req.CategoryID,
		Priority:        priority,
		Scope:           scope,
		AccountID:       req.AccountID,
		Direction:       dir,
		RuleType:        req.RuleType,
		MatchValue:      mv,
		MinAmountMinor:  req.MinAmountMinor,
		MaxAmountMinor:  req.MaxAmountMinor,
		Currency:        curPtr,
		IsActive:        isActive,
	}

	if err := ValidateRule(rule); err != nil {
		return Rule{}, err
	}
	return rule, nil
}

// CreateRule persists a validated categorization rule and records an append-only audit log.
// When req.ApplyRetroactively is true, eligible non-manual accounting entries are categorized
// atomically in the same tenant transaction.
func (s *Service) CreateRule(
	ctx context.Context,
	familyID, userID uuid.UUID,
	req CreateRuleRequest,
) (*Rule, *CategorizeStats, error) {
	if s.pool == nil {
		return nil, nil, errors.New("categorizer service pool is nil")
	}

	rule, err := buildNewRule(familyID, userID, req)
	if err != nil {
		return nil, nil, err
	}

	var stats *CategorizeStats
	err = database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		var err error
		stats, err = s.createRuleWithPreparedTx(ctx, tx, familyID, userID, &rule, req.ApplyRetroactively)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return &rule, stats, nil
}

// CreateRuleTx persists a validated categorization rule inside a caller-owned tenant transaction.
// It never begins, commits, or rolls back tx, preserving canonical account-first lock ordering.
func (s *Service) CreateRuleTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, userID uuid.UUID,
	req CreateRuleRequest,
) (*Rule, *CategorizeStats, error) {
	if tx == nil {
		return nil, nil, errors.New("categorizer transaction is nil")
	}
	rule, err := buildNewRule(familyID, userID, req)
	if err != nil {
		return nil, nil, err
	}
	stats, err := s.createRuleWithPreparedTx(ctx, tx, familyID, userID, &rule, req.ApplyRetroactively)
	if err != nil {
		return nil, nil, err
	}
	return &rule, stats, nil
}

func (s *Service) createRuleWithPreparedTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, userID uuid.UUID,
	rule *Rule,
	applyRetroactively bool,
) (*CategorizeStats, error) {
	// Verify target category belongs to this family
	var catExists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM public.categories WHERE family_id = $1 AND id = $2)
	`, familyID, rule.CategoryID).Scan(&catExists); err != nil {
		return nil, fmt.Errorf("verify category: %w", err)
	}
	if !catExists {
		return nil, ErrCategoryNotFound
	}

	// Verify optional account_id belongs to this family
	if rule.AccountID != nil {
		var accExists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM public.accounts WHERE family_id = $1 AND id = $2)
		`, familyID, *rule.AccountID).Scan(&accExists); err != nil {
			return nil, fmt.Errorf("verify account: %w", err)
		}
		if !accExists {
			return nil, ErrAccountNotFound
		}
	}

	// Canonical account-first lock ordering (FINDING-3.3-002):
	// Always lock family accounts BEFORE mutating categorization_rules so
	// FK FOR KEY SHARE checks on accounts can never invert with DeleteRule/CategorizeFamilyEntries.
	if err := lockAccountsForCategorization(ctx, tx, familyID, nil); err != nil {
		return nil, err
	}

	err := tx.QueryRow(ctx, `
		INSERT INTO public.categorization_rules (
			id, family_id, created_by_user_id, category_id,
			priority, scope, account_id, direction,
			rule_type, match_value, min_amount_minor, max_amount_minor, currency, is_active
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8,
			$9, $10, $11, $12, $13, $14
		)
		RETURNING created_at, updated_at
	`,
		rule.ID, rule.FamilyID, rule.CreatedByUserID, rule.CategoryID,
		rule.Priority, string(rule.Scope), rule.AccountID, string(rule.Direction),
		string(rule.RuleType), rule.MatchValue, rule.MinAmountMinor, rule.MaxAmountMinor, rule.Currency, rule.IsActive,
	).Scan(&rule.CreatedAt, &rule.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("insert categorization rule: %w", err)
	}

	auditPayload, _ := json.Marshal(map[string]any{
		"category_id":         rule.CategoryID.String(),
		"priority":            rule.Priority,
		"scope":               string(rule.Scope),
		"direction":           string(rule.Direction),
		"rule_type":           string(rule.RuleType),
		"match_value":         rule.MatchValue,
		"is_active":           rule.IsActive,
		"apply_retroactively": applyRetroactively,
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, new_values)
		VALUES ($1, $2, 'categorization_rules', $3, 'create_rule', $4)
	`, familyID, userID, rule.ID, auditPayload); err != nil {
		return nil, fmt.Errorf("insert rule audit log: %w", err)
	}

	var stats *CategorizeStats
	if applyRetroactively {
		st, err := s.categorizeTx(ctx, tx, familyID, CategorizeOptions{
			ReprocessAuto: true,
			SkipCancelled: true,
		})
		if err != nil {
			return nil, err
		}
		stats = st
	}
	return stats, nil
}

func buildUpdatedRule(familyID, userID, ruleID uuid.UUID, req UpdateRuleRequest) (Rule, error) {
	priority := req.Priority
	if priority == 0 {
		priority = 100
	}
	if priority < MinRulePriority || priority > MaxRulePriority {
		return Rule{}, fmt.Errorf("%w: priority must be between %d and %d", ErrInvalidRule, MinRulePriority, MaxRulePriority)
	}
	scope := req.Scope
	if scope == "" {
		scope = RuleScopeFamily
	}
	dir := req.Direction
	if dir == "" {
		dir = RuleDirectionAny
	}
	var curPtr *string
	if req.Currency != nil && strings.TrimSpace(*req.Currency) != "" {
		up := strings.ToUpper(strings.TrimSpace(*req.Currency))
		curPtr = &up
	}

	mv := strings.TrimSpace(req.MatchValue)
	if len([]rune(mv)) > MaxRuleMatchValueRunes {
		return Rule{}, fmt.Errorf("%w: match_value exceeds maximum length of %d characters", ErrInvalidRule, MaxRuleMatchValueRunes)
	}

	candidate := Rule{
		ID:              ruleID,
		FamilyID:        familyID,
		CreatedByUserID: userID,
		CategoryID:      req.CategoryID,
		Priority:        priority,
		Scope:           scope,
		AccountID:       req.AccountID,
		Direction:       dir,
		RuleType:        req.RuleType,
		MatchValue:      mv,
		MinAmountMinor:  req.MinAmountMinor,
		MaxAmountMinor:  req.MaxAmountMinor,
		Currency:        curPtr,
		IsActive:        req.IsActive,
	}
	if err := ValidateRule(candidate); err != nil {
		return Rule{}, err
	}
	return candidate, nil
}

// UpdateRule modifies an existing categorization rule and optionally reprocesses non-manual entries.
func (s *Service) UpdateRule(
	ctx context.Context,
	familyID, userID, ruleID uuid.UUID,
	req UpdateRuleRequest,
) (*Rule, *CategorizeStats, error) {
	if s.pool == nil {
		return nil, nil, errors.New("categorizer service pool is nil")
	}

	candidate, err := buildUpdatedRule(familyID, userID, ruleID, req)
	if err != nil {
		return nil, nil, err
	}

	var updated *Rule
	var stats *CategorizeStats
	err = database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		var err error
		updated, stats, err = s.updateRuleWithPreparedTx(ctx, tx, familyID, userID, ruleID, candidate, req.ApplyRetroactively)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return updated, stats, nil
}

// UpdateRuleTx modifies an existing categorization rule inside a caller-owned tenant transaction.
func (s *Service) UpdateRuleTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, userID, ruleID uuid.UUID,
	req UpdateRuleRequest,
) (*Rule, *CategorizeStats, error) {
	if tx == nil {
		return nil, nil, errors.New("categorizer transaction is nil")
	}
	candidate, err := buildUpdatedRule(familyID, userID, ruleID, req)
	if err != nil {
		return nil, nil, err
	}
	return s.updateRuleWithPreparedTx(ctx, tx, familyID, userID, ruleID, candidate, req.ApplyRetroactively)
}

func (s *Service) updateRuleWithPreparedTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, userID, ruleID uuid.UUID,
	candidate Rule,
	applyRetroactively bool,
) (*Rule, *CategorizeStats, error) {
	var catExists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM public.categories WHERE family_id = $1 AND id = $2)
	`, familyID, candidate.CategoryID).Scan(&catExists); err != nil {
		return nil, nil, fmt.Errorf("verify category: %w", err)
	}
	if !catExists {
		return nil, nil, ErrCategoryNotFound
	}

	// Verify optional account_id belongs to this family
	if candidate.AccountID != nil {
		var accExists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM public.accounts WHERE family_id = $1 AND id = $2)
		`, familyID, *candidate.AccountID).Scan(&accExists); err != nil {
			return nil, nil, fmt.Errorf("verify account: %w", err)
		}
		if !accExists {
			return nil, nil, ErrAccountNotFound
		}
	}

	// Canonical account-first lock ordering (FINDING-3.3-002):
	// Always acquire account locks BEFORE locking categorization_rules FOR UPDATE so
	// UpdateRule (even when ApplyRetroactively=false with account_id FK check) can never
	// form an AB-BA deadlock (SQLSTATE 40P01) with DeleteRule or CategorizeFamilyEntries.
	if err := lockAccountsForCategorization(ctx, tx, familyID, nil); err != nil {
		return nil, nil, err
	}

	var oldCategoryID uuid.UUID
	var oldPriority int
	var oldMatchValue string
	var oldScope string
	var oldActive bool
	err := tx.QueryRow(ctx, `
		SELECT created_by_user_id, category_id, priority, scope, match_value, is_active, created_at
		FROM public.categorization_rules
		WHERE family_id = $1 AND id = $2
		FOR UPDATE
	`, familyID, ruleID).Scan(
		&candidate.CreatedByUserID, &oldCategoryID, &oldPriority, &oldScope, &oldMatchValue, &oldActive, &candidate.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrRuleNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock categorization rule: %w", err)
	}
	// Enforce personal user-scoped rule ownership: another family member cannot hijack or alter it.
	if oldScope == string(RuleScopeUser) && candidate.CreatedByUserID != userID {
		return nil, nil, ErrRuleForbidden
	}

	err = tx.QueryRow(ctx, `
		UPDATE public.categorization_rules
		SET category_id = $3,
		    priority = $4,
		    scope = $5,
		    account_id = $6,
		    direction = $7,
		    rule_type = $8,
		    match_value = $9,
		    min_amount_minor = $10,
		    max_amount_minor = $11,
		    currency = $12,
		    is_active = $13,
		    updated_at = NOW()
		WHERE family_id = $1 AND id = $2
		RETURNING updated_at
	`,
		familyID, ruleID, candidate.CategoryID,
		candidate.Priority, string(candidate.Scope), candidate.AccountID, string(candidate.Direction),
		string(candidate.RuleType), candidate.MatchValue, candidate.MinAmountMinor, candidate.MaxAmountMinor,
		candidate.Currency, candidate.IsActive,
	).Scan(&candidate.UpdatedAt)
	if err != nil {
		return nil, nil, fmt.Errorf("update categorization rule: %w", err)
	}
	updated := candidate

	oldAudit, _ := json.Marshal(map[string]any{
		"category_id": oldCategoryID.String(),
		"priority":    oldPriority,
		"match_value": oldMatchValue,
		"is_active":   oldActive,
	})
	newAudit, _ := json.Marshal(map[string]any{
		"category_id":         updated.CategoryID.String(),
		"priority":            updated.Priority,
		"scope":               string(updated.Scope),
		"direction":           string(updated.Direction),
		"rule_type":           string(updated.RuleType),
		"match_value":         updated.MatchValue,
		"is_active":           updated.IsActive,
		"apply_retroactively": applyRetroactively,
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
		VALUES ($1, $2, 'categorization_rules', $3, 'update_rule', $4, $5)
	`, familyID, userID, ruleID, oldAudit, newAudit); err != nil {
		return nil, nil, fmt.Errorf("insert update rule audit log: %w", err)
	}

	var stats *CategorizeStats
	if applyRetroactively {
		st, err := s.categorizeTx(ctx, tx, familyID, CategorizeOptions{
			ReprocessAuto: true,
			SkipCancelled: true,
		})
		if err != nil {
			return nil, nil, err
		}
		stats = st
	}
	return &updated, stats, nil
}

// DeleteRule deletes a categorization rule within the family tenant and records an audit log.
func (s *Service) DeleteRule(ctx context.Context, familyID, userID, ruleID uuid.UUID) error {
	if s.pool == nil {
		return errors.New("categorizer service pool is nil")
	}

	return database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		return s.DeleteRuleTx(ctx, tx, familyID, userID, ruleID)
	})
}

// DeleteRuleTx deletes a categorization rule inside a caller-owned tenant transaction.
func (s *Service) DeleteRuleTx(ctx context.Context, tx pgx.Tx, familyID, userID, ruleID uuid.UUID) error {
	if tx == nil {
		return errors.New("categorizer transaction is nil")
	}
	// Canonical account-first lock ordering (FINDING-3.2-003):
	// Prevents SQLSTATE 23503 FK race if CategorizeFamilyEntries is concurrently
	// categorizing entries with this rule ID in the same family.
	if err := lockAccountsForCategorization(ctx, tx, familyID, nil); err != nil {
		return err
	}

	var creatorID uuid.UUID
	var ruleScope string
	err := tx.QueryRow(ctx, `
		SELECT created_by_user_id, scope
		FROM public.categorization_rules
		WHERE family_id = $1 AND id = $2
		FOR UPDATE
	`, familyID, ruleID).Scan(&creatorID, &ruleScope)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRuleNotFound
	}
	if err != nil {
		return fmt.Errorf("lock categorization rule for delete: %w", err)
	}
	if ruleScope == string(RuleScopeUser) && creatorID != userID {
		return ErrRuleForbidden
	}

	cmdTag, err := tx.Exec(ctx, `
		DELETE FROM public.categorization_rules
		WHERE family_id = $1 AND id = $2
	`, familyID, ruleID)
	if err != nil {
		return fmt.Errorf("delete categorization rule: %w", err)
	}
	if cmdTag.RowsAffected() == 0 {
		return ErrRuleNotFound
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action)
		VALUES ($1, $2, 'categorization_rules', $3, 'delete_rule')
	`, familyID, userID, ruleID); err != nil {
		return fmt.Errorf("insert delete rule audit log: %w", err)
	}
	return nil
}

// ListRules returns all categorization rules for the family ordered deterministically.
func (s *Service) ListRules(ctx context.Context, familyID uuid.UUID) ([]Rule, error) {
	if s.pool == nil {
		return nil, errors.New("categorizer service pool is nil")
	}

	var rules []Rule
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		var err error
		rules, err = loadFamilyRules(ctx, tx, familyID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rules, nil
}

// SetManualCategory explicitly sets or corrects an accounting entry's category on behalf of a user.
// Marks category_source = 'manual' so future automated categorization and worker runs preserve it.
func (s *Service) SetManualCategory(
	ctx context.Context,
	familyID, userID, entryID, categoryID uuid.UUID,
	reason string,
) error {
	if s.pool == nil {
		return errors.New("categorizer service pool is nil")
	}

	return database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		return s.SetManualCategoryTx(ctx, tx, familyID, userID, entryID, categoryID, reason)
	})
}

// SetManualCategoryTx explicitly sets an accounting entry's manual category inside a caller-owned transaction.
func (s *Service) SetManualCategoryTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, userID, entryID, categoryID uuid.UUID,
	reason string,
) error {
	if tx == nil {
		return errors.New("categorizer transaction is nil")
	}

	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" {
		trimmedReason = "manual user category assignment"
	}

	var catExists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM public.categories WHERE family_id = $1 AND id = $2)
	`, familyID, categoryID).Scan(&catExists); err != nil {
		return fmt.Errorf("verify category: %w", err)
	}
	if !catExists {
		return ErrCategoryNotFound
	}

	// Canonical account-first lock ordering
	var accountID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT account_id FROM public.accounting_entries WHERE family_id = $1 AND id = $2
	`, familyID, entryID).Scan(&accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEntryNotFound
	}
	if err != nil {
		return fmt.Errorf("lookup entry account: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		SELECT id FROM public.accounts WHERE family_id = $1 AND id = $2 FOR UPDATE
	`, familyID, accountID); err != nil {
		return fmt.Errorf("lock account: %w", err)
	}

	var oldCategoryID *uuid.UUID
	var oldSource string
	err = tx.QueryRow(ctx, `
		SELECT category_id, category_source
		FROM public.accounting_entries
		WHERE family_id = $1 AND id = $2
		FOR UPDATE
	`, familyID, entryID).Scan(&oldCategoryID, &oldSource)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEntryNotFound
	}
	if err != nil {
		return fmt.Errorf("lock accounting entry: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE public.accounting_entries
		SET category_id = $3,
		    category_source = 'manual',
		    categorized_by_rule_id = NULL,
		    categorization_reason = $4,
		    categorized_at = NOW(),
		    updated_at = NOW()
		WHERE family_id = $1 AND id = $2
	`, familyID, entryID, categoryID, trimmedReason); err != nil {
		return fmt.Errorf("update manual category: %w", err)
	}

	oldValMap := map[string]any{"category_source": oldSource}
	if oldCategoryID != nil {
		oldValMap["category_id"] = oldCategoryID.String()
	}
	oldJSON, _ := json.Marshal(oldValMap)
	newJSON, _ := json.Marshal(map[string]any{
		"category_id":     categoryID.String(),
		"category_source": string(CategorySourceManual),
		"reason":          trimmedReason,
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
		VALUES ($1, $2, 'accounting_entries', $3, 'set_manual_category', $4, $5)
	`, familyID, userID, entryID, oldJSON, newJSON); err != nil {
		return fmt.Errorf("insert manual category audit log: %w", err)
	}
	return nil
}

// CategorizeFamilyEntries runs deterministic automated categorization for eligible accounting entries
// in a family tenant. Works safely under both family_app and family_worker connection pools.
// Manual categories (category_source = 'manual') are strictly preserved and never overwritten.
func (s *Service) CategorizeFamilyEntries(
	ctx context.Context,
	familyID uuid.UUID,
	opts CategorizeOptions,
) (*CategorizeStats, error) {
	if s.pool == nil {
		return nil, errors.New("categorizer service pool is nil")
	}
	opts.SkipCancelled = true

	var stats *CategorizeStats
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		var err error
		stats, err = s.categorizeTx(ctx, tx, familyID, opts)
		return err
	})
	if err != nil {
		return nil, err
	}
	return stats, nil
}

// CategorizeTx executes categorization within an already open tenant-scoped transaction.
// Useful for atomic post-ingestion or post-rule-update workflows.
func (s *Service) CategorizeTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID uuid.UUID,
	opts CategorizeOptions,
) (*CategorizeStats, error) {
	opts.SkipCancelled = true
	return s.categorizeTx(ctx, tx, familyID, opts)
}

func (s *Service) categorizeTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID uuid.UUID,
	opts CategorizeOptions,
) (*CategorizeStats, error) {
	// 1. Acquire canonical account-first locks (ORDER BY id ASC FOR UPDATE) to prevent
	//    AB-BA deadlocks with IngestBatch, SyncConnection, PromoteBatch, and TransferMatcher.
	if err := lockAccountsForCategorization(ctx, tx, familyID, opts.AccountIDs); err != nil {
		return nil, err
	}

	// 2. Load family categories and active rules, then compile the deterministic engine.
	categories, err := loadFamilyCategories(ctx, tx, familyID)
	if err != nil {
		return nil, err
	}
	rules, err := loadFamilyRules(ctx, tx, familyID)
	if err != nil {
		return nil, err
	}
	engine, err := NewEngine(rules, categories)
	if err != nil {
		return nil, fmt.Errorf("initialize categorization engine: %w", err)
	}

	// 3. Load target accounting entries (locking accounting_entries in ascending id order).
	inputs, err := loadEntriesForCategorization(ctx, tx, familyID, opts)
	if err != nil {
		return nil, err
	}

	stats := &CategorizeStats{
		Decisions: make([]Decision, 0, len(inputs)),
	}
	now := time.Now().UTC()

	for _, in := range inputs {
		stats.Evaluated++
		dec := engine.Categorize(in)
		stats.Decisions = append(stats.Decisions, dec)

		if dec.SkippedManual {
			stats.SkippedManual++
			continue
		}

		// Skip already auto-categorized entries unless ReprocessAuto is requested
		if !opts.ReprocessAuto && in.CurrentCategorySource != CategorySourceNone && in.CurrentCategorySource != CategorySourceFallback {
			stats.Unchanged++
			continue
		}

		if dec.CategoryID == nil {
			stats.LeftUncategorized++
			if !dec.Changed {
				stats.Unchanged++
				continue
			}
		} else if !dec.Changed {
			stats.Unchanged++
			continue
		}

		// Defense-in-depth SQL predicate: WHERE category_source <> 'manual'
		cmdTag, err := tx.Exec(ctx, `
			UPDATE public.accounting_entries
			SET category_id = $3,
			    category_source = $4,
			    categorized_by_rule_id = $5,
			    categorization_reason = $6,
			    categorized_at = $7,
			    updated_at = NOW()
			WHERE family_id = $1
			  AND id = $2
			  AND category_source <> 'manual'
		`,
			familyID, in.EntryID, dec.CategoryID, string(dec.Source),
			dec.MatchedRuleID, dec.Reason, now,
		)
		if err != nil {
			return nil, fmt.Errorf("persist categorization for entry %s: %w", in.EntryID, err)
		}
		if cmdTag.RowsAffected() > 0 {
			stats.Updated++
		} else {
			stats.SkippedManual++
		}
	}

	return stats, nil
}

func lockAccountsForCategorization(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, accountIDs []uuid.UUID) error {
	if len(accountIDs) > 0 {
		sorted := make([]uuid.UUID, len(accountIDs))
		copy(sorted, accountIDs)
		sort.Slice(sorted, func(i, j int) bool {
			return bytes.Compare(sorted[i][:], sorted[j][:]) < 0
		})
		idStrs := make([]string, len(sorted))
		for i, id := range sorted {
			idStrs[i] = id.String()
		}
		rows, err := tx.Query(ctx, `
			SELECT id FROM public.accounts
			WHERE family_id = $1 AND id = ANY($2::uuid[])
			ORDER BY id ASC
			FOR UPDATE
		`, familyID, idStrs)
		if err != nil {
			return fmt.Errorf("lock scoped accounts: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	rows, err := tx.Query(ctx, `
		SELECT id FROM public.accounts
		WHERE family_id = $1
		ORDER BY id ASC
		FOR UPDATE
	`, familyID)
	if err != nil {
		return fmt.Errorf("lock family accounts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func loadFamilyCategories(ctx context.Context, tx pgx.Tx, familyID uuid.UUID) ([]CategoryInfo, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, family_id, name, type, is_system
		FROM public.categories
		WHERE family_id = $1
		ORDER BY is_system DESC, id ASC
	`, familyID)
	if err != nil {
		return nil, fmt.Errorf("load family categories: %w", err)
	}
	defer rows.Close()

	var cats []CategoryInfo
	for rows.Next() {
		var c CategoryInfo
		if err := rows.Scan(&c.ID, &c.FamilyID, &c.Name, &c.Type, &c.IsSystem); err != nil {
			return nil, fmt.Errorf("scan category: %w", err)
		}
		cats = append(cats, c)
	}
	return cats, rows.Err()
}

func loadFamilyRules(ctx context.Context, tx pgx.Tx, familyID uuid.UUID) ([]Rule, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, family_id, created_by_user_id, category_id,
		       priority, scope, account_id, direction,
		       rule_type, match_value, min_amount_minor, max_amount_minor, currency,
		       is_active, created_at, updated_at
		FROM public.categorization_rules
		WHERE family_id = $1
		ORDER BY priority ASC, created_at ASC, id ASC
	`, familyID)
	if err != nil {
		return nil, fmt.Errorf("load categorization rules: %w", err)
	}
	defer rows.Close()

	var rules []Rule
	for rows.Next() {
		var r Rule
		var scopeStr, dirStr, typeStr string
		if err := rows.Scan(
			&r.ID, &r.FamilyID, &r.CreatedByUserID, &r.CategoryID,
			&r.Priority, &scopeStr, &r.AccountID, &dirStr,
			&typeStr, &r.MatchValue, &r.MinAmountMinor, &r.MaxAmountMinor, &r.Currency,
			&r.IsActive, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan categorization rule: %w", err)
		}
		r.Scope = RuleScope(scopeStr)
		r.Direction = RuleDirection(dirStr)
		r.RuleType = RuleType(typeStr)
		rules = append(rules, r)
	}
	return rules, rows.Err()
}

func loadEntriesForCategorization(
	ctx context.Context,
	tx pgx.Tx,
	familyID uuid.UUID,
	opts CategorizeOptions,
) ([]TransactionInput, error) {
	args := []any{familyID}
	var conds []string
	conds = append(conds, "e.family_id = $1")

	if len(opts.EntryIDs) > 0 {
		idStrs := make([]string, len(opts.EntryIDs))
		for i, id := range opts.EntryIDs {
			idStrs[i] = id.String()
		}
		args = append(args, idStrs)
		conds = append(conds, fmt.Sprintf("e.id = ANY($%d::uuid[])", len(args)))
	}
	if len(opts.AccountIDs) > 0 {
		idStrs := make([]string, len(opts.AccountIDs))
		for i, id := range opts.AccountIDs {
			idStrs[i] = id.String()
		}
		args = append(args, idStrs)
		conds = append(conds, fmt.Sprintf("e.account_id = ANY($%d::uuid[])", len(args)))
	}
	if opts.SkipCancelled {
		conds = append(conds, "(bt.id IS NULL OR bt.booking_status <> 'cancelled')")
	}

	query := fmt.Sprintf(`
		SELECT e.id, e.family_id, e.bank_transaction_id, e.account_id,
		       a.type, COALESCE(bc.provider, ''), e.payer_user_id, a.owner_user_id,
		       e.amount_minor, e.currency,
		       COALESCE(bt.operation_type, ''), COALESCE(bt.booking_status, ''),
		       COALESCE(bt.merchant_name, ''), COALESCE(bt.raw_description, COALESCE(e.user_comment, '')),
		       bt.mcc, bt.raw_payload_id, bt.external_id,
		       COALESCE(bt.bank_category, ''),
		       e.category_id, e.category_source, e.transfer_match_id
		FROM public.accounting_entries e
		JOIN public.accounts a ON a.id = e.account_id AND a.family_id = e.family_id
		LEFT JOIN public.bank_connections bc ON bc.id = a.bank_connection_id AND bc.family_id = a.family_id
		LEFT JOIN public.bank_transactions bt ON bt.id = e.bank_transaction_id AND bt.family_id = e.family_id
		WHERE %s
		ORDER BY e.id ASC
		FOR UPDATE OF e
	`, strings.Join(conds, " AND "))

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load accounting entries for categorization: %w", err)
	}
	defer rows.Close()

	var inputs []TransactionInput
	for rows.Next() {
		var in TransactionInput
		var rawPayloadID *uuid.UUID
		var externalID *string
		var sourceStr string
		if err := rows.Scan(
			&in.EntryID, &in.FamilyID, &in.BankTransactionID, &in.AccountID,
			&in.AccountType, &in.BankProvider, &in.PayerUserID, &in.AccountOwnerUserID,
			&in.AmountMinor, &in.Currency,
			&in.OperationType, &in.BookingStatus,
			&in.MerchantName, &in.RawDescription,
			&in.MCC, &rawPayloadID, &externalID,
			&in.BankCategory,
			&in.CurrentCategoryID, &sourceStr, &in.TransferMatchID,
		); err != nil {
			return nil, fmt.Errorf("scan accounting entry for categorization: %w", err)
		}
		in.CurrentCategorySource = CategorySource(sourceStr)

		// Derive authoritative MCC provenance strictly from ingestion lineage:
		//   - Bank API sync carries raw_payload_id or external_id
		//   - Promoted statement files carry a bank_transaction_id without bank API raw_payload_id
		//   - Manual cash entries (no bank_transaction_id) have untrusted/unknown MCC provenance
		switch {
		case in.BankTransactionID == nil:
			in.MCCProvenance = MCCProvenanceUnknown
		case rawPayloadID != nil || (externalID != nil && strings.TrimSpace(*externalID) != ""):
			in.MCCProvenance = MCCProvenanceBankAPI
		default:
			in.MCCProvenance = MCCProvenanceStatementFile
		}

		inputs = append(inputs, in)
	}
	return inputs, rows.Err()
}
