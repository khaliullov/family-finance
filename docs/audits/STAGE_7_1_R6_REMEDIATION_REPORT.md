# Stage 7.1-R6 Remediation Report (`ADV-71R5-001`, `ADV-71R5-002`)

## 1. Verified Baseline & Environment

* **Git Root:** `/Volumes/work/work/go/family-finance`
* **Branch & Upstream:** `master` tracking `origin/master`
* **HEAD SHA:** `a15c4a0d26fe4f2335e31c2a67d048b67f6dc00f` (`docs(audit): record Stage 7.1-R5 audit and remediation reports`)
  * *Baseline Note:* The R6 prompt referenced R5's prior commit `ee4500d637ecb4fb5d4e1b206c61ee24f8a5b1fe` plus untracked R5 reports; prior to R6 edits, `a15c4a0d26fe4f2335e31c2a67d048b67f6dc00f` had cleanly committed the R5 reports and formatted test alignment on `master` (clean working tree at R6 start).
* **Working Tree State (Pre-Audit):** Uncommitted and unpushed local R6 edits (`3` modified files: `internal/domain/merchant.go`, `internal/transaction/ingest.go`, `internal/transaction/lifecycle_test.go`; `3` new regression test files + this report). Migrations (`000001`–`000031`) and OpenAPI files (`api.yaml`, `docs/openapi/v1.yaml`) are untouched.
* **PostgreSQL Engine:** `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres` / `family_finance_migration_test`)
* **Migration State:** `schema_migrations` `version = 31`, `dirty = f`
* **Governance Status:** Stage 7.1 remains **NOT ACCEPTED** pending the independent Stage 7.1-R6 adversarial audit verdict. Stage 7.2 has **not** started.

---

## 2. Root Causes & Vocabulary Audit (`ADV-71R5-001`)

### Root Cause
Trace of [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go):
1. `splitRawPreExpansionTokens` -> `CanonicalizeUnicodeForMatching` (NFC + lower + compatibility fold) -> `NormalizeForMatching` (`TransliterateRussianToLatin` + `x->ks`) -> `extractTokenInfos` -> `isMerchantStopWord`.
2. While R5 added singular nominative verbs and prepositions, Russian banking narratives decline nouns and adjectives across grammatical cases, gender, and number (`покупка` vs `покупки`/`покупку`, `банк` vs `банка`/`банков`, `услуга` vs `услуг`/`услуги`, `счет` vs `счета`/`счету`/`счетами`, `средство` vs `средств`/`средства`, `товар` vs `товаров`, `процент` vs `процентов`, `наличные` vs `наличных`, `входящий`/`входящая`, `исходящий`/`исходящая`) and use standalone generic phrases (`"Оплата ЖКУ"`, `"Списание средств"`, `"Снятие наличных"`, `"Выдача наличных"`, `"Внесение наличных"`, `"Входящий перевод"`, `"Исходящий перевод"`, `"Возврат покупки"`, `"Комиссия банка"`).
3. Because un-listed case inflections survived `isMerchantStopWord`, `EvaluateMerchantMatch` returned `MerchantProbableMatch` (`AutoSettleEligible = true`) and `sharedCSVPrefixHasSignificantIdentity` returned `true`, enabling both CSV Priority 2/3 and Online Priority 2 suppression and auto-settlement.

### Canonical Vocabulary Audit & Implementation
Updated [`internal/domain/merchant.go:34-80`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L34-L80) using the existing single canonical tokenizer (`extractTokenInfos`) with zero duplicate tokenizers:
* **`merchantNoiseWords`:** Added curated generic payment/operation/cash/account/utility/direction nouns, adjectives, inflections, and prepositions:
  * Payment/operation inflections: `oplaty`/`oplatu`/`oplate`/`oplatoy`, `pokupki`/`pokupku`/`pokupke`/`pokupkoy`/`pokupok`, `platezha`/`platezhey`/`platezhu`/`platezhom`, `perevoda`/`perevodov`/`perevodu`/`perevodom`, `perechisleniya`, `postupleniya`, `popolneniya`/`popolneniyu`, `spisaniya`, `zachisleniya`, `nachislenie`/`nachisleniya`, `vozvrata`/`vozvraty`/`vozvratu`, `snyatiya`, `vydacha`/`vydachi`/`vydache`/`vydachu`, `vnesenie`/`vneseniya`/`vnesenii`, `komissii`/`komissiyu`, `tranzaktsii`, `operatsii`/`operatsiy`/`operatsiyu`, `avtorizatsii`, `kart`.
  * Cash/account/utilities/interest/direction: `schet`/`scheta`/`schetu`/`schetom`/`schete`/`schetov`/`schetam`/`schetami`/`schetakh`, `sredstvo`/`sredstva`/`sredstv`/`sredstvam`/`sredstvami`, `nalichnye`/`nalichnykh`/`nalichnymi`, `protsent`/`protsenta`/`protsenty`/`protsentov`/`protsentam`/`protsentami`, `zhku`, `zhkkh`, `vkhodyashchiy`/`vkhodyashchaya`/`vkhodyashchee`/`vkhodyashchie`/`vkhodyashchego`, `iskhodyashchiy`/`iskhodyashchaya`/`iskhodyashchee`/`iskhodyashchie`/`iskhodyashchego`, `vnutrenniy`, `vneshniy`, `beznalichnyy`, plus prepositions `dlia`, `so`, `ko`, `pri`, `bez`, `mezhdu`, `cherez`.
