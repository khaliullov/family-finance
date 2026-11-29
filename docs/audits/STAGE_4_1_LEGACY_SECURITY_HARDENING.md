# Stage 4.1 — Legacy Handler Security & Contract Hardening

> **Repository:** `github.com/khaliullov/family-finance`  
> **Stage:** 4.1 — Legacy Handler Security & Contract Hardening  
> **Audited Baseline Commit:** `ca4c93eab1b87e893a88b527f01fe191fbca3c0b` (`master == origin/master == origin/HEAD`, `feat(api): establish Stage 4.0 REST API contract and security foundation`)  
> **Database Baseline:** PostgreSQL `16.16`, Migrations `000001`–`000027`, `schema_migrations.version = 27`, `dirty = false`  
> **Fingerprint Compatibility Baseline:** `41891c3e6406663624176b5d9ffaa76dbabadf02`  
> **Verdict:** **`STAGE 4.1 PASS AFTER REMEDIATION`**

---

## 1. Exact Baseline

Verified clean prior to any Stage 4.1 changes:

| Item | Verified Baseline |
|---|---|
| Repository Root | `/Volumes/work/work/go/family-finance` |
| Branch | `master` |
| `HEAD == origin/master == origin/HEAD` | `ca4c93eab1b87e893a88b527f01fe191fbca3c0b` |
| Working Tree | Clean (`git status --short` empty) |
| PostgreSQL Engine | `PostgreSQL 16.16` |
| Schema Migration State | Version `27`, `dirty = false` (zero new migrations introduced in Stage 4.1) |
| Dependencies (`go.mod`) | Unchanged — zero new third-party dependencies |
| Prior Audit Gates Preserved Untouched | `STAGE_6B_FORMAL_CLOSURE.md`, `STAGE_3_VERIFICATION_REPORT.md`, `STAGE_3_1_INDEPENDENT_AUDIT.md`, `STAGE_3_2_FINAL_ACCEPTANCE_AUDIT.md`, `STAGE_3_3_FINAL_RELEASE_GATE.md`, `STAGE_4_0_ARCHITECTURE_AND_SECURITY.md` |

---

## 2. Findings Summary, Severities, Reproductions & Remediation

