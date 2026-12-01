# Stage 7.1-R7 Independent Adversarial Re-Audit Report

## 1. Verdict

**PASS WITH OBSERVATIONS**

Independent re-audit of the updated Stage 7.1-R7 remediation in [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go) confirms that **all prior Stage 7.1-R7 findings (`[P2] ADV-71R7-001`, `[P2] ADV-71R7-002`, `[P3] ADV-71R7-003`, `[P3] ADV-71R7-004`) are cleanly resolved** without introducing regressions.

* **0 `[P0]`, 0 `[P1]`, and 0 `[P2]` defects remain.**
* All **20 / 20** Go packages pass `go vet ./...`, `go test -count=1 -p 1 ./...`, and `go test -race -count=1 -p 1 ./...` against live PostgreSQL `16.16` (`schema_migrations` `version = 31`, `dirty = f`) with **zero skipped tests (`ZERO_SKIPS`)** and zero data races.
* All migrations (`000001`–`000031`), OpenAPI specs (`api.yaml`, `docs/openapi/v1.yaml`), and prior remediation documentation remain untouched and valid.
* Two minor `[P3]` edge-case observations (`ADV-71R7-005` and `ADV-71R7-006`) discovered during fresh adversarial probing, plus the previously documented bounded `[P3] ADV-71R2-002` observation, do not block Stage 7.1 acceptance.

**Stage 7.2 Gate Status:** **CLEARED TO OPEN** (Stage 7.1 accepted with non-blocking P3 observations).

---

## 2. Exact Baseline & PostgreSQL 16 State

| Check | Observed Output / State |
|---|---|
| Git Root | `/Volumes/work/work/go/family-finance` |
| `git rev-parse HEAD` | `d6e0319be76cc1fcfc1c5ad477ffb9f6c162fe8b` (`fix(domain,statement,transaction): remediate Stage 7.1-R5 audit findings`) |
| `git branch -vv` | `* master d6e0319 [origin/master] fix(domain,statement,transaction): remediate Stage 7.1-R5 audit findings` |
| `git status --short` (pre-report) | `M internal/domain/merchant.go`, `?? docs/audits/STAGE_7_1_R7_INDEPENDENT_ADVERSARIAL_AUDIT.md`, `?? docs/audits/STAGE_7_1_R7_REMEDIATION_REPORT.md`, `?? internal/domain/merchant_r7_test.go`, `?? internal/statement/stage71_r7_remediation_test.go`, `?? internal/transaction/stage71_r7_remediation_test.go` |
| `git diff --stat` | `internal/domain/merchant.go \| 818 +++++++++++++++++++++++++++++++++++++++-----` (`738 insertions(+), 80 deletions(-)`) |
| `git diff --check` | Exit `0` (clean) |
| `gofmt -l .` | Exit `0` (clean, 0 files) |
| Migrations (`000001`–`000031`) | `31` `.up.sql` + `31` `.down.sql` files; `git diff --name-only migrations/` empty (untouched) |
| OpenAPI Specs (`api.yaml`, `docs/openapi/v1.yaml`) | Untouched (`git diff --name-only` empty); both valid YAML via `ruby -ryaml` |
| PostgreSQL 16 Engine (`shared-postgres` / `family_finance_migration_test`) | `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` |
| `schema_migrations` (`family_finance_migration_test`) | `version = 31`, `dirty = f` |
| Test Skip Audit | `grep -rn "\.Skip(" internal/ cmd/` -> `ZERO_SKIPS` |

---

## 3. Code & Call-Site Verification Summary

### 3.1 `internal/domain/merchant.go`
* **`ADV-71R7-001` Remediated:**
  * `sfxVerbalNoun` ([`#L114-L117`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L114-L117)) now covers plural obliques (`"iyam"`, `"iyami"`, `"iyakh"`, `"iyah"`, `"iam"`, `"iami"`, `"iakh"`, `"iah"`).
  * `sfxAdjSoft` ([`#L142-L146`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L142-L146)) now covers `"oe"`, `"oy"`, `"om"` for velar-stem `-ский` adjectives (`fizichesk`, `yuridichesk`).
  * `sfxNounNeuter` ([`#L128-L130`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L128-L130)) covers `-o` for `sredstv`, `fizlits`, `yurlits`, `fizlic`, `yurlic`, `lits`.
  * `sfxFemVelarBare` ([`#L99-L102`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L99-L102)) and `bankingExactTokens` (`"dostavok"` at [`#L214`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L214)) cover `"услугой"`, `"доставок"`, and `"аптек"`.
