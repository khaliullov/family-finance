# Stage 4.4 — Independent Read-Only Adversarial Audit of P3 Remediation

- **Project:** `github.com/khaliullov/family-finance`
- **Audit Target:** Stage 4.4 Deferred P3 Remediation (`FINDING-4.3-ADV-006`, `FINDING-4.3-ADV-007`, `FINDING-4.3-ADV-008`)
- **Audit Date:** 2026-11-30
- **Audited Commit Range:** `3395c26c43ff4dd12004b5e46267e729e0b7d319..bcfdd14da0d8d8fb2bffb1b9b32ab0887fbf2e0a` (`HEAD` == `origin/master`)
- **Engine:** PostgreSQL `16.16` (`aarch64-unknown-linux-musl`), Go toolchain & `-race` detector

---

## 1. Executive Summary & Overall Verdict

- **Independent Audit Verdict:** **`PASS WITH OBSERVATIONS`**
- **Scope Verdict Summary:**
  - `FINDING-4.3-ADV-006`: **`RESOLVED`**
  - `FINDING-4.3-ADV-007`: **`RESOLVED`**
  - `FINDING-4.3-ADV-008`: **`RESOLVED`**
  - `ADV-001`–`ADV-005` Regression Check: **Zero regressions** (all P2 fixes verified intact and passing)
- **New Findings:** `0` P0, `0` P1, `0` P2, **`1` P3** (`FINDING-4.4-AUD-001` — committed `STAGE_4_4_P3_REMEDIATION_REPORT.md` still records pre-commit `HEAD` `3395c26c...` and `"Uncommitted and unpushed"`, whereas the remediation was actually committed & pushed at `bcfdd14da0d8d8fb2bffb1b9b32ab0887fbf2e0a`), plus **`4` non-blocking `INFO` observations**.
- **Independent Reproduction Basis:** All claims were verified directly from Git history (`3395c26..HEAD`), static analysis (`gofmt`, `go vet`, `YAML.safe_load`), PostgreSQL 16.16 catalog/RLS inspection, full unit + PG16 integration suites (with and without `-race`), and an independent live `-race` HTTP binary adversarial probe against an isolated temporary PG16 database (`audit_s44_ind_temp`, cleanly dropped after execution).

---

## 2. Exact Git Baseline & Working-Tree State

Verified before any test/probe run:

- **`git status -sb`:** `## master...origin/master` (clean working tree; zero modified, staged, or untracked files prior to creating this audit report)
- **`git rev-parse HEAD`:** `bcfdd14da0d8d8fb2bffb1b9b32ab0887fbf2e0a`
- **`git diff --stat` (working tree vs `HEAD`):** empty
- **`git diff --name-status` (working tree vs `HEAD`):** empty
- **`git log -5 --oneline`:**
  - `bcfdd14` (`HEAD -> master, origin/master, origin/HEAD`) `fix(api): remediate Stage 4.4 deferred P3 audit findings` (`Mon Nov 30 17:30:38 2026 +0300`)
  - `3395c26` `fix(api,db): remediate Stage 4.3 adversarial audit findings`
  - `24e78aa` `docs(audit): record Stage 4.3 independent adversarial audit report`
  - `3f2993d` `feat(api,db): add Stage 4.3 financial mutations, persistent idempotency, and category archival`
  - `9052bd2` `feat(api,analytics): add read-only transactions and analytics API`
