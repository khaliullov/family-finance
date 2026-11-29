-- Migration 000024: Unforgeable DB-Enforced Manual Lifecycle Overrides
-- Remediates Stage 6B.20 finding FINDING-6B20-001.
--
-- Problem solved:
--   Stage 6B.19 authorized manual lifecycle overrides by querying public.audit_logs via SELECT EXISTS.
--   Because family_app and family_worker hold INSERT on public.audit_logs, runtime SQL could forge
--   an override record, replay a revoked historical override via ResolveStagedTransaction, collide
--   pipe-delimited digests, omit tenant/batch/operation_type fields, or override hard financial
--   invariants (original currency mismatch / sign flip).
--
-- Fix:
--   1. Add DB-enforced row_revision column to public.staged_bank_transactions maintained exclusively
--      by a BEFORE INSERT OR UPDATE trigger (direct caller tampering prohibited).
--   2. Create restricted table public.staged_lifecycle_overrides owned by family_admin (NOT runtime
--      roles family_app or family_worker) with RLS + FORCE RLS and ZERO INSERT/UPDATE/DELETE grants
--      to family_app or family_worker.
--   3. Provide canonical length-prefixed SHA-256 digest functions (pg_catalog.sha256) matching Go
--      length-prefixed encoding byte-for-byte with zero delimiter collision possibility.
--   4. Provide AFTER UPDATE SECURITY DEFINER trigger on public.staged_bank_transactions that
--      automatically and permanently revokes any active override whenever any identity, financial,
--      or resolution column of the staged row changes.
--   5. Provide SECURITY DEFINER routines (owned by family_admin, pinned search_path, REVOKE ALL
--      FROM PUBLIC, GRANT EXECUTE ONLY to family_app — NOT family_worker):
--        - public.record_staged_lifecycle_override(...): validates authenticated active family
--          member (role IN ('owner','partner') matching app.current_user_id), non-empty reason,
--          hard financial invariants (account currency, original currency, signs, zero/non-zero,
--          non-conflicting external_id, lifecycle compatibility, intra-batch exclusivity),
--          atomically increments batch_revision + row_revision, revokes prior overrides, records
--          the revision-and-digest-bound override, and emits an audit event.
--        - public.consume_staged_lifecycle_override(...): verifies promoting batch state,
--          exact batch_revision + staged_row_revision + operation_type + live digests + active
--          actor authority + hard financial invariants, and atomically consumes the override once
--          (consumed_at = NOW()).
--   6. Historical audit_logs rows are NEVER migrated or trusted as override authorization.

ALTER TABLE public.staged_bank_transactions
    ADD COLUMN IF NOT EXISTS row_revision INT NOT NULL DEFAULT 1 CHECK (row_revision >= 1);

