# Stage 4.3 — Financial Mutations, State Transitions & Scoped Idempotency

## 1. Verdict

**`STAGE 4.3 PASS`**

> [!NOTE]
> **Dated Errata & Superseding Status Amendment (2026-11-30, Stage 4.4 `ADV-008`):**
> The `STAGE 4.3 PASS`, `HEAD == 9052bd24...`, `"Uncommitted and unpushed"`, and `version = 28` metadata preserved in this report reflect the pre-commit snapshot prior to commit `3f2993d0ad18e33c186de22796274c7f0b93d57a`. That commit was subsequently audited in [STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_INDEPENDENT_ADVERSARIAL_AUDIT.md) (`24e78aa61cd864611da080a1282225b4cae59af7`, `CONDITIONAL PASS`), P2 findings (`ADV-001`–`ADV-005`) were remediated in `3395c26c43ff4dd12004b5e46267e729e0b7d319` (`PASS` on second independent audit; Migration `000029`), and P3 findings (`ADV-006`–`ADV-008`) are addressed in [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md). Additionally, Section 4 rows historically marked `Idempotency-Key: Optional` do not accept/persist `Idempotency-Key` at runtime (aligned with [v1.yaml](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml)); only the 8 rows marked **Required** enforce `Idempotency-Key`.

All Stage 4.3 financial mutation endpoints, persistent PostgreSQL-backed HTTP idempotency (`Migration 000028`), owner-only custom category soft-archival (Option A), thin transactional `*Tx` service helpers, RBAC/tenant isolation, concurrency barrier tests, Stage 4.2 financial reconciliation checks, OpenAPI 3.1 contract updates, and independent adversarial audit remediations have been implemented and verified against live PostgreSQL `16.16`.

---

## 2. Baseline Commit & Working-Tree Status

- **Repository:** `github.com/khaliullov/family-finance`
- **Branch:** `master`
- **Verified Baseline Commit (`HEAD == origin/master == origin/HEAD`):** `9052bd24853d9320ebb46fcbe00a661783d74f1f` (`feat(api,analytics): add read-only transactions and analytics API`)
- **Pre-Implementation Working Tree:** Clean (`0` staged, unstaged, or untracked files)
- **PostgreSQL Engine:** `PostgreSQL 16.16`
- **Migration State:** Upgraded from `27 (dirty = false)` → `28 (dirty = false)` via authorized reversible Migration `000028`
- **Commit/Push Status:** Uncommitted and unpushed (per explicit Stage 4.3 constraint)

---

## 3. Scope & Changed Files

### New Files
- `migrations/000028_stage4_3_idempotency_and_category_guards.up.sql` — `public.idempotency_keys` table (constraints, indexes, `FORCE RLS`, least-privilege `family_app` grants `SELECT/INSERT/DELETE`, zero `family_worker`/`PUBLIC` grants, `family_admin` owner, `trg_enforce_tenant_immutability`) + `public.categories` soft-archival columns (`is_archived`, `archived_at`), `chk_categories_not_self_parent`, `chk_categories_archived_consistency`, and `idx_categories_family_active`.
- `migrations/000028_stage4_3_idempotency_and_category_guards.down.sql` — Clean reversible downgrade preserving all user categories, children, categorization rules, and historical accounting entries.
- `internal/api/idempotency.go` — Strict `Idempotency-Key` header validation, SHA-256 key hashing (zero raw key logging), length-prefixed canonical JSON request fingerprinting (exact `json.Number` precision), PostgreSQL transaction-scoped advisory lock (`pg_advisory_xact_lock`), atomic commit with financial mutations, expired-key eviction, and bounded `PurgeExpired`.
- `internal/api/mutation_service.go` — Financial mutation domain orchestration (manual category override set/clear, rule get/create/update/delete wrappers, manual transaction CRUD, atomic split create/replace/remove, transfer confirm/reject/manual-link wrappers, custom category CRUD & owner-only soft-archival).
- `internal/api/mutation_handlers.go` — Strict `/api/v1` HTTP handlers with `DecodeStrictJSON`, `nullableUUID`, `ParsePathUUID`, RBAC middleware, RFC 7807 Problem Details, and `Idempotency-Key` enforcement.
- `internal/api/stage43_unit_test.go` — Unit tests for idempotency key boundaries/ASCII, canonical JSON fingerprinting, split arithmetic/overflow, category cycle/depth validation, and manual transaction validators.
- `cmd/api/stage43_integration_test.go` — Live PostgreSQL 16 (`family_app`) end-to-end integration, idempotency crash/restart/replay/conflict/expiry/authz, category archive/concurrency, RBAC, IDOR/BOLA, bank immutability, concurrency barrier, audit-log, and Stage 4.2 reconciliation test suite.
- `docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md` — This report.

