# Stage 7.1-R5 Independent Adversarial Audit Report

## 1. Verdict

**FAIL**

Stage 7.1-R5 successfully remediated `ADV-71R4-001` (numeric-only prefix / stopword-suffix bypass) and `ADV-71R4-003` across the CSV statement ingestion and promotion paths (`internal/statement/dedup.go` and `internal/statement/service.go`), and all 21/21 Go packages pass both `go test -count=1 -p 1 ./...` and `go test -race -count=1 -p 1 ./...` against live PostgreSQL 16.16.

However, independent adversarial probing against live PostgreSQL 16.16 and the canonical domain matcher uncovered **one remaining P2 finding (`ADV-71R5-001`)** — an incomplete remediation of `ADV-71R4-002` where common Russian generic banking phrases (`"Оплата ЖКУ"`, `"Списание средств"`, `"Снятие наличных"`, `"Входящий перевод"`, `"Исходящий перевод"`, `"Возврат покупки"`, `"Комиссия банка"`, etc.) still produce non-numeric significant identity tokens and continue to silently suppress distinct same-status transactions and erroneously auto-settle unrelated pending holds across both CSV and Online Priority 2/3 paths — as well as **one P3 finding (`ADV-71R5-002`)** in Online Priority 1 (`internal/transaction/ingest.go:237-401`). Per audit rules, any remaining P2 defect requires a **FAIL** verdict. Stage 7.2 must **not** start until `ADV-71R5-001` is remediated and re-audited.

---

## 2. Verified Baseline & Environment

| Check | Observed Value |
|---|---|
| Git Root | `/Volumes/work/work/go/family-finance` |
| Branch / Upstream | `master` tracking `origin/master` |
| `HEAD` SHA | `ee4500d637ecb4fb5d4e1b206c61ee24f8a5b1fe` (`fix(domain,statement,transaction): remediate Stage 7.1-R4 audit findings`) |
| Working Tree (`git status --short`) | `M internal/statement/stage71_r5_remediation_test.go` (whitespace alignment from post-commit `gofmt`), `?? docs/audits/STAGE_7_1_R5_REMEDIATION_REPORT.md` |
| Migrations (`000001`–`000031`) & OpenAPI | Untouched (`api.yaml`, `docs/openapi/v1.yaml` valid) |
| PostgreSQL Engine | `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres` / `family_finance_migration_test`) |
| `schema_migrations` | `version = 31`, `dirty = f` |

*(Baseline note: `STAGE_7_1_R5_REMEDIATION_REPORT.md` references pre-commit `HEAD` `c26de4c2355ba521b546a6e55a2469c5299bc1ee`; by audit time R5 had been committed as `ee4500d637ecb4fb5d4e1b206c61ee24f8a5b1fe` with 6 changed/added files: `internal/domain/merchant.go`, `internal/domain/merchant_r5_test.go`, `internal/statement/dedup.go`, `internal/statement/service.go`, `internal/statement/stage71_r5_remediation_test.go`, `internal/transaction/stage71_r5_remediation_test.go`.)*

---

## 3. R4 Remediation Verification Matrix (Code + Live PG 16.16 Probes)

All probes below were executed directly against live PostgreSQL 16.16 via non-mutating `/tmp` Go `-overlay` test harnesses (removed after execution).