* **`ADV-71R7-002` Remediated:**
  * `"avtoriza"` (`avtorizatsiya`, `sfxTsiy`) and `"authorization"` are `RoleOperationHead` ([`#L229`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L229), [`#L279`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L279)).
  * `"hold"` and `"auth"` use `RoleAuthMarker` ([`#L228`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L228)): in [`AnalyzeNarrative`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L877-L885), `RoleAuthMarker` governs `RoleBankingPurpose` anywhere in the clause (`"Hold заказа"`, `"Auth подписки"` -> `SignificantTokens = []`) and sets `HasOperationHead = true` when leading (`i == 0`, failing closed `"Hold неизвестной суммы"` and `"Auth неизвестной суммы"` against `"... - Ozon"`), while preserving trailing `"Hold"` on genuine commercial brands (`"Restaurant Bistro Hold"` -> `"Restaurant Bistro Dinner 1"`).
* **`ADV-71R7-003` & `ADV-71R7-004` Remediated:**
  * `sfxTsiy` / `sfxSiya` ([`#L118-L124`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L118-L124)), `sfxFemA` / `sfxFemABare` (`"y"`/`"i"`), and alternate Latin stems (`procentn`/`procent`, `fizlic`/`yurlic`/`lic-`, `strahovk`/`strahovan`, `vhodyashch`/`vhodyasch`/`ishodyashch`/`ishodyasch`) now normalize cleanly.
  * `dengi`/`deneg`, `oformlenie`, `raskhod`/`rashod`, `sbor`, `avtoplatezh`/`avtooplata`, `bankomat`, `rekvizit`, `valyuta`/`valyutnyy`, and `vklad` are cleanly modeled across `bankingExactTokens` and `bankingStemFamilies`.

### 3.2 Production Call-Site Consistency
* [`internal/transaction/ingest.go`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go): Priority 1 (`external_id`, [`#L259-L393`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L259-L393)), Priority 1.5 (`external_auth_id`, [`#L396-L507`](/Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L396-L507)), and Priority 2.5/3 cross-source matching delegate directly to `domain.EvaluateMerchantMatch`, `domain.EvaluateSameStatusDuplicateMerchant`, `validateOnlinePendingToPosted`, `validateOnlinePendingToCancelled`, and `validateOnlinePendingToPending` (`ADV-71R5-002` verified intact).
* [`internal/statement/dedup.go`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go) & [`internal/statement/service.go`](/Volumes/work/work/go/family-finance/internal/statement/service.go): CSV Priorities 1–4 and `PromoteBatch` revalidation wrap and enforce `domain.EvaluateMerchantMatch` and `domain.EvaluateSameStatusDuplicateMerchant`.

---

## 4. Independent Adversarial Verification Results

All probes below were executed in an isolated temporary harness under `/tmp/r7_reaudit_probe` against verbatim copies of `internal/domain/*.go`, and `/tmp/r7_reaudit_probe` was deleted immediately afterwards.

### 4.1 Re-Verification of Prior `ADV-71R7-001`–`004` Findings (51/51 Passed)

