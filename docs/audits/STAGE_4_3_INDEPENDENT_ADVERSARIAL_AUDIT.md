# Stage 4.3 — Independent Adversarial Financial & Security Audit

**Audit Date:** 2026-11-30  
**Target:** Stage 4.3 (Financial Mutations, Persistent HTTP Idempotency & Category Archival)  
**Baseline Commit:** `9052bd24853d9320ebb46fcbe00a661783d74f1f`  
**Audited HEAD:** `3f2993d0ad18e33c186de22796274c7f0b93d57a` (`master` == `origin/master`)  
**Engine:** PostgreSQL `16.16` (`aarch64-unknown-linux-musl`), Go `go1.27.4` (`darwin/arm64`)

---

## 1. Executive Summary

- **Overall Verdict:** **`CONDITIONAL PASS`** — Zero P0 (Critical) and zero P1 (High) findings were discovered. Stage 4.3 can be accepted conditionally, with follow-up remediation required for five confirmed P2 (Medium) defects and three P3 (Low) items before production hardening / Stage 4.4 closure.
- **Finding Counts by Severity:**
  - **P0 (Critical):** `0`
  - **P1 (High):** `0`
  - **P2 (Medium):** `5`
  - **P3 (Low):** `3`
  - **INFO:** `2`
- **Concurrency Safety of Financial Mutations:** **PROVEN.** Independent race-detector builds (`go build -race`, `go test -race -count=1 -p 1 ./...`) and live concurrent HTTP barriers against PostgreSQL 16.16 confirmed deterministic serialization and zero deadlocks across concurrent identical idempotency requests, concurrent mismatched payloads, concurrent expired-key replacement, concurrent category archive/child/rule creation, concurrent category cycle reparenting, concurrent split replacements, and concurrent transfer confirm/reject races.
- **Persistent Idempotency:** **PROVEN (for the 8 idempotent endpoints, with operational cleanup caveat).** Financial mutations, audit logs, and `public.idempotency_keys` inserts execute inside a single `pgx.Tx` via `database.WithFamilyUserTx` under Level 0 `pg_advisory_xact_lock(hashtextextended(scope, 0))`. Forced database trigger failures on `public.idempotency_keys` and `public.audit_logs` both cleanly rolled back financial mutations. However, `IdempotencyStore.PurgeExpired` is not wired into any runtime scheduler (`FINDING-4.3-ADV-001`), and an `owner -> partner` role downgrade allows replaying an earlier `owner`-created idempotent response on another member's account (`FINDING-4.3-ADV-004`).
- **Authorization & Tenant Boundaries:** **PROVEN (with one replay authorization edge case).** PostgreSQL 16 `FORCE ROW LEVEL SECURITY` and least-privilege grants (`family_app` `SELECT/INSERT/DELETE`, no `UPDATE`; `family_worker`, `family_auth_definer`, `family_queue_definer`, and `PUBLIC` zero privileges) were verified directly in PostgreSQL 16.16. Cross-family IDOR probes consistently return non-leaking `404`, `viewer` mutations return `403`, and `partner` cross-account mutations return `403` (except `FINDING-4.3-ADV-004` on replay after `owner -> partner` downgrade and `FINDING-4.3-ADV-007` returning `409` before `403` on bank-backed entries).

---

## 2. Baseline Verification & Discrepancies

