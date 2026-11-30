# Stage 7.1-R3 — Fresh Independent Adversarial Re-Audit Report

- **Audit Target:** Stage 7.1 after R3 remediation (`ADV-71R2-001`, `ADV-71R2-002` P3 observation, shared matching engine, and R1/R2 regressions)
- **Repository:** `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`)
- **Audit Mode:** Strictly read-only code, PostgreSQL 16.16 role/constraint, and non-mutating `go test -overlay` probe audit
- **Audit Date:** 2026-11-30
- **Final Verdict:** **`FAIL`**
- **Stage 7.1 Accepted:** **NO — Stage 7.1 is NOT ACCEPTED.**
- **Stage 7.2 Status:** **Stage 7.2 has NOT started.**

---

## 1. Exact Git Baseline & PostgreSQL Environment

Observed directly via `git` and `docker exec shared-postgres psql` before creating this audit report:

- **Repository Root:** `/Volumes/work/work/go/family-finance`
- **Branch & Remote Tracking:** `master` (`origin/master`)
- **HEAD SHA:** `129d1dc36984744b84e5cb06e41e9a0047b194d5` (`docs(audit): record Stage 7.1-R2 independent adversarial audit report`)
- **Working Tree State (Uncommitted R3 Remediation Over `129d1dc`):**
  - Modified: [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go) (`+58 / -31`)
  - Untracked: [docs/audits/STAGE_7_1_R3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R3_REMEDIATION_REPORT.md), [internal/transaction/stage71_r3_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r3_remediation_test.go), [internal/statement/stage71_r3_observation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r3_observation_test.go)
- **PostgreSQL 16 Live State (`shared-postgres` / `family_finance_migration_test`):**
  - Engine: `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit`
  - Migration State: `public.schema_migrations` version `31`, `dirty = f`
  - `queue_sec` routines: `get_schema_migration_status` (`family_admin=X/family_admin,family_worker=X/family_admin`), `purge_expired_idempotency_keys`, `claim_next_worker_job`

---

## 2. Files & Code Paths Independently Audited