CREATE TABLE public.staged_lifecycle_overrides (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    family_id UUID NOT NULL REFERENCES public.families(id) ON DELETE CASCADE,
    account_id UUID NOT NULL,
    batch_id UUID NOT NULL,
    staged_row_id UUID NOT NULL,
    target_tx_id UUID NOT NULL,
    resolution_action VARCHAR(30) NOT NULL CHECK (resolution_action IN ('apply_settlement', 'release_pending')),
    operation_type VARCHAR(30) NOT NULL,
    batch_revision INT NOT NULL CHECK (batch_revision >= 1),
    staged_row_revision INT NOT NULL CHECK (staged_row_revision >= 1),
    staged_identity_digest VARCHAR(64) NOT NULL CHECK (staged_identity_digest ~ '^[0-9a-f]{64}$'),
    target_identity_digest VARCHAR(64) NOT NULL CHECK (target_identity_digest ~ '^[0-9a-f]{64}$'),
    actor_user_id UUID NOT NULL,
    reason TEXT NOT NULL CHECK (length(trim(reason)) > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    consumed_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    revocation_reason TEXT,
    CONSTRAINT fk_slo_batch_account
        FOREIGN KEY (family_id, batch_id, account_id)
        REFERENCES public.statement_import_batches(family_id, id, account_id) ON DELETE CASCADE,
    CONSTRAINT fk_slo_staged_row
        FOREIGN KEY (family_id, staged_row_id)
        REFERENCES public.staged_bank_transactions(family_id, id) ON DELETE CASCADE,
    CONSTRAINT fk_slo_target_tx
        FOREIGN KEY (family_id, account_id, target_tx_id)
        REFERENCES public.bank_transactions(family_id, account_id, id) ON DELETE RESTRICT,
    CONSTRAINT fk_slo_actor_member
        FOREIGN KEY (family_id, actor_user_id)
        REFERENCES public.family_members(family_id, user_id) ON DELETE RESTRICT,
    CONSTRAINT chk_slo_single_terminal
        CHECK (NOT (consumed_at IS NOT NULL AND revoked_at IS NOT NULL))
);

CREATE UNIQUE INDEX uq_slo_one_active_per_staged_row
    ON public.staged_lifecycle_overrides (family_id, staged_row_id)
    WHERE consumed_at IS NULL AND revoked_at IS NULL;

CREATE INDEX idx_slo_batch_lookup
    ON public.staged_lifecycle_overrides (family_id, batch_id, staged_row_id);

ALTER TABLE public.staged_lifecycle_overrides OWNER TO family_admin;

REVOKE ALL ON TABLE public.staged_lifecycle_overrides FROM PUBLIC, family_app, family_worker;
GRANT SELECT ON TABLE public.staged_lifecycle_overrides TO family_app;

ALTER TABLE public.staged_lifecycle_overrides ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.staged_lifecycle_overrides FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS rls_slo_app_select ON public.staged_lifecycle_overrides;
CREATE POLICY rls_slo_app_select ON public.staged_lifecycle_overrides
    FOR SELECT TO family_app
    USING (family_id = public.get_current_family_id());

DROP POLICY IF EXISTS rls_slo_admin_all ON public.staged_lifecycle_overrides;
CREATE POLICY rls_slo_admin_all ON public.staged_lifecycle_overrides
    FOR ALL TO family_admin
    USING (true) WITH CHECK (true);

-- Narrowly scoped tenant-bound RLS policies required by family_admin SECURITY DEFINER override routines
-- (family_admin has NOBYPASSRLS and FORCE ROW LEVEL SECURITY remains strictly enforced on all tables).
DROP POLICY IF EXISTS rls_statement_batches_admin_update ON public.statement_import_batches;
CREATE POLICY rls_statement_batches_admin_update ON public.statement_import_batches
    FOR UPDATE TO family_admin
    USING (family_id = public.get_current_family_id())
    WITH CHECK (family_id = public.get_current_family_id());

DROP POLICY IF EXISTS rls_categories_admin_select ON public.categories;
CREATE POLICY rls_categories_admin_select ON public.categories
    FOR SELECT TO family_admin
    USING (family_id = public.get_current_family_id());

DROP POLICY IF EXISTS rls_bank_tx_admin_select ON public.bank_transactions;
CREATE POLICY rls_bank_tx_admin_select ON public.bank_transactions
    FOR SELECT TO family_admin
    USING (family_id = public.get_current_family_id());

DROP POLICY IF EXISTS rls_cards_admin_select ON public.cards;
CREATE POLICY rls_cards_admin_select ON public.cards
    FOR SELECT TO family_admin
    USING (family_id = public.get_current_family_id());

-- Canonical length-prefixed field encoder: "<utf8_byte_len>:<value>;" (provably collision-free)
CREATE OR REPLACE FUNCTION public.len_prefix_field(p_val TEXT)
RETURNS TEXT
LANGUAGE sql
IMMUTABLE
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT pg_catalog.octet_length(COALESCE(p_val, ''))::TEXT || ':' || COALESCE(p_val, '') || ';';
$$;

ALTER FUNCTION public.len_prefix_field(TEXT) OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.len_prefix_field(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.len_prefix_field(TEXT) TO family_app, family_worker;

-- Canonical length-prefixed SHA-256 digest over all identity-bearing staged row attributes.
CREATE OR REPLACE FUNCTION public.compute_staged_identity_digest(
    p_family_id UUID,
    p_account_id UUID,
    p_batch_id UUID,
    p_staged_row_id UUID,
    p_batch_revision INT,
    p_row_revision INT,
    p_operation_type TEXT,
    p_booking_status TEXT,
    p_amount_minor BIGINT,
    p_currency TEXT,
    p_account_amount_minor BIGINT,
    p_account_currency TEXT,
    p_source_external_id TEXT,
    p_card_mask TEXT,
    p_transaction_time TIMESTAMPTZ,
    p_settled_time TIMESTAMPTZ,
    p_raw_description TEXT,
    p_merchant_name TEXT,
    p_import_fingerprint TEXT
)
RETURNS VARCHAR(64)
LANGUAGE plpgsql
IMMUTABLE
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_tx_time TEXT;
    v_settled_time TEXT;
    v_payload TEXT;
BEGIN
    v_tx_time := pg_catalog.to_char(p_transaction_time AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"');
    IF p_settled_time IS NULL THEN
        v_settled_time := '';
    ELSE
        v_settled_time := pg_catalog.to_char(p_settled_time AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"');
    END IF;

    v_payload :=
        public.len_prefix_field(p_family_id::TEXT) ||
        public.len_prefix_field(p_account_id::TEXT) ||
        public.len_prefix_field(p_batch_id::TEXT) ||
        public.len_prefix_field(p_staged_row_id::TEXT) ||
        public.len_prefix_field(p_batch_revision::TEXT) ||
        public.len_prefix_field(p_row_revision::TEXT) ||
        public.len_prefix_field(pg_catalog.btrim(COALESCE(p_operation_type, ''))) ||
        public.len_prefix_field(pg_catalog.lower(pg_catalog.btrim(COALESCE(p_booking_status, '')))) ||
        public.len_prefix_field(p_amount_minor::TEXT) ||
        public.len_prefix_field(pg_catalog.upper(pg_catalog.btrim(COALESCE(p_currency, '')))) ||
        public.len_prefix_field(p_account_amount_minor::TEXT) ||
        public.len_prefix_field(pg_catalog.upper(pg_catalog.btrim(COALESCE(p_account_currency, '')))) ||
        public.len_prefix_field(pg_catalog.btrim(COALESCE(p_source_external_id, ''))) ||
        public.len_prefix_field(pg_catalog.btrim(COALESCE(p_card_mask, ''))) ||
        public.len_prefix_field(v_tx_time) ||
        public.len_prefix_field(v_settled_time) ||
        public.len_prefix_field(COALESCE(p_raw_description, '')) ||
        public.len_prefix_field(COALESCE(p_merchant_name, '')) ||
        public.len_prefix_field(COALESCE(p_import_fingerprint, ''));

    RETURN pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(v_payload, 'UTF8')), 'hex');
END;
$$;

ALTER FUNCTION public.compute_staged_identity_digest(
    UUID, UUID, UUID, UUID, INT, INT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TEXT, TEXT, TEXT
) OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.compute_staged_identity_digest(
    UUID, UUID, UUID, UUID, INT, INT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TEXT, TEXT, TEXT
) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.compute_staged_identity_digest(
    UUID, UUID, UUID, UUID, INT, INT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TEXT, TEXT, TEXT
) TO family_app, family_worker;

-- Canonical length-prefixed SHA-256 digest over all identity-bearing target bank_transaction attributes.
CREATE OR REPLACE FUNCTION public.compute_existing_tx_identity_digest(
    p_family_id UUID,
    p_account_id UUID,
    p_tx_id UUID,
    p_operation_type TEXT,
    p_external_id TEXT,
    p_card_mask TEXT,
    p_transaction_time TIMESTAMPTZ,
    p_amount_minor BIGINT,
    p_currency TEXT,
    p_account_amount_minor BIGINT,
    p_account_currency TEXT,
    p_raw_description TEXT,
    p_merchant_name TEXT,
    p_fingerprint_hash TEXT
)
RETURNS VARCHAR(64)
LANGUAGE plpgsql
IMMUTABLE
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_tx_time TEXT;
    v_payload TEXT;
BEGIN
    v_tx_time := pg_catalog.to_char(p_transaction_time AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"');

    v_payload :=
        public.len_prefix_field(p_family_id::TEXT) ||
        public.len_prefix_field(p_account_id::TEXT) ||
        public.len_prefix_field(p_tx_id::TEXT) ||
        public.len_prefix_field(pg_catalog.btrim(COALESCE(p_operation_type, ''))) ||
        public.len_prefix_field(pg_catalog.btrim(COALESCE(p_external_id, ''))) ||
        public.len_prefix_field(pg_catalog.btrim(COALESCE(p_card_mask, ''))) ||
        public.len_prefix_field(v_tx_time) ||
        public.len_prefix_field(p_amount_minor::TEXT) ||
        public.len_prefix_field(pg_catalog.upper(pg_catalog.btrim(COALESCE(p_currency, '')))) ||
        public.len_prefix_field(p_account_amount_minor::TEXT) ||
        public.len_prefix_field(pg_catalog.upper(pg_catalog.btrim(COALESCE(p_account_currency, '')))) ||
        public.len_prefix_field(COALESCE(p_raw_description, '')) ||
        public.len_prefix_field(COALESCE(p_merchant_name, '')) ||
        public.len_prefix_field(COALESCE(p_fingerprint_hash, ''));

    RETURN pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(v_payload, 'UTF8')), 'hex');
END;
$$;

ALTER FUNCTION public.compute_existing_tx_identity_digest(
    UUID, UUID, UUID, TEXT, TEXT, TEXT, TIMESTAMPTZ, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TEXT
) OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.compute_existing_tx_identity_digest(
    UUID, UUID, UUID, TEXT, TEXT, TEXT, TIMESTAMPTZ, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TEXT
) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.compute_existing_tx_identity_digest(
    UUID, UUID, UUID, TEXT, TEXT, TEXT, TIMESTAMPTZ, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TEXT
) TO family_app, family_worker;

-- Guard staged_bank_transactions.row_revision against direct tampering and auto-increment on every UPDATE.
CREATE OR REPLACE FUNCTION public.trg_staged_row_revision_guard()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.row_revision IS DISTINCT FROM 1 THEN
            RAISE EXCEPTION 'Direct initialization of staged row_revision is prohibited';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.row_revision IS DISTINCT FROM OLD.row_revision THEN
        RAISE EXCEPTION 'Direct modification of staged row_revision is prohibited';
    END IF;

    NEW.row_revision := OLD.row_revision + 1;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.trg_staged_row_revision_guard() OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.trg_staged_row_revision_guard() FROM PUBLIC;

DROP TRIGGER IF EXISTS trg_staged_tx_row_revision_guard ON public.staged_bank_transactions;
CREATE TRIGGER trg_staged_tx_row_revision_guard
BEFORE INSERT OR UPDATE ON public.staged_bank_transactions
FOR EACH ROW EXECUTE FUNCTION public.trg_staged_row_revision_guard();

-- Permanently revoke any active manual override whenever a staged row is subsequently modified.
CREATE OR REPLACE FUNCTION public.trg_invalidate_staged_lifecycle_override()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF OLD.category_id IS DISTINCT FROM NEW.category_id OR
       OLD.resolution_action IS DISTINCT FROM NEW.resolution_action OR
       OLD.matched_existing_tx_id IS DISTINCT FROM NEW.matched_existing_tx_id OR
       OLD.duplicate_status IS DISTINCT FROM NEW.duplicate_status OR
       OLD.operation_type IS DISTINCT FROM NEW.operation_type OR
       OLD.booking_status IS DISTINCT FROM NEW.booking_status OR
       OLD.amount_minor IS DISTINCT FROM NEW.amount_minor OR
       OLD.currency IS DISTINCT FROM NEW.currency OR
       OLD.account_amount_minor IS DISTINCT FROM NEW.account_amount_minor OR
       OLD.account_currency IS DISTINCT FROM NEW.account_currency OR
       OLD.source_external_id IS DISTINCT FROM NEW.source_external_id OR
       OLD.card_mask IS DISTINCT FROM NEW.card_mask OR
       OLD.transaction_time IS DISTINCT FROM NEW.transaction_time OR
       OLD.settled_time IS DISTINCT FROM NEW.settled_time OR
       OLD.raw_description IS DISTINCT FROM NEW.raw_description OR
       OLD.merchant_name IS DISTINCT FROM NEW.merchant_name OR
       OLD.import_fingerprint IS DISTINCT FROM NEW.import_fingerprint OR
       OLD.account_id IS DISTINCT FROM NEW.account_id OR
       OLD.batch_id IS DISTINCT FROM NEW.batch_id THEN
        UPDATE public.staged_lifecycle_overrides
        SET revoked_at = NOW(),
            revocation_reason = 'staged_row_modified'
        WHERE family_id = NEW.family_id
          AND staged_row_id = NEW.id
          AND consumed_at IS NULL
          AND revoked_at IS NULL
          AND staged_row_revision < NEW.row_revision;
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.trg_invalidate_staged_lifecycle_override() OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.trg_invalidate_staged_lifecycle_override() FROM PUBLIC;

DROP TRIGGER IF EXISTS trg_staged_tx_invalidate_lifecycle_override ON public.staged_bank_transactions;
CREATE TRIGGER trg_staged_tx_invalidate_lifecycle_override
AFTER UPDATE ON public.staged_bank_transactions
FOR EACH ROW EXECUTE FUNCTION public.trg_invalidate_staged_lifecycle_override();

-- SECURITY DEFINER routine: atomically validate, record, and bind an explicit manual lifecycle override.
-- Owned by family_admin (NOT runtime roles). EXECUTE granted ONLY to family_app (NOT PUBLIC, NOT family_worker).
CREATE OR REPLACE FUNCTION public.record_staged_lifecycle_override(
    p_family_id UUID,
    p_actor_user_id UUID,
    p_batch_id UUID,
    p_staged_row_id UUID,
    p_target_tx_id UUID,
    p_resolution_action VARCHAR,
    p_category_id UUID,
    p_operation_type VARCHAR,
    p_reason TEXT,
    p_expected_staged_digest VARCHAR DEFAULT NULL,
    p_expected_target_digest VARCHAR DEFAULT NULL
)
RETURNS UUID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_ctx_family_id UUID;
    v_ctx_user_id UUID;
    v_member_role VARCHAR(30);
    v_batch_status VARCHAR(30);
    v_batch_account_id UUID;
    v_new_batch_rev INT;
    v_staged RECORD;
    v_updated_staged RECORD;
    v_target RECORD;
    v_effective_op_type VARCHAR(30);
    v_dup_status VARCHAR(30);
    v_conflict_count INT;
    v_staged_digest VARCHAR(64);
    v_target_digest VARCHAR(64);
    v_override_id UUID;
    v_clean_reason TEXT;
BEGIN
    -- 1. Required parameter checks
    IF p_family_id IS NULL OR p_actor_user_id IS NULL OR p_batch_id IS NULL OR
       p_staged_row_id IS NULL OR p_target_tx_id IS NULL THEN
        RAISE EXCEPTION 'Missing required identifier for manual lifecycle override';
    END IF;

    v_clean_reason := pg_catalog.btrim(COALESCE(p_reason, ''));
    IF pg_catalog.length(v_clean_reason) = 0 THEN
        RAISE EXCEPTION 'Manual lifecycle override reason cannot be empty';
    END IF;

    IF p_resolution_action NOT IN ('apply_settlement', 'release_pending') THEN
        RAISE EXCEPTION 'Invalid override resolution_action: %', p_resolution_action;
    END IF;

    -- 2. Strict tenant & authenticated actor verification
    v_ctx_family_id := NULLIF(pg_catalog.current_setting('app.current_family_id', true), '')::UUID;
    IF v_ctx_family_id IS NULL OR v_ctx_family_id IS DISTINCT FROM p_family_id THEN
        RAISE EXCEPTION 'Tenant security violation: current family context (%) does not match (%)',
            v_ctx_family_id, p_family_id;
    END IF;

    v_ctx_user_id := NULLIF(pg_catalog.current_setting('app.current_user_id', true), '')::UUID;
    IF v_ctx_user_id IS NULL OR v_ctx_user_id IS DISTINCT FROM p_actor_user_id THEN
        RAISE EXCEPTION 'Actor security violation: authenticated user context (%) does not match actor (%)',
            v_ctx_user_id, p_actor_user_id;
    END IF;

    SELECT fm.role INTO v_member_role
    FROM public.family_members fm
    JOIN public.users u ON u.id = fm.user_id
    WHERE fm.family_id = p_family_id
      AND fm.user_id = p_actor_user_id
      AND u.is_active = TRUE;

    IF NOT FOUND OR v_member_role NOT IN ('owner', 'partner') THEN
        RAISE EXCEPTION 'Unauthorized manual lifecycle override: user % lacks write membership in family %',
            p_actor_user_id, p_family_id;
    END IF;

    -- 3. Lock parent batch FOR UPDATE (canonical parent -> child lock order)
    SELECT status, account_id
    INTO v_batch_status, v_batch_account_id
    FROM public.statement_import_batches
    WHERE family_id = p_family_id AND id = p_batch_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'Statement import batch % not found in family %', p_batch_id, p_family_id;
    END IF;

    IF v_batch_status IN ('committed', 'cancelled', 'promoting') THEN
        RAISE EXCEPTION 'Cannot record manual override on batch in status %', v_batch_status;
    END IF;

    -- 4. Load staged row and verify batch/account consistency
    SELECT *
    INTO v_staged
    FROM public.staged_bank_transactions
    WHERE family_id = p_family_id AND id = p_staged_row_id;

    IF NOT FOUND OR v_staged.batch_id IS DISTINCT FROM p_batch_id THEN
        RAISE EXCEPTION 'Staged transaction % not found in batch %', p_staged_row_id, p_batch_id;
    END IF;

    IF v_staged.account_id IS DISTINCT FROM v_batch_account_id THEN
        RAISE EXCEPTION 'Staged transaction account % does not match batch account %',
            v_staged.account_id, v_batch_account_id;
    END IF;

    -- Lifecycle transition compatibility on staged row
    IF p_resolution_action = 'apply_settlement' AND pg_catalog.lower(pg_catalog.btrim(v_staged.booking_status)) <> 'posted' THEN
        RAISE EXCEPTION 'Cannot apply_settlement from staged row in booking_status %', v_staged.booking_status;
    END IF;
    IF p_resolution_action = 'release_pending' AND pg_catalog.lower(pg_catalog.btrim(v_staged.booking_status)) <> 'cancelled' THEN
        RAISE EXCEPTION 'Cannot release_pending from staged row in booking_status %', v_staged.booking_status;
    END IF;

    v_effective_op_type := COALESCE(p_operation_type, v_staged.operation_type);
    IF v_effective_op_type NOT IN ('purchase', 'refund', 'transfer_out', 'transfer_in', 'atm_cash', 'fee', 'card_check') THEN
        RAISE EXCEPTION 'Invalid operation_type: %', v_effective_op_type;
    END IF;

    IF p_category_id IS NOT NULL THEN
        IF NOT EXISTS (
            SELECT 1 FROM public.categories
            WHERE family_id = p_family_id AND id = p_category_id
        ) THEN
            RAISE EXCEPTION 'Selected category % does not exist in family %', p_category_id, p_family_id;
        END IF;
    END IF;

    -- 5. Load target bank_transaction (strict tenant & account ownership + account-scoped card join)
    SELECT bt.id, bt.family_id, bt.account_id, bt.booking_status, bt.operation_type,
           bt.external_id, bt.transaction_time,
           bt.amount_minor, bt.currency, bt.account_amount_minor, bt.account_currency,
           bt.raw_description, bt.merchant_name, bt.fingerprint_hash,
           COALESCE(bt.card_mask, c.masked_pan) AS effective_card_mask
    INTO v_target
    FROM public.bank_transactions bt
    LEFT JOIN public.cards c
      ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
    WHERE bt.family_id = p_family_id AND bt.id = p_target_tx_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'Target settlement transaction % not found in family %', p_target_tx_id, p_family_id;
    END IF;

    IF v_target.account_id IS DISTINCT FROM v_batch_account_id THEN
        RAISE EXCEPTION 'Target transaction belongs to different account';
    END IF;

    IF v_target.booking_status IS DISTINCT FROM 'pending' THEN
        RAISE EXCEPTION 'Target transaction is in status %, expected pending', v_target.booking_status;
    END IF;

    -- 6. Hard financial invariants (NEVER bypassable even by manual override)
    IF pg_catalog.upper(pg_catalog.btrim(v_target.account_currency)) IS DISTINCT FROM
       pg_catalog.upper(pg_catalog.btrim(v_staged.account_currency)) THEN
        RAISE EXCEPTION 'Target account currency % does not match staged row currency %',
            v_target.account_currency, v_staged.account_currency;
    END IF;

    IF pg_catalog.upper(pg_catalog.btrim(v_target.currency)) IS DISTINCT FROM
       pg_catalog.upper(pg_catalog.btrim(v_staged.currency)) THEN
        RAISE EXCEPTION 'Target original currency % does not match staged row original currency %',
            v_target.currency, v_staged.currency;
    END IF;

    IF (v_target.account_amount_minor < 0 AND v_staged.account_amount_minor > 0) OR
       (v_target.account_amount_minor > 0 AND v_staged.account_amount_minor < 0) OR
       (v_target.amount_minor < 0 AND v_staged.amount_minor > 0) OR
       (v_target.amount_minor > 0 AND v_staged.amount_minor < 0) THEN
        RAISE EXCEPTION 'Manual override cannot flip transaction direction/sign (%/% vs %/%)',
            v_target.account_amount_minor, v_target.amount_minor,
            v_staged.account_amount_minor, v_staged.amount_minor;
    END IF;

    IF ((v_target.account_amount_minor = 0) IS DISTINCT FROM (v_staged.account_amount_minor = 0) OR
        (v_target.amount_minor = 0) IS DISTINCT FROM (v_staged.amount_minor = 0)) AND
       NOT (v_effective_op_type = 'card_check' AND v_target.operation_type = 'card_check') THEN
        RAISE EXCEPTION 'Manual override cannot mix zero and non-zero amounts';
    END IF;

    IF v_staged.source_external_id IS NOT NULL AND pg_catalog.btrim(v_staged.source_external_id) <> '' AND
       v_target.external_id IS NOT NULL AND pg_catalog.btrim(v_target.external_id) <> '' AND
       pg_catalog.btrim(v_staged.source_external_id) IS DISTINCT FROM pg_catalog.btrim(v_target.external_id) THEN
        RAISE EXCEPTION 'Manual override cannot link conflicting non-empty external_ids';
    END IF;

    -- 7. Intra-batch target exclusivity
    SELECT pg_catalog.count(*)
    INTO v_conflict_count
    FROM public.staged_bank_transactions
    WHERE family_id = p_family_id
      AND batch_id = p_batch_id
      AND id <> p_staged_row_id
      AND matched_existing_tx_id = p_target_tx_id
      AND resolution_action IN ('apply_settlement', 'release_pending');

    IF v_conflict_count > 0 THEN
        RAISE EXCEPTION 'Duplicate settlement target: % already targeted in batch %', p_target_tx_id, p_batch_id
            USING ERRCODE = '23505';
    END IF;

    -- 8. Permanently revoke any prior active override for this staged row
    UPDATE public.staged_lifecycle_overrides
    SET revoked_at = NOW(),
        revocation_reason = 'superseded'
    WHERE family_id = p_family_id
      AND staged_row_id = p_staged_row_id
      AND consumed_at IS NULL
      AND revoked_at IS NULL;

    -- 9. Increment parent batch revision and revoke prior approval FIRST
    UPDATE public.statement_import_batches
    SET batch_revision = batch_revision + 1,
        status = 'staged',
        approved_by_user_id = NULL,
        approved_at = NULL,
        approved_batch_revision = NULL,
        updated_at = NOW()
    WHERE family_id = p_family_id AND id = p_batch_id
    RETURNING batch_revision INTO v_new_batch_rev;

    -- 10. Update staged row (trg_staged_tx_row_revision_guard increments row_revision atomically)
    v_dup_status := CASE
        WHEN p_resolution_action = 'apply_settlement' THEN 'settlement_update'
        ELSE 'cancellation_update'
    END;

    UPDATE public.staged_bank_transactions
    SET category_id = COALESCE(p_category_id, category_id),
        operation_type = v_effective_op_type,
        resolution_action = p_resolution_action,
        matched_existing_tx_id = p_target_tx_id,
        duplicate_status = v_dup_status
    WHERE family_id = p_family_id AND id = p_staged_row_id
    RETURNING * INTO v_updated_staged;

    -- 11. Compute exact canonical length-prefixed digests in PostgreSQL and cross-verify caller digests
    v_staged_digest := public.compute_staged_identity_digest(
        v_updated_staged.family_id, v_updated_staged.account_id, v_updated_staged.batch_id, v_updated_staged.id,
        v_new_batch_rev, v_updated_staged.row_revision,
        v_updated_staged.operation_type, v_updated_staged.booking_status,
        v_updated_staged.amount_minor, v_updated_staged.currency,
        v_updated_staged.account_amount_minor, v_updated_staged.account_currency,
        v_updated_staged.source_external_id, v_updated_staged.card_mask,
        v_updated_staged.transaction_time, v_updated_staged.settled_time,
        v_updated_staged.raw_description, v_updated_staged.merchant_name,
        v_updated_staged.import_fingerprint
    );

    v_target_digest := public.compute_existing_tx_identity_digest(
        v_target.family_id, v_target.account_id, v_target.id,
        v_target.operation_type, v_target.external_id, v_target.effective_card_mask,
        v_target.transaction_time, v_target.amount_minor, v_target.currency,
        v_target.account_amount_minor, v_target.account_currency,
        v_target.raw_description, v_target.merchant_name, v_target.fingerprint_hash
    );

    IF p_expected_staged_digest IS NOT NULL AND pg_catalog.btrim(p_expected_staged_digest) <> '' AND
       p_expected_staged_digest IS DISTINCT FROM v_staged_digest THEN
        RAISE EXCEPTION 'Staged identity digest mismatch during manual override creation';
    END IF;

    IF p_expected_target_digest IS NOT NULL AND pg_catalog.btrim(p_expected_target_digest) <> '' AND
       p_expected_target_digest IS DISTINCT FROM v_target_digest THEN
        RAISE EXCEPTION 'Target identity digest mismatch during manual override creation';
    END IF;

    -- 12. Persist DB-enforced single-use revision-bound override
    INSERT INTO public.staged_lifecycle_overrides (
        family_id, account_id, batch_id, staged_row_id, target_tx_id,
        resolution_action, operation_type, batch_revision, staged_row_revision,
        staged_identity_digest, target_identity_digest, actor_user_id, reason
    ) VALUES (
        p_family_id, v_batch_account_id, p_batch_id, p_staged_row_id, p_target_tx_id,
        p_resolution_action, v_updated_staged.operation_type, v_new_batch_rev, v_updated_staged.row_revision,
        v_staged_digest, v_target_digest, p_actor_user_id, v_clean_reason
    ) RETURNING id INTO v_override_id;

    -- 13. Immutable audit trail (no secrets)
    INSERT INTO public.audit_logs (
        id, family_id, user_id, entity_type, entity_id, action, old_values, new_values, created_at
    ) VALUES (
        gen_random_uuid(),
        p_family_id,
        p_actor_user_id,
        'staged_bank_transaction',
        p_staged_row_id,
        'manual_lifecycle_override_recorded',
        jsonb_build_object(
            'category_id', v_staged.category_id,
            'operation_type', v_staged.operation_type,
            'resolution_action', v_staged.resolution_action,
            'matched_existing_tx_id', v_staged.matched_existing_tx_id,
            'row_revision', v_staged.row_revision
        ),
        jsonb_build_object(
            'override_id', v_override_id,
            'batch_id', p_batch_id,
            'account_id', v_batch_account_id,
            'category_id', v_updated_staged.category_id,
            'operation_type', v_updated_staged.operation_type,
            'resolution_action', p_resolution_action,
            'matched_existing_tx_id', p_target_tx_id,
            'batch_revision', v_new_batch_rev,
            'staged_row_revision', v_updated_staged.row_revision,
            'reason', v_clean_reason,
            'staged_identity_digest', v_staged_digest,
            'target_identity_digest', v_target_digest
        ),
        NOW()
    );

    RETURN v_override_id;
END;
$$;

ALTER FUNCTION public.record_staged_lifecycle_override(
    UUID, UUID, UUID, UUID, UUID, VARCHAR, UUID, VARCHAR, TEXT, VARCHAR, VARCHAR
) OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.record_staged_lifecycle_override(
    UUID, UUID, UUID, UUID, UUID, VARCHAR, UUID, VARCHAR, TEXT, VARCHAR, VARCHAR
) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.record_staged_lifecycle_override(
    UUID, UUID, UUID, UUID, UUID, VARCHAR, UUID, VARCHAR, TEXT, VARCHAR, VARCHAR
) TO family_app;

-- SECURITY DEFINER routine: verify and atomically consume a single-use manual lifecycle override
-- during PromoteBatch (while caller holds statement_import_batches -> accounts FOR UPDATE).
-- Returns TRUE iff a valid, active, unrevoked, unconsumed override matching live revisions,
-- operation_type, digests, actor authority, and hard financial invariants was consumed.
CREATE OR REPLACE FUNCTION public.consume_staged_lifecycle_override(
    p_family_id UUID,
    p_account_id UUID,
    p_batch_id UUID,
    p_staged_row_id UUID,
    p_target_tx_id UUID,
    p_resolution_action VARCHAR,
    p_expected_staged_digest VARCHAR,
    p_expected_target_digest VARCHAR
)
RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_ctx_family_id UUID;
    v_batch RECORD;
    v_ov RECORD;
    v_staged RECORD;
    v_target RECORD;
    v_member_role VARCHAR(30);
    v_live_staged_digest VARCHAR(64);
    v_live_target_digest VARCHAR(64);
BEGIN
    IF p_family_id IS NULL OR p_account_id IS NULL OR p_batch_id IS NULL OR
       p_staged_row_id IS NULL OR p_target_tx_id IS NULL OR p_resolution_action IS NULL THEN
        RAISE EXCEPTION 'Missing required parameter for consume_staged_lifecycle_override';
    END IF;

    v_ctx_family_id := NULLIF(pg_catalog.current_setting('app.current_family_id', true), '')::UUID;
    IF v_ctx_family_id IS NULL OR v_ctx_family_id IS DISTINCT FROM p_family_id THEN
        RAISE EXCEPTION 'Tenant security violation: current family context (%) does not match (%)',
            v_ctx_family_id, p_family_id;
    END IF;

    -- 1. Verify parent batch is actively promoting an approved snapshot
    SELECT id, account_id, status, batch_revision, approved_batch_revision
    INTO v_batch
    FROM public.statement_import_batches
    WHERE family_id = p_family_id AND id = p_batch_id;

    IF NOT FOUND OR v_batch.account_id IS DISTINCT FROM p_account_id OR
       v_batch.status IS DISTINCT FROM 'promoting' OR
       v_batch.approved_batch_revision IS DISTINCT FROM v_batch.batch_revision THEN
        RETURN FALSE;
    END IF;

    -- 2. Lock the single active override row for this staged row
    SELECT *
    INTO v_ov
    FROM public.staged_lifecycle_overrides
    WHERE family_id = p_family_id
      AND account_id = p_account_id
      AND batch_id = p_batch_id
      AND staged_row_id = p_staged_row_id
      AND consumed_at IS NULL
      AND revoked_at IS NULL
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN FALSE;
    END IF;

    -- 3. Verify exact target, action, and batch revision binding
    IF v_ov.target_tx_id IS DISTINCT FROM p_target_tx_id OR
       v_ov.resolution_action IS DISTINCT FROM p_resolution_action OR
       v_ov.batch_revision IS DISTINCT FROM v_batch.batch_revision THEN
        RETURN FALSE;
    END IF;

    -- 4. Verify actor is still an active write-authorized member of this family
    SELECT fm.role INTO v_member_role
    FROM public.family_members fm
    JOIN public.users u ON u.id = fm.user_id
    WHERE fm.family_id = p_family_id
      AND fm.user_id = v_ov.actor_user_id
      AND u.is_active = TRUE;

    IF NOT FOUND OR v_member_role NOT IN ('owner', 'partner') THEN
        RETURN FALSE;
    END IF;

    -- 5. Load live staged row and verify row_revision, account/batch, operation_type, and booking_status
    SELECT *
    INTO v_staged
    FROM public.staged_bank_transactions
    WHERE family_id = p_family_id AND id = p_staged_row_id;

    IF NOT FOUND OR v_staged.batch_id IS DISTINCT FROM p_batch_id OR
       v_staged.account_id IS DISTINCT FROM p_account_id OR
       v_staged.row_revision IS DISTINCT FROM v_ov.staged_row_revision OR
       v_staged.operation_type IS DISTINCT FROM v_ov.operation_type OR
       v_staged.resolution_action IS DISTINCT FROM p_resolution_action OR
       v_staged.matched_existing_tx_id IS DISTINCT FROM p_target_tx_id THEN
        RETURN FALSE;
    END IF;

    IF p_resolution_action = 'apply_settlement' AND pg_catalog.lower(pg_catalog.btrim(v_staged.booking_status)) <> 'posted' THEN
        RETURN FALSE;
    END IF;
    IF p_resolution_action = 'release_pending' AND pg_catalog.lower(pg_catalog.btrim(v_staged.booking_status)) <> 'cancelled' THEN
        RETURN FALSE;
    END IF;

    -- 6. Load live target bank_transaction and verify hard financial invariants
    SELECT bt.id, bt.family_id, bt.account_id, bt.booking_status, bt.operation_type,
           bt.external_id, bt.transaction_time,
           bt.amount_minor, bt.currency, bt.account_amount_minor, bt.account_currency,
           bt.raw_description, bt.merchant_name, bt.fingerprint_hash,
           COALESCE(bt.card_mask, c.masked_pan) AS effective_card_mask
    INTO v_target
    FROM public.bank_transactions bt
    LEFT JOIN public.cards c
      ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
    WHERE bt.family_id = p_family_id AND bt.account_id = p_account_id AND bt.id = p_target_tx_id;

    IF NOT FOUND THEN
        RETURN FALSE;
    END IF;

    IF p_resolution_action = 'apply_settlement' AND v_target.booking_status IS DISTINCT FROM 'pending' THEN
        RETURN FALSE;
    END IF;
    IF p_resolution_action = 'release_pending' AND v_target.booking_status NOT IN ('pending', 'cancelled') THEN
        RETURN FALSE;
    END IF;

    IF pg_catalog.upper(pg_catalog.btrim(v_target.account_currency)) IS DISTINCT FROM
       pg_catalog.upper(pg_catalog.btrim(v_staged.account_currency)) OR
       pg_catalog.upper(pg_catalog.btrim(v_target.currency)) IS DISTINCT FROM
       pg_catalog.upper(pg_catalog.btrim(v_staged.currency)) THEN
        RETURN FALSE;
    END IF;

    IF (v_target.account_amount_minor < 0 AND v_staged.account_amount_minor > 0) OR
       (v_target.account_amount_minor > 0 AND v_staged.account_amount_minor < 0) OR
       (v_target.amount_minor < 0 AND v_staged.amount_minor > 0) OR
       (v_target.amount_minor > 0 AND v_staged.amount_minor < 0) THEN
        RETURN FALSE;
    END IF;

    IF ((v_target.account_amount_minor = 0) IS DISTINCT FROM (v_staged.account_amount_minor = 0) OR
        (v_target.amount_minor = 0) IS DISTINCT FROM (v_staged.amount_minor = 0)) AND
       NOT (v_staged.operation_type = 'card_check' AND v_target.operation_type = 'card_check') THEN
        RETURN FALSE;
    END IF;

    IF v_staged.source_external_id IS NOT NULL AND pg_catalog.btrim(v_staged.source_external_id) <> '' AND
       v_target.external_id IS NOT NULL AND pg_catalog.btrim(v_target.external_id) <> '' AND
       pg_catalog.btrim(v_staged.source_external_id) IS DISTINCT FROM pg_catalog.btrim(v_target.external_id) THEN
        RETURN FALSE;
    END IF;

    -- 7. Recompute live length-prefixed SHA-256 digests and verify exact equality with stored & caller digests
    v_live_staged_digest := public.compute_staged_identity_digest(
        v_staged.family_id, v_staged.account_id, v_staged.batch_id, v_staged.id,
        v_batch.batch_revision, v_staged.row_revision,
        v_staged.operation_type, v_staged.booking_status,
        v_staged.amount_minor, v_staged.currency,
        v_staged.account_amount_minor, v_staged.account_currency,
        v_staged.source_external_id, v_staged.card_mask,
        v_staged.transaction_time, v_staged.settled_time,
        v_staged.raw_description, v_staged.merchant_name,
        v_staged.import_fingerprint
    );

    v_live_target_digest := public.compute_existing_tx_identity_digest(
        v_target.family_id, v_target.account_id, v_target.id,
        v_target.operation_type, v_target.external_id, v_target.effective_card_mask,
        v_target.transaction_time, v_target.amount_minor, v_target.currency,
        v_target.account_amount_minor, v_target.account_currency,
        v_target.raw_description, v_target.merchant_name, v_target.fingerprint_hash
    );

    IF v_live_staged_digest IS DISTINCT FROM v_ov.staged_identity_digest OR
       v_live_target_digest IS DISTINCT FROM v_ov.target_identity_digest OR
       v_live_staged_digest IS DISTINCT FROM p_expected_staged_digest OR
       v_live_target_digest IS DISTINCT FROM p_expected_target_digest THEN
        RETURN FALSE;
    END IF;

    -- 8. Atomically consume the override (single-use; rolls back if PromoteBatch rolls back)
    UPDATE public.staged_lifecycle_overrides
    SET consumed_at = NOW()
    WHERE id = v_ov.id
      AND consumed_at IS NULL
      AND revoked_at IS NULL;

    IF NOT FOUND THEN
        RETURN FALSE;
    END IF;

    INSERT INTO public.audit_logs (
        id, family_id, user_id, entity_type, entity_id, action, old_values, new_values, created_at
    ) VALUES (
        gen_random_uuid(),
        p_family_id,
        v_ov.actor_user_id,
        'staged_bank_transaction',
        p_staged_row_id,
        'manual_lifecycle_override_consumed',
        jsonb_build_object(
            'override_id', v_ov.id,
            'consumed_at', NULL
        ),
        jsonb_build_object(
            'override_id', v_ov.id,
            'batch_id', p_batch_id,
            'account_id', p_account_id,
            'target_tx_id', p_target_tx_id,
            'resolution_action', p_resolution_action,
            'batch_revision', v_batch.batch_revision,
            'staged_row_revision', v_staged.row_revision,
            'reason', v_ov.reason
        ),
        NOW()
    );

    RETURN TRUE;
END;
$$;

ALTER FUNCTION public.consume_staged_lifecycle_override(
    UUID, UUID, UUID, UUID, UUID, VARCHAR, VARCHAR, VARCHAR
) OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.consume_staged_lifecycle_override(
    UUID, UUID, UUID, UUID, UUID, VARCHAR, VARCHAR, VARCHAR
) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.consume_staged_lifecycle_override(
    UUID, UUID, UUID, UUID, UUID, VARCHAR, VARCHAR, VARCHAR
) TO family_app;