* **`merchantCategoryWords`:** Added inflected business-category terms `banka`/`banku`/`bankom`/`banke`/`banki`/`bankov`, `tovar`/`tovara`/`tovary`/`tovarov`/`tovaram`/`tovarami`, `uslugu`/`uslugoy`/`uslugam`/`uslugami`, and category inflections `magazina`/`magazine`, `restorana`, `apteki`, `kofeyni`, `otelya`, `dostavki`, `pekarni` — ensuring they confer zero standalone brand identity while still flagging submerchant qualifier conflicts (`"Яндекс Маркет"` vs `"Яндекс Такси"`, `"Sber Bank"` vs `"Sber Market"`).
* **Explicit Exclusions Preserved:** No brand names (`МТС`, `ВкусВилл`, `Пушкин`, `Яндекс`, `Ригла`, `Тинькофф`, `Ozon`, etc.) and no legitimate descriptive words used in existing tests (such as `"deposit"` in `"Hotel Deposit"`) were added to `merchantNoiseWords`.

---

## 3. Online Priority 1 Source Contract & Identity Validation (`ADV-71R5-002`)

### Source Contract & Path Analysis
* In T-Bank Personal API (`internal/connector/tbank/personal/mapper.go:213-227`), `ExternalID = op.ID` is account-scoped (DB unique index `(family_id, account_id, external_id)`), and `MerchantName` falls back to `op.Description` when `op.Merchant` is nil.
* While `external_id` correlates lifecycle events within `(family_id, account_id)`, provider feeds or altered payloads cannot override immutable terminal records, impossible card/currency/sign conflicts, out-of-bounds amount variances, or contradictory merchant identities.

### Implemented Remediation ([`internal/transaction/ingest.go`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go))
1. Priority 1 (`ingest.go:255-430`) and Priority 1.5 (`ExternalAuthID`, `ingest.go:432-540`) now resolve `incomingCardMask` and join `public.cards` (`bt.card_mask, c.masked_pan`), enforcing card compatibility via [`evaluateOnlinePriority1Card`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1549-L1592).
2. Extracted clean shared validators using existing canonical domain rules and unified discrepancy persistence via [`persistOnlineDiscrepancies`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1806-L1832):
   * **`posted -> posted` / terminal** ([`collectOnlineTerminalDiscrepancies`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1594-L1646)): Preserves terminal immutability and adds `nominal_amount`, `nominal_currency`, `merchant_name`, and `card_identity` discrepancy tracking alongside `amount`, `currency`, `description`, `settled_time`, and `booking_status`.
   * **`pending -> posted`** ([`validateOnlinePendingToPosted`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1648-L1707)): Validates debit/credit sign, account/nominal currencies, card identity, `IsWithinLifecycleTimeWindow(..., true)`, `EvaluateMerchantMatch` (`AutoSettleEligible && Classification >= MerchantProbableMatch`), exact amount for `MerchantProbableMatch`, and `IsSettlementAmountWithinBounds`. On any failure, preserves the `pending` hold untouched (`TransactionsUpdated = 0`), records durable discrepancies (`ON CONFLICT DO NOTHING` idempotent), and skips safely.
   * **`pending -> cancelled`** ([`validateOnlinePendingToCancelled`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1709-L1755)): Enforces exact account/nominal amount & currency equality, card identity, lifecycle window (`false`), and `EvaluateMerchantMatch` (`AutoSettleEligible && Classification >= MerchantProbableMatch`), preserving `pending` status & `expense` classification on failure and emitting durable discrepancies.
   * **`pending -> pending`** ([`validateOnlinePendingToPending`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1757-L1804)): Validates amount, nominal amount, currency, nominal currency, card compatibility, and `EvaluateSameStatusDuplicateMerchant`; contradictory/drifting events record durable discrepancies instead of silently skipping with `disc=0`.
