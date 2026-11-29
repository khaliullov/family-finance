# Stage 3.2 — Independent Final Acceptance Audit of Stage 3.1 Remediation

**Final Verdict:** `ACCEPTANCE PASS AFTER SCOPED REMEDIATION — STAGE 3 CLOSED & READY FOR STAGE 4`  
**Date:** 2026-11-29  
**Repository:** `github.com/khaliullov/family-finance`  
**Branch:** `master`  
**Audited `HEAD` Commit:** `e3db59a3085e7e43ad2789a43f177c668ef025db` (`fix(categorizer,transfermatch,db): remediate Stage 3.1 independent audit findings`)  
**Prior Milestone Commits:**
- Stage 3.0 implementation: `a49ab0b9180793a321aa7031a507cd5778f2c0ce`
- Stage 6B closure doc: `c6ca1eb664210f94c8199bf885f5f2eff4515537`
- Stage 6B code baseline: `c3f839c7baef46e5a36392f6695a090737cac610`
- Fingerprint compatibility baseline: `41891c3e6406663624176b5d9ffaa76dbabadf02`  
**PostgreSQL Version & Schema State:** `PostgreSQL 16.16`, Migration version `27` (`dirty = false`; historical migrations `000001`–`000027` 0 bytes modified)

> **Historical Records Preserved Untouched:** `docs/audits/STAGE_6B_FORMAL_CLOSURE.md`, `docs/audits/STAGE_3_VERIFICATION_REPORT.md`, and `docs/audits/STAGE_3_1_INDEPENDENT_AUDIT.md`.

---

## 1. Independent Verification of All 12 Stage 3.1 Remediated Findings

Every Stage 3.1 finding was independently reconstructed and probed directly against `e3db59a3085e7e43ad2789a43f177c668ef025db` and live PostgreSQL `16.16`:

| Finding | Original Exploit | Remediation Verified | Independent Probe Result | Regression Coverage | Verdict |
| :--- | :--- | :--- | :--- | :--- | :---: |
| **FINDING-3.1-001** | `family_worker` forged `category_source='manual'`; `category_id=NULL` left stale `'manual'` | Migration `000027` `trg_accounting_entries_category_guard` | `S32-3.1-A/B`: worker INSERT/UPDATE `'manual'` blocked (`P0001`); default worker insert → `'rule'`; `NULL` clears source | `TestMigration000027_Stage31AuditRemediation`, `stage31_audit_regression_test.go` | **Independently verified** |
| **FINDING-3.1-002** | `family_worker` forged `status='confirmed'`/`'rejected'`; direct SQL linked entries to `suggested`/`rejected` | Migration `000027` `trg_transfer_matches_integrity_guard` + deferred trigger | `S32-3.2-A..D` & `S32-3.3-A..D`: all forbidden role/status transitions and invalid links blocked (`P0001`); valid deferred sequences succeed | `TestMigration000027_Stage31AuditRemediation` | **Independently verified** |
| **FINDING-3.1-003** | Generic `transfer_out` → `credit_card` `transfer_in` auto-confirmed as Tier 1 CC repayment | `ClassifyCreditCardRepayment` requires `ccRepaymentPattern` & blocks third-party cues | Independent probe + 20-scenario reconciliation: third-party/annual fee/interest/cash advance never falsely matched | `FINDING-003_CreditCardFalsePositiveDefense` | **Independently verified** |
| **FINDING-3.1-004** | Contradictory `transfer_out` + retail MCC `5411` bypassed retail merchant guard | Unconditional retail MCC check in `isRetailMerchantPurchase` | Independent probe: retail MCC unconditionally disqualified regardless of `operation_type` | `FINDING-004_ContradictoryRetailMCCDisqualified` | **Independently verified** |
| **FINDING-3.1-005** | Telecom top-up + cashback matched via broad `"пополнение"`/`"зачисление"` | Narrowed `genericTransferPattern` + `nonTransferExpenseOrIncomePattern` | Independent 20-scenario reconciliation: mobile top-up (`-85,000`) & cashback (`+85,000`) remained unmatched | `FINDING-005_NonTransferDescriptionsExcluded` | **Independently verified** |
| **FINDING-3.1-006** | Unsupported currencies (`CHF`, `CNY`, `AED`) got `1.5%` fee variance | `Config.maxFeeMinor` returns `0` for unconfigured currencies | Independent matrix: all 6 supported currencies checked at `-1`/`at`/`+1` for fixed & 1.5% caps; `CHF`/`CNY`/`AED` rejected `fee=1` | `FINDING-006_UnsupportedCurrencyFeeVarianceFailClosed` | **Independently verified** |
| **FINDING-3.1-007** | Zero timestamps (`time.Time{}`) matched with `txDelta == 0` | `isValidTimestamp` guard on `TransactionTime` and `PostedTime` | Independent probe + exact `30m00s`/`30m01s`/`72h00m`/`72h01s` checks | `FINDING-007_TimestampValidationAndExactBoundaries` | **Independently verified** |
| **FINDING-3.1-008** | Greedy matching stranded valid pair in multi-candidate graph | `selectOptimalBipartiteMatches` (SPFA max-card min-cost) | Brute-force oracle (all 512 3×3 + 250 random 4×4): **0 cardinality mismatches**; **caught objective inversion (`FINDING-3.2-001`) — remediated** | `FINDING-008_OptimalBipartiteNoGreedyStranding` + `TestStage32_ObjectiveAlignmentAndManualLinkFeeBound` | **Verified after remediation** |
| **FINDING-3.1-009** | Partner B edited/deleted Partner A's `scope='user'` rule | `ErrRuleForbidden` + `ErrAccountNotFound` + account-first lock on retroactive update | Independent probe + barrier concurrency; **caught `DeleteRule` FK race (`FINDING-3.2-003`) — remediated** | `stage31_audit_regression_test.go` + `TestStage32_DeleteRuleVsCategorize_NoFKRace` | **Verified after remediation** |
| **FINDING-3.1-010** | Malformed MCCs (`"54"`, `"+5411"`) and empty-string regexes (`".*"`) passed | Strict `^[0-9]{4}$` (≠ `0000`), `re.MatchString("")` rejection, `ё`→`е` folding | Independently verified via source inspection and adversarial validation tests | `TestStage31_AuditRegressions_RuleValidationAndNormalization` | **Independently verified** |
| **FINDING-3.1-011** | `v_family_real_expenses` & `v_family_balance_summary` lacked `security_invoker=true` | Migration `000027` (`family_admin` owner, `security_invoker=true`, `GRANT SELECT TO family_app`) | `S32-7`: `family_worker` denied (`42501`), `family_app` no-ctx=0, bad-UUID=`22P02`, cross-family=0, 20-scenario totals exact | `TestMigration000027_Stage31AuditRemediation` | **Independently verified** |
| **FINDING-3.1-012** | `ManualLink` allowed `fee`/`atm_cash`/card interest & missed prior-rejection flag | `ManualLink` rejects fee/atm_cash/card interest & sets `overrides_prior_rejection` | Independent probe **caught missing same-currency `FeeMinor <= abs(src)` bound (`FINDING-3.2-002`) — remediated** | `TestStage32_ObjectiveAlignmentAndManualLinkFeeBound` | **Verified after remediation** |

---

## 2. New Findings Discovered & Remediated During Stage 3.2 Audit

