-- =============================================================================
-- Migration 000029 Down: Revert Stage 4.3 P2 Remediation
-- =============================================================================
-- Rollback Note:
--   - Preserves all existing public.bank_transactions and public.accounting_entries
--     ledger rows intact.
--   - Drops public.bank_transaction_split_baselines; any transactions currently
--     in a split state at the time of downgrade will lose their pre-split
--     restoration baseline metadata.
--   - Drops queue_sec.purge_expired_idempotency_keys and its cleanup RLS policies.
-- =============================================================================

REVOKE EXECUTE ON FUNCTION queue_sec.purge_expired_idempotency_keys(INT) FROM family_worker;
DROP FUNCTION IF EXISTS queue_sec.purge_expired_idempotency_keys(INT);

DROP POLICY IF EXISTS rls_idempotency_keys_cleanup_lock ON public.idempotency_keys;
DROP POLICY IF EXISTS rls_idempotency_keys_cleanup_delete ON public.idempotency_keys;
DROP POLICY IF EXISTS rls_idempotency_keys_cleanup_select ON public.idempotency_keys;
REVOKE ALL ON public.idempotency_keys FROM family_queue_definer;

DROP TABLE IF EXISTS public.bank_transaction_split_baselines;
