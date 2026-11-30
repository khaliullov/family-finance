# Stage 7.1-R2 — Targeted Remediation Report (`ADV-71R1-001` & `ADV-71R1-002`)

## Status & Governance

- **Repository:** `github.com/khaliullov/family-finance`
- **Branch / Base Commit:** `master` tracking `origin/master` at `b8dcf69db699e284dbdb5193cb833cb992994132` (`docs(audit): record Stage 7.1-R1 independent adversarial audit report`)
- **Working Tree State:** Uncommitted and unpushed (intentional, awaiting fresh independent adversarial re-audit)
- **PostgreSQL:** `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres` container; `family_finance_migration_test` at `schema_migrations` version `31`, `dirty = f`)
- **Acceptance Status:** **NOT ACCEPTED** — Stage 7.1 remains **NOT ACCEPTED** pending a fresh independent adversarial re-audit. Stage 7.2 has **NOT** been started.
- **Preserved Artifacts & Migrations:** Historical audit reports (`docs/audits/STAGE_7_1_*`) and existing migrations `000001`–`000031` are completely unmodified; previously resolved Stage 7.1-R1 fixes (`ADV-71-001` authoritative `TransactionTime`, `ADV-71-004` migration `000031`, `ADV-71-005` lease recovery/fencing) remain intact.

---

## Executive Summary

Both findings confirmed in `docs/audits/STAGE_7_1_R1_INDEPENDENT_ADVERSARIAL_AUDIT.md` have been remediated cleanly with PostgreSQL 16 integration regression coverage and zero schema changes:

| Finding | Severity | Status | Summary of Remediation |
| --- | --- | --- | --- |
| `ADV-71R1-001` | P1 | Remediated | Unified cross-source merchant and card-identity matching in [internal/domain/merchant.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go) and applied it in `resolveCrossSourceMatch` ([internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go)). Added DB card metadata consistency validation (`bt.card_mask` vs `public.cards.masked_pan`), hard card mask/ID conflict rejection, strict submerchant/qualifier conflict rejection, and explicit `reconciliation_discrepancies` emission for unresolved out-of-bounds/ambiguous holds while preserving both pending and posted records without unsafe auto-settlement. |
| `ADV-71R1-002` | P2 | Remediated | Tightened Priority 2 batch multiplicity counting (`remainingCompatibleInBatch`) in `MatchStagedRows` ([internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go)) to enforce identical `BookingStatus`, `AccountAmountMinor`, `AccountCurrency`, canonicalized `RawDescription`, non-conflicting `SourceExternalID`, and strict `domain.AbsDuration(rows[j].TransactionTime, st.TransactionTime) <= 2s`, eliminating order-dependent conflation across distinct clearing-date siblings. |

---

## Detailed Remediation & Policy Rationale

### 1. `ADV-71R1-001` (P1) — Cross-Source Pending-to-Posted Settlement Safety

**Root Causes Fixed in `resolveCrossSourceMatch` (`internal/transaction/ingest.go`):**
1. **Unresolved Out-of-Bounds Amount Variance (`Hotel Deposit -45000 -> -40000` / `-100000 -> -102001`):**
   - Previously, pending holds failing `domain.IsSettlementAmountWithinBounds` were silently skipped via `continue`, leaving both transactions active with `0` `reconciliation_discrepancies` (`-85000` / `-202001` signed sum with zero operator visibility).
   - **Policy Decision:** Retained the conservative 2% (`SettlementGeneralBothChangedMaxBps = 200`) / currency minor-unit cap without relaxing bounds or forcing blind auto-settlement when both MCC and `external_auth_id` are absent (`Hotel Deposit` `-45000 -> -40000` is an 11.11% delta). Instead of dropping the mismatch silently, `resolveCrossSourceMatch` now leaves the CSV `pending` hold untouched, preserves/ingests the incoming `posted` event cleanly (`TransactionsUpdated = 0`, `TransactionsIngested = 1`), and inserts a durable, idempotent `reconciliation_discrepancies` record (`field = 'cross_source_identity'`, `recorded_value = 'pending_settlement_unresolved:amount_out_of_bounds'`, `incoming_value = '<minor> <cur> | <rawDesc>'`).
