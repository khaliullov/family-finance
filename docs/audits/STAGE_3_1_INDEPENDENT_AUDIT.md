# Stage 3.1 — Independent Adversarial Audit & Remediation Report

**Final Verdict:** `PASS AFTER REMEDIATION — STAGE 3 READY FOR STAGE 4`  
**Date:** 2026-11-29  
**Repository:** `github.com/khaliullov/family-finance`  
**Branch:** `master`  
**Audited Baseline Commit (`HEAD`):** `a49ab0b9180793a321aa7031a507cd5778f2c0ce` (Stage 3.0 commit atop Stage 6B closure doc `c6ca1eb664210f94c8199bf885f5f2eff4515537` and Stage 6B code baseline `c3f839c7baef46e5a36392f6695a090737cac610`)  
**Fingerprint Compatibility Baseline:** `41891c3e6406663624176b5d9ffaa76dbabadf02`  
**PostgreSQL Version & Final Migration State:** `PostgreSQL 16.16`, Migration version `27` (`dirty = false`)

> **Historical Evidence Notice:** [STAGE_6B_FORMAL_CLOSURE.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_6B_FORMAL_CLOSURE.md) and [STAGE_3_VERIFICATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_3_VERIFICATION_REPORT.md) were preserved untouched as historical records. Because Migration `000026` was already committed in `a49ab0b9180793a321aa7031a507cd5778f2c0ce`, all database-layer remediations were implemented in sequential reversible Migration `000027`.

---

## 1. Independent Audit Coverage Matrix

| Area | Classification | Primary Evidence |
| :--- | :--- | :--- |
| Baseline, Git state, historical migrations `000001`–`000026` | **Independently verified** | `git rev-parse`, `git diff`, PG16 catalog queries |
| Categorization rule precedence, conflict tie-breaking, concurrency | **Verified after remediation** | `engine_test.go`, `service_integration_test.go`, `stage31_audit_regression_test.go` |
| Manual category protection & worker anti-forgery | **Verified after remediation** | `FINDING-3.1-001`, Migration `000027`, `TestMigration000027_Stage31AuditRemediation`, `stage31_audit_regression_test.go` |
| User-scoped rule ownership & cross-family account checks | **Verified after remediation** | `FINDING-3.1-009`, `ErrRuleForbidden`, `ErrAccountNotFound`, `stage31_audit_regression_test.go` |
| Strict 4-digit ISO 18245 MCC & empty-string regex rejection | **Verified after remediation** | `FINDING-3.1-010`, `TestStage31_AuditRegressions_RuleValidationAndNormalization` |
| Transfer matcher false-positive defense (CC repayment, retail MCC contradiction, telecom/cashback/loan/salary) | **Verified after remediation** | `FINDING-3.1-003`, `-004`, `-005`, `stage31_audit_regression_test.go` |
| Unsupported currency fail-closed fee policy & timestamp boundaries | **Verified after remediation** | `FINDING-3.1-006`, `-007`, exact `30m00s`/`30m01s`/`72h00m`/`72h01s` & fee-cap `-1`/`at`/`+1` boundary tests |
| Optimal max-cardinality bipartite matching & ambiguity downgrade | **Verified after remediation** | `FINDING-3.1-008`, `selectOptimalBipartiteMatches`, `FINDING-008_OptimalBipartiteNoGreedyStranding` |
| Worker transfer match role guards & entry match-status trigger | **Verified after remediation** | `FINDING-3.1-002`, Migration `000027`, `TestMigration000027_Stage31AuditRemediation` |
| `v_family_real_expenses` `security_invoker = true` & full 12-scenario ledger reconciliation | **Verified after remediation** | `FINDING-3.1-011`, Migration `000027`, `TestStage31_AuditRegressions_PG16_FinancialLedgerReconciliation_And_ConfirmRejectRace` |
| Multi-connection concurrency (`Confirm` vs `Reject`, `ManualCat` vs `Categorize` vs `UpdateRule`, `TransferMatch` vs `Categorize`) | **Verified after remediation** | Live PG16 multi-goroutine `-race` tests (0 deadlocks, 0 races, 0 duplicates) |
| Fingerprint compatibility (`CanonicalizeDescription`, `ComputeImportFingerprint`) | **Independently verified** | Byte-identical comparison vs `41891c3e6406663624176b5d9ffaa76dbabadf02` |
| REST API routes & background worker auto-dispatch | **Deferred (Stage 4)** | Clean DI services verified; HTTP/worker wiring belongs to Stage 4 per `docs/backlog.md` |
| Shared `family_app` session GUC trust boundary (`LIMITATION-6B22-004`) | **Accepted limitation** | Standard PostgreSQL RLS application-pool trust boundary |

