# Stage 7.1-R1 — Adversarial Remediation Report

## Status & Governance

- **Repository:** `github.com/khaliullov/family-finance`
- **Branch / Base Commit:** `master` at `73e025094b5f809613cce2fc597fec81044f1c4e` (`docs(audit): record Stage 7.1 independent adversarial audit report`)
- **Working Tree State:** Uncommitted and unpushed (intentional, awaiting independent re-audit)
- **PostgreSQL:** `PostgreSQL 16.16` (via `shared-postgres` container; `family_finance_migration_test` at schema migration version `31`, `dirty = false`)
- **Acceptance Status:** **NOT ACCEPTED** — Stage 7.1 remains **NOT ACCEPTED** pending a fresh independent adversarial re-audit of this remediation. Stage 7.2 has **NOT** been started.
- **Historical Files & Migrations Preserved:** `docs/audits/STAGE_7_1_INDEPENDENT_ADVERSARIAL_AUDIT.md` and existing migrations `000001`–`000030` remain unmodified.

---

## Executive Summary

All six confirmed findings (`ADV-71-001` through `ADV-71-006`) from the independent Stage 7.1 adversarial audit have been remediated or investigated and documented without compromising PostgreSQL `FORCE ROW LEVEL SECURITY`, integer minor-unit math, tenant/account isolation, CSV fallback, or backward provider compatibility (`tbank_personal` and legacy `tbank`).

| Finding | Severity | Status | Summary of Remediation / Resolution |
| --- | --- | --- | --- |
| `ADV-71-001` | P0 | Remediated | Removed independent `postedClose`/`postedMatch` exact-duplicate bypasses and removed batch `SettledTime`-keyed hash generation from `ComputeCrossSourceCandidateFingerprints`; enforced authoritative `TransactionTime` (`<= 2s`) across both online ingest and CSV Priority 2/4 deduplication. |
| `ADV-71-002` | P1 | Remediated | Extracted shared integer-only MCC-aware settlement variance policy (`internal/domain/settlement.go`), widened cross-source SQL candidate retrieval exclusively for unlinked `pending` holds on incoming `posted` events, and enabled deterministic adjusted settlement via `TransitionPendingToPosted` while failing closed on out-of-bounds/ambiguous holds. |
| `ADV-71-003` | P1 | Remediated | Added deterministic closeness ranking (`txDiff ASC`, `amountExact DESC`, `created_at ASC`, `id ASC`) and fail-closed multiplicity/metadata parity checks in both `resolveCrossSourceMatch` (`ingest.go`) and `statement/dedup.go` Priority 4 Pass 1, routing ambiguous/tied holds and unverified duplicate collapses to `reconciliation_discrepancies` / `pending` review. |
| `ADV-71-004` | P2 | Remediated | Added reversible Migration `000031` (`queue_sec.get_schema_migration_status()`, `SECURITY DEFINER`, `OWNER TO family_admin`, `EXECUTE` granted solely to `family_admin` & `family_worker`), updated `ValidateWorkerPoolSecurity` to require and verify it strictly fail-closed, and preserved direct `SELECT` denial on `public.schema_migrations` for `family_worker`. |
| `ADV-71-005` | P2 | Remediated | Introduced lease-aware `CanValidateConnectionWithLease` across `Validator.ValidateConnection` and `Handler.HandleTriggerValidation`, added `fencing_token` CAS hardening + best-effort non-CAS lock cleanup in `finalizeReport`, and verified automatic expired-lease recovery under concurrent workers. |
| `ADV-71-006` | P3/INFO | Investigated & Documented | Verified `bank_transactions.operation_type` CHECK constraint (`000001`), fixture schemas, mappers (`personal/mapper.go`, `statement/tbank_csv.go`), and `domain.ClassifyBankEntryAccounting` parity; documented architectural rationale and future migration path without altering schema `000001`. |

---

## Detailed Finding-by-Finding Remediation