| Category | Probed Inputs | `SignificantTokens` | `HasOperationHead` | Self-Match | vs `"... - Ozon"` | `EvaluateSameStatusDuplicateMerchant` / Bridge | Status |
|---|---|---|---|---|---|---|---|
| `ADV-71R7-001` Verbal-Noun Plural Obliques | `"Списаниями со счёта"`, `"Зачислениям на карту"`, `"Начислениями процентов"`, `"Поступлениями средств"`, `"Удержаниями налогов"`, `"Погашениями задолженности"` | `[]` | `true` | `Ambiguous`, `auto=false` | `Contradictory`, `auto=false` | `(false, true)` / `false` | **PASS** |
| `ADV-71R7-001` Velar `-ский` & Neuter `-o` | `"Физическое лицо"`, `"Юридическое лицо"`, `"Физической карте"`, `"Юридической услуги"`, `"Физическом лице"`, `"Юридическом лице"` | `[]` | `false` | `Ambiguous`, `auto=false` | `Contradictory`, `auto=false` | `(false, true)` / `false` | **PASS** |
| `ADV-71R7-001` Counterparty Neuter & Fem. Velar | `"Перевод на физлицо"`, `"Перевод на юрлицо"`, `"Оплата услугой"`, `"Оплата доставок"`, `"Аптек"` | `[]` | `true` (`false` for `"Аптек"`) | `Ambiguous`, `auto=false` | `Contradictory`, `auto=false` | `(false, true)` / `false` | **PASS** |
| `ADV-71R7-002` Authorization Phrases | `"Авторизация заказа"`, `"Авторизация подписки"`, `"Авторизация по номеру телефона"`, `"Hold заказа"`, `"Auth подписки"` | `[]` | `true` | `Ambiguous`, `auto=false` | `Contradictory`, `auto=false` | `(false, true)` / `false` | **PASS** |
| `ADV-71R7-002` Unseen Authorization Phrases | `"Авторизация неизвестной суммы"`, `"Неизвестной суммы авторизация"`, `"Hold неизвестной суммы"`, `"Auth неизвестной суммы"` | `["neizvestnoy", "summy"]` | `true` | `ExactMatch`, `auto=true` | `Ambiguous`, `auto=false` | `(false, false)` / `false` | **PASS** |
| `ADV-71R7-002` Trailing Hold Positive Control | `"Restaurant Bistro Hold"` -> `"Restaurant Bistro Dinner 1"` | `["bistro"]` | `false` | — | — | `ProbableMatch`, `auto=true`, `same=(true, false)` | **PASS** |
| `ADV-71R7-003` Alternative Latin Translits | `"oplati za svyaz"`, `"komissia banka"`, `"operacia po schetu"`, `"tranzakcia po karte"`, `"vyplata procentnyh nachisleniy"`, `"perevod fizlicu"`, `"perevod fizicheskomu licu"`, `"vhodyaschih operaciy"`, `"ishodyaschiy perevod"`, `"oplata strahovki"`, `"oplata strahovaniya"`, `"spisanie s karti"`, `"zachislenie zarplati"` | `[]` | `true` | `Ambiguous`, `auto=false` | `Contradictory`, `auto=false` | `(false, true)` / `false` | **PASS** |
| `ADV-71R7-004` Expanded Banking Vocabulary | `"Перевод денег"`, `"Возврат денег"`, `"Снятие денег"`, `"Оформление подписки"`, `"Расход по карте"`, `"Сбор за обслуживание"`, `"Автоплатёж"`, `"Автооплата связи"`, `"Снятие в банкомате"`, `"Перевод по реквизитам"`, `"Покупка валюты"`, `"Пополнение вклада"` | `[]` | `true` | `Ambiguous`, `auto=false` | `Contradictory`, `auto=false` | `(false, true)` / `false` | **PASS** |

### 4.2 Brand New Independent Adversarial Probes (Not Copied from `merchant_r7_test.go`)

