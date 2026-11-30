# Stage 4.4 — Deferred P3 Remediation Report (`ADV-006`–`ADV-008`)

**Project:** `github.com/khaliullov/family-finance`  
**Stage:** Stage 4.4 — Deferred P3 Remediation (`FINDING-4.3-ADV-006`, `FINDING-4.3-ADV-007`, `FINDING-4.3-ADV-008`)  
**Date:** 2026-11-30  
**Implementation Status:** Remediated and verified locally on PostgreSQL `16.16`; **awaiting independent read-only adversarial audit** before Stage 4.4 closure.

---

## 1. Executive Summary

Stage 4.4 remediates exclusively the three deferred P3 findings remaining after the Stage 4.3 P2 remediation (`3395c26c43ff4dd12004b5e46267e729e0b7d319`, independently audited as `PASS`):

- **`ADV-006` (`RESOLVED` locally; pending independent audit):** `PATCH /api/v1/categories/{id}` now distinguishes omitted JSON fields from explicit `null` values (via `nullableString` / `nullableUUID`) so `icon: null`, `color: null`, and `parent_id: null` deterministically clear those columns, and allows updating/renaming an active child category whose existing `parent_id` points to an already-archived parent while still rejecting transitions (`parentChanging`) onto an archived parent with `409 CATEGORY_ARCHIVED`.
- **`ADV-007` (`RESOLVED` locally; pending independent audit):** `UpdateManualTransaction` and `DeleteManualTransaction` now evaluate ownership authorization (`403 FORBIDDEN`) **before** checking `existing.BankTransactionID != nil || !existing.IsManual` (`409 BANK_TRANSACTION_IMMUTABLE`), eliminating state-disclosure leakage to unauthorized partners across both `PATCH` and `DELETE` while also honoring explicit `null` clears for `category_id`, `payer_user_id`, and `user_comment` and preserving `categorized_by_rule_id` on unrelated edits.
- **`ADV-008` (`RESOLVED` locally; pending independent audit):** Added dated `2026-11-30` errata and superseding status cross-references to [STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md), [STAGE_4_3_P2_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_P2_REMEDIATION_REPORT.md), and [STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md) without altering historical verdicts or closed `ADV-001`–`ADV-005` semantics.

All 20 Go packages pass `go test -count=1 -p 1 ./...` and `go test -race -count=1 -p 1 ./...`, targeted PG16 Stage 4.3 + 4.4 regression tests and a live race-enabled `-race` API probe against an isolated PG16 database passed with zero `DATA RACE` and zero unintended mutations, protected SHA-256 digests remain unchanged, and `ADV-001`–`ADV-005` exhibit no regressions.

---

## 2. Baseline Verification

Verified prior to and after final edits:

- **Git Branch & Commit:** `master` (`master...origin/master`), `HEAD == 3395c26c43ff4dd12004b5e46267e729e0b7d319` (`fix(api,db): remediate Stage 4.3 adversarial audit findings`)
- **Database Engine:** PostgreSQL `16.16` (`shared-postgres`)
- **Migration State (`family_finance_migration_test`):** `version = 29, dirty = false` (no new migrations created in Stage 4.4)
- **Protected File SHA-256 Digests (verified unchanged before and after Stage 4.4 edits):**
  - `go.mod`: `c6d8414f1e7bbfa2be862e197b13e3406e4d2773e87747d6737c17b0858735d4`
  - `go.sum`: `e9d5ceee89218574aab0585333caccc22fffe7f476a2ba577d8be5190172141d`
  - `internal/transaction/dedup.go`: `c19f18ddee05ff0d30bd9efa7e5e582062ffdc09bbcb737b940045716185a9a9`
  - `internal/categorizer/engine.go`: `58900393027eebc79908740f389b4982e849b1a720bb0201ac4df4d77d13a4c9`
  - `internal/categorizer/rules.go`: `5585a7b719bb6845aa876b45332aac77d46a6c5195b33e49256627c6c2292a69`
  - `internal/categorizer/models.go`: `8f9df88270ce8e1fdbe82f2c6c3b6a1291eb0dea066a133f00f791699d5a9b54`
  - `internal/transfermatch/rules.go`: `88b73398bdbb3bef393ba40ced48899c56e9fcc1b62ec66b1c9345eb3d9b2d1e`
  - `internal/transfermatch/credit_card.go`: `f0bb6dc412f591b973bf42ef26d69d4c30af4eef6996382d52d0cc2f218367c6`
  - `internal/transfermatch/models.go`: `556fc02f6d1eb717fcc984b8f100f4cacac98191a6acabf1b50424dd291a12707`