### 1. ADV-71-001 (P0) — False Transaction Suppression via `postedClose` / `postedMatch` and `SettledTime` Alias Hashing

**Root Causes Fixed:**
1. Both `internal/transaction/ingest.go` (`postedClose` in `resolveCrossSourceMatch`) and `internal/statement/dedup.go` (Priority 4 Pass 1 `postedMatch`) treated `abs(PostedTime - SettledTime) <= 2s` as sufficient independent proof of an exact duplicate even when authoritative `TransactionTime` differed by hours (e.g., `10:00:00Z` vs `14:00:00Z` sharing midnight clearing `2026-04-16T00:00:00Z`).
2. `domain.ComputeCrossSourceCandidateFingerprints` additionally emitted `{settled: &stExact}` and `{settled: &stTrunc}` hashes keyed solely on `SettledTime`, causing `ComputeCrossSourceFingerprint` to collide distinct purchases onto the same hash in `bank_transaction_fingerprint_aliases` and Priority 2 / `c.matchedByHash`.

**Changes:**
- [internal/domain/ingestion.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion.go): Updated `ComputeCrossSourceCandidateFingerprints` to generate cross-source lookup candidates/aliases strictly from authoritative operation time (`txExact`, `txTrunc`), omitting `settledTime`-keyed hashes.
- [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go): Removed `postedClose` and `c.matchedByHash`-based bypass of `txClose`; anchored SQL search window on `dto.TransactionTime.UTC()`; required `absDuration(bt.TransactionTime, dto.TransactionTime) <= 2s` for all same-status duplicate matches and terminal conflict checks.
- [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go): Removed `postedMatch` from Priority 4 Pass 1, anchored Priority 4 query window on `st.TransactionTime.UTC()`, and added a same-status `> 2s` guard in Priority 2 against legacy `SettledTime`-hashed rows.

**Before vs After DB State (PostgreSQL 16 Reproduction):**
- **Before:** Purchase A (`10:00`, `-50000 RUB`, `"Coffee Shop"`, `posted_time = 2026-04-16T00:00:00Z`) + Purchase B (`14:00`, `-50000 RUB`, `"Coffee Shop"`, `SettledTime = 2026-04-16T00:00:00Z`) collapsed into **1** row (`SUM = -50000 RUB`) with `TransactionsSkipped = 1`.
- **After (`TestStage71R1_ADV71001_NoFalseSuppressionOnSharedPostedTime` & `TestStage71R1_CSV_ADV71001_NoFalseSuppressionOnSharedPostedTime`):**
  - Online ingest inserts Purchase B cleanly (`TransactionsIngested = 1`, `TransactionsSkipped = 0`), producing **2** distinct `bank_transactions` and `accounting_entries` rows (`SUM = -100000 RUB`).
  - Alias table contains `0` `settledTime`-keyed midnight hashes.
  - CSV Priority 2 returns `DuplicateStatusNew` / `ResolutionActionCommit` for Purchase B against a legacy `SettledTime`-hashed row; Priority 4 Pass 1 never false-confirms against the `10:00` row. True cross-source duplicates within `<= 2s` on `TransactionTime` still deduplicate cleanly (`1` row, `-50000 RUB`).

---

### 2. ADV-71-002 (P1) — Pending-to-Posted Amount Variance Double Counting

**Root Causes Fixed:**
- `resolveCrossSourceMatch` in `internal/transaction/ingest.go` enforced exact SQL `bt.account_amount_minor = $3`, causing CSV pending holds (`external_id IS NULL`) whose clearing amount adjusted within valid tip/rounding/FX bounds (e.g., `-100000 RUB` -> `-110000 RUB`) to miss cross-source matching completely and insert a duplicate `posted` row.

