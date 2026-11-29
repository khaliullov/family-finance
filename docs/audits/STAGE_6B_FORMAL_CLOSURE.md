# Stage 6B — Formal Closure & Final Acceptance Record

**Verdict:** `STAGE 6B FORMALLY CLOSED`  
**Closure Stage:** Stage 6B.25 (Formal Closure, Final Evidence Verification & Next-Stage Readiness)  
**Date:** 2026-11-29  
**Repository:** `github.com/khaliullov/family-finance`  
**Branch:** `master`  
**Verified Code Baseline Commit:** `c3f839c7baef46e5a36392f6695a090737cac610`  
**Fingerprint Compatibility Baseline:** `41891c3e6406663624176b5d9ffaa76dbabadf02`  
**Database Engine & Schema Version:** PostgreSQL `16.16`, Migration version `25` (`dirty = false`)

> **Evidence Epistemology Notice:** Throughout this document, facts independently re-verified during Stage 6B.25 against the live repository, PostgreSQL 16.16 instance, and primary conversation execution logs are explicitly separated from findings verified during the Stage 6B.24 independent acceptance audit, accepted architectural boundaries, and residual operational risks.

---

## 1. Stage 6B Scope and High-Level Summary

Stage 6B implemented and iteratively hardened the generic file-based statement ingestion, review, approval, deduplication, lifecycle transition, and double-entry ledger promotion subsystem (`internal/statement`), alongside cross-package concurrency safety with live bank synchronization (`internal/transaction`) and least-privilege PostgreSQL 16 database enforcement (`migrations/000013`–`000025`, `internal/database`).

Key financial and security guarantees established across Stage 6B:
- **Two-layer immutable ledger preservation:** Statement staging (`staged_bank_transactions`) never mutates `bank_transactions` or `accounting_entries` until explicit batch approval and promotion.
- **Unforgeable, DB-enforced manual lifecycle overrides:** Manual settlement (`apply_settlement`) and release (`release_pending`) overrides are stored in `public.staged_lifecycle_overrides`, bound to per-row revision (`staged_row_revision`), `batch_revision`, and SHA-256 identity digests (`staged_identity_digest`, `target_identity_digest`), enforced by `SECURITY DEFINER` routines and database triggers, and consumed atomically on promotion.
- **Multi-row override support per batch:** Approving and promoting multiple manual lifecycle overrides in a single import batch works without invalidating sibling overrides via per-row `row_revision` tracking.
- **Strict MCC provenance & currency-aware settlement bounds:** Automated settlement matching enforces integer-only, overflow-safe, ISO 4217 currency-specific tolerance caps and requires authoritative, valid ISO 18245 MCC provenance before granting tipping/gratuity headroom.
- **Global canonical account lock ordering:** All multi-account mutating paths (`PromoteBatch`, `ApproveBatch`, `CancelBatch`, `UpdateStagedRow`, `IngestBatch`, `SyncConnection`) acquire locks on `public.accounts` in canonical `ORDER BY id ASC FOR UPDATE` order, eliminating AB-BA PostgreSQL deadlocks (`40P01`).
- **Null-safe primary card synchronization:** `SyncConnection` safely clears pre-existing primary flags on manual cards (`external_id IS NULL`) using `IS DISTINCT FROM` without violating `uq_cards_one_primary_per_account`.
- **Byte-identical fingerprint compatibility:** `CanonicalizeDescription` and `ComputeImportFingerprint` remain byte-for-byte identical to baseline commit `41891c3e6406663624176b5d9ffaa76dbabadf02`, preserving deduplication continuity for previously imported historical statements.

---

## 2. Verified Baseline Commit and Branch

Independently verified in Stage 6B.25 prior to writing this closure record:

