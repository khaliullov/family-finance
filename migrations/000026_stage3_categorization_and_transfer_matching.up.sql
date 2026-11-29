-- =============================================================================
-- Migration 000026: Stage 3 Categorization Provenance & Conservative Transfer
--                   Matcher Integrity Hardening
-- =============================================================================
-- Additive, least-privilege schema enhancements for Stage 3:
--   1. public.categorization_rules: scope ('family'/'user'), optional account_id,
--      direction ('any'/'debit'/'credit'), is_active flag, and bounds checks.
--   2. public.accounting_entries: category_source provenance, categorized_by_rule_id,
--      categorization_reason, categorized_at, automatic manual-source guard on
--      INSERT, worker manual-category protection on UPDATE, and least-privilege
--      column UPDATE grants for family_worker (including transfer_match_id).
--   3. public.transfer_matches: auditable match_explanation JSONB, non-negative
--      fee_minor check, cross-endpoint 1:N active match exclusivity guard,
--      terminal-rejected & confirmed-match protection trigger, and worker grant.
--
-- Security Invariants Preserved:
--   - Zero new SECURITY DEFINER functions; zero BYPASSRLS changes.
--   - All existing RLS and FORCE ROW LEVEL SECURITY policies remain unchanged.
--   - All new trigger functions owned by family_admin with pinned search_path.
-- =============================================================================

-- -----------------------------------------------------------------------------
-- 1. Enhance public.categorization_rules
-- -----------------------------------------------------------------------------
ALTER TABLE public.categorization_rules
    ADD COLUMN scope VARCHAR(20) NOT NULL DEFAULT 'family'
        CHECK (scope IN ('family', 'user')),
    ADD COLUMN account_id UUID,
    ADD COLUMN direction VARCHAR(10) NOT NULL DEFAULT 'any'
        CHECK (direction IN ('any', 'debit', 'credit')),
    ADD COLUMN is_active BOOLEAN NOT NULL DEFAULT TRUE;

ALTER TABLE public.categorization_rules
    ADD CONSTRAINT fk_rules_account
        FOREIGN KEY (family_id, account_id)
        REFERENCES public.accounts(family_id, id)
        ON DELETE CASCADE,
    ADD CONSTRAINT chk_cat_rules_amount_bounds
        CHECK (min_amount_minor IS NULL OR max_amount_minor IS NULL OR min_amount_minor <= max_amount_minor),
    ADD CONSTRAINT chk_cat_rules_currency_fmt
        CHECK (currency IS NULL OR currency ~ '^[A-Z]{3}$'),
    ADD CONSTRAINT chk_cat_rules_match_value_nonempty
        CHECK (TRIM(match_value) <> '' OR rule_type = 'amount_range');

CREATE INDEX idx_rules_family_active_priority
    ON public.categorization_rules (family_id, is_active, priority ASC, id ASC);

-- -----------------------------------------------------------------------------
-- 2. Enhance public.accounting_entries (Provenance & Manual Protection)
-- -----------------------------------------------------------------------------
ALTER TABLE public.accounting_entries
    ADD COLUMN category_source VARCHAR(30) NOT NULL DEFAULT 'none'
        CHECK (category_source IN ('none', 'manual', 'rule', 'mcc_default', 'keyword', 'fallback')),
    ADD COLUMN categorized_by_rule_id UUID,
    ADD COLUMN categorization_reason TEXT,
    ADD COLUMN categorized_at TIMESTAMPTZ;

ALTER TABLE public.accounting_entries
    ADD CONSTRAINT fk_entries_categorization_rule
        FOREIGN KEY (family_id, categorized_by_rule_id)
        REFERENCES public.categorization_rules(family_id, id)
        ON DELETE SET NULL (categorized_by_rule_id);

CREATE INDEX idx_entries_category_source
    ON public.accounting_entries (family_id, category_source);

CREATE INDEX idx_entries_transfer_match
    ON public.accounting_entries (family_id, transfer_match_id)
    WHERE transfer_match_id IS NOT NULL;

CREATE OR REPLACE FUNCTION public.trg_accounting_entries_category_guard()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        -- If an entry is created with an explicit category_id and default 'none'
        -- source (e.g., user-categorized staged statement promotion), preserve it
        -- as a manual assignment so automated categorization cannot overwrite it.
        IF NEW.category_id IS NOT NULL AND NEW.category_source = 'none' THEN
            NEW.category_source := 'manual';
            NEW.categorized_at  := COALESCE(NEW.categorized_at, NOW());
        END IF;
        IF NEW.category_id IS NULL THEN
            NEW.categorized_by_rule_id := NULL;
        END IF;
        RETURN NEW;
    END IF;

    -- TG_OP = 'UPDATE'
    -- Hard DB-level guard: background worker role MUST NEVER overwrite or downgrade
    -- a manually assigned category.
    IF CURRENT_USER = 'family_worker' AND OLD.category_source = 'manual' THEN
        IF NEW.category_id IS DISTINCT FROM OLD.category_id
           OR NEW.category_source IS DISTINCT FROM OLD.category_source
           OR NEW.categorized_by_rule_id IS DISTINCT FROM OLD.categorized_by_rule_id THEN
            RAISE EXCEPTION 'Manual category protection violation: worker cannot overwrite manual category on accounting entry %', OLD.id;
        END IF;
    END IF;

    IF NEW.category_id IS NULL THEN
        NEW.categorized_by_rule_id := NULL;
    END IF;

    RETURN NEW;
