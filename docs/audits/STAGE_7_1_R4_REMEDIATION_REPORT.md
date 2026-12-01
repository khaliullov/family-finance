# Stage 7.1-R4 Remediation Report (`ADV-71R3-001`, `ADV-71R3-002`, `ADV-71R3-003`)

## 1. Verified Baseline

* **Git Root:** `/Volumes/work/work/go/family-finance`
* **Branch:** `master` (tracking `origin/master`)
* **HEAD SHA:** `dfe30664b893e672145bfb886f0c73b2eef366ed` (`fix(statement,transaction): remediate Stage 7.1-R2 audit findings`)
  * *Note on baseline discrepancy:* The R4 task prompt referenced `129d1dc36984744b84e5cb06e41e9a0047b194d5` (prior commit before `dfe3066`), whereas actual clean `HEAD` on `master` at task start was `dfe30664b893e672145bfb886f0c73b2eef366ed`.
* **Working Tree Status:** Uncommitted and unpushed local R4 remediation edits (`8` modified files, `3` new test files, plus this report).
* **PostgreSQL Version:** `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres` / `family_finance_migration_test`)
* **Migration State:** `version = 31`, `dirty = f` (migrations `000001`–`000031` untouched).
* **Stage Gate:** Stage 7.1 remains **NOT ACCEPTED** until the fresh independent R4 adversarial audit renders `PASS` or `PASS WITH OBSERVATIONS`. Stage 7.2 has **not** started.

---

## 2. Remediated Findings & Root Causes

### `ADV-71R3-001` — P2: Online Ingestion Generic Same-Status Comment Bridge (`internal/transaction/ingest.go`, `internal/domain/merchant.go`)

* **Root Cause:** `sameStatusCommentBridge` in `internal/transaction/ingest.go` bypassed `MerchantContradictory` whenever `DescriptionsMatchCrossSource(rawDesc, c.bt.RawDescription)` succeeded across CSV `" - "` comment formatting (e.g., `"Purchase"` vs `"Purchase - Hotel"`), allowing generic stopword/category prefixes, conflicting `merchant_name` metadata (`nil` vs `"VkusVill"`, `""` vs `"Hotel"`, `"Shop"` vs `"VkusVill"`), `c.matchedByHash` canonical-vs-alias collisions, and `MerchantAmbiguous` pairs (`HasConflictingTokens`, `allSharedNumeric`, `hasMixedScriptToken`) to suppress distinct posted purchases within `±2s`.
* **Remediation:**
  1. Added canonical helpers in [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L920-L996):
     * `sharedCSVPrefixHasSignificantIdentity(descA, descB string) bool`
     * `SameStatusMerchantNamesCompatible(a, b *string) bool`
     * `EvaluateSameStatusDuplicateMerchant(incomingMerchant, incomingRawDesc, existingMerchant, existingRawDesc, allowCommentBridge)`
  2. Replaced `sameStatusCommentBridge` and `c.matchedByHash` fallback in [`resolveCrossSourceMatch`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L678) (around lines `1009–1018`) and updated [`countRemainingCompatibleOnline`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1356-L1410) to enforce `domain.EvaluateSameStatusDuplicateMerchant`.
  3. Any `MerchantContradictory` or `HasConflictingTokens` result is unconditionally rejected; CSV `" - "` comment bridging is permitted only when `ev.AutoSettleEligible && ev.Classification >= MerchantProbableMatch`, `SameStatusMerchantNamesCompatible` holds, and `sharedCSVPrefixHasSignificantIdentity` confirms non-empty significant tokens in the shared prefix.

### `ADV-71R3-002` — P2: CSV Staging & PromoteBatch Fingerprint / Fuzzy Merchant Bypass (`internal/statement/dedup.go`, `internal/statement/service.go`)