| ID | Severity | Area | Finding Summary | Pre-Fix Reproduction | Remediation & Regression Test |
|---|---|---|---|---|---|
| **FINDING-4.1-001** | **HIGH (P0)** | RBAC / Access Control | **Viewer role could execute all legacy financial & security mutations** across `account`, `statement`, and `transaction` handlers (26 write routes checked `authMw` only, ignoring `RoleFromContext`). | Authenticate as `viewer` in Family A (`X-Family-ID: famA`) and call `POST /api/v1/accounts`, `DELETE /api/v1/accounts/{id}`, `POST /api/v1/imports`, `POST /api/v1/imports/{id}/promote`, `POST /api/v1/connections`, `POST /api/v1/connections/{id}/approve-initial-import`, `POST /api/v1/connections/{id}/sync` → previously succeeded (`200`/`201`/`202`/`204`). | Added `auth.RequireRoles` / `auth.RequireWriteRole` (`owner`, `partner`) / `auth.RequireReadRole` (`owner`, `partner`, `viewer`) in `internal/auth/middleware.go`; applied router-level RBAC + handler-level defense-in-depth across ALL routes in `account`, `statement`, and `transaction`. Verified by `rbac_viewer_blocked_on_all_write_routes` (26 routes + multipart upload + legacy unprefixed paths all return `403 FORBIDDEN`). |
| **FINDING-4.1-002** | **HIGH (P1)** | Privilege / Attribution Escalation | **`POST /accounts` and `POST /accounts/{id}/cards` allowed a `partner` to attribute new accounts/cards to another family member via `owner_user_id`.** | Authenticate as `partner` in Family A and send `POST /api/v1/accounts` with `{"owner_user_id":"<ownerA_id>", ...}` → previously created account owned by `ownerA`. | Enforced owner-only cross-member attribution in `HandleCreateAccount` & `HandleCreateCard` (`internal/account/handler.go`): non-`owner` attempting `owner_user_id != currentUserID` receives `403 FORBIDDEN`. Verified by `rbac_partner_owner_user_id_escalation_blocked`. |
| **FINDING-4.1-003** | **HIGH (P1)** | Error / SQL Information Disclosure | **Legacy `statement` and `transaction` handlers echoed raw `err.Error()` / `fmt.Sprintf("...: %v", err)` directly to HTTP clients** on DB/service/multipart/JSON failures (`statement/handler.go` 12 sites, `transaction/handler.go` 8 sites, `account/handler.go` wrapped domain errors). | Trigger unexpected DB/parser/validation failure on `/api/v1/imports*` or `/api/v1/connections*` → raw Go/PostgreSQL error strings returned in `detail`. | Extracted zero-dependency `internal/api/httpx` shared RFC 7807 package; replaced every local `writeProblem`/`writeJSONProblem` with `httpx.WriteAPIError` mapping only known sentinel errors to static safe messages and all unknown errors to generic `500 INTERNAL_ERROR`. Verified across all error assertions in `cmd/api/stage41_security_integration_test.go`. |
| **FINDING-4.1-004** | **MEDIUM (P1)** | Strict JSON Decoding & Body DoS | **Legacy mutation endpoints lacked `DisallowUnknownFields`, duplicate/case-colliding key protection, literal `null` rejection, trailing-token rejection, and `http.MaxBytesReader`** (`statement` row/approve/override and `transaction` create/sync had zero body size cap; `HandleLogout`, `HandleApproveBatch`, `HandleTriggerSync` silently swallowed JSON errors; `lookback_days` unbounded). | Send `{"provider":"fixture","Provider":"tbank","name":"X"}` or `{"name":"X","family_id":"<forged>"}` or `null` or >1 MiB body to legacy POST/PATCH endpoints → previously accepted or silently ignored. | Hardened `httpx.DecodeStrictJSON` and added `httpx.DecodeOptionalStrictJSON` (rejecting empty/whitespace on required bodies, literal `null`, exact & case-colliding duplicate keys across nested objects/arrays, unknown fields, trailing values, invalid `Content-Type` `415`, oversized bodies `413`). Applied across `auth`, `account`, `statement`, and `transaction`; bounded `lookback_days` to `0..365`. Verified by `internal/api/httpx/request_test.go` and `strict_json_decoding_across_legacy_mutations`. |
| **FINDING-4.1-005** | **MEDIUM (P1)** | RFC 7807 Contract Drift & Nil UUIDs | **Divergent error JSON across 4 legacy handlers** (missing `code`, `request_id`, `instance`, `type`, `invalid_params`), `AuthMiddleware` accepted nil UUID in `X-Family-ID` (producing `403` instead of `400`), `HandleGetMe` returned `400` on missing family context, and `HandleListImports`/`HandleListAccounts` silently ignored invalid query filters. | Call legacy routes with invalid UUID (`00000000-0000-0000-0000-000000000000`), bad `X-Family-ID`, or invalid query params → inconsistent non-standard error bodies without `request_id`/`code`. | Unified `AuthMiddleware`, `auth`, `account`, `statement`, `transaction`, and `api` on `httpx.WriteProblem` sharing one `RequestID` context key; rejected nil UUIDs (`400 INVALID_UUID`); validated `include_archived`, `page`, `limit`, `account_id`, `status`, and `sync` query filters strictly. |
| **FINDING-4.1-006** | **MEDIUM (P2)** | Concurrency / Transaction Context | **`HandleReconnect` queried `bank_connections` without `FOR UPDATE`**, risking a race with concurrent `HandleDisconnectConnection`; connection write transactions used `WithFamilyTx` instead of `WithFamilyUserTx`. | Concurrent reconnect vs disconnect on same connection lacked row lock in `HandleReconnect`. | Added `FOR UPDATE` row lock to `HandleReconnect` and upgraded connection mutation transactions to `database.WithFamilyUserTx` (`internal/transaction/handler.go`). |

