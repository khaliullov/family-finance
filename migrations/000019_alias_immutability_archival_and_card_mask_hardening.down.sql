-- Migration 000019 Down: Revert Stage 6B.9 hardening back to Migration 000018 schema state.
--
-- OPERATIONAL NOTE ON FURTHER DOWNGRADE (v18 -> v17):
-- Migration 000019 down cleanly reverts the constraints, triggers, RLS policies, and grants introduced in 000019
-- without altering any data. Be aware that a subsequent downgrade from v18 to v17 executes
-- 000018_fingerprint_alias_fk_and_downgrade_safety.down.sql, which drops public.bank_transactions.card_mask.
-- Any card_mask evidence recorded on bank_transactions that is not also linked via bank_transactions.card_id -> cards.masked_pan
-- is permanently lost on a v18 -> v17 downgrade; export bank_transactions(id, family_id, account_id, card_mask) first if needed.

-- 1. Revert card_mask CHECK constraints and trigger search_path
ALTER FUNCTION public.trg_enforce_bank_tx_card_mask_immutability() RESET search_path;

ALTER TABLE public.staged_bank_transactions
    DROP CONSTRAINT IF EXISTS chk_staged_tx_card_mask_format;

ALTER TABLE public.bank_transactions
    DROP CONSTRAINT IF EXISTS chk_bank_tx_card_mask_format;

-- 2. Restore Migration 000018 definitions of trg_record_staged_cancellation_decision and archive_staged_cancellation_decisions_for_downgrade
CREATE OR REPLACE FUNCTION public.trg_record_staged_cancellation_decision()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_user_id UUID;
    v_valid_user_id UUID;
    v_old_json JSONB;
    v_new_json JSONB;
BEGIN
    IF (NEW.resolution_action = 'release_pending' OR NEW.duplicate_status = 'cancellation_update') THEN
        IF TG_OP = 'INSERT' OR
           OLD.resolution_action IS DISTINCT FROM NEW.resolution_action OR
           OLD.duplicate_status IS DISTINCT FROM NEW.duplicate_status OR
           OLD.matched_existing_tx_id IS DISTINCT FROM NEW.matched_existing_tx_id THEN

            v_user_id := NULLIF(current_setting('app.current_user_id', true), '')::UUID;
            IF v_user_id IS NOT NULL THEN
                SELECT id INTO v_valid_user_id FROM public.users WHERE id = v_user_id;
            END IF;

            IF TG_OP = 'UPDATE' THEN
                v_old_json := jsonb_build_object(
                    'duplicate_status', OLD.duplicate_status,
                    'resolution_action', OLD.resolution_action,
                    'matched_existing_tx_id', OLD.matched_existing_tx_id
                );
            END IF;

            v_new_json := jsonb_build_object(
                'batch_id', NEW.batch_id,
                'account_id', NEW.account_id,
                'row_index', NEW.row_index,
                'duplicate_status', NEW.duplicate_status,
                'resolution_action', NEW.resolution_action,
                'matched_existing_tx_id', NEW.matched_existing_tx_id
            );

            INSERT INTO public.audit_logs (
                family_id, user_id, entity_type, entity_id, action, old_values, new_values
            ) VALUES (
                NEW.family_id, v_valid_user_id, 'staged_bank_transaction', NEW.id,
                'cancellation_decision_recorded', v_old_json, v_new_json
            );
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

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
    v_archived_count INT;
    c_required_ack CONSTANT TEXT := 'I ACKNOWLEDGE PERMANENT REWRITE OF HISTORICAL STAGED CANCELLATION DECISIONS';
BEGIN
    IF CURRENT_USER NOT IN ('family_admin', 'postgres') THEN
        RAISE EXCEPTION 'Permission denied: archive_staged_cancellation_decisions_for_downgrade may only be executed by family_admin or postgres, not %', CURRENT_USER;
    END IF;

    IF p_operator_acknowledgement IS DISTINCT FROM c_required_ack THEN
        RAISE EXCEPTION 'Operator acknowledgement mismatch. Expected exact phrase: %', c_required_ack;
    END IF;

    SELECT COUNT(*) INTO v_active_count
    FROM public.staged_bank_transactions s
    JOIN public.statement_import_batches b ON b.id = s.batch_id
    WHERE b.status IN ('uploaded', 'parsing', 'staged', 'approved', 'promoting')
      AND (s.resolution_action = 'release_pending' OR s.duplicate_status = 'cancellation_update');

    IF v_active_count > 0 THEN
        RAISE EXCEPTION 'Cannot archive cancellation decisions: % row(s) belong to active batches. Promote or cancel all active batches first.', v_active_count;
    END IF;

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
            'mapped_duplicate_status', CASE WHEN s.duplicate_status = 'cancellation_update' THEN 'confirmed_duplicate' ELSE s.duplicate_status END,
            'mapped_resolution_action', CASE WHEN s.resolution_action = 'release_pending' THEN 'skip_cancelled' ELSE s.resolution_action END
        )
    FROM public.staged_bank_transactions s
    JOIN public.statement_import_batches b ON b.id = s.batch_id
    WHERE s.resolution_action = 'release_pending'
       OR s.duplicate_status = 'cancellation_update';

    GET DIAGNOSTICS v_archived_count = ROW_COUNT;

    IF v_archived_count > 0 THEN
        ALTER TABLE public.staged_bank_transactions DISABLE TRIGGER trg_staged_tx_lifecycle;

        UPDATE public.staged_bank_transactions
        SET resolution_action = CASE WHEN resolution_action = 'release_pending' THEN 'skip_cancelled' ELSE resolution_action END,
            duplicate_status = CASE WHEN duplicate_status = 'cancellation_update' THEN 'confirmed_duplicate' ELSE duplicate_status END
        WHERE resolution_action = 'release_pending'
           OR duplicate_status = 'cancellation_update';

        ALTER TABLE public.staged_bank_transactions ENABLE TRIGGER trg_staged_tx_lifecycle;
    END IF;

    RETURN v_archived_count;
END;
$$;

REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM family_app, family_worker;

-- 3. Revert bank_transaction_fingerprint_aliases triggers, policies, and grants back to v18
DROP TRIGGER IF EXISTS trg_audit_bt_fingerprint_manual_alias ON public.bank_transaction_fingerprint_aliases;
DROP FUNCTION IF EXISTS public.trg_audit_bt_manual_alias();

DROP TRIGGER IF EXISTS trg_immutability_bt_fingerprint_aliases ON public.bank_transaction_fingerprint_aliases;

DROP TRIGGER IF EXISTS trg_append_only_bt_fingerprint_aliases ON public.bank_transaction_fingerprint_aliases;
DROP FUNCTION IF EXISTS public.trg_enforce_fingerprint_aliases_append_only();

DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_select ON public.bank_transaction_fingerprint_aliases;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_insert ON public.bank_transaction_fingerprint_aliases;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_all ON public.bank_transaction_fingerprint_aliases;

CREATE POLICY rls_bt_fingerprint_aliases_all
    ON public.bank_transaction_fingerprint_aliases
    TO family_app, family_worker
    USING (family_id = get_current_family_id())
    WITH CHECK (family_id = get_current_family_id());

GRANT SELECT, INSERT, UPDATE, DELETE ON public.bank_transaction_fingerprint_aliases TO family_app, family_worker;
