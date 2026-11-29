-- =============================================================================
-- Migration 000027: Stage 3.1 Independent Adversarial Audit Remediation
-- =============================================================================
-- Closes database-layer findings reproduced during the Stage 3.1 independent audit:
--   1. FINDING-3.1-001: Prevent family_worker from forging category_source='manual'
--      on INSERT or UPDATE; keep category_source consistent when category_id IS NULL.
--   2. FINDING-3.1-002: Prevent family_worker from forging status='confirmed'/'rejected'
--      or match_type='manual' on transfer_matches; prevent linking accounting_entries
--      to suggested/rejected matches; prevent marking a transfer_match 'rejected'
--      while accounting_entries still reference it.
--   3. FINDING-3.1-011: Harden v_family_real_expenses and v_family_balance_summary
--      with PostgreSQL 16 security_invoker = true, family_admin ownership, and
--      least-privilege SELECT grant to family_app so RLS is enforced on view reads.
--
-- Security Invariants Preserved:
--   - Zero new SECURITY DEFINER functions; zero BYPASSRLS changes.
--   - All existing RLS policies remain unchanged (zero policy drift).
--   - All DDL executes BEFORE any backfill UPDATE (prevents SQLSTATE 55006).
-- =============================================================================

-- -----------------------------------------------------------------------------
-- 1. Harden public.trg_accounting_entries_category_guard (FINDING-3.1-001)
-- -----------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION public.trg_accounting_entries_category_guard()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        -- Hard DB-level guard: family_worker MUST NEVER forge a manual category source.
        IF CURRENT_USER = 'family_worker' AND NEW.category_source = 'manual' THEN
            RAISE EXCEPTION 'Manual category forgery violation: worker cannot insert manual category_source on accounting entry %', NEW.id;
        END IF;

        -- Preserve user-assigned categories created via family_app / admin (e.g., staged
        -- statement promotion) as manual so automated categorization never overwrites them.
        -- Never auto-promote worker inserts to 'manual'.
        IF NEW.category_id IS NOT NULL AND NEW.category_source = 'none' THEN
            IF CURRENT_USER = 'family_worker' THEN
                NEW.category_source := 'rule';
            ELSE
                NEW.category_source := 'manual';
            END IF;
            NEW.categorized_at := COALESCE(NEW.categorized_at, NOW());
        END IF;

        IF NEW.category_id IS NULL THEN
            NEW.categorized_by_rule_id := NULL;
            IF NEW.category_source NOT IN ('none', 'fallback') THEN
                NEW.category_source := 'none';
            END IF;
        END IF;
        RETURN NEW;
    END IF;

    -- TG_OP = 'UPDATE'
    -- Hard DB-level guard: background worker MUST NEVER overwrite a manual category
    -- AND MUST NEVER forge category_source = 'manual' on an uncategorized/auto entry.
    IF CURRENT_USER = 'family_worker' THEN
        IF OLD.category_source = 'manual' AND (
            NEW.category_id IS DISTINCT FROM OLD.category_id
            OR NEW.category_source IS DISTINCT FROM OLD.category_source
            OR NEW.categorized_by_rule_id IS DISTINCT FROM OLD.categorized_by_rule_id
        ) THEN
            RAISE EXCEPTION 'Manual category protection violation: worker cannot overwrite manual category on accounting entry %', OLD.id;
        END IF;
        IF NEW.category_source = 'manual' AND OLD.category_source IS DISTINCT FROM 'manual' THEN
            RAISE EXCEPTION 'Manual category forgery violation: worker cannot set category_source to manual on accounting entry %', OLD.id;
        END IF;
    END IF;

    -- Keep category_source and categorized_by_rule_id strictly consistent with category_id
    IF NEW.category_id IS NULL THEN
        NEW.categorized_by_rule_id := NULL;
        IF NEW.category_source NOT IN ('none', 'fallback') THEN
            NEW.category_source := 'none';
            NEW.categorization_reason := NULL;
            NEW.categorized_at := NULL;
        END IF;
    ELSIF NEW.category_id IS DISTINCT FROM OLD.category_id AND NEW.category_source = 'none' THEN
        IF CURRENT_USER = 'family_worker' THEN
            NEW.category_source := 'rule';
        ELSE
            NEW.category_source := 'manual';
        END IF;
        NEW.categorized_at := COALESCE(NEW.categorized_at, NOW());
    END IF;

    RETURN NEW;
