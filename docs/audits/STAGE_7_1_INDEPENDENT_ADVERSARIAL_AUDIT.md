# Stage 7.1 — Independent Adversarial Audit Report

- **Audit Target:** Stage 7.1 — CSV Fallback Completion & Shared Pipeline Dedup Unification
- **Repository:** `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`)
- **Audit Mode:** Strictly read-only independent code, PostgreSQL 16.16, concurrency, OpenAPI, and controlled mutation audit
- **Audit Date:** 2026-11-30
- **Executive Verdict:** **`FAIL`** — **Stage 7.1 is NOT ACCEPTED.**
  - Confirmed findings: **1 P0 (`ADV-71-001`)**, **2 P1 (`ADV-71-002`, `ADV-71-003`)**, **2 P2 (`ADV-71-004`, `ADV-71-005`)**, **1 P3 / INFO group (`ADV-71-006`)**.

---

## 1. Executive Verdict

While Stage 7.1 fixes `family_worker` validation column privileges in Migration `000030`, unifies the `10 MiB` upload limit, adds CSV `card_id` resolution, completes `/imports*` OpenAPI contracts, eliminates silent error suppression in `Validator.finalizeReport`, introduces `cancelled -> excluded` / `transfer_* -> transfer` accounting classification, and resolves canonical `"tbank_personal"` + legacy `"tbank"` connectors safely under concurrency, **independent adversarial testing against PostgreSQL 16.16 reproduced one P0 silent transaction-loss defect, two P1 cross-source dedup/settlement defects, and two P2 security/operational defects**. Stage 7.1 **must not be accepted** until `ADV-71-001` through `ADV-71-005` are remediated.

---

## 2. Exact Verified Audit Baseline

Observed directly prior to writing this audit report:

- **Git Root:** `/Volumes/work/work/go/family-finance`
- **Branch & Tracking:** `master` (`## master...origin/master`)
- **HEAD SHA:** `5ebe7b23d2e70a161dc55437474f471e1e099121` (`feat(statement,transaction,db): unify Stage 7.1 CSV fallback and dedup`)
- **Prior Base Commit:** `64b81dd4406f2ca207437f6cd7a9c9d8656f9899` (`docs(roadmap): add T-Bank integration roadmap and current state`)
- **Working Tree Before Audit Report Creation:** Clean (`git status --short` empty; Stage 7.1 was already committed into `5ebe7b2`, whereas `STAGE_7_1_IMPLEMENTATION_REPORT.md` described it as uncommitted).
- **PostgreSQL Engine & Schema State:** `PostgreSQL 16.16 on aarch64-unknown-linux-musl`, `schema_migrations` version = `30`, `dirty = false`.
- **Stage 7.1 Diff Scope Inspected (`git diff --stat 64b81dd..5ebe7b2` — 24 files, +2952/-157):**
  - Migrations: `migrations/000030_stage7_1_worker_validation_grants.{up,down}.sql`
  - Shared domain: `internal/domain/ingestion.go`, `internal/domain/ingestion_test.go`
  - Connectors: `internal/connector/connector.go`, `internal/connector/tbank/connector.go`, `internal/connector/tbank/connector_test.go`, `internal/connector/tbank/personal/mapper.go`
  - Database & pool validator: `internal/database/pool.go`, `internal/database/migration_test.go`
  - Ingestion & validator: `internal/transaction/ingest.go`, `internal/transaction/validator.go`, `internal/transaction/stage71_integration_test.go`
  - Statement CSV pipeline: `internal/statement/models.go`, `internal/statement/tbank_csv.go`, `internal/statement/handler.go`, `internal/statement/service.go`, `internal/statement/dedup.go`, `internal/statement/stage71_statement_test.go`
  - Contract & docs: `docs/openapi/v1.yaml`, `internal/api/openapi_test.go`, `docs/audits/STAGE_7_1_IMPLEMENTATION_REPORT.md`, `docs/roadmap/TBANK_INTEGRATION_CURRENT_STATE.md`, `docs/roadmap/TBANK_INTEGRATION_ROADMAP.md`
  - Protected Stage 3 / 4 / 6B audit files and `migrations/000001`–`000029`: unmodified.

