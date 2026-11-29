-- Migration 000025: Per-Row Multi-Override Support within Statement Import Batches
-- Remediates Stage 6B.22 finding LIMITATION-6B22-001.
--
-- Problem solved:
--   Migration 000024 bound each manual lifecycle override's staged_identity_digest and
--   consume_staged_lifecycle_override check to strict equality v_ov.batch_revision = v_batch.batch_revision.
--   Because every UpdateStagedRow increments statement_import_batches.batch_revision, a batch
--   containing two or more staged rows requiring manual overrides (or an override on row 1 followed
--   by an edit to unrelated row 2) could never promote: editing row 2 bumped batch_revision and
--   invalidated row 1's unchanged override.
--
-- Fix:
--   1. Introduce public.compute_staged_row_identity_digest(...) binding per-row identity strictly to
--      (family_id, account_id, batch_id, staged_row_id, row_revision, operation_type, booking_status,
--       amounts, currencies, source_external_id, card_mask, timestamps, descriptions, import_fingerprint)
--      WITHOUT coupling to batch-wide batch_revision.
--   2. Preserve staged_lifecycle_overrides.batch_revision as historical audit metadata (enforcing
--      v_ov.batch_revision <= v_batch.batch_revision at consumption) while strictly enforcing:
--        - v_batch.status = 'promoting' AND v_batch.approved_batch_revision = v_batch.batch_revision
--        - v_staged.row_revision = v_ov.staged_row_revision
--        - trg_staged_tx_invalidate_lifecycle_override permanently revokes any override when ITS
--          staged row is modified (even if values are later restored)
--        - exact per-row & target length-prefixed SHA-256 digests, active write actor, hard invariants,
--          and atomic single-use consumption (consumed_at = NOW()).
--   3. Revoke any pre-existing unconsumed v24 active overrides on upgrade (fail-closed transition).

CREATE OR REPLACE FUNCTION public.compute_staged_row_identity_digest(
    p_family_id UUID,
    p_account_id UUID,
    p_batch_id UUID,
    p_staged_row_id UUID,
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

ALTER FUNCTION public.compute_staged_row_identity_digest(
    UUID, UUID, UUID, UUID, INT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TEXT, TEXT, TEXT
) OWNER TO family_admin;
REVOKE ALL ON FUNCTION public.compute_staged_row_identity_digest(
    UUID, UUID, UUID, UUID, INT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TEXT, TEXT, TEXT
) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.compute_staged_row_identity_digest(
    UUID, UUID, UUID, UUID, INT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TEXT, TEXT, TEXT
) TO family_app, family_worker;

-- Fail-closed upgrade: revoke any unconsumed v24 overrides whose digests included batch_revision.
UPDATE public.staged_lifecycle_overrides
SET revoked_at = NOW(),
    revocation_reason = 'migration_000025_per_row_digest_upgrade'
WHERE consumed_at IS NULL
  AND revoked_at IS NULL;

-- Update record_staged_lifecycle_override to compute per-row staged identity digest (bound to row_revision,
-- with batch_revision recorded as historical audit metadata).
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

    -- 8. Permanently revoke any prior active override for THIS staged row only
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

    -- 11. Compute exact canonical per-row & target length-prefixed digests and cross-verify caller digests
    v_staged_digest := public.compute_staged_row_identity_digest(
        v_updated_staged.family_id, v_updated_staged.account_id, v_updated_staged.batch_id, v_updated_staged.id,
        v_updated_staged.row_revision,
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

    -- 12. Persist DB-enforced single-use per-row revision-bound override (batch_revision stored as audit metadata)
    INSERT INTO public.staged_lifecycle_overrides (
        family_id, account_id, batch_id, staged_row_id, target_tx_id,
        resolution_action, operation_type, batch_revision, staged_row_revision,
        staged_identity_digest, target_identity_digest, actor_user_id, reason
    ) VALUES (
        p_family_id, v_batch_account_id, p_batch_id, p_staged_row_id, p_target_tx_id,
        p_resolution_action, v_updated_staged.operation_type, v_new_batch_rev, v_updated_staged.row_revision,
        v_staged_digest, v_target_digest, p_actor_user_id, v_clean_reason
    ) RETURNING id INTO v_override_id;

    -- 13. Immutable audit trail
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

-- Update consume_staged_lifecycle_override: per-row validity bound to staged_row_revision + per-row digest,
-- while enforcing batch approval (approved_batch_revision = batch_revision) and monotonic batch_revision
-- (v_ov.batch_revision <= v_batch.batch_revision).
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

    -- 1. Verify parent batch is actively promoting an approved snapshot matching current batch_revision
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

    -- 3. Verify exact target, action, and monotonic historical batch_revision (<= approved current batch_revision)
    IF v_ov.target_tx_id IS DISTINCT FROM p_target_tx_id OR
       v_ov.resolution_action IS DISTINCT FROM p_resolution_action OR
       v_ov.batch_revision > v_batch.batch_revision THEN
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

    -- 5. Load live staged row and verify exact staged_row_revision, account/batch, operation_type, and booking_status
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

    -- 7. Recompute live per-row & target length-prefixed SHA-256 digests and verify exact equality
    v_live_staged_digest := public.compute_staged_row_identity_digest(
        v_staged.family_id, v_staged.account_id, v_staged.batch_id, v_staged.id,
        v_staged.row_revision,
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
            'override_batch_revision', v_ov.batch_revision,
            'promoted_batch_revision', v_batch.batch_revision,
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