- **Branch & HEAD:** `master` at `3f2993d0ad18e33c186de22796274c7f0b93d57a` (`feat(api,db): add Stage 4.3 financial mutations, persistent idempotency, and category archival`).
- **Baseline Commit:** `9052bd24853d9320ebb46fcbe00a661783d74f1f`.
- **Working Tree:** Clean prior to creating this report.
- **Discrepancy vs. Stage 4.3 Report:** [STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md#L15-L20) states `HEAD == 9052bd24853d9320ebb46fcbe00a661783d74f1f` and `Uncommitted and unpushed`; in reality, Stage 4.3 is committed at `3f2993d0ad18e33c186de22796274c7f0b93d57a` and pushed to `origin/master` (`FINDING-4.3-ADV-008`).
- **PostgreSQL 16 State (`family_finance_migration_test`):** `PostgreSQL 16.16`, `schema_migrations` at `version = 28, dirty = false`.
- **Protected Files Checksums:** Verified identical SHA-256 against baseline for `go.mod`, `go.sum`, `internal/transaction/dedup.go`, `internal/categorizer/{engine,rules,models}.go`, and `internal/transfermatch/{rules,credit_card,models}.go`.

---

## 3. Audit Scope

### Inspected Files & Migrations
- [000028_stage4_3_idempotency_and_category_guards.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000028_stage4_3_idempotency_and_category_guards.up.sql) & [000028_stage4_3_idempotency_and_category_guards.down.sql](file:///Volumes/work/work/go/family-finance/migrations/000028_stage4_3_idempotency_and_category_guards.down.sql)
- Baseline schema & triggers: [000001_initial_schema.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000001_initial_schema.up.sql), [000026_stage3_categorization_and_transfer_matching.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000026_stage3_categorization_and_transfer_matching.up.sql), [000027_stage3_1_audit_remediation.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000027_stage3_1_audit_remediation.up.sql)
- Database & pool security: [pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go), [tenant.go](file:///Volumes/work/work/go/family-finance/internal/database/tenant.go), [migration_test.go](file:///Volumes/work/work/go/family-finance/internal/database/migration_test.go)
- API & idempotency: [idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go), [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go), [mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go), [handler.go](file:///Volumes/work/work/go/family-finance/internal/api/handler.go), [category_reader.go](file:///Volumes/work/work/go/family-finance/internal/api/category_reader.go), [authz.go](file:///Volumes/work/work/go/family-finance/internal/api/authz.go), [errors.go](file:///Volumes/work/work/go/family-finance/internal/api/errors.go), [middleware.go](file:///Volumes/work/work/go/family-finance/internal/api/middleware.go), [pagination.go](file:///Volumes/work/work/go/family-finance/internal/api/pagination.go), [httpx/request.go](file:///Volumes/work/work/go/family-finance/internal/api/httpx/request.go), [httpx/errors.go](file:///Volumes/work/work/go/family-finance/internal/api/httpx/errors.go)
- Auth, accounts, analytics & domain services: [auth/middleware.go](file:///Volumes/work/work/go/family-finance/internal/auth/middleware.go), [auth/config.go](file:///Volumes/work/work/go/family-finance/internal/auth/config.go), [account/repository.go](file:///Volumes/work/work/go/family-finance/internal/account/repository.go), [analytics/service.go](file:///Volumes/work/work/go/family-finance/internal/analytics/service.go), [categorizer/service.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/service.go), [categorizer/models.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/models.go), [categorizer/rules.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/rules.go), [transfermatch/matcher.go](file:///Volumes/work/work/go/family-finance/internal/transfermatch/matcher.go)
- Router & tests: [cmd/api/main.go](file:///Volumes/work/work/go/family-finance/cmd/api/main.go), [stage43_unit_test.go](file:///Volumes/work/work/go/family-finance/internal/api/stage43_unit_test.go), [openapi_test.go](file:///Volumes/work/work/go/family-finance/internal/api/openapi_test.go), [stage43_integration_test.go](file:///Volumes/work/work/go/family-finance/cmd/api/stage43_integration_test.go)
- Contract & report: [docs/openapi/v1.yaml](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml), [STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md)

### Audited Endpoints
- `PATCH` / `DELETE /api/v1/transactions/entries/{id}/category`
- `GET /api/v1/rules/{id}`, `POST /api/v1/rules`, `PATCH /api/v1/rules/{id}`, `DELETE /api/v1/rules/{id}`
- `POST /api/v1/manual-transactions`, `PATCH /api/v1/manual-transactions/{id}`, `DELETE /api/v1/manual-transactions/{id}`
- `PUT /api/v1/transactions/{id}/splits`, `DELETE /api/v1/transactions/{id}/splits`
- `POST /api/v1/transfers/{id}/confirm`, `POST /api/v1/transfers/{id}/reject`, `POST /api/v1/transfers/manual-link`
- `GET /api/v1/categories`, `GET /api/v1/categories/{id}`, `POST /api/v1/categories`, `PATCH /api/v1/categories/{id}`, `POST /api/v1/categories/{id}/archive`, `DELETE /api/v1/categories/{id}`

---

## 4. Verified Security & Financial Invariants

1. **Single-Transaction Idempotency Atomicity:** Verified in `IdempotencyStore.Execute` ([idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go#L340-L430)) and all 8 idempotent handlers. No `*Tx` service helper begins, commits, or opens savepoints on the caller `pgx.Tx`. Trigger-induced failures on `idempotency_keys` (`[PROBE 4]`) and `audit_logs` (`[PROBE 5]`) both rolled back `accounting_entries` and left zero orphaned records.
2. **Global Lock Order (Zero Deadlocks):** Level 0 `pg_advisory_xact_lock(hashtextextended(scope, 0))` -> Level 1 `accounts ORDER BY id ASC FOR UPDATE` -> Level 2 `categories ORDER BY id ASC FOR UPDATE / FOR SHARE` -> Level 3 `categorization_rules` / `transfer_matches FOR UPDATE` -> Level 4 `accounting_entries ORDER BY id ASC FOR UPDATE`. Verified deadlock-free under `-race` and concurrent barriers.
3. **Request Fingerprinting & Key Hygiene:** `ParseIdempotencyKeyHeader` enforces 1..128 printable ASCII (`0x21..0x7E`), rejects duplicate headers, and immediately SHA-256 hashes keys. `ComputeRequestFingerprint` uses 8-byte big-endian length prefixes over `(METHOD, canonicalPath, canonicalJSON)` with `json.Number` precision and sorted object keys. Server logs contained zero raw idempotency keys (`[PROBE LOG CHECK]`).
4. **PostgreSQL 16 Migration `000028` & RLS Isolation:** Verified directly in PG 16.16 that `public.idempotency_keys` is owned by `family_admin`, has `relrowsecurity = true` and `relforcerowsecurity = true`, grants `SELECT/INSERT/DELETE` only to `family_app` (`UPDATE` denied), denies all privileges to `family_worker`, `family_auth_definer`, `family_queue_definer`, and `PUBLIC`, and uses `idx_idempotency_keys_expires_at` and `idx_categories_family_active` index scans (`[PROBE 10 EXPLAIN]`).
5. **Bank Evidence Immutability & Integer Money:** Bank-backed transactions remain immutable (`family_app` lacks `UPDATE`/`DELETE` on `bank_transactions` and `raw_bank_payloads`; `ValidateSplitInputs` uses `int64` + `analytics.SafeAddInt64`, verified across `1`, `2`, `50`, `51` split boundaries and deferred trigger `trg_split_sum_entries_deferred`).
6. **Transactional `*Tx` Helper Parity:** `categorizer.Service.{CreateRuleTx,UpdateRuleTx,DeleteRuleTx,SetManualCategoryTx}` and `transfermatch.Service.{ConfirmMatchTx,RejectMatchTx,ManualLinkTx}` share exact validation, locking, state-transition, and audit helpers with their public non-Tx counterparts, which now delegate directly to them.

---

## 5. Findings

### `FINDING-4.3-ADV-001` — P2 (Medium, Confirmed): Unbounded Growth of `public.idempotency_keys` (No Scheduled `PurgeExpired` Execution)
- **Location:** [cmd/api/main.go](file:///Volumes/work/work/go/family-finance/cmd/api/main.go#L148-L156), [idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go#L439-L470)
- **Affected Component:** `IdempotencyStore.PurgeExpired` / API & worker runtime
- **Preconditions:** Normal production operation where clients generate unique UUIDv4 `Idempotency-Key` headers per request.
- **Concrete Failure Scenario:** Expired keys are only evicted when a client reuses the exact same `(family_id, user_id, route_key, key_hash)` tuple (`Execute` lines 386–391). Because `PurgeExpired` is never invoked anywhere in `cmd/api/main.go` or `internal/queue`, single-use keys accumulate indefinitely after their 24h TTL expires.
- **Actual Impact:** Unbounded table and index growth on `public.idempotency_keys`, degrading index scan efficiency and storage capacity over time.
- **Evidence:** Repository-wide search for `PurgeExpired` finds definitions only in `internal/api/idempotency.go:439` and test calls in `cmd/api/stage43_integration_test.go:581`. (Also acknowledged in `STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md:261` as deferred to Stage 4.4.)
- **Recommended Remediation:** Wire a periodic bounded background cleanup job (or family-scoped worker task) calling `IdempotencyStore.PurgeExpired` across active families.

---

### `FINDING-4.3-ADV-002` — P2 (Medium, Confirmed): `POST /api/v1/rules` Returns `500 INTERNAL_ERROR` on `match_value` > 255 Chars and Accepts Out-of-Range `priority`
- **Location:** [rules.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/rules.go#L101-L180), [service.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/service.go#L30-L45), [errors.go](file:///Volumes/work/work/go/family-finance/internal/api/errors.go#L167-L184), [v1.yaml](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml#L3311-L3330)
- **Affected Endpoints:** `POST /api/v1/rules`, `PATCH /api/v1/rules/{id}`
- **Preconditions:** Authenticated `owner` or `partner` caller.
- **Concrete Failure Scenario:**
  1. Caller sends `POST /api/v1/rules` with `"match_value"` of 260 characters for `merchant_name_contains`. `ValidateRule` only checks `len(mv) > 255` for `description_regex`, not other rule types. PostgreSQL `match_value VARCHAR(255)` rejects with `SQLSTATE 22001` (`string_data_right_truncation`), which `MapDomainError` does not map, returning HTTP `500 INTERNAL_ERROR`.
  2. Caller sends `"priority": -500` or `"priority": 999999`. `ValidateRule` performs no bounds check on `Priority`, violating OpenAPI `minimum: 1, maximum: 10000`.
- **Actual Impact:** Unhandled `500` on oversized valid-JSON strings and contract breach allowing negative/out-of-range rule priorities.
- **Probe Evidence (`[PROBE 3 Rule Bounds]`):**
  - `priority: -500` -> `201 Created` (`"priority":-500`)
  - `priority: 999999` -> `201 Created` (`"priority":999999`)
  - `len(match_value)=260` -> `500 INTERNAL_ERROR` (`{"status":500,"code":"INTERNAL_ERROR",...}`)
- **Recommended Remediation:** Enforce `len([]rune(mv)) <= 255` (and byte length <= 255 if `VARCHAR(255)` or explicitly bounded) across all rule types and enforce `1 <= Priority <= 10000` (when non-zero on create / always on update) in `ValidateRule` / handlers; map `SQLSTATE 22001` safely in `MapDomainError`.

---

### `FINDING-4.3-ADV-003` — P2 (Medium, Confirmed): OpenAPI `ProblemDetails.code` Enum Omits All Stage 4.3 Error Codes (and Unused `SYSTEM_CATEGORY_IMMUTABLE`)
- **Location:** [v1.yaml](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml#L2001-L2022), [idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go#L35-L44), [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L2436-L2582)
- **Affected Contract:** OpenAPI 3.1 `ProblemDetails` schema and Stage 4.3 error responses
- **Preconditions:** Any client validating error responses against `docs/openapi/v1.yaml`.
- **Concrete Failure Scenario:** Server emits `INVALID_IDEMPOTENCY_KEY`, `IDEMPOTENCY_CONFLICT`, `CATEGORY_ARCHIVED`, `BANK_TRANSACTION_IMMUTABLE`, `CATEGORY_CYCLE`, `CATEGORY_DEPTH_EXCEEDED`, `SPLIT_SUM_MISMATCH`, and `DUPLICATE_KEY`, none of which appear in `ProblemDetails.properties.code.enum` in `docs/openapi/v1.yaml`. Additionally, `CodeSystemCategoryImmutable` (`"SYSTEM_CATEGORY_IMMUTABLE"`) is defined in `idempotency.go:39` but never emitted (`UpdateCategory` and `ArchiveCategory` return `FORBIDDEN`). Minor response status documentation gaps also exist (`400` on UUID path params for `DELETE /rules/{id}`, `DELETE /manual-transactions/{id}`, `DELETE /transactions/entries/{id}/category`, `POST /categories/{id}/archive`, `DELETE /categories/{id}`; `403` on `GET /rules/{id}`).
- **Actual Impact:** Strict OpenAPI schema validators and generated SDK clients fail validation on Stage 4.3 error payloads.
- **Evidence:** Inspected `docs/openapi/v1.yaml:2001-2022` and `internal/api/idempotency.go:35-44`; confirmed runtime emission of `DUPLICATE_KEY` (`[PROBE 8]`) and `CATEGORY_ARCHIVED` (`[PROBE 6]`) and `BANK_TRANSACTION_IMMUTABLE` (`[PROBE2-1]`).
- **Recommended Remediation:** Add all emitted error codes (`DUPLICATE_KEY`, `INVALID_IDEMPOTENCY_KEY`, `IDEMPOTENCY_CONFLICT`, `CATEGORY_ARCHIVED`, `BANK_TRANSACTION_IMMUTABLE`, `CATEGORY_CYCLE`, `CATEGORY_DEPTH_EXCEEDED`, `SPLIT_SUM_MISMATCH`, and either emit or remove `SYSTEM_CATEGORY_IMMUTABLE`) to `ProblemDetails.properties.code.enum` and add missing `400`/`403` response entries.

---

### `FINDING-4.3-ADV-004` — P2 (Medium, Confirmed): Idempotent Replay After `owner -> partner` Role Downgrade Bypasses Resource-Level Ownership Check
- **Location:** [idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go#L318-L392), [mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go#L348-L404)
- **Affected Endpoints:** `POST /api/v1/manual-transactions`, `PUT/DELETE /api/v1/transactions/{id}/splits`, `POST /api/v1/transfers/{id}/confirm`, `POST /api/v1/transfers/{id}/reject`, `POST /api/v1/transfers/manual-link`, `POST /api/v1/rules`
- **Preconditions:** User acts as `owner` on another family member's personal account with an `Idempotency-Key`, is later downgraded to `partner` (still allowed past `RequireRolesMiddleware(RoleOwner, RolePartner)`), and replays the same request within 24 hours.
- **Concrete Failure Scenario:** `IdempotencyStore.Execute` returns the cached `2xx` response before invoking `fn(tx)`, where `CanMutatePersonalResource(p, accountOwnerID)` is checked. Thus the downgraded `partner` receives `201 Created` (`Idempotency-Replayed: true`) instead of `403 FORBIDDEN`. (Note: downgrades to `viewer` or family removal ARE blocked at middleware before `Execute`, and `partner` already has read access to family transactions via `GET /api/v1/transactions`.)
- **Actual Impact:** Cached mutation replay succeeds for a resource the caller is no longer authorized to mutate.
- **Probe Evidence (`[PROBE 2 Owner->Partner Replay]`):**
  - `owner` creates manual tx on `accPartner` (`Idempotency-Key: adv-owner-downgrade`) -> `201`
  - Role updated in `family_members` to `partner`
  - Replay with `adv-owner-downgrade` -> `201` (`Idempotency-Replayed: "true"`)
  - Same request with new key `adv-owner-downgrade-new` -> `403 FORBIDDEN`
- **Recommended Remediation:** Either perform a lightweight pre-replay ownership/resource-authorization hook before returning cached responses in `IdempotencyStore.Execute` (or include effective role / invalidate keys on role downgrade).

---

### `FINDING-4.3-ADV-005` — P2 (Medium, Confirmed): `RemoveTransactionSplitsTx` Copies `classification` from First Row Sorted by Random UUID (`existing[0]`) and Overwrites `payer_user_id`
- **Location:** [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1823-L1933)
- **Affected Endpoint:** `DELETE /api/v1/transactions/{id}/splits`
- **Preconditions:** A posted bank transaction has been split into lines with mixed `classification` values (e.g., one `excluded` line and one `expense` line).
- **Concrete Failure Scenario:** `RemoveTransactionSplitsTx` queries `accounting_entries ... ORDER BY id ASC FOR UPDATE` (line 1831) and copies `existing[0].Classification` (line 1877) onto the single collapsed entry. Because `id` values are random UUIDv4s, if the `excluded` split sorts before the `expense` split, collapsing splits silently converts the entire bank transaction to `classification = 'excluded'`, omitting it from Stage 4.2 expense/cashflow totals. Additionally, line 1905 unconditionally sets `payer_user_id = p.UserID`, overwriting the original payer/account owner when another authorized member (e.g., `owner`) removes splits.
- **Actual Impact:** Non-deterministic classification loss (potential omission of real expenses/income from analytics) and payer attribution mutation when removing mixed splits.
- **Probe Evidence (`[PROBE 7 Splits]`):** Splitting `-100000` purchase into `-40000` (`excluded`) + `-60000` (`expense`) and calling `DELETE /api/v1/transactions/{id}/splits` returned `200` with collapsed entry `classification: "excluded"`.
- **Recommended Remediation:** Derive collapsed `classification` deterministically from `bank_transactions.operation_type` / `account_amount_minor` (or only preserve `excluded` if *all* split lines are `excluded`, otherwise `expense`/`income` based on `accountAmountMinor`), and preserve `accountOwnerID` / consistent payer rather than overwriting with caller `p.UserID`.

---

### `FINDING-4.3-ADV-006` — P3 (Low, Confirmed): `UpdateCategory` Rejects Edits to Active Child Under Archived Parent and Ignores Explicit `null` for `icon`/`color`
- **Location:** [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L2450-L2484)
- **Affected Endpoints:** `PATCH /api/v1/categories/{id}`, `PATCH /api/v1/manual-transactions/{id}`
- **Probe Evidence (`[PROBE 6]`):**
  - Sending `{"icon": null}` to `PATCH /api/v1/categories/{child}` returned `200` with `"icon": "apple"` still set (unlike OpenAPI `type: [string, "null"]`). Same applies to `color: null`, and `user_comment: null` / `payer_user_id: null` in `UpdateManualTransaction`.
  - After archiving `AdvParent`, renaming active `AdvChild` (`{"name":"AdvChildRenamed"}`) without changing `parent_id` returned `409 CATEGORY_ARCHIVED` (`"cannot assign an archived category as parent"`).
- **Recommended Remediation:** Only check `parent.IsArchived` when `parent_id` is actually changing to a non-nil parent, and use `nullableString` / explicit clear flags consistently with OpenAPI nullable fields.

---

### `FINDING-4.3-ADV-007` — P3 (Low, Confirmed): `UpdateManualTransaction`/`DeleteManualTransaction` Check Bank Immutability (`409`) Before Ownership (`403`), and `UpdateManualTransaction` Clears `categorized_by_rule_id`
- **Location:** [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go#L1188-L1197,L1271,L1378-L1385)
- **Affected Endpoints:** `PATCH /api/v1/manual-transactions/{id}`, `DELETE /api/v1/manual-transactions/{id}`
- **Probe Evidence (`[PROBE2-1]`):** `partnerA` attempting `PATCH` or `DELETE` on `ownerA`'s bank-backed `accounting_entries` ID received `409 BANK_TRANSACTION_IMMUTABLE` instead of `403 FORBIDDEN`. Also, `UpdateManualTransaction` hardcodes `categorized_by_rule_id = NULL` on every update even when `category_id` is untouched.
- **Recommended Remediation:** Check `isOwn` (`403`) before checking `BankTransactionID != nil || !IsManual` (`409`), and preserve `categorized_by_rule_id` when `category_id` is unchanged.

---

### `FINDING-4.3-ADV-008` — P3 (Low, Confirmed): Audit Documentation Discrepancies (`HEAD` Status and `Optional` Idempotency Label)
- **Location:** [STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md#L15-L20,L50-L69,L290), [mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go)
- **Evidence:**
  1. Report states Stage 4.3 is uncommitted/unpushed with `HEAD == 9052bd24...`, whereas git `HEAD` is `3f2993d0...` and pushed to `origin/master`.
  2. Report Section 4 labels 9 `PATCH`/`DELETE`/`archive` routes as `Idempotency-Key: Optional`, whereas `[PROBE2-5]` confirms those handlers ignore `Idempotency-Key` even when provided (matching OpenAPI, which only specifies `Idempotency-Key` on the 8 idempotent endpoints).
- **Recommended Remediation:** Update Section 4 table to `Not supported` (or implement optional idempotency on `PATCH`/`DELETE`/`archive` if intended) and correct git status metadata.

---

### Informational Observations (`INFO`)
- **INFO-1:** `public.categories` grants `DELETE` to `family_app` from Migration 000001 (`categories` has `ON DELETE CASCADE` on `parent_id` and `categorization_rules`), though no Stage 4.3 endpoint issues physical `DELETE` on `categories` (`DELETE /api/v1/categories/{id}` performs soft-archival).
- **INFO-2:** Confirming or manually linking a transfer on an already-split bank transaction is allowed and links all split entries non-destructively (`transfer_match_id` set on every split row), preserving analytics exclusion.

---

## 6. Independent Test & Probe Results

| Check / Probe | Method | Outcome | Key Observed Evidence |
|---|---|---|---|
| Full Go suite with `-race` (`go test -race -count=1 -p 1 ./...`) | Live PG16.16 | **PASS** | `20/20` packages pass, zero data races (`cmd/api` 12.7s, `internal/api` 3.5s, `internal/database` 11.5s) |
| Static checks (`go vet ./...`, `git diff --check`, OpenAPI `YAML.safe_load`) | CLI | **PASS** | `go vet` exit 0, `git diff --check` exit 0, `openapi=3.1.0 version=1.3.0-stage4.3 paths=46 schemas=57` |
| PG16 role, RLS, `FORCE RLS`, and grant probes (`pg_probes.sql`) | Isolated PG16 DB | **PASS** | `family_worker`, `family_auth_definer`, `family_queue_definer`, `PUBLIC` denied all on `idempotency_keys`; `family_app` denied `UPDATE` & returns 0 rows without tenant context |
| Expired-key concurrent race (`[PROBE 1]`) | Live `-race` `api_bin` + PG16 | **PASS** | 5 concurrent requests against expired key -> `[201 201 201 201 201]`, 1 fresh + 4 replayed, identical new UUID |
| `owner -> partner` downgrade replay (`[PROBE 2]`) | Live `-race` `api_bin` + PG16 | **FAIL (P2)** | Replay returned `201` (`Idempotency-Replayed: "true"`) while new key returned `403` (`FINDING-4.3-ADV-004`) |
| Rule priority bounds & 260-char `match_value` (`[PROBE 3]`) | Live `-race` `api_bin` + PG16 | **FAIL (P2)** | `priority=-500`/`999999` -> `201`; `len(match_value)=260` -> `500 INTERNAL_ERROR` (`FINDING-4.3-ADV-002`) |
| Idempotency insert failure rollback (`[PROBE 4]`) | Live `-race` `api_bin` + PG16 trigger | **PASS** | Trigger error on `idempotency_keys` -> `500`, `accounting_entries` count stayed `0` |
| Audit insert failure rollback (`[PROBE 5]`) | Live `-race` `api_bin` + PG16 trigger | **PASS** | Trigger error on `audit_logs` -> `500`, `accounting_entries` & `idempotency_keys` counts stayed `0` |
| Category `null` clear & archived parent child rename (`[PROBE 6]`) | Live `-race` `api_bin` + PG16 | **FAIL (P3)** | `icon: null` ignored; renaming active child under archived parent -> `409` (`FINDING-4.3-ADV-006`) |
| Split bounds (`1, 50, 51`) & mixed-class remove (`[PROBE 7]`) | Live `-race` `api_bin` + PG16 | **CONDITIONAL (P2)** | `1->422`, `50->200`, `51->422`; mixed `excluded`+`expense` collapsed to `excluded` (`FINDING-4.3-ADV-005`) |
| Strict JSON, oversized body, CT, bad UUID (`[PROBE 8]`) | Live `-race` `api_bin` | **PASS** | Unknown->`400`, dup->`400`, trailing->`400`, `text/plain`->`415`, >1MiB->`413`, bad UUID->`400` |
| Partner `PATCH`/`DELETE` on owner bank entry (`[PROBE2-1]`) | Live `-race` `api_bin` + PG16 | **FAIL (P3)** | Returned `409 BANK_TRANSACTION_IMMUTABLE` instead of `403 FORBIDDEN` (`FINDING-4.3-ADV-007`) |
| Transfer confirm vs reject barrier & cross-owner link (`[PROBE 9]`, `[PROBE2-2]`) | Live `-race` `api_bin` + PG16 | **PASS** | Confirm/reject barrier `200/200`, zero deadlocks; partner cross-owner manual-link `403`, owner `201` |
| Replay audit-log deduplication (`[PROBE2-3]`) | Live `-race` `api_bin` + PG16 | **PASS** | Replay returns `201` (`Idempotency-Replayed: "true"`), `audit_logs` count remained `1` |
| PG16 `EXPLAIN` index plan check (`[PROBE 10]`) | Isolated PG16 DB | **PASS** | Verified `Index Scan` on `idx_idempotency_keys_expires_at` and `Index Only Scan` on `idx_categories_family_active` |
| API logs raw `Idempotency-Key` leak check | Live `-race` `api_bin` logs | **PASS** | Zero occurrences of test raw keys in server logs |
| `0 -> 28 -> 0 -> 28` & `27 -> 28 -> 27 -> 28` migration cycles | `internal/database` tests | **PASS** | Verified via `go test -race ./internal/database` (`TestMigrations_Up_Down_Up`, `TestMigration000028_Stage43IdempotencyAndCategoryArchive`) |

---

## 7. Residual Risks & Not Verified Items

1. **Multi-Instance Network Partition / Process `SIGKILL` Mid-Commit:** Simulated via independent HTTP clients and DB triggers; true mid-TCP-FIN / `SIGKILL` during `tx.Commit` against a remote PostgreSQL socket was not hardware-fault-injected (behavior relies on PostgreSQL ACID commit/rollback semantics).
2. **Long-Term Storage Growth:** Until `FINDING-4.3-ADV-001` (`PurgeExpired` scheduling) is implemented, `public.idempotency_keys` will grow monotonically in production.
3. **Shared `family_app` GUC Model:** Inherits the documented `LIMITATION-6B22-004` architectural boundary (`app.current_family_id` / `app.current_user_id` transaction-local GUCs).

---

## 8. Final Verdict & Prioritized Remediation Plan

**Final Verdict:** **`CONDITIONAL PASS`** — Zero P0/P1 findings; 5 P2 and 3 P3 findings documented for follow-up remediation.

### Prioritized Remediation Plan
1. **(P2) `FINDING-4.3-ADV-002`:** Add `match_value` length (`<= 255`) and `priority` (`1..10000`) validation in `categorizer.ValidateRule` and map `SQLSTATE 22001` in `MapDomainError`.
2. **(P2) `FINDING-4.3-ADV-003`:** Update `docs/openapi/v1.yaml` `ProblemDetails.code` enum (and missing `400`/`403` path responses) to match all emitted Stage 4.3 error codes; resolve unused `SYSTEM_CATEGORY_IMMUTABLE`.
3. **(P2) `FINDING-4.3-ADV-005`:** Make collapsed `classification` and `payer_user_id` in `MutationService.RemoveTransactionSplitsTx` deterministic (do not pick `existing[0]` ordered by random UUID).
4. **(P2) `FINDING-4.3-ADV-004`:** Re-verify resource-level ownership (`CanMutatePersonalResource`) or invalidate/scope replay when an `owner` is downgraded to `partner`.
5. **(P2) `FINDING-4.3-ADV-001`:** Schedule `IdempotencyStore.PurgeExpired` periodically across families (e.g., Stage 4.4 worker task).
6. **(P3) `FINDING-4.3-ADV-006`, `007`, `008`:** Allow renaming active child categories under archived parents, handle explicit JSON `null` consistently on nullable patch fields, enforce `403` before `409` on bank-backed manual-endpoint probes, preserve `categorized_by_rule_id` on manual-tx updates, and correct Stage 4.3 report metadata.

---

## 9. Post-Audit P2 Remediation Status & Cross-Reference

All five confirmed P2 findings (`FINDING-4.3-ADV-001` through `FINDING-4.3-ADV-005`) have been implemented and verified against PostgreSQL `16.16` and Go `-race` tests as documented in [STAGE_4_3_P2_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_P2_REMEDIATION_REPORT.md):

| Finding | Severity | Post-Audit Status | Primary Remediation Artifact(s) |
| :--- | :--- | :--- | :--- |
| `FINDING-4.3-ADV-001` | P2 | **Verified RESOLVED (`PASS` in Second Audit)** | [000029](file:///Volumes/work/work/go/family-finance/migrations/000029_stage4_3_p2_remediation.up.sql), [idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go), [main.go](file:///Volumes/work/work/go/family-finance/cmd/api/main.go), [pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go) |
| `FINDING-4.3-ADV-002` | P2 | **Verified RESOLVED (`PASS` in Second Audit)** | [service.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/service.go), [errors.go](file:///Volumes/work/work/go/family-finance/internal/api/errors.go), [mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go), [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go) |
| `FINDING-4.3-ADV-003` | P2 | **Verified RESOLVED (`PASS` in Second Audit)** | [idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go), [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go), [v1.yaml](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml), [openapi_test.go](file:///Volumes/work/work/go/family-finance/internal/api/openapi_test.go) |
| `FINDING-4.3-ADV-004` | P2 | **Verified RESOLVED (`PASS` in Second Audit)** | [idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go), [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go), [mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go) |
| `FINDING-4.3-ADV-005` | P2 | **Verified RESOLVED (`PASS` in Second Audit)** | [000029](file:///Volumes/work/work/go/family-finance/migrations/000029_stage4_3_p2_remediation.up.sql), [pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go), [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go) |
| `FINDING-4.3-ADV-006` | P3 | **Remediated in Stage 4.4 — Pending Audit** | [mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go), [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go), [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md) |
| `FINDING-4.3-ADV-007` | P3 | **Remediated in Stage 4.4 — Pending Audit** | [mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go), [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md) |
| `FINDING-4.3-ADV-008` | P3 | **Remediated in Stage 4.4 — Pending Audit** | [STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_3_FINANCIAL_MUTATIONS_AND_IDEMPOTENCY.md), [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md) |

**Note:** Original audit findings and `CONDITIONAL PASS` verdict in Sections 1–8 remain preserved above. Stage 4.3 P2 (`3395c26c43ff4dd12004b5e46267e729e0b7d319`) passed the second independent audit; Stage 4.4 P3 (`ADV-006`–`ADV-008`) awaits independent audit before final closure.