| Property | Verified Value |
| :--- | :--- |
| Repository | `github.com/khaliullov/family-finance` |
| Branch | `master` |
| Code Baseline `HEAD` | `c3f839c7baef46e5a36392f6695a090737cac610` |
| Remote Tracking (`origin/master`, `origin/HEAD`) | `c3f839c7baef46e5a36392f6695a090737cac610` (`HEAD == origin/master == origin/HEAD`) |
| Working Tree Before Closure Doc | Clean (`git status --short` empty; `git diff --check` exit 0) |
| Fingerprint Compatibility Baseline | `41891c3e6406663624176b5d9ffaa76dbabadf02` (reachable; `CanonicalizeDescription` & `ComputeImportFingerprint` byte-identical) |
| PostgreSQL Engine | `PostgreSQL 16.16 on aarch64-unknown-linux-musl` (`shared-postgres`) |
| Applied Migration Version | `25`, `dirty = false` (`50` tracked files in `migrations/`: `000001`–`000025` up/down) |
| PostgreSQL Roles (`family_%`) | 6 non-superuser, `NOBYPASSRLS` roles (`family_admin`, `family_app`, `family_auth_definer`, `family_auth_verifier`, `family_queue_definer`, `family_worker`) |

---

## 3. Audit and Remediation Timeline

| Stage | Commit / Reference | Type | Outcome / Summary |
| :--- | :--- | :--- | :--- |
| **Stage 6B.2 – 6B.10** | `6486f1d` .. `41891c3` | Build & Iterative Audits | Implemented statement ingestion, review, approval, and ledger promotion (`docs/statement_ingestion.md`); established fingerprint compatibility baseline at `41891c3e6406663624176b5d9ffaa76dbabadf02`. |
| **Stage 6B.11 – 6B.19** | `740212b` .. `cf152f5` | Iterative Audits & Remediations | Hardened Unicode normalization, `external_id` disambiguation, audit snapshots (Migrations `000021`–`000022`), atomic account-locked lifecycle (Migration `000023`), and cross-package lock ordering. |
| **Stage 6B.20** | Baseline `cf152f5c12d37a7366eae4bcb1b3b25952e4bb1b` | Independent Acceptance Audit | Identified 4 findings: `FINDING-6B20-001` (HIGH, forgeable/replayable manual override), `FINDING-6B20-002` (HIGH, `SyncConnection` vs `IngestBatch` AB-BA deadlock), `FINDING-6B20-003` (MEDIUM, wide settlement tolerances), `FINDING-6B20-004` (MEDIUM, loss of Unicode decimal digits). |
| **Stage 6B.21** | `e049efce09f868c3d6c919d1b62eac16dcf654ac` | Remediation (Migration `000024`) | Remediated all 4 Stage 6B.20 findings (`staged_lifecycle_overrides`, global account lock ordering, conservative settlement tolerances, Unicode decimal digit preservation). |
| **Stage 6B.22** | Baseline `e049efce09f868c3d6c919d1b62eac16dcf654ac` | Independent Acceptance Audit | Verdict: `PASS WITH LIMITATIONS`. Confirmed all 4 Stage 6B.20 findings closed; surfaced 4 actionable limitations (`LIMITATION-6B22-001`, `-002`, `-003`, `-005`) and 2 accepted boundaries (`LIMITATION-6B22-004`, `-006`). |
| **Stage 6B.23** | `c3f839c7baef46e5a36392f6695a090737cac610` | Targeted Remediation (Migration `000025`) | Remediated all 4 actionable Stage 6B.22 limitations (9 files changed, `+2604 / -93`). |
| **Stage 6B.24** | Baseline `c3f839c7baef46e5a36392f6695a090737cac610` | Independent Final Acceptance Audit | Verdict: `PASS`. Verified multi-row overrides, MCC provenance, currency-aware caps, null-safe card sync, barrier concurrency, migration `0->24->25->24->25`, and fingerprint compatibility. |
| **Stage 6B.25** | Baseline `c3f839c7baef46e5a36392f6695a090737cac610` | Formal Closure & Evidence Verification | Independently re-verified baseline, tests, race detector, PG16 catalog, fingerprint compatibility, and primary logs for the Stage 6B.24 exit-code-1 probe. **Verdict: `STAGE 6B FORMALLY CLOSED`.** |

