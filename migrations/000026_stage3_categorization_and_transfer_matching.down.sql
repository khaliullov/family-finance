-- =============================================================================
-- Migration 000026 Down: Revert Stage 3 Categorization Provenance & Transfer
--                        Matcher Integrity Hardening
-- =============================================================================

-- -----------------------------------------------------------------------------
-- 3. Revert public.transfer_matches enhancements
-- -----------------------------------------------------------------------------
REVOKE UPDATE (match_explanation) ON public.transfer_matches FROM family_app, family_worker;

DROP TRIGGER IF EXISTS trg_transfer_matches_integrity_guard ON public.transfer_matches;
DROP FUNCTION IF EXISTS public.trg_transfer_matches_integrity_guard();

ALTER TABLE public.transfer_matches
    DROP CONSTRAINT IF EXISTS chk_transfer_matches_fee_nonneg,
    DROP COLUMN IF EXISTS match_explanation;

-- -----------------------------------------------------------------------------
-- 2. Revert public.accounting_entries enhancements
-- -----------------------------------------------------------------------------
REVOKE UPDATE (category_source, categorized_by_rule_id, categorization_reason, categorized_at, transfer_match_id)
    ON public.accounting_entries FROM family_worker;

DROP TRIGGER IF EXISTS trg_accounting_entries_category_guard ON public.accounting_entries;
DROP FUNCTION IF EXISTS public.trg_accounting_entries_category_guard();

DROP INDEX IF EXISTS public.idx_entries_transfer_match;
DROP INDEX IF EXISTS public.idx_entries_category_source;

ALTER TABLE public.accounting_entries
    DROP CONSTRAINT IF EXISTS fk_entries_categorization_rule,
    DROP COLUMN IF EXISTS categorized_at,
    DROP COLUMN IF EXISTS categorization_reason,
    DROP COLUMN IF EXISTS categorized_by_rule_id,
    DROP COLUMN IF EXISTS category_source;

-- -----------------------------------------------------------------------------
-- 1. Revert public.categorization_rules enhancements
-- -----------------------------------------------------------------------------
DROP INDEX IF EXISTS public.idx_rules_family_active_priority;

ALTER TABLE public.categorization_rules
    DROP CONSTRAINT IF EXISTS chk_cat_rules_match_value_nonempty,
    DROP CONSTRAINT IF EXISTS chk_cat_rules_currency_fmt,
    DROP CONSTRAINT IF EXISTS chk_cat_rules_amount_bounds,
    DROP CONSTRAINT IF EXISTS fk_rules_account,
    DROP COLUMN IF EXISTS is_active,
    DROP COLUMN IF EXISTS direction,
    DROP COLUMN IF EXISTS account_id,
    DROP COLUMN IF EXISTS scope;