---

## 2. Findings Reproduced & Remediated (12 Confirmed: 9 P1, 3 P2, 0 P0)

All 12 findings were independently reproduced against `a49ab0b9180793a321aa7031a507cd5778f2c0ce` before modifying any code, then remediated and covered by permanent regression tests:

| ID | Sev | Title | Affected Code | Reproduction Evidence (Pre-Fix) | Remediation & Regression Test |
| :--- | :-: | :--- | :--- | :--- | :--- |
| **FINDING-3.1-001** | **P1** | `family_worker` could forge `category_source = 'manual'`; clearing `category_id = NULL` left stale provenance | `migrations/000026`, `trg_accounting_entries_category_guard` | `PROBE-CAT-1A`: `UPDATE ... SET category_source='manual'` as `family_worker` succeeded (`err=<nil>`); `PROBE-CAT-1B`: `category_id=NULL` kept `category_source="manual"` | **Migration `000027`**: Trigger blocks `family_worker` from inserting/setting `category_source = 'manual'`, normalizes `category_id IS NULL` provenance to `'none'` (unless `'fallback'`), and backfills dirty rows post-DDL. Verified in `TestMigration000027_Stage31AuditRemediation` & `stage31_audit_regression_test.go`. |
| **FINDING-3.1-002** | **P1** | `family_worker` could forge `status = 'confirmed'`/`'manual'` on `transfer_matches`; direct SQL could link `accounting_entries` to `suggested`/`rejected` matches or reject without unlinking | `migrations/000026`, `trg_transfer_matches_integrity_guard` | `PROBE-TM-4G`: linking entry to `suggested` match succeeded (`err=<nil>`); `PROBE-TM-4J`: `family_worker` `UPDATE status='confirmed'` succeeded (`err=<nil>`) | **Migration `000027`**: Trigger blocks `family_worker` from setting `confirmed`/`rejected`/`manual`, blocks `status -> rejected/suggested` while entries remain linked, and adds deferred `trg_accounting_entries_transfer_match_status_deferred` requiring linked match `status IN ('auto_confirmed', 'confirmed')`. Verified in `TestMigration000027_Stage31AuditRemediation`. |
| **FINDING-3.1-003** | **P1** | False-positive Tier 1 `auto_confirmed` credit card repayment on unrelated third-party `transfer_out` → `credit_card` `transfer_in` | `internal/transfermatch/credit_card.go` | `PROBE-TM-4A`: `"Перевод другу Ивану"` + `"Входящий перевод от клиента"` auto-confirmed as Tier 1 CC repayment | Hardened `ClassifyCreditCardRepayment`: disqualifies third-party/cash-advance/loan cues and requires explicit `ccRepaymentPattern` wording for Tier 1 `strongProof`. Verified in `FINDING-003_CreditCardFalsePositiveDefense`. |
| **FINDING-3.1-004** | **P1** | Contradictory metadata (`operation_type = 'transfer_out'` + retail `MCC = 5411`) bypassed retail merchant guard and auto-confirmed | `internal/transfermatch/rules.go` (`isRetailMerchantPurchase`) | `PROBE-TM-4B`: `transfer_out` + `MCC=5411` (`"Перевод СБП Пятерочка"`) returned `auto_confirmed` | Removed `operation_type` early-return bypass so any valid non-transfer retail MCC unconditionally disqualifies automated matching. Verified in `FINDING-004_ContradictoryRetailMCCDisqualified`. |
| **FINDING-3.1-005** | **P1** | False-positive Tier 2 transfer suggestions on mobile top-ups, cashback, loans, utilities, salary, subscriptions | `internal/transfermatch/rules.go` (`genericTransferPattern`) | `PROBE-TM-4C`: `"Пополнение телефона МТС"` + `"Зачисление кешбэка"` matched as `suggested` | Narrowed `genericTransferPattern` and added explicit `nonTransferExpenseOrIncomePattern` exclusion list. Verified in `FINDING-005_NonTransferDescriptionsExcluded`. |
| **FINDING-3.1-006** | **P1** | Unsupported currencies received permissive 1.5% Tier 2B fee variance instead of failing closed to exact amount | `internal/transfermatch/models.go` (`maxFeeMinor`) | `PROBE-TM-4D`: `CHF` `-101,000` vs `+100,000` matched as `suggested` | `Config.maxFeeMinor` now returns `0` for any currency not explicitly configured in `CurrencyFixedFeeCaps`. Verified in `FINDING-006_UnsupportedCurrencyFeeVarianceFailClosed`. |
| **FINDING-3.1-007** | **P1** | Zero timestamps (`time.Time{}`) passed time-window check (`txDelta == 0`) and auto-confirmed | `internal/transfermatch/rules.go` (`EvaluatePair`, `isEligibleForAutomatedMatching`) | `PROBE-TM-4E`: two `time.Time{}` transactions returned `auto_confirmed` | Added `isValidTimestamp` guard (`!IsZero() && 1970 <= Year <= 2200`) on `TransactionTime` and `PostedTime`. Verified in `FINDING-007_TimestampValidationAndExactBoundaries`. |
| **FINDING-3.1-008** | **P1** | Greedy bipartite selection stranded valid matches in multi-candidate graphs | `internal/transfermatch/rules.go` (`EvaluateCandidates`) | `PROBE-TM-4F`: graph `{(S1,D1),(S1,D2),(S2,D1)}` matched size `1` instead of `2` | Replaced greedy loop with deterministic max-cardinality min-cost bipartite matching (`selectOptimalBipartiteMatches`, exact integer costs, isolated-pair fast-path) while preserving ambiguity downgrade to `suggested`. Verified in `FINDING-008_OptimalBipartiteNoGreedyStranding`. |
| **FINDING-3.1-009** | **P1** | Partner B could update or delete Partner A's user-scoped (`scope = 'user'`) categorization rule; `UpdateRule(ApplyRetroactively)` locked rule before accounts | `internal/categorizer/service.go` | `PROBE-CAT-2A/2B`: Partner B updated and deleted Partner A's personal rule (`err=<nil>`) | Added `ErrRuleForbidden` ownership check in `UpdateRule`/`DeleteRule`, `ErrAccountNotFound` validation for `account_id`, and canonical account-first locking before rule lock on retroactive updates. Verified in `stage31_audit_regression_test.go`. |
| **FINDING-3.1-010** | **P2** | `ValidateRule` accepted malformed non-4-digit MCCs (`"54"`, `"+5411"`, `"00005411"`) and empty-string-matching regexes (`".*"`, `"a*"`, `"^$"`, `"(|foo)"`) | `internal/categorizer/rules.go` (`ValidateRule`) | `PROBE-CAT-3A/3B`: all malformed MCCs and broad regexes returned `err=<nil>` | Enforced strict `^[0-9]{4}$` (excluding `"0000"`), rejected regexes where `re.MatchString("") == true`, and normalized Cyrillic `ё`/`е` consistently. Verified in `TestStage31_AuditRegressions_RuleValidationAndNormalization`. |
| **FINDING-3.1-011** | **P2** | `v_family_real_expenses` and `v_family_balance_summary` lacked PG16 `security_invoker = true` and `family_app` `SELECT` grant | `migrations/000001` views | `family_app` received `SQLSTATE 42501` (`permission denied`); views owned by `postgres` without `security_invoker` | **Migration `000027`**: Transferred view ownership to `family_admin`, enabled `security_invoker = true`, granted `SELECT` to `family_app`. Verified RLS isolation + 12-scenario ledger sum reconciliation (`-1,054,000` → `-549,000` → `-1,054,000`). |
| **FINDING-3.1-012** | **P2** | `ManualLink` allowed linking `fee`/`atm_cash`/card interest transactions and did not annotate prior rejection overrides | `internal/transfermatch/matcher.go` | Code inspection (`ManualLink` only checked `refund`/`card_check`) | `ManualLink` now rejects `fee`, `atm_cash`, and `IsCreditCardFeeOrInterest`, and records `overrides_prior_rejection: true` in `match_explanation` and `audit_logs` when overriding a rejected pair. Verified in `stage31_audit_regression_test.go`. |

