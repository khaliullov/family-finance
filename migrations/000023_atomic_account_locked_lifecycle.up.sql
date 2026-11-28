-- Migration 000023: Atomic Account-Locked Settlement & Cancellation Lifecycle Functions
-- Remediates Stage 6B.16 finding FINDING-6B16-002.
--
-- Problem solved:
--   1. Previously, settle_pending_bank_transaction and cancel_pending_bank_transaction locked only
--      public.bank_transactions without acquiring the parent public.accounts row lock first, allowing
--      direct DB callers to bypass the account-level serialization enforced by PromoteBatch.
--   2. cancel_pending_bank_transaction returned VOID and silently succeeded when already cancelled,
--      forcing PromoteBatch to rely on a prior unlocked SELECT on bank_transactions (a TOCTOU window
--      against concurrent direct cancellation calls).
--
-- Fix:
--   1. Enforce global lock order INSIDE the database functions themselves:
--        public.accounts -> public.bank_transactions -> public.accounting_entries.
--   2. Introduce public.cancel_pending_bank_transaction_atomic(UUID, UUID, UUID) RETURNS BOOLEAN:
--        - Returns TRUE iff THIS invocation atomically transitioned the hold pending -> cancelled.
--        - Returns FALSE iff the hold was already in terminal 'cancelled' state (no writes).
--        - Raises an explicit exception on missing account/tx, tenant/account mismatch, or invalid
--          status (e.g., already 'posted').
--   3. Keep public.cancel_pending_bank_transaction(UUID, UUID, UUID) RETURNS VOID backward-compatible
--      by delegating directly to cancel_pending_bank_transaction_atomic(...) so all direct callers
--      automatically inherit account-level locking and global lock ordering.
--   4. Upgrade public.settle_pending_bank_transaction(...) to also acquire public.accounts FOR UPDATE
--      before locking public.bank_transactions.
--   5. Preserve strict least-privilege SECURITY DEFINER ownership (family_worker), pinned search_path,
--      and explicit ACLs (no PUBLIC EXECUTE grants).

CREATE OR REPLACE FUNCTION public.cancel_pending_bank_transaction_atomic(
    p_family_id UUID,
    p_account_id UUID,
    p_transaction_id UUID
)
RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_current_family_id UUID;
    v_booking_status VARCHAR(20);
    v_account_id UUID;
BEGIN
    -- 1. Parameter nullity checks
    IF p_family_id IS NULL THEN
        RAISE EXCEPTION 'p_family_id cannot be null';
    END IF;
    IF p_account_id IS NULL THEN
        RAISE EXCEPTION 'p_account_id cannot be null';
    END IF;
    IF p_transaction_id IS NULL THEN
        RAISE EXCEPTION 'p_transaction_id cannot be null';
    END IF;

    -- 2. Strict tenant context verification
    v_current_family_id := NULLIF(current_setting('app.current_family_id', true), '')::UUID;
    IF v_current_family_id IS NULL OR v_current_family_id IS DISTINCT FROM p_family_id THEN
        RAISE EXCEPTION 'Tenant security violation: current setting (%) does not match parameter (%)',
            v_current_family_id, p_family_id;
    END IF;

    -- 3. Enforce canonical global lock order: accounts -> bank_transactions -> accounting_entries
    PERFORM 1
    FROM public.accounts
    WHERE family_id = p_family_id AND id = p_account_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'Account % not found for family %', p_account_id, p_family_id;
    END IF;

    -- 4. Verify existence and acquire bank_transactions row lock
    SELECT booking_status, account_id
    INTO v_booking_status, v_account_id
    FROM public.bank_transactions
    WHERE family_id = p_family_id AND id = p_transaction_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'Transaction % not found for family %', p_transaction_id, p_family_id;
    END IF;

    IF v_account_id IS DISTINCT FROM p_account_id THEN
        RAISE EXCEPTION 'Account mismatch: transaction % belongs to account %, not %',
            p_transaction_id, v_account_id, p_account_id;
    END IF;

    -- Already cancelled by a prior or concurrent transaction: report FALSE atomically without writing
    IF v_booking_status = 'cancelled' THEN
        RETURN FALSE;
    END IF;

    IF v_booking_status IS DISTINCT FROM 'pending' THEN
        RAISE EXCEPTION 'Cannot cancel transaction %: status is %, expected pending', p_transaction_id, v_booking_status;
    END IF;

    -- 5. Atomic transition of bank_transactions (trg_enforce_bank_evidence_immutability permits pending -> cancelled)
    UPDATE public.bank_transactions
    SET booking_status = 'cancelled',
        updated_at = NOW()
    WHERE family_id = p_family_id AND id = p_transaction_id AND booking_status = 'pending';

    -- 6. Atomic synchronization of matching accounting_entries (neutralize ledger impact)
    UPDATE public.accounting_entries
    SET classification = 'excluded',
        updated_at = NOW()
    WHERE family_id = p_family_id
      AND bank_transaction_id = p_transaction_id;

    RETURN TRUE;
