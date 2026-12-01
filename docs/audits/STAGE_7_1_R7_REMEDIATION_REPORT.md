# Stage 7.1-R7 Remediation Report (`ADV-71R6-001` + R7 Audit Follow-ups `ADV-71R7-001`–`004`)

## 1. Verified Baseline & Environment

* **Git Root:** `/Volumes/work/work/go/family-finance`
* **Branch & Upstream:** `master` tracking `origin/master`
* **Actual HEAD SHA:** `d6e0319be76cc1fcfc1c5ad477ffb9f6c162fe8b` (`fix(domain,statement,transaction): remediate Stage 7.1-R5 audit findings`)
  * *Baseline Discrepancy Note:* The R7 brief referenced prior commit `a15c4a0d26fe4f2335e31c2a67d048b67f6dc00f` plus uncommitted R6 edits. At R7 start, `d6e0319be76cc1fcfc1c5ad477ffb9f6c162fe8b` had already cleanly committed R6's production fixes, R6 regression tests, and `STAGE_7_1_R6_*` reports on `master` with a clean working tree (`git status --short` empty).
* **Working Tree State (Pre-Audit):** Uncommitted and unpushed local R7 changes only:
  * Modified: [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go) (`+738/-80`)
  * Untracked new test suites:
    * [`internal/domain/merchant_r7_test.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant_r7_test.go)
    * [`internal/transaction/stage71_r7_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/transaction/stage71_r7_remediation_test.go)
    * [`internal/statement/stage71_r7_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/statement/stage71_r7_remediation_test.go)
  * Untouched: All migrations (`000001`–`000031`), OpenAPI specs (`api.yaml`, `docs/openapi/v1.yaml`), and historical audit/remediation reports (`R1`–`R6`).
* **PostgreSQL Engine:** `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres` / `family_finance_migration_test`)
* **Migration State:** `schema_migrations` `version = 31`, `dirty = f`
* **Governance Status:** Stage 7.1 remains **NOT ACCEPTED** pending fresh independent adversarial audit pass verdict. Stage 7.2 has **not** started.

---

## 2. Root Cause of `[P2] ADV-71R6-001`

In R6, [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go) relied purely on static membership in two closed flat maps (`merchantNoiseWords` and `merchantCategoryWords`):

1. Every normalized token absent from those two flat word lists (e.g., `interneta`/`internet`, `mobilnoy`, `svyazi`/`svyaz`, `zarplaty`, `nomeru`, `telefona`, `obsluzhivanie`, `kredita`, `pogashenie`, `sebe`, `zakaza`, `denezhnykh`, `qr`, `shtrafa`, `nalogov`, `gosposhliny`, `keshbeka`, `vyplata`, `otmena`, `beznalichnaya`, `vnutrennyaya`, `vkhodyashchey`, `spisaniem`, `komissiey`, `balansa`, `fizlitsu`, `fizicheskomu`, `litsu`, `svoimi`, or transliterated forms) survived `extractTokenInfos` and was treated as commercial merchant brand identity (`SignificantTokenInfo`).
2. There was no bounded Russian banking morphology canonicalization (case/number/gender declensions across verbal nouns `-ние/-ниям/-ниями/-ниях`, `-ция/-ции/-цию/-цией/-циа`, `-ка/-ки/-ке/-ку/-кой`, velar `-ский/-ое/-ой/-ом`, neuter `-о`, and bare feminine velar genitive plurals `-уг/-ек/-ок`).
3. There was no clause-level semantic phrase classification distinguishing structured banking narratives (operation/authorization head + context-sensitive banking purpose noun/phrase) from legitimate commercial brands containing words like `интернет`, `связь`, `телефон`, `кредит`, `заказ`, `валюта`, or `вклад`.
4. Unlisted/unseen generic operation-headed prefixes (e.g., `"Оплата незнакомого документа"` vs `"Оплата незнакомого документа - Лукойл"` or `"Авторизация неизвестной суммы"` vs `"... - Ozon"`) had no strict fail-closed subset guard in Case 4 of `EvaluateMerchantMatch` or in `sharedCSVPrefixHasSignificantIdentity`.

---

## 3. Systematic Architecture & Audit Follow-Up Remediations ([`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go))