---

## 4. Closed Stage 6B.22 Limitations

All four actionable limitations from Stage 6B.22 were remediated in commit `c3f839c7baef46e5a36392f6695a090737cac610`, independently accepted in Stage 6B.24, and re-verified via permanent tests and catalog inspection in Stage 6B.25:

| ID | Summary | Remediation & Code/Schema Evidence | Verification Tests | Status |
| :--- | :--- | :--- | :--- | :--- |
| **LIMITATION-6B22-001** | Multiple lifecycle overrides in a single batch invalidated each other because overrides were bound only to batch-wide `batch_revision`. | Added `staged_bank_transactions.row_revision` (`NOT NULL DEFAULT 1`) and `staged_lifecycle_overrides.staged_row_revision` in `migrations/000025_per_row_multi_override_support.up.sql`; added `trg_staged_tx_row_revision_guard` and updated `trg_staged_tx_invalidate_lifecycle_override` so editing row B does not invalidate row A's override while editing row A still revokes row A's override and revokes batch approval. Updated `computeStagedRowIdentityDigest`, `UpdateStagedRow`, and `consumeDBStagedLifecycleOverride` in `internal/statement/service.go`. | `TestStage6B23_Limitation001_PerRowMultiOverrideLifecycle` (`internal/statement/stage6b23_remediation_test.go:23`), `TestStage6B21_Finding001_UnforgeableManualLifecycleOverride` (`internal/statement/stage6b21_remediation_test.go:24`), `TestMigration000025_PerRowMultiOverrideSupport` (`internal/database/migration_test.go:4295`) | **CLOSED** |
| **LIMITATION-6B22-002** | Staged CSV MCC could enable tipping tolerance on an existing hold lacking an authoritative MCC, or contradictory/non-tipping MCC pairs (`7011`, `7512`) could receive tipping headroom. | Narrowed `tippingEligibleMCCs` in `internal/statement/dedup.go:1416` to `{4121, 5811, 5812, 5813, 5814}` (removed `7011` lodging and `7512` car rental). Enforced `isValidISO18245MCC` (`1..9999`) and `isTippingEligibleMCCPair` (`internal/statement/dedup.go:1424-1445`): existing `bank_transactions.mcc` must be present, valid, and tipping-eligible; if staged MCC is present, it must also be valid and tipping-eligible (contradictory/non-tipping staged MCC falls back to conservative non-tipping bounds). | `TestStage6B23_Limitation002_MCCProvenanceAndCompatibility` (`internal/statement/stage6b23_remediation_test.go:456`) | **CLOSED** |
| **LIMITATION-6B22-003** | Settlement absolute minor-unit caps were currency-agnostic (`RUB`-calibrated minor units applied uniformly across currencies). | Introduced explicit `CurrencySettlementPolicy` map (`currencySettlementPolicies`, `lookupCurrencySettlementPolicy`, `isSettlementAmountWithinBounds` in `internal/statement/dedup.go:1333-1600`) covering `RUB`, `USD`, `EUR`, `GBP`, `KZT`, and `JPY` with currency-calibrated integer minor-unit caps and fail-closed fallback (exact match only, 0 variance) for unsupported/unknown currencies. | `TestStage6B23_Limitation003_CurrencyAwareSettlementCaps` (`internal/statement/stage6b23_remediation_test.go:582`), `TestStage6B21_Finding003_ConservativeSettlementBounds` (`internal/statement/stage6b21_remediation_test.go:741`) | **CLOSED** |
| **LIMITATION-6B22-005** | `SyncConnection` used `external_id <> $3` when demoting previous primary cards, failing to match manual cards with `external_id IS NULL` under SQL three-valued logic and triggering `uq_cards_one_primary_per_account` (`23505`). | Replaced predicate in `internal/transaction/service.go:459` with `external_id IS DISTINCT FROM $3`, keeping updates within canonical account locking (`ORDER BY accounts.id ASC FOR UPDATE`). | `TestStage6B23_Limitation005_SyncConnectionNullExternalIDPrimaryCard` (`internal/transaction/stage6b23_card_sync_test.go:47`) | **CLOSED** |

