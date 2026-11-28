-- Migration 000020: Admin Role Governance, Family-Scoped Audit Actor Validation, and Card Masked PAN Enforcement
-- Remediates Stage 6B.10 findings FINDING-6B10-003, FINDING-6B10-004 (actor validation), and FINDING-6B10-006 (cards.masked_pan).
--
-- Administration Model (Explicit, Least-Privilege, NOBYPASSRLS):
--   - `family_admin` (NOSUPERUSER, NOCREATEDB, NOCREATEROLE, NOBYPASSRLS) is the designated schema owner and
--     maintenance/archival administrator for this database.
--   - `FORCE ROW LEVEL SECURITY` remains strictly enabled on all tenant tables. Rather than granting BYPASSRLS,
--     `family_admin` receives explicit, narrowly scoped RLS policies ONLY on the tables required for:
--       (a) acknowledged downgrade archival (`statement_import_batches` SELECT, `staged_bank_transactions` SELECT/UPDATE,
--           `audit_logs` SELECT/INSERT, `family_members` SELECT), and
--       (b) governed `manual_alias` administration (`bank_transaction_fingerprint_aliases` SELECT/INSERT/DELETE,
--           with UPDATE strictly forbidden by `trg_append_only_bt_fingerprint_aliases` for ALL roles including postgres).
--   - Runtime roles (`family_app`, `family_worker`, `family_auth_definer`, `family_auth_verifier`,
--     `family_queue_definer`) gain ZERO additional privileges and remain strictly isolated by tenant RLS.

-- =============================================================================
-- 1. FINDING-6B10-003: Align family_admin ownership, grants, function ACL, and scoped RLS
-- =============================================================================

-- Align table ownership of bank_transaction_fingerprint_aliases with all other public tables (family_admin)
ALTER TABLE public.bank_transaction_fingerprint_aliases OWNER TO family_admin;

-- Explicit least-privilege table grants on bank_transaction_fingerprint_aliases
REVOKE ALL ON public.bank_transaction_fingerprint_aliases FROM family_admin;
GRANT SELECT, INSERT, DELETE ON public.bank_transaction_fingerprint_aliases TO family_admin;
REVOKE UPDATE, DELETE ON public.bank_transaction_fingerprint_aliases FROM family_app, family_worker;
GRANT SELECT, INSERT ON public.bank_transaction_fingerprint_aliases TO family_app, family_worker;

-- Re-assert FORCE ROW LEVEL SECURITY
ALTER TABLE public.bank_transaction_fingerprint_aliases ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.bank_transaction_fingerprint_aliases FORCE ROW LEVEL SECURITY;

-- Narrowly scoped RLS policies for family_admin on bank_transaction_fingerprint_aliases (no UPDATE policy)
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_admin_select ON public.bank_transaction_fingerprint_aliases;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_admin_insert ON public.bank_transaction_fingerprint_aliases;
DROP POLICY IF EXISTS rls_bt_fingerprint_aliases_admin_delete ON public.bank_transaction_fingerprint_aliases;

CREATE POLICY rls_bt_fingerprint_aliases_admin_select
    ON public.bank_transaction_fingerprint_aliases
    FOR SELECT
    TO family_admin
    USING (true);

CREATE POLICY rls_bt_fingerprint_aliases_admin_insert
    ON public.bank_transaction_fingerprint_aliases
    FOR INSERT
    TO family_admin
    WITH CHECK (true);

CREATE POLICY rls_bt_fingerprint_aliases_admin_delete
    ON public.bank_transaction_fingerprint_aliases
    FOR DELETE
    TO family_admin
    USING (true);

-- Narrowly scoped RLS policies for family_admin on archival & audit tables
DROP POLICY IF EXISTS rls_statement_batches_admin_select ON public.statement_import_batches;
CREATE POLICY rls_statement_batches_admin_select
    ON public.statement_import_batches
    FOR SELECT
    TO family_admin
    USING (true);