| Target / Scenario | Path(s) Verified | Observed Outcome | Status |
|---|---|---|---|
| `ADV-71R4-001`: `"12345"` vs `"12345 - Hotel"` (nil & `"Hotel"` merchant), `"36.6"` vs `"36.6 - Card"`, `"36.6"` vs `"36.6 - Hotel"` | Domain, CSV `MatchStagedRows`, Online `IngestBatch` | `MerchantAmbiguous` (`AutoSettleEligible=false`), `ResolutionActionPending` in CSV, independent ingest + discrepancy on pending settlement in Online | **PASS** |
| `ADV-71R4-001`: `"Pharmacy 36.6"` vs `"Pharmacy 36.6 - Card"` (`UploadAndStage` -> `ApproveBatch` -> concurrent DB insert -> `PromoteBatch` TOCTOU), plus `"12345"` vs `"12345 - Hotel"` TOCTOU | CSV `Service.PromoteBatch` (`service.go`) | Fails closed with `ErrUnresolvedStagedRows` (`concurrent ambiguous fingerprint match detected`); ledger untouched | **PASS** |
| `ADV-71R4-001`: `"Оплата 12345"` vs `"Payment 12345"`, `"24/7"` vs `"Shop 24/7"`, `"12345"` (`nil`) vs `"12345"` (`"Hotel"`), `"500.00"` vs `"500.00 - Card"`, fullwidth `"１２３４５"` vs `"12345 - Hotel"`, `"Payment 12345"` vs `"12345 Payment"` | Domain `EvaluateMerchantMatch`, `EvaluateSameStatusDuplicateMerchant`, `sharedCSVPrefixHasSignificantIdentity` | All fail closed (`MerchantAmbiguous`, `AutoSettleEligible=false`, `compat=false`, `sigPrefix=false`) | **PASS** |
| `ADV-71R4-001` positive controls: `"585"` vs `"585"`, `"１２３４５"` vs `"12345"`, `"Rigla 36.6"` vs `"Rigla 36.6 - Receipt 42"`, `"A585"` vs `"A585 - Card"` | Domain, CSV, Online PG16 | Exact numeric duplicates (`585`, `１２３４５`) and text+numeric merchants (`Rigla 36.6`, `A585`) continue to match/deduplicate cleanly | **PASS** |
| `ADV-71R4-002` (R5 covered phrases): `"Оплата услуг"` vs `"Оплата услуг - МТС"`, `"Перевод"` vs `"Перевод - Иван"`, `"Перевод по СБП"` vs `"Перевод по СБП - Иван"`, `"Перевод на карту"` vs `"Перевод на карту - Иван"`, `"Пополнение"`, `"Платеж"`/`"Платёж"`, `"Возврат"`, `"Перечисление"`, `"Комиссия"`, `"Оплата картой"`, `"Покупка по карте"` | Domain, CSV `MatchStagedRows` (Same-Status & Priority 3), Online `IngestBatch` | All produce 0 significant tokens (`MerchantContradictory`, `AutoSettleEligible=false`); never silently drop or auto-settle | **PASS** |
| `ADV-71R4-002` (remaining Russian generic banking phrases): `"Оплата ЖКУ"`, `"Списание средств"`, `"Снятие наличных"`, `"Входящий перевод"`, `"Исходящий перевод"`, `"Возврат покупки"`, `"Комиссия банка"`, etc. | Domain, CSV `MatchStagedRows` (Priority 2 & Priority 3), Online `IngestBatch` (Priority 2) | **BYPASS CONFIRMED** in PG16 — see Finding `ADV-71R5-001` (P2) | **FAIL** |
| `ADV-71R4-003` (Statement Priority 1 & `PromoteBatch` TOCTOU): `pending->pending` (conflicting merchants, known vs missing, missing vs known, conflicting cards `*1111` vs `*2222`, multi-card one-sided), `posted->posted` (known vs missing, conflicting cards), `posted->pending` re-import (`isVerifiedPendingReimportOfPosted` with conflicting merchant), `cancelled->cancelled` (conflicting merchant), cross-account same `ext_id` | CSV `dedup.go:735-1065`, `service.go:1440-1498` | Conflicting/ambiguous cases fail closed to `ResolutionActionPending` / `ErrUnresolvedStagedRows`; identical generic `pending->pending` retry (`Purchase` / `nil`) skips safely; distinct account commits independently | **PASS** |
| `ADV-71R4-003` (Online Priority 1 comparison): `internal/transaction/ingest.go:237-401` | Online `IngestBatch` Priority 1 | `pending->pending` silently skips even with conflicting amount/merchant/desc/card (`disc=0`); `posted->posted` omits `merchant_name` & `card_id` discrepancy checks; `pending->posted`/`cancelled` bypasses merchant, card, & amount bounds — see Finding `ADV-71R5-002` (P3) | **OBSERVATION (P3)** |
| PG16 accounting entries, ledger totals, retry idempotency, & `ADV-71R2-002` bounded observation | PG16 `bank_transactions`, `accounting_entries`, `TestStage71R3_ADV71R2002_P3BoundedObservation` | `PromoteBatch` retry commits 0 rows (`txCount=4`, `entryCount=4`, `entrySum=-180000`); `TestStage71R3_ADV71R2002_P3BoundedObservation` passes | **PASS** |

