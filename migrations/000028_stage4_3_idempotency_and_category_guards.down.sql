-- =============================================================================
-- Migration 000028 Down: Revert Stage 4.3 Idempotency & Category Archive Guards
-- =============================================================================
-- Rollback Note:
--   - Preserves all existing public.categories rows, accounting_entries,
--     categorization_rules, and parent hierarchy relationships.
--   - Drops soft-archive metadata columns (is_archived, archived_at) and
--     transient HTTP replay cache table (public.idempotency_keys).
-- =============================================================================

-- 2. Revert public.categories additions
DROP INDEX IF EXISTS public.idx_categories_family_active;

ALTER TABLE public.categories
    DROP CONSTRAINT IF EXISTS chk_categories_archived_consistency,
    DROP CONSTRAINT IF EXISTS chk_categories_not_self_parent;

ALTER TABLE public.categories
    DROP COLUMN IF EXISTS archived_at,
    DROP COLUMN IF EXISTS is_archived;

-- 1. Drop public.idempotency_keys (policies, triggers, constraints, indexes)
DROP TABLE IF EXISTS public.idempotency_keys;