| Probe | Side A / Narrative | Observed Output (`SignificantTokens`, `HasOperationHead`, Match vs `"... - Ozon"`, `same`) | Status |
|---|---|---|---|
| Unseen Noun w/ Op Head 1 | `"Оплата неизвестного штрафирования"` | `sig=[neizvestnogo, shtrafirovaniya]`, `hasOp=true`, `vsOzon=(Ambiguous, auto=false)`, `same=(false, false)`, `bridge=false` | **PASS** |
| Unseen Noun w/ Op Head 2 | `"Перевод странного контракта"` | `sig=[strannogo, kontrakta]`, `hasOp=true`, `vsOzon=(Ambiguous, auto=false)`, `same=(false, false)`, `bridge=false` | **PASS** |
| Unseen Noun w/ Op Head 3 | `"Холд странного платежа"` | `sig=[khold, strannogo]`, `hasOp=true` (via `platezha`), `vsOzon=(Ambiguous, auto=false)`, `same=(false, false)`, `bridge=false` | **PASS** |
| New Oblique / Plural / Lifecycle Phrases | `"Открытие вклада"`, `"Закрытие счёта"`, `"Внесение наличных денег"`, `"Снятие наличных в банкомате"`, `"Перевод по СБП"`, `"Перевод денежных средств"`, `"Перечислениями денежных средств"`, `"Начислениями по вкладу"`, `"Погашениям по кредитам"`, `"Юридическим лицам"`, `"Физическим лицам"`, `"Юридическими лицами"`, `"Физическими лицами"`, `"Собственными средствами"`, `"Текущими счетами"`, `"Входящими операциями"`, `"Исходящими переводами"`, `"Внутренними переводами"`, `"Внешними платежами"`, `"Оплата автоплатежом"`, `"Автоплатёж за интернет"`, `"Автоплатежи по подписке"`, `"Сборы за переводы"`, `"Расходами по карте"`, `"Реквизитами счёта"`, `"Валютная операция"`, `"Валютным переводам"` | `sig=[]`, `self=(Ambiguous, auto=false)`, `vsOzon=(Contradictory, auto=false)`, `same=(false, true)`, `bridge=false` | **PASS** |
| New Translit Phrases | `"perevodom na kartu"`, `"vnesenie nalichnyh"`, `"snyatie nalichnyh"` | `sig=[]`, `hasOp=true`, `vsOzon=(Contradictory, auto=false)`, `same=(false, true)` | **PASS** |
| Translit w/ Op Head (`ih` in `sfxAdjHard`) | `"oplata kommunalnih uslug"`, `"procentnih nachisleniy"`, `"nalogovih platezhey"` | `hasOp=true`, `vsOzon=(Ambiguous, auto=false)`, `same=(false, false)`, `bridge=false` (still guarded by Case 4) | **PASS** (self-match `[P3]` note) |
| Commercial Brands w/ Banking Words | `"Быстроденьги"`, `"Валюта Плюс"`, `"Вклад Плюс"`, `"Интернет Плюс"`, `"Связь Банк"`, `"Быстрая Оплата"`, `"Деньги Сразу"`, `"Займ Экспресс"` | Preserved cleanly; self-matches `ExactMatch`/`auto=true`; vs generic narratives `Contradictory`/`auto=false` | **PASS** |
| Numeric, Homoglyphs, Ligatures, CJK, Submerchants | `"Order 999"` vs `"Order 888"`, `"36.6"` vs `"36.6 - Card"`, `"ОZОN"` vs `"OZON"`, `"Αlpha"` vs `"Alpha"`, `"ß"` vs `"ss"`, `"東京カフェ"`, `"Ашан"` vs `"Auchan"`, `"Яндекс Go"` vs `"Яндекс Еда"`, `"Sber Bank"` vs `"Sber Market"`, `"Sber Банка"` vs `"Sber Банком"` | All fail closed or match strictly per policy (`Order 999/888` `Ambiguous`, `36.6` `Ambiguous`, homoglyphs `Ambiguous`/`Contradictory`, `"ß"` 0 tokens, `"東京カフェ"` `ExactMatch`, `"Ашан"`/`"Auchan"` `Ambiguous`, `"Яндекс Go"`/`"Еда"` `Ambiguous`, `"Sber Bank"`/`"Market"` `Ambiguous`, `"Sber Банка"`/`"Банком"` `ExactMatch`) | **PASS** |
| Cyrillic Hold / Non-leading Auth | `"Холд заказа"`, `"Холд подписки"`, `"Холд средств"`, `"Холд по карте"`, `"Холд неизвестной суммы"`, `"Предавторизация заказа"`, `"Card Hold неизвестной суммы"`, `"Неизвестной суммы Hold"`, `"Неизвестной суммы Auth"` | `khold`/`predavtorizatsiya` treated as commercial (`"Card Hold заказа"` -> `[]`, `"Card Hold неизвестной суммы"` -> `HasOperationHead=false`) | **OBS (`[P3] ADV-71R7-005`)** |
| Unlisted Synonyms / Rare Translits | `"Расчёт по карте"`, `"Расчет по карте"`, `"Безналичные расчёты"`, `"Уплата госпошлины"`, `"otkritie scheta"`, `"zakritie vklada"`, `"oplatoi za svyaz"`, `"komissiei banka"` | `raschet`/`uplata`/`otkrit`/`zakrit`/`oi`/`ei` not in stem/suffix tables | **OBS (`[P3] ADV-71R7-006`)** |