### Modified Files
- `internal/database/pool.go` — Registered `idempotency_keys` (`FORCE RLS`, `rls_idempotency_keys_app`, least-privilege `family_app` `SELECT/INSERT/DELETE` + no `UPDATE`, zero `family_worker` privileges, deny-all control query) in fail-closed startup validators `ValidatePoolSecurity` and `ValidateWorkerPoolSecurity`.
- `internal/database/migration_test.go` — Updated `TestMigrations_Up_Down_Up` to v28 (`idempotency_keys`), added fail-closed v26/v27 checks, and added `TestMigration000028_Stage43IdempotencyAndCategoryArchive` covering `27→28→27→28`, constraints, RLS, tenant immutability, rollback data preservation, and startup tampering probes.
- `internal/categorizer/service.go` — Added authorized thin transactional helpers `CreateRuleTx`, `UpdateRuleTx`, `DeleteRuleTx`, and `SetManualCategoryTx` reusing 100% of existing business logic without changing any existing public signature or financial algorithm.
- `internal/transfermatch/matcher.go` — Added authorized thin transactional helpers `ConfirmMatchTx`, `RejectMatchTx`, and `ManualLinkTx` reusing 100% of existing matching, locking, and audit logic without altering matching semantics.
- `internal/api/category_reader.go` & `internal/api/handler.go` — Excluded `is_archived = TRUE` from default active `GET /api/v1/categories`, added optional `?include_archived=true`, and exposed `is_archived` / `archived_at` on `CategoryDTO`.
- `cmd/api/main.go` — Wired `IdempotencyStore`, `MutationService`, and `MutationHandler` into `setupRouter`.
- `docs/openapi/v1.yaml` & `internal/api/openapi_test.go` — Updated OpenAPI `3.1.0` contract to `1.3.0-stage4.3` (`46` paths, `57` schemas) with `IdempotencyKey`, `IdempotencyReplayed`, and all Stage 4.3 endpoints/DTOs.

---

## 4. Route Inventory (Stage 4.3 Additions & Updates)