END;
$$;

ALTER FUNCTION public.trg_accounting_entries_category_guard() OWNER TO family_admin;

CREATE TRIGGER trg_accounting_entries_category_guard
    BEFORE INSERT OR UPDATE ON public.accounting_entries
    FOR EACH ROW
    EXECUTE FUNCTION public.trg_accounting_entries_category_guard();

-- Backfill pre-existing categorized entries as manual so automated runs never
-- silently overwrite categories already assigned prior to Migration 000026.
-- Executed AFTER DDL (CREATE INDEX / CREATE TRIGGER) so deferred split-sum
-- constraint trigger events do not block index creation (SQLSTATE 55006).
UPDATE public.accounting_entries
SET category_source = 'manual',
    categorized_at  = COALESCE(updated_at, created_at, NOW())
WHERE category_id IS NOT NULL
  AND category_source = 'none';

-- Least-privilege column UPDATE grants for family_worker to execute
-- automated categorization and non-destructive Tier 1 transfer linking.
GRANT UPDATE (category_source, categorized_by_rule_id, categorization_reason, categorized_at, transfer_match_id)
    ON public.accounting_entries TO family_worker;

-- -----------------------------------------------------------------------------
-- 3. Enhance public.transfer_matches (Explanation, Cross-Endpoint Exclusivity &
--    Manual Confirmation / Rejection Protection)
-- -----------------------------------------------------------------------------
ALTER TABLE public.transfer_matches
    ADD COLUMN match_explanation JSONB NOT NULL DEFAULT '{}'::jsonb;

ALTER TABLE public.transfer_matches
    ADD CONSTRAINT chk_transfer_matches_fee_nonneg
        CHECK (fee_minor >= 0);

CREATE OR REPLACE FUNCTION public.trg_transfer_matches_integrity_guard()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_conflict_id UUID;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        -- Rejected matches are terminal; they must never be silently resurrected.
        IF OLD.status = 'rejected' AND NEW.status <> 'rejected' THEN
            RAISE EXCEPTION 'Transfer match lifecycle violation: rejected match % cannot transition to %',
                OLD.id, NEW.status;
        END IF;

        -- Manually confirmed matches cannot be downgraded to suggested/auto_confirmed,
        -- and background worker cannot alter a manually confirmed match's status.
        IF OLD.status = 'confirmed' THEN
            IF CURRENT_USER = 'family_worker' AND NEW.status IS DISTINCT FROM OLD.status THEN
                RAISE EXCEPTION 'Transfer match protection violation: worker cannot modify manually confirmed match %', OLD.id;
            END IF;
            IF NEW.status IN ('suggested', 'auto_confirmed') THEN
                RAISE EXCEPTION 'Transfer match lifecycle violation: confirmed match % cannot downgrade to %',
                    OLD.id, NEW.status;
            END IF;
        END IF;
    END IF;

    -- Cross-endpoint 1:N prevention: when a match is active (suggested,
    -- auto_confirmed, confirmed), neither endpoint transaction may participate
    -- as source OR destination in any other active match for the same family.
    IF NEW.status IN ('auto_confirmed', 'confirmed', 'suggested') THEN
        SELECT tm.id INTO v_conflict_id
        FROM public.transfer_matches tm
        WHERE tm.family_id = NEW.family_id
          AND tm.id <> NEW.id
          AND tm.status IN ('auto_confirmed', 'confirmed', 'suggested')
          AND (
              tm.source_bank_transaction_id IN (NEW.source_bank_transaction_id, NEW.destination_bank_transaction_id)
              OR tm.destination_bank_transaction_id IN (NEW.source_bank_transaction_id, NEW.destination_bank_transaction_id)
          )
        LIMIT 1;

        IF v_conflict_id IS NOT NULL THEN
            RAISE EXCEPTION 'Transfer match exclusivity violation: endpoint transaction already belongs to active match %', v_conflict_id;
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

ALTER FUNCTION public.trg_transfer_matches_integrity_guard() OWNER TO family_admin;

CREATE TRIGGER trg_transfer_matches_integrity_guard
    BEFORE INSERT OR UPDATE ON public.transfer_matches
    FOR EACH ROW
    EXECUTE FUNCTION public.trg_transfer_matches_integrity_guard();

GRANT UPDATE (match_explanation) ON public.transfer_matches TO family_app, family_worker;
