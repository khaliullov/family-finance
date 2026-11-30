# Stage 7.1 Implementation Report — CSV Fallback Completion & Shared Pipeline Dedup Unification

- **Date:** 2026-11-30
- **Repository:** `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`)
- **Branch & Base Commit:** `master` over `64b81dd4406f2ca207437f6cd7a9c9d8656f9899` (`docs(roadmap): add T-Bank integration roadmap and current state`)
- **Working Tree Status:** Uncommitted and unpushed Stage 7.1 implementation (ready for independent adversarial audit; not committed or pushed)
- **PostgreSQL Target:** `PostgreSQL 16.16` (`family_finance_migration_test`), `schema_migrations` version = `30`, `dirty = false`

---

## 1. Scope & Completed Work

Stage 7.1 resolved all seven targeted CSV fallback, shared deduplication, worker permission, provider resolution, and OpenAPI contract gaps without widening into Stage 7.2+ Playwright/live HTTP work:

1. **P0 — Shared Domain Normalization & Bidirectional Cross-Source Deduplication (`CSV <-> Online Sync`):**
   - Added [internal/domain/ingestion.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion.go) defining shared `MaxStatementUploadBytes`, `CanonicalizeDescription`, `SplitCSVDescriptionCandidates`, `DescriptionsMatchCrossSource`, `ComputeCrossSourceFingerprint`, `ComputeCrossSourceCandidateFingerprints`, `ClassifyBankEntryAccounting`, and `NormalizeCardLast4`.
   - Updated [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go) so `CanonicalizeDescription` and `ComputeImportFingerprint` delegate to `internal/domain`, Priority 2 (`queryFingerprintMatches`) matches across canonical + registered `bank_transaction_fingerprint_aliases` candidates (handling second-truncated MSK vs ms UTC timestamps, `debitingTime` differences, and `" - Сообщение"` comment stripping), and Priority 4 removes the `raw_description != $5` blind spot while preserving multi-purchase same-day distinctness.
   - Updated [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go) (`IngestBatch`) to register canonical & cross-source aliases into `bank_transaction_fingerprint_aliases`, deduplicate and settle/cancel CSV-originated (`external_id IS NULL`) rows cleanly in Priority 2.5 (`resolveCrossSourceMatch`), preserve identical-purchase multiplicity via `claimedExistingIDs`, isolate across `(family_id, account_id)` and signed amounts (`purchase` vs `refund`), and fail closed into `reconciliation_discrepancies` (`cross_source_identity` / `booking_status`) on ambiguous CSV pending holds or terminal state conflicts.