3. **Pre-Stage-7.1 Legacy Fixture Invariant Update (`internal/transaction/lifecycle_test.go:217-268`):**
   * `TestTransactionLifecycleMaterialization` previously tested a Stage 2 mock pending hold (`"Coffee Hold"` -> `"Coffee Hold Settled"`, `150000 -> 155000 RUB`, `+3.33%` tip, no MCC). Because `"coffee"` (`merchantCategoryWords`) + `"hold"` (`merchantNoiseWords`) carry zero significant tokens (`EvaluateMerchantMatch == MerchantContradictory`) and `+3.33%` exceeds `±2%` without a tipping MCC, strict Stage 7.1 `pending -> posted` enforcement (`§5.2`, `§6C #5–6`) blocks that unbranded non-MCC fixture by design. Updated the fixture cleanly to `"Cofix"` / `"Cofix Coffee"` with `MCC = 5814` (fast-food/coffee tipping MCC) while adding dedicated R6 negative regressions proving generic/un-MCC'd `pending -> posted` settlements fail closed.

---

## 4. Updated Cross-Path Matching Audit Matrix (§7)

| Path | Identity Evidence | Merchant Policy | Numeric Policy | Financial / Card / Currency | External-ID Scope | Fail-Closed Behavior |
|---|---|---|---|---|---|---|
| Online Priority 1 (`ingest.go:255`) | `(family_id, account_id, external_id)`, card, merchant, amounts | `EvaluateMerchantMatch` (transitions), `EvaluateSameStatusDuplicateMerchant` (`pending->pending`), `CleanMerchantName` (`terminal`) | Enforced via Case 2/3/4 `allSharedNumeric` | Exact on cancel/`pending->pending`; bounds + sign + currency + card on `pending->posted`; terminal immutability | `(family_id, account_id, external_id)` + card compatibility | Hold/terminal unmutated; durable discrepancies; idempotent retry |
| Online Priority 1.5 (`ingest.go:432`) | `(family_id, account_id, external_auth_id)` | Same `validateOnlinePendingTo*` helpers | Enforced via `EvaluateMerchantMatch` | Bounds/exact/card/currency/sign/time | `(family_id, account_id, external_auth_id)` | Hold unmutated; durable discrepancies |
| Online Priority 2 (`ingest.go:722, 1400`) | Merchant, card, amount, window | `EvaluateMerchantMatch` (pending transitions), `EvaluateSameStatusDuplicateMerchant` (same-status & `countRemainingCompatibleOnline`) | Rejects Case 2/3/4 numeric-only & `" - "` numeric prefix | Bounds/exact/card/currency/sign/time | `externalIDsConflict` blocks distinct IDs | Ingests independently + discrepancy recorded |
| CSV Priority 1 (`dedup.go:735–1025`) | `(family, account, external_id)`, fp, card, merchant | `isVerifiedPostedDuplicate`, `isVerifiedPendingDuplicate`, `isVerifiedPendingReimportOfPosted`, `evaluatePendingTo*Identity` | Inherited from canonical matcher | `sameFinancialIdentity` / `IsSettlementAmountWithinBounds` / `evaluateCardMaskCompatibility` | `(family_id, account_id, external_id)` + card mask | `Potential/Pending` (`nil`); `PromoteBatch` -> `ErrUnresolvedStagedRows` |
| CSV Priority 2 (`dedup.go:258, 1170`) | Fingerprints + aliases (`initial_*`, `settled_posted`, `manual_alias`) | `filterValidFingerprintMatches` + `isHomogeneousMultiplicity` | `EvaluateSameStatusDuplicateMerchant` -> `matchedAmbiguous` | Exact status/amount/currency/`±2s` | `filterConflictingExternalIDs` | `manual_alias` / ambiguous / heterogeneous -> `Potential/Pending` |
| CSV Priority 3 (`dedup.go:1100, 1330`) | Account holds, card mask, bounds, time, merchant | `EvaluateMerchantMatch` + `SelectPending*Candidate` | Enforced via Case 2/3/4 | Bounds/exact/card/currency/sign/time | `externalIDsConflict` | Multi-candidate / ambiguous -> `Potential/Pending` |
| CSV Priority 4 Pass 1/2 (`dedup.go:1428`) | `±2s` exact (Pass 1) / `±3d` fuzzy (Pass 2) | Pass 1 `EvaluateSameStatusDuplicateMerchant`; Pass 2 skips `Contradictory` | Enforced via Case 2/3/4 | Exact amount + currency | `externalIDsConflict` | Pass 2 always `Pending` |
| CSV `PromoteBatch` (`service.go:1445`) | Account `FOR UPDATE` live revalidation | External-ID methods + `filterValidFingerprintMatches` + `evaluatePendingTo*Identity` | Enforced consistently | Financial + multi-card re-check | Account + external-ID + card | `ErrUnresolvedStagedRows`; atomic rollback |

