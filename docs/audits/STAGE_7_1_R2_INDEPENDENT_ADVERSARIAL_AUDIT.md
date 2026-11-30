# Stage 7.1-R2 — Fresh Independent Adversarial Re-Audit Report

- **Audit Target:** Stage 7.1 after R2 remediation (`ADV-71R1-001` and `ADV-71R1-002`, plus shared matching engine and R1 regressions)
- **Repository:** `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`)
- **Audit Mode:** Strictly read-only code, SQL/PostgreSQL 16.16 role/constraint, and non-mutating `go test -overlay` scratch probe audit
- **Audit Date:** 2026-11-30
- **Final Verdict:** **`FAIL`**
- **Stage 7.1 Accepted:** **NO — Stage 7.1 is NOT ACCEPTED.**
- **Stage 7.2 Status:** **Stage 7.2 has NOT started.**

---

## 1. Exact Baseline & Environment

Observed directly before creating this report:

- **Git Root:** `/Volumes/work/work/go/family-finance`
- **Branch & Remote Tracking:** `master` (`## master...origin/master`)
- **Actual `HEAD` SHA:** `d861782136a569d32200a558520afd065bc17711` (`fix(statement,transaction): remediate Stage 7.1-R1 audit findings`)
- **Expected Base Commit Stated in Prompt:** `b8dcf69db699e284dbdb5193cb833cb992994132` (`docs(audit): record Stage 7.1-R1 independent adversarial audit report`) — which is `HEAD^` (`git show --stat d861782` confirms R2 was committed & pushed as `d861782` directly on top of `b8dcf69`).
- **Working Tree State Before Audit Report Creation:** Clean (`git status -sb` showed `## master...origin/master` with zero uncommitted modifications or untracked files).
- **Baseline Documentation Discrepancy Recorded:** `docs/audits/STAGE_7_1_R2_REMEDIATION_REPORT.md` states *"Branch / Base Commit: master tracking origin/master at b8dcf69..."* and *"Working Tree State: Uncommitted and unpushed"*, whereas the repository actually has R2 committed locally and pushed to `origin/master` as `d861782`. The audit proceeded safely because `d861782` is the exact `b8dcf69..d861782` R2 diff (6 files, `+2492 / -978`).
- **Historical Reports & Protected Files:** All Stage 7.1 documents exist ([STAGE_7_1_IMPLEMENTATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_IMPLEMENTATION_REPORT.md), [STAGE_7_1_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_INDEPENDENT_ADVERSARIAL_AUDIT.md), [STAGE_7_1_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_REMEDIATION_REPORT.md), [STAGE_7_1_R1_INDEPENDENT_ADVERSARIAL_AUDIT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R1_INDEPENDENT_ADVERSARIAL_AUDIT.md), [STAGE_7_1_R2_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R2_REMEDIATION_REPORT.md); note R1 audit & re-audit findings are captured together in `STAGE_7_1_R1_INDEPENDENT_ADVERSARIAL_AUDIT.md`). Protected migrations `000001`–`000031` and historical audit reports were untouched in `b8dcf69..d861782`.
- **PostgreSQL Engine & Migration State:**
  - `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres`)
  - `family_finance_migration_test`: `schema_migrations` version `31`, `dirty = f`

---

## 2. Files & Code Paths Independently Examined