---

## 5. Accepted Architectural Boundaries

The following two boundaries were explicitly evaluated in Stage 6B.22 and Stage 6B.24 and are **formally accepted** as intentional architectural boundaries rather than open defects:

1. **`LIMITATION-6B22-004` — Shared `family_app` Session GUC Trust Boundary**
   - **Description:** PostgreSQL RLS and `SECURITY DEFINER` routines rely on the application server role (`family_app`) faithfully setting transaction-local session GUCs (`app.current_family_id`, `app.current_user_id`) via `database.WithFamilyTx` / `database.WithFamilyUserTx`. Any principal with direct SQL execution privileges as `family_app` can invoke `set_config` within their own transaction.
   - **Why Accepted:** This is the standard PostgreSQL multi-tenant RLS trust boundary for application-pooled connections. `family_app` is non-superuser, `NOBYPASSRLS`, has no direct table-write bypass for protected override/audit tables, and is not exposed to untrusted end users. Defense-in-depth depends on application authentication/authorization middleware (`internal/auth/middleware.go`) and keeping DB credentials strictly inside the backend trust boundary.

2. **`LIMITATION-6B22-006` — Single-Rune Standalone Digit Filtering in Merchant Normalization**
   - **Description:** In `internal/statement/dedup.go`, merchant token normalization preserves multi-digit and Unicode decimal digit tokens (remediating `FINDING-6B20-004`, verified by `TestStage6B21_Finding004_UnicodeDecimalDigitsPreserved`), while single-rune tokens (including isolated single digits) remain filtered in fuzzy merchant-similarity tokenization.
   - **Why Accepted:** Fuzzy merchant matching is intentionally conservative and bounded by amount, date window, currency, and exact identity guards; persisted import fingerprints (`CanonicalizeDescription` / `ComputeImportFingerprint`) are completely separate and retain full byte-level compatibility with `41891c3e6406663624176b5d9ffaa76dbabadf02`.

---

## 6. Security and Financial Integrity Conclusions

- **Tenant & Role Isolation:** Verified live in PostgreSQL `16.16` that all 6 `family_%` roles have `rolsuper = false` and `rolbypassrls = false`. All inspected tenant tables (`accounts`, `bank_transactions`, `cards`, `staged_bank_transactions`, `staged_lifecycle_overrides`, `statement_import_batches`) have both `relrowsecurity = true` and `relforcerowsecurity = true`.
- **Override Integrity & Non-Replay:** `public.staged_lifecycle_overrides` enforces at most one active (unconsumed, unrevoked) override per staged row via partial unique index `uq_slo_one_active_per_staged_row` (`WHERE consumed_at IS NULL AND revoked_at IS NULL`). Overrides are bound to `(batch_revision, staged_row_revision, staged_identity_digest, target_identity_digest)` and atomically consumed during promotion.
- **Immutability & Append-Only Evidence:** Verified live triggers on `bank_transactions` (`trg_bank_tx_immutable`, `trg_bank_tx_no_delete`, `trg_bank_tx_split_integrity_deferred`, `trg_immutability_bank_transactions`, `trg_immutability_bank_tx_card_mask`) and on statement staging/batch tables (`trg_statement_batch_capture_pre_mutation_state`, `trg_statement_batch_lifecycle`, `trg_staged_tx_invalidate_lifecycle_override`, `trg_staged_tx_lifecycle`, `trg_staged_tx_preserve_cancellation_decisions`, `trg_staged_tx_row_revision_guard`).
- **Monetary Determinism:** Zero floating-point arithmetic is used in settlement tolerance calculations (`isSettlementAmountWithinBounds` uses overflow-safe `int64` arithmetic) or monetary domain types (`internal/domain/money.go`).
- **Fingerprint Backwards Compatibility:** Independently verified via exact AST/source extraction against `41891c3e6406663624176b5d9ffaa76dbabadf02`: both `CanonicalizeDescription` and `ComputeImportFingerprint` in `internal/statement/dedup.go` are **100% byte-identical**.