---

## 4. Findings by Severity

### [P2] `ADV-71R5-001`: Remaining Russian Generic Banking Phrases Bypass Duplicate & Settlement Guardrails

* **Location:** [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L27-L63) (`merchantNoiseWords`, `merchantCategoryWords`), affecting [`EvaluateMerchantMatch`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L754-L907), [`EvaluateSameStatusDuplicateMerchant`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L996-L1027), and [`sharedCSVPrefixHasSignificantIdentity`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L951-L969).
* **Root Cause:** R5 added `"uslug"`/`"usluga"`, `"perevod"`, `"popolnenie"`, `"platezh"`, `"vozvrat"`, `"snyatie"`, `"komissiya"`, and Russian prepositions, but omitted companion generic Russian banking nouns, adjectives, and inflections that routinely appear in bank statement narratives (T-Bank, Sber, Alfa, VTB) without any merchant name:
  * `"zhku"` (`"Оплата ЖКУ"`)
  * `"sredstv"` (`"Списание средств"`, `"Перевод средств"`, `"Возврат средств"`)
  * `"nalichnykh"`, `"vydacha"`, `"vnesenie"` (`"Снятие наличных"`, `"Выдача наличных"`, `"Внесение наличных"`)
  * `"vkhodyashchiy"`, `"iskhodyashchiy"` (`"Входящий перевод"`, `"Исходящий перевод"`)
  * `"pokupki"` (genitive of `"pokupka"`, e.g. `"Возврат покупки"` — only nominative `"pokupka"` is listed)
  * `"banka"` (genitive of `"bank"`, e.g. `"Комиссия банка"` — only nominative `"bank"` is in `merchantCategoryWords`)
  * `"scheta"`, `"mezhdu"`, `"schetami"` (`"Пополнение счета"`, `"Перевод между счетами"`)
  * `"tovarov"`, `"nachislenie"`, `"protsentov"` (`"Оплата товаров"`, `"Начисление процентов"`)
* **Impact & PG 16.16 Probe Evidence:**
  Because those words survive `ExtractSignificantTokenInfos` as non-numeric `SignificantTokenInfo` tokens, `EvaluateMerchantMatch` classifies generic-vs-branded pairs as `MerchantProbableMatch` (`AutoSettleEligible = true`) and `sharedCSVPrefixHasSignificantIdentity` returns `true`:
  1. **CSV Same-Status Priority 2 (`MatchStagedRows`):** Pairs with identical amount/±2s timestamp and `nil` `merchant_name` (standard CSV without a separate merchant column) were **silently dropped as `confirmed_duplicate` / `skip_duplicate`**:
     * `"Оплата ЖКУ"` vs `"Оплата ЖКУ - Мосэнергосбыт"` -> `confirmed_duplicate` / `skip_duplicate`
     * `"Списание средств"` vs `"Списание средств - МТС"` -> `confirmed_duplicate` / `skip_duplicate`
     * `"Снятие наличных"` vs `"Снятие наличных - ВТБ"` -> `confirmed_duplicate` / `skip_duplicate`
     * `"Входящий перевод"` vs `"Входящий перевод - Иван"` -> `confirmed_duplicate` / `skip_duplicate` (also bypasses even with `merchant_name = "Иван"` if the incoming `merchant_name` is nil or vice versa; `sameM=(true,false)` when nil vs nil!)
     * `"Исходящий перевод"` vs `"Исходящий перевод - Петр"` -> `confirmed_duplicate` / `skip_duplicate`
     * `"Возврат покупки"` vs `"Возврат покупки - Ozon"` -> `confirmed_duplicate` / `skip_duplicate`
     * `"Комиссия банка"` vs `"Комиссия банка - ВТБ"` -> `confirmed_duplicate` / `skip_duplicate`
  2. **CSV Pending->Posted Priority 3 (`MatchStagedRows`):** Unrelated generic pending holds auto-settled (`settlement_update` / `apply_settlement`) against branded postings:
     * `"Оплата ЖКУ"` -> `"Оплата ЖКУ - Мосэнергосбыт"`
     * `"Списание средств"` -> `"Списание средств - МТС"`
     * `"Снятие наличных"` -> `"Снятие наличных - ВТБ"`
     * `"Входящий перевод"` -> `"Входящий перевод - Иван"`
  3. **Online `IngestBatch` Priority 2 (PG16):** All four probed pairs (`"Оплата ЖКУ"`, `"Списание средств"`, `"Снятие наличных"`, `"Входящий перевод"`) suppressed same-status ingestion (`ing=0, skip=1`) AND auto-settled pending holds (`upd=1, ing=0, disc=0`).