| Method | Route | Handler | Idempotency-Key | Status Codes |
| :--- | :--- | :--- | :---: | :--- |
| `PATCH` | `/api/v1/transactions/entries/{id}/category` | `HandleSetEntryCategory` | Optional | `200, 400, 401, 403, 404, 409, 422` |
| `DELETE` | `/api/v1/transactions/entries/{id}/category` | `HandleClearEntryCategory` | Optional | `200, 400, 401, 403, 404` |
| `GET` | `/api/v1/rules/{id}` | `HandleGetRule` | N/A | `200, 400, 401, 403, 404` |
| `POST` | `/api/v1/rules` | `HandleCreateRule` | **Required** | `201, 400, 401, 403, 404, 409, 422` |
| `PATCH` | `/api/v1/rules/{id}` | `HandleUpdateRule` | Optional | `200, 400, 401, 403, 404, 409, 422` |
| `DELETE` | `/api/v1/rules/{id}` | `HandleDeleteRule` | Optional | `204, 400, 401, 403, 404` |
| `POST` | `/api/v1/manual-transactions` | `HandleCreateManualTransaction` | **Required** | `201, 400, 401, 403, 404, 409, 422` |
| `PATCH` | `/api/v1/manual-transactions/{id}` | `HandleUpdateManualTransaction` | Optional | `200, 400, 401, 403, 404, 409, 422` |
| `DELETE` | `/api/v1/manual-transactions/{id}` | `HandleDeleteManualTransaction` | Optional | `204, 400, 401, 403, 404, 409` |
| `PUT` | `/api/v1/transactions/{id}/splits` | `HandleReplaceTransactionSplits` | **Required** | `200, 400, 401, 403, 404, 409, 422` |
| `DELETE` | `/api/v1/transactions/{id}/splits` | `HandleRemoveTransactionSplits` | **Required** | `200, 400, 401, 403, 404, 409` |
| `POST` | `/api/v1/transfers/{id}/confirm` | `HandleConfirmTransfer` | **Required** | `200, 400, 401, 403, 404, 409` |
| `POST` | `/api/v1/transfers/{id}/reject` | `HandleRejectTransfer` | **Required** | `200, 400, 401, 403, 404, 409, 422` |
| `POST` | `/api/v1/transfers/manual-link` | `HandleManualLinkTransfer` | **Required** | `201, 400, 401, 403, 404, 409, 422` |
| `GET` | `/api/v1/categories` | `HandleListCategories` (updated) | N/A | `200, 400, 401, 403` |
| `GET` | `/api/v1/categories/{id}` | `HandleGetCategory` | N/A | `200, 400, 401, 403, 404` |
| `POST` | `/api/v1/categories` | `HandleCreateCategory` | **Required** | `201, 400, 401, 403, 404, 409, 422` |
| `PATCH` | `/api/v1/categories/{id}` | `HandleUpdateCategory` | Optional | `200, 400, 401, 403, 404, 409, 422` |
| `POST` | `/api/v1/categories/{id}/archive` | `HandleArchiveCategory` | Optional | `200, 400, 401, 403, 404` |
| `DELETE` | `/api/v1/categories/{id}` | `HandleArchiveCategory` (alias) | Optional | `200, 400, 401, 403, 404` |

*(Note: Manual transactions are mounted at `/api/v1/manual-transactions` to prevent Go 1.22+ `http.ServeMux` wildcard ambiguity with `DELETE /api/v1/transactions/{id}/splits`. Per `FINDING-4.3-ADV-008` clarification on 2026-11-30: the 9 `PATCH`/`DELETE`/`archive` entries historically labeled `Optional` above are **Not supported (ignored)** at runtime to match OpenAPI `docs/openapi/v1.yaml`; only the 8 routes marked **Required** use `IdempotencyStore`.)*

---

## 5. Mutation Role Matrix

| Operation | `owner` | `partner` | `viewer` | Additional Service-Layer Constraints |
| :--- | :---: | :---: | :---: | :--- |
| Category override (`PATCH`/`DELETE /transactions/entries/{id}/category`) | Allow (all family) | Allow (own accounts only) | **403** | Rejects archived category (`409`); cross-account partner returns `403` |
| Categorization rule create/update/delete | Allow (family & own `user`) | Allow (family on own accounts & own `user`) | **403** | Personal `scope='user'` rules: creator only (`403`); account-scoped rules: `CanMutatePersonalResource` (`403`) |
| Manual transaction create/update/delete | Allow (all family) | Allow (own accounts/entries only) | **403** | Partners cannot attribute `payer_user_id` to another member (`403`); bank-backed entries rejected (`409`) |
| Transaction splits (`PUT`/`DELETE /transactions/{id}/splits`) | Allow (all family) | Allow (own accounts only) | **403** | Posted, non-card-check, non-confirmed-transfer bank transactions only |
| Transfer confirm / reject / manual-link | Allow (all family) | Allow (both legs owned by partner) | **403** | Delegates to `transfermatch.Service.*Tx` |
| Custom category create / update | Allow | Allow | **403** | System categories (`is_system=true`) rejected (`403`); archived rejected (`409`) |
| Custom category archive (`POST /archive`, `DELETE`) | **Allow (Owner-Only)** | **403** | **403** | System categories rejected (`403`); soft-archives without cascade deletion |
| Detail / list reads (`GET /categories/{id}`, `GET /rules/{id}`) | Allow | Allow | Allow | Archived categories accessible on detail & `?include_archived=true` |