---

## 3. Complete Route Inventory & RBAC Matrix

Every registered HTTP route in `cmd/api/main.go` (including dual `/api/v1` and legacy unprefixed registrations) has an explicit classification and authorization policy:

> **Outer Global Middleware Chain (Applied to ALL routes via `cmd/api/main.go`):**
> `RequestIDMiddleware` → `RecoveryMiddleware` → `SecurityHeadersMiddleware` → `CORSMiddleware` → `RequestLoggingMiddleware` → `TimeoutMiddleware(25s)`

| Method | Route(s) | Class | Auth | Allowed Roles | Resource Ownership / Scope | Route Middleware Chain | Authz Source |
|---|---|---|---|---|---|---|---|
| `GET` | `/health`, `/api/v1/health` | Public | None | Any | Process liveness only (no secrets) | Outer Chain | Public |
| `GET` | `/ready`, `/api/v1/ready` | Public | None | Any | DB pool ping only (no conn strings) | Outer Chain | Public |
| `GET` | `/web/connections`, `/connections/ui`, `/api/v1/connections/ui` | Public Static UI | None | Any | Static HTML shell only; zero DB/user data | Outer Chain (HTML CSP exempt) | Public (API calls require Bearer JWT) |
| `POST` | `/api/v1/auth/register`, `/auth/register` | Public (Rate-Limited) | None | Any | Creates user + family (`owner`) | Outer Chain + IP Rate Limit | RateLimiter + `auth.Service` |
| `POST` | `/api/v1/auth/login`, `/auth/login` | Public (Rate-Limited) | None | Any | Password + Argon2id `DummyVerify` | Outer Chain + IP & Account Rate Limit | RateLimiter + `auth.Service` |
| `POST` | `/api/v1/auth/refresh`, `/auth/refresh` | Public (Rate-Limited) | Refresh Token | Token Holder | Atomic SHA-256 session rotation + replay revoke | Outer Chain + IP & Token Rate Limit | `auth_sec.rotate_refresh_token` |
| `POST` | `/api/v1/auth/logout`, `/auth/logout` | Public (Idempotent) | Optional Refresh Token | Token Holder | Revokes presented refresh chain | Outer Chain | `auth.Service.Logout` |
| `GET` | `/api/v1/auth/me`, `/auth/me` | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Own user + active family | Outer → `AuthMiddleware` → `RequireReadRole` | JWT + `family_members` + RLS |
| `GET` | `/api/v1/auth/sessions`, `/auth/sessions` | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Strictly caller's `user_id` (`WithUserTx`) | Outer → `AuthMiddleware` → `RequireReadRole` | JWT + `WithUserTx` RLS |
| `DELETE` | `/api/v1/auth/sessions/{id}`, `/auth/sessions/{id}` | Authenticated Self-Write | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Strictly caller's own session (`user_id`) | Outer → `AuthMiddleware` → `RequireReadRole` | JWT + `WithUserTx` RLS (`404` on foreign session) |
| `GET` | `/api/v1/categories` | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireRoles(O,P,V)` | `family_members` + `WithFamilyTx` RLS |
| `GET` | `/api/v1/rules` | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireRoles(O,P,V)` | `family_members` + `WithFamilyTx` RLS |
| `GET` | `/api/v1/transfers/suggested` | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireRoles(O,P,V)` | `family_members` + `WithFamilyTx` RLS |
| `GET` | `/api/v1/accounts`, `/accounts` | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireReadRole` | `family_members` + `WithFamilyTx` RLS |
| `POST` | `/api/v1/accounts`, `/accounts` | Owner/Partner Write | Bearer JWT + DB Membership | `owner`, `partner` | Partner: self `owner_user_id` only; Owner: any active family member | Outer → `AuthMiddleware` → `RequireWriteRole` + handler owner check | `family_members` + RBAC + RLS |
| `GET` | `/api/v1/accounts/{id}`, `/accounts/{id}` | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireReadRole` | `family_members` + `WithFamilyTx` RLS |
| `PATCH` | `/api/v1/accounts/{id}`, `/accounts/{id}` | Owner/Partner Write | Bearer JWT + DB Membership | `owner`, `partner` | Active `family_id` | Outer → `AuthMiddleware` → `RequireWriteRole` | `family_members` + RBAC + RLS |
| `POST`, `DELETE` | `/api/v1/accounts/{id}/archive`, `/api/v1/accounts/{id}` (+ legacy) | Owner/Partner Write | Bearer JWT + DB Membership | `owner`, `partner` | Active `family_id` (soft-archive) | Outer → `AuthMiddleware` → `RequireWriteRole` | `family_members` + RBAC + RLS |
| `GET` | `/api/v1/accounts/{id}/balance`, `/accounts/{id}/balance` | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireReadRole` | `family_members` + `WithFamilyTx` RLS |
| `GET` | `/api/v1/accounts/{id}/cards`, `/cards/{id}` (+ legacy) | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireReadRole` | `family_members` + `WithFamilyTx` RLS |
| `POST` | `/api/v1/accounts/{id}/cards`, `/accounts/{id}/cards` | Owner/Partner Write | Bearer JWT + DB Membership | `owner`, `partner` | Partner: self `owner_user_id` only; Owner: any active family member | Outer → `AuthMiddleware` → `RequireWriteRole` + handler owner check | `family_members` + RBAC + RLS |
| `PATCH`, `POST`, `DELETE` | `/api/v1/cards/{id}`, `/api/v1/cards/{id}/close` (+ legacy) | Owner/Partner Write | Bearer JWT + DB Membership | `owner`, `partner` | Active `family_id` | Outer → `AuthMiddleware` → `RequireWriteRole` | `family_members` + RBAC + RLS |
| `GET` | `/api/v1/connections/providers`, `/connections`, `/connections/{id}`, `/connections/{id}/auth/status`, `/validation/status`, `/validation/reports`, `/validation/reports/{report_id}` (+ legacy) | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireReadRole` | `family_members` + `WithFamilyTx` RLS |
| `POST`, `DELETE` | `/api/v1/connections`, `/connections/{id}`, `/auth/{start,session,cancel}`, `/validate`, `/reconnect`, `/approve-initial-import`, `/sync` (+ legacy) | Owner/Partner Write | Bearer JWT + DB Membership | `owner`, `partner` | Active `family_id` | Outer → `AuthMiddleware` → `RequireWriteRole` | `family_members` + RBAC + `WithFamilyUserTx` RLS |
| `GET` | `/api/v1/imports`, `/imports/{id}`, `/imports/{id}/preview` (+ legacy) | Authenticated Read | Bearer JWT + DB Membership | `owner`, `partner`, `viewer` | Active `family_id` | Outer → `AuthMiddleware` → `RequireReadRole` | `family_members` + `WithFamilyTx` RLS |
| `POST`, `PATCH` | `/api/v1/imports`, `/imports/upload`, `/imports/{id}/rows/{row_id}`, `/approve`, `/promote`, `/confirm`, `/cancel`, `/override` (+ legacy) | Owner/Partner Write | Bearer JWT + DB Membership | `owner`, `partner` | Active `family_id` | Outer → `AuthMiddleware` → `RequireWriteRole` | `family_members` + RBAC + `WithFamilyUserTx` RLS |
| *(Internal)* | `queue_sec.claim_next_worker_job` & `queue.Worker` | Worker-Only (No HTTP Route) | `family_worker` DB role | Worker process only | Not exposed over HTTP; `family_app` lacks `EXECUTE` | N/A | PostgreSQL role & `ValidateWorkerPoolSecurity` |

