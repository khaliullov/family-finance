-- Migration 000022 Down: Restore v21 GUC-based pre-mutation trigger and drop internal audit_prev_* columns.
-- Non-destructive: no financial or audit_logs records are modified or dropped.

CREATE OR REPLACE FUNCTION public.trg_capture_batch_pre_mutation_state()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF OLD.batch_revision IS DISTINCT FROM NEW.batch_revision OR
       OLD.approved_batch_revision IS DISTINCT FROM NEW.approved_batch_revision OR
       OLD.status IS DISTINCT FROM NEW.status THEN
        PERFORM pg_catalog.set_config('app.batch_pre_state_id', OLD.id::TEXT, true);
        PERFORM pg_catalog.set_config('app.batch_pre_revision', COALESCE(OLD.batch_revision::TEXT, ''), true);
        PERFORM pg_catalog.set_config('app.batch_pre_approved_revision', COALESCE(OLD.approved_batch_revision::TEXT, ''), true);
        PERFORM pg_catalog.set_config('app.batch_pre_status', COALESCE(OLD.status, ''), true);
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_statement_batch_capture_pre_mutation_state ON public.statement_import_batches;
CREATE TRIGGER trg_statement_batch_capture_pre_mutation_state
BEFORE UPDATE ON public.statement_import_batches
FOR EACH ROW EXECUTE FUNCTION public.trg_capture_batch_pre_mutation_state();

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
    v_old_batch_revision INT;
    v_old_approved_batch_revision INT;
    v_old_batch_status VARCHAR(20);
    v_pre_batch_id TEXT;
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
        SELECT fm.user_id INTO v_valid_user_id
        FROM public.family_members fm
        WHERE fm.family_id = NEW.family_id
          AND fm.user_id = v_user_id;

        IF v_valid_user_id IS NULL AND CURRENT_USER NOT IN ('family_admin', 'postgres') THEN
            RAISE EXCEPTION 'Audit actor security violation: user % is not a member of family %', v_user_id, NEW.family_id;
        END IF;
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
        v_pre_batch_id := NULLIF(current_setting('app.batch_pre_state_id', true), '');
        IF v_pre_batch_id = NEW.batch_id::TEXT THEN
            v_old_batch_revision := NULLIF(current_setting('app.batch_pre_revision', true), '')::INT;
            v_old_approved_batch_revision := NULLIF(current_setting('app.batch_pre_approved_revision', true), '')::INT;
            v_old_batch_status := NULLIF(current_setting('app.batch_pre_status', true), '');
        ELSE
            v_old_batch_revision := v_batch_revision;
            v_old_approved_batch_revision := v_approved_batch_revision;
            v_old_batch_status := v_batch_status;
        END IF;

        v_old_json := jsonb_build_object(
            'duplicate_status', OLD.duplicate_status,
            'resolution_action', OLD.resolution_action,
            'matched_existing_tx_id', OLD.matched_existing_tx_id,
            'batch_revision', v_old_batch_revision,
            'approved_batch_revision', v_old_approved_batch_revision,
            'batch_status', v_old_batch_status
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

ALTER TABLE public.statement_import_batches
    DROP COLUMN IF EXISTS audit_prev_status,
    DROP COLUMN IF EXISTS audit_prev_approved_batch_revision,
    DROP COLUMN IF EXISTS audit_prev_batch_revision,
    DROP COLUMN IF EXISTS audit_prev_txid;
