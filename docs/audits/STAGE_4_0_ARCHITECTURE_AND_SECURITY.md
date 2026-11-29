# Stage 4.0 — REST API Architecture, Contract & Security Foundation

> **Repository:** `github.com/khaliullov/family-finance`  
> **Stage:** 4.0 — REST API Architecture, Contract & Security Foundation  
> **Baseline Commit:** `da45af548c839e49f6c4408151a6922e1c8e1b92` (`master == origin/master == origin/HEAD`)  
> **Database Baseline:** PostgreSQL `16.16`, Migrations `000001`–`000027`, `schema_migrations.version = 27`, `dirty = false`  
> **Fingerprint Compatibility Baseline:** `41891c3e6406663624176b5d9ffaa76dbabadf02`  
> **Scope:** Production-ready HTTP/REST API architecture, versioned `/api/v1` contract, security middleware, authorization & error foundation, implemented-only OpenAPI 3.1 contract, and narrow initial Stage 4.0 read/health endpoints with live PostgreSQL 16 verification.

---

## 1. Baseline

Verified prior to any Stage 4.0 edits:

| Check | Verified State |
|---|---|
| Branch | `master` |
| `HEAD` | `da45af548c839e49f6c4408151a6922e1c8e1b92` (`fix(categorizer,transfermatch): close Stage 3.3 final release-gate P1 findings`) |
| `origin/master` & `origin/HEAD` | Identical to `HEAD` (`da45af548c839e49f6c4408151a6922e1c8e1b92`) |
| Working tree | Clean before Stage 4.0 start |
| PostgreSQL engine | `PostgreSQL 16.16` |
| Applied migrations | `000001` through `000027` (`version = 27`, `dirty = false`) |
| Go toolchain | `go1.27.4` |
| External Go dependencies (`go.mod`) | Zero third-party web frameworks (`golang-jwt/jwt/v5`, `golang-migrate/migrate/v4`, `google/uuid`, `jackc/pgerrcode`, `jackc/pgx/v5`, `refraction-networking/utls`, `golang.org/x/crypto`, `golang.org/x/text`) |
| Prior formal gates preserved untouched | `STAGE_6B_FORMAL_CLOSURE.md`, `STAGE_3_VERIFICATION_REPORT.md`, `STAGE_3_1_INDEPENDENT_AUDIT.md`, `STAGE_3_2_FINAL_ACCEPTANCE_AUDIT.md`, `STAGE_3_3_FINAL_RELEASE_GATE.md` |

Stage 4.0 introduces **zero new third-party dependencies** and **zero database migrations** (schema version remains `27`).

---

## 2. Existing Architecture

The repository uses a modular Go stdlib architecture wired through explicit dependency injection in `cmd/api/main.go`:

- **HTTP transport:** Go 1.22+ `net/http.ServeMux` with method+path pattern routing (`"GET /api/v1/..."`), strict `http.Server` timeouts (`ReadHeaderTimeout=5s`, `ReadTimeout=15s`, `WriteTimeout=30s`, `IdleTimeout=60s`), and graceful `SIGINT`/`SIGTERM` shutdown.
- **Database isolation (`internal/database`):**
  - Dual connection pools: `family_app` (`database.NewPool`) for HTTP API execution and `family_worker` (`database.NewWorkerPool`) for background queue processing.
  - Both pools execute fail-closed startup catalog verification (`ValidatePoolSecurity` / `ValidateWorkerPoolSecurity`), asserting `FORCE ROW LEVEL SECURITY` and exact policies across all 18 tenant tables, non-superuser roles, and absence of `BYPASSRLS`.
  - Transaction-scoped tenant context via `WithFamilyTx` / `WithFamilyUserTx` / `WithUserTx`, injecting `SELECT set_config('app.current_family_id', $1, true)` (transaction-local, automatically cleared on `COMMIT`/`ROLLBACK`).
- **Authentication (`internal/auth`):**
  - Argon2id password hashing (RFC 9106: 64 MiB, 3 iterations, 4 threads) with 10–128 char bounds and timing-equalized `DummyVerify`.
  - HS256 JWT access tokens (15m TTL, strict `alg=HS256`, issuer/audience/leeway validation).
  - Opaque 256-bit refresh tokens stored strictly as SHA-256 hashes in `public.user_sessions` with atomic rotation and session-chain replay revocation via `auth_sec.rotate_refresh_token`.
  - `AuthMiddleware` validates JWT claims AND checks live membership in `public.family_members` on every request (including optional `X-Family-ID` switching), populating `UserID`, `FamilyID`, and `Role` in request context.
  - Memory-bounded sliding-window rate limiting (`BoundedMemoryRateLimiter`) on `/auth/register`, `/auth/login`, and `/auth/refresh`.
