# Stage 7.1-R3 — Targeted Remediation Report (`ADV-71R2-001`)

## Status & Governance

- **Repository:** `github.com/khaliullov/family-finance`
- **Branch & Base Commit:** `master` tracking `origin/master` at `129d1dc36984744b84e5cb06e41e9a0047b194d5` (`docs(audit): record Stage 7.1-R2 independent adversarial audit report`). *(Baseline note: prompt cited R2 remediation commit `d861782136a569d32200a558520afd065bc17711`, which is `129d1dc^`; `129d1dc` committed the Stage 7.1-R2 audit report cleanly on top of `d861782`.)*
- **Final Commit Status:** Changes are **uncommitted and unpushed** in the local working tree over `129d1dc`.
- **PostgreSQL:** `PostgreSQL 16.16 on aarch64-unknown-linux-musl, compiled by gcc (Alpine 15.2.0) 15.2.0, 64-bit` (`shared-postgres`; `family_finance_migration_test`, `schema_migrations` version `31`, `dirty = f`)
- **Stage 7.1 Acceptance Status:** Pending fresh independent adversarial audit; Stage 7.2 has **NOT** started.
- **Schema / Historical Integrity:** Zero migrations added or edited (`000001`–`000031` untouched); historical audit reports untouched.

---

## Root Cause & Targeted Fix (`ADV-71R2-001`, P2)

### Root Cause
In [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go), `resolveCrossSourceMatch` computed `csvCommentDescMatch := descCrossMatch && !ev.HasConflictingTokens && !merchantOnlyConflict` via `domain.DescriptionsMatchCrossSource` (`SplitCSVDescriptionCandidates`, which strips `" - <suffix>"`). It then used `csvCommentDescMatch` to bypass `ev.Classification == domain.MerchantContradictory`, override `!ev.AutoSettleEligible`, and skip exact-amount enforcement for `MerchantProbableMatch` during `pending -> posted` and `pending -> cancelled` transitions. Consequently, an unlinked CSV `pending` hold with a generic/stopword description and `merchant_name = NULL` (e.g., `"Purchase"`, `-45000 RUB`) was falsely auto-settled by `"Purchase - Hotel"` (`merchant_name = "Hotel"`, `-44500 RUB`), contradicting `internal/statement/dedup.go` Priority 3.

### Remediation Implemented
1. **Removed Comment-Suffix Shortcut from All Pending Transitions ([ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L887-L990)):**
   - Canonical `domain.EvaluateMerchantMatch` now governs `pending -> posted` and `pending -> cancelled` transitions exclusively (`AutoSettleEligible && Classification >= MerchantProbableMatch`, exact amount required for `MerchantProbableMatch`).
   - When `ev.Classification == domain.MerchantContradictory` occurs on a `pending -> posted` hold that shares a `" - "` CSV comment prefix (`descCrossMatch == true`) with compatible card identity inside the lifecycle window, `resolveCrossSourceMatch` fails closed into `unresolvedPending` (`pending_settlement_unresolved:merchant_ambiguous_or_conflicting`), keeping the pending hold `pending`, ingesting the posted transaction cleanly, and recording a durable, idempotent `reconciliation_discrepancies` entry.
   - Completely unrelated merchants (`descCrossMatch == false`, e.g., `"ООО Альфа"` vs `"ООО Бета"`) still skip candidate matching without spurious discrepancies.
2. **Restricted Same-Status Comment Bridge ([ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1009-L1021), [`sameStatusMerchantNamesCompatible`](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go#L1362-L1375)):**
   - Restricted exclusively to exact same-status duplicates (`c.bt.BookingStatus == bookingStatus`) with `txClose` (`<= 2s`), exact account/operation amount and currency parity (`c.amountExact`), zero card conflicts/ambiguities, zero conflicting tokens (`!ev.HasConflictingTokens`), and strict `sameStatusMerchantNamesCompatible` parity (preventing unshared significant `merchant_name` metadata such as `NULL` vs `"Hotel"` or conflicting merchant names from bridging on `" - "` suffixes).

---

## P3 Observation (`ADV-71R2-002`) Disposition

- **Observed Behavior (Documented, Not Expanded):** Verified and documented in [internal/statement/stage71_r3_observation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r3_observation_test.go). When DB holds two `posted` `10:00` rows carrying distinct `external_id`s (`ext_1`, `ext_2`) sharing a `SettledTime` fingerprint and an incoming CSV batch supplies `[10:00 (SourceExternalID=nil), 10:00 (SourceExternalID='ext_3_new')]`, Priority 2's `remainingCompatibleInBatch` checks `externalIDsConflict(rows[j].SourceExternalID, st.SourceExternalID)` (`false` when `st.SourceExternalID == nil`), counting `row1` even though `ext_3_new` conflicts with `matchedTxs`'s `ext_1`/`ext_2`.
- **Bounded Impact & Risk:** All 3 distinct real transactions end up accurately persisted (`row0` deduplicates `ext_1`; `row1` commits `ext_3_new`; `0` lost transactions and `0` double-counts). The sole consequence is that `row0` auto-confirmed against `ext_1` instead of queuing for manual disambiguation between `ext_1` and `ext_2`. Preserved untouched in Stage 7.1-R3 as an explicitly bounded P3 observation.

---

## Files Modified & Added (Uncommitted over `129d1dc`)

- Modified: [internal/transaction/ingest.go](file:///Volumes/work/work/go/family-finance/internal/transaction/ingest.go)
- Added: [internal/transaction/stage71_r3_remediation_test.go](file:///Volumes/work/work/go/family-finance/internal/transaction/stage71_r3_remediation_test.go) (`TestStage71R3_ADV71R2001_ExactExploitAndRetryIdempotency`, `TestStage71R3_ADV71R2001_AdversarialMatrix`)
- Added: [internal/statement/stage71_r3_observation_test.go](file:///Volumes/work/work/go/family-finance/internal/statement/stage71_r3_observation_test.go) (`TestStage71R3_ADV71R2002_P3BoundedObservation`)
- Added: [docs/audits/STAGE_7_1_R3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_R3_REMEDIATION_REPORT.md)

---

## Verification Command Results (PostgreSQL 16.16)

1. `gofmt -l .` — clean (`0` files)
2. `git diff --check` — exit `0`
3. OpenAPI YAML check (`YAML.safe_load` on `api.yaml` and `docs/openapi/v1.yaml`) — `YAML OK` (exit `0`)
4. `go vet ./...` — exit `0`
5. `go test -count=1 -p 1 ./...` — exit `0`, **20/20** packages passed (`internal/transaction` `8.760s`, `internal/statement` `24.386s`, `internal/database` `9.671s`, `internal/domain` `0.343s`, `cmd/api` `9.914s`)
6. `go test -race -count=1 -p 1 ./...` — exit `0`, **20/20** packages passed under `-race` (`internal/transaction` `13.328s`, `internal/statement` `38.106s`, `internal/database` `12.807s`, `internal/domain` `1.394s`, `cmd/api` `20.189s`)