2. **Incomplete Card Identity Validation:**
   - Previously, `resolveCrossSourceMatch` only checked `cardID != nil && c.bt.CardID != nil && *cardID != *c.bt.CardID`, remaining blind when CSV rows had `card_id IS NULL` with `card_mask = '*1111'`, missing internal DB consistency checks between `bt.card_mask` and `c.masked_pan`, and ignoring multi-card ambiguity.
   - Now selects `bt.card_mask` and `c.masked_pan` (`LEFT JOIN public.cards`), queries the incoming card's `masked_pan` and account card multiplicity via `onlineAccountHasMultipleCards`, verifies internal DB `bt.card_mask` vs `c.masked_pan` parity via `domain.EvaluateCardMaskCompatibility`, rejects hard card ID/mask conflicts cleanly without skipping incoming transactions, and fails closed into `reconciliation_discrepancies` (`internal_card_inconsistency` or `card_identity_ambiguous`) on ambiguous or internally corrupted metadata.
3. **Permissive Merchant Matching (`descMatch || merchantMatch`):**
   - Replaced the legacy `descMatch || merchantMatch` check with shared `domain.EvaluateMerchantMatch` (extracted cleanly from `internal/statement/dedup.go` into [internal/domain/merchant.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go)), alongside safe CSV `" - "` comment-suffix compatibility (`domain.DescriptionsMatchCrossSource`) strictly when neither `merchant_name` nor `EvaluateMerchantMatch` reports conflicting qualifiers.
   - Generic shared `merchant_name` (`"Yandex"`) with conflicting qualifiers in `raw_description` (`"Yandex.Market"` vs `"Yandex.Taxi"`, `"Yandex Go"` vs `"Yandex Market"`), ambiguous translations (`"Ашан"` vs `"Auchan"`), intra-token mixed scripts, and numeric-only token overlaps are blocked from auto-settlement and flagged via `pending_settlement_unresolved:merchant_ambiguous_or_conflicting`. Same-status `"Yandex.Market"` vs `"Yandex.Taxi"` is never falsely deduplicated. Competing exact/ambiguous pending holds (`ambiguous_pending_candidates`) continue to fail closed cleanly.

**Before vs After DB State (PostgreSQL 16 Verification — `TestStage71R2_ADV71R1001_*`):**
- **Hotel Deposit (`-45000` CSV pending -> `-40000` Online posted, no MCC, no `external_auth_id`):**
  - **Before:** 2 `bank_transactions`, 2 `accounting_entries` (`SUM = -85000`), `0` `reconciliation_discrepancies`.
  - **After:** Pending hold stays `booking_status = 'pending'`, posted transaction ingested (`TransactionsUpdated = 0`, `TransactionsIngested = 1`), and `1` durable `reconciliation_discrepancies` row persisted (`pending_settlement_unresolved:amount_out_of_bounds`). Retry ingestion is idempotent (`TransactionsSkipped = 1`, `DiscrepanciesDetected` total in DB remains `1`).
- **2% Policy Parity (`-100000` -> `-102000` vs `-102001`):**
  - `-102000` settles in place (`TransactionsUpdated = 1`, `DiscrepanciesDetected = 0`).
  - `-102001` stays unresolved with explicit `amount_out_of_bounds` discrepancy (`TransactionsUpdated = 0`, `TransactionsIngested = 1`, `DiscrepanciesDetected = 1`).
- **Card & Merchant Matrices + Concurrency:** All 7 card-identity cases (including CSV `card_id=nil, card_mask="*1111"` vs Online `card2 *2222`, one-sided missing card on multi-card account, and corrupted `bt.card_id` vs `bt.card_mask`), all 8 merchant-identity cases, and 2 concurrent workers on the same account passed under `-race` with zero double-settlement and exact discrepancy deduplication.

---

### 2. `ADV-71R1-002` (P2) — Priority 2 Batch Multiplicity Conflation via Shared `SettledTime`

**Root Cause Fixed (`internal/statement/dedup.go`):**
- In `MatchStagedRows` Priority 2, `remainingCompatibleInBatch` iterated `j := i; j < len(rows); j++` checking only `rowFingerprints[j] == fp && !externalIDsConflict(...)`. Because `ComputeImportFingerprint` hashes `SettledTime` when present, distinct same-day batch purchases (e.g., `10:00` and `14:00` sharing midnight `SettledTime`) produced identical `fp`, allowing the `14:00` row to inflate `10:00` batch cardinality from `1` to `2 >= len(matchedTxs)` and trigger order-dependent false auto-skipping on `[10:00, 14:00]` vs `[14:00, 10:00]`.
- Updated `remainingCompatibleInBatch` to require exact parity across `BookingStatus`, `AccountAmountMinor`, `AccountCurrency`, `CanonicalizeDescription(RawDescription)`, non-conflicting `SourceExternalID`, AND `domain.AbsDuration(rows[j].TransactionTime, st.TransactionTime) <= 2*time.Second`.