---

## 6. Financial Invariants

1. **Exact Integer Minor Units Only:** Every monetary input, split sum, fee, and response uses signed `int64` minor units with `analytics.SafeAddInt64` overflow checking; zero floating-point arithmetic anywhere.
2. **Currency Integrity:** Manual transactions validate ISO 4217 uppercase 3-letter currency via `domain.ValidateCurrency` and enforce exact equality with `accounts.currency`. No cross-currency sums introduced.
3. **Sign-Classification Consistency:** Manual `expense` requires `< 0`, `income` requires `> 0`, `excluded` requires `!= 0`; manual transactions cannot forge `'transfer'` or `'debt_repayment'`.
4. **Canonical Global Lock Order (Zero Deadlocks):**
   - Level 0: `pg_advisory_xact_lock(hashtextextended(idempotency_scope, 0))`
   - Level 1: `public.accounts` (`ORDER BY id ASC FOR UPDATE`)
   - Level 2: `public.categories` (`ORDER BY id ASC FOR UPDATE / FOR SHARE`)
   - Level 3: `public.categorization_rules` / `public.transfer_matches` (`FOR UPDATE`)
   - Level 4: `public.accounting_entries` (`ORDER BY id ASC FOR UPDATE`)
5. **Atomic Idempotency:** Mutation and `public.idempotency_keys` commit/rollback inside a single `database.WithFamilyUserTx` transaction.

---

## 7. Imported Data Immutability Results

- `family_app` holds strictly `SELECT, INSERT` (no `UPDATE`, no `DELETE`) on `public.bank_transactions` and `public.raw_bank_payloads`; PostgreSQL triggers `trg_bank_tx_immutable`, `trg_bank_tx_no_delete`, and `trg_raw_payloads_immutable` remain unmodified.
- `PATCH /api/v1/manual-transactions/{bankEntryID}` and `DELETE /api/v1/manual-transactions/{bankEntryID}` return `409 BANK_TRANSACTION_IMMUTABLE`.
- Integration test verifies `bank_transactions.fingerprint_hash`, `account_amount_minor`, and `raw_bank_payloads.raw_json` remain 100% byte-identical after category overrides, split replacements, split removals, and transfer transitions.

---

## 8. Split Implementation & Reconciliation

- `PUT /api/v1/transactions/{id}/splits` atomically deletes prior `accounting_entries` for the posted `bank_transaction_id` and inserts `2..50` `is_split = TRUE` entries with same-sign amounts reconciling exactly to `bank_transactions.account_amount_minor` (`422 SPLIT_SUM_MISMATCH` on mismatch, overflow-protected via `SafeAddInt64`, verified at commit by PostgreSQL deferred trigger `trg_split_sum_entries_deferred`).
- Confirmed/auto-confirmed transfer-linked transactions cannot be split (`409`).
- `DELETE /api/v1/transactions/{id}/splits` atomically collapses back to 1 unsplit (`is_split = FALSE`) entry matching `account_amount_minor`.
- Verified against Stage 4.2 `GET /api/v1/analytics/summary`, `GET /api/v1/transactions/{id}`, and `GET /api/v1/analytics/categories`: exact kopek reconciliation and `transaction_count` stability (zero double counting) across negative purchases, positive refunds, concurrent split replacements, and split removal.

---

## 9. Transfer State Machine