- **Existing Domain Modules:**
  - `internal/domain`: exact `int64` `Money` (zero floats), ISO 4217 currency validation, `TransactionView`, lifecycle invariants.
  - `internal/account`: accounts, masked cards (PCI-safe PAN rejection), epistemic balance calculation (`known`/`unknown`/`unavailable`), HTTP handler.
  - `internal/transaction`: bank connections, sync gate/fencing, ingestion, deduplication (`CanonicalizeDescription` & `ComputeImportFingerprint`), HTTP handler.
  - `internal/statement`: multipart CSV/XLSX statement staging, preview, row edits, approval, atomic promotion, reconciliation override, HTTP handler.
  - `internal/categorizer`: Stage 3 deterministic 5-tier categorization engine, rule CRUD, manual category protection (`trg_accounting_entries_category_guard`), account-first lock ordering.
  - `internal/transfermatch`: Stage 3 conservative 3-tier transfer matcher, credit card repayment specialization, symmetric rejection (`transfer_rejections`), atomic confirm/reject/manual-link, `match_explanation` JSONB.
  - `internal/queue`: PostgreSQL `public.worker_jobs` queue with `queue_sec.claim_next_worker_job` (`FOR UPDATE SKIP LOCKED`), lease expiration (`locked_until`), `claim_token` fencing, exponential backoff, and dead-lettering (`discarded`).

---

## 3. API Architecture

Stage 4.0 builds strictly on top of Go stdlib `net/http` (`http.ServeMux`) without introducing a competing web framework (e.g. Chi/Gin/Echo). New shared HTTP infrastructure lives in `internal/api`:

```
HTTP Client
  │
  ▼
[Stage 4.0 Outer Middleware Chain — internal/api/middleware.go]
  1. RequestIDMiddleware       (sanitize/generate X-Request-ID; propagate in context & response)
  2. RecoveryMiddleware        (recover panics -> RFC 7807 500 with request_id, zero trace leakage)
  3. SecurityHeadersMiddleware (nosniff, X-Frame-Options: DENY, Referrer-Policy, no-store, strict CSP)
  4. CORSMiddleware            (opt-in exact allowlist only; wildcard '*' rejected/ignored)
  5. RequestLoggingMiddleware  (structured slog with status/bytes/duration_ms; zero secrets/headers/bodies)
  6. TimeoutMiddleware         (25s context deadline inside http.Server 30s WriteTimeout)
  │
  ▼
[http.ServeMux — /api/v1/* + preserved legacy routes]
  │
  ├── Unauthenticated probes: GET /api/v1/health, GET /api/v1/ready
  ├── Auth endpoints: /api/v1/auth/* (rate-limited public + authenticated /me, /sessions)
  └── Authenticated tenant endpoints:
        auth.AuthMiddleware(jwtMgr, authRepo)
          │  (verifies HS256 JWT + live public.family_members membership -> UserID, FamilyID, Role)
          ▼
        api.RequireRolesMiddleware(...)
          │  (explicit per-route RBAC: owner / partner / viewer)
          ▼
        HTTP Handler (transport + strict DTO validation + pagination parsing ONLY; zero SQL / business logic)
          │
          ▼
        Domain Service / Read Repository (categorizer.Service, transfermatch.Service, account.Service, CategoryReader)
          │
          ▼
        database.WithFamilyTx / WithFamilyUserTx (appPool as family_app, transaction-local GUC + FORCE RLS)
```

### Layer Separation Guarantees
- **HTTP handlers (`internal/api/handler.go`)** contain **zero SQL** and **zero financial business logic**.
- **Read-only persistence adapters (`internal/api/category_reader.go`)** isolate SQL queries behind injected interfaces (`CategoryReader`), executing strictly inside `database.WithFamilyTx`.
- **Stage 3 domain services (`internal/categorizer.Service`, `internal/transfermatch.Service`)** are injected unchanged via narrow interfaces (`RuleLister`, `SuggestedTransferLister`), preserving Stage 3 locking, matching, audit, and RLS semantics with zero duplication.

---

## 4. Authentication & Authorization Model

Stage 4.0 reuses `internal/auth` directly and layers explicit per-endpoint RBAC in `internal/api/authz.go`:

| Identity / Trust Level | Source of Truth | Enforcement Mechanism |
|---|---|---|
| **Unauthenticated** | No token | Allowed only on `/health`, `/ready`, `/api/v1/health`, `/api/v1/ready`, `/api/v1/auth/{register,login,refresh,logout}` |
| **Authenticated User** | Signed HS256 JWT (`sub`, `user_id`, `family_id`) | `auth.AuthMiddleware` rejects missing/expired/tampered/wrong-alg tokens with `401` |
| **Family Membership** | Live DB check on `public.family_members` | `auth.AuthMiddleware` validates `(user_id, target_family_id)` on every request; unauthorized `X-Family-ID` returns `403` |
| **Family Owner (`owner`)** | `family_members.role = 'owner'` | `api.RequireOwner(p)` / `RequireRolesMiddleware(RoleOwner)` — full family administration, member management, all write actions |
| **Family Partner (`partner`)** | `family_members.role = 'partner'` | `api.RequireWriteAccess(p)` / `RequireRolesMiddleware(RoleOwner, RolePartner)` — standard family financial mutations; cannot mutate another member's personal resources |
| **Family Viewer (`viewer`)** | `family_members.role = 'viewer'` | Read-only access (`GET /api/v1/categories`, `/api/v1/rules`, `/api/v1/transfers/suggested`, etc.); blocked with `403` on write routes via `RequireRolesMiddleware(RoleOwner, RolePartner)` |
| **Personal Resource Ownership** | `created_by_user_id` / `owner_user_id` | `api.CanMutatePersonalResource(p, resourceOwnerID)` plus service-level checks (e.g., `categorizer.ErrRuleForbidden` for `scope='user'` rules owned by another user) |
| **Worker / Service Identity** | Separate `family_worker` DB pool (`WORKER_DATABASE_URL`) | Never accessible via HTTP; cannot be spoofed by `family_app`; `queue_sec.claim_next_worker_job` executable only by `family_worker` |

