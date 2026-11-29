-- Down Migration 000024: Roll back unforgeable DB-enforced manual lifecycle overrides.

DROP FUNCTION IF EXISTS public.consume_staged_lifecycle_override(
    UUID, UUID, UUID, UUID, UUID, VARCHAR, VARCHAR, VARCHAR
);

DROP FUNCTION IF EXISTS public.record_staged_lifecycle_override(
    UUID, UUID, UUID, UUID, UUID, VARCHAR, UUID, VARCHAR, TEXT, VARCHAR, VARCHAR
);

DROP TRIGGER IF EXISTS trg_staged_tx_invalidate_lifecycle_override ON public.staged_bank_transactions;
DROP FUNCTION IF EXISTS public.trg_invalidate_staged_lifecycle_override();

DROP TRIGGER IF EXISTS trg_staged_tx_row_revision_guard ON public.staged_bank_transactions;
DROP FUNCTION IF EXISTS public.trg_staged_row_revision_guard();

DROP FUNCTION IF EXISTS public.compute_existing_tx_identity_digest(
    UUID, UUID, UUID, TEXT, TEXT, TEXT, TIMESTAMPTZ, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TEXT
);

DROP FUNCTION IF EXISTS public.compute_staged_identity_digest(
    UUID, UUID, UUID, UUID, INT, INT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT, TEXT, TEXT, TIMESTAMPTZ, TIMESTAMPTZ, TEXT, TEXT, TEXT
);

DROP FUNCTION IF EXISTS public.len_prefix_field(TEXT);

DROP TABLE IF EXISTS public.staged_lifecycle_overrides;

DROP POLICY IF EXISTS rls_cards_admin_select ON public.cards;
DROP POLICY IF EXISTS rls_bank_tx_admin_select ON public.bank_transactions;
DROP POLICY IF EXISTS rls_categories_admin_select ON public.categories;
DROP POLICY IF EXISTS rls_statement_batches_admin_update ON public.statement_import_batches;

ALTER TABLE public.staged_bank_transactions
    DROP COLUMN IF EXISTS row_revision;