---

## 7. Concurrency and Lock-Ordering Conclusions

- **Canonical Account Lock Ordering:** Cross-package mutating transactions (`internal/statement` batch lifecycle and `internal/transaction` `IngestBatch` / `SyncConnection`) acquire row locks on `public.accounts` in ascending UUID order (`ORDER BY id ASC FOR UPDATE`) prior to mutating child rows (`cards`, `bank_transactions`, `staged_bank_transactions`, `staged_lifecycle_overrides`).
- **Race Detector Verification:** Independently re-verified in Stage 6B.25 with `go test -race -count=1 -p 1 ./internal/statement/... ./internal/database/... ./internal/transaction/... ./internal/account/...` — **exit code `0`**, zero data races, zero deadlocks (`40P01`).
- **Barrier & Multi-Connection Probes (Stage 6B.24):** Stage 6B.24 additionally executed temporary adversarial barrier concurrency probes (`UpdateStagedRow` vs `PromoteBatch`, `ApproveBatch` vs `UpdateStagedRow`, and multi-connection concurrent `SyncConnection` card upserts) under `-race`, confirming 0 deadlocks and 0 unique constraint violations (see Section 10 for the primary log trace).

---

## 8. Migration and Rollback Conclusions

- **Migration Completeness:** All 50 migration files (`000001` through `000025`, `.up.sql` and `.down.sql`) are tracked in Git (`git ls-files migrations/ | wc -l` = `50`). Historical migrations `000001`–`000024` were not rewritten.
- **Live Schema State:** `family_finance_migration_test` in PostgreSQL `16.16` is at version `25`, `dirty = false`.
- **Upgrade / Downgrade / Re-Upgrade Verification:**
  - Independently executed in Stage 6B.25 via `go test -count=1 -p 1 ./internal/database/...` (exit `0`, `7.469s`) and `-race` (`9.632s`), which runs `TestMigrations_Up_Down_Up` across the full `0 -> 25 -> 0 -> 25` cycle and `TestMigration000025_PerRowMultiOverrideSupport` (v24 -> v25 upgrade, v25 -> v24 downgrade, and v24 -> v25 re-upgrade with state preservation).
  - Previously verified in Stage 6B.24 on a fresh disposable PostgreSQL 16 database (`0 -> 24 -> 25 -> 24 -> 25`), which was removed after the audit (confirmed `0` leftover `ff_*` databases in `pg_database`).

---

## 9. Verification Commands and Actual Outcomes

### Stage 6B.25 Independent Final Verification (Re-executed on `c3f839c7baef46e5a36392f6695a090737cac610`)

| Check | Exact Command | Actual Outcome | Exit Code |
| :--- | :--- | :--- | :---: |
| Git Branch & HEAD | `git branch --show-current && git rev-parse HEAD origin/master origin/HEAD` | `master`, all 3 refs = `c3f839c7baef46e5a36392f6695a090737cac610` | `0` |
| Formatting | `test -z "$(gofmt -l .)"` | Clean (0 unformatted files) | `0` |
| Diff Hygiene | `git diff --check` | Clean (0 whitespace/conflict issues) | `0` |
| Static Analysis | `go vet ./...` | Clean (0 warnings/errors) | `0` |
| Package Inventory | `go list ./...` | **15 Go packages** (all 15 have test files)¹ | `0` |
| Full Test Suite | `go test -count=1 -p 1 ./...` | **15/15 packages PASS** (`cmd/api` 1.425s, `internal/account` 0.792s, `internal/auth` 2.414s, `internal/connector` 0.356s, `.../fixture` 0.357s, `.../mock` 0.352s, `.../tbank` 0.419s, `.../tbank/personal` 0.504s, `internal/crypto` 0.430s, `internal/database` 7.469s, `internal/domain` 0.369s, `internal/queue` 1.147s, `internal/statement` 9.026s, `internal/telegram` 0.373s, `internal/transaction` 6.242s) | `0` |
| Critical Race Suite | `go test -race -count=1 -p 1 ./internal/statement/... ./internal/database/... ./internal/transaction/... ./internal/account/...` | **4/4 critical packages PASS** (`statement` 13.562s, `database` 9.632s, `transaction` 9.853s, `account` 2.278s) | `0` |
| Fingerprint Compatibility | Python extraction comparing `41891c3e6406663624176b5d9ffaa76dbabadf02` vs `HEAD` | `CanonicalizeDescription`: `byte_identical=True`; `ComputeImportFingerprint`: `byte_identical=True` | `0` |
| PG16 Catalog & Hygiene | `psql` checks on `shared-postgres` | PG `16.16`, `schema_migrations = (25, f)`, 6 `family_%` roles (`NOBYPASSRLS`), RLS+FORCE RLS verified, 11 expected triggers present, 0 temporary `ff_*` DBs, 0 `z_*` temp files | `0` |