### Anti-Spoofing Rules
- `user_id`, `family_id`, `role`, and `actor_id` are **never** accepted from request JSON bodies or query strings as authorization truth.
- `X-Family-ID` is treated strictly as a **selector** verified against `public.family_members` inside `AuthMiddleware`.
- `DecodeStrictJSON` enforces `DisallowUnknownFields()`, causing forged `family_id` or `user_id` fields in JSON mutation bodies to fail fast with `400 UNKNOWN_FIELD`.

---

## 5. Tenant Security

Defense-in-depth multi-tenant isolation spans three independent boundaries:

1. **Middleware Boundary (`auth.AuthMiddleware`):** Validates JWT signature/expiry and confirms live `family_members` membership for the active family.
2. **Application Transaction Boundary (`database.WithFamilyTx` / `WithFamilyUserTx`):** Rejects nil `familyID`/`userID` (`ErrNilFamilyID` → `401`) and injects `SELECT set_config('app.current_family_id', $1, true)` strictly transaction-locally (`is_local = true`). Upon `COMMIT`, `ROLLBACK`, or recovered panic, PostgreSQL resets the GUC automatically before returning the connection to `pgxpool`.
3. **PostgreSQL 16 Enforcement (`FORCE ROW LEVEL SECURITY`):** Every tenant table enforces RLS policies bound to `NULLIF(current_setting('app.current_family_id', true), '')::uuid`. Queries executed outside a tenant transaction see **0 rows** (verified by live integration test `fail_closed_tenant_context_and_worker_role`). Composite foreign keys `(family_id, id)` prevent cross-tenant references even under malformed UUID inputs.

Cross-tenant resource IDs return `404 NOT_FOUND` (indistinguishable from non-existent IDs) rather than confirming existence.

---

## 6. Endpoint Inventory

### A. Implemented in Stage 4.0 (Versioned `/api/v1` Foundation)

| Method | Path | Auth / Role | Backing Service / Adapter | Pagination / Filters |
|---|---|---|---|---|
| `GET` | `/api/v1/health` | Unauthenticated | `api.Handler.HandleHealth` | None |
| `GET` | `/api/v1/ready` | Unauthenticated | `pgxpool.Pool.Ping` (2s timeout) | None |
| `GET` | `/api/v1/categories` | `owner`, `partner`, `viewer` | `api.PostgresCategoryReader` (`WithFamilyTx`) | Keyset cursor (`is_system DESC, name ASC, id ASC`), `limit` 1..100, `type` ∈ `{expense,income,transfer}` |
| `GET` | `/api/v1/rules` | `owner`, `partner`, `viewer` | `categorizer.Service.ListRules` | Keyset cursor (`priority ASC, created_at ASC, id ASC`), `limit` 1..100, `scope`, `rule_type`, `is_active` |
| `GET` | `/api/v1/transfers/suggested` | `owner`, `partner`, `viewer` | `transfermatch.Service.ListSuggestedMatches` | Keyset cursor (`confidence_score DESC, created_at ASC, id ASC`), `limit` 1..100 |

### B. Previously Implemented (Preserved & Wrapped by Stage 4.0 Middleware Chain)

- **Health (Legacy Root):** `GET /health`, `GET /ready`
- **Auth (`/api/v1/auth/*`):** `POST /register`, `POST /login`, `POST /refresh`, `POST /logout`, `GET /me`, `GET /sessions`, `DELETE /sessions/{id}`
- **Accounts & Cards (`/api/v1/accounts/*`, `/api/v1/cards/*`):** `GET/POST /accounts`, `GET/PATCH /accounts/{id}`, `POST /accounts/{id}/archive`, `GET /accounts/{id}/balance`, `GET/POST /accounts/{id}/cards`, `GET/PATCH /cards/{id}`, `POST /cards/{id}/close`
- **Bank Connections (`/api/v1/connections/*`):** providers, CRUD, auth start/status/session/cancel, validation trigger/status/reports, reconnect, approve-initial-import, sync trigger
- **Statement Imports (`/api/v1/imports/*`):** upload, list, get, preview, row update, approve, promote/confirm, cancel, override

### C. Intentionally Deferred to Stages 4.1–4.4