- Strictly delegates to `transfermatch.Service.{ConfirmMatchTx,RejectMatchTx,ManualLinkTx}` inside caller-owned idempotent transactions.
- Legal transitions enforced by both service logic and `trg_transfer_matches_integrity_guard`:
  - `suggested` / `auto_confirmed` → `confirmed` (links `accounting_entries.transfer_match_id` non-destructively; excluded from `v_family_real_expenses` & Stage 4.2 income/expense).
  - `suggested` / `auto_confirmed` / `confirmed` → `rejected` (5-step atomic rejection: inserts symmetric `transfer_rejections`, unlinks `accounting_entries`, marks `status = 'rejected'`, restores Stage 4.2 summary).
  - `rejected` → `confirmed` rejected with `409`.
  - `POST /api/v1/transfers/manual-link`: creates Tier 3 `match_type='manual', status='confirmed'`; rejects self-link (`422`), duplicate active link with new key (`409`), and cross-family leg (`404`).

---

## 10. Category Hierarchy & Soft-Archival Implementation

- `public.categories` enforces `chk_categories_not_self_parent` and `chk_categories_archived_consistency` at the DB level plus `MaxCategoryHierarchyDepth = 3` and bounded cycle detection under `accounts → categories (ORDER BY id ASC FOR UPDATE)` locks.
- System categories (`is_system = TRUE`) are protected against update and archival (`403`).
- `POST /api/v1/categories/{id}/archive` (and `DELETE /api/v1/categories/{id}`) are **owner-only** (`403` for `partner` and `viewer`), perform non-destructive soft-archival (`is_archived = TRUE, archived_at = NOW()`), and preserve 100% of child categories, categorization rules, and historical accounting entries.
- Default `GET /api/v1/categories` excludes archived categories (`idx_categories_family_active`); `GET /api/v1/categories?include_archived=true`, `GET /api/v1/categories/{id}`, and Stage 4.2 analytics/detail views retain full historical visibility.
- Archived categories are rejected (`409 CATEGORY_ARCHIVED`) for new manual transactions, category overrides, new/active updated rules, and new child categories, while allowing users to disable (`is_active: false`) legacy rules targeting archived categories.

---

## 11. Rule CRUD Semantics

- Reuses `categorizer.Service.{CreateRuleTx,UpdateRuleTx,DeleteRuleTx}` under canonical account-first lock order; `apply_retroactively` defaults to `false` (no silent historical mutation).
- Disabling or deleting rules preserves manual category overrides (`category_source = 'manual'`).
- Enforces personal `scope = 'user'` ownership (`ErrRuleForbidden` → `403`) and cross-account ownership on both existing and target `account_id` (`FINDING-4.3-001` remediation).

---

## 12. Manual Transaction Semantics

- `POST /api/v1/manual-transactions`, `PATCH /api/v1/manual-transactions/{id}`, `DELETE /api/v1/manual-transactions/{id}` operate strictly on `accounting_entries` rows with `bank_transaction_id IS NULL AND is_manual = TRUE`.
- Enforces exact `int64` minor units, account currency match, active (non-archived) account and category checks, `payer_user_id` membership & ownership checks, pre-delete audit snapshot, and immediate Stage 4.2 analytics reconciliation.

---

## 13. Idempotency Design & Persistence

- Backed by `public.idempotency_keys` (`Migration 000028`) with `UNIQUE (family_id, user_id, route_key, key_hash)`, `FORCE ROW LEVEL SECURITY`, `family_app` `SELECT, INSERT, DELETE` only (no `UPDATE`), zero `family_worker`/`PUBLIC` grants.
- Header validation: trimmed `1..128` printable ASCII (`0x21..0x7E`), rejects missing/duplicate/whitespace/control/non-ASCII with `400 INVALID_IDEMPOTENCY_KEY`; raw key never logged and never persisted (SHA-256 hex `key_hash` only).
- Request fingerprint: length-prefixed SHA-256 over `(METHOD, canonical_path, canonical_sorted_JSON)` preserving exact 64-bit integer precision.
- Execution: auth + RBAC first → `WithFamilyUserTx` → `pg_advisory_xact_lock(hashtextextended(scope, 0))` → unexpired match replays cached `2xx` + `Idempotency-Replayed: true`; unexpired mismatch returns `409 IDEMPOTENCY_CONFLICT`; expired key (`expires_at <= NOW()` evaluated in PostgreSQL) deleted and re-executed cleanly; `24h` default TTL + bounded per-family `PurgeExpired`.
- Verified crash/restart recovery across independent router instances, zero cached secrets, and rollback cleanliness on failed mutations.

