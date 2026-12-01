# Stage 7.1-R6 Independent Adversarial Audit Report

## 1. Verdict

**FAIL**

Stage 7.1-R6 **remediated `ADV-71R5-002`** across Online Priority 1 (`external_id`) and Priority 1.5 (`external_auth_id`) in [`internal/transaction/ingest.go`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go), and all **20/20** Go packages (`go list ./...`) pass `go vet ./...`, `go test -count=1 -p 1 ./...`, and `go test -race -count=1 -p 1 ./...` against live PostgreSQL 16.16 with zero `t.Skip` calls or weakened assertions.

However, independent adversarial probing against the canonical domain matcher and live PostgreSQL 16.16 proved that **`ADV-71R5-001` (`ADV-71R4-002`) remains only partially remediated (`ADV-71R6-001`, P2)**: while the 17 explicitly listed R6 phrases now produce zero significant tokens and fail closed, **49 of 62** hunted everyday Russian banking boilerplate, inflection, and transliteration narratives (including `"Оплата за интернет"`, `"Оплата мобильной связи"`, `"Зачисление зарплаты"`, `"Перевод по номеру телефона"`, `"Плата за обслуживание"`, `"Оплата кредита"`, `"Погашение кредита"`, `"Перевод себе"`, `"Оплата заказа"`, `"Безналичная оплата"`, `"Входящей операции"`, etc.) still survive `TokenizeSignificantMerchant` and continue to cause **silent duplicate suppression (`confirmed_duplicate` / `skip_duplicate` in CSV Priority 2 & end-to-end `PromoteBatch`, `ingested=0 skipped=1` in Online Priority 2)** and **erroneous auto-settlement of pending holds (`settlement_update` / `apply_settlement` in CSV Priority 3, `updated=1` in Online Priority 2)**.

Per audit rules, any remaining P2 defect requires a **FAIL** verdict. Stage 7.1 remains **NOT ACCEPTED**, and Stage 7.2 must **not** start until `ADV-71R6-001` is remediated and re-audited.

---

## 2. Verified Baseline & Environment

| Check | Observed Value |
|---|---|
| Git Root | `/Volumes/work/work/go/family-finance` |
| Branch / Upstream | `master` tracking `origin/master` |
| `HEAD` SHA | `a15c4a0d26fe4f2335e31c2a67d048b67f6dc00f` |
| Pre-Audit Working Tree (`git status --short`) | `M internal/domain/merchant.go`, `M internal/transaction/ingest.go`, `M internal/transaction/lifecycle_test.go`, `?? docs/audits/STAGE_7_1_R6_REMEDIATION_REPORT.md`, `?? internal/domain/merchant_r6_test.go`, `?? internal/statement/stage71_r6_remediation_test.go`, `?? internal/transaction/stage71_r6_remediation_test.go` |
| Migrations (`000001`–`000031`) & OpenAPI | Untouched (`api.yaml`, `docs/openapi/v1.yaml` valid via `YAML.safe_load`) |
| PostgreSQL Engine | `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres` / `family_finance_migration_test`) |
| `schema_migrations` | `version = 31`, `dirty = f` |

*(Reporting note: `STAGE_7_1_R6_REMEDIATION_REPORT.md` states `21/21` packages; `go list ./...` enumerates `20` packages, and all `20/20` packages pass.)*

---

## 3. Independent Verification Matrix (Code + Live PG 16.16 Probes)

All live database probes were executed against PostgreSQL 16.16 via non-mutating `/tmp` Go `-overlay` test harnesses (all temporary `/tmp` files removed after execution).