| Domain | Deferred Endpoints | Target Sub-Stage | Justification |
|---|---|---|---|
| Legacy Handler Hardening | Migrate `auth`/`account`/`transaction`/`statement` handlers to shared `internal/api` RFC 7807 helper, `DecodeStrictJSON`, and viewer RBAC middleware | **Stage 4.1** | Keeps Stage 4.0 diff minimal and avoids unintended regressions in existing handler test suites |
| Transactions & Transfers Read | `GET /api/v1/transactions` (keyset paginated `TransactionView`), `GET /api/v1/transactions/{id}`, `GET /api/v1/transfers` (all statuses), `GET /api/v1/transfers/{id}` | **Stage 4.2** | Requires dedicated `TransactionView` query repository (`bank_transactions` + `accounting_entries` + splits) not yet exposed as a read service |
| Analytics Read | `GET /api/v1/analytics/summary`, `GET /api/v1/analytics/categories`, `GET /api/v1/analytics/net-worth` backed by `v_family_real_expenses` & `v_family_balance_summary` | **Stage 4.2** | Requires dedicated `internal/analytics` service |
| Financial Mutations | `POST/PATCH/DELETE /api/v1/rules`, `PATCH /api/v1/transactions/entries/{id}/category` (`SetManualCategory`), `PATCH /api/v1/transactions/entries/{id}`, `POST /api/v1/transactions/entries/{id}/split`, `POST /api/v1/transfers/{id}/confirm`, `POST /api/v1/transfers/{id}/reject`, `POST /api/v1/transfers/manual-link`, `POST/PATCH/DELETE /api/v1/categories` | **Stage 4.3** | State-changing mutations require dedicated concurrency, idempotency, RBAC, and audit integration suites |
| Async Job Dispatch | `POST /api/v1/jobs/categorize`, `POST /api/v1/jobs/match-transfers`, `GET /api/v1/jobs/{id}`, post-promotion/post-sync automatic job enqueueing | **Stage 4.4** | Requires worker handler registration and deduplicated job enqueueing semantics |

---

## 7. DTO Conventions

1. **Explicit Wire DTOs:** Handlers serialize explicit DTO structs (`HealthResponse`, `ReadyResponse`, `CategoryDTO`, `CategorizationRuleDTO`, `TransferMatchDTO`, `TransferMatchExplanationDTO`, `MoneyDTO`, `PageResponse[T]`) rather than raw persistence rows, preventing accidental leakage of internal columns (`family_id` redundancy, raw payloads, credentials, internal flags).
2. **Money Representation (Zero Floats):**
   - Monetary values are represented strictly as signed 64-bit integer minor units (`int64`, suffix `*_minor`) paired with an explicit uppercase 3-letter ISO 4217 `currency` code (validated via `domain.ValidateCurrency`).
   - **Sign convention (preserved verbatim from `internal/domain` and `bank_transactions`/`accounting_entries`):**
     - Negative (`< 0`) = outflow / debit / expense (e.g., `-125050` RUB = `-1,250.50 RUB` debit).
     - Positive (`> 0`) = inflow / credit / refund / income (e.g., `+500000` RUB = `+5,000.00 RUB` credit).
     - Zero (`0`) = permitted only for card verification holds (`operation_type = 'card_check'`) or zero fees (`fee_minor = 0`).
   - `confidence_score` is serialized as an exact `NUMERIC(5,2)` decimal string (`"98.50"`, `"100.00"`), parsed via integer basis points (`0..10000`) — never `float32`/`float64`.
3. **Timestamps:** Always RFC 3339 normalized to UTC (`time.UTC`, e.g. `2026-03-10T12:00:00Z`).
4. **Empty Collections vs Nulls:** Paginated `items` and nested arrays (`evidence_codes`) always serialize as `[]` (never JSON `null`). Optional scalar fields use pointers with `omitempty` or explicit `null` when absence carries epistemic meaning (e.g. unknown account balances).
5. **Strict JSON Decoding (`DecodeStrictJSON`):**
   - `Content-Type` must be `application/json` (415 otherwise).
   - Hard cap `http.MaxBytesReader` (default `1 MiB`, 413 on overflow).
   - `DisallowUnknownFields()` (400 `UNKNOWN_FIELD`).
   - Single JSON document only — trailing tokens rejected with `400 TRAILING_DATA`.

---

## 8. Error Contract (RFC 7807)

All Stage 4.0 errors serialize as `Content-Type: application/problem+json; charset=utf-8`:

```json
{
  "type": "https://familyfinance.local/errors/bad-request",
  "title": "Bad Request",
  "status": 400,
  "code": "INVALID_PAGINATION",
  "detail": "invalid pagination limit",
  "instance": "/api/v1/categories",
  "request_id": "req-00000000-0000-4000-8000-000000000001",
  "invalid_params": [
    {
      "name": "limit",
      "reason": "must be an integer between 1 and 100"
    }
  ]
}
```

### Canonical HTTP Status Mapping (`internal/api/errors.go`)

