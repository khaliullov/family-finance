-- Migration 000019: Fingerprint Alias Immutability, Archival TOCTOU & Audit Hardening, and Card Mask Format Validation
-- Remediates Stage 6B.8 findings FINDING-6B8-004, FINDING-6B8-006, and FINDING-6B8-007.
-- 1. Enforce append-only least-privilege semantics on bank_transaction_fingerprint_aliases (revoke UPDATE/DELETE, restrict manual_alias via RLS, add append-only/immutability/manual-alias-audit triggers).
-- 2. Harden trg_record_staged_cancellation_decision to audit transitions both into AND away from release_pending/cancellation_update with batch_revision and approved_batch_revision context.
-- 3. Harden archive_staged_cancellation_decisions_for_downgrade to eliminate TOCTOU via upfront SHARE ROW EXCLUSIVE table locks in canonical parent->child order and exact ID-scoped archival/update.
-- 4. Validate card_mask format (NULL or '^\*{1,4}[0-9]{4}$') on bank_transactions and staged_bank_transactions with fail-closed pre-check, and pin search_path on trg_enforce_bank_tx_card_mask_immutability.

-- =============================================================================
-- 1. FINDING-6B8-004: Append-only least-privilege enforcement on bank_transaction_fingerprint_aliases
-- =============================================================================

-- Revoke mutating privileges from application and worker roles (aliases are append-only evidence)
REVOKE UPDATE, DELETE ON public.bank_transaction_fingerprint_aliases FROM family_app, family_worker;
GRANT SELECT, INSERT ON public.bank_transaction_fingerprint_aliases TO family_app, family_worker;

-- Ensure RLS remains enabled & forced, and replace broad ALL policy with explicit SELECT + INSERT policies.
-- Regular roles (family_app, family_worker) cannot insert 'manual_alias' directly; manual aliases are admin-governed.
ALTER TABLE public.bank_transaction_fingerprint_aliases ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.bank_transaction_fingerprint_aliases FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_all ON public.bank_transaction_fingerprint_aliases;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_select ON public.bank_transaction_fingerprint_aliases;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_insert ON public.bank_transaction_fingerprint_aliases;

CREATE POLICY rls_bt_fingerprint_aliases_select
    ON public.bank_transaction_fingerprint_aliases
    FOR SELECT
    TO family_app, family_worker
    USING (family_id = get_current_family_id());

CREATE POLICY rls_bt_fingerprint_aliases_insert
    ON public.bank_transaction_fingerprint_aliases
    FOR INSERT
    TO family_app, family_worker
    WITH CHECK (
        family_id = get_current_family_id()
        AND alias_type <> 'manual_alias'
    );

-- Defense-in-depth append-only trigger:
--   - All UPDATEs are strictly prohibited regardless of role.
--   - DELETEs are prohibited for non-admin roles (admin/superuser ON DELETE CASCADE from bank_transactions remains supported).
CREATE OR REPLACE FUNCTION public.trg_enforce_fingerprint_aliases_append_only()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'Fingerprint alias immutability violation: bank_transaction_fingerprint_aliases row % cannot be updated', OLD.id;
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF CURRENT_USER NOT IN ('family_admin', 'postgres') THEN
            RAISE EXCEPTION 'Fingerprint alias immutability violation: role % is not permitted to delete alias %', CURRENT_USER, OLD.id;
        END IF;
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_append_only_bt_fingerprint_aliases ON public.bank_transaction_fingerprint_aliases;
CREATE TRIGGER trg_append_only_bt_fingerprint_aliases
BEFORE UPDATE OR DELETE ON public.bank_transaction_fingerprint_aliases
FOR EACH ROW EXECUTE FUNCTION public.trg_enforce_fingerprint_aliases_append_only();

-- Standard tenant immutability trigger on family_id (defense in depth matching other tenant-scoped tables)
DROP TRIGGER IF EXISTS trg_immutability_bt_fingerprint_aliases ON public.bank_transaction_fingerprint_aliases;
CREATE TRIGGER trg_immutability_bt_fingerprint_aliases
BEFORE UPDATE OF family_id ON public.bank_transaction_fingerprint_aliases
FOR EACH ROW EXECUTE FUNCTION public.trg_enforce_tenant_immutability();

-- Mandatory audit trail for every manual_alias insertion
CREATE OR REPLACE FUNCTION public.trg_audit_bt_manual_alias()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_user_id UUID;
    v_valid_user_id UUID;