---

## 14. Concurrency Results (Barrier Tests under `-race`)

- **5 concurrent identical `POST /api/v1/manual-transactions`** (same key): 1 fresh `201`, 4 replayed `201` (`Idempotency-Replayed: true`), identical ID, exactly `1` DB row.
- **2 concurrent mismatched payloads** (same key): deterministic `201` + `409 IDEMPOTENCY_CONFLICT`, `1` DB row.
- **3 rounds × 3-way concurrent `CreateCategory(child)` vs `CreateRule` vs `ArchiveCategory`**: `0` deadlocks, deterministic `201` or `409 CATEGORY_ARCHIVED`.
- **Concurrent 2-cycle category reparenting (`A→B` vs `B→A`)**: deterministic `200` + `422 CATEGORY_CYCLE`, `0` cycles, `0` deadlocks.
- **Concurrent split replacements**: `200/200`, `0` deadlocks, exact reconciled Stage 4.2 summary.
- **Concurrent transfer `confirm` vs `reject`**: `0` deadlocks, deterministic valid final state.

---

## 15. Tenant Isolation & RLS Results

- `public.idempotency_keys` verified `owner = family_admin`, `relrowsecurity = true`, `relforcerowsecurity = true`, policy `rls_idempotency_keys_app`, `trg_immutability_idempotency_keys`.
- Cross-family `SELECT`/`INSERT` blocked by PG16 RLS; `family_app` denied `UPDATE`; `family_worker` denied all privileges (`SELECT/INSERT/UPDATE/DELETE`); `ValidatePoolSecurity` and `ValidateWorkerPoolSecurity` verified to fail closed on missing table, missing/altered policy, `NO FORCE RLS`, excessive `family_app UPDATE`, or excessive `family_worker SELECT`.

---

## 16. IDOR / BOLA Results

- Cross-family entry category override, split replacement, transfer manual-link, manual transaction category reference, and custom category parent assignment all verified to return consistent non-leaking `404 NOT_FOUND`.
- Cross-account partner probes (manual tx, splits, category override, transfer confirm, rule account attachment/stripping/deletion) all verified to return `403 FORBIDDEN`.
- Downgraded-viewer and unauthenticated idempotency replay attempts verified to return `403` / `401` without leaking cached responses.

---

## 17. Audit Logging

- Verified `public.audit_logs` records created inside the same ACID transaction for every mutation action: `set_manual_category`, `clear_manual_category`, `create_rule`, `update_rule`, `delete_rule`, `create_manual_transaction`, `update_manual_transaction`, `delete_manual_transaction`, `replace_transaction_splits`, `remove_transaction_splits`, `confirm_transfer`, `reject_transfer`, `manual_link_transfer`, `create_category`, `update_category`, `archive_category`.

---

## 18. OpenAPI Results

- `docs/openapi/v1.yaml` updated to `1.3.0-stage4.3`:
  - `ruby -ryaml` (`YAML.safe_load`): `openapi=3.1.0 version=1.3.0-stage4.3 paths=46 schemas=57` — **PASS**.
  - `TestOpenAPIV1ContractValidation`: all implemented routes present, deferred Stage 4.4 routes excluded, zero float types on monetary/confidence/share fields, zero real PII/banking literals — **PASS**.

---

## 19. Query / Performance Observations