---

## 4. Error-Contract & Decoder Migration

### Shared Transport Package (`internal/api/httpx`)
To eliminate circular imports between `internal/api` and legacy domain packages while establishing a **single canonical error & JSON decoder implementation**, Stage 4.1 extracts zero-domain-dependency HTTP primitives into `internal/api/httpx` (re-exported via Go type aliases in `internal/api`):

- **Unified RFC 7807 Serialization:** Every error from `AuthMiddleware`, `auth`, `account`, `statement`, `transaction`, and `api` now emits `Content-Type: application/problem+json; charset=utf-8` with `type`, `title`, `status`, `code`, `detail`, `instance`, `request_id` (propagated via shared `httpx` context key), and optional `invalid_params`.
- **Zero SQL / Secret Leakage:** All raw `err.Error()` interpolations removed from legacy handlers; unrecognized errors map strictly to `500 INTERNAL_ERROR` (`"an unexpected internal error occurred"`).
- **Strict JSON Decoder (`httpx.DecodeStrictJSON` / `httpx.DecodeOptionalStrictJSON`):**
  - Enforces `Content-Type: application/json` (supporting media parameters like `; charset=utf-8`, returning `415 UNSUPPORTED_MEDIA_TYPE` on non-JSON content types).
  - Enforces `http.MaxBytesReader` (default `1 MiB`, `64 KiB` on `/auth/session`, returning `413 PAYLOAD_TOO_LARGE`).
  - Rejects empty / whitespace-only bodies (`400`, except where `DecodeOptionalStrictJSON` permits empty body on `/auth/logout`, `/imports/{id}/approve`, `/imports/{id}/rows/{row_id}`, `/connections/{id}/sync`).
  - Rejects literal JSON `null` (`400 BAD_REQUEST`).
  - Rejects exact AND case-colliding duplicate keys across top-level, nested objects, and arrays (`400 DUPLICATE_KEY`, mitigating Go `encoding/json` case-insensitive field smuggling).
  - Rejects unknown fields (`DisallowUnknownFields()` → `400 UNKNOWN_FIELD`) and multiple/trailing JSON values (`400 TRAILING_DATA`).