BEGIN
    v_user_id := NULLIF(current_setting('app.current_user_id', true), '')::UUID;
    IF v_user_id IS NOT NULL THEN
        SELECT id INTO v_valid_user_id FROM public.users WHERE id = v_user_id;
    END IF;

    INSERT INTO public.audit_logs (
        family_id, user_id, entity_type, entity_id, action, old_values, new_values
    ) VALUES (
        NEW.family_id,
        v_valid_user_id,
        'bank_transaction_fingerprint_alias',
        NEW.id,
        'manual_alias_recorded',
        NULL,
        jsonb_build_object(
            'account_id', NEW.account_id,
            'bank_transaction_id', NEW.bank_transaction_id,
            'fingerprint_hash', NEW.fingerprint_hash,
            'alias_type', NEW.alias_type,
            'recorded_by_role', CURRENT_USER,
            'recorded_at', NOW()
        )
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_audit_bt_fingerprint_manual_alias ON public.bank_transaction_fingerprint_aliases;
CREATE TRIGGER trg_audit_bt_fingerprint_manual_alias
AFTER INSERT ON public.bank_transaction_fingerprint_aliases
FOR EACH ROW
WHEN (NEW.alias_type = 'manual_alias')
EXECUTE FUNCTION public.trg_audit_bt_manual_alias();

-- =============================================================================
-- 2. FINDING-6B8-006: Complete cancellation decision audit trigger & TOCTOU-free archival
-- =============================================================================

-- Audit transitions INTO, WITHIN, and AWAY FROM release_pending / cancellation_update,
-- capturing batch_revision, approved_batch_revision, batch_status, old/new values, actor, and timestamp.
CREATE OR REPLACE FUNCTION public.trg_record_staged_cancellation_decision()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_is_new_cancel BOOLEAN;
    v_is_old_cancel BOOLEAN;
    v_action VARCHAR(50);
    v_user_id UUID;
    v_valid_user_id UUID;
    v_batch_revision INT;
    v_approved_batch_revision INT;
    v_batch_status VARCHAR(20);
    v_old_json JSONB;
    v_new_json JSONB;
BEGIN
    v_is_new_cancel := (NEW.resolution_action = 'release_pending' OR NEW.duplicate_status = 'cancellation_update');
    v_is_old_cancel := (TG_OP = 'UPDATE' AND (OLD.resolution_action = 'release_pending' OR OLD.duplicate_status = 'cancellation_update'));

    IF NOT v_is_new_cancel AND NOT v_is_old_cancel THEN
        RETURN NEW;
    END IF;

    IF TG_OP = 'UPDATE' AND
       OLD.resolution_action IS NOT DISTINCT FROM NEW.resolution_action AND
       OLD.duplicate_status IS NOT DISTINCT FROM NEW.duplicate_status AND
       OLD.matched_existing_tx_id IS NOT DISTINCT FROM NEW.matched_existing_tx_id THEN
        RETURN NEW;
    END IF;

    v_user_id := NULLIF(current_setting('app.current_user_id', true), '')::UUID;
    IF v_user_id IS NOT NULL THEN
        SELECT id INTO v_valid_user_id FROM public.users WHERE id = v_user_id;
    END IF;

    SELECT b.batch_revision, b.approved_batch_revision, b.status
    INTO v_batch_revision, v_approved_batch_revision, v_batch_status
    FROM public.statement_import_batches b
    WHERE b.family_id = NEW.family_id AND b.id = NEW.batch_id;

    IF v_is_new_cancel THEN
        v_action := 'cancellation_decision_recorded';
    ELSE
        v_action := 'cancellation_decision_changed';
    END IF;

    IF TG_OP = 'UPDATE' THEN
        v_old_json := jsonb_build_object(
            'duplicate_status', OLD.duplicate_status,
            'resolution_action', OLD.resolution_action,
            'matched_existing_tx_id', OLD.matched_existing_tx_id,
            'batch_revision', v_batch_revision,
            'approved_batch_revision', v_approved_batch_revision,
            'batch_status', v_batch_status
        );
    END IF;

    v_new_json := jsonb_build_object(
        'batch_id', NEW.batch_id,
        'account_id', NEW.account_id,
        'row_index', NEW.row_index,
        'duplicate_status', NEW.duplicate_status,
        'resolution_action', NEW.resolution_action,
        'matched_existing_tx_id', NEW.matched_existing_tx_id,
        'batch_revision', v_batch_revision,
        'approved_batch_revision', v_approved_batch_revision,
        'batch_status', v_batch_status,
        'recorded_by_role', CURRENT_USER,
        'recorded_at', NOW()
    );

    INSERT INTO public.audit_logs (
        family_id, user_id, entity_type, entity_id, action, old_values, new_values
    ) VALUES (
        NEW.family_id, v_valid_user_id, 'staged_bank_transaction', NEW.id,
        v_action, v_old_json, v_new_json
    );

    RETURN NEW;
END;
$$;

-- TOCTOU-free, exact-ID-scoped administrative archival routine for intentional downgrade to v15/v16.
-- Acquires SHARE ROW EXCLUSIVE locks in canonical parent->child order (statement_import_batches,
-- then staged_bank_transactions) BEFORE inspecting active batches or reading rows, preventing both
-- concurrent mutation races and lock-upgrade deadlocks when disabling trg_staged_tx_lifecycle.
CREATE OR REPLACE FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(
    p_operator_acknowledgement TEXT
)
RETURNS INT
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_active_count INT;
    v_target_ids UUID[];
    v_archived_count INT;
    c_required_ack CONSTANT TEXT := 'I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS';
BEGIN
    IF CURRENT_USER NOT IN ('family_admin', 'postgres') THEN
        RAISE EXCEPTION 'Permission denied: archive_staged_cancellation_decisions_for_downgrade may only be executed by family_admin or postgres, not %', CURRENT_USER;
    END IF;

    IF p_operator_acknowledgement IS DISTINCT FROM c_required_ack THEN
        RAISE EXCEPTION 'Operator acknowledgement mismatch. Expected exact phrase: %', c_required_ack;
    END IF;

    -- Acquire SHARE ROW EXCLUSIVE locks upfront in canonical parent -> child order.
    -- Blocks all concurrent INSERT/UPDATE/DELETE on both tables while permitting read-only SELECTs,
    -- and matches the lock level required by ALTER TABLE ... DISABLE TRIGGER (avoiding lock upgrade deadlocks).
    LOCK TABLE public.statement_import_batches IN SHARE ROW EXCLUSIVE MODE;
    LOCK TABLE public.staged_bank_transactions IN SHARE ROW EXCLUSIVE MODE;

    -- 1. Refuse to archive while any active batch relies on cancellation_update or release_pending
    SELECT COUNT(*) INTO v_active_count
    FROM public.staged_bank_transactions s
    JOIN public.statement_import_batches b
      ON b.family_id = s.family_id AND b.id = s.batch_id
    WHERE b.status IN ('uploaded', 'parsing', 'staged', 'approved', 'promoting')
      AND (s.resolution_action = 'release_pending' OR s.duplicate_status = 'cancellation_update');

    IF v_active_count > 0 THEN
        RAISE EXCEPTION 'Cannot archive cancellation decisions: % row(s) belong to active batches. Promote or cancel all active batches first.', v_active_count;
    END IF;

    -- 2. Capture exact set of historical staged row IDs to archive & rewrite
    SELECT COALESCE(ARRAY_AGG(s.id ORDER BY s.id), ARRAY[]::UUID[])
    INTO v_target_ids
    FROM public.staged_bank_transactions s
    JOIN public.statement_import_batches b
      ON b.family_id = s.family_id AND b.id = s.batch_id
    WHERE b.status NOT IN ('uploaded', 'parsing', 'staged', 'approved', 'promoting')
      AND (s.resolution_action = 'release_pending' OR s.duplicate_status = 'cancellation_update');

    IF COALESCE(cardinality(v_target_ids), 0) = 0 THEN
        RETURN 0;
    END IF;

    -- 3. Durably archive the exact targeted historical rows into append-only audit_logs
    INSERT INTO public.audit_logs (
        family_id, user_id, entity_type, entity_id, action, old_values, new_values
    )
    SELECT
        s.family_id,
        NULL,
        'staged_bank_transaction',
        s.id,
        'downgrade_decision_archived',
        jsonb_build_object(
            'batch_id', s.batch_id,
            'batch_status', b.status,
            'batch_revision', b.batch_revision,
            'approved_batch_revision', b.approved_batch_revision,
            'account_id', s.account_id,
            'row_index', s.row_index,
            'duplicate_status', s.duplicate_status,
            'resolution_action', s.resolution_action,
            'matched_existing_tx_id', s.matched_existing_tx_id
        ),
        jsonb_build_object(
            'archived_for_downgrade', true,
            'operator', CURRENT_USER,
            'operator_acknowledgement', p_operator_acknowledgement,
            'archived_at', NOW(),
            'mapped_duplicate_status', CASE WHEN s.duplicate_status = 'cancellation_update' THEN 'confirmed_duplicate' ELSE s.duplicate_status END,
            'mapped_resolution_action', CASE WHEN s.resolution_action = 'release_pending' THEN 'skip_cancelled' ELSE s.resolution_action END
        )
    FROM public.staged_bank_transactions s
    JOIN public.statement_import_batches b
      ON b.family_id = s.family_id AND b.id = s.batch_id
    WHERE s.id = ANY(v_target_ids);

    GET DIAGNOSTICS v_archived_count = ROW_COUNT;

    -- 4. Transition ONLY the exact archived historical rows to v15-compatible values inside the same atomic transaction
    ALTER TABLE public.staged_bank_transactions DISABLE TRIGGER trg_staged_tx_lifecycle;

    UPDATE public.staged_bank_transactions
    SET resolution_action = CASE WHEN resolution_action = 'release_pending' THEN 'skip_cancelled' ELSE resolution_action END,
        duplicate_status = CASE WHEN duplicate_status = 'cancellation_update' THEN 'confirmed_duplicate' ELSE duplicate_status END
    WHERE id = ANY(v_target_ids);

    ALTER TABLE public.staged_bank_transactions ENABLE TRIGGER trg_staged_tx_lifecycle;

    RETURN v_archived_count;
END;
$$;

REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM family_app, family_worker;

-- =============================================================================
-- 3. FINDING-6B8-007: card_mask format validation & trigger search_path hardening
-- =============================================================================

-- Fail-closed diagnostic pre-check: refuse to apply if any existing row contains a raw PAN or malformed card_mask.
-- Allowed format: NULL or 1..4 leading asterisks followed by exactly 4 digits (e.g., '*1234', '****1234').
-- Operator diagnostic queries if this check triggers:
--   SELECT id, family_id, account_id, card_mask FROM public.bank_transactions
--     WHERE card_mask IS NOT NULL AND card_mask !~ '^\*{1,4}[0-9]{4}$';
--   SELECT id, family_id, batch_id, card_mask FROM public.staged_bank_transactions
--     WHERE card_mask IS NOT NULL AND card_mask !~ '^\*{1,4}[0-9]{4}$';
DO $$
DECLARE
    v_bad_bank_tx INT;
    v_bad_staged_tx INT;
BEGIN
    SELECT COUNT(*) INTO v_bad_bank_tx
    FROM public.bank_transactions
    WHERE card_mask IS NOT NULL AND card_mask !~ '^\*{1,4}[0-9]{4}$';

    SELECT COUNT(*) INTO v_bad_staged_tx
    FROM public.staged_bank_transactions
    WHERE card_mask IS NOT NULL AND card_mask !~ '^\*{1,4}[0-9]{4}$';

    IF v_bad_bank_tx > 0 OR v_bad_staged_tx > 0 THEN
        RAISE EXCEPTION 'Cannot apply migration 000019: found % invalid card_mask row(s) in bank_transactions and % in staged_bank_transactions (expected NULL or ^\*{1,4}[0-9]{4}$). Inspect and remediate raw/malformed PAN values before migrating.', v_bad_bank_tx, v_bad_staged_tx;
    END IF;
END $$;

ALTER TABLE public.bank_transactions
    DROP CONSTRAINT IF EXISTS chk_bank_tx_card_mask_format;
ALTER TABLE public.bank_transactions
    ADD CONSTRAINT chk_bank_tx_card_mask_format
    CHECK (card_mask IS NULL OR card_mask ~ '^\*{1,4}[0-9]{4}$');

ALTER TABLE public.staged_bank_transactions
    DROP CONSTRAINT IF EXISTS chk_staged_tx_card_mask_format;
ALTER TABLE public.staged_bank_transactions
    ADD CONSTRAINT chk_staged_tx_card_mask_format
    CHECK (card_mask IS NULL OR card_mask ~ '^\*{1,4}[0-9]{4}$');

-- Pin explicit search_path on card_mask immutability trigger function
ALTER FUNCTION public.trg_enforce_bank_tx_card_mask_immutability()
    SET search_path = pg_catalog, public, pg_temp;
