-- =============================================================================
-- Migration 000030: Stage 7.1 Worker Validation Grants
-- Grants family_worker column-level UPDATE privileges required by Validator
-- finalizeReport to persist last_validated_at, last_validation_status, and
-- last_validation_report_id on public.bank_connections without widening access
-- to credentials, session_version, or tenant/ownership columns.
-- =============================================================================

GRANT UPDATE (last_validated_at, last_validation_status, last_validation_report_id)
    ON public.bank_connections TO family_worker;