- Live PG16 `EXPLAIN` verified index scans on `public.idempotency_keys` (`uq_idempotency_keys_scope` / `idx_idempotency_keys_expires_at`) and `public.categories` (`idx_categories_family_active`).
- All SQL queries are strictly parameterized; zero N+1 loops inside mutation transactions; zero external network calls inside DB transactions; bounded `PurgeExpired` (`1..1000` rows per family) avoids global locks.

---

## 20. Unit / Integration / Security / Regression Results

- `gofmt -l .`: **0 unformatted files**
- `git diff --check`: **clean (exit 0)**
- `go vet ./...`: **clean (exit 0)**
- `go test -count=1 -p 1 ./...`: **20/20 Go packages PASS** (includes all Stage 3, 3.3, 4.0, 4.1, 4.2, and 4.3 tests)
- Migration cycles:
  - Live test DB `27 → 28 → 27 → 28` (`TestMigration000028_Stage43IdempotencyAndCategoryArchive`): **PASS**
  - Fresh temporary DB `0 → 28 → 0 → 28` (`TestMigrations_Up_Down_Up` + `TestMigration000028`, temporary DB dropped cleanly): **PASS**

---

## 21. Race-Detector Results

`go test -race -count=1 -p 1` across all 12 critical packages — **12/12 PASS (zero data races, exit 0)**:

| Package | Duration | Result |
| :--- | :---: | :---: |
| `cmd/api` | `12.442s` | **PASS** |
| `internal/api` | `3.621s` | **PASS** |
| `internal/api/httpx` | `1.409s` | **PASS** |
| `internal/analytics` | `1.414s` | **PASS** |
| `internal/auth` | `13.901s` | **PASS** |
| `internal/account` | `2.263s` | **PASS** |
| `internal/categorizer` | `2.441s` | **PASS** |
| `internal/transfermatch` | `2.509s` | **PASS** |
| `internal/statement` | `14.259s` | **PASS** |
| `internal/transaction` | `10.201s` | **PASS** |
| `internal/database` | `11.357s` | **PASS** |
| `internal/queue` | `3.052s` | **PASS** |

---

## 22. Independent Findings & Remediations

| ID | Severity | Finding | Remediation & Permanent Regression Test |
| :--- | :-: | :--- | :--- |
| **FINDING-4.3-000** | **P1** | Initial `ReplaceTransactionSplitsTx` and `RemoveTransactionSplitsTx` issued `SELECT ... FOR UPDATE` on `public.bank_transactions`, failing with `SQLSTATE 42501` under least-privilege `family_app` (which intentionally lacks `UPDATE` privilege on immutable `bank_transactions`). | Removed `FOR UPDATE` on `bank_transactions` (serialization is already guaranteed by Level 1 `accounts FOR UPDATE` + Level 4 `accounting_entries ORDER BY id ASC FOR UPDATE`), preserving strict `family_app` immutability. Verified in `TestStage43` split + concurrency subtests. |
| **FINDING-4.3-001** | **P1** | In `MutationService.UpdateRule` and `DeleteRule`, a `partner` could strip `account_id` (`clear_account_id: true`) from or delete a `scope='family'` rule bound to another family member's personal account. | Added pre-patch `existing.AccountID` owner check in `UpdateRule` and wrapped `DeleteRule` in `WithFamilyUserTx` with canonical account-first lock + `CanMutatePersonalResource` check before delegating to `categorizer.DeleteRuleTx`. Added permanent regression assertions in `cmd/api/stage43_integration_test.go`. |
| **FINDING-4.3-002** | **P2** | `PATCH /api/v1/transactions/entries/{id}/category` mapped an omitted `category_id` JSON key identically to explicit `null`, risking accidental category erasure when callers sent `{"reason":"..."}`. | Added `nullableUUID` unmarshaler distinguishing omitted (`400 VALIDATION_ERROR`) from explicit `null` (`200` clear) and UUID (`200` set). Added permanent regression assertions in `cmd/api/stage43_integration_test.go`. |

---

