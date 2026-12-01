# Stage 7.1-R5 Remediation Report (`ADV-71R4-001`, `ADV-71R4-002`, `ADV-71R4-003`)

## 1. Verified Baseline & Git/DB Environment

* **Git Root:** `/Volumes/work/work/go/family-finance`
* **Branch & Upstream:** `master` tracking `origin/master`
* **HEAD SHA:** `c26de4c2355ba521b546a6e55a2469c5299bc1ee` (`fix(domain,statement,transaction): remediate Stage 7.1-R3 audit findings`)
  * *Baseline Note:* The R5 prompt cited R4's earlier `dfe30664b893e672145bfb886f0c73b2eef366ed` working tree, whereas actual clean `HEAD` on `master` at R5 start was `c26de4c2355ba521b546a6e55a2469c5299bc1ee` (with all R4 code, tests, and audit docs already committed cleanly onto `master`).
* **Working Tree Status:** Uncommitted and unpushed local R5 remediation edits (`3` modified production files, `3` new regression test files, plus this report). Migrations (`000001`–`000031`) and OpenAPI files (`api.yaml`, `docs/openapi/v1.yaml`) are untouched.
* **PostgreSQL 16 Live Engine:** `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres` / `family_finance_migration_test`)
* **Migration State:** `version = 31`, `dirty = f`
* **Governance Note:** This remediation report does **not** declare Stage 7.1 accepted; acceptance depends exclusively on the independent Stage 7.1-R5 adversarial audit verdict. Stage 7.2 has **not** started.

---

## 2. Remediated Findings & Root Causes

### `ADV-71R4-001` — P2: Numeric-Only Prefix / Stopword-Suffix Bypass