END;
$$;

ALTER FUNCTION public.trg_accounting_entries_category_guard() OWNER TO family_admin;

-- -----------------------------------------------------------------------------
-- 2. Harden public.trg_transfer_matches_integrity_guard & add accounting_entry
--    match-status guard (FINDING-3.1-002)
-- -----------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION public.trg_transfer_matches_integrity_guard()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_conflict_id UUID;
    v_linked_entries INT;
BEGIN
    -- Worker role boundary: family_worker may only create/maintain automated
    -- 'suggested' or 'auto_confirmed' matches; it MUST NEVER forge user-confirmed,
    -- user-rejected, or manual matches.
    IF CURRENT_USER = 'family_worker' THEN
        IF NEW.match_type = 'manual' THEN
            RAISE EXCEPTION 'Transfer match role violation: worker cannot write manual match_type on match %', NEW.id;
        END IF;
        IF NEW.status IN ('confirmed', 'rejected') THEN
            RAISE EXCEPTION 'Transfer match role violation: worker cannot set status % on match %', NEW.status, NEW.id;
        END IF;
    END IF;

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

        -- Rejecting or downgrading a match requires unlinking accounting_entries first
        -- so entries never remain pointing to a rejected or suggested transfer match.
        IF NEW.status IN ('rejected', 'suggested') THEN
            SELECT count(*) INTO v_linked_entries
            FROM public.accounting_entries ae
            WHERE ae.family_id = NEW.family_id
              AND ae.transfer_match_id = NEW.id;
            IF v_linked_entries > 0 THEN
                RAISE EXCEPTION 'Transfer match unlink violation: % accounting_entries still reference match % before transition to %',
                    v_linked_entries, NEW.id, NEW.status;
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

-- Enforce that accounting_entries.transfer_match_id may ONLY reference an established
-- transfer match (status IN ('auto_confirmed', 'confirmed')), never 'suggested' or 'rejected'.
CREATE OR REPLACE FUNCTION public.trg_accounting_entries_transfer_match_status_guard()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_status VARCHAR(30);
BEGIN
    IF NEW.transfer_match_id IS NOT NULL THEN
        SELECT tm.status INTO v_status
        FROM public.transfer_matches tm
        WHERE tm.id = NEW.transfer_match_id
          AND tm.family_id = NEW.family_id;

        IF v_status IS NULL OR v_status NOT IN ('auto_confirmed', 'confirmed') THEN
            RAISE EXCEPTION 'Transfer match status violation: accounting entry % cannot link to match % with status %',
                NEW.id, NEW.transfer_match_id, COALESCE(v_status, '<missing>');
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.trg_accounting_entries_transfer_match_status_guard() OWNER TO family_admin;

CREATE CONSTRAINT TRIGGER trg_accounting_entries_transfer_match_status_deferred
    AFTER INSERT OR UPDATE OF transfer_match_id ON public.accounting_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION public.trg_accounting_entries_transfer_match_status_guard();

-- -----------------------------------------------------------------------------
-- 3. Harden analytical views with security_invoker = true (FINDING-3.1-011)
-- -----------------------------------------------------------------------------
ALTER VIEW public.v_family_real_expenses OWNER TO family_admin;
ALTER VIEW public.v_family_real_expenses SET (security_invoker = true);
GRANT SELECT ON public.v_family_real_expenses TO family_app;

ALTER VIEW public.v_family_balance_summary OWNER TO family_admin;
ALTER VIEW public.v_family_balance_summary SET (security_invoker = true);
GRANT SELECT ON public.v_family_balance_summary TO family_app;

-- -----------------------------------------------------------------------------
-- 4. Post-DDL cleanup backfill (safe against SQLSTATE 55006)
-- -----------------------------------------------------------------------------
UPDATE public.accounting_entries
SET category_source = 'none',
    categorized_by_rule_id = NULL
WHERE category_id IS NULL
  AND category_source NOT IN ('none', 'fallback');