> **¹ Precision Note on Package Count:** The Stage 6B.24 summary informally stated "All 16 packages passed." Independent verification via `go list ./...` in Stage 6B.25 confirms this repository contains **15 Go packages** (single module `go.mod`), and **15/15 packages** have tests and pass (`ok`). No packages were skipped or omitted.

---

## 10. Investigation of the Stage 6B.24 Exit-Code-1 Command

During Stage 6B.24, one shell invocation titled `"Run independent Stage 6B.24 barrier concurrency and multi-connection probes with race detector"` exited with status `1`. In Stage 6B.25, primary execution records were inspected directly from the conversation execution log (`transcript_full.jsonl`, lines `13677`–`13681`, `step_index` `13694`–`13698`):

1. **Exact Command Executed (`2026-11-29T11:33:09+03:00` – `11:33:20+03:00`):**
   - A temporary `set -e` audit script created two disposable test files:
     - `internal/statement/z_s6b24_barrier_audit_test.go` (`TestStage6B24_BarrierAudit_ApproveUpdatePromote`)
     - `internal/transaction/z_s6b24_multiconn_cards_audit_test.go` (`TestStage6B24_MultiConnectionConcurrentCardSync`)
   - Protected by `trap 'rm -f ...' EXIT` and ran both under `go test -v -race -count=1`.
2. **Exact Output & Failure Point:**
   - Probe 1 (`TestStage6B24_BarrierAudit_ApproveUpdatePromote`): **PASSED** (`1.55s`, `ok github.com/khaliullov/family-finance/internal/statement 3.762s`; `UpdateStagedRow vs PromoteBatch (15 rounds): promoted=5 updated=10 deadlocks=0`; `ApproveBatch_Vs_UpdateStagedRow_15Rounds`: PASS `0.72s`).
   - Probe 2 (`TestStage6B24_MultiConnectionConcurrentCardSync`): **FAILED** (`0.07s`, script exit code `1`) with exact error:
     ```
     z_s6b24_multiconn_cards_audit_test.go:52: ERROR: null value in column "name" of relation "bank_connections" violates not-null constraint (SQLSTATE 23502)
     ```
3. **Root Cause Classification:**
   - **Benign temporary audit probe fixture bug (test setup SQL omission).** The ad-hoc fixture seed `INSERT INTO public.bank_connections (...)` inside the temporary probe omitted the required `NOT NULL` column `name` when inserting `conn2`.
   - It was **NOT** a production code defect, **NOT** a race detector failure, **NOT** a deadlock (`40P01`), **NOT** a unique constraint violation (`23505`), **NOT** a financial/security assertion failure, and **NOT** a test timeout.
4. **Immediate Re-Execution on Identical Commit (`c3f839c7baef46e5a36392f6695a090737cac610`):**
   - At `2026-11-29T11:33:37+03:00` – `11:33:42+03:00` (`step_index` `13697`–`13698`), the probe was immediately re-run with `name` added to the fixture `INSERT`:
     `go test -v -race -count=1 ./internal/transaction -run TestStage6B24_MultiConnectionConcurrentCardSync`
   - Outcome: **PASS** (`0.12s`, `ok github.com/khaliullov/family-finance/internal/transaction 2.012s`, exit code `0`), followed by `trap` cleanup removing the temporary file.