* **Root Cause:**
  1. CSV `ComputeCrossSourceCandidateFingerprints` generates candidate prefix aliases for `"X - Y"` (`X`), enabling unrelated merchants sharing a generic prefix (`"Purchase - Hotel"` vs `"Purchase - VkusVill"`, `"Purchase - Yandex.Market"` vs `"Purchase - Yandex.Taxi"`) to collide at Priority 2 (`queryFingerprintMatches` without merchant identity checks) and in `PromoteBatch` concurrent fingerprint re-validation (`service.go`).
  2. CSV Priority 4 Pass 1 (`MatchStagedRows`) allowed `DescriptionsMatchCrossSource` without rejecting `MerchantContradictory` or stopword-only prefixes, and `isHomogeneousMultiplicity` / batch remaining-count loops did not include normalized `CleanMerchantName` parity.
  3. `isVerifiedPostedDuplicate` verified amounts, currency, and hash without rejecting `MerchantContradictory` metadata when hash aliases collided.
* **Remediation:**
  1. Extended `fingerprintMatchRow` (`merchantName`, `matchedAmbiguous`) and updated `queryFingerprintMatches` to return `bt.merchant_name`.
  2. Updated [`filterValidFingerprintMatches`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go#L258-L299) to preserve explicit user `manual_alias` links (`matchedManualAlias` -> fail closed to manual review in Priority 2 rather than falling through into Priority 4 Pass 2) while filtering non-manual same-status candidates through `domain.EvaluateSameStatusDuplicateMerchant` (dropping contradictions and flagging ambiguous non-compatible pairs with `matchedAmbiguous = true` so Priority 2 fails closed to manual review) and non-manual cross-status pairs through `EvaluateMerchantMatch`.
  3. Updated [`isHomogeneousMultiplicity`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go#L428-L452) and batch multiplicity counters in `dedup.go` and [`PromoteBatch`](/Volumes/work/work/go/family-finance/internal/statement/service.go#L1496-L1515) to reject `matchedAmbiguous` and enforce `CleanMerchantName` parity.
  4. Added merchant contradiction guard in `isVerifiedPostedDuplicate` (in `dedup.go`, called from `PromoteBatch` and `MatchStagedRows` Priority 1).
  5. Updated `MatchStagedRows` Priority 4 Pass 1 SQL (`fRows`) to select `merchant_name` and filter via `domain.EvaluateSameStatusDuplicateMerchant` in Pass 1 while Pass 2 still skips `MerchantContradictory`.

### `ADV-71R3-003` — P2: Generic Transaction Noise Vocabulary (`internal/domain/merchant.go`)

* **Root Cause:** `merchantNoiseWords` in [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L27-L40) omitted generic operation placeholders `"transaction"`, `"tranzaktsiya"`, `"operation"`, `"operatsiya"`, `"spisanie"`, `"zachislenie"`, and `"unspecified"`. Because `"transaction"` was treated as a brand token, `"Transaction"` and `"Transaction - VkusVill"` or `"POS transaction"` and `"POS transaction - Pushkin"` shared `"transaction"` and passed subset matching (`MerchantProbableMatch`, `AutoSettleEligible = true`).
* **Remediation:**
  * Added `"transaction"`, `"tranzaktsiya"`, `"operation"`, `"operatsiya"`, `"spisanie"`, `"zachislenie"`, and `"unspecified"` to `merchantNoiseWords` in `internal/domain/merchant.go:38-39`.
  * As a result, `"Transaction"` / `"POS transaction"` / `"Транзакция"` / `"UNSPECIFIED"` produce zero significant tokens, fail closed against branded rows (`MerchantContradictory`, never auto-settling pending holds or auto-skipping same-status rows), and never enable stopword-only `" - "` comment bridging.

---

## 3. Complete Matching-Path Audit Matrix

| Pipeline | Path / Stage | Entrypoint (`file:line`) | Merchant Identity Gate | Same-Status / Cross-Status Scope | Fail-Closed Behavior |
|---|---|---|---|---|---|
| Online (`internal/transaction`) | Priority 1: `external_id` match | `resolveCrossSourceMatch` (`ingest.go:678`) | Settlement/cancel: `EvaluateMerchantMatch` (`AutoSettleEligible`, `ProbableMatch`/`Exact`/`Normalized`) | Pending->Posted, Pending->Cancelled, same-status idempotent skip | Conflicting/ambiguous settlement creates discrepancy (`TransactionsIngested = 1`, `DiscrepanciesDetected++`) |
| Online (`internal/transaction`) | Priority 1.5: `external_auth_id` match | `resolveCrossSourceMatch` (`ingest.go:678`) | `EvaluateMerchantMatch` + strict card/amount bounds | Pending->Posted / Pending->Cancelled | Rejects contradiction; logs discrepancy |
| Online (`internal/transaction`) | Priority 2: Pending->Posted & Pending->Cancelled | `resolveCrossSourceMatch` (`ingest.go:973-992`) | `EvaluateMerchantMatch` (`Probable+` + exact amount for `Probable`; `Normalized+` for bounded variance) | `pending -> posted` / `pending -> cancelled` | Non-auto-settleable or ambiguous holds preserved + discrepancy recorded |
| Online (`internal/transaction`) | Priority 2: Same-status duplicate & multiplicity | `resolveCrossSourceMatch` (`ingest.go:1009-1018`) & `countRemainingCompatibleOnline` (`ingest.go:1356`) | `domain.EvaluateSameStatusDuplicateMerchant` (`AutoSettleEligible`, `SameStatusMerchantNamesCompatible`, `sharedCSVPrefixHasSignificantIdentity`) | `posted == posted`, `pending == pending` within `±2s`, exact financial identity | Rejects contradictions & generic prefixes -> ingests independently |
| CSV (`internal/statement`) | Priority 1: `external_id` match | `MatchStagedRows` (`dedup.go:786`) + `isVerifiedPostedDuplicate` | `EvaluateMerchantMatch` (posted dup rejects `MerchantContradictory`; pending settle/cancel uses `evaluatePendingToPostedIdentity` / `evaluatePendingToCancelledIdentity`) | Same-status idempotent skip & pending lifecycle | Financial/content/merchant conflict routed to manual review (`Pending`) |
| CSV (`internal/statement`) | Priority 2: Fingerprint & alias lookup | `queryFingerprintMatches` + `filterValidFingerprintMatches` (`dedup.go:258`) | Manual aliases fail closed (`Pending`, `MatchedExistingTxID=nil`); non-manual same-status uses `EvaluateSameStatusDuplicateMerchant`; cross-status uses `EvaluateMerchantMatch` | All aliases (`initial_*`, `settled_posted`, `manual_alias`) & canonical hash within `±2s` same-status | `conflict` dropped; `!compat` marked `matchedAmbiguous` -> `Potential/Pending`; heterogeneous multiplicity blocked by `isHomogeneousMultiplicity` (`dedup.go:428`) |
| CSV (`internal/statement`) | Priority 3: Pending settlement & cancellation | `MatchStagedRows` (`dedup.go:1061, 1296`) | `EvaluateMerchantMatch` + `SelectPendingSettlementCandidate` / `SelectPendingCancellationCandidate` | Pending->Posted & Pending->Cancelled on `account_id` | Ambiguous/multi-candidate/card-ambiguous routed to `Potential/Pending` |
| CSV (`internal/statement`) | Priority 4 Pass 1 & Pass 2 | `MatchStagedRows` (`dedup.go:1389-1486`) | Pass 1: `EvaluateSameStatusDuplicateMerchant` (`±2s`); Pass 2: skips `MerchantContradictory` | Posted CSV/online cross-source within `±2s` (Pass 1) / `±3d` (Pass 2) | Pass 1 requires exact `±2s` + merchant compatibility + multiplicity parity; Pass 2 always requires manual review (`Pending`) |
| CSV (`internal/statement`) | `PromoteBatch` concurrent TOCTOU guard | `PromoteBatch` (`service.go:1439-1530`) | `lookupExternalIDExistingTx` (`isVerifiedPostedDuplicate`), `filterValidFingerprintMatches`, normalized merchant + canonical desc batch parity | Re-validates auto-staged `new/commit` rows under `FOR UPDATE` | Any conflict aborts/fails closed with `ErrUnresolvedStagedRows` |

---

## 4. Test Fixture Invariant Conflicts Resolved & Documented

Strict enforcement of `ADV-71R3-001/002/003` surfaced three legacy pre-R4 test fixtures that used category/generic or numeric-only merchant labels whose prefixes carry zero alphabetic brand tokens after stopword stripping:

1. **`Coffee Shop` vs `Coffee Shop - CSV`** in:
   * `internal/transaction/stage71_r1_remediation_test.go` (`TestStage71R1_ADV71001_SameTxDifferentSettledTimeAndCrossSource` — `"Coffee Shop"` / `"Coffee Shop - CSV"`)
   * `internal/transaction/stage71_r3_remediation_test.go` (positive bridge case `"Coffee Shop"` / `"Coffee Shop - CSV"`, which conflicted directly with the adjacent negative case `BlockedSameStatus_CoffeeShopCSV_vs_CoffeeShop` in the same file!)
   * *Why it conflicted:* Both `"coffee"` and `"shop"` are in `merchantCategoryWords` (`domain/merchant.go:47, 52`), so `TokenizeSignificantMerchant("Coffee Shop")` returns `{}`. Under R4, a category-only prefix has zero brand identity and must fail closed (`sharedCSVPrefixHasSignificantIdentity == false`).
   * *Resolution:* Updated those positive cross-source brand fixtures to `"Coffee Spot"` / `"Coffee Spot - CSV"` (`"spot"` is a brand token), while keeping `BlockedSameStatus_CoffeeShopCSV_vs_CoffeeShop` and adding `CoffeeShopHotel_vs_CoffeeShopVkusVill` negative assertions.
2. **`Bakery` vs `Bakery - Card`** in:
   * `internal/statement/stage71_r1_remediation_test.go` (`TestStage71R1_CSV_ADV71003_Priority4ExactnessAndMultiplicity/UncheckedMultiplicity_FailsClosedToPendingReview`)
   * *Why it conflicted:* Both `"bakery"` (`merchantCategoryWords`) and `"card"` (`merchantNoiseWords`) carry zero significant brand tokens, so `Bakery` vs `Bakery - Card` has empty significant token sets and fails closed under R4.
   * *Resolution:* Updated the multiplicity fixture to `"Nordic Bakery"` / `"Nordic Bakery - Card"` (`"nordic"` is a brand token) and added explicit negative regression case `StopwordCategoryOnly_Bakery_vs_BakeryCard_NeverAutoSkips` in `internal/statement/stage71_r4_remediation_test.go`.
3. **`Pharmacy 36.6` vs `Pharmacy 36.6 - Receipt 42`** in:
   * `internal/statement/stage71_statement_test.go` (`TestStage71_EndToEnd_OnlineAndCSV_BidirectionalInteroperability_PG16/CSV_then_Online`)
   * *Why it conflicted:* `"pharmacy"` is in `merchantCategoryWords`, leaving only numeric tokens `{"36", "6"}`. Under `EvaluateMerchantMatch`, numeric-only shared tokens with additional unshared tokens (`"receipt"`, `"42"`) classify as `MerchantAmbiguous` (`allSharedNumeric = true`) — the exact security rule preventing `"36.6"` from matching `"36.6 Rigla"`. Under R3, the legacy `sameStatusCommentBridge` (`ev.Classification != MerchantContradictory`) bypassed `MerchantAmbiguous`; under R4, `EvaluateSameStatusDuplicateMerchant` rejects `allSharedNumeric` ambiguity.
   * *Resolution:* Updated the bidirectional interoperability E2E fixture to `"Rigla Pharmacy"` / `"Rigla Pharmacy - Receipt 42"` (`"rigla"` is a non-numeric brand token) and added explicit negative regression case `NumericBrand_Pharmacy366_vs_Receipt42_NeverAutoSkips` in `internal/statement/stage71_r4_remediation_test.go`.

---

## 5. Regression Tests Added & Observed Verification

### New Test Files

* [`internal/domain/merchant_r4_test.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant_r4_test.go): `TestADV71R3003_GenericTransactionNoiseVocabulary` (stopword zero-token verification + strict `EvaluateSameStatusDuplicateMerchant` matrix across `"Transaction"`, `"POS transaction"`, `"Операция картой"`, `"Транзакция"`, `"UNSPECIFIED"`, `"Purchase - VkusVill"` vs `"Purchase"`, `"Coffee Shop - VkusVill"` vs `"Coffee Shop - Hotel"`, `"Yandex.Market"` vs `"Yandex.Taxi"`, `"36.6"` vs `"36.6 Rigla"`, `"Bakery"` vs `"Bakery - Card"`, and `"Coffee Spot"` vs `"Coffee Spot - CSV"`).
* [`internal/transaction/stage71_r4_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/transaction/stage71_r4_remediation_test.go):
  * `TestStage71R4_ADV71R3001_SameStatusCommentBridgeProtections`: PG16 end-to-end verification across all 8 `ADV-71R3-001`/`003` cases (`Purchase` vs `Purchase - Hotel`, `Purchase` vs `Purchase - VkusVill`, `Purchase - Hotel` vs `Purchase - VkusVill`, `Purchase`/`Shop` vs `Purchase - VkusVill`/`Shop`, `Coffee Shop - Hotel` vs `Coffee Shop - VkusVill`, `Purchase - Hotel`/`Hotel` vs `Purchase - VkusVill`/`VkusVill`, `Transaction` vs `Transaction - VkusVill`, and reversed order) confirming `TransactionsIngested=1, TransactionsSkipped=0`, `bank_transactions=2`, `accounting_entries=2`, `SUM(amount_minor)=-100000`, and subsequent retry idempotency.
  * `TestStage71R4_ADV71R3003_TransactionStopword_ExactAmountPendingBlocked`: PG16 end-to-end verification that exact `-45000` `pending` `"Transaction"` / `"POS transaction"` holds are **never** settled by `-45000` `posted` `"Transaction - VkusVill"` / `"POS transaction - Pushkin"` or released by `cancelled` (`TransactionsUpdated=0`, `DiscrepanciesDetected=1`, `bank_transactions=2`, `accounting_entries=2`, `SUM(amount_minor)=-90000`, `pending` status preserved).
* [`internal/statement/stage71_r4_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/statement/stage71_r4_remediation_test.go): `TestStage71R4_ADV71R3002_CSVPriority2And4MerchantContradiction` verifying PG16 Priority 2 (with prefix aliases) & Priority 4 (without aliases), `CaseC`/`CaseD` reversed ordering & nil/empty merchant combinations, batch ordering invariance (`HotelThenVkusVill` / `VkusVillThenHotel`), `Bakery` / `Pharmacy 36.6` fail-closed negative checks, and Priority 3 `Transaction` stopword non-settlement.

### Observed Verification Outputs (Current Working Tree)

* `gofmt -l .` -> clean (0 files listed, exit 0)
* `git diff --check` -> clean (exit 0)
* OpenAPI `YAML.safe_load` (`api.yaml`, `docs/openapi/v1.yaml`) -> `YAML OK` (exit 0)
* `go vet ./...` -> clean (exit 0)
* `go test ./internal/database/... -run 'TestMigration000031_|TestValidateWorkerPoolSecurity_|TestMigrations_Up_Down_Up' -count=1 -p 1` -> `ok github.com/khaliullov/family-finance/internal/database 2.088s`
* `go test -count=1 -p 1 ./...` -> **all 21 packages passed** (exit 0), including:
  * `ok github.com/khaliullov/family-finance/internal/domain 0.361s`
  * `ok github.com/khaliullov/family-finance/internal/database 9.473s`
  * `ok github.com/khaliullov/family-finance/internal/statement 24.459s`
  * `ok github.com/khaliullov/family-finance/internal/transaction 9.104s`
* `go test -race -count=1 -p 1 ./...` -> **all 21 packages passed under race detector** (exit 0), including:
  * `ok github.com/khaliullov/family-finance/internal/domain 1.399s`
  * `ok github.com/khaliullov/family-finance/internal/database 12.368s`
  * `ok github.com/khaliullov/family-finance/internal/statement 38.917s`
  * `ok github.com/khaliullov/family-finance/internal/transaction 13.923s`

---

## 6. Known Preserved P3 Observation (`ADV-71R2-002`)

* `ADV-71R2-002` (P3) remains intentionally preserved without weakening existing Stage 7.1 R1/R2/R3 invariants or altering migrations `000001`–`000031`.
