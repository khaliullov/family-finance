-- Migration 000020 Down: Revert Stage 6B.11 admin RLS/ACL, family-scoped actor validation, and cards.masked_pan format constraint back to v19.
-- Non-destructive: no financial or audit data is modified or dropped.

-- 1. Drop cards.masked_pan format CHECK constraint
ALTER TABLE public.cards
    DROP CONSTRAINT IF EXISTS chk_cards_masked_pan_format;

-- 2. Restore v19 definitions of trg_record_staged_cancellation_decision and trg_audit_bt_manual_alias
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

-- 3. Drop family_admin RLS policies and revert archival function / alias table privileges to v19
DROP POLICY IF EXISTS rls_family_members_admin_select ON public.family_members;
DROP POLICY IF EXISTS rls_audit_logs_admin_insert ON public.audit_logs;
DROP POLICY IF EXISTS rls_audit_logs_admin_select ON public.audit_logs;
DROP POLICY IF EXISTS rls_staged_tx_admin_update ON public.staged_bank_transactions;
DROP POLICY IF EXISTS rls_staged_tx_admin_select ON public.staged_bank_transactions;
DROP POLICY IF EXISTS rls_statement_batches_admin_select ON public.statement_import_batches;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_admin_delete ON public.bank_transaction_fingerprint_aliases;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_admin_insert ON public.bank_transaction_fingerprint_aliases;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_admin_select ON public.bank_transaction_fingerprint_aliases;

DO $$
BEGIN
    IF CURRENT_USER = 'postgres' THEN
        ALTER FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) OWNER TO postgres;
        ALTER TABLE public.bank_transaction_fingerprint_aliases OWNER TO postgres;
        REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM family_admin;
        REVOKE ALL ON public.bank_transaction_fingerprint_aliases FROM family_admin;
    END IF;
END $$;

REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM family_app, family_worker;
REVOKE UPDATE, DELETE ON public.bank_transaction_fingerprint_aliases FROM family_app, family_worker;
GRANT SELECT, INSERT ON public.bank_transaction_fingerprint_aliases TO family_app, family_worker;