### Layer 1: Bounded Deterministic Banking Morphology & Semantic Token Roles
* Added structured types [`NarrativeClass`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L26-L36), [`BankingTokenRole`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L38-L50), and [`NarrativeAnalysis`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L52-L66).
* Implemented `canonicalizeToken` over closed `bankingExactTokens` and `bankingStemFamilies`:
  * **`RoleOperationHead`:** Russian & English banking operation verbs/nouns (`oplata`/`plata`/`platezh`/`avtoplatezh`/`avtooplata`, `pokupka`, `perevod`/`perechislenie`, `popolnenie`/`vnesenie`/`postuplenie`, `spisanie`/`uderzhanie`, `zachislenie`/`nachislenie`, `vyplata`, `pogashenie`, `vozvrat`/`otmena`/`storno`/`kompensatsiya`, `obsluzhivanie`, `oformlenie`, `otkrytie`/`zakrytie`, `raskhod`, `obmen`, `sbor`, `snyatie`/`vydacha`, `komissiya`, `operatsiya`/`tranzaktsiya`/`avtorizatsiya`/`konvertatsiya`, plus EN heads).
  * **`RoleAuthMarker` (`ADV-71R7-002`):** [`hold`, `auth`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L43) govern `RoleBankingPurpose` anywhere in a clause (so `"Hold заказа"`, `"Auth подписки"` fail closed), and trigger `HasOperationHead = true` when leading (`i == 0`, so `"Hold неизвестной суммы"` vs `"... - Ozon"` fails closed), while preserving trailing `"hold"` suffixes on real brands (`"Restaurant Bistro Hold"` -> `"Restaurant Bistro Dinner 1"`). Full Russian/EN `"авторизация"` / `"authorization"` remain unconditional `RoleOperationHead` in any position.
  * **`RoleUnconditionalNoise`:** Legal entities, locations, card/ATM/channel markers (`karta`/`card`/`sbp`/`pos`/`ecom`/`atm`/`bankomat`/`rekvizity`), prepositions (`po`, `za`, `na`, `ot`, `so`, `ko`, `iz`, `dlya`/`dlia`, `mezhdu`, `pri`, `bez`, `cherez`, `vo`), account/cash/money/tax/fine/interest/cashback/direction/counterparty boilerplate (`schet`, `sredstva` + neuter `-o`, `dengi`/`deneg`, `denezhnyy`, `sobstvennyy`, `svoy`, `sebe`, `nalichnye`, `beznalichnyy`, `protsent`/`procent`, `protsentnyy`/`procentnyy`, `vkhodyashchiy`/`iskhodyashchiy` incl. `vhodyasch`/`ishodyasch`, `vnutrenniy`/`vneshniy`, `tekushchiy`, `zhku`/`zhkkh`/`kommunalnyy`, `shtraf`, `nalog`/`nalogovyy`, `gosposhlina`/`poshlina`, `keshbek`/`cashback`, `penya`, `fizlitso`/`yurlitso`/`fizicheskiy`/`yuridicheskiy`/`litso` incl. `lic-` forms).
  * **`RoleCategory`:** Business-category & product-line qualifiers (`bank`, `magazin`, `restoran`, `kafe`/`cafe`, `bar`, `shop`, `store`, `market`, `supermarket`, `gipermarket`/`hypermarket`, `taxi`/`taksi`, `pharmacy`/`apteka`/`aptek`, `coffee`/`kofe`/`kofeynya`, `hotel`/`otel`/`gostinitsa`, `delivery`/`dostavka`/`dostavok`, `fuel`/`azs`/`gas`/`petrol`, `bakery`/`pekarnya`, `service`/`services`/`servis`, `uslugi`/`uslug`/`uslugoy`, `tovar`, `mobilnyy`, `sotovyy`).
  * **`RoleBankingPurpose` (Context-Sensitive):** Generic banking purpose objects (`internet`/`internetnyy`, `svyaz`/`sviaz`, `telefon`/`telefonnyy`, `nomer`, `balans`, `zarplata`/`zarplatnyy`, `kredit`/`kreditnyy`, `ipoteka`/`ipotechnyy`, `zaym`/`zaem`, `zakaz`, `qr`, `sms`, `proezd`, `tarif`, `podpiska`, `kvitantsiya`, `zadolzhennost`, `vznos`, `alimenty`, `arenda`, `obuchenie`, `strakhovka`/`strakhovanie`, `valyuta`/`valyutnyy`, `vklad`). Stripped **only** within a clause governed by `RoleOperationHead` or `RoleAuthMarker`.
  * **Grammar & Transliteration Completions (`ADV-71R7-001`, `ADV-71R7-003`, `ADV-71R7-004`):** Completed `sfxVerbalNoun` plural obliques (`iyam/iyami/iyakh/iyah/iam/iami/iakh`), `sfxAdjSoft` velar forms (`oe/oy/om`), `sfxNounNeuter` (`o`), `sfxFemVelarBare` (`uslug`, `aptek`, `dostavk` + `"oy"`/`"oyu"`), `sfxFemA`/`sfxFemABare` (`i` for `ы`), `sfxTsiy`/`sfxSiya` (`-ia`/`-iu`/`-a`/`-u`), and alternate `c/h/sch` stems.