## 23. Residual Risks & Remaining Limitations

1. **Rollback Metadata Limitation (`28 → 27`):** Rolling back Migration `000028` cleanly preserves all `public.categories` rows, children, categorization rules, and `accounting_entries`, but drops transient HTTP replay records (`public.idempotency_keys`) and `is_archived`/`archived_at` soft-archive metadata.
2. **Background Expired-Key Cleanup Scheduling:** `IdempotencyStore.PurgeExpired` provides bounded per-family eviction (`LIMIT 1..1000`), and expired keys are deterministically evicted on reuse; periodic background invocation across all families can be wired into the worker scheduler in Stage 4.4.
3. **Shared `family_app` GUC Boundary:** Continues to inherit documented Stage 6B.22 architectural assumption (`LIMITATION-6B22-004`).

---

## 24. Protected-File Immutability & Intentional Changes

| Protected File / Group | Baseline SHA-256 | Current SHA-256 | Status |
| :--- | :--- | :--- | :--- |
| `go.mod` | `c6d8414f1e7bbfa2be862e197b13e3406e4d2773e87747d6737c17b0858735d4` | `c6d8414f1e7bbfa2be862e197b13e3406e4d2773e87747d6737c17b0858735d4` | **IDENTICAL** |
| `go.sum` | `e9d5ceee89218574aab0585333caccc22fffe7f476a2ba577d8be5190172141d` | `e9d5ceee89218574aab0585333caccc22fffe7f476a2ba577d8be5190172141d` | **IDENTICAL** |
| `internal/transaction/dedup.go` | `c19f18ddee05ff0d30bd9efa7e5e582062ffdc09bbcb737b940045716185a9a9` | `c19f18ddee05ff0d30bd9efa7e5e582062ffdc09bbcb737b940045716185a9a9` | **IDENTICAL** |
| `migrations/000001`–`000027` (combined) | `d69a6d703a280523123f552d73f2798cdbadfb8922eff51ae0cb68ad7b81a0f8` | `d69a6d703a280523123f552d73f2798cdbadfb8922eff51ae0cb68ad7b81a0f8` | **IDENTICAL** |
| `internal/categorizer/{engine,rules,models}.go` | `58900393… / 5585a7b7… / 8f9df882…` | `58900393… / 5585a7b7… / 8f9df882…` | **IDENTICAL** |
| `internal/transfermatch/{rules,credit_card,models}.go` | `88b73398… / f0bb6dc4… / 556fc02f…` | `88b73398… / f0bb6dc4… / 556fc02f…` | **IDENTICAL** |
| `internal/categorizer/service.go` | `6348dccf076b20c7baf10d0c18d2d847ac34439b25e0cd10675d3b173a4ce222` | `706d3ee4807b51570efbf655fb8d525cfc531692df9bee9a38e53a4929e84a4b` | **INTENTIONAL (Authorized Section 1.3 `*Tx` helpers only)** |
| `internal/transfermatch/matcher.go` | `009bd2891380b350d63e9052aaaa9d3074dfa04dde07125b9c377134dcfa14d1` | `eb224f1e562eb215f1663591d7d22ff9aabb3b4452252e0480a6450b3012796e` | **INTENTIONAL (Authorized Section 1.3 `*Tx` helpers only)** |

---

## 25. Migration Status

- Active live PostgreSQL `16.16` database `family_finance_migration_test` is at **version `28`, `dirty = false`**.
- Zero temporary audit databases remain.

---

## 26. Commit / Push Status

- No `git commit`, `git push`, `git reset`, `git rebase`, or `git amend` operations were executed.

---

## 27. Recommended Next Stage

**Stage 4.4 — Asynchronous Worker Auto-Dispatch & Job Status Surface**: wire post-ingestion `categorize_family` and `match_transfers` job enqueueing on `public.worker_jobs`, expose read-only `GET /api/v1/jobs/{id}`, add active-job deduplication, and schedule bounded expired-idempotency-key cleanup.