**Before vs After DB State (PostgreSQL 16 Verification — `TestStage71R2_CSV_ADV71R1002_Priority2BatchMultiplicity`):**
- **Before (2 DB `10:00` rows, incoming `[10:00, 14:00]` sharing midnight `SettledTime`):** Row 0 (`10:00`) falsely returned `confirmed_duplicate / skip_duplicate`; reordering to `[14:00, 10:00]` changed verdict to `new / commit` + `potential_duplicate / pending`.
- **After:**
  - `[10:00, 14:00]` -> Row 0 (`10:00`) returns `potential_duplicate / pending`; Row 1 (`14:00`) returns `new / commit`.
  - `[14:00, 10:00]` -> Row 0 (`14:00`) returns `new / commit`; Row 1 (`10:00`) returns `potential_duplicate / pending` (fully order-independent).
  - Strict `2s` boundary (`<= 2s` matches, `2001ms` separates), MSK (`+03:00`) / UTC (`Z`) millisecond alignment, DST day transition (`America/New_York`), `1-vs-2` / `2-vs-1` / `2-vs-2+1` multiplicity mixes, and repeated ingestion after committing `14:00` all behave deterministically.

---

## Changed and Untracked Files

| Status | Path | Purpose |
| --- | --- | --- |
| Modified | [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go) | Unified merchant/card checks, internal card consistency check, and explicit unresolved settlement discrepancy logging (`ADV-71R1-001`) |
| Modified | [internal/statement/dedup.go](file:///Volumes/work/work/go/family-finance/internal/statement/dedup.go) | Delegated extracted merchant/card helpers to `internal/domain`; fixed Priority 2 `remainingCompatibleInBatch` (`ADV-71R1-002`) |
| Untracked | [internal/domain/merchant.go](file:///Volumes/work/work/go/family-finance/internal/domain/merchant.go) | Shared merchant classification, Unicode/Cyrillic-Latin normalization, card mask compatibility, and fail-closed settlement decision matrix |
| Untracked | [internal/transaction/stage71_r2_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r2_remediation_test.go) | PostgreSQL 16 integration & concurrency regression tests for `ADV-71R1-001` |
| Untracked | [internal/statement/stage71_r2_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r2_remediation_test.go) | PostgreSQL 16 integration regression tests for `ADV-71R1-002` |
| Untracked | [docs/audits/STAGE_7_1_R2_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R2_REMEDIATION_REPORT.md) | This remediation report |

---

## Verification Evidence

All checks were executed directly against live `PostgreSQL 16.16` (migration `31`, `dirty = f`) after all code and test edits completed:

1. `gofmt -l .` — exit `0` (empty output; all Go files formatted cleanly)
2. `git diff --check` — exit `0` (zero whitespace/conflict marker issues)
3. OpenAPI YAML check (`YAML.safe_load(..., aliases: true)` on `api.yaml` and `docs/openapi/v1.yaml`) — exit `0` (`YAML OK: api.yaml`, `YAML OK: docs/openapi/v1.yaml`)
4. `go vet ./...` — exit `0`
5. `go test -count=1 -p 1 ./...` — exit `0`, all 20 testable packages passed (`cmd/api` `9.694s`, `internal/domain` `0.775s`, `internal/statement` `23.970s`, `internal/transaction` `8.303s`, plus all remaining 16 `internal/*` packages)
6. `go test -race -count=1 -p 1 ./...` — exit `0`, all 20 testable packages passed under Go race detector (`cmd/api` `19.896s`, `internal/domain` `1.405s`, `internal/statement` `38.140s`, `internal/transaction` `12.536s`, plus all remaining 16 `internal/*` packages)

---

## Remaining Findings / Notes

- **Remaining P0 / P1 / P2 Findings:** `0` known open P0, P1, or P2 findings in scope for Stage 7.1-R2.
- **Preserved P3 / Informational Observation (`ADV-71-006`):** `bank_transactions.operation_type` CHECK constraint (`000001`) maps non-refund bank credits (`transfer_in`) to `accounting_entries.classification = 'transfer'`; documented for future schema evolution without modifying migration `000001`.
- **Release Gate Reminder:** Stage 7.1 remains **NOT ACCEPTED** until a fresh independent adversarial re-audit reviews these uncommitted changes and Stage 7.2 remains **NOT STARTED**.
