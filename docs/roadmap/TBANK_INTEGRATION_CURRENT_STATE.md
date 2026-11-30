# T-Bank Integration — Current Operational State Snapshot

- **As Of:** 2026-11-30
- **Baselines Verified:**
  - `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`): `master` @ `4ee15a1d87f37182a1acfb4a863c2fe452882d59` (clean tree, PG `16.16`, `schema_migrations` = `29`, `dirty = false`)
  - `github.com/khaliullov/tbank-capture` (`/Volumes/work/work/go/tbank-capture`): `master` @ `3b125d6a43e6365d4fbaa3140e04407af756f100` (clean tree)
- **Reference Roadmap:** [TBANK_INTEGRATION_ROADMAP.md](file:///Volumes/work/work/go/family-finance/docs/roadmap/TBANK_INTEGRATION_ROADMAP.md)

---

## 1. What Currently Works

- **CSV Import (`tbank_csv_v1` in `internal/statement/`):**
  - Upload (`POST /api/v1/imports`), UTF-8 BOM & Windows-1251 semicolon CSV parsing, strict `int64` minor-unit math (`domain.ParseMoney`), MSK -> UTC timestamp conversion, multi-account filtering by `Имя счёта`, `posted`/`pending`/`cancelled` lifecycle matching, `bank_transaction_fingerprint_aliases`, `SECURITY DEFINER` manual lifecycle overrides (`000024`–`000025`), staging preview/row editing (`PATCH /api/v1/imports/{id}/rows/{row_id}`), approval CAS (`approved_batch_revision`), and atomic ledger promotion.
- **Playwright Discovery Collector (`github.com/khaliullov/tbank-capture`):**
  - Persistent Chromium profile launch (`internal/browser`), XHR/Fetch JSON observation (`internal/capture`), domain & hardened auth-path/host exclusion filtering (`commit 3b125d6`), credential key/token stripping, bounded queues (`256` + `128`), schema-only analysis (`AnalyzeJSON` never stores payload values), Markdown/JSON discovery reports, and Telegram status/control bot (`internal/telegram`).
  - Has empirically captured schemas for `GET /mybank/api/operations/timeline/public/legacy/v1/operations`, `GET /api/common/v1/accounts_light_ib`, `GET /api/common/v1/account_details_ib`, and `GET /api/common/v1/statements`.
- **Core Family-Finance Bank Infrastructure:**
  - PG16 schema (`000001`–`000029`) with `FORCE RLS`, `worker_jobs` claim/heartbeat worker (`internal/queue`), `SyncGate` (`internal/transaction/sync_gate.go`), AES-256-GCM encryption (`internal/crypto`), `PersonalClient` (`utls` + `accounts_light_ib` + `operations`), `DBSessionStore` (CAS), `DBAuthAttemptStore`, `fixture`/`mock` connectors, Stage 3 categorization/transfer matching, and Stage 4.0–4.4 `/api/v1` REST API.

---

## 2. What Can Be Tested Today

- **In `family-finance` (observed passing at `HEAD` `4ee15a1`):**
  - CSV statement tests, connector tests (`fixture`, `mock`, `tbank`, `tbank/personal`), and worker queue tests:
    - `go test -count=1 ./internal/statement ./internal/connector/... ./internal/queue` (all 7 packages `ok`)
  - Full suite + PostgreSQL 16.16 integration suites (`internal/transaction`, `internal/database`, `internal/api`, `cmd/api`, etc. — note `tbank/personal` tests run against `httptest` and pre-seeded `"tbank"` fixtures, not live `tbank.ru`).
- **In `tbank-capture` (observed passing at `HEAD` `3b125d6`):**
  - `go test -count=1 ./...` (`internal/browser`, `internal/capture`, `internal/config`, `internal/discovery`, `internal/telegram` all `ok`; `cmd/tbank-capture` has no tests).
  - *Caveat:* `internal/browser` tests mock preflight directories only (no real Chromium launch test); `internal/telegram` lacks `authMiddleware` and command handler tests.

---

## 3. What Is Blocking the Next Steps

1. **Cross-Source Double Counting & Ingestion Divergence (Blocks safe combined CSV + Online Sync — Immediate Stage 7.1 Target):**
   - `statement.ComputeImportFingerprint` (`internal/statement/dedup.go:934`) and `transaction.ComputeFingerprint` (`internal/transaction/dedup.go:17`) produce different hashes for the same transaction.
   - `IngestBatch` (`internal/transaction/ingest.go`) does not check `bank_transaction_fingerprint_aliases` or fuzzy matches against CSV-imported rows (`external_id = NULL`), **inserts `cancelled` rows directly into `accounting_entries`**, and ignores `OperationType` (`transfer_out`/`transfer_in`).
   - CSV Priority 4 (`dedup.go:2505`) filters `raw_description != $5`, letting identical descriptions with no `Сообщение` bypass fuzzy review when `ComputeImportFingerprint` misses an online-synced row.
2. **Two Critical Runtime Wiring / DB Privilege Bugs in `family-finance`:**
   - `Service.SyncConnection` (`internal/transaction/service.go:239`) looks up `conn.Provider` (`"tbank_personal"`) while `PersonalConnector.ProviderCode()` (`internal/connector/tbank/connector.go:65`) returns `"tbank"` -> `ErrConnectorNotFound`!
   - `Validator.finalizeReport` (`internal/transaction/validator.go:681-733`) runs as `family_worker` and updates `last_validated_at`, `last_validation_status`, `last_validation_report_id` on `bank_connections` without `family_worker` `UPDATE` grants (`000011`), silently ignoring the SQL failure (`_ = database.WithFamilyTx(...)`).
3. **Missing Statement OpenAPI Coverage:**
   - `PATCH /api/v1/imports/{id}/rows/{row_id}` (`internal/statement/handler.go:40`) is completely absent from `docs/openapi/v1.yaml`; existing `/imports*` entries lack request/response schemas.
4. **Unverified Live Request & Auth Contracts (Blocks Stage C / Go Client):**
   - `tbank-capture` has no `page.on('request')` observer -> query param names/values/formats for pagination & date filtering, required client headers (`x-app-version`, `w-csrf-token`, etc.), live `WAITING` holds, `401`/`403`/`429` error shapes, and interactive/MFA login flows remain `UNKNOWN` or `HYPOTHESIS`.
   - `HandleAuthSession` returns `501`, `DBSessionStore` & `tgRouter` are unwired at runtime, `tbank-capture` has zero integration with `family-finance`, `MapAccountItemToDTO` omits `cards[]` and sets `MaskedPAN: item.Card.Name` (`mapper.go:316`), and `DialTLSContext` bypasses `http.Transport.Proxy` (`transport.go:77`).

---

## 4. Next Recommended Implementation Stage

**Next Stage: `Stage 7.1 — CSV Fallback Completion & Shared Pipeline Dedup Unification`**

**Why `Stage 7.1` Must Come First:**
1. It requires **zero live bank capture** or external dependencies and immediately protects existing CSV users from double counting when online sync is enabled later.
2. It resolves the two dormant runtime defects (`Service.SyncConnection` provider mismatch + Migration `000030` `family_worker` `Validator` column grants + error handling) that would otherwise break Stage 7.3 Playwright sync and Stage 7.4 Go sync immediately upon activation.
3. It closes OpenAPI drift (`PATCH /imports/{id}/rows/{row_id}` + `/imports` schemas) so the `/api/v1` contract is complete before adding sync-bridge endpoints in Stage 7.3.

*(Immediately after Stage 7.1 passes audit: execute **Stage 7.2 — Passive Protocol Discovery Gate** in `tbank-capture` to capture `OnRequest` query keys/headers, pagination, date filters, pending holds, and error contracts before building Stage 7.3/7.4.)*

---

## 5. Expected Files & Packages to Change in Stage 7.1

- `internal/statement/tbank_csv.go`, `internal/statement/dedup.go`, `internal/statement/service.go`
- `internal/transaction/ingest.go`, `internal/transaction/service.go`, `internal/transaction/validator.go`, `internal/transaction/dedup.go`
- `internal/connector/tbank/connector.go`, `internal/connector/tbank/personal/mapper.go`
- `migrations/000030_*.up.sql` & `.down.sql` (granting `family_worker` narrow `UPDATE` on `last_validated_at`, `last_validation_status`, `last_validation_report_id`)
- `docs/openapi/v1.yaml` & `internal/api/openapi_test.go`
- Corresponding unit & PostgreSQL 16 integration tests (`internal/statement/*_test.go`, `internal/transaction/*_test.go`, `internal/database/migration_test.go`)

*(Respect all PostgreSQL trigger/security invariants and coordinate any edits to files carrying baseline integrity checks intentionally with updated test & audit records.)*

---

## 6. Existing Tests That Must Remain Green

- `family-finance`:
  - `go test -count=1 -p 1 ./...` and `go test -race -count=1 -p 1 ./...` (all 20 packages)
  - Particularly: `internal/statement/...`, `internal/transaction/...`, `internal/database/...` (`TestMigrations_Up_Down_Up` updated cleanly to v30), `internal/categorizer/...`, `internal/transfermatch/...`, `internal/api/...` (`TestOpenAPIV1ContractValidation`, `TestOpenAPIV1ProblemCodesMatchCodebase`), and `cmd/api/...` (`TestStage41*`, `TestStage42*`, `TestStage43*`, `TestStage44*`)
- `tbank-capture` (unchanged in Stage 7.1, targeted next in Stage 7.2):
  - `go test -count=1 ./...`
