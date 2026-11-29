-- Down Migration 000025: Restore Migration 000024 batch-revision-coupled override routines.

-- Revoke any active v25 unconsumed overrides whose digests excluded batch_revision.
UPDATE public.staged_lifecycle_overrides
SET revoked_at = NOW(),
    revocation_reason = 'migration_000025_downgrade'
WHERE consumed_at IS NULL
  AND revoked_at IS NULL;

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

    UPDATE public.staged_lifecycle_overrides
    SET revoked_at = NOW(),
        revocation_reason = 'superseded'
    WHERE family_id = p_family_id
      AND staged_row_id = p_staged_row_id
      AND consumed_at IS NULL
      AND revoked_at IS NULL;

    UPDATE public.statement_import_batches
    SET batch_revision = batch_revision + 1,
        status = 'staged',
        approved_by_user_id = NULL,
        approved_at = NULL,
        approved_batch_revision = NULL,
        updated_at = NOW()
    WHERE family_id = p_family_id AND id = p_batch_id
    RETURNING batch_revision INTO v_new_batch_rev;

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

    INSERT INTO public.staged_lifecycle_overrides (
        family_id, account_id, batch_id, staged_row_id, target_tx_id,
        resolution_action, operation_type, batch_revision, staged_row_revision,
        staged_identity_digest, target_identity_digest, actor_user_id, reason
    ) VALUES (
        p_family_id, v_batch_account_id, p_batch_id, p_staged_row_id, p_target_tx_id,
        p_resolution_action, v_updated_staged.operation_type, v_new_batch_rev, v_updated_staged.row_revision,
        v_staged_digest, v_target_digest, p_actor_user_id, v_clean_reason
    ) RETURNING id INTO v_override_id;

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

    SELECT id, account_id, status, batch_revision, approved_batch_revision
    INTO v_batch
    FROM public.statement_import_batches
    WHERE family_id = p_family_id AND id = p_batch_id;

    IF NOT FOUND OR v_batch.account_id IS DISTINCT FROM p_account_id OR
       v_batch.status IS DISTINCT FROM 'promoting' OR
       v_batch.approved_batch_revision IS DISTINCT FROM v_batch.batch_revision THEN
        RETURN FALSE;
    END IF;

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

    IF v_ov.target_tx_id IS DISTINCT FROM p_target_tx_id OR
       v_ov.resolution_action IS DISTINCT FROM p_resolution_action OR
       v_ov.batch_revision IS DISTINCT FROM v_batch.batch_revision THEN
        RETURN FALSE;
    END IF;

    SELECT fm.role INTO v_member_role
    FROM public.family_members fm
    JOIN public.users u ON u.id = fm.user_id
    WHERE fm.family_id = p_family_id
      AND fm.user_id = v_ov.actor_user_id
      AND u.is_active = TRUE;

    IF NOT FOUND OR v_member_role NOT IN ('owner', 'partner') THEN
        RETURN FALSE;
    END IF;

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

DROP FUNCTION IF EXISTS public.compute_staged_row_identity_digest(
    UUID, UUID, UUID, UUID, INT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TEXT, TEXT, TEXT
);
