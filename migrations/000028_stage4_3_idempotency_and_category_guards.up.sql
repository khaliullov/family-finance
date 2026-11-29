-- =============================================================================
-- Migration 000028: Stage 4.3 Persistent HTTP Idempotency & Category Archive Guards
-- =============================================================================
-- Additive, least-privilege schema enhancements for Stage 4.3:
--   1. public.idempotency_keys: crash-safe, tenant-scoped, user-scoped HTTP
--      idempotency ledger committed atomically in the same ACID transaction
--      as financial mutations.
--   2. public.categories: soft-archival columns (is_archived, archived_at),
--      archive-state consistency constraint, self-parent prevention constraint,
--      and active-category listing index.
--
-- Security Invariants Preserved:
--   - Zero SECURITY DEFINER functions; zero BYPASSRLS changes.
--   - FORCE ROW LEVEL SECURITY enabled on public.idempotency_keys.
--   - Least-privilege grants: family_app gets SELECT, INSERT, DELETE only
--     (no UPDATE); family_worker and PUBLIC receive zero access.
--   - Table owned by family_admin with trg_enforce_tenant_immutability().
--   - Zero changes to existing financial tables' cascade semantics or data.
-- =============================================================================

-- -----------------------------------------------------------------------------
-- 1. Persistent Tenant-Scoped HTTP Idempotency Ledger
-- -----------------------------------------------------------------------------
CREATE TABLE public.idempotency_keys (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    family_id       UUID NOT NULL REFERENCES public.families(id) ON DELETE CASCADE,
    user_id         UUID NOT NULL,
    route_key       VARCHAR(120) NOT NULL,
    key_hash        VARCHAR(64) NOT NULL,
    request_hash    VARCHAR(64) NOT NULL,
    response_status SMALLINT NOT NULL,
    response_body   JSONB NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL,

    CONSTRAINT uq_idempotency_keys_tenant UNIQUE (family_id, id),
    CONSTRAINT uq_idempotency_keys_scope UNIQUE (family_id, user_id, route_key, key_hash),
    CONSTRAINT fk_idempotency_keys_member FOREIGN KEY (family_id, user_id)
        REFERENCES public.family_members(family_id, user_id) ON DELETE CASCADE,
    CONSTRAINT chk_idempotency_route_key_nonempty CHECK (BTRIM(route_key) <> ''),
    CONSTRAINT chk_idempotency_key_hash_hex CHECK (key_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT chk_idempotency_req_hash_hex CHECK (request_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT chk_idempotency_response_status CHECK (response_status BETWEEN 200 AND 299),
    CONSTRAINT chk_idempotency_expiry_order CHECK (expires_at > created_at)
);

CREATE INDEX idx_idempotency_keys_expires_at
    ON public.idempotency_keys (family_id, expires_at);

ALTER TABLE public.idempotency_keys OWNER TO family_admin;

CREATE TRIGGER trg_immutability_idempotency_keys
    BEFORE UPDATE OF family_id ON public.idempotency_keys
    FOR EACH ROW
    EXECUTE FUNCTION public.trg_enforce_tenant_immutability();

ALTER TABLE public.idempotency_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.idempotency_keys FORCE ROW LEVEL SECURITY;

CREATE POLICY rls_idempotency_keys_app
    ON public.idempotency_keys
    FOR ALL
    TO family_app
    USING (family_id = get_current_family_id())
    WITH CHECK (family_id = get_current_family_id());

REVOKE ALL ON public.idempotency_keys FROM PUBLIC;
REVOKE ALL ON public.idempotency_keys FROM family_worker;
GRANT SELECT, INSERT, DELETE ON public.idempotency_keys TO family_app;

-- -----------------------------------------------------------------------------
-- 2. Custom Category Soft-Archival & Self-Parent Prevention Guards
-- -----------------------------------------------------------------------------
ALTER TABLE public.categories
    ADD COLUMN is_archived BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN archived_at TIMESTAMPTZ;

ALTER TABLE public.categories
    ADD CONSTRAINT chk_categories_not_self_parent
        CHECK (parent_id IS DISTINCT FROM id),
    ADD CONSTRAINT chk_categories_archived_consistency
        CHECK (
            (is_archived = FALSE AND archived_at IS NULL) OR
            (is_archived = TRUE AND archived_at IS NOT NULL)
        );

CREATE INDEX idx_categories_family_active
    ON public.categories (family_id, is_archived, is_system DESC, name ASC, id ASC);