- **Baseline Discrepancy vs Implementation Report:** [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md#L26-L200) states `HEAD == 3395c26c43ff4dd12004b5e46267e729e0b7d319` and `"Uncommitted and unpushed on master"`, whereas Stage 4.4 has already been committed and pushed as `bcfdd14da0d8d8fb2bffb1b9b32ab0887fbf2e0a`. Recorded as `FINDING-4.4-AUD-001` (`P3`).
- **PostgreSQL 16.16 (`family_finance_migration_test`):** `PostgreSQL 16.16 on aarch64-unknown-linux-musl`, `schema_migrations` at `version = 29, dirty = false`.

---

## 3. Complete Changed-File Inventory (`3395c26..bcfdd14`)

Verified via `git show --stat 3395c26..HEAD` (`8 files changed, 824 insertions(+), 58 deletions(-)`):

| Change | File | Purpose |
| :--- | :--- | :--- |
| `M` | [internal/api/mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go) | Added `nullableString`, `updateCategoryHTTPRequest`, updated `updateManualTransactionHTTPRequest`, wired tri-state JSON `null` clear flags (`+66/-14`). |
| `M` | [internal/api/mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go) | Added `Clear*` flags, `parentChanging` guard on active child updates under archived parent, `icon`/`color` in `update_category` audit JSON, `isOwn` (`403`) before immutability (`409`) in `UpdateManualTransaction`/`DeleteManualTransaction`, and `categorized_by_rule_id` preservation (`+51/-35`). |
| `M` | [internal/api/stage43_unit_test.go](file:///Volumes/work/work/go/family-finance/internal/api/stage43_unit_test.go) | Added `TestStage44NullableJSONUnmarshaling` (`+50`). |
| `M` | [cmd/api/stage43_integration_test.go](file:///Volumes/work/work/go/family-finance/cmd/api/stage43_integration_test.go) | Added PG16 integration suite `TestStage44_P3Remediation_ADV006_ADV007_PG16` (`+438`). |
| `M` | [docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md) | Added dated `2026-11-30` errata callout and Section 4 `Idempotency-Key` note (`+5/-1`). |
| `M` | [docs/audits/STAGE_4_3_P2_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_P2_REMEDIATION_REPORT.md) | Added dated `2026-11-30` post-commit closure cross-reference note (`+4`). |
| `M` | [docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md) | Updated Section 9 status table for `ADV-001`–`ADV-008` (`+10/-8`). |
| `A` | [docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md) | Stage 4.4 P3 remediation report (`+200`). |

No changes were made outside these 8 files (`idempotency.go`, `errors.go`, `openapi_test.go`, `docs/openapi/v1.yaml`, `internal/database/*`, `internal/categorizer/*`, `internal/transfermatch/*`, and migrations `000001`–`000029` are all untouched).

---

## 4. Audit Methodology & Limitations

- **Read-Only Discipline:** No source code, test, migration, OpenAPI, configuration, or historical doc file was modified. Temporary binary `/tmp/api_s44_ind_probe` and temporary cloned database `audit_s44_ind_temp` were used in isolation and removed cleanly on exit. Only this audit report file was created.
- **Verification Layers:** Full diff inspection (`3395c26..HEAD`), control/data-flow code inspection (`mutation_handlers.go`, `mutation_service.go`, `authz.go`, `category_reader.go`, `internal/auth/middleware.go`, `docs/openapi/v1.yaml`), PostgreSQL catalog/RLS policy inspection, full test suite execution (standard and `-race`), and live HTTP adversarial probing.
- **Limitations:** Non-nullable PATCH fields receiving explicit JSON `null` (`{"name": null}`, `{"amount_minor": null}`) silently ignore the field (`200 OK` no-op preserving DB state) per Go pointer unmarshaling conventions shared with sibling endpoints (`PATCH /api/v1/rules/{id}`). Concurrent race testing exercised 2-goroutine barrier races on a single PG16 instance rather than distributed multi-node API pods.

---

## 5. `ADV-006` Detailed Findings & Evidence — **Verdict: `RESOLVED`**

### 5.1 Nullable PATCH Semantics Verification (`nullableString` / `nullableUUID`)
Traced end-to-end from `DecodeStrictJSON` -> `updateCategoryHTTPRequest` / `updateManualTransactionHTTPRequest` -> `UpdateCategoryInput` / `UpdateManualTransactionInput` -> SQL `UPDATE`:
1. **Omitted fields preserve DB state:** Unset fields keep `Set = false` (`*` pointers remain `nil`), preserving existing DB columns across partial PATCH calls.
2. **Explicit JSON `null` clears nullable fields:** Verified in SQL (`icon IS NULL`, `color IS NULL`, `parent_id IS NULL` on `public.categories`; `category_id IS NULL`, `payer_user_id IS NULL`, `user_comment IS NULL` on `public.accounting_entries`) and `GET /api/v1/categories` (`CategoryDTO`/`CategoryItem` omit `nil` via `omitempty` consistently with existing Stage 4.x DTOs).
3. **Valid non-null replacement & determinism:** Repeated `{"icon": null, "color": null}` and subsequent valid updates execute deterministically with no zero-value overwrites.
4. **Empty string `""` vs JSON `null`:** `nullableString.UnmarshalJSON` sets `Set=true, Value=&""` (`Clear*=false`, distinct from `null`); `nullableUUID.UnmarshalJSON` rejects `""` with `400` (`INVALID_UUID` / bad UUID parse), never clearing UUID columns. For `icon`/`color`/`user_comment`, existing service validators (`validateCategoryFields` and `normalizeOptionalComment`) intentionally trim whitespace-only strings to `NULL`.
5. **Malformed types & unknown fields:** `{"icon": 123}` -> `400`, `{"bad_field": "x"}` -> `400 UNKNOWN_FIELD` (`DecodeStrictJSON`).
6. **Non-nullable fields:** `{"name": null, "type": null}` and `{"amount_minor": null, "classification": null, "beneficiary_type": null, "entry_time": null}` do **not** clear DB values (preserved via `nil` Go pointers; noted as `INFO-2`).
7. **Clear flag conflict rejection:** `{"parent_id": "<uuid>", "clear_parent": true}` -> rejected with `400 VALIDATION_FAILED` (`mutation_service.go:2885-2887`); `{"category_id": "<uuid>", "clear_category": true}` -> rejected with `400 VALIDATION_FAILED` (`mutation_service.go:1447-1449`). Note a harmless redundant conditional in `HandleUpdateManualTransaction` (`mutation_handlers.go:505-508`, noted as `INFO-1`).
8. **Cross-endpoint impact:** `nullableString` is used only by `updateCategoryHTTPRequest` and `updateManualTransactionHTTPRequest`. `nullableUUID` addition to `payer_user_id`/`category_id`/`parent_id` does not alter `setEntryCategoryRequest` (`POST`/`PATCH` semantics preserved).

### 5.2 Archived-Parent & Category Hierarchy Verification
Verified in code ([mutation_service.go:2935-2973](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L2935-L2973)) and live PG16 HTTP probe:
- `parentChanging := existing.ParentID == nil || *existing.ParentID != *newParentID` is evaluated only when `newParentID != nil` (nil-safe).
- Active child under archived parent: rename (`200`), icon/color update (`200`), unchanged `parent_id` supplied (`200`), move to another active parent (`200`), clear `parent_id: null` (`200`).
- Rejected transitions (`409 CATEGORY_ARCHIVED`): moving active child to *another* archived parent, assigning an archived parent to a root/active category, creating a new child under an archived parent (`POST`), updating an archived category/child directly.
- Deleted/nonexistent parent or cross-family parent -> `404 NOT_FOUND` (enforced by family-locked category map + PostgreSQL `FORCE RLS`).
- Concurrent parent archival + active child rename -> both commit `200 OK` safely serialized under canonical `lockAccountsCanonical(..., nil)` -> `lockAllFamilyCategoriesTx` (`ORDER BY id ASC FOR UPDATE`), preserving valid tree invariants.

### 5.3 Category Audit Logging
- `update_category` in `public.audit_logs` records `"name"`, `"type"`, `"parent_id"`, `"icon"`, `"color"` in both `old_values` and `new_values`, explicitly preserving JSON `null` (`"parent_id": null`, `"icon": null`, `"color": null`) while failed requests create `0` audit rows.

---

## 6. `ADV-007` Detailed Findings & Evidence — **Verdict: `RESOLVED`**

### 6.1 Execution Order & Authorization Trace
Independently traced `HandleUpdateManualTransaction` / `UpdateManualTransaction` ([mutation_service.go:1429-1643](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1429-L1643)) and `HandleDeleteManualTransaction` / `DeleteManualTransaction` ([mutation_service.go:1647-1745](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1647-L1745)):
1. `AuthMiddleware` queries live `public.family_members` from PostgreSQL (never trusting JWT `role` claims) and enforces membership.
2. `writeGuard` (`RequireRolesMiddleware(RoleOwner, RolePartner)`) rejects `viewer` with `403`.
3. Service joins `accounting_entries` + `accounts` filtered by `family_id` (`404 NOT_FOUND` on nonexistent or foreign-family IDs), locks `account FOR UPDATE`, validates optional request `category_id` (`verifyActiveCategoryTx` on family-shared categories — see `INFO-3`), and locks `accounting_entries FOR UPDATE`.
4. **Ownership check runs BEFORE immutability check:** `isOwn := CanMutatePersonalResource(p, accountOwnerID) || (existing.PayerUserID != nil && *existing.PayerUserID == p.UserID)` -> `403 FORBIDDEN`.
5. **Bank-backed immutability check runs AFTER ownership:** `if existing.BankTransactionID != nil || !existing.IsManual` -> `409 BANK_TRANSACTION_IMMUTABLE`.

### 6.2 Required Adversarial Matrix & Live Probe Outcomes (`PATCH` and `DELETE`)

| Actor | Target Resource | `PATCH` Observed | `DELETE` Observed | Property Verified |
| :--- | :--- | :---: | :---: | :--- |
| `Partner` | Own mutable manual tx | `200 OK` | `204 No Content` | Permitted within ownership boundary |
| `Partner` | Own immutable bank tx | `409 BANK_TRANSACTION_IMMUTABLE` | `409 BANK_TRANSACTION_IMMUTABLE` | Authorized actor hits bank immutability |
| `Partner` | Owner's mutable manual tx | `403 FORBIDDEN` | `403 FORBIDDEN` | Cross-member mutation blocked |
| `Partner` | Owner's immutable bank tx | **`403 FORBIDDEN`** | **`403 FORBIDDEN`** | **Zero immutability disclosure (`409` suppressed)** |
| `Partner` | Nonexistent UUID | `404 NOT_FOUND` | `404 NOT_FOUND` | Non-disclosing missing resource response |
| Stale JWT (`owner -> partner`/`viewer`) | Owner's immutable bank tx | **`403 FORBIDDEN`** | **`403 FORBIDDEN`** | Live DB role overrides stale JWT `owner` claim |
| `Owner` | Own/partner mutable manual tx | `200 OK` | `204 No Content` | Owner role semantics preserved |
| `Owner` | Immutable bank tx | `409 BANK_TRANSACTION_IMMUTABLE` | `409 BANK_TRANSACTION_IMMUTABLE` | Immutability guard preserved |
| `Owner` | Nonexistent UUID | `404 NOT_FOUND` | `404 NOT_FOUND` | Standard missing response |
| Cross-family caller | Foreign mutable or immutable tx | `404 NOT_FOUND` | `404 NOT_FOUND` | Tenant isolation under RLS + `family_id` filter |

### 6.3 Financial, Audit & Rule Attribution Invariants
- Across all denied attempts in the live matrix, PostgreSQL `accounting_entries` (`6|-4600`), `bank_transactions` (`2|-2000`), and `audit_logs` (`26` rows) remained completely unchanged.
- Metadata-only `PATCH` (`{"user_comment": "EditedComment"}`) preserved `categorized_by_rule_id` (`<ruleID>`) and `category_source = 'rule'`; replacing `category_id` updated `category_source = 'manual'` and cleared `categorized_by_rule_id = NULL`; clearing `category_id: null` set `category_source = 'none'` and `category_id = NULL`, `categorized_by_rule_id = NULL`.

---

## 7. `ADV-008` Detailed Findings & Evidence — **Verdict: `RESOLVED`**

Verified all 10 criteria against `git log --stat`, `git cat-file -t`, and the four audit documents:
1. Original Stage 4.3 verdicts (`STAGE 4.3 PASS` in [STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md) and `CONDITIONAL PASS` in [STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md)) and all original findings remain intact without silent rewriting.
2. Dated `2026-11-30` `[!NOTE]` errata callouts accurately explain pre-commit snapshot state (`9052bd24`), commit `3f2993d0`, independent audit `24e78aa6`, P2 closure commit `3395c26c` (`PASS`), and the 9 routes whose `Idempotency-Key` header is ignored (`Not supported (ignored)`) at runtime.
3. All referenced commit hashes (`9052bd24853d9320ebb46fcbe00a661783d74f1f`, `3f2993d0ad18e33c186de22796274c7f0b93d57a`, `24e78aa61cd864611da080a1282225b4cae59af7`, `3395c26c43ff4dd12004b5e46267e729e0b7d319`) resolve cleanly to valid `commit` objects.
4. P2 acceptance (`PASS` on `ADV-001`–`ADV-005`) is clearly separated from deferred Stage 4.4 P3 work (`ADV-006`–`ADV-008`), and [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md) explicitly marks Stage 4.4 as pending independent audit rather than pre-claiming acceptance.
5. **Exception noted separately as `FINDING-4.4-AUD-001` (P3):** [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md) itself was committed/pushed in `bcfdd14da0d8d8fb2bffb1b9b32ab0887fbf2e0a` while still stating `HEAD == 3395c26c...` and `"Uncommitted and unpushed"`.

---

## 8. `ADV-001`–`ADV-005` Regression Check

- Complete diff inspection (`git diff 3395c26..HEAD`) confirms zero edits to `idempotency.go`, `IdempotencyCleanupScheduler`, `queue_sec.purge_expired_idempotency_keys`, `bank_transaction_split_baselines`, `RemoveTransactionSplitsTx` / `ReplaceTransactionSplitsTx`, rule bounds (`1..10000`, `255` runes, `SQLSTATE 22001`), `AllProblemCodes()` / `v1.yaml` parity, `pool.go` startup security validators, or any protected files.
- Verbose PG16 test suites `TestOpenAPIV1ContractValidation`, `TestOpenAPIV1ProblemCodesMatchCodebase`, `TestStage43P2RemediationUnit`, `TestMigration000028_Stage43IdempotencyAndCategoryArchive`, `TestMigration000029_Stage43P2Remediation`, `TestStage43_FinancialMutations_Idempotency_CategoryArchive_Concurrency_Reconciliation`, and all 5 subtests of `TestStage43_P2Remediation_ADV001_To_ADV005_PG16` passed cleanly after commit `bcfdd14da`.

---

## 9. PostgreSQL / RLS & Live HTTP Probe Results

- **PG16 Catalog & RLS Verification (`family_finance_migration_test`):**
  - `public.categories`: `FORCE RLS` enabled; `rls_categories_all` (`family_app, family_worker`, `family_id = get_current_family_id()`); `uq_categories_name` (`NULLS NOT DISTINCT`), `chk_categories_not_self_parent`, `chk_categories_archived_consistency`, `trg_immutability_categories`.
  - `public.accounting_entries`: `FORCE RLS` enabled; `rls_accounting_entries_all` (`family_app, family_worker`).
  - `public.audit_logs`: `FORCE RLS` enabled; append-only `trg_audit_logs_append_only` (`BEFORE DELETE OR UPDATE`).
- **Live `-race` Probe (`audit_s44_ind_temp` on PG16.16, port `18449`):**
  - Executed `go build -race -o /tmp/api_s44_ind_probe ./cmd/api` and verified readiness, all `ADV-006` nullable/archived-parent/concurrency/audit checks, all `ADV-007` matrix cells (`PATCH` + `DELETE` across `Partner`, `Owner`, stale-JWT `Owner -> Partner -> Viewer`, `Cross-family`), zero unintended DB/audit changes (`audit=26`, `entries=6|-4600`, `bank=2|-2000`), clean `SIGTERM` exit (`SERVER_EXIT_CODE=0`), and `ZERO_DATA_RACE_CONFIRMED`. Temporary DB and artifacts were dropped afterward.

---

## 10. Verification Commands & Exact Outcomes

| Command / Check | Outcome |
| :--- | :--- |
| `gofmt -l .` | Empty output (exit `0`) |
| `go vet ./...` | Passed (`GO_VET_OK`, exit `0`) |
| `git diff --check` (working tree) | Clean (`WT_GIT_DIFF_CHECK_OK`, exit `0`) |
| `git diff --check 3395c26..HEAD` | Reported 3 markdown two-space hard line breaks in `docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md` lines `3..5` (zero whitespace issues in Go/SQL/YAML files) |
| `ruby -ryaml -e 'YAML.safe_load(File.read("docs/openapi/v1.yaml"))'` | Passed (`OPENAPI_YAML_OK`, exit `0`) |
| `go test -count=1 -p 1 ./...` | All 20 packages `ok` (`cmd/api` `8.531s`, `internal/database` `8.250s`, `internal/api` `1.074s`, etc.; 0 failures, 0 skips) |
| `go test -race -count=1 -p 1 ./...` | All 20 packages `ok` (`cmd/api` `18.371s`, `internal/database` `10.921s`, `internal/api` `3.595s`, etc.; 0 data races, 0 failures) |
| Targeted verbose tests (`TestStage44`, `TestStage43`, `TestOpenAPI`, `TestMigration000028`/`29`) | Passed (`0` failures, `0` skips) |
| Isolated live `-race` HTTP adversarial probe (`audit_s44_ind_temp`) | Passed (`INDEPENDENT_S44_ADVERSARIAL_PROBE_PASSED`, `SERVER_EXIT_CODE=0`, `ZERO_DATA_RACE_CONFIRMED`) |

---

## 11. New Findings & Observations

### `FINDING-4.4-AUD-001` — P3 (Documentation Metadata Discrepancy): `STAGE_4_4_P3_REMEDIATION_REPORT.md` States Pre-Commit/Unpushed State Inside Committed `bcfdd14da`
- **Location:** [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md#L26-L200) (lines `26`, `169`, `200`).
- **Reproduction:** Run `git rev-parse HEAD`, `git status -sb`, and compare against Sections 2, 12, and 14 of `STAGE_4_4_P3_REMEDIATION_REPORT.md`. Actual `HEAD` is `bcfdd14da0d8d8fb2bffb1b9b32ab0887fbf2e0a` pushed to `origin/master` (clean tree), whereas the committed report still states `HEAD == 3395c26c43ff4dd12004b5e46267e729e0b7d319` and `"Uncommitted and unpushed"`.
- **Impact:** Audit-trail documentation inaccuracy only; zero runtime, security, API, or database impact.

### Informational Observations (`INFO`)
- **`INFO-1` (Dead Conditional):** [mutation_handlers.go:505-508](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go#L505-L508) (`if req.CategoryID.Set && req.CategoryID.Value != nil && req.ClearCategory`) assigns the same values already set on lines `496-497`; `UpdateManualTransaction` lines `1447-1449` still properly reject contradictory inputs with `400 VALIDATION_FAILED`.
- **`INFO-2` (Non-Nullable `null` Pointer Behavior):** Sending JSON `null` to non-nullable OpenAPI PATCH fields (`name`, `type`, `amount_minor`, `classification`, `beneficiary_type`, `entry_time`) preserves existing DB values (`200 OK` no-op via `*T` unmarshaling) rather than clearing them or returning `400`, matching sibling handler `PATCH /api/v1/rules/{id}`.
- **`INFO-3` (Transaction Check Ordering):** Inside `UpdateManualTransaction` ([mutation_service.go:1475-1506](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1475-L1506)), `verifyActiveCategoryTx` validates the caller-supplied `in.CategoryID` before `isOwn` (`403`). Categories are shared across family members (readable by partners), so no personal entry state or bank immutability is leaked.
- **`INFO-4` (Manual-Tx Audit Log Scope):** Pre-existing `update_manual_transaction` `audit_logs` JSON omits `payer_user_id` and `user_comment` (`mutation_service.go:1615-1628`), even though explicit `null` clearing now applies to those fields.

---

## 12. Protected-File Integrity Verification

Verified via `shasum -a 256` (exact match with established Stage 4.3 baseline):

| File | SHA-256 Digest | Status |
| :--- | :--- | :--- |
| `go.mod` | `c6d8414f1e7bbfa2be862e197b13e3406e4d2773e87747d6737c17b0858735d4` | Unchanged |
| `go.sum` | `e9d5ceee89218574aab0585333caccc22fffe7f476a2ba577d8be5190172141d` | Unchanged |
| `internal/transaction/dedup.go` | `c19f18ddee05ff0d30bd9efa7e5e582062ffdc09bbcb737b940045716185a9a9` | Unchanged |
| `internal/categorizer/engine.go` | `58900393027eebc79908740f389b4982e849b1a720bb0201ac4df4d77d13a4c9` | Unchanged |
| `internal/categorizer/rules.go` | `5585a7b719bb6845aa876b45332aac77d46a6c5195b33e49256627c6c2292a69` | Unchanged |
| `internal/categorizer/models.go` | `8f9df88270ce8e1fdbe82f2c6c3b6a1291eb0dea066a133f00f791699d5a9b54` | Unchanged |
| `internal/transfermatch/rules.go` | `88b73398bdbb3bef393ba40ced48899c56e9fcc1b62ec66b1c9345eb3d9b2d1e` | Unchanged |
| `internal/transfermatch/credit_card.go` | `f0bb6dc412f591b973bf42ef26d69d4c30af4eef6996382d52d0cc2f218367c6` | Unchanged |
| `internal/transfermatch/models.go` | `556fc02f6d1eb717fcc984b8f100f4cacac98191a6acabf1b50424d291a12707` | Unchanged |

---

## 13. Repository Integrity Before / After Audit

- **Before Audit:** Clean working tree on `master...origin/master` at `HEAD` `bcfdd14da0d8d8fb2bffb1b9b32ab0887fbf2e0a`.
- **After Audit:** Zero tracked files modified; zero temporary files (`rm -f /tmp/api_s44_ind_probe /tmp/s44_ind_probe.log`) or temporary databases (`audit_s44_ind_temp` dropped) remaining; only this audit report file added (`?? docs/audits/STAGE_4_4_INDEPENDENT_ADVERSARIAL_AUDIT.md`, uncommitted and unpushed).

---

## 14. Final Status Table (`ADV-001`–`ADV-008`)

| Finding | Severity | Independent Audit Status | Verification Basis |
| :--- | :---: | :---: | :--- |
| `FINDING-4.3-ADV-001` | P2 | `RESOLVED` | Prior Stage 4.3 P2 audit `PASS` (`3395c26c`); `TestStage43_P2Remediation_*` passed; zero regression in diff. |
| `FINDING-4.3-ADV-002` | P2 | `RESOLVED` | Prior Stage 4.3 P2 audit `PASS` (`3395c26c`); `TestStage43_P2Remediation_*` passed; zero regression in diff. |
| `FINDING-4.3-ADV-003` | P2 | `RESOLVED` | Prior Stage 4.3 P2 audit `PASS` (`3395c26c`); `TestOpenAPIV1ProblemCodesMatchCodebase` passed; zero regression in diff. |
| `FINDING-4.3-ADV-004` | P2 | `RESOLVED` | Prior Stage 4.3 P2 audit `PASS` (`3395c26c`); `TestStage43_P2Remediation_*` passed; zero regression in diff. |
| `FINDING-4.3-ADV-005` | P2 | `RESOLVED` | Prior Stage 4.3 P2 audit `PASS` (`3395c26c`); `TestMigration000029_*` + integration passed; zero regression in diff. |
| `FINDING-4.3-ADV-006` | P3 | `RESOLVED` | Code inspection, `TestStage44NullableJSONUnmarshaling`, `TestStage44_*`, and live `-race` PG16 probe passed. |
| `FINDING-4.3-ADV-007` | P3 | `RESOLVED` | Code inspection, full matrix (`PATCH` & `DELETE`, stale JWT, RLS/IDOR, rule preservation), and live `-race` PG16 probe passed. |
| `FINDING-4.3-ADV-008` | P3 | `RESOLVED` | Git history + dated Stage 4.3 errata verified (`FINDING-4.4-AUD-001` tracks new Stage 4.4 report commit-state note). |

---

## 15. Acceptance Recommendation

**Stage 4.4 Verdict: `PASS WITH OBSERVATIONS` — ACCEPTED.**  
All three deferred Stage 4.3 P3 findings (`ADV-006`–`ADV-008`) are independently verified `RESOLVED`, `ADV-001`–`ADV-005` exhibit zero regressions, all 20 Go packages pass under standard and `-race` execution on PostgreSQL `16.16`, protected files are intact, and zero P0/P1/P2 defects exist. Only non-blocking P3 (`FINDING-4.4-AUD-001`) and `INFO-1`–`INFO-4` observations remain.