---

## 3. Confirmed Adversarial Findings (P0 / P1 / P2 / P3)

### `ADV-71-001` — P0: False Transaction Suppression via `postedClose` / `postedMatch` on Shared Clearing Timestamps

- **Severity:** **P0** (Silent loss of legitimate financial transactions across both `CSV -> Online` and `Online -> CSV` paths)
- **Locations:**
  - [internal/transaction/ingest.go:800-807](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L800-L807)
  - [internal/statement/dedup.go:2559-2567](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L2559-L2567)
- **Root Cause:**
  In `resolveCrossSourceMatch` (`ingest.go:804`) and CSV Priority 4 Pass 1 (`dedup.go:2567`), exact duplicate identity is accepted whenever `txClose || postedClose` (`absDuration(bt.PostedTime, settledTime) <= 2s`) regardless of a multi-hour discrepancy in `TransactionTime`. Bank batch clearing timestamps (`posted_time` / `SettledTime`) routinely collapse to midnight UTC/MSK for all transactions cleared in the same settlement cycle.
- **Reproduction Steps (Verified on PostgreSQL 16.16 in Disposable Audit Harness):**
  1. Purchase 1 (`-35000` RUB, `"Coffee Spot"`, `TransactionTime = 2026-04-15T10:00:00Z`, `PostedTime = 2026-04-16T00:00:00Z`) exists in DB from CSV (`external_id = NULL`).
  2. Online sync ingests distinct afternoon Purchase 2 (`op_afternoon`, `-35000` RUB, `"Coffee Spot"`, `TransactionTime = 2026-04-15T14:00:00Z`, `SettledTime = 2026-04-16T00:00:00Z`).
  3. Reversely: Online syncs Purchase 1 (`10:00:00Z`, `SettledTime = 2026-04-16T00:00:00Z`), then CSV stages Purchase 2 (`14:00:00Z`, `SettledTime = 2026-04-16T00:00:00Z`).
- **Actual Impact:**
  - `CSV -> Online`: `IngestBatch` returned `TransactionsIngested=0, TransactionsSkipped=1`, silently dropping the afternoon purchase.
  - `Online -> CSV`: `MatchStagedRows` returned `duplicate_status=confirmed_duplicate, resolution_action=skip_duplicate`, silently dropping the afternoon purchase on promotion.
- **Recommended Remediation:**
  Never match two transactions as an exact cross-source duplicate solely on `postedClose` / `postedMatch`. Require `txClose` (`|bt.TransactionTime - dto.TransactionTime| <= 2s`) OR exact matching canonical/alias fingerprint hashes tied to matching operation timestamps.
- **Test Evidence:** Disposable probe `TestAuditProbe_CrossSource_PostedCloseFalseMerge_PG16` failed both subtests as predicted.

---

### `ADV-71-002` — P1: Cross-Source Pending-to-Posted Settlement Double Counting on Amount Adjustment

- **Severity:** **P1** (Duplicate active ledger expenses when a CSV pending authorization hold clears via Online sync with a modified amount)
- **Location:** [internal/transaction/ingest.go:733](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L733) (`resolveCrossSourceMatch`)
- **Root Cause:**
  `resolveCrossSourceMatch` filters SQL candidates with strict equality `AND bt.account_amount_minor = $3`. CSV pending holds carry `external_id = NULL` and `external_auth_id = NULL`. When a pending authorization hold (e.g., hotel/delivery/FX hold `-45000` / `-450.00 RUB`) settles in Online `IngestBatch` for `-40000` (`-400.00 RUB`), Priority 1, Priority 2, and Priority 2.5 all miss the pending CSV row.