### [P3] `ADV-71R5-002`: Online Priority 1 (`external_id`) Lacks Same-Status Conflict Discrepancies & Pending Identity Guards Present in Statement Priority 1

* **Location:** [`internal/transaction/ingest.go`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L237-L401).
* **Observed Behavior in PG 16.16:**
  While Statement Priority 1 (`internal/statement/dedup.go` and `internal/statement/service.go`) now validates financial identity, card mask compatibility, and merchant/description compatibility across `posted -> posted`, `pending -> pending`, `posted -> pending`, and `cancelled -> cancelled`, Online Priority 1 (`ingest.go:237-401`) trusts `(family_id, account_id, external_id)` unilaterally:
  1. **`pending -> pending` (`ingest.go:395-397`):** Unconditionally executes `stats.TransactionsSkipped++; continue` without checking amount, currency, `raw_description`, `merchant_name`, or `card_id`. In PG16 probe `ONL_P1_PendingToPending_Conflict`, an incoming `pending` transaction sharing `external_id = "op_onl_p2p"` with `-99900` RUB (vs `-50000` RUB), `"VkusVill"` (vs `"Hotel"`), `"Completely Different Purchase"` (vs `"Purchase"`), and card `c2` (vs `c1`) produced `ingested=0 skipped=1 updated=0 disc=0` (silent skip with zero discrepancies).
  2. **`posted -> posted` (`ingest.go:267-365`):** Persists discrepancies for `account_amount_minor`, `account_currency`, `raw_description`, `settled_time`, and `booking_status`, but **does not check `merchant_name`, `card_id`, or nominal `amount_minor`/`currency`**. In PG16 probe `ONL_P1_PostedToPosted_MerchantConflict` (`"Purchase"`/`"Hotel"` vs `"Purchase"`/`"VkusVill"`), result was `ingested=0 skipped=1 updated=0 disc=0`.
  3. **`pending -> posted` (`ingest.go:368-384`) & `pending -> cancelled` (`ingest.go:387-393`):** Transitions `pending` holds solely on `external_id` without checking `EvaluateMerchantMatch`, card identity, or `IsSettlementAmountWithinBounds` (or emitting a discrepancy on conflict). In PG16 probes, a `-50000` `"Hotel"` pending hold settled to `-999999` `"VkusVill"` (`updated=1 disc=0 dbStatus=posted dbAmt=-999999 entryAmt=-999999`), and another `-50000` `"Hotel"` hold cancelled on `"VkusVill"` `-999999` (`updated=1 disc=0 dbStatus=cancelled entryClass=excluded`).