---

## 5. Remaining Findings & Observations

### `[P3] ADV-71R7-005` — Cyrillic `холд`/`предавторизация` and Noise-Prefixed `Card Hold` / `Auth` Not Treated as Operation Heads
* **Location:** [`internal/domain/merchant.go#L228`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L228), [`#L279`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L279), [`#L880-L885`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L880-L885)
* **Observed Behavior:**
  * Cyrillic `"холд"` transliterates to `"khold"` (absent from `bankingExactTokens`/`bankingStemFamilies`), and `"предавторизация"` (`"predavtorizatsiya"`) is absent, so `"Холд заказа"`, `"Холд средств"`, `"Холд неизвестной суммы"`, and `"Предавторизация заказа"` retain `khold`/`predavtorizatsiya` as commercial tokens (`AutoSettleEligible = true` vs `"... - Ozon"`).
  * `RoleAuthMarker` sets `HasOperationHead = true` only when `i == 0`. When preceded purely by non-commercial noise (e.g. `"Card Hold неизвестной суммы"`), `HasOperationHead` stays `false`, allowing subset overlap vs `"... - Ozon"` (`"Card Hold заказа"` still strips `zakaza` to `[]`).
* **Impact:** Low-frequency edge case; trailing `Hold` on genuine brands (`"Restaurant Bistro Hold"`) remains cleanly protected.

### `[P3] ADV-71R7-006` — Remaining Minor Russian Synonyms (`расчёт`, `уплата`) and Rare ASCII Translit Variants (`otkritie`, `ih`, `oi`/`ei`)
* **Location:** [`internal/domain/merchant.go#L125-L141`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L125-L141), [`#L263-L305`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L263-L305)
* **Observed Behavior:**
  * `"расчёт"`/`"расчет"` (`"Расчёт по карте"`, `"Безналичные расчёты"`) and `"уплата"` (`"Уплата госпошлины"`) are unlisted in `bankingStemFamilies`.
  * Informal ASCII transliterations using `i` for `ы` in `otkritie`/`zakritie`, `ih` in `sfxAdjHard` (`kommunalnih uslug`), or `oi`/`ei` for `ой`/`ей` (`oplatoi za svyaz`, `komissiei banka`) fall outside the stem/suffix tables (Cyrillic inputs always transliterate `й` -> `y`, so Cyrillic narratives are unaffected).

### `[INFO]` — Pre-Existing Documented Observations
* **`ADV-71R2-002` (P3, Bounded Observation):** Exact-timestamp multi-row ambiguity within a CSV batch conservatively routes to `DuplicateStatusPotential` / `ResolutionActionPending` (`TestStage71R3_ADV71R2002_P3BoundedObservation`).
* **`ADV-71R5-002` (Remediated):** Online Priority 1 (`external_id`) & Priority 1.5 (`external_auth_id`) validation confirmed intact across all lifecycle paths.
* **Conservative Trade-offs:** `"Вкладам физических лиц"` without an operation head preserves `vkladam` so commercial brands like `"Вклад Плюс"` remain protected; `"Оплата.ру"` self-match remains conservatively `MerchantAmbiguous`.

---

## 6. Full Observed Verification Suite Results

Executed directly on the final working tree against live PostgreSQL `16.16` (`schema_migrations` `version = 31`, `dirty = f`):

