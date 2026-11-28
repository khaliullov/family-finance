-- Migration 000018: Account-Consistent Fingerprint Alias FK, Card Mask Evidence, and Downgrade Audit Safety
-- 1. Verify no existing cross-account rows violate account consistency in bank_transaction_fingerprint_aliases (fail-closed)
-- 2. Replace 2-column FK on bank_transaction_fingerprint_aliases with 3-column composite FK (family_id, account_id, bank_transaction_id)
-- 3. Add immutable card_mask column to bank_transactions for card-aware settlement matching
-- 4. Durably preserve release_pending and cancellation_update user decisions in append-only audit_logs
-- 5. Provide explicit, admin-only, acknowledged archival routine for intentional downgrade procedures

-- 1. Diagnostic fail-closed pre-check: refuse to migrate if existing data has cross-account aliases
-- Diagnostic query for operators if this check triggers:
--   SELECT fa.id, fa.family_id, fa.account_id AS alias_account_id, bt.account_id AS tx_account_id,
--          fa.bank_transaction_id, fa.fingerprint_hash, fa.alias_type
--   FROM public.bank_transaction_fingerprint_aliases fa
--   JOIN public.bank_transactions bt
--     ON bt.family_id = fa.family_id AND bt.id = fa.bank_transaction_id
--   WHERE fa.account_id IS DISTINCT FROM bt.account_id;
DO $$
DECLARE
    v_mismatched_count INT;
BEGIN
    SELECT COUNT(*) INTO v_mismatched_count
    FROM public.bank_transaction_fingerprint_aliases fa
    JOIN public.bank_transactions bt
      ON bt.family_id = fa.family_id AND bt.id = fa.bank_transaction_id
    WHERE fa.account_id IS DISTINCT FROM bt.account_id;

    IF v_mismatched_count > 0 THEN
        RAISE EXCEPTION 'Cannot apply migration 000018: % cross-account row(s) exist in bank_transaction_fingerprint_aliases where alias account_id differs from bank_transactions.account_id. Inspect and remediate manually before migrating.', v_mismatched_count;
    END IF;
END $$;

-- 2. Enforce 3-column composite FK (family_id, account_id, bank_transaction_id) -> bank_transactions(family_id, account_id, id)
-- Relies on uq_bank_transactions_tenant_account UNIQUE (family_id, account_id, id) established in migration 000013.
ALTER TABLE public.bank_transaction_fingerprint_aliases
    DROP CONSTRAINT IF EXISTS fk_bt_fingerprint_aliases_tx;

ALTER TABLE public.bank_transaction_fingerprint_aliases
    ADD CONSTRAINT fk_bt_fingerprint_aliases_tx
    FOREIGN KEY (family_id, account_id, bank_transaction_id)
    REFERENCES public.bank_transactions(family_id, account_id, id)
    ON DELETE CASCADE;

-- Ensure Forced RLS and role grants remain explicitly intact
ALTER TABLE public.bank_transaction_fingerprint_aliases ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.bank_transaction_fingerprint_aliases FORCE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.bank_transaction_fingerprint_aliases TO family_app, family_worker;

-- 3. Add nullable immutable card_mask column to bank_transactions for statement card-mask evidence
ALTER TABLE public.bank_transactions
    ADD COLUMN IF NOT EXISTS card_mask VARCHAR(20);

CREATE OR REPLACE FUNCTION public.trg_enforce_bank_tx_card_mask_immutability()
RETURNS TRIGGER AS $$
BEGIN
    IF OLD.card_mask IS DISTINCT FROM NEW.card_mask THEN
        RAISE EXCEPTION 'Bank evidence immutability violation: card_mask on transaction % cannot be modified', OLD.id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_immutability_bank_tx_card_mask ON public.bank_transactions;
CREATE TRIGGER trg_immutability_bank_tx_card_mask
BEFORE UPDATE OF card_mask ON public.bank_transactions
FOR EACH ROW EXECUTE FUNCTION public.trg_enforce_bank_tx_card_mask_immutability();

-- 4. Durable append-only audit preservation of release_pending & cancellation_update user decisions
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

DROP TRIGGER IF EXISTS trg_staged_tx_preserve_cancellation_decisions ON public.staged_bank_transactions;
CREATE TRIGGER trg_staged_tx_preserve_cancellation_decisions
AFTER INSERT OR UPDATE ON public.staged_bank_transactions
FOR EACH ROW EXECUTE FUNCTION public.trg_record_staged_cancellation_decision();

-- Backfill existing historical and active release_pending / cancellation_update decisions into append-only audit_logs
INSERT INTO public.audit_logs (
    family_id, user_id, entity_type, entity_id, action, old_values, new_values, created_at
)
SELECT
    s.family_id,
    NULL,
    'staged_bank_transaction',
    s.id,
    'cancellation_decision_recorded',
    NULL,
    jsonb_build_object(
        'batch_id', s.batch_id,
        'account_id', s.account_id,
        'row_index', s.row_index,
        'duplicate_status', s.duplicate_status,
        'resolution_action', s.resolution_action,
        'matched_existing_tx_id', s.matched_existing_tx_id,
        'backfilled_by_migration', '000018'
    ),
    s.created_at
FROM public.staged_bank_transactions s
WHERE (s.resolution_action = 'release_pending' OR s.duplicate_status = 'cancellation_update')
  AND NOT EXISTS (
      SELECT 1 FROM public.audit_logs al
      WHERE al.family_id = s.family_id
        AND al.entity_type = 'staged_bank_transaction'
        AND al.entity_id = s.id
        AND al.action = 'cancellation_decision_recorded'
  );

-- 5. Explicit, separate, admin-only, auditable archival procedure for intentional downgrade to v15/v16.
-- NOT invoked by default migration downgrade. Requires exact operator acknowledgement string.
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

    -- Refuse to archive while any active (unpromoted/uncancelled) batch relies on cancellation_update or release_pending
    SELECT COUNT(*) INTO v_active_count
    FROM public.staged_bank_transactions s
    JOIN public.statement_import_batches b ON b.id = s.batch_id
    WHERE b.status IN ('uploaded', 'parsing', 'staged', 'approved', 'promoting')
      AND (s.resolution_action = 'release_pending' OR s.duplicate_status = 'cancellation_update');

    IF v_active_count > 0 THEN
        RAISE EXCEPTION 'Cannot archive cancellation decisions: % row(s) belong to active batches. Promote or cancel all active batches first.', v_active_count;
    END IF;

    -- 1. Durably archive every affected historical row into append-only audit_logs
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

    -- 2. Transition archived historical rows to v15-compatible values inside the same atomic transaction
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