---

## 3. Performance & Scalability Findings (Measured Post-Remediation)

- **Categorization Engine (`internal/categorizer`, 35 active rules incl. 15 regexes):**
  - `1,000` transactions: **`3.84ms`** (`1.72ms` on 3-rule baseline — well under `10ms` SLA)
  - `10,000` transactions: **`44.43ms`**
  - `100,000` transactions: **`336.13ms`** (~297k tx/sec, linear scaling)
- **Transfer Matcher (`internal/transfermatch`):**
  - During audit benchmarking, initial `EvaluateCandidates` on 400 txs (200 distinct pairs) took `2.16s` due to unpruned $O(N \times M)$ regex evaluation and a single global SPFA pass over disjoint components.
  - After adding a two-pointer `TransactionTime` sliding window, cheap integer amount/time short-circuiting before regexes, and an $O(1)$ isolated-pair fast-path in `selectOptimalBipartiteMatches`:
    - `400` transactions (200 distinct SBP pairs): **`101.52ms`** (**21x faster**)
    - `20×20` dense ambiguous cluster (400 competing edges): **`23.64ms`** (all 20 matched, all 400 edges safely downgraded to `suggested`)
- **Remaining Scalability Note (Stage 4):** `MatchFamilyTransfers` and `CategorizeFamilyEntries` currently load all unmatched/eligible rows for one family in a single transaction; Stage 4 worker jobs should add configurable time-window / batch-size chunking for very large multi-year family ledgers (> 50k entries).