- Domain matching & settlement policy: [internal/domain/merchant.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go) (lines 1–1022), [internal/domain/ingestion.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion.go) (lines 1–200), [internal/domain/settlement.go](file:///Volumes/work/work/go/family-finance/internal/domain/settlement.go) (lines 1–337)
- Online ingest & settlement transitions: [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go) (lines 1–1492), [internal/transaction/lifecycle.go](file:///Volumes/work/work/go/family-finance/internal/transaction/lifecycle.go) (lines 1–102), [internal/transaction/stage71_r3_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r3_remediation_test.go) (lines 1–295), [internal/transaction/stage71_r2_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r2_remediation_test.go) (lines 1–753)
- Statement CSV dedup & promotion: [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go) (lines 1–1443), [internal/statement/service.go](file:///Volumes/work/work/go/family-finance/internal/statement/service.go) (lines 1450–1720), [internal/statement/stage71_r2_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r2_remediation_test.go) (lines 1–288), [internal/statement/stage71_r3_observation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r3_observation_test.go) (lines 1–54)
- Prior audit & R3 remediation reports: [docs/audits/STAGE_7_1_R2_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R2_INDEPENDENT_ADVERSARIAL_AUDIT.md), [docs/audits/STAGE_7_1_R3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R3_REMEDIATION_REPORT.md), [docs/audits/STAGE_7_1_R1_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R1_INDEPENDENT_ADVERSARIAL_AUDIT.md)

---

## 3. Summary Findings Table (P0 / P1 / P2 / P3)

| ID | Severity | Status | Summary, Location & PG16 Reproduction |
| --- | --- | --- | --- |
| `ADV-71R2-001` | **P2** | **Partially Resolved** *(pending transitions fixed; same-status & CSV counterparts bypassed)* | Pending transitions (`pending -> posted`, `pending -> cancelled`) for `"Purchase"` vs `"Purchase - Hotel"` now fail closed cleanly with `pending_settlement_unresolved:merchant_ambiguous_or_conflicting`. However, same-status (`ADV-71R3-001`), CSV dedup (`ADV-71R3-002`), and `"Transaction"` stopword (`ADV-71R3-003`) paths remain exploitable. |
| `ADV-71R3-001` | **P2** | **OPEN (New Defect)** | `sameStatusCommentBridge` in [ingest.go:1009-1021](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1009-L1021) checks `!ev.HasConflictingTokens` rather than `ev.Classification != MerchantContradictory` and does not require significant merchant tokens in the shared prefix. PG16 `SameStatusCommentBridge_BypassProbes` silently collapsed & dropped `"Purchase - VkusVill"` (`merchant=""`) against `"Purchase"` (`merchant=nil`), `"Purchase - Hotel"` (`merchant=nil`), `"Purchase"` (`merchant="Shop"`), and `"Coffee Shop - Hotel"` (`merchant=nil`) (`skipped=1, ingested=0`). |
| `ADV-71R3-002` | **P2** | **OPEN (New Defect / Cross-Path Contradiction)** | [dedup.go:1069-1125](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1069-L1125) (Priority 2 `initial_posted` prefix alias) and [dedup.go:1339-1413](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1339-L1413) (Priority 4 Pass 1 `DescriptionsMatchCrossSource`) never evaluate `EvaluateMerchantMatch` or `merchant_name`. PG16 probes `Priority2_AliasCollision_PurchaseHotel_vs_PurchaseVkusVill` and `Priority4Pass1_DescriptionSuffixBypass_PurchaseHotel_vs_PurchaseVkusVill` both returned `confirmed_duplicate / skip_duplicate`, silently suppressing `"Purchase - VkusVill"` (`merchant="VkusVill"`) against `"Purchase - Hotel"` (`merchant="Hotel"`). |
| `ADV-71R3-003` | **P2** | **OPEN (New Defect)** | `"transaction"` is missing from `merchantNoiseWords` in [merchant.go:27-38](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L27-L38). Consequently, `"Transaction"` and `"POS transaction"` are treated as unique brand tokens (`MerchantProbableMatch`, `AutoSettleEligible=true`). PG16 probes at exact `-45000 RUB` auto-settled `"Transaction"` (`nil`) -> `"Transaction - VkusVill"` (`"VkusVill"`), `"POS transaction"` (`nil`) -> `"POS transaction - Pushkin"` (`"Pushkin"`), auto-cancelled `"Transaction"` -> `"Transaction - VkusVill"`, and auto-settled in CSV Priority 3 (`settlement_update / apply_settlement`). |
| `ADV-71R2-002` | **P3** | **OPEN (Bounded Observation)** | Priority 2 `remainingCompatibleInBatch` ([dedup.go:1138](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1138)) compares `rows[j].SourceExternalID` against `st.SourceExternalID` (`nil`) rather than `matchedTxs` external IDs (`ext_1`, `ext_2`). Verified bounded in `TestStage71R3_ADV71R2002_P3BoundedObservation` (`row0` skips `ext_1`, `row1` commits `ext_3_new`; 0 lost or double-counted rows). |
| `ADV-71R1-001` / `002` | **P1/P2** | **Verified Fixed** | Hotel Deposit `-45000 -> -40000`, `±2%` bounds (`-98000/-97999`, `-102000/-102001`), op currency mismatch (`USD/EUR`), cross-card `*1111`/`nil` vs `*2222`/`card2`, and CSV Priority 2 `[10:00, 14:00]` / `[14:00, 10:00]` all verified intact on PG 16.16. |
| `ADV-71-001` / `004` / `005` / `006` | **P0–P3** | **No Regressions** | Authoritative `TransactionTime`, `queue_sec.get_schema_migration_status()` role isolation/v31 checks, stale-lease reclaim + `fencing_token` CAS, and `transfer_in` analytics exclusion verified intact on PG 16.16. |

---

## 4. Detailed Findings & PostgreSQL 16.16 Reproductions

### A. Verification of `ADV-71R2-001` Core Exploit (Pending Transitions Fixed)

- **Probe (`TestAuditR3Probe_TxPipeline/ADV71R2001_ExactExploit_LedgerAndRetry`):**
  - Seeded CSV `pending` hold: `raw_description = "Purchase"`, `merchant_name = NULL`, `account_amount_minor = -45000 RUB`, `txTime = 2026-05-01T12:00:00Z`.
  - Ingested Online `posted`: `raw_description = "Purchase - Hotel"`, `merchant_name = "Hotel"`, `account_amount_minor = -44500 RUB`, `SettledTime = 2026-05-02T00:00:00Z`.
  - **Outcome:** `TransactionsUpdated = 0, TransactionsIngested = 1, DiscrepanciesDetected = 1`. Pending hold stayed `pending` (`-45000`); posted charge ingested cleanly; ledger totals: `bank_transactions = 2` (`pending = 1, posted = 1`), `accounting_entries = 2`, `SUM(amount_minor) = -89500`, `reconciliation_discrepancies = 1` (`recorded_value = "pending_settlement_unresolved:merchant_ambiguous_or_conflicting"`).
  - **Retry Run:** `TransactionsUpdated = 0, TransactionsIngested = 0, TransactionsSkipped = 1, DiscrepanciesDetected = 0`; `reconciliation_discrepancies` remained `1`.
- **Malformed Suffixes & Pending->Cancelled:**
  - `"Purchase - "` vs `"Purchase - Hotel"` and `" - "` vs `" - Hotel"` both cleanly left `TransactionsUpdated = 0, TransactionsIngested = 1`.
  - `pending -> cancelled` blocked `"Purchase"` (`nil`) vs `"Purchase - Hotel"` (`"Hotel"`) and `"Purchase"` (`nil`) vs `"Purchase - VkusVill"` (`""`), while allowing `"VkusVill"` vs `"VkusVill"` (`TransactionsUpdated = 1`).

---

### B. New Finding `ADV-71R3-001` (P2) — `sameStatusCommentBridge` Bypasses `MerchantContradictory` on Generic Prefixes and Stopword Suffixes

- **Locations:** [internal/transaction/ingest.go:1009-1021](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1009-L1021), [internal/transaction/ingest.go:1362-1375](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1362-L1375), [internal/domain/merchant.go:870-873](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L870-L873)
- **Root Cause:**
  1. In `ingest.go:1009-1013`, `sameStatusCommentBridge` gates on `!ev.HasConflictingTokens && sameStatusMerchantNamesCompatible(...)`, **not** `ev.Classification != domain.MerchantContradictory`, and does **not** require non-stopword merchant identity in the shared `" - "` prefix (as explicitly recommended in `STAGE_7_1_R2_INDEPENDENT_ADVERSARIAL_AUDIT.md:76`).
  2. In `merchant.go:870-873`, when one side has significant tokens (`len(stTokens) > 0`) and the other side has only stop/category words (`len(candTokens) == 0`), `EvaluateMerchantMatch` returns `MerchantMatchEvidence{Classification: MerchantContradictory}` with **`HasConflictingTokens = false`**.
  3. In `ingest.go:1362-1369`, `sameStatusMerchantNamesCompatible(a, b)` returns `true` whenever both `merchant_name` values lack significant tokens and normalize equally (e.g., both `nil`, or both `"Shop"`).
- **Live PG 16.16 Reproductions (`SameStatusCommentBridge_BypassProbes`, `txDiff = 300ms`, `-50000 RUB`, `posted` vs `posted`):**
  - `PurchaseNil_vs_PurchaseVkusVillNil`: DB `"Purchase"` (`merchant=nil`) vs Online `"Purchase - VkusVill"` (`merchant=""`) -> `EvaluateMerchantMatch` returned `Classification=0 (MerchantContradictory)`, `HasConflictingTokens=false`, yet `IngestBatch` returned **`skipped=1, ingested=0`** (silently dropped `"Purchase - VkusVill"`).
  - `PurchaseHotelNil_vs_PurchaseVkusVillNil`: DB `"Purchase - Hotel"` (`merchant=nil`) vs Online `"Purchase - VkusVill"` (`merchant=""`) -> `"hotel"` is in `merchantCategoryWords`, so `candTokens={}` and `HasConflictingTokens=false`; `SplitCSVDescriptionCandidates` reduces both descriptions to `"purchase"` (`descCrossMatch=true`) -> `IngestBatch` returned **`skipped=1, ingested=0`** (collapsed two distinct merchants!).
  - `PurchaseShop_vs_PurchaseVkusVillShop`: DB `"Purchase"` (`merchant="Shop"`) vs Online `"Purchase - VkusVill"` (`merchant="Shop"`) -> **`skipped=1, ingested=0`**.
  - `CoffeeShopHotelNil_vs_CoffeeShopVkusVillNil`: DB `"Coffee Shop - Hotel"` (`merchant=nil`) vs Online `"Coffee Shop - VkusVill"` (`merchant=nil`) -> **`skipped=1, ingested=0`**.

---

### C. New Finding `ADV-71R3-002` (P2) — `statement/dedup.go` Priority 2 & Priority 4 Pass 1 Suppress Distinct Merchants Sharing a Generic CSV `" - "` Prefix

- **Locations:** [internal/statement/dedup.go:1069-1125](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1069-L1125) (Priority 2), [internal/statement/dedup.go:1339-1413](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1339-L1413) (Priority 4 Pass 1), [internal/transaction/ingest.go:617-620](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L617-L620)
- **Root Cause:**
  1. **Priority 2 (`dedup.go:1069-1125`):** Online `IngestBatch` writes `ComputeCrossSourceCandidateFingerprints` into `bank_transaction_fingerprint_aliases` (`initial_posted`), indexing the stripped `" - "` prefix (e.g., `"purchase"` for `"Purchase - Hotel"`). When CSV `MatchStagedRows` processes `"Purchase - VkusVill"` (`merchant="VkusVill"`, same timestamp & amount), `candidateFps` emits the `"purchase"` prefix hash, `queryFingerprintMatches` returns `"Purchase - Hotel"` (`merchant="Hotel"`), and Priority 2 auto-skips (`skip_duplicate`) **without running `EvaluateMerchantMatch` or comparing `merchant_name`**.
  2. **Priority 4 Pass 1 (`dedup.go:1339-1413`):** Even with zero aliases (CSV-to-CSV), Priority 4 Pass 1 queries `posted` rows in `±3d` and auto-skips any row within `±2s` where `DescriptionsMatchCrossSource(cand.rawDesc, st.RawDescription)` is true — without selecting `merchant_name` or calling `EvaluateMerchantMatch`.
- **Live PG 16.16 Reproductions (`TestAuditR3Probe_StatementPipeline`):**
  - `Priority2_AliasCollision_PurchaseHotel_vs_PurchaseVkusVill`: DB `posted` `"Purchase - Hotel"` (`merchant="Hotel"`, with `initial_posted` cross-source aliases) vs CSV `posted` `"Purchase - VkusVill"` (`merchant="VkusVill"`, `-50000 RUB`, same `txTime`) -> **`dupStatus=confirmed_duplicate, action=skip_duplicate`**!
  - `Priority4Pass1_DescriptionSuffixBypass_PurchaseHotel_vs_PurchaseVkusVill`: DB `posted` `"Purchase - Hotel"` (`merchant="Hotel"`, no aliases) vs CSV `posted` `"Purchase - VkusVill"` (`merchant="VkusVill"`, `-50000 RUB`, same `txTime`) -> **`dupStatus=confirmed_duplicate, action=skip_duplicate`**!
- **Cross-Path Contradiction:** `ingest.go` blocks `"Purchase - Hotel"` (`"Hotel"`) from suppressing `"Purchase - VkusVill"` (`"VkusVill"`) on same-status duplicates, whereas `dedup.go` Priority 2 and Priority 4 Pass 1 silently suppress it.

---

### D. New Finding `ADV-71R3-003` (P2) — `"transaction"` Missing from `merchantNoiseWords` Enables Generic Pending Hold Auto-Settlement & Auto-Cancellation

- **Location:** [internal/domain/merchant.go:27-38](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L27-L38)
- **Root Cause:** `merchantNoiseWords` filters `"payment"`, `"purchase"`, `"pay"`, `"online"`, `"oplata"`, `"pokupka"`, `"sbp"`, `"pos"`, `"hold"`, `"auth"`, etc., but **omits `"transaction"`** (and `"tranzaktsiya"`). Consequently, `"Transaction"` and `"POS transaction"` retain `"transaction"` as a significant non-stopword token. `EvaluateMerchantMatch("VkusVill", "Transaction - VkusVill", nil, "Transaction")` therefore returns `MerchantProbableMatch` with `AutoSettleEligible = true` (and two unrelated `"Transaction"` operations return `MerchantExactMatch`). R3's test cases `Generic_Transaction_vs_TransactionVkusVill` and `Generic_POSTransaction_vs_POSPushkin` in [stage71_r3_remediation_test.go:156-157](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r3_remediation_test.go#L156-L157) passed solely because they used unequal amounts (`-45000` vs `-44500`).
- **Live PG 16.16 Reproductions (Exact `-45000 RUB`):**
  - `Transaction_vs_TransactionVkusVill_ExactAmount` (`pending -> posted`, `IngestBatch`): **`updated=1, ingested=0, discs=0`** (generic `"Transaction"` hold falsely auto-settled to `"VkusVill"`).
  - `POSTransaction_vs_POSTransactionPushkin_ExactAmount` (`pending -> posted`, `IngestBatch`): **`updated=1, ingested=0, discs=0`**.
  - `Cancel_TransactionNil_vs_TransactionVkusVill` (`pending -> cancelled`, `IngestBatch`): **`updated=1, ingested=0, discs=0`** (generic `"Transaction"` hold falsely auto-cancelled).
  - `Priority3_TransactionStopwordGap_ExactAmount` (`pending -> posted`, CSV `MatchStagedRows`): **`dupStatus=settlement_update, action=apply_settlement`**.

---

### E. Verification of `ADV-71R1-001`, `ADV-71R1-002`, `ADV-71R2-002` (P3), and R1 Regressions

1. **`ADV-71R1-001` Core Protections (`Boundaries_2Pct_HotelDeposit_CurrencyMismatch_CrossCard`):**
   - Hotel Deposit `-45000 -> -40000`: `TransactionsUpdated=0, TransactionsIngested=1, DiscrepanciesDetected=1` (`amount_out_of_bounds`).
   - `±2%` boundaries: `-100000 -> -98000` (`upd=1`), `-97999` (`upd=0, ing=1, disc=1`), `-102000` (`upd=1`), `-102001` (`upd=0, ing=1, disc=1`).
   - Operation currency mismatch (`-1000 USD` vs `-1000 EUR` on `-100000 RUB`): `upd=0, ing=1, disc=1`.
   - Cross-card contradiction (`*1111`, `card_id=nil` vs `*2222`, `card_id=card2`): `upd=0, ing=1`.
2. **`ADV-71R1-002` (`ADV71R1002_10AM_14PM_BothOrders`):**
   - Both `[10:00, 14:00]` and `[14:00, 10:00]` against 2 DB `10:00` rows sharing midnight `SettledTime` returned `pending` for `10:00` and `commit` for `14:00`.
3. **`ADV-71R2-002` (P3 Observation):**
   - Verified in `TestStage71R3_ADV71R2002_P3BoundedObservation` (`internal/statement` suite): `row0` (`nil` extID) -> `skip_duplicate` (`ext_1`), `row1` (`ext_3_new`) -> `commit` (all 3 operations preserved, bounded P3 UX note).
4. **R1 Regressions:**
   - `ADV-71-001`: `10:00` vs `14:00` sharing midnight clearing remain separate (`ingested=1, skipped=0`).
   - `ADV-71-004` (Direct PG 16.16 Role Privilege Probes):
     - `psql -U family_worker -d family_finance_migration_test -c "SELECT * FROM queue_sec.get_schema_migration_status();"` -> `version = 31, dirty = f`.
     - `psql -U family_worker -d family_finance_migration_test -c "SELECT version FROM public.schema_migrations LIMIT 1;"` -> `ERROR: permission denied for table schema_migrations`.
     - `psql -U family_app -d family_finance_migration_test -c "SELECT * FROM queue_sec.get_schema_migration_status();"` -> `ERROR: permission denied for schema queue_sec`.
   - `ADV-71-005`: `TestStage71R1_ADV71005_ExpiredValidatingLeaseRecoveryAndConcurrency` passed in both regular and `-race` full test runs.
   - `ADV-71-006`: `personal.ClassifyOperation` mapped `"Зарплата"` credit to `"transfer_in"`, and `analytics.Service.GetSummary` returned `TotalIncomeMinor = 0, TotalExpenseMinor = -70000` (excluding `transfer_in`).

---

## 5. Direct Verification Suite Results

Executed directly against the Stage 7.1-R3 working tree over `129d1dc36984744b84e5cb06e41e9a0047b194d5` on live PostgreSQL `16.16` (`family_finance_migration_test`, `schema_migrations` version `31`, `dirty = f`):

| Command / Check | Outcome | Scope & Observed Details |
| --- | --- | --- |
| `gofmt -l .` | **PASS** | Empty output (0 unformatted files) |
| `git diff --check` | **PASS** | Exit `0` |
| OpenAPI YAML (`YAML.safe_load`) | **PASS** | `YAML OK: api.yaml`, `YAML OK: docs/openapi/v1.yaml` |
| `go vet ./...` | **PASS** | Exit `0` |
| `go test -count=1 -p 1 ./...` | **PASS** | 20/20 packages `ok` (`cmd/api` `10.127s`, `internal/database` `9.790s`, `internal/domain` `0.377s`, `internal/statement` `24.021s`, `internal/transaction` `8.666s`, plus 15 other packages) |
| `go test -race -count=1 -p 1 ./...` | **PASS** | 20/20 packages `ok` under `-race` (`cmd/api` `20.219s`, `internal/database` `12.253s`, `internal/domain` `1.404s`, `internal/statement` `38.568s`, `internal/transaction` `13.284s`, plus 15 other packages) |
| Overlay Probe `TestAuditR3Probe_TxPipeline` | **REPRODUCED `ADV-71R3-001` & `ADV-71R3-003`** | `ADV-71R2-001` pending->posted fixed & idempotent; **reproduced `sameStatusCommentBridge` collapse (`ADV-71R3-001`) and `"Transaction"` stopword auto-settle/cancel (`ADV-71R3-003`)** |
| Overlay Probe `TestAuditR3Probe_StatementPipeline` | **REPRODUCED `ADV-71R3-002` & `ADV-71R3-003`** | `ADV-71R1-002` passed; **reproduced Priority 2 & Priority 4 Pass 1 suppression of `"Purchase - VkusVill"` against `"Purchase - Hotel"` (`ADV-71R3-002`) and Priority 3 `"Transaction"` auto-settle (`ADV-71R3-003`)** |
| Direct PG 16.16 `psql` Role Probes | **PASS** | `family_worker` reads `queue_sec.get_schema_migration_status()` `(31, f)` and is denied `public.schema_migrations`; `family_app` is denied schema `queue_sec` |

---

## 6. Required Remediation Direction (For Stage 7.1-R4)

1. **`ADV-71R3-001` (`ingest.go:1009-1021`):** Restrict `sameStatusCommentBridge` so it NEVER overrides `ev.Classification == domain.MerchantContradictory`, and require that the shared `" - "` prefix itself contains significant non-stopword merchant identity (`len(domain.TokenizeSignificantMerchant(sharedPrefix)) > 0`) with zero unshared significant/qualifier tokens on either side.
2. **`ADV-71R3-002` (`statement/dedup.go` Priority 2 & Priority 4 Pass 1):** Enforce merchant compatibility (`EvaluateMerchantMatch` / `sameStatusCommentBridge`-equivalent guard: no `MerchantContradictory`, no `HasConflictingTokens`, significant non-stopword identity when bridging `" - "` prefixes, compatible `merchant_name`) before auto-skipping (`confirmed_duplicate / skip_duplicate`) in Priority 2 alias matches and Priority 4 Pass 1 (`DescriptionsMatchCrossSource`). On conflict, do not auto-skip (either `new/commit` or `potential_duplicate/pending` matching `ingest.go` semantics).
3. **`ADV-71R3-003` (`domain/merchant.go:27-38`):** Add `"transaction"`, `"tranzaktsiya"`, `"spisanie"` (and verify any generic statement boilerplate tokens in tests) to `merchantNoiseWords`, and update `stage71_r3_remediation_test.go` to cover exact-amount (`-45000` vs `-45000`) `"Transaction"` / `"POS transaction"` holds as well as the `sameStatusCommentBridge` and CSV Priority 2/4 cross-path cases.

---

## 7. Governance Verdict & Stage 7.2 Gate Statement

- **Final Verdict:** **`FAIL`** (three open **P2** defects: `ADV-71R3-001`, `ADV-71R3-002`, `ADV-71R3-003`).
- **Stage 7.1 Acceptance Recommendation:** **Stage 7.1 is NOT ACCEPTED.**
- **Stage 7.2 Gate Statement:** **Stage 7.2 MUST NOT start** until `ADV-71R3-001`, `ADV-71R3-002`, and `ADV-71R3-003` are remediated and verified via a fresh independent adversarial re-audit.
