# Stage 7.1-R4 — Fresh Independent Adversarial Re-Audit Report

- **Audit Target:** Stage 7.1 after R4 remediation (`ADV-71R3-001`, `ADV-71R3-002`, `ADV-71R3-003`, `ADV-71R2-002` P3 observation, legacy test fixture updates, and fresh adversarial bypass vectors)
- **Repository:** `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`)
- **Audit Mode:** Strictly read-only code, PostgreSQL 16.16, and non-mutating `go test -overlay` probe audit (no production code, tests, migrations, OpenAPI specs, or existing reports modified)
- **Audit Date:** 2026-11-30
- **Final Verdict:** **`FAIL`**
- **Stage 7.1 Accepted:** **NO — Stage 7.1 is NOT ACCEPTED.**
- **Stage 7.2 Status:** **Stage 7.2 has NOT started.**

---

## 1. Exact Git Baseline & PostgreSQL Environment

Observed directly via `git`, `find`, and `docker exec shared-postgres psql` before writing this report:

- **Repository Root:** `/Volumes/work/work/go/family-finance`
- **Branch & Remote Tracking:** `master` (`origin/master`)
- **HEAD SHA:** `dfe30664b893e672145bfb886f0c73b2eef366ed` (`fix(statement,transaction): remediate Stage 7.1-R2 audit findings`)
- **Working Tree State (`git status --short` — uncommitted R4 remediation over `dfe30664`):**
  - Modified production files:
    - [internal/domain/merchant.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go) (`+80 / -0`)
    - [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go) (`+12 / -30`)
    - [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go) (`+100 / -34`)
    - [internal/statement/service.go](file:///Volumes/work/work/go/family-finance/internal/statement/service.go) (`+15 / -3`)
  - Modified existing test files:
    - [internal/statement/stage71_r1_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r1_remediation_test.go) (`+6 / -6`)
    - [internal/statement/stage71_statement_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_statement_test.go) (`+4 / -4`)
    - [internal/transaction/stage71_r1_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r1_remediation_test.go) (`+3 / -3`)
    - [internal/transaction/stage71_r3_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r3_remediation_test.go) (`+4 / -2`)
  - Untracked R4 additions:
    - [docs/audits/STAGE_7_1_R4_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R4_REMEDIATION_REPORT.md)
    - [internal/domain/merchant_r4_test.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant_r4_test.go)
    - [internal/statement/stage71_r4_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r4_remediation_test.go)
    - [internal/transaction/stage71_r4_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r4_remediation_test.go)
  - Migrations (`000001`–`000031`) and OpenAPI files (`api.yaml`, `docs/openapi/v1.yaml`): untouched.
- **PostgreSQL 16 Live State (`shared-postgres` / `family_finance_migration_test`):**
  - Engine: `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit`
  - Migration State: `public.schema_migrations` `version = 31`, `dirty = f`

---

## 2. Executive Summary & Findings Table

All three open **P2** findings from Stage 7.1-R3 (`ADV-71R3-001`, `ADV-71R3-002`, `ADV-71R3-003`) are **verified resolved** across Online (`Priority 1`, `1.5`, `2`) and CSV (`Priority 1`, `2`, `3`, `4 Pass 1 & Pass 2`, `manual_alias`, `PromoteBatch` TOCTOU). The three legacy test fixture updates documented in §4 of the R4 remediation report (`Coffee Shop` -> `Coffee Spot`, `Bakery` -> `Nordic Bakery`, `Pharmacy 36.6` -> `Rigla Pharmacy`) were genuinely forced by the R4 invariants and are backed by explicit negative regression tests.

However, fresh adversarial probing against live PostgreSQL 16.16 uncovered **two new P2 bypasses** (`ADV-71R4-001`, `ADV-71R4-002`) and **one bounded P3 consistency gap** (`ADV-71R4-003`), alongside the known preserved P3 observation (`ADV-71R2-002`):

| ID | Severity | Status | Summary, Location & PG16 Evidence |
| --- | --- | --- | --- |
| `ADV-71R3-001` | **P2** | **VERIFIED RESOLVED** | `EvaluateSameStatusDuplicateMerchant` ([merchant.go:965-996](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L965-L996)) + `resolveCrossSourceMatch` ([ingest.go:1009-1017](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1009-L1017)) + `countRemainingCompatibleOnline` ([ingest.go:1356-1416](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1356-L1416)) reject `MerchantContradictory`, `HasConflictingTokens`, incompatible `merchant_name` pairs, and stopword-only `" - "` prefixes. |
| `ADV-71R3-002` | **P2** | **VERIFIED RESOLVED** | `filterValidFingerprintMatches` ([dedup.go:258-299](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L258-L299)), `isHomogeneousMultiplicity` ([dedup.go:428-452](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L428-L452)), `isVerifiedPostedDuplicate` ([dedup.go:734-756](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L734-L756)), Priority 4 Pass 1/Pass 2 ([dedup.go:1395-1492](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1395-L1492)), and `PromoteBatch` TOCTOU ([service.go:1455-1533](file:///Volumes/work/work/go/family-finance/internal/statement/service.go#L1455-L1533)) enforce merchant identity, preserve `manual_alias` fail-closed manual review, and block generic prefix collisions. |
| `ADV-71R3-003` | **P2** | **VERIFIED RESOLVED** | `"transaction"`, `"tranzaktsiya"`, `"operation"`, `"operatsiya"`, `"spisanie"`, `"zachislenie"`, and `"unspecified"` added to `merchantNoiseWords` ([merchant.go:38-39](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L38-L39)). Generic `"Transaction"`, `"POS transaction"`, `"Транзакция"`, `"Списание"`, `"Операция"`, `"Зачисление"`, and `"UNSPECIFIED"` operations fail closed across Online & CSV same-status, pending->posted, and pending->cancelled paths. |
| `ADV-71R4-001` | **P2** | **OPEN (New Defect)** | **Numeric-only prefix / stopword-suffix bypass in `EvaluateMerchantMatch` Case 3 & `sharedCSVPrefixHasSignificantIdentity`:** [merchant.go:837-854](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L837-L854) omits `allSharedNumeric` check in Case 3 (`onlySt == 0 && onlyCand == 0`), and [merchant.go:920-938](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L920-L938) counts numeric-only tokens as significant prefix identity. On PG 16.16, `"12345"` vs `"12345 - Hotel"` and `"36.6"` / `"Pharmacy 36.6"` vs `"... - Card"` / `"... - Hotel"` falsely auto-skipped same-status duplicates (`skip=1, ing=0`, `confirmed_duplicate / skip_duplicate`, and `PromoteBatch` concurrent skip) AND falsely auto-settled pending holds (`upd=1, ing=0, disc=0`). |
| `ADV-71R4-002` | **P2** | **OPEN (New Defect)** | **Russian generic payment/transfer boilerplate missing from `merchantNoiseWords` / `merchantCategoryWords`:** [merchant.go:27-58](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L27-L58) includes `"uslugi"` (`услуги`) but omits `"uslug"` (`услуг`, as in ubiquitous `"Оплата услуг"` = "Payment for services"), and omits `"perevod"` (`перевод` = transfer). On PG 16.16, `"Оплата услуг"` vs `"Оплата услуг - МТС"` (`"МТС"`) and `"Перевод"` vs `"Перевод - Иван"` falsely auto-skipped same-status operations (`skip=1, ing=0`, `skip_duplicate`) and falsely auto-settled pending holds (`upd=1, ing=0, disc=0`). |
| `ADV-71R4-003` | **P3** | **OPEN (New Observation)** | **Pending-to-pending `external_id` match skips `merchant_name` compatibility check:** [dedup.go:954-956](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L954-L956) and [service.go:1472-1475](file:///Volumes/work/work/go/family-finance/internal/statement/service.go#L1472-L1475) skip pending duplicates on `external_id` + `fingerprintHash` without calling `EvaluateSameStatusDuplicateMerchant`, unlike `isVerifiedPostedDuplicate`. On PG 16.16, `pending` `ext_id="op_pend_1"`, `"Purchase"`, `"Hotel"` vs `"VkusVill"` returned `confirmed_duplicate / skip_duplicate`. |
| `ADV-71R2-002` | **P3** | **OPEN (Preserved Observation)** | Priority 2 `remainingCompatibleInBatch` ([dedup.go:1192](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1192)) compares `rows[j].SourceExternalID` against `st.SourceExternalID` (`nil`) rather than `matchedTxs` external IDs. Verified bounded in `TestStage71R3_ADV71R2002_P3BoundedObservation`. |

---

## 3. Verification of Stage 7.1-R3 Remediations & Legacy Fixture Updates

### A. `ADV-71R3-001`, `ADV-71R3-002`, `ADV-71R3-003` Path-by-Path Check
1. **Online Ingestion (`internal/transaction/ingest.go`):**
   - `resolveCrossSourceMatch` ([ingest.go:1009-1017](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1009-L1017)) replaces the legacy `sameStatusCommentBridge` and `c.matchedByHash` fallback with `domain.EvaluateSameStatusDuplicateMerchant`, restricting comment bridging strictly to `bookingStatus == c.bt.BookingStatus && c.amountExact`.
   - `countRemainingCompatibleOnline` ([ingest.go:1356-1416](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1356-L1416)) now accepts `first.MerchantName` and checks `domain.EvaluateSameStatusDuplicateMerchant`. Verified via `BatchMultiplicity_MixedMerchantName_FailsClosed` on PG 16.16: 2 DB `"Coffee Spot"` (`nil`) rows vs Online `["Coffee Spot - CSV" (nil), "Coffee Spot - CSV" ("Coffee Spot")]` did **not** suppress both (`TransactionsIngested: 1, TransactionsSkipped: 1, DiscrepanciesDetected: 1`, `ambiguous_exact_candidates:2`).
   - Mixed-script homoglyph vectors (`"Сafé"` vs `"Сafé - CSV"`, `"Cafe"` vs `"Cafe - СSV"`, `"ОZОN - Hotel"` vs `"ОZОN - VkusVill"`), Cyrillic/Latin transliteration (`"ВкусВилл"` vs `"Vkusvill - CSV"`), and `"Оплата - Кофе"` vs `"Оплата - Такси"`, `"Списание"` vs `"Списание Ozon"`, `"Покупка"` vs `"Покупка Магнит"`, `"Транзакция"` vs `"Транзакция Магнит"`, `"Операция картой"` vs `"Операция Ozon"`, `"Зачисление"` vs `"Зачисление Ozon"` all behaved as expected on PG 16.16.

2. **CSV Statement Deduplication & Promotion (`internal/statement/dedup.go`, `internal/statement/service.go`):**
   - **Priority 1 (`external_id`):** `isVerifiedPostedDuplicate` ([dedup.go:746-748](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L746-L748)) rejects `conflict == true` from `EvaluateSameStatusDuplicateMerchant`. Verified on PG 16.16: `ext_id="op_ext_1"` `"Purchase - Hotel"` (`"Hotel"`) vs `"Purchase - VkusVill"` (`"VkusVill"`) returned `potential_duplicate / pending`.
   - **Priority 2 (`filterValidFingerprintMatches` & `manual_alias`):** Preserves `matchedManualAlias` without heuristic dropping and routes both same-merchant and conflicting-merchant `manual_alias` matches to `potential_duplicate / pending` (`MatchedExistingTxID = nil`) — verified on PG 16.16 (`SameMerchant_ManualAlias` and `ConflictingMerchant_ManualAlias`). `isHomogeneousMultiplicity` checks `matchedAmbiguous` and `CleanMerchantName`.
   - **Priority 3 (Pending Settlement/Cancellation) & Priority 4 (Pass 1 & Pass 2):** Pass 1 ([dedup.go:1395-1404](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1395-L1404)) enforces `EvaluateSameStatusDuplicateMerchant` + `CleanMerchantName` multiplicity parity; Pass 2 ([dedup.go:1476-1479](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1476-L1479)) skips `MerchantContradictory`.
   - **`PromoteBatch` TOCTOU Guard (`service.go:1496-1533`):** Verified on PG 16.16 via real `UploadAndStage` -> `ApproveBatch` -> concurrent DB insert -> `PromoteBatch`:
     - Concurrent `"Purchase - Hotel"` (`"Hotel"`) with prefix alias `"Purchase"` did **not** suppress `"Purchase - VkusVill"` (`"VkusVill"`): `TransactionsCommitted: 1, TransactionsSkipped: 0`.
     - Concurrent `"Pharmacy 36.6"` (`nil`) with `"Pharmacy 36.6 - Receipt 42"` (`nil`) failed closed with `ErrUnresolvedStagedRows` (`concurrent ambiguous fingerprint match detected for row 1 during promotion; re-review required`).
     - Concurrent `"Coffee Spot"` (`"Coffee Spot"`) with CSV `"Coffee Spot - CSV"` (`"Coffee Spot"`) concurrently skipped: `TransactionsCommitted: 0, TransactionsSkipped: 1`.

### B. Audit of Updated Legacy Test Fixtures (R4 Report §4)
All three fixture changes were independently verified against [internal/domain/merchant.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go) and R4 test suites:
1. **`"Coffee Shop"` -> `"Coffee Spot"`** ([internal/transaction/stage71_r1_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r1_remediation_test.go#L251-L268), [internal/transaction/stage71_r3_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r3_remediation_test.go#L257-L260)): Both `"coffee"` and `"shop"` are in `merchantCategoryWords`, yielding zero significant tokens. The prior R3 positive test directly contradicted R4's negative assertion `BlockedSameStatus_CoffeeShopCSV_vs_CoffeeShop` (which remains intact alongside `CoffeeShopHotel_vs_CoffeeShopVkusVill`).
2. **`"Bakery"` -> `"Nordic Bakery"`** ([internal/statement/stage71_r1_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r1_remediation_test.go#L202-L263)): `"bakery"` (`merchantCategoryWords`) + `"card"` (`merchantNoiseWords`) carry zero significant tokens. Positive multiplicity test legitimately requires a branded bakery (`"Nordic Bakery"`), while `StopwordCategoryOnly_Bakery_vs_BakeryCard_NeverAutoSkips` explicitly enforces the fail-closed rule in [stage71_r4_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r4_remediation_test.go#L147).
3. **`"Pharmacy 36.6"` -> `"Rigla Pharmacy"`** ([internal/statement/stage71_statement_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_statement_test.go#L417-L514)): After stripping `"pharmacy"`, only numeric tokens `{"36", "6"}` remain. Against `"Receipt 42"`, `EvaluateMerchantMatch` triggers `allSharedNumeric` (`MerchantAmbiguous`). Updating the E2E happy-path fixture to `"Rigla Pharmacy"` while asserting `NumericBrand_Pharmacy366_vs_Receipt42_NeverAutoSkips` in `stage71_r4_remediation_test.go:148` did **not** mask a regression — *except* that our fresh probe exposed `ADV-71R4-001` on `"Pharmacy 36.6"` vs `"Pharmacy 36.6 - Card"`!

---

## 4. Newly Discovered Defects & Live PostgreSQL 16.16 Reproductions

### A. `ADV-71R4-001` (P2) — Numeric-Only Prefix / Stopword-Suffix Bypass in `EvaluateMerchantMatch` Case 3 & `sharedCSVPrefixHasSignificantIdentity`

- **Locations:**
  - [internal/domain/merchant.go:837-854](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L837-L854) (`EvaluateMerchantMatch` Case 3)
  - [internal/domain/merchant.go:920-938](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L920-L938) (`sharedCSVPrefixHasSignificantIdentity`)
- **Root Cause:**
  1. `EvaluateMerchantMatch` enforces `allSharedNumeric` ambiguity in Case 2 (`hasConflict`, line 828) and Case 4 (strict subset, line 857), **but omits `allSharedNumeric` in Case 3** (`shared == len(stTokens) && shared == len(candTokens)`, lines 837–854).
  2. When one side has only numeric (or category + numeric) tokens (e.g., `"12345"`, `"36.6"`, `"Pharmacy 36.6"`) and the other side adds stop/category words (`"12345 - Hotel"` with `merchant="Hotel"`, `"36.6 - Card"`, `"Pharmacy 36.6 - Card"`), `stTokens` and `candTokens` contain identical numeric tokens (`onlySt == 0 && onlyCand == 0`) and `hasQualifierConflict` returns `false` (strict subset of qualifiers). Case 3 returns **`MerchantNormalizedMatch` (`AutoSettleEligible = true`)**, violating the documented invariant in `merchant.go:747` (`"Numeric-only shared tokens with additional unshared words never auto-settle"`).
  3. `sharedCSVPrefixHasSignificantIdentity` checks `len(TokenizeSignificantMerchant(a)) > 0`, which accepts numeric-only prefixes (`{"12345"}`, `{"36", "6"}`).
  4. Note also a related architectural observation: in `TBankPersonalConnector` (`mapper.go:213-218`) and `TBankCSVParser` (`tbank_csv.go:540-544`), whenever a bank operation lacks structured `merchant.name`, both connectors copy `description` into `MerchantName` (e.g., `MerchantName = "Pharmacy 36.6"`), allowing `SameStatusMerchantNamesCompatible` to pass even for `"Pharmacy 36.6"` vs `"Pharmacy 36.6 - Card"`.
- **Live PG 16.16 Reproductions (`TestAuditR4Probe_TxPipeline`, `TestAuditR4Probe_StatementPipeline`):**
  1. **Online Same-Status (`±300ms`, `-50000 RUB`, `posted`):**
     - DB `"12345"` (`nil`) vs Online `"12345 - Hotel"` (`""`): **`skip=1, ing=0`** (silently dropped).
     - DB `"36.6"` (`nil`) vs Online `"36.6 - Card"` (`""`): **`skip=1, ing=0`** (silently dropped).
  2. **Online Pending -> Posted (`-45000 RUB`):**
     - Pending `"12345"` (`nil`) vs Posted `"12345 - Hotel"` (`merchant="Hotel"`): **`upd=1, ing=0, disc=0`** (falsely auto-settled to `"Hotel"`).
     - Pending `"36.6"` (`nil`) vs Posted `"36.6 - Hotel"` (`merchant="Hotel"`): **`upd=1, ing=0, disc=0`** (falsely auto-settled to `"Hotel"`).
  3. **CSV `MatchStagedRows` (Priority 2/4, `-50000 RUB`):**
     - `"12345"` (`nil`) vs `"12345 - Hotel"` (`nil`): **`confirmed_duplicate / skip_duplicate`**.
     - `"36.6"` (`nil`) vs `"36.6 - Card"` (`nil`): **`confirmed_duplicate / skip_duplicate`**.
  4. **CSV `PromoteBatch` TOCTOU (`UploadAndStage` -> `ApproveBatch` -> concurrent DB insert -> `PromoteBatch`):**
     - Staged T-Bank CSV `"Pharmacy 36.6";"Card"` (`MerchantName="Pharmacy 36.6"`) vs concurrently inserted `"Pharmacy 36.6"` (`MerchantName="Pharmacy 36.6"`, with `initial_posted` alias): **`TransactionsCommitted: 0, TransactionsSkipped: 1`** (whereas `"Pharmacy 36.6";"Receipt 42"` correctly failed closed with `ErrUnresolvedStagedRows`).
  - *(Control verified intact: `"Такси 24/7 Moscow"` vs `"24/7 - Hotel"` / `"24/7 - Shop"` properly failed closed with `upd=0, ing=1, disc=1` and `skip=0, ing=1` because `"taksi"` and `"hotel"`/`"shop"` triggered `hasQualifierConflict = true`.)*

### B. `ADV-71R4-002` (P2) — Russian Generic Payment/Transfer Boilerplate Missing from `merchantNoiseWords` / `merchantCategoryWords`

- **Location:** [internal/domain/merchant.go:27-58](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go#L27-L58)
- **Root Cause:**
  - `merchantCategoryWords` lists `"uslugi"` (`услуги`, plural nominative), omitting the genitive form `"uslug"` (`услуг`), so `"Оплата услуг"` ("Payment for services") retains `"uslug"` as a significant brand token.
  - `merchantNoiseWords` lists `"oplata"`, `"pokupka"`, `"spisanie"`, `"zachislenie"`, `"tranzaktsiya"`, `"operatsiya"`, but omits `"perevod"` (`перевод` = transfer; similarly `"popolnenie"`, `"platezh"`, `"vozvrat"`). Note that in `TBankCSVParser` ([tbank_csv.go:540-544, 580](file:///Volumes/work/work/go/family-finance/internal/statement/tbank_csv.go#L540-L544)), transfers (`category="Переводы"`, `opType="transfer_out"/"transfer_in"`) leave `MerchantName = nil`, so `"Перевод"` (`nil`) vs `"Перевод - Иван"` (`nil`) shares `MerchantName = nil` in real T-Bank CSV + Online flows.
- **Live PG 16.16 Reproductions:**
  1. **Online Same-Status (`±300ms`, `-50000 RUB`, `posted`):**
     - DB `"Оплата услуг"` (`nil`) vs Online `"Оплата услуг - МТС"` (`""`): **`skip=1, ing=0`**.
     - DB `"Перевод"` (`nil`) vs Online `"Перевод - Иван"` (`""`, `transfer_out`): **`skip=1, ing=0`**.
  2. **Online Pending -> Posted (`-45000 RUB`):**
     - Pending `"Оплата услуг"` (`nil`) vs Posted `"Оплата услуг - МТС"` (`merchant="МТС"`): **`upd=1, ing=0, disc=0`** (generic services hold auto-settled to `"МТС"`).
     - Pending `"Перевод"` (`nil`) vs Posted `"Перевод - Иван"` (`""`): **`upd=1, ing=0, disc=0`**.
  3. **CSV `MatchStagedRows` (Priority 2/4, `-50000 RUB`):**
     - `"Оплата услуг"` (`nil`) vs `"Оплата услуг - МТС"` (`nil`): **`confirmed_duplicate / skip_duplicate`**.
     - `"Перевод"` (`nil`) vs `"Перевод - Иван"` (`nil`): **`confirmed_duplicate / skip_duplicate`**.

### C. `ADV-71R4-003` (P3) — Pending-to-Pending `external_id` Match Skips `merchant_name` Compatibility Check

- **Locations:** [internal/statement/dedup.go:954-956](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L954-L956), [internal/statement/service.go:1472-1475](file:///Volumes/work/work/go/family-finance/internal/statement/service.go#L1472-L1475)
- **Root Cause:** Unlike `posted`-to-`posted` Priority 1 (`isVerifiedPostedDuplicate`, which rejects `EvaluateSameStatusDuplicateMerchant` conflicts), `pending`-to-`pending` `external_id` deduplication checks only `ex.sameFinancialIdentity(...) && ex.fingerprintHash == fp` (which does not include `merchant_name`).
- **Live PG 16.16 Reproduction:** DB `pending` (`external_id="op_pend_1"`, `merchant="Hotel"`, `raw_description="Purchase"`, `-50000 RUB`) vs CSV `pending` (`external_id="op_pend_1"`, `merchant="VkusVill"`, `raw_description="Purchase"`, `-50000 RUB`) returned **`confirmed_duplicate / skip_duplicate`** instead of `potential_duplicate / pending`.

---

## 5. Direct Verification Suite Results

Executed directly against the Stage 7.1-R4 working tree over `dfe30664b893e672145bfb886f0c73b2eef366ed` on live PostgreSQL `16.16` (`family_finance_migration_test`, `schema_migrations` `version = 31`, `dirty = f`):

| Command / Check | Outcome | Observed Output / Timing |
| --- | --- | --- |
| `gofmt -l .` | **PASS** | Empty output (0 unformatted files, exit `0`) |
| `git diff --check` | **PASS** | Empty output (exit `0`) |
| OpenAPI YAML (`YAML.safe_load`) | **PASS** | `YAML OK: api.yaml`, `YAML OK: docs/openapi/v1.yaml` |
| `go vet ./...` | **PASS** | Clean (exit `0`) |
| `go test -count=1 -p 1 ./...` | **PASS** | **21/21 packages `ok`**: `cmd/api` `11.016s`, `internal/account` `0.784s`, `internal/analytics` `0.365s`, `internal/api` `1.222s`, `internal/api/httpx` `0.372s`, `internal/auth` `2.524s`, `internal/categorizer` `1.219s`, `internal/connector` `0.347s`, `internal/connector/fixture` `0.352s`, `internal/connector/mock` `0.347s`, `internal/connector/tbank` `0.420s`, `internal/connector/tbank/personal` `0.507s`, `internal/crypto` `0.426s`, `internal/database` `9.967s`, `internal/domain` `0.409s`, `internal/queue` `1.181s`, `internal/statement` `26.072s`, `internal/telegram` `0.371s`, `internal/transaction` `9.793s`, `internal/transfermatch` `1.097s` |
| `go test -race -count=1 -p 1 ./...` | **PASS** | **21/21 packages `ok`** under `-race`: `cmd/api` `20.662s`, `internal/account` `2.323s`, `internal/analytics` `1.493s`, `internal/api` `3.826s`, `internal/api/httpx` `1.427s`, `internal/auth` `16.739s`, `internal/categorizer` `2.221s`, `internal/connector` `1.401s`, `internal/connector/fixture` `1.421s`, `internal/connector/mock` `1.405s`, `internal/connector/tbank` `1.494s`, `internal/connector/tbank/personal` `1.702s`, `internal/crypto` `2.227s`, `internal/database` `12.477s`, `internal/domain` `1.402s`, `internal/queue` `3.021s`, `internal/statement` `39.426s`, `internal/telegram` `1.397s`, `internal/transaction` `13.783s`, `internal/transfermatch` `2.459s` |
| Overlay Probe `TestAuditR4Probe_TxPipeline` & `TestAuditR4Probe_ExtraVectors` | **REPRODUCED `ADV-71R4-001` & `ADV-71R4-002`** | Verified homoglyphs, transliteration, `ADV-71R3-001/003` fixes, mixed `merchant_name` multiplicity fail-closed; **reproduced numeric-only prefix + stopword suffix bypass (`12345` vs `12345 - Hotel`, `36.6` vs `36.6 - Card`/`Hotel`) and Russian `"Оплата услуг"` / `"Перевод"` bypasses** |
| Overlay Probe `TestAuditR4Probe_StatementPipeline` | **REPRODUCED `ADV-71R4-001`, `ADV-71R4-002` & `ADV-71R4-003`** | Verified `manual_alias` fail-closed, `Posted` `external_id` collision fail-closed, `PromoteBatch` TOCTOU (`Purchase - VkusVill` commits cleanly, `Pharmacy 36.6 - Receipt 42` fails closed, `Coffee Spot` skips cleanly); **reproduced `ADV-71R4-001` (`Pharmacy 36.6 - Card` TOCTOU skip, `12345 - Hotel`, `36.6 - Card`), `ADV-71R4-002`, and `ADV-71R4-003`** |

*(All temporary `/tmp/r4_audit_probe` files were deleted after probing; `git status` contains only R4's files plus this report.)*

---

## 6. Required Remediation Direction (For Stage 7.1-R5)

1. **`ADV-71R4-001` (`internal/domain/merchant.go`):**
   - In `EvaluateMerchantMatch` Case 3 (`shared == len(stTokens) && shared == len(candTokens)`), when `allSharedNumeric` is true and the descriptions/merchants differ (e.g., `hasQualifierConflict` or either side carries additional unshared non-empty noise/category tokens such as `"12345"` vs `"12345 - Hotel"` or `"36.6"` vs `"36.6 - Card"`/`"36.6 - Hotel"`), classify as `MerchantAmbiguous` (`AutoSettleEligible = false`).
   - In `sharedCSVPrefixHasSignificantIdentity`, require at least one non-numeric significant token in the shared prefix (not merely `len(TokenizeSignificantMerchant(a)) > 0`), or reject `allSharedNumeric` prefixes on `" - "` comment bridging so `"12345"` vs `"12345 - Hotel"` and `"Pharmacy 36.6"` vs `"Pharmacy 36.6 - Card"` never auto-skip or auto-settle.
2. **`ADV-71R4-002` (`internal/domain/merchant.go`):**
   - Add `"uslug"` to `merchantCategoryWords` (alongside `"uslugi"`) and add `"perevod"`, `"popolnenie"`, `"platezh"`, `"vozvrat"` to `merchantNoiseWords` (consistent with `"oplata"`, `"pokupka"`, `"spisanie"`, `"zachislenie"`, `"tranzaktsiya"`, `"operatsiya"`).
3. **`ADV-71R4-003` (`internal/statement/dedup.go:954-956`, `internal/statement/service.go:1472-1475`):**
   - Enforce `!conflict` from `domain.EvaluateSameStatusDuplicateMerchant` on `pending`-to-`pending` `external_id` matches, matching `isVerifiedPostedDuplicate`.

---

## 7. Governance Verdict & Stage 7.2 Gate Statement

- **Final Verdict:** **`FAIL`** (R3 defects `ADV-71R3-001/002/003` are resolved, but two newly discovered **P2** bypasses `ADV-71R4-001` and `ADV-71R4-002` remain exploitable on live PG 16.16, alongside P3 `ADV-71R4-003` and preserved P3 `ADV-71R2-002`).
- **Stage 7.1 Acceptance Recommendation:** **Stage 7.1 is NOT ACCEPTED.**
- **Stage 7.2 Gate Statement:** **Stage 7.2 MUST NOT start** until `ADV-71R4-001` and `ADV-71R4-002` are remediated and verified via a fresh independent adversarial re-audit.