### Layer 2: Clause-Level Narrative Classification & Independent Merchant Isolation
* [`AnalyzeNarrative`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L845-L957) splits at clause delimiters (`" - "`, `" — "`, `" – "`, `";"`, newlines) while preserving inline hyphenated brands (`"Т-Банк"`, `"Связь-Банк"`).
* [`AnalyzeMerchantInputs`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L963-L1042) evaluates explicit `merchant_name` separately from `raw_description` before merging, while identical CSV fallback metadata (`MerchantName == RawDescription`) inherits the generic narrative classification.
* [`ExtractSignificantTokenInfos`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L1102) and [`TokenizeSignificantMerchant`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L1108) delegate to `AnalyzeNarrative`, while [`AllTokensExtract`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L1119) preserves exact unstemmed normalized tokens.

### Layer 3: Unseen Generic Operation Prefix Fail-Closed Protection
* [`EvaluateMerchantMatch`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L1410-L1596) Case 4 and [`sharedCSVPrefixHasSignificantIdentity`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L1627-L1650) fail closed (`MerchantAmbiguous`, `AutoSettleEligible = false`, `false`) whenever the less-specific side has `HasOperationHead == true` without independent non-narrative commercial `merchant_name` metadata and the other side introduces unshared commercial tokens.

---

## 4. Call-Site & Pre-Existing Findings Status (§9 & §14)

* All call sites in [`internal/transaction/ingest.go`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go) (Online Priority 1, 1.5, 2), [`internal/statement/dedup.go`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go) (CSV Priority 1–4), and [`internal/statement/service.go`](/Volumes/work/work/go/family-finance/internal/statement/service.go) (`PromoteBatch`) delegate directly to `domain.EvaluateMerchantMatch` and `domain.EvaluateSameStatusDuplicateMerchant`.
* **`ADV-71R2-002` (P3):** Remains explicitly documented and bounded (`TestStage71R3_ADV71R2002_P3BoundedObservation`).
* **`ADV-71R5-002` (P3):** Remediated in R6 and re-verified in R7 across Online Priority 1 & Priority 1.5.

---

## 5. Added R7 Regression Suites