---

## 5. Files Changed, Tests Added & Observed Verification

* **Modified Files:**
  * [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go) (`merchantNoiseWords`, `merchantCategoryWords` generic Russian banking & inflection expansion)
  * [`internal/transaction/ingest.go`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go) (Online Priority 1 & Priority 1.5 card/currency/sign/amount/merchant/lifecycle validation + unified discrepancy recording)
  * [`internal/transaction/lifecycle_test.go`](/Volumes/work/work/go/family-finance/internal/transaction/lifecycle_test.go) (`tx_mat_pending` updated to `"Cofix Coffee"` + `MCC 5814`)
* **New Permanent Tests Added:**
  * [`internal/domain/merchant_r6_test.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant_r6_test.go) (`TestADV71R5001_RussianBankingBoilerplateMatrix`)
  * [`internal/transaction/stage71_r6_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/transaction/stage71_r6_remediation_test.go) (`TestStage71R6_ADV71R5001_RussianGenericBoilerplate_PG16`, `TestStage71R6_ADV71R5002_OnlinePriority1Identity_PG16`)
  * [`internal/statement/stage71_r6_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/statement/stage71_r6_remediation_test.go) (`TestStage71R6_ADV71R5001_CSVPriority2And3_RussianBoilerplate_PG16`)

### Observed Command Results (Current Final Working Tree on PG 16.16)
* `gofmt -l .` -> clean (0 files listed, exit `0`)
* `git diff --check` -> clean (exit `0`)
* `ruby -ryaml -e 'YAML.safe_load(File.read("api.yaml")); YAML.safe_load(File.read("docs/openapi/v1.yaml")); puts "YAML OK"'` -> `YAML OK` (exit `0`)
* `go vet ./...` -> clean (exit `0`)
* `go test ./internal/database/... -run 'TestMigration000031_|TestValidateWorkerPoolSecurity_|TestMigrations_Up_Down_Up' -count=1 -p 1` -> `ok github.com/khaliullov/family-finance/internal/database 2.054s`
* `go test -count=1 -p 1 ./...` -> **21/21 packages `ok`**:
  `cmd/api` `11.952s`, `internal/account` `0.805s`, `internal/analytics` `0.799s`, `internal/api` `1.253s`, `internal/api/httpx` `0.366s`, `internal/auth` `2.580s`, `internal/categorizer` `1.167s`, `internal/connector` `0.344s`, `internal/connector/fixture` `0.348s`, `internal/connector/mock` `0.342s`, `internal/connector/tbank` `0.406s`, `internal/connector/tbank/personal` `0.503s`, `internal/crypto` `0.421s`, `internal/database` `9.638s`, `internal/domain` `0.383s`, `internal/queue` `1.176s`, `internal/statement` `25.824s`, `internal/telegram` `0.379s`, `internal/transaction` `10.898s`, `internal/transfermatch` `1.058s`
* `go test -race -count=1 -p 1 ./...` -> **21/21 packages `ok`**:
  `cmd/api` `22.179s`, `internal/account` `2.269s`, `internal/analytics` `1.413s`, `internal/api` `3.806s`, `internal/api/httpx` `1.418s`, `internal/auth` `13.917s`, `internal/categorizer` `2.404s`, `internal/connector` `1.392s`, `internal/connector/fixture` `1.406s`, `internal/connector/mock` `1.381s`, `internal/connector/tbank` `1.681s`, `internal/connector/tbank/personal` `1.654s`, `internal/crypto` `1.821s`, `internal/database` `12.277s`, `internal/domain` `1.440s`, `internal/queue` `3.021s`, `internal/statement` `41.599s`, `internal/telegram` `1.411s`, `internal/transaction` `16.394s`, `internal/transfermatch` `2.452s`

---

## 6. P3 Dispositions & Commit Status

* **`ADV-71R2-002` (P3 — Preserved Bounded Observation):** Priority 2 `remainingCompatibleInBatch` (`internal/statement/dedup.go:1231`) remains bounded and verified by `TestStage71R3_ADV71R2002_P3BoundedObservation`.
* **`ADV-71R5-002` (P3 — Remediated in R6):** Online Priority 1 (and Priority 1.5) now enforces consistent card, currency/sign, amount/bounds, lifecycle window, and canonical merchant validation across `pending -> pending`, `posted -> posted`, `pending -> posted`, and `pending -> cancelled` (subject to independent audit verification).
* **Commit / Push Status:** Local R6 changes are **uncommitted and unpushed** on `master` over `a15c4a0d26fe4f2335e31c2a67d048b67f6dc00f`.
