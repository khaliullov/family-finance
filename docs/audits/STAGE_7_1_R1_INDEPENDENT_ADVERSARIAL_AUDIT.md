# Stage 7.1-R1 — Independent Adversarial Re-Audit Report

- **Audit Target:** Stage 7.1-R1 Adversarial Remediation (`ADV-71-001` through `ADV-71-006`)
- **Repository:** `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`)
- **Audit Mode:** Strictly read-only code, SQL/PostgreSQL 16.16 role security, concurrency, and disposable-database mutation probe audit
- **Audit Date:** 2026-11-30
- **Executive Verdict:** **`FAIL`** — **Stage 7.1 is NOT ACCEPTED.** **Stage 7.2 MUST NOT begin.**

---

## 1. Executive Summary & Exact Verdict

An independent, read-only adversarial audit of the Stage 7.1-R1 remediation (`commit 99e0de95db63d371bd1a2ade611803b521b3c9e2` over `73e025094b5f809613cce2fc597fec81044f1c4e`) established that **`ADV-71-001` (P0), `ADV-71-004` (P2), `ADV-71-005` (P2), and `ADV-71-006` (P3/INFO)** are properly resolved or documented, and core `ADV-71-003` tie-breaking/ambiguity checks work as intended in `resolveCrossSourceMatch` and CSV Priority 4 Pass 1.

However, independent PostgreSQL 16.16 probes reproduced **two remaining P1 financial correctness/safety defects under `ADV-71-002`** and **one new P2 multiplicity-inflation defect in CSV Priority 2 (`ADV-71R1-002`)**:

1. **`ADV-71-002` (P1 — Partially Resolved / Remains P1):**
   - **Original `-45000` pending -> `-40000` posted PoC still double-counts without an unresolved outcome (`ADV-71R1-001a`, P1):** On a disposable PG16 database, seeding CSV `pending` `-45000 RUB` (`"Hotel Deposit"`, `external_id = NULL`, `mcc = NULL`) and ingesting Online `posted` `-40000 RUB` (`"Hotel Deposit"`, exact same `TransactionTime`) still leaves **2 active expenses** (`TxCount = 2`, `EntryCount = 2`, `SignedEntrySum = -85000`, `DiscrepancyCount = 0`, `TransactionsIngested = 1`). Same double-count occurs just outside `2%` (`-100000` -> `-102001`: `TxCount = 2`, `SignedEntrySum = -202001`, `DiscrepancyCount = 0`). When `IsSettlementAmountWithinBounds` rejects an out-of-bounds variance, `resolveCrossSourceMatch` silently `continue`s instead of emitting a `reconciliation_discrepancies` / unresolved review marker like `statement/dedup.go` Priority 3 does.
   - **Cross-card & shared-parent-merchant over-settlement (`ADV-71R1-001b`, P1):** On a disposable PG16 database, a CSV pending hold (`card_mask = "*1111"`, `card_id = NULL`, `raw_description = "Yandex.Market"`, `merchant_name = "Yandex"`, `-100000 RUB`) was **silently settled** by an Online posted charge from a **different card** (`*2222`, `card_id = card2`) and **different service** (`raw_description = "Yandex.Taxi"`, `merchant_name = "Yandex"`, `-105000 RUB`) -> `TransactionsUpdated = 1, TxCount = 1, SignedEntrySum = -105000, DiscrepancyCount = 0`. `ingest.go` never queries or compares `bt.card_mask` against resolved card PAN masks, and `if !descMatch && !merchantMatch` allows equal `merchant_name` to override contradictory `raw_description`.
2. **`ADV-71R1-002` (P2 — Priority 2 Batch Multiplicity Inflation via Shared `SettledTime` Hash):**
   - While Priority 2 filters out already-committed transactions with `AbsDuration(m.transactionTime, st.TransactionTime) > 2s`, `statement/dedup.go:1652` still computes `rowFingerprints[i]` via `ComputeImportFingerprint(..., r.SettledTime, ...)` and Priority 2 (`dedup.go:2043`) counts remaining batch items sharing `rowFingerprints[j] == fp` **without checking `TransactionTime`**. In a PG16 probe with 2 DB rows at `10:00`, an incoming batch containing `1` row at `10:00` plus `1` unrelated `14:00` row sharing midnight `SettledTime` inflated `remainingCompatibleInBatch` from `1` to `2 >= 2`, falsely auto-confirming `row0` (`confirmed_duplicate / skip_duplicate`) instead of routing it to `potential_duplicate / pending`.