- Cross-source & domain matching: [internal/domain/merchant.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go) (lines 1–1022), [internal/domain/ingestion.go](file:///Volumes/work/work/go/family-finance/internal/domain/ingestion.go), [internal/domain/settlement.go](file:///Volumes/work/work/go/family-finance/internal/domain/settlement.go) (lines 160–337)
- Online ingest & transitions: [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go) (Priority 1, Priority 1.5, `resolveCrossSourceMatch`, `onlineAccountHasMultipleCards`, `countRemainingCompatibleOnline`), [internal/transaction/lifecycle.go](file:///Volumes/work/work/go/family-finance/internal/transaction/lifecycle.go) (`TransitionPendingToPosted`)
- Statement CSV dedup: [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go) (`queryFingerprintMatches`, `isHomogeneousMultiplicity`, `MatchStagedRows` Priorities 1–4)
- Regression & role/lease enforcement paths: [internal/database/pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go) (`ValidateWorkerPoolSecurity`), [internal/transaction/state_machine.go](file:///Volumes/work/work/go/family-finance/internal/transaction/state_machine.go) (`CanValidateConnectionWithLease`), [internal/transaction/validator.go](file:///Volumes/work/work/go/family-finance/internal/transaction/validator.go), [internal/connector/tbank/personal/mapper.go](file:///Volumes/work/work/go/family-finance/internal/connector/tbank/personal/mapper.go), [internal/analytics/models.go](file:///Volumes/work/work/go/family-finance/internal/analytics/models.go)

---

## 3. Summary Findings Table

| ID | Severity | Status | Evidence & Reproduction |
| --- | --- | --- | --- |
| `ADV-71R1-001` | P1 | **Partially Resolved** *(core gaps fixed; bypassed via `ADV-71R2-001`)* | Hotel Deposit `-45000 -> -40000` unresolved+discrepancy, 2% bounds (`-102000` vs `-102001`, `-98000` vs `-97999`), cross-card `*1111`/`nil` vs `*2222`/`card2`, and shared `Yandex` (`Yandex.Market` vs `Yandex.Taxi`) contradictions are fixed and verified; however `csvCommentDescMatch` reopens a merchant-contradiction bypass (`ADV-71R2-001`). |
| `ADV-71R1-002` | P2 | **Resolved** *(with minor `P3` external-ID edge `ADV-71R2-002`)* | Priority 2 `remainingCompatibleInBatch` enforces status/amount/currency/description/`<= 2s` `TransactionTime` parity across `[10:00, 14:00]` and `[14:00, 10:00]` with midnight `SettledTime` (`pending` + `commit`). |
| `ADV-71R2-001` | **P2** | **OPEN (New Defect)** | `csvCommentDescMatch` shortcut in [internal/transaction/ingest.go:890–955](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L890-L955) overrides `domain.EvaluateMerchantMatch == MerchantContradictory` and creates a cross-path contradiction against `internal/statement/dedup.go` Priority 3 (`ProbeC_AdversarialCommentSuffixBypass_GenericStopwordPlusSuffix`: `TransactionsUpdated = 1`). |
| `ADV-71R2-002` | P3 | **OPEN (Hardening)** | In [internal/statement/dedup.go:1138](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1138), `remainingCompatibleInBatch` checks `externalIDsConflict(rows[j].SourceExternalID, st.SourceExternalID)` without checking existing `matchedTxs` external IDs (`ExternalIDConflictWithinSameBatch_OneNilOneDistinctExtID` auto-skipped `row0` against `ext_1` when `row1` carried conflicting `ext_3_new`). |
| `ADV-71R2-DOC` | INFO | **Observed** | `HEAD` is committed/pushed at `d861782` (`origin/master`), contrary to R2 report's "uncommitted over `b8dcf69`" wording. |
| `ADV-71-001` / `004` / `005` / `006` | P0/P2/P3 | **No Regressions** | Authoritative `TransactionTime`, `queue_sec.get_schema_migration_status()` role isolation/v31 checks, stale-lease reclaim + `fencing_token` CAS, and `transfer_in` analytics exclusion all verified intact on PG 16.16. |

---

## 4. Detailed Verification of Targeted R2 Findings

### A. `ADV-71R1-001` — Cross-Source Pending-to-Posted Settlement Identity

1. **Hotel Deposit Amount-Variance PoC (`ProbeA_OriginalHotelDeposit_-45000_vs_-40000_FullLedgerCheck`):**
   - **Setup:** CSV `pending` `-45000 RUB` (`Hotel Deposit`, `external_id = NULL`, `mcc = NULL`, `txTime = 2026-04-22T12:00:00Z`), followed by Online `posted` `-40000 RUB` (`Hotel Deposit`, `external_id = "audit_hd_posted"`, `SettledTime = 2026-04-23T00:00:00Z`).
   - **Observed Behavior:** No unsafe auto-settlement (`TransactionsUpdated = 0`), posted event preserved (`TransactionsIngested = 1`), durable discrepancy persisted (`DiscrepanciesDetected = 1`, `field = "cross_source_identity"`, `recorded_value = "pending_settlement_unresolved:amount_out_of_bounds"`, `incoming_value = "-40000 RUB | Hotel Deposit"`). DB counts: `tx=2` (`pending=1`, `posted=1`), `accounting_entries=2`, `SUM=-85000`, `discrepancies=1`. Retry run returned `TransactionsSkipped = 1, TransactionsIngested = 0, TransactionsUpdated = 0, DiscrepanciesDetected = 0` cleanly.
2. **Amount Variance Boundaries (`ProbeD_Downward2PctBoundaryAndCurrencyMismatch` & existing `stage71_r2_remediation_test.go`):**
   - Verified upward & downward `2%` (`-100000 -> -102000` settles; `-100000 -> -102001` unresolved + discrepancy; `-100000 -> -98000` settles; `-100000 -> -97999` unresolved + discrepancy; refunds `+100000 -> +102000` settles vs `+102001` unresolved; currency mismatch `USD` vs `RUB` rejected).
   - Verified `domain.WithinBasisPoints128` uses exact 128-bit integer `bits.Mul64` arithmetic and `AbsUint64`/`AbsDiffUint64` with zero float or overflow issues; zero only matches zero.
3. **Card Identity Compatibility (`ProbeB` & `TestStage71R2_ADV71R1001_CardIdentityMatrix`):**
   - Reproduced the original `*1111 / card_id = NULL / Yandex.Market / Yandex` vs `*2222 / card_id = card2 / Yandex.Taxi / Yandex`: **rejected cleanly** (`TransactionsUpdated = 0, TransactionsIngested = 1`).
   - Verified `onlineAccountHasMultipleCards` checks active `cards` (`>= 2`) plus distinct 4-digit masks across `cards`, `bank_transactions` (`bt.card_mask`, `c.masked_pan`), and `incomingCardMask`.
   - Verified `TransitionPendingToPosted` (`internal/transaction/lifecycle.go:32–40`) never overwrites or clears `card_id` or `card_mask`.
   - Verified internal DB inconsistency (`bt.card_id` pointing to `*1111` while `bt.card_mask = "*2222"`) fails closed (`internal_card_inconsistency` discrepancy, no auto-settlement).
4. **Merchant Identity & Submerchant Conflict (`ADV-71R2-001` NEW P2 FINDING FOUND HERE):**
   - Positive protections verified: `Yandex.Market` vs `Yandex.Taxi` (`merchant_name="Yandex"`), `Yandex Go` vs `Yandex Market`, `Ашан` vs `Auchan`, mixed-script homoglyphs (`Mаgnit` Cyrillic `а`), numeric-only tokens, and `Oplata ...` 56 KB payload all behave safely.
   - **Confirmed Bypass (`ADV-71R2-001` — P2):** In [internal/transaction/ingest.go:889–955](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L889-L955), `csvCommentDescMatch := descCrossMatch && !ev.HasConflictingTokens && !merchantOnlyConflict` overrides `ev.Classification == domain.MerchantContradictory` (`line 901`) and authorizes automatic pending settlement (`line 945`), while bypassing the exact-amount gate for `MerchantProbableMatch` (`line 951`).
   - **PG16 Reproduction (`ProbeC_AdversarialCommentSuffixBypass_GenericStopwordPlusSuffix`):**
     - Seed CSV `pending` hold: `raw_description = "Purchase"`, `merchant_name = NULL`, `amount_minor = -45000 RUB`, `txTime = 2026-04-22T12:00:00Z`.
     - Ingest Online `posted` event: `raw_description = "Purchase - Hotel"`, `merchant_name = "Hotel"`, `amount_minor = -44500 RUB` (-1.11%, within 2%), `txTime = 2026-04-22T12:00:00Z`.
     - `domain.EvaluateMerchantMatch` returned `MerchantContradictory` (`0` vs `1` significant tokens; `HasConflictingTokens = false`).
     - Yet `resolveCrossSourceMatch` computed `csvCommentDescMatch = true` (because `SplitCSVDescriptionCandidates("Purchase - Hotel")` yields `"purchase"` and CSV `merchant_name` is `NULL` so `merchantOnlyConflict = false`) and **falsely auto-settled the `"Purchase"` hold with the `-44500` `"Purchase - Hotel"` charge (`TransactionsUpdated = 1, TransactionsIngested = 0, DiscrepanciesDetected = 0`)**.
     - On identical evidence, `internal/statement/dedup.go` Priority 3 rejects matching (`SettlementDecisionNone` via `MerchantContradictory`), violating §6 cross-path consistency.
   - **Remediation Direction:** Remove the `csvCommentDescMatch` bypass from pending-to-posted / pending-to-cancelled settlement (`isPendingTransition`), or restrict comment-suffix matching strictly to same-status exact duplicates (`booking_status == candidate.booking_status && txClose && amountExact`) where non-comment prefixes themselves contain significant non-stopword merchant identity and neither side adds an unshared non-stopword merchant name.

---

### B. `ADV-71R1-002` — CSV Priority 2 Batch Multiplicity

- **Code Verification ([internal/statement/dedup.go:1098–1163](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L1098-L1163)):**
  - `matchedTxs` filters out same-status DB rows `> 2s` away (`!m.matchedManualAlias`).
  - `remainingCompatibleInBatch` enforces `rowFingerprints[j] == fp`, `!externalIDsConflict(rows[j].SourceExternalID, st.SourceExternalID)`, matching lowercased `BookingStatus`, exact `AccountAmountMinor`, uppercased `AccountCurrency`, identical `CanonicalizeDescription(RawDescription)`, and `domain.AbsDuration(rows[j].TransactionTime, st.TransactionTime) <= 2*time.Second`.
- **PG16 Probes (`TestAuditR2Probe_ADV71R1002_AdditionalAdversarialEdges` & `TestStage71R2_CSV_ADV71R1002_Priority2BatchMultiplicity`):**
  - Both `[10:00, 14:00]` and `[14:00, 10:00]` against 2 DB `10:00` rows sharing midnight `SettledTime` produce `10:00 -> potential_duplicate/pending` and `14:00 -> new/commit`.
  - Verified exact `±2s` vs `2001ms`, MSK (`+03:00`) vs UTC (`Z`), DST transitions, legacy `settledTime`-hashed DB siblings, `1-vs-2` / `2-vs-1` / `2-vs-2+1` multiplicity, and repeat idempotency.
- **Minor `P3` Hardening Note (`ADV-71R2-002`):** In `ExternalIDConflictWithinSameBatch_OneNilOneDistinctExtID` (2 DB `10:00` rows carrying `"ext_1"` and `"ext_2"`; batch `row0` has `SourceExternalID = nil`, `row1` has `SourceExternalID = "ext_3_new"`), `row0` (`nil`) evaluated `externalIDsConflict("ext_3_new", nil) == false`, counting `row1` into `remainingCompatibleInBatch = 2 >= 2` and auto-skipping `row0` against `ext_1` even though `row1` conflicted with both DB rows (and committed cleanly on step 2). Future hardening: also ensure `rows[j].SourceExternalID` does not conflict with `matchedTxs[k].externalID` when DB rows carry external IDs.

---

## 5. R1 Regression & Shared Matching-Engine Audit

- **`ADV-71-001`:** Distinct `10:00` vs `14:00` purchases sharing midnight clearing survive independently; MSK/UTC exact duplicates still collapse cleanly. No regression.
- **`ADV-71-004`:** Verified live on PG 16.16:
  - `family_worker`: `SELECT * FROM queue_sec.get_schema_migration_status()` -> `(31, f)`; `SELECT version FROM public.schema_migrations LIMIT 1` -> `ERROR: permission denied for table schema_migrations`.
  - `family_app`: `SELECT * FROM queue_sec.get_schema_migration_status()` -> `ERROR: permission denied for schema queue_sec`.
  - `pg_proc`: `get_schema_migration_status` (`prosecdef = t`, owner `family_admin`, `search_path=pg_catalog, public`).
  - `TestMigrations_Up_Down_Up`, `TestMigration000031_Stage71R1WorkerVersionValidation` (`31 -> 30 -> 31`), and `TestValidateWorkerPoolSecurity_FailsWhenPrivilegeMissing` all pass cleanly.
- **`ADV-71-005`:** Verified via `TestAuditR2Probe_ConcurrentLeaseFencingAndDiscrepancy` on `workerPool`: expired `validating` lease reclaims atomically (`fence 1 -> 2`), and stale `oldToken` (`fence=1`) `releaseFailedValidationLock` leaves Worker B's `validating` lease & `fencing_token = 2` untouched.
- **`ADV-71-006`:** Verified via `ProbeE_AnalyticsTransferRegression_ADV71006`: `personal.ClassifyOperation` classifies `"Зарплата"` credit as `transfer_in`, and `analytics.Service.GetSummary` excludes `transfer_in`/`transfer_out` from `TotalIncomeMinor` (`TotalIncomeMinor = 0, TotalExpenseMinor = -5000`).
- **Shared Matching Engine ([internal/domain/merchant.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go)):** All extracted helpers preserve script checks, NFKD/NFC/combining-mark folding, pre-expansion 2-rune minimum, `hasQualifierConflict`, `EvaluateCardMaskCompatibility`, and `SelectPendingSettlementCandidate`. Wrappers in [internal/statement/dedup.go:19–106](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go#L19-L106) delegate transparently without altering semantics; the inconsistency lies solely in `ingest.go`'s extra `csvCommentDescMatch` bypass (`ADV-71R2-001`).

---

## 6. Independent Verification Results (Post-Probe)

Executed directly against `HEAD` `d861782136a569d32200a558520afd065bc17711` and live PostgreSQL `16.16` (`schema_migrations = 31`, `dirty = f`):

| Command | Outcome | Scope & Details |
| --- | --- | --- |
| `gofmt -l .` | **PASS** | Empty output (0 unformatted files) |
| `git diff --check` | **PASS** | Exit `0` |
| OpenAPI YAML (`YAML.safe_load`) | **PASS** | `YAML OK: api.yaml`, `YAML OK: docs/openapi/v1.yaml` |
| `go vet ./...` | **PASS** | Exit `0` |
| `go test -count=1 -p 1 ./...` | **PASS** | 20/20 Go + PG16 packages `ok` (`internal/statement` `23.688s`, `internal/transaction` `8.243s`, `internal/database` `9.493s`, `internal/domain` `0.372s`, `cmd/api` `10.288s`, plus 15 other packages) |
| `go test -race -count=1 -p 1 ./...` | **PASS** | 20/20 Go + PG16 packages `ok` under `-race` (`internal/statement` `38.648s`, `internal/transaction` `12.483s`, `internal/database` `12.484s`, `internal/domain` `1.389s`, `cmd/api` `19.746s`, plus 15 other packages) |
| Overlay Probe `TestAuditR2Probe` (`transaction`) | **REPRODUCED `ADV-71R2-001`** | `ProbeA` (Hotel Deposit), `ProbeB` (`*1111`/`Yandex.Market` vs `*2222`/`Yandex.Taxi`), `ProbeD` (2% & currency), `ProbeE` (analytics), `ProbeF` (56 KB + malformed mask), and `ConcurrentLeaseFencing` passed; **`ProbeC` reproduced `ADV-71R2-001` bypass (`TransactionsUpdated = 1`)** |
| Overlay Probe `TestAuditR2Probe` (`statement`) | **PASS (with `P3` observation)** | `[10:00, 14:00]` & `[14:00, 10:00]` Priority 2 passed; logged `ADV-71R2-002` observation |

---

## 7. Limitations & Unexecuted Probes

- Live HTTP T-Bank endpoints were not queried (deferred to Stage 7.2 by project architecture); online payloads use fixture/connector structs.
- `ExternalAuthID` (`Priority 1.5`) when combined with conflicting `card_id` on an otherwise linked auth hold remains out-of-band relative to unlinked CSV settlement paths.
- Independent overlay probes ran in scratch files stored strictly outside the repository (`<appDataDir>/brain/.../scratch/`) mounted temporarily via `go test -overlay`; zero repository source, test, or migration files were altered.

---

## 8. Final Verdict & Governance Statement

- **Verdict:** **`FAIL`** (unresolved **P2** defect `ADV-71R2-001` in `resolveCrossSourceMatch` + §6 cross-path contradiction).
- **Stage 7.1 Acceptance:** **Stage 7.1 is NOT ACCEPTED.**
- **Stage 7.2 Status:** **Stage 7.2 has NOT started.**