| ID | Severity | Classification | Description & Reproduction | Minimal Scoped Remediation & Proof |
| :--- | :-: | :--- | :--- | :--- |
| **FINDING-3.2-001** | **P1** | **Verified after remediation** | Objective-function inversion in `selectOptimalBipartiteMatches` (`internal/transfermatch/rules.go`): `cost = Tier*1e9 + TimeDeltaSec*1e3 + idx` ranked `TimeDelta` ahead of `ConfidenceBps`/`FeeMinor`, picking a fee-bearing lower-confidence edge (`conf=8200, fee=5000, delta=1m`) over an exact higher-confidence edge (`conf=8500, fee=0, delta=10m`), and risked overflow if `Tier2MaxDelta > 11.5d` or `len(contested) >= 1000`. | Updated edge cost to `int64(p.Tier)*1_000_000_000_000 + int64(10000-p.ConfidenceBps)*10_000_000 + int64(idx)`, aligning min-cost strictly with canonical `(Tier, ConfidenceBps, TimeDelta, FeeMinor, UUID)` order. Covered by `TestStage32_ObjectiveAlignmentAndManualLinkFeeBound`. |
| **FINDING-3.2-003** | **P1** | **Verified after remediation** | Live PostgreSQL 16 concurrency race in `categorizer.Service.DeleteRule`: under a 3-way barrier (`DeleteRule` vs `Worker CategorizeFamilyEntries` vs `SetManualCategory`), `DeleteRule` committed without acquiring canonical account locks, causing an in-flight categorization transaction referencing that rule ID to abort with `SQLSTATE 23503` (`fk_entries_categorization_rule`) on round 0. | Added `lockAccountsForCategorization(ctx, tx, familyID, nil)` at the start of `DeleteRule`, aligning it with the canonical `accounts -> categorization_rules -> accounting_entries` lock hierarchy. Verified 10/10 rounds PASS under `-race` in `TestStage32_DeleteRuleVsCategorize_NoFKRace` (0 FK errors, 0 deadlocks, 10/10 manual categories preserved). |
| **FINDING-3.2-002** | **P2** | **Verified after remediation** | `transfermatch.Service.ManualLink` allowed `FeeMinor` (e.g., `999,999,999`) exceeding the source outflow magnitude (`10,000`) on a same-currency transfer (`err=<nil>`). | Added guard `!crossCurrency && uint64(req.FeeMinor) > absMinorUint64(src.AccountAmountMinor)` returning `ErrInvalidTransferPair`. Covered by `TestStage32_ObjectiveAlignmentAndManualLinkFeeBound`. |
| **POLICY-RISK-3.2-001** | **Risk** | **Financial policy risk (not changed)** | Specification formula in `docs/transfer_matcher.md` §4.2 (`max(500 RUB, 1.5% * dest)`) allows up to a 100% fee ratio on small `500 RUB` transfers, which caused distinct `500 RUB` and `1,000 RUB` transfers 4 hours apart to form an ambiguous Tier 2B candidate pair (safely downgraded to `suggested`, never falsely auto-confirmed). | Documented without inventing unapproved policy; product/domain review recommended before Stage 4 analytics tuning (e.g., capping fee at `min(fixedCap, maxFeeRatio * dest)`). |

---

## 3. Independent Audit Evidence Summary

- **Migration `000027` & Deferred Trigger (`S32-3.1`–`3.4`):**
  - `trg_accounting_entries_transfer_match_status_deferred` proven correct on final transaction state: intermediate `suggested + linked` → `confirmed` before `COMMIT` succeeds; `confirmed + linked` → `rejected` without unlinking fails immediately (`P0001`); `unlink` → `rejected` succeeds; linking an entry to a `rejected` match fails at `COMMIT` (`P0001`).
  - Downgrade `27 → 26 → 27` verified non-destructive: user `category_id`, `category_source`, and `categorization_reason` survive intact; down migration cleanly drops only the v27 deferred trigger/function and resets view `security_invoker`/grants (documenting that reverting v27 removes `family_app` `SELECT` on the two views and reverts v27 anti-forgery guards).
- **Brute-Force Bipartite Oracle (`S32-ORACLE`):**
  - Exhaustive check over all `512` (`2^(3×3)`) 3×3 graphs and `250` seeded random 4×4 graphs: **0 cardinality mismatches**, **0 permutation mismatches**; objective alignment fixed via `FINDING-3.2-001`.