DROP POLICY IF EXISTS rls_staged_tx_admin_select ON public.staged_bank_transactions;
CREATE POLICY rls_staged_tx_admin_select
    ON public.staged_bank_transactions
    FOR SELECT
    TO family_admin
    USING (true);

DROP POLICY IF EXISTS rls_staged_tx_admin_update ON public.staged_bank_transactions;
CREATE POLICY rls_staged_tx_admin_update
    ON public.staged_bank_transactions
    FOR UPDATE
    TO family_admin
    USING (true)
    WITH CHECK (true);

DROP POLICY IF EXISTS rls_audit_logs_admin_select ON public.audit_logs;
CREATE POLICY rls_audit_logs_admin_select
    ON public.audit_logs
    FOR SELECT
    TO family_admin
    USING (true);

DROP POLICY IF EXISTS rls_audit_logs_admin_insert ON public.audit_logs;
CREATE POLICY rls_audit_logs_admin_insert
    ON public.audit_logs
    FOR INSERT
    TO family_admin
    WITH CHECK (true);

DROP POLICY IF EXISTS rls_family_members_admin_select ON public.family_members;
CREATE POLICY rls_family_members_admin_select
    ON public.family_members
    FOR SELECT
    TO family_admin
    USING (true);

-- Grant EXECUTE & ownership of archive_staged_cancellation_decisions_for_downgrade to family_admin
ALTER FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) FROM family_app, family_worker, family_auth_definer, family_auth_verifier, family_queue_definer;
GRANT EXECUTE ON FUNCTION public.archive_staged_cancellation_decisions_for_downgrade(TEXT) TO family_admin;

-- =============================================================================
-- 2. FINDING-6B10-004C: Family-scoped actor validation in audit triggers
-- =============================================================================
-- Policy for app.current_user_id validation:
--   - If app.current_user_id is unset/empty: attributed as NULL (system/admin action).
--   - If app.current_user_id is set: MUST exist in public.family_members for (NEW.family_id, user_id).
--   - If a runtime role (family_app, family_worker, etc.) supplies a cross-family or nonexistent
--     app.current_user_id, the trigger FAILS CLOSED with an explicit security exception.
--   - If an administrative role (family_admin, postgres) has an unverified/non-member session user_id,
--     actor attribution falls back safely to NULL (never attributing to an invalid/cross-family user).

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
        SELECT fm.user_id INTO v_valid_user_id
        FROM public.family_members fm
        WHERE fm.family_id = NEW.family_id
          AND fm.user_id = v_user_id;

        IF v_valid_user_id IS NULL AND CURRENT_USER NOT IN ('family_admin', 'postgres') THEN
            RAISE EXCEPTION 'Audit actor security violation: user % is not a member of family %', v_user_id, NEW.family_id;
        END IF;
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

-- =============================================================================
-- 3. FINDING-6B10-006C: Enforce masked_pan format on public.cards (fail-closed)
-- =============================================================================
-- Diagnostic query for operators if this check triggers (do NOT log raw PAN values):
--   SELECT id, family_id, account_id, length(masked_pan) AS pan_len
--   FROM public.cards
--   WHERE masked_pan IS NULL OR masked_pan !~ '^\*{1,4}[0-9]{4}$';
DO $$
DECLARE
    v_bad_cards INT;
BEGIN
    SELECT COUNT(*) INTO v_bad_cards
    FROM public.cards
    WHERE masked_pan IS NULL OR masked_pan !~ '^\*{1,4}[0-9]{4}$';

    IF v_bad_cards > 0 THEN
        RAISE EXCEPTION 'Cannot apply migration 000020: found % row(s) in public.cards with invalid masked_pan format (expected ^\*{1,4}[0-9]{4}$). Inspect and remediate raw/malformed PAN values before migrating.', v_bad_cards;
    END IF;
END $$;

ALTER TABLE public.cards
    DROP CONSTRAINT IF EXISTS chk_cards_masked_pan_format;
ALTER TABLE public.cards
    ADD CONSTRAINT chk_cards_masked_pan_format
    CHECK (masked_pan ~ '^\*{1,4}[0-9]{4}$');
