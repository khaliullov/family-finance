-- =============================================================================
-- Migration 000027 Down: Revert Stage 3.1 Independent Audit Remediation
-- =============================================================================

-- 3. Revert view grants and security_invoker
REVOKE SELECT ON public.v_family_balance_summary FROM family_app;
ALTER VIEW public.v_family_balance_summary RESET (security_invoker);

REVOKE SELECT ON public.v_family_real_expenses FROM family_app;
ALTER VIEW public.v_family_real_expenses RESET (security_invoker);

-- 2. Drop transfer match status constraint trigger & restore v26 integrity guard
DROP TRIGGER IF EXISTS trg_accounting_entries_transfer_match_status_deferred ON public.accounting_entries;
DROP FUNCTION IF EXISTS public.trg_accounting_entries_transfer_match_status_guard();

CREATE OR REPLACE FUNCTION public.trg_transfer_matches_integrity_guard()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_conflict_id UUID;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.status = 'rejected' AND NEW.status <> 'rejected' THEN
            RAISE EXCEPTION 'Transfer match lifecycle violation: rejected match % cannot transition to %',
                OLD.id, NEW.status;
        END IF;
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

-- 1. Restore v26 accounting_entries category guard
CREATE OR REPLACE FUNCTION public.trg_accounting_entries_category_guard()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.category_id IS NOT NULL AND NEW.category_source = 'none' THEN
            NEW.category_source := 'manual';
            NEW.categorized_at  := COALESCE(NEW.categorized_at, NOW());
        END IF;
        IF NEW.category_id IS NULL THEN
            NEW.categorized_by_rule_id := NULL;
        END IF;
        RETURN NEW;
    END IF;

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