END;
$$;

ALTER FUNCTION public.cancel_pending_bank_transaction_atomic(UUID, UUID, UUID) OWNER TO family_worker;
REVOKE ALL ON FUNCTION public.cancel_pending_bank_transaction_atomic(UUID, UUID, UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.cancel_pending_bank_transaction_atomic(UUID, UUID, UUID) TO family_app;

-- Preserve backward-compatible VOID wrapper delegating directly to the atomic account-locked implementation
CREATE OR REPLACE FUNCTION public.cancel_pending_bank_transaction(
    p_family_id UUID,
    p_account_id UUID,
    p_transaction_id UUID
)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    PERFORM public.cancel_pending_bank_transaction_atomic(p_family_id, p_account_id, p_transaction_id);
END;
$$;

ALTER FUNCTION public.cancel_pending_bank_transaction(UUID, UUID, UUID) OWNER TO family_worker;
REVOKE ALL ON FUNCTION public.cancel_pending_bank_transaction(UUID, UUID, UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.cancel_pending_bank_transaction(UUID, UUID, UUID) TO family_app;

-- Upgrade settle_pending_bank_transaction to enforce global lock order:
-- accounts -> bank_transactions -> accounting_entries
CREATE OR REPLACE FUNCTION public.settle_pending_bank_transaction(
    p_family_id UUID,
    p_account_id UUID,
    p_transaction_id UUID,
    p_settled_time TIMESTAMPTZ,
    p_settled_amount_minor BIGINT,
    p_external_id VARCHAR,
    p_posted_fingerprint_hash VARCHAR DEFAULT NULL
)
RETURNS VOID
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_current_family_id UUID;
    v_booking_status VARCHAR(20);
    v_account_id UUID;
    v_account_amount_minor BIGINT;
    v_operation_type VARCHAR(30);
    v_orig_fingerprint VARCHAR(64);
    v_is_split BOOLEAN;
BEGIN
    -- 1. Parameter nullity checks
    IF p_family_id IS NULL THEN
        RAISE EXCEPTION 'p_family_id cannot be null';
    END IF;
    IF p_account_id IS NULL THEN
        RAISE EXCEPTION 'p_account_id cannot be null';
    END IF;
    IF p_transaction_id IS NULL THEN
        RAISE EXCEPTION 'p_transaction_id cannot be null';
    END IF;
    IF p_settled_time IS NULL THEN
        RAISE EXCEPTION 'p_settled_time cannot be null';
    END IF;
    IF p_settled_amount_minor IS NULL THEN
        RAISE EXCEPTION 'p_settled_amount_minor cannot be null';
    END IF;

    -- 2. Strict tenant context verification
    v_current_family_id := NULLIF(current_setting('app.current_family_id', true), '')::UUID;
    IF v_current_family_id IS NULL OR v_current_family_id IS DISTINCT FROM p_family_id THEN
        RAISE EXCEPTION 'Tenant security violation: current setting (%) does not match parameter (%)',
            v_current_family_id, p_family_id;
    END IF;

    -- 3. Enforce canonical global lock order: accounts -> bank_transactions -> accounting_entries
    PERFORM 1
    FROM public.accounts
    WHERE family_id = p_family_id AND id = p_account_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'Account % not found for family %', p_account_id, p_family_id;
    END IF;

    -- 4. Verify existence, account ownership, and pending status under lock
    SELECT booking_status, account_id, account_amount_minor, operation_type, fingerprint_hash
    INTO v_booking_status, v_account_id, v_account_amount_minor, v_operation_type, v_orig_fingerprint
    FROM public.bank_transactions
    WHERE family_id = p_family_id AND id = p_transaction_id
    FOR UPDATE;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'Transaction % not found for family %', p_transaction_id, p_family_id;
    END IF;

    IF v_account_id IS DISTINCT FROM p_account_id THEN
        RAISE EXCEPTION 'Account mismatch: transaction % belongs to account %, not %',
            p_transaction_id, v_account_id, p_account_id;
    END IF;

    IF v_booking_status IS DISTINCT FROM 'pending' THEN
        RAISE EXCEPTION 'Transaction % is in status %, not pending', p_transaction_id, v_booking_status;
    END IF;

    IF p_settled_amount_minor = 0 AND v_operation_type != 'card_check' THEN
        RAISE EXCEPTION 'settled_amount_minor cannot be zero for operation type %', v_operation_type;
    END IF;

    -- Validate sign preservation: cannot flip credit to debit or debit to credit
    IF (v_account_amount_minor < 0 AND p_settled_amount_minor > 0) OR
       (v_account_amount_minor > 0 AND p_settled_amount_minor < 0) THEN
        RAISE EXCEPTION 'Settlement sign flip prohibited: % -> %', v_account_amount_minor, p_settled_amount_minor;
    END IF;

    -- 5. Check for user-split accounting entries
    SELECT EXISTS (
        SELECT 1 FROM public.accounting_entries
        WHERE family_id = p_family_id
          AND bank_transaction_id = p_transaction_id
          AND is_split = TRUE
    ) INTO v_is_split;

    IF v_is_split AND p_settled_amount_minor != v_account_amount_minor THEN
        RAISE EXCEPTION 'Cannot settle split transaction % with amount change (% -> %): manual rebalance required',
            p_transaction_id, v_account_amount_minor, p_settled_amount_minor;
    END IF;

    -- 6. Atomic transition of bank_transactions
    UPDATE public.bank_transactions
    SET booking_status = 'posted',
        posted_time = p_settled_time,
        account_amount_minor = p_settled_amount_minor,
        external_id = COALESCE(p_external_id, external_id),
        updated_at = NOW()
    WHERE family_id = p_family_id AND id = p_transaction_id AND booking_status = 'pending';

    -- 7. Atomic synchronization of matching unsplit accounting_entries
    IF NOT v_is_split THEN
        UPDATE public.accounting_entries
        SET amount_minor = p_settled_amount_minor,
            updated_at = NOW()
        WHERE family_id = p_family_id
          AND bank_transaction_id = p_transaction_id
          AND is_split = FALSE;
    END IF;

    -- 8. Register original pending fingerprint in alias table if not already present
    IF v_orig_fingerprint IS NOT NULL AND length(trim(v_orig_fingerprint)) > 0 THEN
        INSERT INTO public.bank_transaction_fingerprint_aliases (
            family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type
        ) VALUES (
            p_family_id, p_account_id, p_transaction_id, trim(v_orig_fingerprint), 'initial_pending'
        ) ON CONFLICT (family_id, account_id, fingerprint_hash, bank_transaction_id) DO NOTHING;
    END IF;

    -- 9. Register settled posted fingerprint in alias table
    IF p_posted_fingerprint_hash IS NOT NULL AND length(trim(p_posted_fingerprint_hash)) > 0 THEN
        INSERT INTO public.bank_transaction_fingerprint_aliases (
            family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type
        ) VALUES (
            p_family_id, p_account_id, p_transaction_id, trim(p_posted_fingerprint_hash), 'settled_posted'
        ) ON CONFLICT (family_id, account_id, fingerprint_hash, bank_transaction_id) DO NOTHING;
    END IF;
END;
$$;

ALTER FUNCTION public.settle_pending_bank_transaction(UUID, UUID, UUID, TIMESTAMPTZ, BIGINT, VARCHAR, VARCHAR) OWNER TO family_worker;
REVOKE ALL ON FUNCTION public.settle_pending_bank_transaction(UUID, UUID, UUID, TIMESTAMPTZ, BIGINT, VARCHAR, VARCHAR) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.settle_pending_bank_transaction(UUID, UUID, UUID, TIMESTAMPTZ, BIGINT, VARCHAR, VARCHAR) TO family_app;