| HTTP Status | Code | Mapped Conditions |
|---|---|---|
| `400` | `BAD_REQUEST`, `VALIDATION_ERROR`, `UNKNOWN_FIELD`, `TRAILING_DATA`, `INVALID_UUID`, `INVALID_CURSOR`, `INVALID_PAGINATION`, `INVALID_FILTER` | Malformed JSON, unknown fields, trailing tokens, bad UUID/cursor/filter/limit, PG `22P02` |
| `401` | `UNAUTHORIZED` | Missing/invalid/expired JWT, revoked/replayed session, `ErrNilFamilyID`/`ErrNilUserID` |
| `403` | `FORBIDDEN` | Unauthorized `X-Family-ID`, insufficient family role (`viewer` on write), `categorizer.ErrRuleForbidden` |
| `404` | `NOT_FOUND` | `pgx.ErrNoRows`, `ErrAccountNotFound`, `ErrRuleNotFound`, `ErrMatchNotFound`, cross-tenant hidden resources |
| `409` | `CONFLICT` | Duplicate email, `ErrAccountArchived`, `ErrManualCategoryLock`, `ErrTransactionAlreadyLinked`, `ErrInvalidMatchTransition`, PG `23505` / `40001` / `40P01` |
| `413` | `PAYLOAD_TOO_LARGE` | `*http.MaxBytesError` exceeding body limit |
| `415` | `UNSUPPORTED_MEDIA_TYPE` | Non-`application/json` Content-Type on JSON endpoints |
| `422` | `UNPROCESSABLE_ENTITY` | Semantic validation (`ErrInvalidRule`, `ErrInvalidTransferPair`, `ErrNegativeFee`, `ErrInvalidCurrency`, `ErrCurrencyMismatch`, PG `23503` / `23514`) |
| `429` | `RATE_LIMITED` | Sliding-window rate limit exceeded (includes `Retry-After`) |
| `500` | `INTERNAL_ERROR` | Unexpected internal error / recovered panic (static safe message only) |
| `503` | `SERVICE_UNAVAILABLE` | Readiness DB down, `context.DeadlineExceeded`, PG `57P01`–`57P03` / `53300` |

**Zero-Leakage Guarantee:** `MapDomainError` NEVER echoes `pgconn.PgError.Message`, `Detail`, `ConstraintName`, SQL statements, stack traces, secrets, or raw bank payloads.

---

## 9. Pagination & Query Safety

Implemented in `internal/api/pagination.go` and `internal/api/request.go`:

- **Strategy:** Opaque base64url keyset/cursor pagination (`KeysetCursor{v, s, id, ...}`) with a mandatory UUID tie-breaker (`id ASC`) on every collection.
- **Bounded Page Sizes:** `DefaultPageLimit = 50`, `MaxPageLimit = 100`. Requests with `limit < 1`, `limit > 100`, or non-integer `limit` return `400 INVALID_PAGINATION`. Unbounded listing is prohibited.
- **Cursor Integrity & Anti-Replay:**
  - Maximum encoded cursor length: `512` bytes.
  - Strict version check (`v = 1`), `DisallowUnknownFields()`, trailing-token rejection, and mandatory `SortKey` binding (`categories_sys_name_asc`, `rules_priority_asc`, `transfers_confidence_desc`). Replaying a cursor from `/api/v1/categories` on `/api/v1/rules` fails with `400 INVALID_CURSOR`.
- **Sort & Filter Safety:** Clients cannot pass arbitrary `ORDER BY` columns or SQL expressions. Every query parameter (`type`, `scope`, `rule_type`, `is_active`, UUIDs, RFC3339 UTC time ranges) is validated against strict allowlists.
- **Tenant Boundary Preservation:** Pagination queries execute exclusively inside `database.WithFamilyTx` under PostgreSQL 16 `FORCE RLS`. Even a crafted cursor containing another tenant's UUID can never retrieve rows outside `app.current_family_id`.

---

## 10. Idempotency & State-Changing Requests

Rather than adding a speculative generic idempotency table in Stage 4.0, idempotency is analyzed per mutation class against existing PostgreSQL integrity constraints:

| Operation | Retry Risk | Existing DB / Domain Guarantee | Required Stage 4.3/4.4 Strategy |
|---|---|---|---|
| `POST /api/v1/imports` (upload) | Duplicate batch staging | File SHA-256 hash + batch state machine; ledger promotion deduplicates via `fingerprint_hash` + `external_id` | Existing DB dedup sufficient; safe retry returns new/existing staged batch without duplicate ledger rows |
| `POST /api/v1/imports/{id}/promote` | Double promotion | Atomic `batch_revision` CAS + terminal `promoted` state + unique `bank_transactions` constraints | Already idempotent/conflict-safe via DB CAS (`409` if already promoted) |
| `POST /api/v1/transfers/{id}/confirm` | Double confirm | `SELECT ... FOR UPDATE` + `trg_transfer_matches_integrity_guard` + canonical account lock order | Already atomic (`ErrInvalidMatchTransition` → `409` on duplicate confirm after transition) |
| `POST /api/v1/transfers/{id}/reject` | Double reject | Symmetric `transfer_rejections` unique index + terminal `rejected` trigger guard | Already atomic (`409` if already rejected) |
| `POST /api/v1/transfers/manual-link` | Duplicate pair | Partial unique indexes `uq_transfer_matches_active_source` / `dest` + `ErrTransactionAlreadyLinked` | DB prevents duplicate active link (`409`); no extra table needed |
| `PATCH /api/v1/transactions/entries/{id}/category` | Retried manual override | Idempotent value write (`SetManualCategory` sets target category + `category_source='manual'`) | Naturally idempotent under account-first lock ordering |
| `POST /api/v1/rules` & `POST /api/v1/accounts` & `POST /api/v1/transactions/manual` | Duplicate entity creation on network retry | No natural unique key on arbitrary user-created rules/cash entries | **Stage 4.3:** Support optional `Idempotency-Key` header (scoped per `(family_id, user_id, route, key_hash)`, 24h TTL, returning cached status/body on identical payload hash or `409` on payload mismatch) |
| `POST /api/v1/jobs/*` (async dispatch) | Duplicate queued jobs | `public.worker_jobs` table | **Stage 4.4:** Deduplicate active (`state IN ('available','running')`) jobs per `(family_id, job_type)` via partial unique index or transactional check |