| Target / Scenario | Path(s) Verified | Observed Outcome | Status |
|---|---|---|---|
| `ADV-71R5-001` (17 reported & companion phrases): `"Оплата ЖКУ"`, `"Списание средств"`, `"Снятие наличных"`, `"Выдача наличных"`, `"Внесение наличных"`, `"Входящий перевод"`, `"Исходящий перевод"`, `"Возврат покупки"`, `"Комиссия банка"`, `"Оплата товаров"`, `"Перевод между счетами"`, `"Начисление процентов"`, `"Внесение средств"`, `"Операция по счёту"`, `"Перевод со счета"`, `"Платеж за ЖКУ"`, `"Комиссия за перевод"` | Domain (`merchant.go`), CSV Priority 2/3 & `PromoteBatch`, Online Priority 2 | Zero significant tokens; `MerchantContradictory` (`AutoSettleEligible=false`) vs branded; same-status `compat=false`, `sigPref=false`; PG16 CSV & Online never suppress or auto-settle | **PASS** |
| `ADV-71R5-001` (legitimate & alphanumeric merchants + numeric-only prefixes): `МТС`, `ВкусВилл`, `Пушкин`, `Яндекс.Маркет`, `Яндекс.Такси`, `Ригла 36.6`, `Тинькофф Банк`, `585` exact, `Rigla 36.6`; plus numeric-only `12345`, `36.6`, `Pharmacy 36.6` vs `... - Hotel`/`Card` | Domain (`merchant.go`) | All 9 legitimate merchants preserve `AutoSettleEligible=true` with expected classification; all 3 numeric-only prefixes remain fail-closed (`AutoSettleEligible=false`, `compat=false`) | **PASS** |
| `ADV-71R5-001` (adversarial hunt for uncovered Russian banking boilerplate, inflections & transliterations) | Domain, CSV Priority 2/3 & `UploadAndStage -> ApproveBatch -> PromoteBatch` (PG16), Online Priority 2 (PG16) | **49 / 62** hunted phrases still yield significant tokens and **bypass** duplicate & settlement guards — see Finding **`ADV-71R6-001` (P2)** | **FAIL** |
| `ADV-71R5-002`: Online Priority 1 (`external_id`) & Priority 1.5 (`external_auth_id`) across `pending->pending`, `posted->posted`, `pending->posted`, `pending->cancelled` | [`internal/transaction/ingest.go`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L256-L507), [`L1549-L1836`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1549-L1836) + PG16 probes | `pending->pending`: contradictory merchant, diff card, multi-card one-sided, currency, amount, missing merchant, generic desc, reversed order all skip safely + record durable discrepancy; `posted->posted`: preserves immutability + records `merchant_name`, `card_identity`, `nominal_amount`, `nominal_currency`, `amount`, `currency`; `pending->posted`: blocks unrelated merchant, card conflict, multi-card one-sided, currency, amount OOB, `Coffee Hold` +3.33% w/o MCC, generic desc, missing merchant, refund opposite-sign, out-of-window >14d, and Priority 1.5 (`ExternalAuthID`) conflicts (merchant, card, multi-card one-sided, amount OOB, currency); `pending->cancelled`: blocks unrelated merchant, card conflict, currency, amount mismatch, generic desc, missing merchant; retry idempotency on `reconciliation_discrepancies` & `accounting_entries` verified | **PASS** |
| `lifecycle_test.go` fixture review (`Coffee Hold` -> `Cofix` / `Cofix Coffee`, `MCC 5814`) | [`internal/transaction/lifecycle_test.go:218-266`](/Volumes/work/work/go/family-finance/internal/transaction/lifecycle_test.go#L218-L266) | Confirmed genuinely forced by Stage 7.1 invariants (`"coffee"` is category word + `"hold"` is noise word -> 0 sig tokens -> `MerchantContradictory` vs `"Coffee Hold Settled"`, and `+3.33%` exceeds `±2%` without tipping MCC); negative regressions for `Coffee Hold` +3.33% w/o MCC verified fail-closed in PG16 | **PASS** |
| Statement Priority 1 (`ADV-71R4-003`) & bounded P3 (`ADV-71R2-002`) | [`internal/statement/dedup.go`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go), [`internal/statement/service.go`](/Volumes/work/work/go/family-finance/internal/statement/service.go) | `TestStage71R5_CSVNumericRussianAndExternalIDPolicy` & `TestStage71R3_ADV71R2002_P3BoundedObservation` pass cleanly against PG 16.16 | **PASS** |

---

## 4. Findings by Severity

### [P2] `ADV-71R6-001`: Uncovered Russian Banking Boilerplate, Grammatical Inflections, and Transliterations Bypass Duplicate & Settlement Guardrails

* **Location:** [`internal/domain/merchant.go:27-86`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L27-L86) (`merchantNoiseWords`, `merchantCategoryWords`), affecting `TokenizeSignificantMerchant`, `EvaluateMerchantMatch`, `EvaluateSameStatusDuplicateMerchant`, and `sharedCSVPrefixHasSignificantIdentity`.
* **Root Cause:** Stage 7.1-R6 continued an ad-hoc manual enumeration of selected words and partial grammatical inflections rather than systematically covering standard Russian banking narrative nouns/adjectives and full paradigm inflections (or isolating generic banking narrative tokens). As a result:
  1. **Common Russian banking boilerplate phrases** absent from `merchantNoiseWords` / `merchantCategoryWords` retain non-numeric significant tokens:
     * Internet / telecom / balance: `"Оплата за интернет"` / `"Оплата интернета"` (`internet`, `interneta`), `"Оплата мобильной связи"` / `"Оплата сотовой связи"` / `"Оплата связи"` (`mobilnoy`, `sotovoy`, `svyazi`), `"Пополнение телефона"` / `"Оплата телефона"` (`telefona`), `"Пополнение баланса"` (`balansa`)
     * Salary / transfers / SBP / P2P: `"Зачисление зарплаты"` (`zarplaty`), `"Перевод по номеру телефона"` / `"Перевод по номеру карты"` (`nomeru`, `telefona`), `"Перевод себе"` / `"Перевод на свой счет"` / `"Перевод между своими счетами"` (`sebe`, `svoy`, `svoimi`), `"Перевод физическому лицу"` / `"Перевод физлицу"` (`fizicheskomu`, `litsu`, `fizlitsu`)
     * Service fees / loans / orders / refunds / reversals / QR / taxes / rewards: `"Плата за обслуживание"` / `"Обслуживание карты"` / `"Обслуживание счета"` / `"Комиссия за обслуживание"` (`plata`, `obsluzhivanie`), `"Оплата кредита"` / `"Погашение кредита"` / `"Погашение задолженности"` (`kredita`, `pogashenie`, `zadolzhennosti`), `"Оплата заказа"` (`zakaza`), `"Возврат денежных средств"` (`denezhnykh`), `"Оплата по QR"` (`qr`), `"Оплата штрафа"` (`shtrafa`), `"Оплата налогов"` (`nalogov`), `"Оплата госпошлины"` (`gosposhliny`), `"Начисление кэшбэка"` (`keshbeka`), `"Выплата процентов"` (`vyplata`), `"Отмена покупки"` / `"Отмена операции"` (`otmena`)
  2. **Missing feminine / instrumental / prepositional inflections of words already added in R6**:
     * `beznalichnyy` is listed, but `"Безналичная оплата"` (`beznalichnaya`) is omitted.
     * `vnutrenniy` is listed, but `"Внутренняя операция"` (`vnutrennyaya`) is omitted.
     * `vkhodyashchiy`/`vkhodyashchaya`/`vkhodyashchee`/`vkhodyashchie`/`vkhodyashchego` are listed, but oblique `"Входящей операции"` (`vkhodyashchey`) is omitted (same for `iskhodyashchey`).
     * `spisanie`/`spisaniya`, `komissiya`/`komissii`/`komissiyu`, `vozvrat`/`vozvrata`/`vozvraty`/`vozvratu` omit instrumental `"Списанием средств"` (`spisaniem`), `"Комиссией банка"` (`komissiey`), `"Возвратом покупки"` (`vozvratom`).
  3. **Transliterated counterparts** (`"Oplata za internet"`, `"Oplata mobilnoy svyazi"`, `"Zachislenie zarplaty"`, `"Perevod po nomeru telefona"`, `"Plata za obsluzhivanie"`, `"Oplata kredita"`, `"Pogashenie kredita"`, `"Perevod sebe"`, `"Oplata zakaza"`) fail identically.
* **PG 16.16 Reproduction Evidence:**
  1. **Domain (`EvaluateMerchantMatch`, `EvaluateSameStatusDuplicateMerchant`, `sharedCSVPrefixHasSignificantIdentity`):**
     49/62 hunted phrases produced non-empty `TokenizeSignificantMerchant`, `EvaluateMerchantMatch(nil, phrase, nil, phrase+" - "+brand) = (MerchantProbableMatch, AutoSettleEligible=true)`, `EvaluateSameStatusDuplicateMerchant(nil, phrase, nil, phrase+" - "+brand, true) = (true, false)`, and `sharedCSVPrefixHasSignificantIdentity = true`.
  2. **Online `IngestBatch` Priority 2 (PG16):**
     * **Same-Status False Suppression (`ingested=0 skipped=1 db_tx_cnt=1`):** Observed on all 11 probed vectors (`OplataZaInternet_vs_Rostelekom`, `OplataMobilnoySvyazi_vs_MTS`, `ZachislenieZarplaty_vs_Romashka`, `PerevodPoNomeruTelefona_vs_Ivan`, `PlataZaObsluzhivanie_vs_Tinkoff`, `OplataKredita_vs_Sberbank`, `PogashenieKredita_vs_VTB`, `PerevodSebe_vs_Alfa`, `OplataZakaza_vs_Ozon`, `BeznalichnayaOplata_vs_Pyaterochka`, `VkhodyashcheyOperatsii_vs_Ivan`).
     * **Pending -> Posted Erroneous Auto-Settlement (`updated=1 ingested=0 hold_status=posted`):** Observed on all 6 probed purchase holds (`OplataZaInternet_vs_Rostelekom`, `OplataMobilnoySvyazi_vs_MTS`, `OplataKredita_vs_Sberbank`, `PogashenieKredita_vs_VTB`, `OplataZakaza_vs_Ozon`, `BeznalichnayaOplata_vs_Pyaterochka`).
  3. **CSV `MatchStagedRows` Priority 2 & Priority 3 (PG16):**
     * **CSV Priority 2:** All 10 probed vectors (`OplataZaInternet_vs_Rostelekom`, `OplataMobilnoySvyazi_vs_MTS`, `ZachislenieZarplaty_vs_Romashka`, `PerevodPoNomeruTelefona_vs_Ivan`, `PlataZaObsluzhivanie_vs_Tinkoff`, `OplataKredita_vs_Sberbank`, `PogashenieKredita_vs_VTB`, `PerevodSebe_vs_Alfa`, `OplataZakaza_vs_Ozon`, `BeznalichnayaOplata_vs_Pyaterochka`) returned `status=confirmed_duplicate action=skip_duplicate`.
     * **CSV Priority 3:** All 10 probed vectors auto-settled (`status=settlement_update action=apply_settlement`).
  4. **End-to-End CSV `UploadAndStage -> ApproveBatch -> PromoteBatch` (PG16):**
     * Replicating real T-Bank Personal API fallback (`mapper.go:217` setting `MerchantName = op.Description` when `op.Merchant == nil` for purchases) and T-Bank CSV parser (`tbank_csv.go:541-544` setting `MerchantName = Описание` for purchases and `nil` for fees/transfers/salary), all 8 end-to-end `PromoteBatch` probes **silently dropped distinct transactions** (`committed=0 skipped=1 db_tx_cnt=1`):
       * `Purchase_OplataZaInternet_vs_Rostelekom` (`sum=-50000`)
       * `Purchase_OplataMobilnoySvyazi_vs_MTS` (`sum=-50000`)
       * `Purchase_OplataZakaza_vs_Ozon` (`sum=-50000`)
       * `Purchase_BeznalichnayaOplata_vs_Pyaterochka` (`sum=-50000`)
       * `Fee_PlataZaObsluzhivanie_vs_Tinkoff` (`sum=-50000`)
       * `Transfer_PerevodPoNomeruTelefona_vs_Ivan` (`sum=-50000`)
       * `Transfer_PerevodSebe_vs_Alfa` (`sum=-50000`)
       * `Salary_ZachislenieZarplaty_vs_Romashka` (`sum=50000`)

---

## 5. P3 & Informational Dispositions

1. **`ADV-71R5-002` (P3 — REMEDIATED):** Online Priority 1 (`external_id`) and Priority 1.5 (`external_auth_id`) now enforce card, currency/sign, nominal amount/currency, bounded amount variance, lifecycle time window, and canonical merchant validation across `pending -> pending`, `posted -> posted`, `pending -> posted`, and `pending -> cancelled`, preserving holds/terminals unmutated and emitting idempotent durable `reconciliation_discrepancies`.
2. **`ADV-71R2-002` (P3 — Preserved Bounded Observation):** Intact; `TestStage71R3_ADV71R2002_P3BoundedObservation` passes (`0.06s`) against PG 16.16.
3. **`ADV-71R4-003` (P3 — Remediated):** `TestStage71R5_CSVNumericRussianAndExternalIDPolicy` passes (`0.63s`) against PG 16.16.
4. **Test Integrity Review:** Zero `t.Skip` / `.Skip(` calls exist across `internal/` and `cmd/`. The `lifecycle_test.go` change (`"Coffee Hold"` -> `"Cofix"`/`"Cofix Coffee"`, `MCC 5814`) was verified as strictly required by Stage 7.1 invariants, and R6 added explicit negative tests covering `"Coffee Hold"` `+3.33%` without MCC (`MerchantCategory`/generic noise + non-MCC tip).

---

## 6. Observed Verification Suite Outputs

Executed directly against the audited working tree and PostgreSQL 16.16 (zero `/tmp` probe files remaining):

* `gofmt -l .` -> exit `0` (clean; 0 files listed)
* `git diff --check` -> exit `0` (clean)
* `ruby -ryaml -e 'YAML.safe_load(File.read("api.yaml")); YAML.safe_load(File.read("docs/openapi/v1.yaml")); puts "YAML OK"'` -> `YAML OK` (exit `0`)
* `go vet ./...` -> exit `0` (clean)
* `go test ./internal/database/... -run 'TestMigration000031_|TestValidateWorkerPoolSecurity_|TestMigrations_Up_Down_Up' -count=1 -p 1` -> `ok github.com/khaliullov/family-finance/internal/database 2.347s`
* `go test -count=1 -p 1 ./...` -> **20/20 packages `ok`**:
  `cmd/api` `12.202s`, `internal/account` `0.773s`, `internal/analytics` `0.368s`, `internal/api` `1.315s`, `internal/api/httpx` `0.385s`, `internal/auth` `2.587s`, `internal/categorizer` `1.215s`, `internal/connector` `0.354s`, `internal/connector/fixture` `0.356s`, `internal/connector/mock` `0.356s`, `internal/connector/tbank` `0.410s`, `internal/connector/tbank/personal` `0.531s`, `internal/crypto` `0.427s`, `internal/database` `9.466s`, `internal/domain` `0.373s`, `internal/queue` `1.168s`, `internal/statement` `26.986s`, `internal/telegram` `0.384s`, `internal/transaction` `11.613s`, `internal/transfermatch` `1.085s`
* `go test -race -count=1 -p 1 ./...` -> **20/20 packages `ok`**:
  `cmd/api` `22.161s`, `internal/account` `2.711s`, `internal/analytics` `1.410s`, `internal/api` `3.827s`, `internal/api/httpx` `1.411s`, `internal/auth` `14.038s`, `internal/categorizer` `2.400s`, `internal/connector` `1.363s`, `internal/connector/fixture` `1.385s`, `internal/connector/mock` `1.371s`, `internal/connector/tbank` `1.462s`, `internal/connector/tbank/personal` `1.649s`, `internal/crypto` `1.825s`, `internal/database` `11.781s`, `internal/domain` `1.453s`, `internal/queue` `3.047s`, `internal/statement` `41.369s`, `internal/telegram` `1.403s`, `internal/transaction` `16.420s`, `internal/transfermatch` `2.478s`