* `gofmt -l .` -> clean (0 files, exit `0`)
* `git diff --check` -> clean (exit `0`)
* `ruby -ryaml -e '["api.yaml","docs/openapi/v1.yaml"].each{|f| YAML.load_file(f)}'` -> valid YAML (exit `0`)
* `go vet ./...` -> clean (exit `0`)
* `go list ./... | wc -l` -> `20` packages
* `go test -v ./internal/database/... -run 'TestMigration000031_|TestValidateWorkerPoolSecurity_|TestMigrations_Up_Down_Up' -count=1 -p 1` -> `ok github.com/khaliullov/family-finance/internal/database 1.929s` (4/4 tests passed, 0 skips)
* `go test -count=1 -p 1 ./...` -> **20 / 20 packages passed (0 failures, 0 skips)**:
  * `github.com/khaliullov/family-finance/cmd/api` `13.574s`
  * `github.com/khaliullov/family-finance/internal/account` `0.769s`
  * `github.com/khaliullov/family-finance/internal/analytics` `0.376s`
  * `github.com/khaliullov/family-finance/internal/api` `1.388s`
  * `github.com/khaliullov/family-finance/internal/api/httpx` `0.382s`
  * `github.com/khaliullov/family-finance/internal/auth` `2.646s`
  * `github.com/khaliullov/family-finance/internal/categorizer` `1.181s`
  * `github.com/khaliullov/family-finance/internal/connector` `0.355s`
  * `github.com/khaliullov/family-finance/internal/connector/fixture` `0.365s`
  * `github.com/khaliullov/family-finance/internal/connector/mock` `0.352s`
  * `github.com/khaliullov/family-finance/internal/connector/tbank` `0.422s`
  * `github.com/khaliullov/family-finance/internal/connector/tbank/personal` `0.508s`
  * `github.com/khaliullov/family-finance/internal/crypto` `0.437s`
  * `github.com/khaliullov/family-finance/internal/database` `8.771s`
  * `github.com/khaliullov/family-finance/internal/domain` `0.423s`
  * `github.com/khaliullov/family-finance/internal/queue` `1.176s`
  * `github.com/khaliullov/family-finance/internal/statement` `26.477s`
  * `github.com/khaliullov/family-finance/internal/telegram` `0.371s`
  * `github.com/khaliullov/family-finance/internal/transaction` `11.749s`
  * `github.com/khaliullov/family-finance/internal/transfermatch` `1.047s`
* `go test -race -count=1 -p 1 ./...` -> **20 / 20 packages passed (0 data races, 0 failures, 0 skips)**:
  * `github.com/khaliullov/family-finance/cmd/api` `23.947s`
  * `github.com/khaliullov/family-finance/internal/account` `2.264s`
  * `github.com/khaliullov/family-finance/internal/analytics` `1.412s`
  * `github.com/khaliullov/family-finance/internal/api` `3.909s`
  * `github.com/khaliullov/family-finance/internal/api/httpx` `1.419s`
  * `github.com/khaliullov/family-finance/internal/auth` `14.102s`
  * `github.com/khaliullov/family-finance/internal/categorizer` `2.427s`
  * `github.com/khaliullov/family-finance/internal/connector` `1.385s`
  * `github.com/khaliullov/family-finance/internal/connector/fixture` `1.398s`
  * `github.com/khaliullov/family-finance/internal/connector/mock` `1.381s`
  * `github.com/khaliullov/family-finance/internal/connector/tbank` `1.471s`
  * `github.com/khaliullov/family-finance/internal/connector/tbank/personal` `1.683s`
  * `github.com/khaliullov/family-finance/internal/crypto` `1.827s`
  * `github.com/khaliullov/family-finance/internal/database` `11.643s`
  * `github.com/khaliullov/family-finance/internal/domain` `2.176s`
  * `github.com/khaliullov/family-finance/internal/queue` `3.021s`
  * `github.com/khaliullov/family-finance/internal/statement` `41.982s`
  * `github.com/khaliullov/family-finance/internal/telegram` `1.403s`
  * `github.com/khaliullov/family-finance/internal/transaction` `17.624s`
  * `github.com/khaliullov/family-finance/internal/transfermatch` `2.496s`

---

## 7. Final Stage 7.1 Acceptance Verdict

* **Verdict:** **PASS WITH OBSERVATIONS**
* **Stage 7.2 Gate:** **CLEARED TO OPEN.** All prior `[P2]` and `[P3]` findings (`ADV-71R7-001`–`004`) are resolved; remaining `[P3]` observations (`ADV-71R7-005`, `ADV-71R7-006`, `ADV-71R2-002`) are non-blocking.
