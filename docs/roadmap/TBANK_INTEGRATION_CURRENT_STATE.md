# T-Bank Integration — Current Operational State Snapshot

- **As Of:** 2026-11-30 (Updated post-Stage 7.1 implementation, pending independent audit)
- **Baselines Verified:**
  - `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`): `master` (uncommitted Stage 7.1 changes over `64b81dd4406f2ca207437f6cd7a9c9d8656f9899`, PG `16.16`, `schema_migrations` = `30`, `dirty = false`)
  - `github.com/khaliullov/tbank-capture` (`/Volumes/work/work/go/tbank-capture`): `master` @ `3b125d6a43e6365d4fbaa3140e04407af756f100` (clean tree)
- **Reference Roadmap:** [TBANK_INTEGRATION_ROADMAP.md](file:///Volumes/work/work/go/family-finance/docs/roadmap/TBANK_INTEGRATION_ROADMAP.md)
- **Stage 7.1 Report:** [STAGE_7_1_IMPLEMENTATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_IMPLEMENTATION_REPORT.md)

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

## 3. What Is Blocking the Next Steps (Remaining Post-Stage 7.1)

1. **Resolved in Stage 7.1 (Pending Independent Audit):**
   - Cross-source CSV <-> Online deduplication, `cancelled` -> `'excluded'` & `OperationType` (`transfer_*`/`card_check`) accounting classification in `IngestBatch`, `PersonalConnector` canonical `"tbank_personal"` + legacy `"tbank"` alias resolution via `connector.Registry`, Migration `000030` `family_worker` validation column grants + `Validator.finalizeReport` error propagation, unique CSV `card_mask` -> `card_id` resolution, uniform `10 MiB` (`MaxStatementUploadBytes`) upload limit, and complete `/imports*` + `PATCH /imports/{id}/rows/{row_id}` OpenAPI schemas are implemented in the working tree.
2. **Unverified Live Request & Auth Contracts (Blocks Stage 7.2+ / Go Client):**
   - `tbank-capture` has no `page.on('request')` observer -> query param names/values/formats for pagination & date filtering, required client headers (`x-app-version`, `w-csrf-token`, etc.), live `WAITING` holds, `401`/`403`/`429` error shapes, and interactive/MFA login flows remain `UNKNOWN` or `HYPOTHESIS`.
   - `HandleAuthSession` returns `501`, `DBSessionStore` & `tgRouter` are unwired at runtime, `tbank-capture` has zero integration with `family-finance`, `MapAccountItemToDTO` omits `cards[]` and sets `MaskedPAN: item.Card.Name` (`mapper.go:316`), and `DialTLSContext` bypasses `http.Transport.Proxy` (`transport.go:77`).

---

## 4. Next Recommended Implementation Stage

**Next Stage (once Stage 7.1 independent audit passes): `Stage 7.2 — Passive Protocol Discovery Gate via Playwright`** (`tbank-capture`) to capture `OnRequest` query keys/headers, pagination, date filters, pending holds, and error contracts before building Stage 7.3/7.4.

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