5. **Impact on Stage 6B.24 `PASS` Verdict:**
   - **None.** Both probes passed under `-race` on exact commit `c3f839c7baef46e5a36392f6695a090737cac610`, no permanent tests were skipped or masked, and all temporary files were cleanly deleted.

---

## 11. Residual Risks and Monitoring Recommendations

While Stage 6B meets all closure criteria, the following realistic operational risks remain and should be tracked in future stages:

1. **Currency Policy Maintenance (`internal/statement/dedup.go`):**
   - `currencySettlementPolicies` currently covers `RUB`, `USD`, `EUR`, `GBP`, `KZT`, and `JPY`. Other ISO 4217 currencies safely fail closed to exact-match-only settlement (zero tolerance), which protects financial integrity but may require manual override review for legitimate FX/tipping drift if new currencies are onboarded.
   - *Recommendation:* Monitor manual override frequency by currency; extend `currencySettlementPolicies` only with unit tests and conservative integer caps when onboarding new currencies.
2. **Application Trust Boundary for `family_app` (`LIMITATION-6B22-004`):**
   - Multi-tenant RLS isolation depends on `family_app` credentials remaining strictly restricted to trusted backend processes and every tenant query flowing through `WithFamilyTx` / `WithFamilyUserTx`.
   - *Recommendation:* Keep `ValidatePoolSecurity` / `ValidateWorkerPoolSecurity` mandatory at startup, enforce least-privilege network access to PostgreSQL, and never grant ad-hoc SQL access via `family_app`.
3. **Production Statement Format Expansion:**
   - Currently `tbank_csv_v1` is the primary statement parser profile. Adding Alfa-Bank / Sberbank / generic CSV/XLSX parsers in future stages must preserve `CanonicalizeDescription` / `ComputeImportFingerprint` semantics, ISO 18245 MCC validation, and zero-float parsing.
   - *Recommendation:* Add parser conformance tests verifying zero-float `int64` minor-unit parsing and fingerprint stability for every new format profile.
4. **Operational Telemetry on Lock Contention & Override Usage:**
   - Concurrency correctness is proven under `-race` and barrier tests, but production workloads may exhibit lock wait latency when concurrent statement promotions and bank syncs target the same account.
   - *Recommendation:* Track PostgreSQL `deadlocks`, lock wait durations, and `staged_lifecycle_overrides` creation/revocation/consumption rates in Stage 4+ observability.

---

## 12. Explicit Final Verdict

**`STAGE 6B FORMALLY CLOSED`**

All Stage 6B financial integrity, security, concurrency, deduplication, migration, and backward-compatibility requirements are verified against commit `c3f839c7baef46e5a36392f6695a090737cac610` on `master` with PostgreSQL `16.16` at migration version `25` (`dirty = false`). Zero blocking findings remain.

---

## 13. Next-Stage Readiness Statement

The repository is **ready to advance to the next planned stage** (e.g., **Stage 3** Categorization Engine & Conservative Transfer Matcher, **Stage 4** Analytics Engine / Two-Layer REST API / Deployment, or **Stage 0B** additional statement parsers / bank connectors per `docs/backlog.md`).

**Non-Regression Guardrails for Next Stages:**
- Do **not** alter `CanonicalizeDescription` or `ComputeImportFingerprint` semantics without an explicit fingerprint migration plan.
- Do **not** modify historical migrations `000001`–`000025`; all schema evolution must use migration `000026+` with reversible `.down.sql` and full `up -> down -> up` test coverage.
- Preserve canonical `ORDER BY accounts.id ASC FOR UPDATE` locking whenever introducing new multi-account database write paths.
- Keep `go test -count=1 -p 1 ./...` and critical-package `-race` suites green as blocking gates for all subsequent changes.