2. **P0 — `cancelled` & `OperationType` Accounting Entry Classification in `IngestBatch`:**
   - Replaced the amount-only classification switch in [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go) and [internal/statement/service.go](file:///Volumes/work/work/go/family-finance/internal/statement/service.go) (`PromoteBatch`) with shared `domain.ClassifyBankEntryAccounting`:
     - `booking_status == 'cancelled'` -> `classification = 'excluded'` (never entering active ledger totals while satisfying `trg_bank_tx_split_integrity_deferred` and preserving bank evidence).
     - `operation_type IN ('transfer_out', 'transfer_in')` -> `'transfer'`.
     - `operation_type == 'card_check'` or zero minor amount -> `'excluded'`.
     - `< 0` -> `'expense'`; `> 0` (`refund` / credit) -> `'income'`.
   - Aligned `supportedCurrencies` in [internal/connector/tbank/personal/mapper.go](file:///Volumes/work/work/go/family-finance/internal/connector/tbank/personal/mapper.go) with `JPY` (`392`), `KWD` (`414`), and `BHD` (`048`).
3. **P1 — Canonical Provider Resolution (`"tbank_personal"` + legacy `"tbank"`):**
   - Added `AliasedConnector` interface and `RegisterAlias` / alias lookup in [internal/connector/connector.go](file:///Volumes/work/work/go/family-finance/internal/connector/connector.go) (`Registry`).
   - Updated [internal/connector/tbank/connector.go](file:///Volumes/work/work/go/family-finance/internal/connector/tbank/connector.go) so `PersonalConnector.ProviderCode()` returns `ProviderCodePersonal` (`"tbank_personal"`) and `ProviderAliases()` returns `[]string{ProviderCodeDefault}` (`"tbank"`), updated [internal/connector/tbank/connector_test.go](file:///Volumes/work/work/go/family-finance/internal/connector/tbank/connector_test.go), and removed the ad-hoc string remap in [internal/transaction/validator.go](file:///Volumes/work/work/go/family-finance/internal/transaction/validator.go) so both `Service.SyncConnection` and `Validator.ValidateConnection` resolve canonically through `Registry.Get` without mutating stored DB `provider` values.
4. **P1 — Migration `000030` (`family_worker` Validation Column Grants) & `Validator` Error Propagation:**
   - Added [migrations/000030_stage7_1_worker_validation_grants.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000030_stage7_1_worker_validation_grants.up.sql) and [migrations/000030_stage7_1_worker_validation_grants.down.sql](file:///Volumes/work/work/go/family-finance/migrations/000030_stage7_1_worker_validation_grants.down.sql) granting `family_worker` column-level `UPDATE` only on `(last_validated_at, last_validation_status, last_validation_report_id)` on `public.bank_connections`.
   - Updated `ValidateWorkerPoolSecurity` in [internal/database/pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go) (enforcing the 3 new column grants at `schema_migrations.version >= 30` while keeping v29 migration tests intact).
   - Refactored `Validator.finalizeReport` and callers in [internal/transaction/validator.go](file:///Volumes/work/work/go/family-finance/internal/transaction/validator.go) to return and propagate DB/CAS errors instead of discarding them via `_ = ...`.
   - Updated `TestMigrations_Up_Down_Up` to version `30` and added `TestMigration000030_Stage71WorkerValidationGrants` in [internal/database/migration_test.go](file:///Volumes/work/work/go/family-finance/internal/database/migration_test.go).
5. **P1 — Unambiguous CSV `card_mask` -> `card_id` Resolution:**
   - Added `resolveUniqueCardIDForMask` using `domain.NormalizeCardLast4` in [internal/statement/service.go](file:///Volumes/work/work/go/family-finance/internal/statement/service.go) (`PromoteBatch`) to populate `bank_transactions.card_id` only when `row.CardMask` unambiguously matches 1 `public.cards` row (`masked_pan`) on `(family_id, account_id)`, leaving `card_id = NULL` on 0 matches, `>1` ambiguous matches, other-account cards, or missing masks while preserving `card_mask`.
6. **P2 — Uniform `10 MiB` Statement Size Limit:**
   - Unified `MaxTBankCSVInputSize` ([internal/statement/tbank_csv.go](file:///Volumes/work/work/go/family-finance/internal/statement/tbank_csv.go)), `MaxStatementUploadBytes` ([internal/statement/models.go](file:///Volumes/work/work/go/family-finance/internal/statement/models.go)), `HandleUploadStatement` ([internal/statement/handler.go](file:///Volumes/work/work/go/family-finance/internal/statement/handler.go)), and `UploadAndStage` ([internal/statement/service.go](file:///Volumes/work/work/go/family-finance/internal/statement/service.go)) on `domain.MaxStatementUploadBytes` (`10 * 1024 * 1024` = `10485760` bytes), matching `000013` (`file_size_bytes <= 10485760`).
7. **P2 — OpenAPI Contract Completeness:**
   - Completed `/imports`, `/imports/{id}`, `/imports/{id}/preview`, `/imports/{id}/approve`, `/imports/{id}/promote`, `/imports/{id}/cancel`, `/imports/{id}/override`, added missing `PATCH /imports/{id}/rows/{row_id}`, and added full request/response schemas (`ImportSummary`, `StagedRowPreview`, `ImportPreviewResponse`, `ImportHistoryResponse`, `UpdateStagedRowRequest`, `ApproveBatchRequest`, `ReconciliationOverrideRequest`, `PromotionResult`) in [docs/openapi/v1.yaml](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml) using strict `int64` types for all `_minor` fields.
   - Added `TestOpenAPIV1StatementImportsContract` in [internal/api/openapi_test.go](file:///Volumes/work/work/go/family-finance/internal/api/openapi_test.go).
8. **Roadmap Status Updates (Factual Only; Historical Audits Untouched):**
   - Updated [docs/roadmap/TBANK_INTEGRATION_CURRENT_STATE.md](file:///Volumes/work/work/go/family-finance/docs/roadmap/TBANK_INTEGRATION_CURRENT_STATE.md) and [docs/roadmap/TBANK_INTEGRATION_ROADMAP.md](file:///Volumes/work/work/go/family-finance/docs/roadmap/TBANK_INTEGRATION_ROADMAP.md) to reflect Stage 7.1 implemented-pending-audit state.

---

## 2. Database Privileges Verified (PostgreSQL 16.16)

Queried on `family_finance_migration_test` at version `30`, `dirty = false`:

- `family_worker` `UPDATE` column privileges on `public.bank_connections`:
  `active_operation_type`, `active_sync_token`, `error_message`, `fencing_token`, `initial_import_completed_at`, `last_synced_at`, `last_validated_at`, `last_validation_report_id`, `last_validation_status`, `status`, `sync_cursor`, `sync_locked_until`, `sync_version`, `updated_at`.
- Prohibited columns (`encrypted_credentials`, `session_version`, `credential_hash`, `authorized_by_user_id`, `family_id`, `provider`) verified denied to `family_worker` by `TestMigration000030_Stage71WorkerValidationGrants`.

---

## 3. Verification Results (Observed After Final Code Edit)

| Check | Command | Result |
| :--- | :--- | :--- |
| Formatting | `gofmt -l .` | Clean (0 unformatted files) |
| Diff hygiene | `git diff --check` | Clean (exit 0) |
| OpenAPI YAML syntax | `ruby -e 'require "yaml"; YAML.safe_load(File.read("docs/openapi/v1.yaml")); puts "YAML OK"'` | `YAML OK` |
| Static analysis | `go vet ./...` | Clean (exit 0) |
| Full Go + PG16 suite | `go test -count=1 -p 1 ./...` | **PASS** — all 20 packages `ok` |
| Full Go + PG16 race suite | `go test -race -count=1 -p 1 ./...` | **PASS** — all 20 packages `ok` |

New Stage 7.1 tests added & passing:
- [internal/domain/ingestion_test.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion_test.go) (`TestCanonicalizeAndSplitCSVDescriptionCandidates`, `TestComputeCrossSourceCandidateFingerprints`, `TestClassifyBankEntryAccounting`, `TestNormalizeCardLast4`)
- [internal/database/migration_test.go](file:///Volumes/work/work/go/family-finance/internal/database/migration_test.go) (`TestMigration000030_Stage71WorkerValidationGrants`)
- [internal/transaction/stage71_integration_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_integration_test.go) (`TestStage71_ProviderResolution_TBankPersonalAndLegacyTBank_EndToEnd`, `TestStage71_IngestBatch_CancelledAndOperationTypeClassification_PG16`, `TestStage71_IngestBatch_CrossSourceDedup_EdgeCases_PG16`)
- [internal/statement/stage71_statement_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_statement_test.go) (`TestStage71_PromoteBatch_CardResolution_PG16`, `TestStage71_SizeLimit10MiB_Boundaries`, `TestStage71_EndToEnd_OnlineAndCSV_BidirectionalInteroperability_PG16`)
- [internal/api/openapi_test.go](file:///Volumes/work/work/go/family-finance/internal/api/openapi_test.go) (`TestOpenAPIV1StatementImportsContract`)

---

## 4. Next Recommended Gate

Stop here and submit the uncommitted working tree for an **independent read-only adversarial audit of Stage 7.1** before proceeding to Stage 7.2 (`tbank-capture` passive request discovery).
