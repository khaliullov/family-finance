-- Migration 000022: Unforgeable Per-Batch Transaction-Scoped Pre-Mutation Audit Snapshots
-- Remediates Stage 6B.14 finding FINDING-6B14-001.
--
-- Problem solved:
--   Migration 000021 stored pre-mutation batch metadata in session/transaction custom GUCs
--   (app.batch_pre_*), which any runtime role (such as family_app) could forge via set_config(),
--   poison across transactions via is_local=false, or clobber when modifying multiple batches or
--   executing multiple batch updates within a single transaction.
--
-- Fix:
--   1. Add internal per-batch snapshot columns (audit_prev_txid xid8, audit_prev_batch_revision,
--      audit_prev_approved_batch_revision, audit_prev_status) on public.statement_import_batches.
--   2. Enforce via BEFORE INSERT OR UPDATE trigger trg_capture_batch_pre_mutation_state
--      (SECURITY INVOKER, pinned search_path) that:
--        - Callers cannot directly initialize or tamper with audit_prev_* columns (fail-closed exception).
--        - On the first mutation to (batch_revision, approved_batch_revision, status) for a batch
--          within a transaction (audit_prev_txid IS DISTINCT FROM pg_current_xact_id()), the trigger
--          atomically snapshots the transaction-initial OLD state and stamps pg_current_xact_id().
--        - Subsequent updates to the same batch within the same transaction preserve the initial
--          transaction snapshot, while updates to other batches maintain independent per-row snapshots
--          and automatically obey PostgreSQL MVCC savepoint/rollback semantics.
--   3. Update trg_record_staged_cancellation_decision() to read old_values exclusively from
--      statement_import_batches.audit_prev_* when audit_prev_txid = pg_current_xact_id(),
--      completely eliminating trust in app.batch_pre_* GUCs.

ALTER TABLE public.statement_import_batches
    ADD COLUMN IF NOT EXISTS audit_prev_txid xid8,
    ADD COLUMN IF NOT EXISTS audit_prev_batch_revision INT,
    ADD COLUMN IF NOT EXISTS audit_prev_approved_batch_revision INT,
    ADD COLUMN IF NOT EXISTS audit_prev_status VARCHAR(30);

CREATE OR REPLACE FUNCTION public.trg_capture_batch_pre_mutation_state()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_cur_txid xid8;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.audit_prev_txid IS NOT NULL OR
           NEW.audit_prev_batch_revision IS NOT NULL OR
           NEW.audit_prev_approved_batch_revision IS NOT NULL OR
           NEW.audit_prev_status IS NOT NULL THEN
            RAISE EXCEPTION 'Direct initialization of internal batch audit snapshot columns is prohibited';
        END IF;
        RETURN NEW;
    END IF;

    -- TG_OP = 'UPDATE': reject any caller attempt to directly tamper with audit_prev_* columns
    IF NEW.audit_prev_txid IS DISTINCT FROM OLD.audit_prev_txid OR
       NEW.audit_prev_batch_revision IS DISTINCT FROM OLD.audit_prev_batch_revision OR
       NEW.audit_prev_approved_batch_revision IS DISTINCT FROM OLD.audit_prev_approved_batch_revision OR
       NEW.audit_prev_status IS DISTINCT FROM OLD.audit_prev_status THEN
        RAISE EXCEPTION 'Direct modification of internal batch audit snapshot columns is prohibited';
    END IF;

    IF OLD.batch_revision IS DISTINCT FROM NEW.batch_revision OR
       OLD.approved_batch_revision IS DISTINCT FROM NEW.approved_batch_revision OR
       OLD.status IS DISTINCT FROM NEW.status THEN
        v_cur_txid := pg_catalog.pg_current_xact_id();
        IF OLD.audit_prev_txid IS DISTINCT FROM v_cur_txid THEN
            NEW.audit_prev_txid := v_cur_txid;
            NEW.audit_prev_batch_revision := OLD.batch_revision;
            NEW.audit_prev_approved_batch_revision := OLD.approved_batch_revision;
            NEW.audit_prev_status := OLD.status;
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_statement_batch_capture_pre_mutation_state ON public.statement_import_batches;
CREATE TRIGGER trg_statement_batch_capture_pre_mutation_state
BEFORE INSERT OR UPDATE ON public.statement_import_batches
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
    v_batch_status VARCHAR(30);
    v_prev_txid xid8;
    v_prev_batch_revision INT;
    v_prev_approved_batch_revision INT;
    v_prev_batch_status VARCHAR(30);
    v_old_batch_revision INT;
    v_old_approved_batch_revision INT;
    v_old_batch_status VARCHAR(30);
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

    SELECT b.batch_revision, b.approved_batch_revision, b.status,
           b.audit_prev_txid, b.audit_prev_batch_revision, b.audit_prev_approved_batch_revision, b.audit_prev_status
    INTO v_batch_revision, v_approved_batch_revision, v_batch_status,
         v_prev_txid, v_prev_batch_revision, v_prev_approved_batch_revision, v_prev_batch_status
    FROM public.statement_import_batches b
    WHERE b.family_id = NEW.family_id AND b.id = NEW.batch_id;

    IF v_is_new_cancel THEN
        v_action := 'cancellation_decision_recorded';
    ELSE
        v_action := 'cancellation_decision_changed';
    END IF;

    IF TG_OP = 'UPDATE' THEN
        IF v_prev_txid IS NOT DISTINCT FROM pg_catalog.pg_current_xact_id() THEN
            v_old_batch_revision := v_prev_batch_revision;
            v_old_approved_batch_revision := v_prev_approved_batch_revision;
            v_old_batch_status := v_prev_batch_status;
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