3. **Minor Baseline Documentation Discrepancy (`P3/INFO`):** `docs/audits/STAGE_7_1_REMEDIATION_REPORT.md` states the working tree is "Uncommitted and unpushed" over `73e0250`, whereas `HEAD` is already committed and pushed on `origin/master` as `99e0de95db63d371bd1a2ade611803b521b3c9e2`.

Under Section 10 verdict rules, because unresolved **P1** and **P2** defects remain, the verdict is **`FAIL`**.

---

## 2. Actual Repository & Database Baseline

Observed directly prior to creating this report:

- **Repository Path:** `/Volumes/work/work/go/family-finance`
- **Branch & Tracking:** `master` (`## master...origin/master`)
- **HEAD SHA:** `99e0de95db63d371bd1a2ade611803b521b3c9e2` (`fix(statement,transaction,db): remediate Stage 7.1 audit findings`)
- **Prior Stage 7.1 Audit Commit:** `73e025094b5f809613cce2fc597fec81044f1c4e` (`docs(audit): record Stage 7.1 independent adversarial audit report`)
- **Stage 7.1 Feature Commit:** `5ebe7b23d2e70a161dc55437474f471e1e099121`
- **Working Tree Before Audit Report Creation:** Clean (`git status -sb`: `## master...origin/master`, `git diff --stat` empty). *(Discrepancy vs `STAGE_7_1_REMEDIATION_REPORT.md` which claimed an uncommitted working tree over `73e0250`.)*
- **PostgreSQL Engine & Migration State:**
  - Server: `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit`
  - Primary test database `family_finance_migration_test`: `schema_migrations` version = `31`, `dirty = false`
  - Function `queue_sec.get_schema_migration_status()` installed, `STABLE`, `SECURITY DEFINER`, `owner = family_admin`, `Access privileges: family_admin=X/family_admin, family_worker=X/family_admin`
- **Protected Files Verified Unmodified in `73e0250..99e0de9`:**
  - `git diff --name-only 73e0250..99e0de9 -- migrations/0000[0-2]* migrations/000030* docs/audits/STAGE_3* docs/audits/STAGE_4* docs/audits/STAGE_6* docs/audits/STAGE_7_1_INDEPENDENT_ADVERSARIAL_AUDIT.md docs/audits/STAGE_7_1_IMPLEMENTATION_REPORT.md` returned empty (`0` changes).

---

## 3. Scope & Files Inspected

Exact R1 commit diff (`git diff --stat 73e0250..99e0de9` — 17 files, `+2436 / -497`):