* **Root Cause:**
  1. `EvaluateMerchantMatch` Case 3 ([`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L837-L872)) enforced `qualifierConflict` and `hasMixedScriptToken` guards when `shared == len(stTokens) && shared == len(candTokens)`, but omitted the `allSharedNumeric` ambiguity rule present in Cases 2 and 4. Consequently, pure numeric or category+numeric pairs with extra noise/category/comment tokens or mismatched `merchant_name` (`"12345"` vs `"12345 - Hotel"`, `"36.6"` vs `"36.6 - Card"`, `"36.6"` vs `"36.6 - Hotel"`, `"Pharmacy 36.6"` vs `"Pharmacy 36.6 - Card"`) returned `MerchantNormalizedMatch` (`AutoSettleEligible = true`).
  2. `sharedCSVPrefixHasSignificantIdentity` ([`internal/domain/merchant.go:951-969`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L951-L969)) checked `len(TokenizeSignificantMerchant(a)) > 0`, treating numeric-only prefixes (`"12345"`, `"36.6"`, `"Pharmacy 36.6"`) as sufficient CSV comment-bridge identity.
* **Remediation:**
  * Added shared helpers `tokenSetsEqual` ([`merchant.go:909-919`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L909-L919)) and `hasNonNumericSignificantToken` ([`merchant.go:921-928`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L921-L928)) reusing canonical `ExtractSignificantTokenInfos` without duplicating tokenization.
  * Tightened `EvaluateMerchantMatch` Case 3 so whenever `allSharedNumeric` is true, it requires `tokenSetsEqual(AllTokensExtract(stCombined), AllTokensExtract(candCombined))` AND exact `CanonicalizeUnicodeForMatching` equality on both description (`stCleanD == candCleanD`) and cleaned merchant name (`stCleanM == candCleanM`); otherwise it fails closed as `MerchantAmbiguous` (`AutoSettleEligible = false`).
  * Tightened `sharedCSVPrefixHasSignificantIdentity` to call `hasNonNumericSignificantToken(a)` so `" - "` comment bridging never treats numeric-only prefixes as standalone brand identity, while preserving genuine text+numeric merchants (`"Rigla 36.6"`, `"A585"`) and exact numeric duplicates (`"585"` vs `"585"`).

### `ADV-71R4-002` — P2: Russian Generic Payment/Transfer Boilerplate Vocabulary Gap

* **Root Cause:** `merchantCategoryWords` omitted `"uslug"` (`услуг`, genitive plural of `"uslugi"`/`услуги` as in `"Оплата услуг"`), and `merchantNoiseWords` omitted generic Russian transfer/payment nouns (`"perevod"`, `"perevody"`, `"popolnenie"`, `"platezh"`, `"platezhi"`, `"vozvrat"`, etc.) as well as Russian short prepositions (`"po"`, `"ot"`, `"na"`, `"iz"`, `"za"`, `"dlya"`) and `"karty"`/`"kartu"`/`"karte"`, allowing unbranded boilerplate (`"Оплата услуг"`, `"Перевод"`, `"Перевод по СБП"`, `"Пополнение"`, `"Платёж"`, `"Возврат"`) to match branded suffix transactions.
* **Remediation & Defensibility:** Added only verified non-brand generic operation/preposition/category terms in [`internal/domain/merchant.go:35-62`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go#L35-L62):
  * `merchantCategoryWords`: `"uslug"` (`услуг`), `"usluga"` (`услуга`).
  * `merchantNoiseWords`: `"transfer"`, `"transfers"`, `"perevod"`, `"perevody"`, `"perechislenie"`, `"postuplenie"`, `"popolnenie"`, `"platezh"`, `"platezhi"`, `"vozvrat"`, `"refund"`, `"snyatie"`, `"komissiya"`, `"onlayn"`, `"kartu"`, `"karte"`, plus Russian prepositions `"po"`, `"ot"`, `"na"`, `"iz"`, `"za"`, `"dlya"`. *(Note: purposefully avoided adding words like `"deposit"` that appear in real merchant titles such as `"Hotel Deposit"`.)*

### `ADV-71R4-003` — P3: Pending & External-ID Merchant/Card Contradiction

* **Root Cause:** Statement `external_id` matching checked `isVerifiedPostedDuplicate` (`MerchantContradictory` rejection only, missing `!compat` and card-mask check), left `pending -> pending` (`dedup.go`, `service.go:1471`) without merchant identity verification (`fingerprint_hash` excludes `merchant_name`), omitted merchant/card checks in `isVerifiedPendingReimportOfPosted` and `cancelled -> cancelled`, and skipped card-mask compatibility verification across same-status `external_id` paths.
* **Remediation:**
  * Added unified method [`isVerifiedPendingDuplicate`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go#L769-L793) and hardened [`isVerifiedPostedDuplicate`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go#L735-L767) and [`isVerifiedPendingReimportOfPosted`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go#L795-L831) in [`internal/statement/dedup.go`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go): all enforce `(family_id, account_id, external_id)` scope, financial identity, `evaluateCardMaskCompatibility(..., multiCardAccount)`, and canonical merchant compatibility (`EvaluateSameStatusDuplicateMerchant` with `compat && !conflict`, or `EvaluateMerchantMatch` on hold re-imports), plus matching guard on `cancelled -> cancelled` (`dedup.go:1010`).
  * Updated both `MatchStagedRows` Priority 1 (`dedup.go:930–1025`) and `PromoteBatch` concurrent TOCTOU revalidation ([`service.go:1445–1487`](/Volumes/work/work/go/family-finance/internal/statement/service.go#L1445-L1487)) to call the exact same shared verification methods.

---

## 3. Complete Cross-Path Consistency Audit Matrix

| Matching Path | Evidence | Merchant Policy Enforced | Numeric Ambiguity Enforced | External-ID Scope Enforced | Revalidation | Fail-Closed Behavior |
|---|---|---|---|---|---|---|
| Online Priority 1 (`ingest.go:250`) | `(family_id, account_id, external_id)` | Provider-authoritative `op.ID`; terminal writes discrepancies; same-status skips | N/A (`external_id` exact row) | `(family_id, account_id, external_id)` | On every sync (`FOR UPDATE`) | Discrepancies persisted; no silent overwrite |
| Online Priority 1.5 (`ingest.go:404`) | `(family_id, account_id, external_auth_id)` | Pending hold settle/cancel by auth ID | N/A (`external_auth_id` exact hold) | `(family_id, account_id, external_auth_id)` | `FOR UPDATE` | Only open `pending` hold |
| Online Priority 2 Pending Settle/Cancel (`ingest.go:888–992`) | `merchant`, `raw_desc`, card mask, bounds, time | `EvaluateMerchantMatch` (`Probable+` + exact; `Normalized+` bounded) | Case 2/3/4 `allSharedNumeric -> MerchantAmbiguous` | `externalIDsConflict` blocks distinct IDs | N/A (atomic tx) | Hold stays `pending`; discrepancy recorded |
| Online Priority 2 Same-Status & Multiplicity (`ingest.go:1009, 1356`) | `merchant`, `raw_desc`, `±2s`, exact financial | `EvaluateSameStatusDuplicateMerchant` + `sharedCSVPrefixHasSignificantIdentity` | Rejects numeric-only Case 3 & `" - "` bridge | Blocks conflicting `external_id` in batch | N/A | Ingests independently + discrepancy if competing |
| CSV Priority 1 `posted` / `pending` / reimport / `cancelled` (`dedup.go:842–1025`) | `(family_id, account_id, external_id)`, fp, card, merchant | `isVerifiedPostedDuplicate` / `isVerifiedPendingDuplicate` / `isVerifiedPendingReimportOfPosted` | Inherited via `EvaluateSameStatusDuplicateMerchant` / `EvaluateMerchantMatch` | `(family_id, account_id, external_id)` + `evaluateCardMaskCompatibility` | `PromoteBatch` TOCTOU (`service.go:1445`) | `Potential/Pending` (`nil`); `ErrUnresolvedStagedRows` |
| CSV Priority 1 Pending Settle/Cancel (`dedup.go:972, 990`) | `evaluatePendingToPostedIdentity` / `CancelledIdentity` | `EvaluateMerchantMatch` (`Probable+` exact / `Normalized+` bounded) | Enforced via Case 2/3/4 | Same `(family, account, external_id)` | `PromoteBatch` (`service.go:1652, 1704`) | `Potential/Pending` (`nil`); `ErrUnresolvedStagedRows` |
| CSV Priority 2 Fingerprint & Alias (`dedup.go:258, 1170`) | Fingerprints + `initial_*` / `settled_posted` / `manual_alias` | `filterValidFingerprintMatches` + `isHomogeneousMultiplicity` | `EvaluateSameStatusDuplicateMerchant` -> `matchedAmbiguous` | `filterConflictingExternalIDs` | `PromoteBatch` (`service.go:1496`) | `manual_alias` & `matchedAmbiguous` -> `Potential/Pending`; TOCTOU error |
| CSV Priority 3 Pending Settle/Cancel (`dedup.go:1100, 1330`) | `account_id`, amount bounds, card, merchant | `EvaluateMerchantMatch` + `SelectPending*Candidate` | Enforced via Case 2/3/4 | `externalIDsConflict` | `PromoteBatch` (`service.go:1652, 1704`) | Multi-card / ambiguity / multi-candidate -> `Pending` |
| CSV Priority 4 Pass 1 & Pass 2 (`dedup.go:1428–1530`) | `±2s` exact (Pass 1) / `±3d` fuzzy (Pass 2) | Pass 1 `EvaluateSameStatusDuplicateMerchant`; Pass 2 skips `Contradictory` | Enforced via `EvaluateSameStatusDuplicateMerchant` | `externalIDsConflict` | Pass 1 + `PromoteBatch` fp guard | Pass 2 never auto-skips (`Pending` only) |

---

## 4. Files Changed & Regression Tests Added

* Modified production files:
  * [`internal/domain/merchant.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant.go) (`+61 / -0`-net `+42/-19` hunk summary: `merchantNoiseWords`, `merchantCategoryWords`, Case 3 `allSharedNumeric` guard, `tokenSetsEqual`, `hasNonNumericSignificantToken`, `sharedCSVPrefixHasSignificantIdentity`)
  * [`internal/statement/dedup.go`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go) (`isVerifiedPendingDuplicate`, hardened `isVerifiedPostedDuplicate`, `isVerifiedPendingReimportOfPosted`, Priority 1 `pending`/`posted`/`cancelled` enforcement)
  * [`internal/statement/service.go`](/Volumes/work/work/go/family-finance/internal/statement/service.go) (`PromoteBatch` calling the exact same external-ID verification methods with `CardMask` & `multiCardAccount`)
* New regression suites:
  * [`internal/domain/merchant_r5_test.go`](/Volumes/work/work/go/family-finance/internal/domain/merchant_r5_test.go) (`TestADV71R4001_NumericIdentityPolicy`, `TestADV71R4002_RussianGenericVocabulary`)
  * [`internal/transaction/stage71_r5_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/transaction/stage71_r5_remediation_test.go) (`TestStage71R5_ADV71R4001_002_PG16NumericAndRussianBoilerplate`: Online PG16 same-status, pending settlement, pending cancellation, retry idempotency, discrepancy & ledger verification, plus `"Rigla 36.6"` / `"A585"` controls)
  * [`internal/statement/stage71_r5_remediation_test.go`](/Volumes/work/work/go/family-finance/internal/statement/stage71_r5_remediation_test.go) (`TestStage71R5_CSVNumericRussianAndExternalIDPolicy`: CSV `MatchStagedRows`, `UploadAndStage`->`ApproveBatch`->`PromoteBatch` TOCTOU for `"Pharmacy 36.6"` vs `"Pharmacy 36.6 - Card"`, full `ADV-71R4-003` pending/posted/account/card/reversed external-ID matrix, and CSV Priority 3 pending settlement/cancellation blocks)

---

## 5. P3 Disposition

1. **`ADV-71R2-002` (P3 — Intentionally Preserved Bounded Observation):** Priority 2 `remainingCompatibleInBatch` ([`dedup.go`](/Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1231)) remains preserved as documented and verified by `TestStage71R3_ADV71R2002_P3BoundedObservation`.
2. **`ADV-71R4-003` (P3 — Remediated in R5, Subject to Independent Verification):** Pending (and posted/cancelled/re-import) `external_id` matching now enforces `(family_id, account_id, external_id)` scope, financial identity, `evaluateCardMaskCompatibility(..., multiCardAccount)`, and canonical merchant compatibility across both `MatchStagedRows` and `PromoteBatch`. Keeps this documented pending independent audit verification.

---

## 6. Observed Verification Results

Executed directly against PostgreSQL `16.16` (`family_finance_migration_test`, `schema_migrations` `version = 31`, `dirty = f`):

* `gofmt -l .` -> clean (0 files listed, exit `0`, after formatting `internal/statement/stage71_r5_remediation_test.go`)
* `git diff --check` -> clean (exit `0`)
* OpenAPI `YAML.safe_load` (`api.yaml`, `docs/openapi/v1.yaml`) -> `YAML OK` (exit `0`)
* `go vet ./...` -> clean (exit `0`)
* Full non-race suite prior to formatting whitespace in `stage71_r5_remediation_test.go`:
  `go test -count=1 -p 1 ./...` -> **21/21 packages `ok`** (`cmd/api` `13.891s`, `internal/database` `9.828s`, `internal/domain` `0.369s`, `internal/statement` `25.370s`, `internal/transaction` `9.685s`, etc.)
* Full `-race` suite prior to formatting whitespace in `stage71_r5_remediation_test.go`:
  `go test -race -count=1 -p 1 ./...` -> **21/21 packages `ok`** (`cmd/api` `21.542s`, `internal/database` `12.285s`, `internal/domain` `1.424s`, `internal/statement` `38.805s`, `internal/transaction` `14.779s`, etc.)
* Post-`gofmt -w` re-verification of `internal/statement`:
  `go test ./internal/statement/... -count=1 -p 1` -> `ok github.com/khaliullov/family-finance/internal/statement 25.080s`
  `go test ./internal/statement/... -race -count=1 -p 1` -> `ok github.com/khaliullov/family-finance/internal/statement 39.188s`

*(Note: After the independent auditor runs, a clean post-`gofmt` full-repo run should also be reflected in the audit report; no application code was touched after `task-2223`.)*