- **Reproduction Steps (Verified on PostgreSQL 16.16 in Disposable Audit Harness):**
  1. Seed CSV `pending` hold (`-45000` RUB, `"Hotel Deposit"`, `external_id = NULL`).
  2. Run `IngestBatch` with settled `posted` operation (`op_hotel_adj`, `-40000` RUB, `"Hotel Deposit"`, same `TransactionTime`, `SettledTime = +24h`, `external_auth_id = nil`).
- **Actual Impact:**
  `IngestBatch` returned `TransactionsIngested=1, TransactionsUpdated=0`, inserting `-40000` as a brand-new `posted` row while leaving the `-45000` CSV `pending` row open (`booking_status = 'pending'`, active `accounting_entries` count = `2`, sum = `-85000` instead of `-40000`).
- **Recommended Remediation:**
  Extend `resolveCrossSourceMatch` for `bt.booking_status = 'pending' AND bt.external_id IS NULL` within `[-14d, +48h]` to support integer-bps conservative amount adjustments parity-aligned with `statement/dedup.go` Priority 3 (`settlementGeneralBothChangedMaxBps` / currency bounds) on unique unambiguous pending holds, failing closed into `reconciliation_discrepancies` when multiple holds could match.
- **Test Evidence:** Disposable probe `TestAuditProbe_CrossSource_MultiplicityAndAmountVariance_PG16/CSV_pending_450_settled_by_Online_400_amount_variance` reproduced `count=2, sum=-85000`.

---

### `ADV-71-003` — P1: Fail-Open Settlement & Unchecked Multiplicity in `exactMatches` and Priority 4 Pass 1

- **Severity:** **P1** (Arbitrary settlement of ambiguous pending holds and unguarded multiplicity collapse within `±2s`)
- **Locations:**
  - [internal/transaction/ingest.go:750,800-807,851-893](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L851-L893)
  - [internal/statement/dedup.go:2550-2575](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L2550-L2575)
- **Root Cause:**
  1. `resolveCrossSourceMatch` fails closed when `len(fuzzyPending) > 1` (`ingest.go:939`), **but fails open when `len(exactMatches) > 1`**: it unconditionally picks `exactMatches[0]` (`ingest.go:852`) and executes `TransitionPendingToPosted` even when multiple ambiguous `pending` holds exist at the exact timestamp.
  2. When two transactions exist 1 second apart (`10:20:30` and `10:20:31`), `ORDER BY bt.transaction_time ASC` (`ingest.go:750`) places the `1s`-drifted row (`10:20:30`) ahead of the exact `0s`-match (`10:20:31`) inside `exactMatches`.
  3. Similarly, `statement/dedup.go:2551-2575` (Priority 4 Pass 1) confirms the first candidate within `±2s` as `skip_duplicate` without checking multiplicity ambiguity or exactness when `len > 1` DB rows fall inside `±2s`.
- **Reproduction Steps (Verified on PostgreSQL 16.16 in Disposable Audit Harness):**
  Seed 2 identical CSV `pending` holds (`hold_1`, `hold_2`, `-35000` RUB, `"Coffee Spot"`, `10:20:30Z`, `external_id = NULL`) and run `IngestBatch` with 1 Online `posted` operation (`op_1`, `-35000` RUB, `"Coffee Spot"`, `10:20:30Z`, no `external_auth_id`).
- **Actual Impact:**
  `IngestBatch` returned `TransactionsUpdated=1, DiscrepanciesDetected=0`, arbitrarily settling one hold without raising a `reconciliation_discrepancies` conflict.
- **Recommended Remediation:**
  Order `exactMatches` by smallest `absDuration(bt.TransactionTime, dto.TransactionTime)` (then deterministic ID); fail closed when `len(exactMatches) > 1` on `pending -> posted/cancelled` without external ID correlation; and enforce homogeneous multiplicity / batch-count parity in `statement/dedup.go` Priority 4 Pass 1 before auto-skipping.