---

## 4. Verification Results (Post-Remediation)

- `gofmt -l .`: **CLEAN** (exit `0`)
- `git diff --check`: **CLEAN** (exit `0`)
- `go vet ./...`: **CLEAN** (exit `0`)
- `go test -count=1 -p 1 ./...`: **17/17 packages PASS** (exit `0`)
- `go test -race -count=1 -p 1 ./internal/categorizer/... ./internal/transfermatch/... ./internal/statement/... ./internal/database/... ./internal/transaction/... ./internal/account/...`: **6/6 critical packages PASS** (exit `0`, zero races, zero deadlocks)
- Migration lifecycle (`0 -> 27 -> 0 -> 27` & `26 -> 27 -> 26 -> 27`): **PASS**, PostgreSQL `16.16` at version `27` (`dirty = false`); historical migrations `000001`–`000026` **0 bytes modified**.
- Fingerprint compatibility vs `41891c3e6406663624176b5d9ffaa76dbabadf02`: `CanonicalizeDescription` and `ComputeImportFingerprint` **100% byte-identical**.
- Temporary databases/files remaining: **None** (`0` `ff_*` databases, `0` `z_*` probe files).

---

## 5. Stage 4 Readiness Recommendation

**READY FOR STAGE 4.** All P1 and P2 audit findings are closed with PostgreSQL 16 regression proofs, `v_family_real_expenses` is RLS-safe (`security_invoker = true`) and reconciled against exact hand-calculated ledger totals, and both `categorizer.Service` and `transfermatch.Service` expose clean, context-aware, dependency-injected interfaces ready for Stage 4 REST API and worker wiring.
