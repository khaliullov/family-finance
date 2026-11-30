-- =============================================================================
-- Migration 000029: Stage 4.3 P2 Remediation (Split Baselines & Bounded Purge)
-- =============================================================================
-- Addresses two confirmed Stage 4.3 P2 audit findings:
--   1. ADV-005: public.bank_transaction_split_baselines persists the immutable
--      pre-split accounting entry attributes when transitioning from unsplit
--      (is_split = FALSE) to split (is_split = TRUE), enabling deterministic
--      restoration without guessing, UUID ordering, or altering bank_transactions.
--   2. ADV-001: queue_sec.purge_expired_idempotency_keys(p_limit INT) provides a
--      narrow, bounded, SECURITY DEFINER cleanup function callable strictly by
--      family_worker without granting table-level privileges on idempotency_keys.
--
-- Security Invariants Preserved:
--   - public.bank_transaction_split_baselines: owned by family_admin,
--     FORCE ROW LEVEL SECURITY, family_app SELECT/INSERT/DELETE only (no UPDATE),
--     zero worker/PUBLIC access, trg_enforce_tenant_immutability().
--   - public.idempotency_keys: family_worker still has ZERO direct privileges;
--     family_queue_definer policies strictly constrain SELECT/DELETE to expired
--     rows (expires_at <= NOW()).
-- =============================================================================

-- -----------------------------------------------------------------------------
-- 1. ADV-005: Immutable Pre-Split Accounting Baseline Ledger
-- -----------------------------------------------------------------------------
CREATE TABLE public.bank_transaction_split_baselines (
    bank_transaction_id             UUID PRIMARY KEY,
    family_id                       UUID NOT NULL REFERENCES public.families(id) ON DELETE CASCADE,
    original_classification         VARCHAR(30) NOT NULL
        CHECK (original_classification IN ('expense', 'income', 'transfer', 'debt_repayment', 'excluded')),
    original_payer_user_id          UUID,
    original_beneficiary_type       VARCHAR(30) NOT NULL
        CHECK (original_beneficiary_type IN ('household', 'partner_a', 'partner_b', 'child', 'other')),
    original_category_id            UUID,
    original_category_source        VARCHAR(30) NOT NULL
        CHECK (original_category_source IN ('none', 'manual', 'rule', 'mcc_default', 'keyword', 'fallback')),
    original_categorized_by_rule_id UUID,
    original_categorization_reason  TEXT,
    original_categorized_at         TIMESTAMPTZ,
    original_user_comment           TEXT,
    original_entry_time             TIMESTAMPTZ NOT NULL,
    created_at                      TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_split_baselines_tenant UNIQUE (family_id, bank_transaction_id),
    CONSTRAINT fk_split_baselines_bank_tx FOREIGN KEY (family_id, bank_transaction_id)
        REFERENCES public.bank_transactions(family_id, id) ON DELETE CASCADE,
    CONSTRAINT fk_split_baselines_payer FOREIGN KEY (family_id, original_payer_user_id)
        REFERENCES public.family_members(family_id, user_id) ON DELETE SET NULL (original_payer_user_id),
    CONSTRAINT fk_split_baselines_category FOREIGN KEY (family_id, original_category_id)
        REFERENCES public.categories(family_id, id) ON DELETE SET NULL (original_category_id),
    CONSTRAINT fk_split_baselines_rule FOREIGN KEY (family_id, original_categorized_by_rule_id)
        REFERENCES public.categorization_rules(family_id, id) ON DELETE SET NULL (original_categorized_by_rule_id)
);

ALTER TABLE public.bank_transaction_split_baselines OWNER TO family_admin;

CREATE TRIGGER trg_immutability_split_baselines
    BEFORE UPDATE OF family_id ON public.bank_transaction_split_baselines
    FOR EACH ROW
    EXECUTE FUNCTION public.trg_enforce_tenant_immutability();

ALTER TABLE public.bank_transaction_split_baselines ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.bank_transaction_split_baselines FORCE ROW LEVEL SECURITY;

CREATE POLICY rls_split_baselines_app
    ON public.bank_transaction_split_baselines
    FOR ALL
    TO family_app
    USING (family_id = get_current_family_id())
    WITH CHECK (family_id = get_current_family_id());

REVOKE ALL ON public.bank_transaction_split_baselines FROM PUBLIC;
REVOKE ALL ON public.bank_transaction_split_baselines FROM family_worker;
GRANT SELECT, INSERT, DELETE ON public.bank_transaction_split_baselines TO family_app;

-- -----------------------------------------------------------------------------
-- 2. ADV-001: Narrow Bounded Expired Idempotency Key Cleanup Function
-- -----------------------------------------------------------------------------
-- Allow queue_sec.purge_expired_idempotency_keys (owned by family_queue_definer) to lock
-- expired rows with FOR UPDATE ... SKIP LOCKED and delete them. Column-level UPDATE (id)
-- satisfies PostgreSQL FOR UPDATE lock checks without permitting payload/metadata rewrites.
GRANT SELECT, UPDATE (id), DELETE ON public.idempotency_keys TO family_queue_definer;

CREATE POLICY rls_idempotency_keys_cleanup_select
    ON public.idempotency_keys
    FOR SELECT
    TO family_queue_definer
    USING (expires_at <= NOW());

CREATE POLICY rls_idempotency_keys_cleanup_delete
    ON public.idempotency_keys
    FOR DELETE
    TO family_queue_definer
    USING (expires_at <= NOW());

CREATE POLICY rls_idempotency_keys_cleanup_lock
    ON public.idempotency_keys
    FOR UPDATE
    TO family_queue_definer
    USING (expires_at <= NOW())
    WITH CHECK (FALSE);

CREATE OR REPLACE FUNCTION queue_sec.purge_expired_idempotency_keys(
    p_limit INT DEFAULT 100
)
RETURNS BIGINT
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_limit   INT;
    v_deleted BIGINT;
BEGIN
    v_limit := LEAST(GREATEST(COALESCE(p_limit, 100), 1), 1000);

    WITH target AS (
        SELECT ik.id
        FROM public.idempotency_keys ik
        WHERE ik.expires_at <= NOW()
        ORDER BY ik.expires_at ASC
        LIMIT v_limit
        FOR UPDATE OF ik SKIP LOCKED
    )
    DELETE FROM public.idempotency_keys ik
    USING target t
    WHERE ik.id = t.id
      AND ik.expires_at <= NOW();

    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_deleted;
END;
$$;

ALTER FUNCTION queue_sec.purge_expired_idempotency_keys(INT) OWNER TO family_queue_definer;
REVOKE ALL ON FUNCTION queue_sec.purge_expired_idempotency_keys(INT) FROM PUBLIC;
REVOKE ALL ON FUNCTION queue_sec.purge_expired_idempotency_keys(INT) FROM family_app;
GRANT EXECUTE ON FUNCTION queue_sec.purge_expired_idempotency_keys(INT) TO family_worker;