- **Test Evidence:** Disposable probe `TestAuditProbe_CrossSource_MultiplicityAndAmountVariance_PG16/2_exact_same_second_pending_holds_vs_1_online_posted` confirmed `TransactionsUpdated=1, DiscrepanciesDetected=0`.

---

### `ADV-71-004` — P2: `ValidateWorkerPoolSecurity` v30 Column Grant Check Is Silently Bypassed at Runtime

- **Severity:** **P2** (Startup least-privilege validator fails open on missing v30 worker column grants)
- **Locations:**
  - [internal/database/pool.go:460-466](file:///Volumes/work/work/go/family-finance/internal/database/pool.go#L460-L466)
  - [internal/database/migration_test.go:5492-5683](file:///Volumes/work/work/go/family-finance/internal/database/migration_test.go#L5492-L5683)
- **Root Cause:**
  `ValidateWorkerPoolSecurity(ctx, workerPool)` queries `SELECT version, dirty FROM public.schema_migrations LIMIT 1` using the `family_worker` pool and appends `last_validated_at`, `last_validation_status`, and `last_validation_report_id` only when `verErr == nil && !schemaDirty && schemaVersion >= 30`. However, `family_worker` has **no `SELECT` privilege on `public.schema_migrations`** (`has_table_privilege('family_worker', 'public.schema_migrations', 'SELECT') = false`). Every runtime call encounters SQLSTATE `42501` (`permission denied for table schema_migrations`), causing `verErr != nil` and skipping all three v30 column checks silently. `TestMigration000030_Stage71WorkerValidationGrants` never performed a negative revoke-and-fail check against `ValidateWorkerPoolSecurity`.
- **Reproduction Steps (Verified on PostgreSQL 16.16 in Disposable Audit Harness):**
  At schema version `30`, execute `REVOKE UPDATE (last_validated_at) ON public.bank_connections FROM family_worker` and call `ValidateWorkerPoolSecurity(ctx, workerPool)`.
- **Actual Impact:**
  `ValidateWorkerPoolSecurity` returned `<nil>` even with a required v30 worker privilege revoked. (Note: Migration `000030` itself *did* correctly grant the three columns in PG16.)
- **Recommended Remediation:**
  Enforce the 3 columns unconditionally in `ValidateWorkerPoolSecurity` (passing or migrating any historical v29 test helper if needed), or grant/expose safe read access to schema version / fail closed whenever `schema_migrations` cannot be queried or `dirty = true`, and add a negative revoke test on `ValidateWorkerPoolSecurity`.
- **Test Evidence:** Live PG16 query (`worker_can_read_schema_migrations = f`) + disposable probe `TestAuditProbe_ValidateWorkerPoolSecurity_DeadV30Check` reproduced `<nil>` return with revoked grant.

---

### `ADV-71-005` — P2: Failed `Validator.finalizeReport` Leaves `bank_connections` Permanently Stuck in `'validating'`

- **Severity:** **P2** (Operational lock-out on validation finalization DB/CAS failures)
- **Locations:**
  - [internal/transaction/validator.go:95-113,651-741](file:///Volumes/work/work/go/family-finance/internal/transaction/validator.go#L95-L113)
  - [internal/transaction/state_machine.go:161-162](file:///Volumes/work/work/go/family-finance/internal/transaction/state_machine.go#L161-L162)
- **Root Cause:**
  `ValidateConnection` Step 1 commits `status = 'validating'`, `active_sync_token = runID`, and `sync_locked_until = NOW() + 5 minutes` in its own transaction before calling `HealthCheck`/`FetchAccounts`/`FetchTransactions`. Stage 7.1 properly removed `_ = ...` suppression in `finalizeReport` so errors now propagate to `ProcessBankValidationJob` (`worker.go:391` limits retries cleanly to `MaxAttempts = 5`). However, when `finalizeReport` fails and rolls back, `bank_connections.status` stays `'validating'`. During the 5-minute lease, retries reject on `active_sync_token`/`syncLockedUntil`; even **after** `sync_locked_until` expires, `CanValidateConnection("validating")` (`state_machine.go:161`) unconditionally rejects `'validating'`, leaving the connection permanently unvalidatable until manual SQL intervention.
- **Actual Impact:**
  Any transient finalization TX failure (or CAS rejection) orphans the connection in `'validating'` indefinitely after exhausting the 5 bounded worker attempts.
- **Recommended Remediation:**
  Allow `CanValidateConnection` / `ValidateConnection` Step 1 to reclaim `status = 'validating'` once `sync_locked_until < NOW()`, or perform bounded cleanup/state transition to `validation_failed`/`error` when `finalizeReport` fails after holding a valid lease.
- **Test Evidence:** Direct inspection of [validator.go:86-113](file:///Volumes/work/work/go/family-finance/internal/transaction/validator.go#L86-L113) and [state_machine.go:151-167](file:///Volumes/work/work/go/family-finance/internal/transaction/state_machine.go#L151-L167).

---

### `ADV-71-006` — P3 / INFO: Non-Blocking Classification & Contract Observations

- **Locations & Observations:**
  1. **Broad `transfer_in` classification in `mapper.go:114-116` & `tbank_csv.go:598-622` (P3):** Unclassified positive credits, salary deposits, cashback, and interest map to `operation_type = 'transfer_in'` (due to the `000001` `bank_transactions.operation_type` CHECK constraint), which `ClassifyBankEntryAccounting` classifies as `'transfer'`. As a result, `analytics.GetSummary` (`e.classification = 'income'`) excludes salary/interest credits synced via `PersonalConnector` just like CSV imports do (`period_transfer_in_minor` tracks them under `GetAccountAggregates`). Pre-Stage-7.1 `IngestBatch` previously marked all positive amounts `'income'`.
  2. **OpenAPI minor metadata & undocumented legacy routes (`INFO`):** [docs/openapi/v1.yaml:4](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml#L4) retains `version: 1.3.0-stage4.3`; legacy alias routes `POST /imports/upload` and `POST /imports/{id}/confirm` ([statement/handler.go:37,44](file:///Volumes/work/work/go/family-finance/internal/statement/handler.go#L37)) remain omitted from `v1.yaml`; `UpdateStagedRow` returns plain `errors.New` (`500` via default handler switch on invalid target/category cases, pre-existing Stage 6B behavior).
  3. **Silent alias overwrite in `Registry.Register` (`INFO`):** [connector.go:211-229](file:///Volumes/work/work/go/family-finance/internal/connector/connector.go#L211-L229) overwrites `r.aliases[alias]` without collision detection if multiple connectors declare the same alias (safe today because canonical `r.connectors` wins on `Get()` and only `PersonalConnector` declares `"tbank"`).
  4. **Report baseline accuracy (`INFO`):** `STAGE_7_1_IMPLEMENTATION_REPORT.md` says changes are uncommitted, whereas commit `5ebe7b2` already committed them to `master`.

---

## 4. Detailed Audit Assessment by Area

### 4.1 Cross-Source Deduplication & Multiplicity
- **What works cleanly:**
  - `domain.CanonicalizeDescription`, `domain.SplitCSVDescriptionCandidates`, `domain.DescriptionsMatchCrossSource`, `domain.ComputeCrossSourceFingerprint`, and `domain.ComputeCrossSourceCandidateFingerprints` accurately bridge CSV `"Base - Message"` descriptions, second-truncated MSK timestamps, and ms-precision UTC timestamps.
  - Priority 1 (`external_id`) & Priority 2 (`external_auth_id`) settle/cancel pending holds atomically and register `settled_posted` aliases cleanly into `bank_transaction_fingerprint_aliases` (`alias_type` strictly within `('initial_pending', 'initial_posted', 'settled_posted')`, respecting worker RLS policy from Migration `000019`).
  - Two identical purchases with distinct `external_id`s (`op_coffee_001` vs `op_coffee_002`), opposite signed amounts (`purchase` vs `refund`), and separate accounts (`account_id`) or families (`family_id`) remain cleanly isolated.
- **What fails:** `ADV-71-001` (`postedClose` / `postedMatch` false merge), `ADV-71-002` (pending settlement amount adjustment double-count), and `ADV-71-003` (ambiguous same-second `exactMatches` settle & Priority 4 Pass 1 unchecked multiplicity).

### 4.2 Financial Classification & Downstream Views
- `domain.ClassifyBankEntryAccounting` enforces identical classification across `IngestBatch` and CSV `PromoteBatch`:
  - Posted purchase -> `expense`
  - Posted refund -> `income` (matches Stage 3.1/4.3 invariants)
  - Cancelled operation (initial or `pending -> cancelled`) -> `excluded` (`booking_status = 'cancelled'`)
  - `card_check` / zero minor amount -> `excluded`
  - `transfer_out` / `transfer_in` -> `transfer`
  - `pending` purchase -> `booking_status = 'pending'`, excluded from `v_family_real_expenses` (`bt.booking_status = 'posted'`), `analytics.GetSummary`, and `analytics.GetAccountAggregates` (`bt.booking_status = 'posted'`).
- Downstream compatibility: `v_family_real_expenses` (`000001:1225`) and `analytics/service.go:1007-1035, 1335-1365` natively exclude `classification = 'excluded'` and `classification = 'transfer'` from expense/income totals and report `transfer` inflows/outflows via `period_transfer_in_minor` / `period_transfer_out_minor`. Trigger `trg_bank_tx_split_integrity_deferred` is satisfied for all inserted transactions. Minor nuance on broad `transfer_in` noted in `ADV-71-006`.

### 4.3 Provider Alias Registry & Backward Compatibility
- `PersonalConnector.ProviderCode()` canonically returns `"tbank_personal"` and `ProviderAliases()` returns `[]string{"tbank"}`.
- `connector.Registry.Get(code)` checks canonical `r.connectors[code]` before `r.aliases[code]` under `sync.RWMutex`, protecting against canonical-vs-alias hijacking.
- Both `Service.SyncConnection` and `Validator.ValidateConnection` resolve canonically through `Registry.Get(conn.Provider)` without mutating stored `bank_connections.provider` columns; verified end-to-end against real PG16 fixtures for both `"tbank_personal"` and legacy `"tbank"`. Unknown providers fail closed with `ErrConnectorNotFound`.

### 4.4 Migration `000030` & PostgreSQL 16 Security
- `000030` up/down verified directly against PostgreSQL 16.16 (`TestMigrations_Up_Down_Up` & `TestMigration000030_Stage71WorkerValidationGrants`):
  - Only `last_validated_at`, `last_validation_status`, `last_validation_report_id` were added to `family_worker` column-level `UPDATE` privileges (total 14 narrow columns on `public.bank_connections`; **zero** table-level `UPDATE`).
  - `encrypted_credentials`, `session_version`, `credential_hash`, `authorized_by_user_id`, `family_id`, `provider` remain denied to `family_worker`.
  - `FORCE ROW LEVEL SECURITY` remains enforced across all tenant tables (`crossRows = 0` cross-family test).
  - Downgrade `30 -> 29` revokes the exact three column privileges cleanly, and `29 -> 30` restores them identically.
- Gap: `ValidateWorkerPoolSecurity` (`ADV-71-004`).

### 4.5 Concurrency & Serialization (Verified on PG16)
- `TestAuditProbe_Concurrency_PG16_ParallelCSVAndOnline` executed 4 concurrent CSV `PromoteBatch` calls and 4 concurrent `IngestBatch` calls targeting the exact same `(family_id, account_id)` and overlapping transaction under PostgreSQL 16.16:
  - Both `PromoteBatch` (`accounts ... FOR UPDATE`) and `IngestBatch` (`accounts ORDER BY id ASC FOR UPDATE`) serialized cleanly.
  - Final state: `bank_transactions = 1`, `accounting_entries = 1`, `sum = -99900`, `0` deadlocks, `0` panics.
- Concurrent alias insertions (`ON CONFLICT (family_id, account_id, fingerprint_hash, bank_transaction_id) DO NOTHING`) succeeded race-free.

### 4.6 CSV Card Resolution (`resolveUniqueCardIDForMask`)
- Queries `public.cards` strictly scoped by `(family_id = $1 AND account_id = $2)` inside `PromoteBatch` under account `FOR UPDATE` lock (`SyncConnection` also locks `accounts FOR UPDATE` before card upserts).
- Normalized via `domain.NormalizeCardLast4`:
  - `1` unambiguous match -> sets `card_id` and preserves `card_mask`.
  - `0` matches, `>1` ambiguous matches, cross-account cards, `nil`, or malformed masks -> leaves `card_id = NULL` cleanly without failing account-level import.

### 4.7 Upload Size (`10 MiB`) & OpenAPI Parity
- Uniformly `10485760` bytes (`10 * 1024 * 1024`) across `domain.MaxStatementUploadBytes`, `MaxStatementUploadBytes`, `MaxTBankCSVInputSize`, HTTP `HandleUploadStatement` (`64 KiB` multipart framing headroom + exact `fileHeader.Size` check -> deterministic `413`), `Service.UploadAndStage` (`io.LimitReader(..., MaxStatementUploadBytes+1)`), and PG `statement_documents` (`file_size_bytes <= 10485760`).
- All 9 primary `/imports*` endpoints (including newly added `PATCH /imports/{id}/rows/{row_id}`) and request/response schemas are present in `docs/openapi/v1.yaml` with `int64` types on every `_minor` field (`0` floats). Minor gaps in `ADV-71-006`.

---

## 5. Verification Commands & Independent Results

Executed independently on `HEAD` `5ebe7b23d2e70a161dc55437474f471e1e099121` against live PostgreSQL 16.16 (`schema_migrations = 30`, `dirty = false`):

| Check | Output / Scope | Status |
| :--- | :--- | :--- |
| `gofmt -l .` | Clean (empty output) | **PASS** |
| `git diff --check` | Exit `0` | **PASS** |
| OpenAPI YAML (`YAML.safe_load`) | `YAML OK` | **PASS** |
| `go vet ./...` | Exit `0` | **PASS** |
| `go test -count=1 -p 1 ./...` | All **20/20** Go + PG16 packages `ok` (`cmd/api` .. `internal/transfermatch`) | **PASS** |
| `go test -race -count=1 -p 1 ./...` | All **20/20** packages `ok` under Go race detector | **PASS** |
| Mutation 1 (`cancelled` classification reverted) | `TestStage71_IngestBatch_Cancelled...` failed as expected | **CAUGHT** |
| Mutation 2 (`ProviderAliases` removed) | `TestStage71_ProviderResolution_...` failed on `"tbank"` | **CAUGHT** |
| Mutation 3 (`resolveUniqueCardIDForMask` disabled) | `TestStage71_PromoteBatch_CardResolution_PG16` failed | **CAUGHT** |
| Mutation 4 (`resolveCrossSourceMatch` bypassed) | `TestStage71_IngestBatch_CrossSourceDedup_EdgeCases_PG16` failed | **CAUGHT** |
| Probe `TestAuditProbe_Concurrency_PG16_ParallelCSVAndOnline` | 4x CSV + 4x Online concurrent -> `bank_tx=1, entry=1, sum=-99900` | **PASS** |
| Probe `TestAuditProbe_CrossSource_PostedCloseFalseMerge_PG16` | Confirmed `ADV-71-001` in both directions | **FAILED (Defect Reproduced)** |
| Probe `TestAuditProbe_CrossSource_MultiplicityAndAmountVariance_PG16` | Confirmed `ADV-71-002` (double-count) & `ADV-71-003` (ambiguous settle) | **FAILED (Defects Reproduced)** |
| Probe `TestAuditProbe_ValidateWorkerPoolSecurity_DeadV30Check` | Confirmed `ADV-71-004` (`ValidateWorkerPoolSecurity` returned `<nil>` after revoke) | **FAILED (Defect Reproduced)** |

*(No existing tests were skipped or weakened. Temporary adversarial probes and controlled mutations were executed strictly in a disposable copy outside the repository and cleaned up afterwards; the working repository remained unmodified.)*

---

## 6. Test Quality Assessment

Existing Stage 7.1 tests ([ingestion_test.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion_test.go), [stage71_integration_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_integration_test.go), [stage71_statement_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_statement_test.go), [migration_test.go](file:///Volumes/work/work/go/family-finance/internal/database/migration_test.go), [openapi_test.go](file:///Volumes/work/work/go/family-finance/internal/api/openapi_test.go)) genuinely exercise production code paths against real PostgreSQL 16.16 and detect regressions in happy paths (verified by all 4 controlled mutations). However, they missed the following adversarial negative/edge scenarios that this audit exposed:
1. Distinct same-day transactions (`10:00` vs `14:00`) sharing midnight batch clearing `posted_time` / `SettledTime` (`ADV-71-001`).
2. `CSV Pending -> Online Posted` settlements where settlement amount differs from authorization hold amount (`ADV-71-002`).
3. Two exact-same-second CSV pending holds colliding with 1 Online settlement (`ADV-71-003`), or two rows 1s apart (`10:20:30` vs `10:20:31`) where `10:20:31` arrives alone (`ADV-71-003`).
4. Negative revoke test calling `ValidateWorkerPoolSecurity(ctx, workerPool)` after revoking a `v30` column privilege (`ADV-71-004`).
5. `Validator.finalizeReport` failure leaving `bank_connections` stuck in `'validating'` across retries (`ADV-71-005`).
6. Concurrent mixed `PromoteBatch` + `IngestBatch` PG16 stress test (executed cleanly in audit probe; absent from repo suite).

---

## 7. Unverified Assumptions

- **Live T-Bank Production Responses:** As explicitly scoped for Stage 7.1, HTTP connector tests use local `httptest` fixtures; live `tbank.ru` edge cases (e.g., real `WAITING` hold variance and midnight `debitingTime` behavior in production exports) remain deferred to Stage 7.2 passive capture validation.
- **Unmodified Test-Only Regression Surface:** Statement, transaction, migration, and OpenAPI suites ran untouched after all implementation edits; `cmd/worker` does not exist as a separate binary in this repo (workers run inside test harnesses / `queue` package).

---

## 8. Acceptance Recommendation

- **Verdict:** **`FAIL`**
- **Accepted:** **NO — Stage 7.1 is NOT ACCEPTED.**
- **Required Before Re-Audit / Acceptance:**
  1. Fix `ADV-71-001` (stop auto-merging distinct `TransactionTime` transactions via `postedClose` / `postedMatch` alone).
  2. Fix `ADV-71-002` (support conservative integer-bps pending-hold settlement matching in `resolveCrossSourceMatch` for `CSV pending -> Online posted` without `external_auth_id`).
  3. Fix `ADV-71-003` (sort `exactMatches` by nearest timestamp diff, fail closed on `len > 1` ambiguous same-second pending holds, and require multiplicity parity in CSV Priority 4 Pass 1).
  4. Fix `ADV-71-004` (make `ValidateWorkerPoolSecurity` enforce the 3 v30 columns without relying on unreadable `public.schema_migrations` + add negative revoke test).
  5. Fix `ADV-71-005` (allow reclaim/recovery when `finalizeReport` rolls back leaving `status = 'validating'`).
  6. Re-add regression & concurrency tests covering `ADV-71-001`..`ADV-71-005` and submit for Stage 7.1 re-audit before proceeding to Stage 7.2.