---

## 5. Authentication, Session, Rate-Limit, IDOR/BOLA & PostgreSQL 16 Verification

- **Authentication & Sessions (`internal/auth`):**
  - Audited `Register`, `Login`, `Refresh`, `Logout`, `GetMe`, `ListSessions`, `RevokeSession`, and `AuthMiddleware`.
  - HS256-only algorithm enforcement, issuer/audience/leeway validation, Argon2id `DummyVerify` anti-enumeration, atomic SHA-256 refresh token rotation with replay chain revocation, and DB-backed live `family_members` role lookup (forged JWT `role: "owner"` claim on a `viewer` user verified rejected with `403 FORBIDDEN`).
  - Logout idempotency preserved (`204 No Content` on empty body or valid refresh token; non-empty malformed/unknown-field JSON rejected with `400`).
- **Rate Limiting (`internal/auth/ratelimit.go`):**
  - Verified bounded LRU sliding window (`MaxEntries: 10000`, thread-safe mutex), IP + account + token-prefix keys, `429 Too Many Requests` with `Retry-After` and RFC 7807 `RATE_LIMITED`.
  - Verified untrusted `X-Forwarded-For` header spoofing cannot bypass rate limits when `trustedProxies` is empty (`rate_limit_spoofed_xff_cannot_bypass`).
  - **Documented Limitation:** `BoundedMemoryRateLimiter` is process-local (in-memory). Acceptable for single-instance deployment; multi-replica production deployments require a shared rate-limit backend or edge proxy rate limiting (Caddy/NGINX).