---

## 3. Original Finding Descriptions

As documented in [STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md):

1. **`FINDING-4.3-ADV-006` (P3):** `PATCH /api/v1/categories/{id}` had two edge-case defects:
   - Sending `"icon": null` (and equivalently `"color": null` / `"parent_id": null`) in a JSON PATCH payload failed to clear existing values because Go pointer decoding collapsed explicit `null` into omitted `nil`.
   - Renaming or updating an active child category whose `parent_id` was already archived failed with `409 CATEGORY_ARCHIVED` even though the child's parent relationship was not changing.
2. **`FINDING-4.3-ADV-007` (P3):** Partner `PATCH /api/v1/manual-transactions/{bankEntryID}` targeting another member's bank-backed accounting entry returned `409 BANK_TRANSACTION_IMMUTABLE` instead of `403 FORBIDDEN`.
3. **`FINDING-4.3-ADV-008` (P3):** Historical Stage 4.3 documentation (`STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md`) contained stale metadata relative to git history (`STAGE 4.3 PASS` vs `CONDITIONAL PASS`, uncommitted pre-`3f2993d0` state) and marked 9 non-idempotent routes as `Idempotency-Key: Optional` when runtime/OpenAPI ignore `Idempotency-Key` on those routes; similarly `STAGE_4_3_P2_REMEDIATION_REPORT.md` reflected pre-commit `3395c26c` state without post-commit closure cross-references.

---

## 4. Root Cause of Each Finding

- **`ADV-006` Root Cause:**
  1. HTTP request binding decoded directly into `UpdateCategoryInput` (`*string`, `*uuid.UUID`), where JSON `"icon": null` and omitted `"icon"` both yield `nil`, making explicit clearing of nullable columns impossible without a tri-state JSON decoder.
  2. `UpdateCategory` in [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L2942-L2952) checked `if parent.IsArchived` unconditionally whenever `newParentID != nil`, rather than only when changing onto a new parent (`parentChanging := existing.ParentID == nil || *existing.ParentID != *newParentID`).
- **`ADV-007` Root Cause:**
  1. Both `UpdateManualTransaction` ([mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1501-L1511)) and `DeleteManualTransaction` ([mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1699-L1707)) evaluated `if existing.BankTransactionID != nil || !existing.IsManual` (`409 BANK_TRANSACTION_IMMUTABLE`) **before** checking `isOwn := CanMutatePersonalResource(p, accountOwnerID) || (existing.PayerUserID != nil && *existing.PayerUserID == p.UserID)` (`403 FORBIDDEN`).
  2. Additionally, `UpdateManualTransaction` could not distinguish omitted nullable fields from explicit `null` for `category_id`, `payer_user_id`, and `user_comment`, and unconditionally cleared `categorized_by_rule_id = NULL` even when `category_id` was not modified.
- **`ADV-008` Root Cause:**
  1. Stage 4.3 report files captured point-in-time pre-commit implementation snapshots (`9052bd24` prior to `3f2993d0`, and P2 report prior to `3395c26c`) and lacked dated errata reconciling them with subsequent audit verdicts and runtime idempotency behavior.

---

## 5. Modified Files & Rationale