1. [`internal/domain/merchant_r7_test.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant_r7_test.go): `TestADV71R6001_RussianNarrativeMorphologyAndClassification`, `TestADV71R6001_RussianMorphologyInflectionParadigms`, `TestADV71R6001_TransliterationAndMixedScriptMatrix`, `TestADV71R7_MerchantCollisionAndPreservationMatrix`, `TestADV71R7_UnseenGenericOperationNarrativesFailClosed`, `TestADV71R7_NumericAndQualifierContradictions`, and `TestADV71R7_AuditorRegressionProbes_001To004` (covering all `ADV-71R7-001`–`004` cases + `"Restaurant Bistro Hold"` positive control).
2. [`internal/transaction/stage71_r7_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/transaction/stage71_r7_remediation_test.go): PG16 Online Priority 1, 1.5 (`ExternalAuthID`), Priority 2 same-status & pending settlement/cancellation suites + positive controls.
3. [`internal/statement/stage71_r7_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/statement/stage71_r7_remediation_test.go): PG16 CSV Priority 2/3 & end-to-end `UploadAndStage -> ApproveBatch -> PromoteBatch` ledger balance verification.

---

## 6. Observed Static, Migration & Full-Suite Verification Results

All checks executed on the final working tree against PostgreSQL `16.16` (`schema_migrations` version `31`, `dirty = f`):

* `gofmt -l .` -> clean (0 files, exit `0`)
* `git diff --check` -> clean (exit `0`)
* `ruby -ryaml -e '["api.yaml","docs/openapi/v1.yaml"].each{|f| YAML.load_file(f)}'` -> valid YAML (exit `0`)
* `go vet ./...` -> clean (exit `0`)
* `go list ./... | wc -l` -> `20` packages
* `go test ./internal/database/... -run 'TestMigration000031_|TestValidateWorkerPoolSecurity_|TestMigrations_Up_Down_Up' -count=1 -p 1` -> `ok github.com/khaliullov/family-finance/internal/database 1.938s`
* `go test -count=1 -p 1 ./...` -> **20 / 20 packages passed (0 failures, 0 skips)**:
  * `cmd/api` `13.419s`, `internal/account` `0.784s`, `internal/analytics` `0.376s`, `internal/api` `1.386s`, `internal/api/httpx` `0.444s`, `internal/auth` `2.688s`, `internal/categorizer` `1.177s`, `internal/connector` `0.446s`, `internal/connector/fixture` `0.371s`, `internal/connector/mock` `0.358s`, `internal/connector/tbank` `0.420s`, `internal/connector/tbank/personal` `0.516s`, `internal/crypto` `0.434s`, `internal/database` `9.196s`, `internal/domain` `0.407s`, `internal/queue` `1.178s`, `internal/statement` `26.528s`, `internal/telegram` `0.383s`, `internal/transaction` `11.743s`, `internal/transfermatch` `1.020s`
* `go test -race -count=1 -p 1 ./...` -> **20 / 20 packages passed (0 data races, 0 failures, 0 skips)**:
  * `cmd/api` `23.535s`, `internal/account` `2.284s`, `internal/analytics` `1.428s`, `internal/api` `3.902s`, `internal/api/httpx` `1.434s`, `internal/auth` `13.961s`, `internal/categorizer` `2.430s`, `internal/connector` `1.378s`, `internal/connector/fixture` `1.411s`, `internal/connector/mock` `1.401s`, `internal/connector/tbank` `1.465s`, `internal/connector/tbank/personal` `1.661s`, `internal/crypto` `1.827s`, `internal/database` `11.526s`, `internal/domain` `1.779s`, `internal/queue` `3.033s`, `internal/statement` `41.648s`, `internal/telegram` `1.426s`, `internal/transaction` `17.649s`, `internal/transfermatch` `2.686s`

Stage 7.1 remains **NOT ACCEPTED** pending the independent Stage 7.1-R7 re-audit verdict in [`docs/audits/STAGE_7_1_R7_INDEPENDENT_ADVERSARIAL_AUDIT.md`](/Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R7_INDEPENDENT_ADVERSARIAL_AUDIT.md).