* **Disposition:** Rated **P3** (consistent with R4's P3 rating on `ADV-71R4-003`) because Online `external_id` is connector-assigned (`op.ID`) rather than user-uploaded CSV, and `STAGE_7_1_R5_REMEDIATION_REPORT.md` §3 documents the provider-authoritative design choice; nevertheless, `pending -> pending` silent financial drift with zero discrepancies and missing `merchant_name` / `card_id` terminal discrepancy checks create an asymmetric gap relative to Statement Priority 1.

---

## 5. P3 & Informational Dispositions

1. **`ADV-71R2-002` (P3 — Intentionally Preserved Bounded Observation):** Verified intact; `TestStage71R3_ADV71R2002_P3BoundedObservation` passes (`0.03s`) against PG16.
2. **`ADV-71R4-003` (P3 — Remediated for Statement Path; Online Gap Tracked as `ADV-71R5-002`):** Statement Priority 1 (`MatchStagedRows` and `PromoteBatch` TOCTOU) passes all adversarial checks (`pending->pending`, `posted->posted`, `posted->pending` re-import, `cancelled->cancelled`, multi-card one-sided & conflicting masks, account scoping).
3. **`INFO` — Unlisted English Reference Prefixes (`"Order 12345"`, `"ID 12345"`):** `order` and `id` are not in `merchantNoiseWords`, so `"Order 12345"` vs `"Order 12345 - Card"` retains `"order"` as a non-numeric significant token (`AutoSettleEligible=true`). Noted for awareness; `"Order 12345"` vs `"Order 67890"` continues to return `MerchantAmbiguous` / `HasConflictingTokens=true`.
4. **Test Integrity Review:** Inspected [`internal/domain/merchant_r5_test.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant_r5_test.go), [`internal/statement/stage71_r5_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/statement/stage71_r5_remediation_test.go), and [`internal/transaction/stage71_r5_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/transaction/stage71_r5_remediation_test.go). Zero `t.Skip` calls across `internal/` and `cmd/`; assertions validate concrete classifications, `ResolutionAction`, `ErrUnresolvedStagedRows`, ledger counts, `accounting_entries` sums, and retry idempotency.

---

## 6. Observed Verification Suite Outputs (Final R5 Working Tree)

Executed cleanly after all edits, with no stray `/tmp` files remaining:

* `gofmt -l .` -> exit `0` (0 files listed)
* `git diff --check` -> exit `0` (clean)
* `ruby -ryaml -e '["api.yaml","docs/openapi/v1.yaml"].each{|f| YAML.safe_load(File.read(f))}; puts "YAML OK"'` -> `YAML OK` (exit `0`)
* `go vet ./...` -> exit `0`
* `go test ./internal/database/... -run 'TestMigration000031_|TestValidateWorkerPoolSecurity_|TestMigrations_Up_Down_Up' -count=1 -p 1` -> `ok github.com/khaliullov/family-finance/internal/database 2.213s`
* `go test -count=1 -p 1 ./...` -> **21/21 packages `ok`**:
  * `cmd/api` `11.726s`, `internal/account` `0.768s`, `internal/analytics` `0.380s`, `internal/api` `1.277s`, `internal/api/httpx` `0.386s`, `internal/auth` `2.542s`, `internal/categorizer` `1.163s`, `internal/connector` `0.354s`, `internal/connector/fixture` `0.350s`, `internal/connector/mock` `0.352s`, `internal/connector/tbank` `0.489s`, `internal/connector/tbank/personal` `0.513s`, `internal/crypto` `0.429s`, `internal/database` `9.493s`, `internal/domain` `0.373s`, `internal/queue` `1.152s`, `internal/statement` `25.112s`, `internal/telegram` `0.383s`, `internal/transaction` `9.837s`, `internal/transfermatch` `1.089s`
* `go test -race -count=1 -p 1 ./...` -> **21/21 packages `ok`**:
  * `cmd/api` `21.654s`, `internal/account` `2.258s`, `internal/analytics` `1.409s`, `internal/api` `3.797s`, `internal/api/httpx` `1.427s`, `internal/auth` `14.030s`, `internal/categorizer` `2.431s`, `internal/connector` `1.380s`, `internal/connector/fixture` `1.401s`, `internal/connector/mock` `1.376s`, `internal/connector/tbank` `1.474s`, `internal/connector/tbank/personal` `1.669s`, `internal/crypto` `1.838s`, `internal/database` `12.301s`, `internal/domain` `1.436s`, `internal/queue` `3.030s`, `internal/statement` `39.030s`, `internal/telegram` `1.415s`, `internal/transaction` `14.756s`, `internal/transfermatch` `2.499s`