- **IDOR / BOLA Audit (Live PostgreSQL 16 as `family_app`):**
  - Probed cross-family reads, writes, deletes, state transitions, headers, and query/form fields across **30+ Family A → Family B attack vectors** covering Accounts, Cards, Connections, Validation Reports, Statement Imports, Staged Rows, Sessions, and `X-Family-ID`.
  - Result: **100% blocked** (`404 NOT_FOUND` on cross-tenant resource IDs to avoid existence disclosure, `403 FORBIDDEN` on unauthorized `X-Family-ID`, `400 INVALID_UUID` on nil `X-Family-ID`, `400 VALIDATION_ERROR` on cross-family `account_id` upload).
- **PostgreSQL 16 & RLS Integrity:**
  - All integration tests executed strictly as non-superuser `family_app` (and `family_worker` verified via `ValidateWorkerPoolSecurity`) with `FORCE ROW LEVEL SECURITY` enabled on all 18 tenant tables.
  - Pool separation (`appPool` vs `workerPool`) preserved; zero raw superuser access in request paths; barrier-synchronized concurrent multi-tenant requests passed under `-race` with zero GUC leakage.

---

## 6. Compatibility Impact

| Change | Old Behavior | New Behavior | Client Impact |
|---|---|---|---|
| `viewer` role on legacy writes | Allowed (`200`/`201`/`202`/`204`) | Blocked (`403 FORBIDDEN`) | Intentional security fix (FINDING-4.1-001) |
| `partner` setting foreign `owner_user_id` on create account/card | Allowed (`201`) | Blocked (`403 FORBIDDEN`); `owner` still permitted | Intentional security fix (FINDING-4.1-002) |
| Unknown / duplicate / literal-`null` JSON fields on legacy POST/PATCH | Silently ignored or accepted | Rejected (`400 UNKNOWN_FIELD` / `DUPLICATE_KEY` / `BAD_REQUEST`) | Well-formed OpenAPI clients unaffected; malformed/smuggled clients fail fast |
| Oversized JSON bodies (> 1 MiB) / wrong `Content-Type` | Unbounded or `400` | `413 PAYLOAD_TOO_LARGE` / `415 UNSUPPORTED_MEDIA_TYPE` | Standards-compliant; omitted `Content-Type` still tolerated for backward compatibility |
| RFC 7807 error payload fields | Missing `code`, `request_id`, `instance`, `type` on some legacy handlers | Consistent RFC 7807 with all fields | Additive JSON fields only; existing status codes preserved |
| Invalid query filters (`include_archived`, `page`, `limit`, `account_id`, `status`, `sync`) | Silently ignored / defaulted | Rejected with `400 INVALID_FILTER` / `INVALID_PAGINATION` / `INVALID_UUID` | Valid clients unaffected; bad inputs caught explicitly |

---

## 7. Residual Risks & Next Stage Recommendation

- **Residual Risks (Explicitly Accepted / Tracked):**
  1. **Process-local rate limiting** (`BoundedMemoryRateLimiter`) is per-process and covers auth endpoints; expensive multipart statement imports rely on `ErrTooManyConcurrentImports` (max 2 concurrent per family in PostgreSQL) rather than a dedicated HTTP rate limiter.
  2. **Legacy unprefixed route aliases** (`/auth/*`, `/accounts/*`, `/connections/*`, `/imports/*`) remain mounted alongside `/api/v1/*` for backward compatibility; both prefixes enforce identical `AuthMiddleware` + RBAC middleware chains.
  3. **Diagnostic static UI routes** (`/web/connections`, `/connections/ui`, `/api/v1/connections/ui`) serve static HTML without auth (zero server-side data or secrets embedded; all API calls require Bearer JWT). Consider gating behind an env flag in production deployments.
  4. **Account visibility model:** `public.accounts` remains family-shared for reads (consistent with Stage 0A/1 design).
- **Next Recommended Stage:** **Stage 4.2 — Read-Only Transactions & Analytics Endpoints** (`GET /api/v1/transactions` keyset-paginated `TransactionView` with split groups, `GET /api/v1/transactions/{id}`, `GET /api/v1/transfers`, `GET /api/v1/analytics/*` backed by `v_family_real_expenses` and `v_family_balance_summary`).