- **Independent 20-Scenario Financial Ledger Reconciliation (`S32-RECONCILE-20`):**
  - Fresh synthetic ledger covering salary, groceries, credit card purchase, SBP internal transfer, credit card repayment, annual fee, interest, refund, cancelled hold, cashback, ATM cash, ATM fee, mobile top-up (equal to cashback trap), Ozon marketplace, pharmacy vs client invoice trap, Tier 2B fee transfer, ambiguous 1-to-2 SBP transfers, and manual cross-currency RUB→USD link.
  - Live `v_family_real_expenses` sum queried as `family_app` matched independent hand calculations to the exact minor unit across every lifecycle transition:
    - Before matching: **`-10,009,500`**
    - After `MatchFamilyTransfers` (2 auto-confirmed, 2 suggested): **`-4,509,500`**
    - After `ConfirmMatch` + `ManualLink`: **`-2,756,500`**
    - After `RejectMatch` (restored): **`-3,559,500`**
  - Live `v_family_balance_summary` matched exact net worth (`assets=2,000,000`, `debt=300,000`, `net_worth=1,700,000`).
- **RLS & View Security (`S32-7`):** Both `v_family_real_expenses` and `v_family_balance_summary` have `owner = family_admin`, `security_invoker = true`, `family_worker` denied (`42501`), `family_app` no-context = `0` rows, invalid UUID = `22P02`, cross-family = `0` rows.
- **Multi-Connection Concurrency (`-race`):**
  - 10 rounds `IngestBatch` vs `2× MatchFamilyTransfers`: **0 deadlocks**, exact 10/10 matches.
  - 5 rounds `RejectMatch` vs `ConfirmMatch` vs `MatchFamilyTransfers`: **0 deadlocks**, 0 orphaned links.
  - 10 rounds `DeleteRule` vs `CategorizeFamilyEntries` vs `SetManualCategory`: **0 FK races**, **0 deadlocks**, 10/10 manual categories preserved.
- **Performance (Measured, Non-Race):**
  - Categorizer (35 active rules incl. 15 regexes): `1k` txs = `3.84ms`, `10k` = `44.43ms`, `100k` = `336.13ms`.
  - Transfer Matcher: `400` txs (200 pairs) = **`56.34ms`**, `1,000` txs (500 pairs) = **`155.87ms`**, `20×20` dense (400 edges) = **`23.73ms`**, `50×50` dense (2,500 edges) = **`144.50ms`**.
- **Full Suite & Fingerprint Compatibility:**
  - `gofmt`, `git diff --check`, `go vet ./...`: **CLEAN** (exit `0`).
  - `go test -count=1 -p 1 ./...`: **17/17 packages PASS** (exit `0`).
  - `go test -race -count=1 -p 1` (6 critical packages): **6/6 PASS** (exit `0`).
  - `CanonicalizeDescription` & `ComputeImportFingerprint` vs `41891c3e6406663624176b5d9ffaa76dbabadf02`: **100% byte-identical**.

---

## 4. Remaining Limitations, Deferred Items & Stage 4 Readiness Verdict

- **Deferred (Stage 4):** HTTP REST endpoints (`/rules`, `/categories`, `/transfers/*`), background worker auto-dispatch, and batch/window chunking for very large multi-year family ledgers.
- **Accepted Limitation:** Shared `family_app` session GUC trust boundary (`LIMITATION-6B22-004`).
- **Financial Policy Risk (Non-Blocking):** `POLICY-RISK-3.2-001` (`max(500 RUB, 1.5%)` fee cap ratio on small transfers — fails safe to `suggested`, never auto-confirms).
- **Stage 4 Blockers:** **None.**

**Stage 4 Readiness Verdict:** **`READY FOR STAGE 4`** (after committing these minimal Stage 3.2 verification remediations).