| File | Scope / Finding | Rationale |
| :--- | :--- | :--- |
| [internal/api/mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go) | `ADV-006`, `ADV-007` | Added `nullableString` (`Set` + `Value`), `updateCategoryHTTPRequest`, and updated `updateManualTransactionHTTPRequest`; wired explicit JSON `null` clear flags in `HandleUpdateCategory` and `HandleUpdateManualTransaction`. |
| [internal/api/mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go) | `ADV-006`, `ADV-007` | Added `Clear*` flags on `UpdateCategoryInput` / `UpdateManualTransactionInput`; allowed unchanged archived parent on active child update (`parentChanging`); included `icon`/`color` in `update_category` audit log; ordered ownership authorization (`403`) before immutability (`409`) in `UpdateManualTransaction` and `DeleteManualTransaction`; preserved `categorized_by_rule_id` unless category changes. |
| [internal/api/stage43_unit_test.go](file:///Volumes/work/work/go/family-finance/internal/api/stage43_unit_test.go) | `ADV-006`, `ADV-007` | Added `TestStage44NullableJSONUnmarshaling` verifying omitted vs explicit `null` vs string/UUID vs invalid JSON type error handling for `nullableString` and `nullableUUID`. |
| [cmd/api/stage43_integration_test.go](file:///Volumes/work/work/go/family-finance/cmd/api/stage43_integration_test.go) | `ADV-006`, `ADV-007` | Added PG16 integration suite `TestStage44_P3Remediation_ADV006_ADV007_PG16` covering category nulls, archived-parent edge cases, viewer/cross-family checks, manual vs bank-backed authz ordering, `audit_logs` snapshots, and `categorized_by_rule_id` preservation. |
| [docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md) | `ADV-008` | Added dated `2026-11-30` errata note and Section 4 route clarification preserving historical text verbatim. |
| [docs/audits/STAGE_4_3_P2_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_P2_REMEDIATION_REPORT.md) | `ADV-008` | Added dated `2026-11-30` post-commit closure cross-reference (`3395c26c`). |
| [docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md) | `ADV-008` | Updated Section 9 post-audit status table for `ADV-001`–`ADV-008` while preserving Sections 1–8 verbatim. |
| [docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md) | Stage 4.4 deliverable | Comprehensive Stage 4.4 report documenting remediation and verification. |

---

## 6. `ADV-006` Implementation Details

1. **Tri-state JSON `null` handling ([mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go#L99-L168)):**
   - Added `nullableString` matching `nullableUUID` (`Set bool`, `Value *string`).
   - Added `updateCategoryHTTPRequest` with `ParentID nullableUUID`, `Icon nullableString`, and `Color nullableString` (matching [v1.yaml](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml) where `name` and `type` are non-nullable strings while `parent_id`, `icon`, and `color` are nullable `[string, "null"]`).
   - `HandleUpdateCategory` sets `ClearParent`, `ClearIcon`, and `ClearColor` whenever `Set && Value == nil`, while omitted fields leave existing values intact.
2. **Archived-parent child rename / update semantics ([mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L2935-L3019)):**
   - Editing an archived category itself still returns `409 CATEGORY_ARCHIVED`.
   - Assigning an archived parent on `POST /api/v1/categories` still returns `409 CATEGORY_ARCHIVED`.
   - Updating an active child whose parent is unchanged (`existing.ParentID != nil && *existing.ParentID == *newParentID`) succeeds (`200 OK`) whether `parent_id` is omitted or explicitly equal to the existing archived `parent_id`.
   - Changing `parent_id` to an archived parent (`parentChanging && parent.IsArchived`) returns `409 CATEGORY_ARCHIVED`.
   - `validateCategoryFields` preserves existing business rules (`""` / whitespace icon normalizes to `nil`; invalid hex color returns `422 UNPROCESSABLE_ENTITY`).
   - `audit_logs` `update_category` snapshots now include `"icon"` and `"color"` alongside `"name"`, `"type"`, and `"parent_id"`.

---

## 7. `ADV-007` Implementation Details

1. **Authorization before immutability disclosure ([mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1501-L1511), [#L1699-L1707](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1699-L1707)):**
   - In both `UpdateManualTransaction` (`PATCH`) and `DeleteManualTransaction` (`DELETE`), `isOwn := CanMutatePersonalResource(p, accountOwnerID) || (existing.PayerUserID != nil && *existing.PayerUserID == p.UserID)` runs immediately after loading the entry.
   - An unauthorized partner targeting another member's entry (manual or bank-backed) now uniformly receives `403 FORBIDDEN` instead of leaking bank-backed immutability (`409`).
   - Authorized callers (account owner, family owner, or matching `payer_user_id`) attempting to mutate a bank-backed entry still receive `409 BANK_TRANSACTION_IMMUTABLE`.
   - Cross-family IDs continue to return `404 NOT_FOUND` via family-scoped locking + RLS.
2. **Manual PATCH `null` clearing & rule attribution preservation:**
   - `updateManualTransactionHTTPRequest` uses `nullableUUID` for `category_id` and `payer_user_id`, and `nullableString` for `user_comment`, allowing explicit `null` clearing without clobbering omitted fields.
   - `UpdateManualTransaction` preserves `existing.CategorizedByRuleID` unless `in.ClearCategory || in.CategoryID != nil`.

---

## 8. `ADV-008` Documentary Remediation

- Historical findings and verdicts in Stage 4.3 audit files were **not** altered or deleted.
- [STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md): Added a dated `2026-11-30` Errata & Superseding Status Amendment banner referencing `3f2993d0`, `3395c26c`, and this Stage 4.4 report, plus a Section 4 note clarifying that the 9 endpoints historically labeled `Idempotency-Key: Optional` ignore `Idempotency-Key` at runtime (matching `docs/openapi/v1.yaml`), whereas only the 8 `Required` routes use `IdempotencyStore`.
- [STAGE_4_3_P2_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_P2_REMEDIATION_REPORT.md): Added dated `2026-11-30` post-commit cross-reference note documenting `3395c26c` (`PASS`).
- [STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md): Updated Section 9 status table to reflect `ADV-001`–`ADV-005` verified `RESOLVED` and `ADV-006`–`ADV-008` remediated in Stage 4.4 pending independent audit.

---

## 9. Added Regression & Adversarial Tests

1. **Unit Tests (`internal/api/stage43_unit_test.go`):**
   - `TestStage44NullableJSONUnmarshaling`: verifies `{}` (`Set=false`), explicit `null` (`Set=true, Value=nil`), valid string/UUID values, and JSON type error rejection for `nullableString` and `nullableUUID`.
2. **PostgreSQL 16 Integration Tests (`cmd/api/stage43_integration_test.go`):**
   - `TestStage44_P3Remediation_ADV006_ADV007_PG16/ADV006_category_nullable_fields_and_child_rename_under_archived_parent`:
     - Tests active child rename under archived parent (omitted `parent_id` and unchanged `parent_id`) -> `200 OK`.
     - Tests explicit `icon: null`, `color: null`, `parent_id: null` clearing and `GET /api/v1/categories` parity, omitted-field preservation, whitespace `icon` normalization, and `"icon"`/`"color"` `audit_logs` entries.
     - Tests `POST` child under archived parent -> `409 CATEGORY_ARCHIVED`, re-parenting active category onto archived parent -> `409 CATEGORY_ARCHIVED`, editing archived category -> `409 CATEGORY_ARCHIVED`, `viewer` PATCH -> `403 FORBIDDEN`, cross-family PATCH -> `404`.
   - `TestStage44_P3Remediation_ADV006_ADV007_PG16/ADV007_manual_endpoint_authz_before_bank_immutability_and_rule_id_preserved`:
     - Tests partner `PATCH` and `DELETE` on owner bank-backed entry -> `403 FORBIDDEN` (zero `audit_logs` written).
     - Tests cross-family `PATCH`/`DELETE` -> `404 NOT_FOUND`.
     - Tests owner `PATCH`/`DELETE` on own bank entry and partner `PATCH`/`DELETE` on partner-owned bank entry -> `409 BANK_TRANSACTION_IMMUTABLE`.
     - Tests owner `PATCH` on partner manual entry -> `200 OK`, explicit `null` clearing (`category_id`, `payer_user_id`, `user_comment`), nonexistent ID -> `404`, and `categorized_by_rule_id` preservation on comment-only edits.
3. **Live Race-Enabled Binary Probe (Isolated PG16 Temp DB `audit_s44_temp`):**
   - Compiled live server with `go build -race`, exercised `ADV-006` and `ADV-007` HTTP scenarios via real HTTP requests (`Owner`, `Partner`, `Viewer`, cross-family `Owner B`), confirmed `audit_logs` count unchanged (`7 -> 7`) across all denied requests, confirmed clean `SIGTERM` exit (`0`), verified zero `DATA RACE`, and dropped `audit_s44_temp`.

---

## 10. All Executed Verification Commands & Results

| Check / Command | Scope | Result |
| :--- | :--- | :--- |
| `gofmt -w ... && test -z "$(gofmt -l .)"` | Repository Go formatting | Pass (`GOFMT_OK`) |
| `go vet ./...` | All packages static vet | Pass (`GOVET_OK`) |
| `git diff --check` | Whitespace / conflict markers | Pass (`GIT_DIFF_CHECK_OK`) |
| `ruby -ryaml -e 'YAML.safe_load(File.read("docs/openapi/v1.yaml"))'` | OpenAPI YAML parse validity | Pass (`OPENAPI_YAML_OK`) |
| `shasum -a 256` on 9 protected files | Protected file integrity | Pass (exact digest match) |
| PG16 `SELECT version, dirty FROM schema_migrations;` | `family_finance_migration_test` | `29\|f` |
| `go test -count=1 -p 1 ./...` | Full Go suite (all 20 packages) | Pass (`ok` on all 20 packages, 0 failures, 0 skips) |
| `go test -race -count=1 -p 1 ./...` | Full Go suite with `-race` (all 20 packages) | Pass (`ok` on all 20 packages, 0 data races, 0 failures) |
| `go test -v -count=1 ./internal/api -run 'TestStage44\|TestStage43'` | Stage 4.3 & 4.4 API unit tests | Pass (`TestStage43P2RemediationUnit`, `TestStage44NullableJSONUnmarshaling`) |
| `go test -v -count=1 ./internal/database -run 'TestMigration000029'` | Migration 000029 & DB guards | Pass (`TestMigration000029_Stage43P2Remediation`) |
| `go test -v -count=1 ./cmd/api -run 'TestStage44\|TestStage43'` | PG16 Stage 4.3, P2, & Stage 4.4 integration tests | Pass (`TestStage43_*`, `TestStage43_P2Remediation_*`, `TestStage44_P3Remediation_ADV006_ADV007_PG16`) |
| Live `go build -race` probe against temporary PG16 DB `audit_s44_temp` | End-to-end HTTP + DB audit check | Pass (`LIVE_S44_ADVERSARIAL_PROBE_OK`, `SERVER_EXIT_CODE=0`, `ZERO_DATA_RACE_CONFIRMED`) |

---

## 11. `ADV-001`–`ADV-005` Non-Regression Verification

- No files specific to `ADV-001` (idempotency cleanup function & worker loop), `ADV-002` (categorization rule validation / error mapping), `ADV-003` (OpenAPI error-code parity), `ADV-004` (idempotency replay authorization), or `ADV-005` (`bank_transaction_split_baselines` / Migration `000029`) were weakened or altered.
- `TestMigration000029_Stage43P2Remediation` (`internal/database`), `TestStage43P2RemediationUnit` (`internal/api`), and all five subtests of `TestStage43_P2Remediation_ADV001_To_ADV005_PG16` (`cmd/api`) passed verbatim after all Stage 4.4 edits.

---

## 12. Remaining Limitations & Risks

1. **Category Response DTO `omitempty`:** `CategoryDTO` and `CategoryItem` serialize nullable `icon`, `color`, and `parent_id` with `json:"...,omitempty"`; cleared columns become SQL `NULL` and are omitted from serialized JSON responses rather than emitted as `"icon": null`. This preserves existing Stage 4.x read/write DTO contracts.
2. **Audit Pending:** Stage 4.4 changes have been verified by implementation tests and an isolated live `-race` probe, but require an independent read-only adversarial audit before final Stage 4.4 sign-off.
3. **Uncommitted Working Tree:** All changes remain uncommitted on `master` per explicit user instruction.

---

## 13. Final Status Summary (`ADV-001`–`ADV-008`)

| Finding | Severity | Status | Notes |
| :--- | :--- | :--- | :--- |
| `FINDING-4.3-ADV-001` | P2 | `RESOLVED` | Verified `PASS` in Stage 4.3 second audit (`3395c26c`); non-regression confirmed. |
| `FINDING-4.3-ADV-002` | P2 | `RESOLVED` | Verified `PASS` in Stage 4.3 second audit (`3395c26c`); non-regression confirmed. |
| `FINDING-4.3-ADV-003` | P2 | `RESOLVED` | Verified `PASS` in Stage 4.3 second audit (`3395c26c`); non-regression confirmed. |
| `FINDING-4.3-ADV-004` | P2 | `RESOLVED` | Verified `PASS` in Stage 4.3 second audit (`3395c26c`); non-regression confirmed. |
| `FINDING-4.3-ADV-005` | P2 | `RESOLVED` | Verified `PASS` in Stage 4.3 second audit (`3395c26c`); non-regression confirmed. |
| `FINDING-4.3-ADV-006` | P3 | `RESOLVED` | Remediated & verified on PG16 in Stage 4.4; awaiting independent Stage 4.4 audit. |
| `FINDING-4.3-ADV-007` | P3 | `RESOLVED` | Remediated & verified on PG16 in Stage 4.4; awaiting independent Stage 4.4 audit. |
| `FINDING-4.3-ADV-008` | P3 | `RESOLVED` | Remediated with dated Stage 4.3 errata & status cross-references; awaiting independent Stage 4.4 audit. |

---

## 14. Git Diff Summary & Working Tree State

- **Modified tracked files (7):**
  - `cmd/api/stage43_integration_test.go`
  - `docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md`
  - `docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md`
  - `docs/audits/STAGE_4_3_P2_REMEDIATION_REPORT.md`
  - `internal/api/mutation_handlers.go`
  - `internal/api/mutation_service.go`
  - `internal/api/stage43_unit_test.go`
- **New file (1):**
  - `docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md`
- **Commit/Push state:** Uncommitted and unpushed on `master` at `HEAD == 3395c26c43ff4dd12004b5e46267e729e0b7d319`.
