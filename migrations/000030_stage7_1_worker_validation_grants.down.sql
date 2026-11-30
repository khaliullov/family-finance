-- =============================================================================
-- Rollback Migration 000030: Stage 7.1 Worker Validation Grants
-- Revokes the column-level UPDATE grants added for Validator finalizeReport.
-- =============================================================================

REVOKE UPDATE (last_validated_at, last_validation_status, last_validation_report_id)
    ON public.bank_connections FROM family_worker;