**Changes:**
- [internal/domain/settlement.go](file:///Volumes/work/work/go/family-finance/internal/domain/settlement.go): Extracted the integer-only, overflow-safe, currency- and MCC-aware `IsSettlementAmountWithinBounds` and `IsWithinLifecycleTimeWindow` policy (`CurrencySettlementPolicy`, 128-bit BPS checks, `IsTippingEligibleMCCPair`) for unified reuse across `statement` and `transaction`.
- [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go): Delegated settlement bounds and lifecycle window checks to `internal/domain`.
- [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go): Widened SQL candidate query strictly when `bookingStatus == 'posted'` AND `bt.booking_status = 'pending' AND bt.external_id IS NULL` with matching currency and non-zero amount sign in `[-14d, +48h]`; gated matching on `domain.DescriptionsMatchCrossSource` (or matching merchant names), `CardID` compatibility, `IsWithinLifecycleTimeWindow`, and `IsSettlementAmountWithinBounds`; updated via `TransitionPendingToPosted` preserving original `amount_minor` while updating `account_amount_minor`, `posted_time`, `external_id`, and `accounting_entries.amount_minor`.

**Before vs After DB State (PostgreSQL 16 Reproduction):**
- **Before:** Pending hold `-100000 RUB` (MCC `5812`) + incoming posted `-110000 RUB` left the hold `pending` and inserted a second `posted` row (`2` rows, `-210000 RUB` net ledger impact).
- **After (`TestStage71R1_ADV71002_PendingToPostedVarianceSettlement`):**
  - Within bounds (`-100000` -> `-110000` on MCC `5812`): `TransactionsUpdated = 1`, `TransactionsIngested = 0`; **1** row in `bank_transactions` (`booking_status = 'posted'`, `amount_minor = -100000`, `account_amount_minor = -110000`, `external_id = 'op_tip_posted_1'`) and `accounting_entries.amount_minor = -110000`.
  - Out of bounds (`+80%`): fails closed without modifying the pending hold (`hold` remains `pending`, `TransactionsUpdated = 0`).
  - Ambiguous `>1` pending holds within variance: fails closed into `reconciliation_discrepancies` (`cross_source_identity`, `TransactionsUpdated = 0`).

---

### 3. ADV-71-003 (P1) — Unchecked Multiplicity & Non-Deterministic `[0]` Candidate Selection

**Root Causes Fixed:**
- `resolveCrossSourceMatch` picked `exactMatches[0]` (ordered by DB `transaction_time ASC, created_at ASC`, ignoring proximity `absDuration(bt.TransactionTime, dto.TransactionTime)` and batch multiplicity) and `statement/dedup.go` Priority 4 Pass 1 picked the first `<= 2s` match via `break` without tie-checking or multiplicity parity.

**Changes:**
- [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go): Sorted `exactMatches` deterministically by `(txDiff ASC, sameStatus DESC, amountExact DESC, created_at ASC, id ASC)`; extracted top `bestTier` matching `bestDiff`; failed closed with `reconciliation_discrepancies` (`ambiguous_pending_candidates` / `ambiguous_exact_candidates`) when tied pending holds exist or when tied same-status duplicates lack homogeneous metadata (`RawDescription`, `OperationType`, `MCC`, `CardID`, `MerchantName`, `ExternalID`) or batch cardinality parity (`remainingCompatible < len(bestTier)`). `settlementPending` > 1 always fails closed to `reconciliation_discrepancies`.
- [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go): Sorted Pass 1 matches by `(txDiff ASC, id ASC)`; confirmed unique best match (`0s` beats `1s`); required homogeneous metadata plus remaining batch cardinality parity (`remainingCompatible >= len(bestTier)`) for ties, failing closed to `DuplicateStatusPotential` / `ResolutionActionPending` otherwise.

**Verified Behavior (`TestStage71R1_ADV71003_*` & `TestStage71R1_CSV_ADV71003_*`):**
- `0s`-exact row inserted *after* `1s`-drift row is deterministically selected (`idExact` chosen, `idDrift` untouched).
- `1` incoming row against `2` homogeneous posted DB rows fails closed (`reconciliation_discrepancies` / `ResolutionActionPending`).
- `2` incoming rows against `2` heterogeneous (`MCC 5812` vs `5411`) DB rows fail closed (`reconciliation_discrepancies`).
- `2` concurrent worker goroutines running `IngestBatch` serialize cleanly (`totalUpdated = 1`, `totalIngested = 0`, single settled row `-108000 RUB`).

---

### 4. ADV-71-004 (P2) — Ineffective Migration `>= 30` Worker Privilege Validation

**Root Causes Fixed:**
- `ValidateWorkerPoolSecurity` in `internal/database/pool.go` queried `public.schema_migrations` directly as `family_worker`, which lacks `SELECT` privilege on `public.schema_migrations` (`SQLSTATE 42501`), causing `verErr != nil` to silently skip `last_validated_at`, `last_validation_status`, and `last_validation_report_id` checks even on v30+.

**Changes:**
- [migrations/000031_stage7_1_r1_worker_schema_version_fn.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000031_stage7_1_r1_worker_schema_version_fn.up.sql) & [.down.sql](file:///Volumes/work/work/go/family-finance/migrations/000031_stage7_1_r1_worker_schema_version_fn.down.sql): Created narrow read-only `queue_sec.get_schema_migration_status()` (`SECURITY DEFINER`, `OWNER TO family_admin`, `SET search_path = pg_catalog, public`, returning `(version BIGINT, dirty BOOLEAN)`) with `EXECUTE` granted only to `family_admin` and `family_worker` (`REVOKE` from `PUBLIC` and `family_app`).
- [internal/database/pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go): Updated `ValidateWorkerPoolSecurity` to require `EXECUTE` on `queue_sec.get_schema_migration_status()`, verify its `prosecdef`, non-superuser owner, `search_path`, and lack of `PUBLIC`/`family_app` `EXECUTE` grants, fail closed on any error/dirty state/version `< 31`, enforce `UPDATE` grants on `last_validated_at`, `last_validation_status`, and `last_validation_report_id`, and assert `family_worker` still has zero direct `SELECT` on `public.schema_migrations`.
- [internal/database/migration_test.go](file:///Volumes/work/work/go/family-finance/internal/database/migration_test.go) & [internal/database/tenant_test.go](file:///Volumes/work/work/go/family-finance/internal/database/tenant_test.go): Updated `TestMigrations_Up_Down_Up` to `31`; preserved prior migration tests (`TestMigration000028`..`000030`) with fail-closed assertions prior to `v31` and pass assertions after `v31`; added `TestMigration000031_Stage71R1WorkerVersionValidation` and expanded `TestValidateWorkerPoolSecurity_FailsWhenPrivilegeMissing` to cover `last_validated_at`, `last_validation_status`, `last_validation_report_id`, `get_schema_migration_status()` revocations/dirty state, and `schema_migrations` `42501` denial.

---

### 5. ADV-71-005 (P2) — Permanent `validating` Lock-Out After Lease Expiry / Finalization Failure

**Root Causes Fixed:**
- `Validator.ValidateConnection` and `Handler.HandleTriggerValidation` called `CanValidateConnection(status)`, which unconditionally rejected `ConnectionStateValidating` even after `sync_locked_until` expired, permanently stranding connections if a worker crashed or `finalizeReport` failed after Step 1.

**Changes:**
- [internal/transaction/state_machine.go](file:///Volumes/work/work/go/family-finance/internal/transaction/state_machine.go): Preserved strict `CanValidateConnection` behavior and added `CanValidateConnectionWithLease`, permitting safe atomic takeover when `status == 'validating'` only if `activeOpType` is unset or `'validation'` AND the lease is expired (`activeSyncToken == nil || syncLockedUntil == nil || !syncLockedUntil.After(now)`).
- [internal/transaction/validator.go](file:///Volumes/work/work/go/family-finance/internal/transaction/validator.go): Switched Step 1 lock-expiry comparison to database `NOW()` (`sync_locked_until <= NOW()`), captured `RETURNING fencing_token`, enforced `AND fencing_token = $9` in `finalizeReport`, and added best-effort `releaseFailedValidationLock` fenced by `(active_sync_token, fencing_token, status = 'validating')` on non-CAS finalization failures.
- [internal/transaction/handler.go](file:///Volumes/work/work/go/family-finance/internal/transaction/handler.go): Switched pre-flight validation check to `CanValidateConnectionWithLease` with `NOW()` and hardened async `validation_pending` CAS transition to clear expired locks atomically.
- Tests ([internal/transaction/state_machine_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/state_machine_test.go), [internal/transaction/stage71_r1_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r1_remediation_test.go)): Verified unit boundary matrix, active-lease rejection, automatic expired-lease recovery as `family_worker`, single-winner mutual exclusion under competing recovery goroutines, and stale-worker `finalizeReport` CAS rejection.

---

### 6. ADV-71-006 (P3/INFO) — Transfer-Income Classification Observation

**Investigation Findings:**
- PostgreSQL schema [migrations/000001_initial_schema.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000001_initial_schema.up.sql) restricts `bank_transactions.operation_type` via CHECK constraint to `('purchase', 'refund', 'transfer_out', 'transfer_in', 'atm_cash', 'fee', 'card_check')`; there is no `'income'` or `'salary'` enum value at the raw bank ledger layer.
- Both T-Bank Personal online mapper ([internal/connector/tbank/personal/mapper.go](file:///Volumes/work/work/go/family-finance/internal/connector/tbank/personal/mapper.go), tested in `TestClassifyOperation`) and T-Bank CSV mapper ([internal/statement/tbank_csv.go](file:///Volumes/work/work/go/family-finance/internal/statement/tbank_csv.go)) apply identical conservative rules: explicit merchant refunds map to `"refund"`, while non-refund positive credits (P2P incoming transfers, salary credits, cash-in, interest, cashback) map to `"transfer_in"` so non-refund credits never corrupt refund tracking.
- Upstream T-Bank Personal payloads ([internal/connector/tbank/personal/testdata/operations_timeline.json](file:///Volumes/work/work/go/family-finance/internal/connector/tbank/personal/testdata/operations_timeline.json), e.g., `op_1003` `"Пополнение счета зарплата"` with `"type": "Credit"`, `"isInner": false`, and no structured salary category) do not reliably distinguish external salary/income from transfers without narrative heuristics or user categorization.
- `domain.ClassifyBankEntryAccounting` ([internal/domain/ingestion.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion.go)) intentionally maps `transfer_in`/`transfer_out` uniformly to `accounting_entries.classification = 'transfer'` across both CSV and Online ingestion until explicit categorization or a dedicated future schema migration widens `bank_transactions.operation_type`. Documented inline in `domain/ingestion.go` cleanly without altering schema `000001`.

---

## Verification Ledger (Observed Command Results After Final Edit)

1. `gofmt -l .` -> Clean (0 files listed).
2. `git diff --check` -> Clean (exit code 0, no whitespace errors).
3. `ruby -rdate -ryaml -e 'Dir.glob("docs/openapi/*.{yaml,yml}").each { |f| YAML.safe_load(File.read(f), permitted_classes: [Date, Time]); puts "OK: #{f}" }'` -> `OK: docs/openapi/v1.yaml` (exit code 0).
4. `go vet ./...` -> Clean (exit code 0).
5. `go test -count=1 -p 1 ./...` -> All 20 Go packages **PASS** (exit code 0).
6. `go test -race -count=1 -p 1 ./...` -> All 20 Go packages **PASS** with race detector enabled (exit code 0).
7. Migration & security tests verified in `internal/database`: `TestMigrations_Up_Down_Up`, `TestMigration000028`..`TestMigration000031`, `TestValidateWorkerPoolSecurity_*` all **PASS** cleanly on PostgreSQL 16.16 (`schema_migrations` version `31`, `dirty = false`).
