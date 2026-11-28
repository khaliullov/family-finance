-- Migration 000018 Down: Fail-Closed Preservation of All Historical User Decisions
-- 1. Strict fail-closed guard across ALL staged_bank_transactions rows (active, approved, committed, cancelled, rejected, failed).
--    No session variable or bypass flag is permitted. Prevents any accidental downgrade that would lead to
--    lossy rewriting of historical release_pending or cancellation_update user decisions in migration 000016 down.
DO $$
DECLARE
    v_affected_count INT;
BEGIN
    SELECT COUNT(*) INTO v_affected_count
    FROM public.staged_bank_transactions
    WHERE resolution_action = 'release_pending'
       OR duplicate_status = 'cancellation_update';

    IF v_affected_count > 0 THEN
        RAISE EXCEPTION 'Cannot downgrade migration 000018: % staged row(s) (active or historical) contain release_pending or cancellation_update decisions. Downgrading would expose historical user intent to destructive rewriting. Resolve active batches and execute the documented archive_staged_cancellation_decisions_for_downgrade() administrative procedure before downgrading.', v_affected_count;
    END IF;
END $$;

-- 2. Drop administrative archival procedure and decision-preservation trigger
DROP FUNCTION IF EXISTS public.archive_staged_cancellation_decisions_for_downgrade(TEXT);
DROP TRIGGER IF EXISTS trg_staged_tx_preserve_cancellation_decisions ON public.staged_bank_transactions;
DROP FUNCTION IF EXISTS public.trg_record_staged_cancellation_decision();

-- 3. Remove card_mask immutability trigger and column from bank_transactions
DROP TRIGGER IF EXISTS trg_immutability_bank_tx_card_mask ON public.bank_transactions;
DROP FUNCTION IF EXISTS public.trg_enforce_bank_tx_card_mask_immutability();
ALTER TABLE public.bank_transactions DROP COLUMN IF EXISTS card_mask;

-- 4. Restore v17 2-column FK on bank_transaction_fingerprint_aliases
ALTER TABLE public.bank_transaction_fingerprint_aliases
    DROP CONSTRAINT IF EXISTS fk_bt_fingerprint_aliases_tx;

ALTER TABLE public.bank_transaction_fingerprint_aliases
    ADD CONSTRAINT fk_bt_fingerprint_aliases_tx
    FOREIGN KEY (family_id, bank_transaction_id)
    REFERENCES public.bank_transactions(family_id, id)
    ON DELETE CASCADE;
