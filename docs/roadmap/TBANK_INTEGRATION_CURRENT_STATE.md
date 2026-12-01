# T-Bank Integration — Current Operational State Snapshot

- **As Of:** 2026-12-01 (Stage 7.1 ACCEPTED; Stage 7.2-A completed in `tbank-capture`; Stage 7.2-B `PENDING_MANUAL_DISCOVERY`)
- **Baselines:**
  - `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`): `master` @ `040c25b1803ad7726e1a137e297bf52583547819` (Stage 7.1 ACCEPTED `PASS WITH OBSERVATIONS`; docs-only alignment on this pass; PG `16.16`, `schema_migrations` = `31`, `dirty = false`)
  - `github.com/khaliullov/tbank-capture` (`/Volumes/work/work/go/tbank-capture`): Stage 7.2-A uncommitted passive `RequestObserver` & hardening changes over `3b125d6a43e6365d4fbaa3140e04407af756f100`
- **Reference Roadmap:** [TBANK_INTEGRATION_ROADMAP.md](file:///Volumes/work/work/go/family-finance/docs/roadmap/TBANK_INTEGRATION_ROADMAP.md)
- **Stage 7.1 Final Audit:** Stage 7.1 accepted at `040c25b1803ad7726e1a137e297bf52583547819` (`PASS WITH OBSERVATIONS`).

---

## 1. What Currently Works

- **CSV Import (`tbank_csv_v1` in `internal/statement/`):**
  - Upload (`POST /api/v1/imports`), UTF-8 BOM & Windows-1251 semicolon CSV parsing, strict `int64` minor-unit math (`domain.ParseMoney`), MSK -> UTC timestamp conversion, multi-account filtering by `Имя счёта`, `posted`/`pending`/`cancelled` lifecycle matching, `bank_transaction_fingerprint_aliases`, `SECURITY DEFINER` manual lifecycle overrides (`000024`–`000025`), staging preview/row editing (`PATCH /api/v1/imports/{id}/rows/{row_id}`), approval CAS (`approved_batch_revision`), and atomic ledger promotion.
- **Playwright Discovery Collector (`github.com/khaliullov/tbank-capture`):**
  - Persistent Chromium profile launch (`internal/browser`), XHR/Fetch JSON observation (`internal/capture`), domain & hardened auth-path/host exclusion filtering (including `/token/*` subpaths and `id.tbank.ru` telemetry ordering), credential key/token stripping enforcing configurable `MAX_JSON_DEPTH`, bounded queues (`256` + `128`), schema-only analysis, Markdown/JSON discovery reports, and Telegram status/control bot (`internal/telegram`).
  - **Stage 7.2-A Passive RequestObserver (`internal/capture/request_observer.go`):** Captures value-free request contracts (`Method`, `NormalizedPath`, query param names + value types + strict secret redaction, allowlisted request header names only) correlated into reports (`request_signatures`).
  - Has empirically captured *response* schemas for `GET /mybank/api/operations/timeline/public/legacy/v1/operations`, `GET /api/common/v1/accounts_light_ib`, `GET /api/common/v1/account_details_ib`, and `GET /api/common/v1/statements`; *request* contracts remain unverified until Stage 7.2-B manual user walkthrough.
- **Core Family-Finance Bank Infrastructure:**
  - PG16 schema (`000001`–`000029`) with `FORCE RLS`, `worker_jobs` claim/heartbeat worker (`internal/queue`), `SyncGate` (`internal/transaction/sync_gate.go`), AES-256-GCM encryption (`internal/crypto`), `PersonalClient` (`utls` + `accounts_light_ib` + `operations`), `DBSessionStore` (CAS), `DBAuthAttemptStore`, `fixture`/`mock` connectors, Stage 3 categorization/transfer matching, and Stage 4.0–4.4 `/api/v1` REST API.

---

## 2. What Can Be Tested Today

- **In `family-finance` (observed passing on clean `HEAD` `040c25b`):**
  - CSV statement tests, connector tests (`fixture`, `mock`, `tbank`, `tbank/personal`), and worker queue tests:
    - `go test -count=1 ./internal/statement ./internal/connector/... ./internal/queue` (all 7 packages `ok`)
  - Full suite + PostgreSQL 16.16 integration suites (`internal/transaction`, `internal/database`, `internal/api`, `cmd/api`, etc. — note `tbank/personal` tests run against `httptest` and pre-seeded `"tbank"` fixtures, not live `tbank.ru`).
- **In `tbank-capture` (Stage 7.2-A unit, security canary, Telegram middleware, CLI smoke, and headless Chromium Playwright integration tests):**
  - `go test -race -count=1 ./...` across all 6 packages (`cmd/tbank-capture`, `internal/browser`, `internal/capture`, `internal/config`, `internal/discovery`, `internal/telegram`).

---

## 3. What Is Blocking the Next Steps (`PENDING_MANUAL_DISCOVERY`)

1. **Completed in Stage 7.1 (Accepted) & Stage 7.2-A:**
   - Stage 7.1 cross-source CSV <-> Online settlement matching, ledger atomicity, and OpenAPI schema parity accepted at `040c25b`.
   - Stage 7.2-A passive redacted `RequestObserver`, capture/discovery/shutdown hardening, doc conflict resolution (`docs/tbank-personal-connector-spec.md` downgraded query/header/pagination claims to `UNKNOWN`/`HYPOTHESIS`), and test coverage (`authMiddleware`, CLI smoke, canary leak tests, Chromium integration).
2. **Unverified Live Request & Auth Contracts (`UNKNOWN` / `PENDING_MANUAL_DISCOVERY` — Blocks Stage 7.3+):**
   - Because live authenticated walkthrough (Stage 7.2-B) has not yet been run by the user, exact live query param names/formats (`start`/`end`/`from`/`to`?), pagination mechanics, required client headers (`x-app-version`, CSRF presence, etc.), live `WAITING` holds, and `401`/`403`/`429` error shapes remain `UNKNOWN` / `HYPOTHESIS`.
   - `HandleAuthSession` returns `501`, `DBSessionStore` & `tgRouter` are unwired at runtime, `tbank-capture` has zero integration with `family-finance`, `MapAccountItemToDTO` omits `cards[]` and sets `MaskedPAN: item.Card.Name` (`mapper.go:316`), and `DialTLSContext` bypasses `http.Transport.Proxy` (`transport.go:77`).

---

## 4. Next Recommended Implementation Stage

**Next Stage: `Stage 7.2-B — User-Driven Live Manual Discovery Walkthrough`** (safe manual browser navigation in `tbank-capture` with `/discovery_start` and `/discovery_stop` using the updated Stage 7.2-A `RequestObserver`, followed by analyzing generated reports before opening Stage 7.3).

---

## 5. Stage 7.1 Delivered Scope (Accepted at `040c25b`)

- `internal/statement/tbank_csv.go`, `internal/statement/dedup.go`, `internal/statement/service.go`
- `internal/transaction/ingest.go`, `internal/transaction/service.go`, `internal/transaction/validator.go`, `internal/transaction/dedup.go`
- `internal/connector/tbank/connector.go`, `internal/connector/tbank/personal/mapper.go`
- `migrations/000030_*.up.sql` & `.down.sql`, `migrations/000031_*.up.sql` & `.down.sql`
- `docs/openapi/v1.yaml` & `internal/api/openapi_test.go`
- Corresponding unit & PostgreSQL 16 integration tests (`internal/statement/*_test.go`, `internal/transaction/*_test.go`, `internal/database/migration_test.go`)

*(Stage 7.2-A touched docs only in `family-finance`; Stage 7.2-A code and tests live exclusively in `/Volumes/work/work/go/tbank-capture`.)*

---

## 6. Existing Tests That Must Remain Green

- `family-finance`:
  - `go test -count=1 -p 1 ./...` and `go test -race -count=1 -p 1 ./...` (all 20 packages)
  - `go test -count=1 ./internal/api/... ./internal/connector/...`
- `tbank-capture` (Stage 7.2-A complete; Stage 7.2-B manual discovery next):
  - `go test -count=1 -p 1 ./...` and `go test -race -count=1 ./...` (all 6 packages)