---

## 11. Worker Auto-Dispatch Lifecycle (Design for Stage 4.4)

Stage 4.0 documents the asynchronous job lifecycle built strictly on existing `internal/queue` and `public.worker_jobs` (no Redis or parallel queue infrastructure):

1. **Enqueueing (API / `family_app` role):**
   - `family_app` already holds `SELECT, INSERT` on `public.worker_jobs` under tenant RLS and **cannot** call `queue_sec.claim_next_worker_job`.
   - Long-running operations (bank sync, statement post-promotion categorization, family transfer matching, retroactive rule reprocessing) must NOT execute synchronously in HTTP handlers when unbounded; user-facing trigger endpoints enqueue a `worker_jobs` row inside `WithFamilyUserTx` and return `202 Accepted` with `job_id` and `state: "available"`.
   - Automatic post-ingestion chaining: after `statement.Service.PromoteBatch` or `transaction.Service.SyncConnection` commits new `bank_transactions`, the same transaction (or immediate follow-up transaction) enqueues:
     1. `job_type = "categorize_family"` (`queue_name = "categorization"`)
     2. `job_type = "match_transfers"` (`queue_name = "transfer_matching"`)
   - Deduplication: coalesce duplicate pending jobs per `(family_id, job_type)` so rapid imports do not trigger N redundant scans.
2. **Claiming & Execution (Worker / `family_worker` role):**
   - Worker calls `queue_sec.claim_next_worker_job(queue_name, worker_id, lock_duration)` (`FOR UPDATE SKIP LOCKED`, atomic `claim_token` generation, `locked_until = NOW() + lock_duration`).
   - Worker handler executes `categorizer.Service.CategorizeFamilyEntries` or `transfermatch.Service.MatchFamilyTransfers` inside `WithFamilyTx` on `workerPool` (never `BYPASSRLS`; PostgreSQL triggers `trg_accounting_entries_category_guard` and `trg_transfer_matches_integrity_guard` actively enforce worker authority boundaries!).
   - Canonical lock ordering (`accounts ORDER BY id ASC FOR UPDATE`) guarantees deadlock freedom even when bank sync, categorization, transfer matching, and manual API edits run concurrently.
3. **Completion, Retry, Lease Expiry & Dead-Lettering:**
   - Completion verifies exact `claim_token` match so a stalled worker whose lease expired cannot overwrite a reclaimed job's state.
   - Transient failures increment `attempts`, compute exponential backoff (`scheduled_at = NOW() + 2^attempts * 10s`), and return `state = 'available'`.
   - Reaching `max_attempts` (default `5`) transitions to terminal `state = 'discarded'` with sanitized `last_error`.
   - Observable state: Stage 4.4 will expose `GET /api/v1/jobs/{id}` (read-only under `family_app` RLS) returning job `id`, `job_type`, `state`, `attempts`, `created_at`, `completed_at` — never exposing raw payloads or internal worker IDs, and never exposing internal claim/execute endpoints to HTTP users.

---

## 12. OpenAPI Approach

- **Implemented-Only Contract (`docs/openapi/v1.yaml`):** OpenAPI `3.1.0` specification mounted at `servers: [{ url: /api/v1 }]`, documenting **exclusively** implemented endpoints (Stage 4.0 health/readiness/categories/rules/suggested-transfers + existing Auth, Accounts/Cards, Connections, Imports). Unimplemented Stage 4.2–4.4 routes are deliberately excluded to avoid speculative drift.
- **Historical Full Target Spec (`api.yaml`):** Retained untouched as the Stage 0A architectural reference referenced by `README.md` and `docs/backlog.md`.
- **Automated Validation (`internal/api/openapi_test.go`):** Runs as part of `go test ./...` to assert:
  - OpenAPI `3.1.0`, `/api/v1` server, `BearerAuth`, RFC 7807 `ProblemDetails` (`code`, `request_id`, `invalid_params`), pagination parameters, and `X-Family-ID`.
  - Presence of every implemented path and absence of deferred unimplemented paths.
  - Zero `type: number` / `format: float` / `format: double` on any `*_minor` money field or `confidence_score`.
  - Zero real personal/banking data (no 13–19 digit PANs, no JWT literals, no bank session cookies, no real personal email domains).
  - Structural YAML validity verified via YAML parser (`YAML.safe_load`).