- [migrations/000031_stage7_1_r1_worker_schema_version_fn.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000031_stage7_1_r1_worker_schema_version_fn.up.sql) & [.down.sql](file:///Volumes/work/work/go/family-finance/migrations/000031_stage7_1_r1_worker_schema_version_fn.down.sql)
- [internal/database/pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go), [internal/database/migration_test.go](file:///Volumes/work/work/go/family-finance/internal/database/migration_test.go), [internal/database/tenant_test.go](file:///Volumes/work/work/go/family-finance/internal/database/tenant_test.go)
- [internal/domain/ingestion.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion.go), [internal/domain/settlement.go](file:///Volumes/work/work/go/family-finance/internal/domain/settlement.go), [internal/domain/ingestion_test.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion_test.go)
- [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go), [internal/transaction/validator.go](file:///Volumes/work/work/go/family-finance/internal/transaction/validator.go), [internal/transaction/state_machine.go](file:///Volumes/work/work/go/family-finance/internal/transaction/state_machine.go), [internal/transaction/handler.go](file:///Volumes/work/work/go/family-finance/internal/transaction/handler.go), [internal/transaction/service.go](file:///Volumes/work/work/go/family-finance/internal/transaction/service.go), [internal/transaction/state_machine_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/state_machine_test.go), [internal/transaction/stage71_r1_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r1_remediation_test.go)
- [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go), [internal/statement/service.go](file:///Volumes/work/work/go/family-finance/internal/statement/service.go), [internal/statement/tbank_csv.go](file:///Volumes/work/work/go/family-finance/internal/statement/tbank_csv.go), [internal/statement/stage71_r1_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r1_remediation_test.go)
- [internal/connector/tbank/personal/mapper.go](file:///Volumes/work/work/go/family-finance/internal/connector/tbank/personal/mapper.go) & [internal/analytics/service.go](file:///Volumes/work/work/go/family-finance/internal/analytics/service.go)
- Docs inspected: [STAGE_7_1_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_INDEPENDENT_ADVERSARIAL_AUDIT.md), [STAGE_7_1_IMPLEMENTATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_IMPLEMENTATION_REPORT.md), [STAGE_7_1_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_REMEDIATION_REPORT.md), [TBANK_INTEGRATION_CURRENT_STATE.md](file:///Volumes/work/work/go/family-finance/docs/roadmap/TBANK_INTEGRATION_CURRENT_STATE.md)

---

## 4. Verification of Original Findings (`ADV-71-001` – `ADV-71-006`)

All live mutation probes were executed in an isolated disposable PostgreSQL 16.16 database (`audit_r1_probe`, dropped upon completion) from an external scratch copy using real `family_app` and `family_worker` connections.

### `ADV-71-001` (P0) — Authoritative Transaction Time & Fingerprint Isolation

- **R1 Claim:** Removed `settledTime` keys from `ComputeCrossSourceCandidateFingerprints`, removed `postedClose`/`postedMatch` and `c.matchedByHash` bypass, anchored SQL windows on `TransactionTime`, and guarded Priority 2 against legacy `settledTime` hash collisions.
- **Verification Method:** Full trace of `ComputeCrossSourceFingerprint`, `ComputeCrossSourceCandidateFingerprints`, alias inserts (`ingest.go:379, 445, 620, 1022, 1043, 1067`; `service.go:1584`), `resolveCrossSourceMatch`, `statement/dedup.go` Priorities 1–4, plus disposable PG16 probes (`TestAuditR1Probe_ADV71001_TxSide` & `TestStage71R1_*`).
- **Probe Results (`audit_r1_probe`, role `family_worker`/`family_app`):**
  - **CSV `10:00` -> Online `14:00` sharing `2026-04-16T00:00:00Z` posted time (`-35000 RUB` `"Coffee Spot"`):**
    - Before: `TxCount=1, EntryCount=1, SignedEntrySum=-35000, DiscrepancyCount=0, PostedCount=1`.
    - After: `TxCount=2, EntryCount=2, SignedEntrySum=-70000, DiscrepancyCount=0, PostedCount=2` (`TransactionsIngested=1, TransactionsSkipped=0`).
  - **Positive Dedup (`13:20:30+03:00` CSV vs `10:20:30.456Z` Online with `2026-04-16T00:00:00Z` SettledTime):**
    - After: `TxCount=1, EntryCount=1, SignedEntrySum=-35000, TransactionsSkipped=1` — MSK/UTC ms match still deduplicates cleanly despite differing settlement timestamp.
  - **Zero `TransactionTime`:** Fails closed in `IngestBatch` (`invalid transaction data from provider: zero transaction time`).
  - **CSV Priority 2/4 `Online -> CSV` & legacy `SettledTime`-hashed row:** Confirmed not false-skipped (`new/commit` in Priority 2, `potential_duplicate/pending` in Priority 4 Pass 2 for external-ID row). *(See new finding `ADV-71R1-002` regarding Priority 2 batch multiplicity counting.)*
- **Status:** **RESOLVED** (exact false-suppression paths eliminated across both directions).

### `ADV-71-002` (P1) — Pending-to-Posted Amount Variance

- **R1 Claim:** Shared integer-only policy (`internal/domain/settlement.go`), widened SQL for unlinked `pending` holds on incoming `posted`, merchant/card/window/bounds checks, and atomic `TransitionPendingToPosted`.
- **Verification Method:** Full inspection of `CurrencySettlementPolicy`, `WithinBasisPoints128`, `IsTippingEligibleMCCPair`, `IsSettlementAmountWithinBounds`, `IsWithinLifecycleTimeWindow`, `TransitionPendingToPosted`, and disposable PG16 probes (`TestAuditR1Probe_ADV71002_AmountVariance_OriginalPoCAndBoundaries`).
- **Probe Results (`audit_r1_probe`):**
  1. **Original Audit PoC (`-45000` CSV `pending` `"Hotel Deposit"`, no MCC -> `-40000` Online `posted` `"Hotel Deposit"`, same `12:00:00Z`):**
     - Before: `TxCount=1, EntryCount=1, SignedEntrySum=-45000, DiscrepancyCount=0, PendingCount=1, PostedCount=0`.
     - Operation: `IngestBatch` with `op_hotel_adj_40000` (`-40000`).
     - After: `TxCount=2, EntryCount=2, SignedEntrySum=-85000, DiscrepancyCount=0, PendingCount=1, PostedCount=1` (`TransactionsIngested=1, TransactionsUpdated=0, TransactionsSkipped=0, DiscrepanciesDetected=0`).
     - Expected vs Observed: Expected either safe settlement OR explicit unresolved outcome (`reconciliation_discrepancies`); **observed silent double-counting (`-85000`) with `0` discrepancies**.
  2. **Boundary `2.00%` inside (`-100000` -> `-102000` retail non-tipping):**
     - After first delivery: `TxCount=1, EntryCount=1, SignedEntrySum=-102000, PendingCount=0, PostedCount=1` (`TransactionsUpdated=1`). Repeat delivery idempotent (`TransactionsSkipped=1, TransactionsUpdated=0`).
  3. **Boundary `2.001%` just outside (`-100000` -> `-102001` retail non-tipping):**
     - After: `TxCount=2, EntryCount=2, SignedEntrySum=-202001, PendingCount=1, PostedCount=1, DiscrepancyCount=0` (`TransactionsIngested=1`) — again double-counted with zero discrepancy.
  4. **Cross-card + contradicting description with shared `merchant_name` (`card_mask="*1111"` / `"Yandex.Market"` vs `card_id=card2` (`"*2222"`) / `"Yandex.Taxi"`, `merchant_name="Yandex"`, `-100000` -> `-105000`):**
     - After: `TxCount=1, EntryCount=1, SignedEntrySum=-105000, PendingCount=0, PostedCount=1` (`TransactionsUpdated=1`) — falsely merged two distinct cards/services!
- **Status:** **PARTIALLY RESOLVED (Remains P1 via `ADV-71R1-001a` & `ADV-71R1-001b`).**

### `ADV-71-003` (P1) — Multiplicity & Candidate Ranking

- **R1 Claim:** `exactMatches` sorted by `txDiff ASC`; tied pending holds fail closed to `reconciliation_discrepancies`; tied same-status duplicates require homogeneous metadata & batch parity; CSV Priority 4 Pass 1 enforces `txDiff` sort & parity.
- **Verification Method:** Audited `ingest.go:907-1095` and `dedup.go:2038-2068, 2236-2310`, plus PG16 probes (`TestAuditR1Probe_ADV71003_AmbiguityAndCompetingInputs` & `TestStage71R1_*`).
- **Probe Results (`audit_r1_probe`):**
  - **2 same-second pending holds (`-35000` each) vs 1 posted `-35000` + repeat:**
    - Run 1: `TransactionsUpdated=0, TransactionsSkipped=1, DiscrepanciesDetected=1` (`field="cross_source_identity"`, `recorded="ambiguous_pending_candidates:2"`); DB holds stay `PendingCount=2, PostedCount=0, DiscrepancyCount=1`.
    - Run 2 (repeat): `DiscrepancyCount` stays `1` (`ON CONFLICT (family_id, idempotency_hash) DO NOTHING`), both holds remain `pending`.
  - **2 incoming posted (`op_comp_1`, `op_comp_2`) competing for 1 pending hold (`-35000`):**
    - `TransactionsUpdated=1, TransactionsIngested=1, TxCount=2, PostedCount=2, PendingCount=0, SignedEntrySum=-70000` (first settles hold, second inserts cleanly).
  - **`0s`-exact vs `1s`-drift & heterogeneous MCC & concurrent 2-worker settlement:** Verified in R1 suite (`0s` wins deterministically, heterogeneous fails closed, concurrent workers yield `upd=1, ing=0`).
  - **Priority 2 Batch Multiplicity Gap (`CSV_Priority2_MultiplicityInflation_SameMidnightSettledTime`):** Reproduced `row0` (`10:00`) falsely skipped (`confirmed_duplicate/skip_duplicate`) against `2` DB rows because unrelated `14:00` row (`row1`) shared the same `SettledTime` `fp` (`ADV-71R1-002`).
- **Status:** **PARTIALLY RESOLVED** (Cross-source `ingest.go` and CSV Priority 4 Pass 1 resolved; **P2 defect `ADV-71R1-002` in CSV Priority 2**).

### `ADV-71-004` (P2) — Migration `000031` `SECURITY DEFINER` Helper & Worker Privilege Validation

- **R1 Claim:** Added `queue_sec.get_schema_migration_status()` (`SECURITY DEFINER`, `family_admin`, pinned `search_path`), enforced fail-closed checks and all 3 v30 columns in `ValidateWorkerPoolSecurity`, keeping `public.schema_migrations` unreadable to `family_worker`.
- **Verification Method:** Full inspection of `000031` up/down SQL, `pool.go:459-586`, live `psql` role checks as `family_worker` & `family_app`, plus disposable PG16 tamper suite `TestAuditR1Probe_ADV71004_RoleBasedTamperAndSecurity`.
- **Probe Results (`audit_r1_probe`):**
  - As `family_worker`: `SELECT * FROM queue_sec.get_schema_migration_status()` -> `(31, f)`; `SELECT version FROM public.schema_migrations LIMIT 1` -> `ERROR: permission denied for table schema_migrations`; `ALTER FUNCTION ...` -> rejected.
  - As `family_app`: `SELECT * FROM queue_sec.get_schema_migration_status()` -> `ERROR: permission denied for schema queue_sec`.
  - Tamper checks failing closed cleanly: `SECURITY INVOKER` (`SECURITY VIOLATION`), `RESET search_path` (`search_path` error), `OWNER TO postgres` (`SECURITY VIOLATION`), empty `schema_migrations`, `version=30`, `dirty=true`, `REVOKE UPDATE` on each of the 3 columns, `REVOKE EXECUTE` on helper, `GRANT EXECUTE ... TO family_app`, and `31 -> 30 -> 31` cycle.
  - Design note: `public.schema_migrations` is referenced with explicit schema qualification inside `queue_sec.get_schema_migration_status()` with `SET search_path = pg_catalog, public`; downgrade drops only `queue_sec.get_schema_migration_status()` and its ACLs cleanly.
- **Status:** **RESOLVED.**

### `ADV-71-005` (P2) — Stale `validating` Lease Recovery & Fencing

- **R1 Claim:** Added `CanValidateConnectionWithLease`, DB `NOW()` lock expiry check, `fencing_token` CAS in `finalizeReport`, and `releaseFailedValidationLock`.
- **Verification Method:** Audited `state_machine.go`, `validator.go`, `handler.go`, `service.go` (`acquireSyncLease`), and ran multi-goroutine/two-session probe `TestAuditR1Probe_ADV71005_FencingAndLeaseLifecycle`.
- **Probe Results (`audit_r1_probe`):**
  - Worker A claims lease (`fence=1`, `status='validating'`).
  - Worker B blocked prior to lease expiry.
  - After lease expiry (`sync_locked_until = NOW() - 1m`), Worker B reclaims (`fence=2`, new `active_sync_token`).
  - Stale Worker A resumes and attempts `finalizeReport` -> rejected (`validation CAS rejected: connection ownership or session changed concurrently`), **0** side effects on `bank_validation_reports` or `bank_connections`.
  - Stale Worker A invoking `releaseFailedValidationLock(tokenA, fenceA)` -> **0 rows affected**; Worker B's active lease (`status='validating'`, `fence=2`) remains intact until B finishes cleanly (`status='validation_passed'`, `last_validation_report_id = repB.ID`).
- **Status:** **RESOLVED.**

### `ADV-71-006` (P3/INFO) — Transfer-Income Classification & Observations

- **R1 Claim:** Preserved `transfer_in -> transfer` under `000001` `operation_type` CHECK constraint; verified CSV/Online alignment and documented limitation.
- **Independent Verification:**
  - `internal/connector/tbank/personal/mapper.go:87-147` and `internal/statement/tbank_csv.go:571-626` both map non-refund credits to `transfer_in`; `domain.ClassifyBankEntryAccounting` maps `transfer_in` -> `'transfer'`.
  - Live PG16 probe `ADV71006_InternalTransferExcluded_And_SalaryTransferInBehavior` calling `analytics.Service.GetSummary` across internal transfer (`-50000` / `+50000`), CSV salary (`+12000000` `transfer_in`), and purchase (`-15000`) observed `TotalIncomeMinor = 0`, `TotalExpenseMinor = -15000` (internal transfers excluded, no false income inflation).
  - Accepted conservative behavior under current schema `000001`, though unmatched salary/interest credits classified as `transfer_in` require explicit categorization or a future `'income'` `operation_type` migration to appear as `income` in `GetSummary`.
  - Minor `P3/INFO` doc drift: `STAGE_7_1_REMEDIATION_REPORT.md` states changes are "Uncommitted and unpushed", whereas commit `99e0de9` already pushed them to `origin/master`.
- **Status:** **RESOLVED AS DOCUMENTED OBSERVATION** (with minor R1 report baseline note).

---

## 5. New Findings

### `ADV-71R1-001` — P1: Un-reconciled Out-of-Bounds Settlement Double-Counting and Cross-Card / Shared-Merchant Over-Matching in `resolveCrossSourceMatch`

- **Severity:** **P1** (Silent duplicate expense double-counting on pending-to-posted variance + false merging across distinct cards/services)
- **Locations:**
  - [internal/transaction/ingest.go:717-766](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L717-L766)
  - [internal/transaction/ingest.go:812-860](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L812-L860)
- **Root Causes & Reproductions (Verified on PG16 `audit_r1_probe`):**
  1. **Out-of-bounds pending variance still double-counts with zero discrepancy (`ADV-71R1-001a`):**
     When a CSV pending hold (`external_id IS NULL`) matches the incoming Online posted transaction on `(family_id, account_id, currency, sign, description, txTime/window)` but fails `domain.IsSettlementAmountWithinBounds` (including the exact original `ADV-71-002` PoC `-45000` -> `-40000` `"Hotel Deposit"` `[11.11%]`, or `-100000` -> `-102001` `[2.001%]`), line `841` executes `continue` and `IngestBatch` inserts a brand-new `posted` row (`TxCount=2`, `SignedEntrySum=-85000` / `-202001`, `DiscrepancyCount=0`) without recording a `reconciliation_discrepancies` entry or failing closed as an unresolved conflict (unlike `statement/dedup.go` Priority 3, which marks such holds for manual review).
  2. **Missing `card_mask` verification and wildcard `merchant_name` matching (`ADV-71R1-001b`):**
     - `resolveCrossSourceMatch` selects `bt.card_id` only (`line 812`) and never retrieves `bt.card_mask` or `cards.masked_pan`. Whenever a CSV pending hold has `card_id = NULL` and `card_mask = '*1111'`, an Online posted charge resolved to a different card (`*2222`, `card_id = card2`) passes card validation untouched.
     - `if !descMatch && !merchantMatch { continue }` (`lines 816-822`) allows two transactions with identical generic `merchant_name` (`"Yandex"`) to override explicitly contradicting `raw_description` (`"Yandex.Market"` vs `"Yandex.Taxi"`). Combined, PG16 probe `CardMaskMismatchWithNullCardID_And_MerchantNameWildcardProbe` silently overwrote a `*1111 / Yandex.Market` hold with a `*2222 / Yandex.Taxi` settlement (`TransactionsUpdated=1, TxCount=1, SignedEntrySum=-105000`).
- **Required Remediation:**
  1. Select `COALESCE(bt.card_mask, c.masked_pan)` and compare normalized last-4 card masks consistently with `domain.NormalizeCardLast4` (contradictory masks must never auto-settle).
  2. Replace `!descMatch && !merchantMatch` with `statement.EvaluateMerchantMatch`-equivalent contradiction checks (shared `merchant_name` must not override contradicting `raw_description` sub-brands, and Tier 1/2/3 variance rules apply only under verified non-contradictory identity).
  3. When an in-window `pending` (`external_id IS NULL`) hold matches on card + merchant identity + proximity (`<= 2s` or single unambiguous candidate) yet exceeds `IsSettlementAmountWithinBounds` (`-45000 -> -40000` or `-100000 -> -102001`), fail closed explicitly via `reconciliation_discrepancies` (or manual-review pending outcome) rather than silently inserting a duplicate active expense with `DiscrepancyCount = 0`.

### `ADV-71R1-002` — P2: CSV Priority 2 Batch Multiplicity Inflation via Shared `SettledTime` Fingerprint

- **Severity:** **P2** (False `confirmed_duplicate` / `skip_duplicate` confirmation during CSV deduplication when unrelated transactions share a clearing timestamp)
- **Location:** [internal/statement/dedup.go:1652, 2039-2059](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L2039-L2059)
- **Root Cause & Reproduction (Verified on PG16 `audit_r1_probe`):**
  `MatchStagedRows` computes `rowFingerprints[j]` using `ComputeImportFingerprint(..., r.SettledTime, ...)`, which hashes `SettledTime` (`clearingTime = settledTime.UTC()`) instead of `TransactionTime`. At Priority 2 (`line 2043`), `remainingCompatibleInBatch` increments whenever `rowFingerprints[j] == fp && !externalIDsConflict(...)` without verifying `TransactionTime` proximity (`<= 2s`). In probe `CSV_Priority2_MultiplicityInflation_SameMidnightSettledTime`:
  - DB had `2` homogeneous `10:00` `"Coffee Spot"` (`-50000 RUB`, `settledTime = 2026-04-16T00:00:00Z`) rows.
  - Batch contained `1` row at `10:00` (`row0`) and `1` unrelated row at `14:00` (`row1`, same midnight `SettledTime`).
  - `remainingCompatibleInBatch` returned `2` instead of `1`, causing `row0` to return `confirmed_duplicate` / `skip_duplicate` despite batch multiplicity `1 < 2`.
- **Required Remediation:**
  Require `domain.AbsDuration(rows[j].TransactionTime, st.TransactionTime) <= 2*time.Second` (alongside existing `rowFingerprints[j] == fp` and non-conflicting external ID checks) when counting `remainingCompatibleInBatch` in `statement/dedup.go:2042-2046` (or exclude `SettledTime` hash collisions in `rowFingerprints` comparison).

---

## 6. Migration `000031` Security & Downgrade Analysis

- Verified up script [migrations/000031_stage7_1_r1_worker_schema_version_fn.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000031_stage7_1_r1_worker_schema_version_fn.up.sql):
  - Transactional (`BEGIN; ... COMMIT;`).
  - Installs `queue_sec.get_schema_migration_status() RETURNS TABLE (version BIGINT, dirty BOOLEAN) LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public`.
  - Queries `public.schema_migrations` using schema-qualified identifier; ordered deterministic `LIMIT 1`.
  - Ownership explicitly altered to non-superuser `family_admin` (which already holds `SELECT` on `public.schema_migrations` and `CREATE` on `queue_sec`).
  - `PUBLIC` and `family_app` explicitly revoked; `EXECUTE` granted only to `family_admin` and `family_worker`.
- Verified down script [.down.sql](file:///Volumes/work/work/go/family-finance/migrations/000031_stage7_1_r1_worker_schema_version_fn.down.sql): revokes grants and drops only `queue_sec.get_schema_migration_status()`.
- `TestMigration000031_Stage71R1WorkerVersionValidation` and `TestAuditR1Probe_ADV71004_RoleBasedTamperAndSecurity` both confirmed clean upgrade `30 -> 31`, fail-closed downgrade `31 -> 30`, clean re-upgrade `30 -> 31`, and fail-closed rejection on all tested tamper permutations.

---

## 7. Fencing-Token & Lease-Recovery Analysis

Audited every write path touching `public.bank_connections`:
- `Validator.ValidateConnection` Step 1 (`validator.go:54-122`): locks row `FOR UPDATE`, evaluates `CanValidateConnectionWithLease(..., dbNow)` against PostgreSQL `NOW()`, reclaims expired leases atomically (`WHERE ... AND (active_sync_token IS NULL OR sync_locked_until IS NULL OR sync_locked_until <= NOW()) RETURNING fencing_token`), increments `fencing_token = fencing_token + 1`, sets `active_sync_token = runID`, `active_operation_type = 'validation'`, `sync_locked_until = NOW() + INTERVAL '5 minutes'`.
- `Validator.finalizeReport` (`validator.go:689-749`): inserts validation report and updates `bank_connections` atomically inside one `WithFamilyTx` guarded by `active_sync_token = $8 AND active_operation_type = 'validation' AND fencing_token = $9 AND session_version = $10 AND status = 'validating'`. CAS mismatch returns `errValidationCASRejected`, rolling back both report insert and connection update cleanly.
- `Validator.releaseFailedValidationLock` (`validator.go:751-770`): only runs when `!errors.Is(err, errValidationCASRejected)` and is fenced by `active_sync_token = $5 AND active_operation_type = 'validation' AND fencing_token = $6 AND status = 'validating'`, preventing a stale worker from clearing a successor's active lease.
- `Handler.HandleTriggerValidation` (`handler.go:905-975`): checks `CanValidateConnectionWithLease(..., dbNow)` and resets `active_sync_token`/`active_operation_type`/`sync_locked_until` only under `(active_sync_token IS NULL OR sync_locked_until IS NULL OR sync_locked_until <= NOW())`. Because `finalizeReport` requires `active_sync_token = $8 AND status = 'validating'`, async transitions to `validation_pending` also fence late workers cleanly.
- `Service.acquireSyncLease`, `Handler.HandleDisconnect`, and `Handler.HandleAuthStart`: continue incrementing `fencing_token` and rejecting conflicting active operations cleanly.

---

## 8. Test Commands & Actual Results

Executed directly against the unmodified repository at `HEAD` `99e0de95db63d371bd1a2ade611803b521b3c9e2`:

| Check | Scope / Target | Observed Result |
| --- | --- | --- |
| `gofmt -l .` | Repository root | Clean (0 files) |
| `git diff --check` | Repository root | Exit `0` |
| OpenAPI YAML (`ruby -rdate -ryaml`) | `docs/openapi/v1.yaml` | `YAML OK` (exit `0`) |
| `go vet ./...` | All packages | Exit `0` |
| `go test -count=1 -p 1 ./...` | All 20 Go + PG16 packages | **PASS** (20/20 packages `ok`) |
| `go test -race -count=1 -p 1 ./...` | All 20 Go + PG16 packages (`-race`) | **PASS** (20/20 packages `ok`) |
| Disposable PG16 Probes (`audit_r1_probe`) | `TestAuditR1Probe_ADV71001_TxSide`, `..._ADV71002_...`, `..._ADV71003_...`, `..._ADV71004_...`, `..._ADV71005_...`, `..._ADV71001_003_006_CSVAndAnalytics` + direct `psql` role checks | Reproduced `ADV-71R1-001` (P1) & `ADV-71R1-002` (P2); verified `ADV-71-001`, `ADV-71-004`, `ADV-71-005`, `ADV-71-006` fixes |

---

## 9. Unverified Scenarios & Limitations

- Live T-Bank production endpoints remain unprobed here (deferred to Stage 7.2 passive capture by design); connector behavior uses local JSON/HTTP fixtures (`accounts_light_ib.json`, `operations_timeline.json`).
- Standalone cross-currency FX variance (`EUR`/`USD`/`JPY` -> `RUB`) in `resolveCrossSourceMatch` SQL/Go was audited by code inspection rather than a separate live FX `IngestBatch` probe (`IsSettlementAmountWithinBounds` shared with tested `statement` unit/integration matrices).

---

## 10. Remaining Risks

1. **Silent double-counting on out-of-bounds pending-to-posted settlements (`ADV-71R1-001a`):** Until `ingest.go` records a discrepancy or blocks duplicate insertion on merchant+time-matched holds exceeding `2%`/`15%`, real hotel/car-rental/retail adjustments outside those tight caps (`-45000 -> -40000`) create duplicate expenses without raising a reconciliation alert.
2. **Cross-card / sub-brand mis-settlement (`ADV-71R1-001b`):** Unresolved CSV `card_id = NULL` holds sharing a parent `merchant_name` across multiple family cards remain vulnerable to false auto-settlement across cards/services.
3. **CSV Priority 2 multiplicity inflation (`ADV-71R1-002`):** Multiple same-day purchases sharing a clearing timestamp can mask batch-vs-DB cardinality mismatches during CSV duplicate suppression.

---

## 11. Final State & Governance Attestation

- **Working-Tree State:** Only this new audit report ([docs/audits/STAGE_7_1_R1_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R1_INDEPENDENT_ADVERSARIAL_AUDIT.md)) was created. All temporary probe databases (`audit_r1_probe`) and scratch copies were removed cleanly, and **zero** application source files, test files, migrations, OpenAPI files, or existing audit/roadmap docs were modified or committed.
- **Stage 7.1 Acceptance:** **Stage 7.1 is NOT ACCEPTED.**
- **Stage 7.2 Gate:** **Stage 7.2 MUST NOT begin** until `ADV-71R1-001` (P1) and `ADV-71R1-002` (P2) are remediated and re-audited.