---

## 13. Testing Strategy

Stage 4.0 establishes a 4-layer verification pyramid executed on every change:

1. **Unit Tests (`internal/api/foundation_test.go`, `cmd/api/main_test.go`):**
   - `DecodeStrictJSON` (valid, empty, malformed, unknown fields, trailing data, type mismatch, `413` max bytes, `415` content-type).
   - `MapDomainError` across all status codes (`400/401/403/404/409/413/415/422/429/500/503`) + negative assertions proving zero SQL/constraint leakage.
   - `KeysetCursor` encode/decode, sort-key binding, cross-endpoint replay rejection, length/version/limit bounds.
   - Time range & ISO 4217 currency / `MoneyDTO` validation.
   - RBAC policies (`owner`/`partner`/`viewer`/unauthenticated, personal resource ownership).
   - Middleware stack (`X-Request-ID` injection sanitization, security headers, panic recovery, secret/PAN log redaction, strict non-wildcard CORS).
2. **HTTP + Live PostgreSQL 16 Integration Tests (`internal/api/integration_test.go`):**
   - Runs strictly as `family_app` (`database.NewPool` with fail-closed `ValidatePoolSecurity`) and validates `family_worker` (`database.NewWorkerPool`).
   - Tests real `auth.AuthMiddleware` + HS256 JWTs + live `public.family_members` checks (`401` unauthenticated/invalid JWT, `403` cross-family `X-Family-ID`, `viewer` read allowed vs write blocked `403`).
   - Proves cross-family isolation across Family A and Family B (including forged `family_id` query parameters), multi-page keyset pagination without duplicates/gaps, cross-endpoint cursor replay rejection (`400`), fail-closed `0`-row behavior when `app.current_family_id` is unset, and 40 concurrent multi-tenant requests under `-race` with zero GUC bleed.
3. **OpenAPI Contract Tests (`internal/api/openapi_test.go`):** Automated CI-compatible contract validation.
4. **Full Stage 3 & Historical Regressions:** Full `go test -count=1 -p 1 ./...`, critical `-race` runs across `api`, `categorizer`, `transfermatch`, `statement`, `database`, `transaction`, `account`, `cmd/api`, and byte-identical fingerprint compatibility check against `41891c3e6406663624176b5d9ffaa76dbabadf02`.

---

## 14. Threat Model

| Threat | Attack Vector | Stage 4.0 Control |
|---|---|---|
| **IDOR / BOLA** | Attacker sends Victim's `family_id` in `X-Family-ID`, query param, or JSON body, or guesses Victim's resource UUID | `AuthMiddleware` verifies `family_members` membership (`403`); handlers ignore client `family_id`/`user_id` params; `DecodeStrictJSON` rejects unknown fields; `WithFamilyTx` + PostgreSQL `FORCE RLS` hides cross-tenant rows (`404`) |
| **Privilege Escalation (Viewer → Writer)** | `viewer` attempts mutations or personal rule modification | Explicit `RequireRolesMiddleware(RoleOwner, RolePartner)` (`403`) + `CanMutatePersonalResource` + Stage 3 `ErrRuleForbidden` |
| **Connection Pool GUC Leakage** | Concurrent Family A/B requests reuse a `pgxpool` connection retaining stale `app.current_family_id` | `set_config('app.current_family_id', $1, true)` is transaction-local; verified under 40 concurrent `-race` HTTP requests |
| **Worker Privilege Escalation** | HTTP user attempts to invoke worker queue claiming or bypass manual category/transfer guards | `family_app` lacks `EXECUTE` on `queue_sec.claim_next_worker_job`; worker endpoints are not exposed over HTTP; DB triggers enforce worker authority boundaries |
| **Payload / JSON DoS & Smuggling** | Huge request body, trailing JSON injection, mass-assignment fields | `http.MaxBytesReader` (`413`), `DisallowUnknownFields()` (`400`), trailing token check (`400`), `http.Server` timeouts + `TimeoutMiddleware` |
| **Header / Log Injection & Secret Leakage** | CRLF in `X-Request-ID`, Bearer/JWT/PAN/SQL echoed in logs or 500 responses | `SanitizeRequestID` strict regex `[A-Za-z0-9._-]{1,64}`; `RequestLoggingMiddleware` never logs headers/queries/bodies; `RedactSensitiveString` masks JWTs/tokens/PANs; `MapDomainError` strips SQL details |
| **Permissive CORS Abuse** | Credentialed cross-origin requests via `*` wildcard | `CORSMiddleware` disabled by default, strictly exact-origin allowlist only, explicitly ignores `*`, rejects unallowlisted preflights (`403`) |
| **Auth Brute Force / Token Replay** | Credential stuffing or stolen refresh token reuse | Preserved `internal/auth` `BoundedMemoryRateLimiter` (`429` + `Retry-After`), Argon2id `DummyVerify`, and atomic refresh session-chain revocation |

---

## 15. Known Gaps (Tracked Explicitly for Stages 4.1–4.4)

1. **Legacy Handler Standardization (Stage 4.1):** Existing pre-Stage-4 handlers in `internal/auth`, `internal/account`, `internal/transaction`, and `internal/statement` still use local `writeProblem` helpers (without `code`/`request_id`) and non-strict JSON decoding (`account/handler.go` lacks `DisallowUnknownFields()` and viewer RBAC middleware on `POST`/`PATCH` routes). They already benefit from Stage 4.0 outer security headers, `X-Request-ID`, panic recovery, and structured logging, and will be migrated to `internal/api` helpers in Stage 4.1.
2. **Personal Account Isolation Semantics (Stage 4.1/4.2):** Today `public.accounts` RLS isolates strictly at the **family** level (`family_id`); all active family members (`owner`, `partner`, `viewer`) can view family accounts (`owner_user_id` tracks attribution/ownership). Fine-grained per-account visibility restrictions (if private personal accounts hidden from partners are ever desired) would require a schema column (`visibility`) and policy review — currently family-shared visibility with `owner_user_id` mutation rules matches the Stage 0A/1 design.
3. **In-Memory Rate Limiter Scope:** `internal/auth.BoundedMemoryRateLimiter` is process-local (sufficient for single-node Docker Compose deployment; multi-replica deployment would require shared storage).
4. **Deferred Stage 4.2–4.4 Surfaces:** Transaction feed (`GET /api/v1/transactions`), analytics endpoints, Stage 3 write mutations (`POST/PATCH/DELETE /api/v1/rules`, manual category override, transfer confirm/reject/manual-link), and automatic post-import/post-sync worker dispatch are intentionally deferred per Section 14 scope control.

---

## 16. Stage 4 Implementation Breakdown

Adjusted slightly from the initial draft based on repository evidence (existing Stage 1/5B/6B handlers already live in `internal/{auth,account,transaction,statement}`, while Stage 4.0 already delivered the `internal/api` HTTP foundation + middleware + `/api/v1` versioning + implemented-only OpenAPI 3.1 contract):

- **Stage 4.0 (Completed Here) — REST API Architecture, Contract & Security Foundation:**
  - `internal/api` package (RFC 7807 errors + zero-SQL-leakage domain mapper, security/logging/recovery/CORS/timeout middleware, strict JSON decoder, RBAC authz helpers, keyset cursor pagination, `MoneyDTO`).
  - Wired into `cmd/api/main.go` with `/api/v1/health`, `/api/v1/ready`, `/api/v1/categories`, `/api/v1/rules`, `/api/v1/transfers/suggested`.
  - Implemented-only OpenAPI 3.1 contract (`docs/openapi/v1.yaml`) + automated contract validation + unit/HTTP/PG16 `family_app` RLS tests.
- **Stage 4.1 — Legacy Handler Hardening & RBAC Alignment:**
  - Migrate existing `internal/account`, `internal/statement`, `internal/transaction`, and `internal/auth` handlers to shared `internal/api` RFC 7807 errors (`code` + `request_id`), `DecodeStrictJSON`, and explicit `RequireRolesMiddleware(RoleOwner, RolePartner)` on write endpoints (enforcing read-only `viewer` across the entire API).
- **Stage 4.2 — Read-Only Financial & Analytics Endpoints:**
  - Implement keyset-paginated `GET /api/v1/transactions` & `GET /api/v1/transactions/{id}` (`TransactionView` with full split groups), `GET /api/v1/transfers` & `GET /api/v1/transfers/{id}`, and `internal/analytics` read endpoints backed by `v_family_real_expenses` and `v_family_balance_summary`.
- **Stage 4.3 — Financial Mutations, State Transitions & Idempotency:**
  - Expose Stage 3 mutations (`POST/PATCH/DELETE /api/v1/rules`, `PATCH /api/v1/transactions/entries/{id}/category`, `PATCH /api/v1/transactions/entries/{id}`, `POST /api/v1/transactions/entries/{id}/split`, `POST /api/v1/transfers/{id}/confirm`, `POST /api/v1/transfers/{id}/reject`, `POST /api/v1/transfers/manual-link`, custom categories CRUD) with strict `Idempotency-Key` support for non-natural-key creation endpoints and full concurrency/audit tests.
- **Stage 4.4 — Asynchronous Job Dispatch & Worker Integration:**
  - Register `categorize_family` and `match_transfers` handlers on `internal/queue.Worker` (`workerPool` as `family_worker`), wire automatic deduplicated post-sync / post-promotion dispatch, and expose `POST /api/v1/jobs/{categorize,match-transfers}` (`202 Accepted`) + read-only `GET /api/v1/jobs/{id}`.
- **Stage 4.5 — Independent Security, Concurrency & Release Gate Audit:**
  - Adversarial independent audit of full Stage 4 API surface (BOLA/IDOR, RBAC bypass, concurrency/deadlock stress, OpenAPI parity, financial reconciliation, and Docker/Caddy deployment readiness).
