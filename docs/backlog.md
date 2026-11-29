# Staged Implementation Backlog for Coding Agents

This backlog defines the sequential, test-driven implementation plan for **Family Finance**. Each stage is gated: all unit and integration tests of the preceding stage must pass before starting the next.

---

## Stage 0A: Core Financial Foundation — BLOCKING GATE

> **Objective:** Establish the self-contained, rigorously verified mathematical, domain, and database security foundation of the core financial system, completely decoupled from external bank network discovery and file importers.
> **Nature of Stage 0A:** Formal Specifications, Invariant Proofs & Prototype Schema Spike. Stage 0A does **NOT** implement production Go code or migrations; instead, it establishes the complete architectural specifications and validates them through an executable PostgreSQL 16+ prototype schema and security test suite (`tests/security/test_security_suite.py`). All Stage 0A criteria are **BLOCKING** prerequisites for Stage 1.

### Task 0A.1: Mathematical & Monetary Formal Specification (`money.Money`)
- **Scope:** Formally specify canonical monetary representation, exact arithmetic rules, and currency compatibility validation in `architecture.md`.
- **Specification Invariants:**
  * Exact 64-bit signed integer minor units (`int64`: kopeks, cents).
  * Strict prohibition of floating-point arithmetic (`float32`/`float64`) across all models and calculations.
  * ISO 4217 uppercase 3-letter currency codes and exponent mappings (RUB/USD/EUR = 2, JPY = 0, BHD = 3).
  * Zero rounding on basic addition, subtraction, and comparisons. Mixed-currency operations return explicit domain errors.
  * Half-Even Rounding (Banker's rounding) exclusively applied during fractional multiplication, division, and percentage allocation.
  * Split sum invariance: sum of split minor units must equal the parent amount, with remainder minor units deterministically assigned to the primary entry.
  * Lossless decimal string parsing: parse numeric strings directly into integer minor units without IEEE 754 float conversion.
  * Integer overflow and underflow bounds protection (`math.MaxInt64`, `math.MinInt64`).
- **Acceptance Criteria:** Mathematical specification committed in `architecture.md`; test vectors documented and ready for Stage 1 implementation.

### Task 0A.2: Canonical Bank Transaction & Two-Layer Ledger Domain Specification
- **Scope:** Formally specify the provider-independent bank transaction representation and two-layer ledger architecture in `architecture.md` and `database.md`.
- **Specification Invariants:**
  * Strict physical-accounting separation:
    - `bank_transactions`: immutable bank evidence representing authoritative external reality.
    - `accounting_entries`: user-controlled accounting interpretation (categorization, attribution, notes).
  * Deterministic `TransactionView` identity (`view_id = "bt:" || bank_transaction_id` or `"manual:" || accounting_entry_id`).
  * One-to-many accounting splits: single bank transaction split across $N \ge 2$ entries with split flag and sum invariance.
  * Manual cash operations: pure accounting entries with `bank_transaction_id = NULL`.
  * User categorization, beneficiary allocation (`household`, `partner_a`, `partner_b`), and user comments.
  * Non-destructive transfer matching: pairing reciprocal entries via `transfer_match_id` without wiping original categories or comments.
- **Acceptance Criteria:** Specification approved with zero vendor schema dependencies.

### Task 0A.3: Monotonic Lifecycle & Additive Immutability State Machine Specification
- **Scope:** Formally specify the monotonic lifecycle state machine and additive financial event handling in `architecture.md` and `database.md`.
- **Specification Invariants:**
  * Monotonic transitions:
    - `pending` $\rightarrow$ `posted`: settlement transition with mandatory `posted_time`, non-zero `account_amount_minor` (except `card_check`), sign preservation, non-wipeable `external_id`, and Category 1 immutable fact protection.
    - `pending` $\rightarrow$ `cancelled`: dropped/voided holds; settlement fields must remain unchanged.
  * Terminal state immutability:
    - `posted` $\rightarrow$ *anything*: forbidden.
    - `cancelled` $\rightarrow$ *anything*: forbidden.
    - `posted` $\rightarrow$ `posted`: mutating amounts or historical facts is forbidden.
    - `cancelled` $\rightarrow$ `cancelled`: mutating amounts or historical facts is forbidden.
  * Additive Financial Event Modeling:
    - Merchant refunds (full/partial), chargebacks, and bank corrections are modeled as separate immutable `bank_transactions` rows linking via `related_bank_transaction_id`. Never mutate settled transactions.
  * Decoupled Timestamp Semantics:
    - `transaction_time` and `posted_time` stored in UTC (`TIMESTAMPTZ`).
    - Decouple bank batch-clearing timestamps from rigid database triggers (removing `posted_time >= transaction_time` trigger check), validating chronological drift in the application normalizer.
- **Acceptance Criteria:** Lifecycle transitions and additive event rules documented and enforced by database triggers.

### Task 0A.4: Multi-Tenant Architecture & Least-Privilege Security Design
- **Scope:** Formally specify multi-tenant isolation, role separation, and security contracts in `architecture.md` and `database.md`.
- **Specification Invariants:**
  * PostgreSQL Row-Level Security (RLS) with `FORCE ROW LEVEL SECURITY` across all 15 tenant tables.
  * Composite tenant foreign keys `(family_id, ...)` with safe column-level `ON DELETE SET NULL (nullable_column)` on all relationships.
  * Immutable `family_id` enforced by triggers across all tenant tables.
  * 6-role least-privilege model (`family_admin`, `family_app`, `family_worker`, `family_queue_definer`, `family_auth_definer`, `family_auth_verifier`).
  * Transaction-scoped tenant context via parameterized `SELECT set_config('app.current_family_id', $1, true)`.
  * Append-only compliance logs (`audit_logs`, `raw_bank_payloads`) with trigger-enforced `UPDATE`/`DELETE` blocks.
  * Zero worker security bypass: workers operate under tenant-scoped transactions with `queue_sec.claim_next_worker_job()` (`FOR UPDATE SKIP LOCKED`).
  * Raw evidence privacy: strip transport HTTP headers (`Cookie`, `Authorization`) before persisting in `raw_bank_payloads`; mask PANs to `*1234`; encrypt credentials with AES-256-GCM.
- **Acceptance Criteria:** Security architecture fully detailed with zero blanket table grants.

### Task 0A.5: Prototype Schema & Security Verification Spike (EXECUTABLE PROOF)
- **Scope:** Validate the canonical DDL, composite foreign keys, RLS policies, 6-role privileges, deferred split constraint triggers, and evidence immutability triggers against a real PostgreSQL 16+ instance.
- **Files:** `database.md`, `scripts/extract_canonical_schema.py`, `tests/security/schema.sql`, `tests/security/test_security_suite.py`.
- **Verification Coverage:**
  - Composite FK cascade and safe `SET NULL` behavior (Cards, Categories, Connections, Accounts).
  - Deferred constraint triggers: split sum equality, single entry split invariant, bank transaction entry existence, cross-transaction reassignment validation.
  - Evidence and audit log immutability: blocked deletions, immutable historical facts, monotonic state machine transitions, append-only logs.
  - Multi-tenant isolation: strict cross-family leakage prevention, empty context deny-all, `FORCE ROW LEVEL SECURITY` enforcement.
  - Role privilege boundaries: worker queue claiming across families, credential isolation, password hash protection.
  - Zero schema drift: canonical DDL in `database.md` extracted into `tests/security/schema.sql` with zero drift.
- **Acceptance Criteria:** 100% pass on all 70 test assertions in `tests/security/test_security_suite.py` running against PostgreSQL 16+.

### Task 0A.6: Stage 1 Entry Gate Verification
- **Scope:** Verify all gating criteria before starting production Go implementation and migrations.
- **Acceptance Criteria:**
  1. `architecture.md`, `database.md`, and `api.yaml` fully approved and aligned.
  2. Prototype schema and security suite (Task 0A.5) passing 70/70 assertions on PostgreSQL 16+.
  3. Zero circular dependencies: Stage 0A relies strictly on specifications and the executable schema spike; production Go code and migrations are scheduled for Stage 1.
  4. Stage 0B (live bank integrations and file importers) explicitly confirmed as deferred / non-blocking.

---

## Stage 0B: Bank Integration Readiness — NON-BLOCKING (Deferred)

> **Objective:** Incrementally validate, connect, and normalize external banking sources (T-Bank, Alfa-Bank, Sberbank) and statement export files. These requirements are **NON-BLOCKING** and tracked independently; development of Stage 1 (Core Domain, Migrations & Database) and subsequent core application layers proceeds without waiting for production bank integrations or live discovery.

### Task 0B.1: T-Bank Retail Integration & Contract Verification
- **Scope:** Research, test, and implement the T-Bank retail online banking connector.
- **Components:**
  - Live network discovery via `tbank-capture` request interception.
  - API contract verification for `/operations`, `/accounts_light_ib`, and `/statements`.
  - Request and response snapshots captured and stored as versioned fixtures in `internal/connector/tbank/testdata/`.
  - Pagination analysis (resolving whether cursor, offset, or time-window is used).
  - Date filtering analysis (parameter names and timestamp formats).
  - Session expiration handling (detecting HTTP 401/403 vs JSON status="FAILED").
  - Transport implementation: evaluate uTLS where technically appropriate for TLS client fingerprinting (without treating uTLS as an API compatibility guarantee).
  - Tolerant JSON decoding and provider-specific normalization mapping to `CanonicalBankTransaction`.
- **Artifacts:** Verified observations preserved in `docs/discovery_tbank.md`; unverified assumptions remain explicitly flagged until empirical traffic capture.
- **Status:** **Deferred / Non-blocking for Stage 1**.

### Task 0B.2: Alfa-Bank Integration & Contract Research
- **Scope:** Research, test, and implement the Alfa-Bank connector.
- **Components:**
  - API contract and file export format research.
  - Authentication mechanism and transport evaluation.
  - Versioned response fixtures stored in `internal/connector/alfa/testdata/`.
  - Provider-specific normalizer mapping to `CanonicalBankTransaction`.
  - Ingestion regression tests against recorded payloads.
- **Status:** **Deferred / Non-blocking for Stage 1**.

### Task 0B.3: Sberbank Integration & Contract Research
- **Scope:** Research, test, and implement the Sberbank connector.
- **Components:**
  - API contract and file export format research.
  - Authentication mechanism and transport evaluation.
  - Versioned response fixtures stored in `internal/connector/sber/testdata/`.
  - Provider-specific normalizer mapping to `CanonicalBankTransaction`.
  - Ingestion regression tests against recorded payloads.
- **Status:** **Deferred / Non-blocking for Stage 1**.

### Task 0B.4: Multi-Bank CSV/XLSX Statement Importers (Deferred Fallback)
- **Scope:** Implement streaming statement parsers for T-Bank (CSV/XLSX), Sberbank (XLSX), Alfa-Bank (XLSX), and a Generic RFC 4180 CSV format.
- **Components:**
  - Parsing tabular bank statement exports without floating-point arithmetic.
  - Date format parsing (`DD.MM.YYYY`, `YYYY-MM-DD`, `DD.MM.YYYY HH:MM:SS`).
  - Normalizing statement rows into `CanonicalBankTransaction` events for the standard ingestion pipeline.
  - Header error reporting and corrupt file handling.
- **Architectural Role:** Statement importers are valuable offline fallback mechanisms, but are **NOT** mandatory Stage 0 deliverables. The canonical ingestion interface allows statement importers to be added later without modifying the core domain model or database schema.
- **Status:** **Deferred / Non-blocking for Stage 1**.

---

## Stage 1: Core Domain, Migrations & Multi-Tenant Database

> **Dependency:** Gated exclusively upon **Stage 0A (Core Financial Foundation)** completion. Does **NOT** depend on Stage 0B (live bank network discovery or CSV/XLSX statement parsers).
> **Objective:** Translate the Stage 0A specifications and validated schema spike into production Go domain packages, production `golang-migrate` database migrations, transaction-scoped connection pools, and authentication/account foundations. Minimum supported database: **PostgreSQL 16+**.

### Task 1.1: Production Database Migrations with Composite Foreign Keys & Seed Data [COMPLETED]
- **Scope:** Author production SQL migrations using `golang-migrate` generated directly from the canonical DDL validated in Stage 0A Task 0A.5. Include composite unique keys `UNIQUE(family_id, id)` and composite foreign keys with safe column-level `ON DELETE SET NULL (nullable_column)`.
- **Files:** [`migrations/000001_initial_schema.up.sql`](file:///Volumes/work/work/go/family-finance/migrations/000001_initial_schema.up.sql), [`migrations/000001_initial_schema.down.sql`](file:///Volumes/work/work/go/family-finance/migrations/000001_initial_schema.down.sql), [`migrations/000002_seed_categories.up.sql`](file:///Volumes/work/work/go/family-finance/migrations/000002_seed_categories.up.sql), [`migrations/000002_seed_categories.down.sql`](file:///Volumes/work/work/go/family-finance/migrations/000002_seed_categories.down.sql), [`internal/database/migrations_test.go`](file:///Volumes/work/work/go/family-finance/internal/database/migrations_test.go).
- **Verification Status:** **PASSED**.
  - Verified `up -> down -> up` migration cycle on PostgreSQL 16+ via `internal/database/migrations_test.go` (`TestMigrations_Up_Down_Up`).
  - Zero schema drift: verified exact parity with canonical DDL (`diff tests/security/schema.sql migrations/000001_initial_schema.up.sql` is 0 bytes).
  - Executed full 70-test security suite directly against production migrations (`USE_MIGRATIONS=1 python3 tests/security/test_security_suite.py` -> 70/70 PASS).
- **Acceptance Criteria:** Met. Migrations run cleanly forward and backward; all constraints, triggers, and roles match canonical specifications.

### Task 1.2: Production Go Domain Primitives & Value Objects [COMPLETED]
- **Scope:** Implement and unit test production Go domain primitives according to Stage 0A formal specifications.
- **Files:** [`internal/domain/money.go`](file:///Volumes/work/work/go/family-finance/internal/domain/money.go), [`internal/domain/money_test.go`](file:///Volumes/work/work/go/family-finance/internal/domain/money_test.go), [`internal/domain/transaction.go`](file:///Volumes/work/work/go/family-finance/internal/domain/transaction.go), [`internal/domain/ledger.go`](file:///Volumes/work/work/go/family-finance/internal/domain/ledger.go), [`internal/domain/lifecycle.go`](file:///Volumes/work/work/go/family-finance/internal/domain/lifecycle.go), [`internal/domain/relationship.go`](file:///Volumes/work/work/go/family-finance/internal/domain/relationship.go), [`internal/domain/view.go`](file:///Volumes/work/work/go/family-finance/internal/domain/view.go), [`internal/domain/transaction_test.go`](file:///Volumes/work/work/go/family-finance/internal/domain/transaction_test.go).
- **Verification Status:** **PASSED**.
  - `domain.Money`: exact `int64` minor units, strict prohibition of `float32`/`float64`, ISO 4217 uppercase 3-letter codes and exponents (RUB=2, USD=2, EUR=2, JPY=0, BHD=3), Banker's Rounding (Half-Even) on fractional multiplication, exact decimal string parsing, bounds checks, deterministic remainder allocation, `driver.Valuer`, `sql.Scanner`, JSON marshaling.
  - Domain models: `BankTransaction`, `BookingStatus`, `AccountingEntry`, `TransactionView`, monotonic lifecycle transitions, settlement invariant validation, and additive refund/reversal modeling.
  - All unit tests pass cleanly: `go test -v ./internal/domain/...` (0 failures).
- **Acceptance Criteria:** Met. 100% unit test coverage on all domain models and monetary operations.

### Task 1.3: Transaction-Scoped RLS & Connection Pool (`WithFamilyTx`) [COMPLETED]
- **Scope:** Implement transaction-scoped tenant context injection (`WithFamilyTx` and `WithFamilyUserTx`) using parameterized `SELECT set_config('app.current_family_id', $1, true)`. Configure the 6-role PostgreSQL access model (`family_admin`, `family_app`, `family_worker`, `family_queue_definer`, `family_auth_definer`, `family_auth_verifier`) and dedicated schemas (`queue_sec`, `auth_sec`). Eliminate all blanket table grants.
- **Files:** [`internal/database/pool.go`](file:///Volumes/work/work/go/family-finance/internal/database/pool.go), [`internal/database/tenant.go`](file:///Volumes/work/work/go/family-finance/internal/database/tenant.go), [`internal/database/tenant_test.go`](file:///Volumes/work/work/go/family-finance/internal/database/tenant_test.go).
- **Verification Status:** **PASSED**.
  - Go integration tests pass against live PostgreSQL 16+ running as `family_app`:
    * `TestWithFamilyTx_TenantIsolation`: Family A context cannot see or modify Family B accounts (RLS enforced).
    * `TestWithFamilyTx_RollbackOnFailure`: Rollback restores state cleanly with zero partial records.
    * `TestWithFamilyTx_NoGUCLeakInConnectionPool`: 20 concurrent cross-tenant transactions across pooled connections with zero GUC leakage and strict deny-all outside transaction boundaries.
    * `TestWithFamilyTx_CompositeFKEnforcement`: Composite foreign keys reject cross-tenant user references.
  - All 70 security suite tests (`tests/security/test_security_suite.py`) pass on both raw DDL and production migrations.
- **Acceptance Criteria:** Met. 100% test pass on all multi-tenant and credential isolation proofs.

### Task 1.4: User Auth & Bootstrap Registration Module [COMPLETED]
- **Scope:** Implement Argon2id password security, short-lived signed JWT access tokens, opaque refresh sessions with SHA-256 storage, atomic token rotation with session-chain replay detection, atomic registration bootstrap under `WithFamilyUserTx`, tenant boundary enforcement via `AuthMiddleware`, and comprehensive HTTP API handlers.
- **Files:**
  - [`migrations/000003_auth_sessions.up.sql`](file:///Volumes/work/work/go/family-finance/migrations/000003_auth_sessions.up.sql)
  - [`migrations/000003_auth_sessions.down.sql`](file:///Volumes/work/work/go/family-finance/migrations/000003_auth_sessions.down.sql)
  - [`internal/auth/config.go`](file:///Volumes/work/work/go/family-finance/internal/auth/config.go) & [`internal/auth/config_test.go`](file:///Volumes/work/work/go/family-finance/internal/auth/config_test.go)
  - [`internal/auth/ratelimit.go`](file:///Volumes/work/work/go/family-finance/internal/auth/ratelimit.go) & [`internal/auth/ratelimit_test.go`](file:///Volumes/work/work/go/family-finance/internal/auth/ratelimit_test.go)
  - [`internal/auth/password.go`](file:///Volumes/work/work/go/family-finance/internal/auth/password.go) & [`internal/auth/password_test.go`](file:///Volumes/work/work/go/family-finance/internal/auth/password_test.go)
  - [`internal/auth/jwt.go`](file:///Volumes/work/work/go/family-finance/internal/auth/jwt.go) & [`internal/auth/jwt_test.go`](file:///Volumes/work/work/go/family-finance/internal/auth/jwt_test.go)
  - [`internal/auth/session.go`](file:///Volumes/work/work/go/family-finance/internal/auth/session.go) & [`internal/auth/session_test.go`](file:///Volumes/work/work/go/family-finance/internal/auth/session_test.go)
  - [`internal/auth/repository.go`](file:///Volumes/work/work/go/family-finance/internal/auth/repository.go) & [`internal/auth/repository_test.go`](file:///Volumes/work/work/go/family-finance/internal/auth/repository_test.go)
  - [`internal/auth/service.go`](file:///Volumes/work/work/go/family-finance/internal/auth/service.go)
  - [`internal/auth/middleware.go`](file:///Volumes/work/work/go/family-finance/internal/auth/middleware.go)
  - [`internal/auth/handler.go`](file:///Volumes/work/work/go/family-finance/internal/auth/handler.go) & [`internal/auth/handler_test.go`](file:///Volumes/work/work/go/family-finance/internal/auth/handler_test.go)
  - [`internal/database/tenant.go`](file:///Volumes/work/work/go/family-finance/internal/database/tenant.go) (`WithUserTx`)
- **Verification Status:** **PASSED**.
  - Password security: RFC 9106 Argon2id parameters (64 MB, 3 iterations, 4 threads, 32-byte key, 16-byte random salt). Input bounds strictly enforced (10 to 128 characters) rejecting oversized inputs prior to Argon2id computation to prevent CPU exhaustion. Constant-time verification (`subtle.ConstantTimeCompare`). Anti-enumeration defense via `DummyVerify` equalizing computational duration on unknown emails.
  - JWT Access Tokens: 15-minute lifespan, HS256 algorithm enforcement with strict rejection of `none`, RSA, or asymmetric keys. Validation of issuer (`family-finance`), audience (`family-finance-api`), expiration with 1-minute clock skew leeway, non-nil identity claims (`user_id`, `family_id`), and subject matching. `AuthConfig` enforces minimum 32-byte secret and strictly forbids insecure dev placeholder in production environments.
  - Refresh Sessions & Replay Detection: 256-bit opaque random tokens stored strictly as SHA-256 hex digests in `public.user_sessions`. Atomic rotation via `auth_sec.rotate_refresh_token` (`SECURITY DEFINER`, `family_auth_verifier`). Checks `is_rotated` prior to `is_revoked` to ensure replayed rotated tokens permanently revoke the entire session chain without state confusion. Revocation commits across independent database transactions. Full `FORCE ROW LEVEL SECURITY` on `public.user_sessions`, and restricted grants eliminating unnecessary `DELETE` permissions.
  - Rate Limiting: Memory-bounded sliding-window rate limiter with LRU eviction (`BoundedMemoryRateLimiter`, max 10,000 entries) preventing memory exhaustion. Rate limits applied to login (per IP and per account, evaluated before DB lookup to prevent enumeration timing side-channels), registration (per IP), and refresh (per IP and session token prefix). Responds with `429 Too Many Requests`, `Retry-After` header, and RFC 7807 problem details.
  - Registration Bootstrap: Atomic transaction (`WithFamilyUserTx`) provisioning user, family root, owner membership, 12 system categories via `SeedDefaultCategories`, and initial refresh session with zero orphaned records on failure. Concurrency tests confirm duplicate registrations produce deterministic 409 Conflict without duplicate user rows.
  - Tenant Boundaries & Authorization: `AuthMiddleware` verifies active family context against actual database membership in `family_members`, rejecting unauthorized or forged `X-Family-ID` switching with `403 Forbidden`. Cross-user session isolation verified.
  - HTTP Endpoints:
    * `POST /api/v1/auth/register` (201 Created on bootstrap, 400 Bad Request on validation error, 409 Conflict on duplicate email, 429 Too Many Requests)
    * `POST /api/v1/auth/login` (200 OK on success, 401 Unauthorized with timing defense on bad credentials, 429 Too Many Requests)
    * `POST /api/v1/auth/refresh` (200 OK with rotated tokens, 401 Unauthorized on replay or expiry, 429 Too Many Requests)
    * `POST /api/v1/auth/logout` (204 No Content, revoking session chain)
    * `GET /api/v1/auth/me` (200 OK with user profile and family members)
    * `GET /api/v1/auth/sessions` (200 OK with list of active sessions)
    * `DELETE /api/v1/auth/sessions/{id}` (204 No Content, revoking specified session)
  - All unit, integration, and HTTP handler tests pass cleanly (`go test -p 1 -race -count=1 ./...`).
  - Security suite passes 70/70 assertions on PostgreSQL 16+ (`python3 tests/security/test_security_suite.py`).
- **Acceptance Criteria:** Met. All authentication, session lifecycle, and registration endpoints operational and verified.

### Task 1.5: Accounts & Cards Management Module [COMPLETED]
- **Scope:** CRUD operations for checking, credit, savings, and manual cash accounts. Support linking multiple cards (`cards` table) to a single account with primary card designation. Support `NULL` for unobserved balances and record `balance_updated_at` and `balance_source`. Enforce fail-closed pool security, masked PAN protection, and soft-delete/archival on entities with financial history. Operational bootstrap with health probes and graceful shutdown in `cmd/api`.
- **Files:**
  - [`internal/account/models.go`](file:///Volumes/work/work/go/family-finance/internal/account/models.go)
  - [`internal/account/errors.go`](file:///Volumes/work/work/go/family-finance/internal/account/errors.go)
  - [`internal/account/repository.go`](file:///Volumes/work/work/go/family-finance/internal/account/repository.go) & [`internal/account/repository_test.go`](file:///Volumes/work/work/go/family-finance/internal/account/repository_test.go)
  - [`internal/account/service.go`](file:///Volumes/work/work/go/family-finance/internal/account/service.go) & [`internal/account/service_test.go`](file:///Volumes/work/work/go/family-finance/internal/account/service_test.go)
  - [`internal/account/handler.go`](file:///Volumes/work/work/go/family-finance/internal/account/handler.go) & [`internal/account/handler_test.go`](file:///Volumes/work/work/go/family-finance/internal/account/handler_test.go)
  - [`internal/database/pool.go`](file:///Volumes/work/work/go/family-finance/internal/database/pool.go) & [`internal/database/tenant_test.go`](file:///Volumes/work/work/go/family-finance/internal/database/tenant_test.go)
  - [`internal/domain/money.go`](file:///Volumes/work/work/go/family-finance/internal/domain/money.go) & [`internal/domain/money_test.go`](file:///Volumes/work/work/go/family-finance/internal/domain/money_test.go)
  - [`cmd/api/main.go`](file:///Volumes/work/work/go/family-finance/cmd/api/main.go) & [`cmd/api/main_test.go`](file:///Volumes/work/work/go/family-finance/cmd/api/main_test.go)
- **Verification Status:** **PASSED**.
  - **Account & Card Domain & Operations:**
    * Full CRUD for accounts (`checking`, `credit_card`, `savings`, `deposit`, `cash`) scoped strictly within `database.WithFamilyTx`.
    * Card lifecycle management (`ACTIVE`, `BLOCKED`, `CLOSED`) with atomic primary card switching and automatic clearing of primary flag upon closure.
    * Strictly PCI-compliant masked PAN validation: accepts `*1234`, `**** 1234`, `411111******1234`; strictly rejects unmasked 13-19 digit PANs.
    * Soft-delete archival enforcement: `HasFinancialHistory` prevents hard deletion of accounts/cards that contain recorded transactions.
  - **Epistemic Balance Calculation:**
    * Deterministic balance calculation differentiating `known`, `unknown`, and `unavailable` states.
    * Checking/Savings: $\text{Available} = \text{Current} - \text{Pending Holds}$. If $\text{Current}$ is NULL, $\text{Available}$ evaluates to `unknown` and is never fabricated as 0.
    * Credit Cards: $\text{Available Credit} = \text{Credit Limit} - \text{Debt} - \text{Pending Holds}$. If either $\text{Credit Limit}$ or $\text{Debt}$ is NULL, evaluated as `unknown`.
    * Cross-currency safety: rejects hold deductions if currency mismatches account currency.
  - **Fail-Closed Security Validation:**
    * `database.ValidatePoolSecurity` hardened to fail closed on catalog query errors, non-ownership violations in `pg_tables`, missing RLS policies in `pg_policies`, unapplied `relforcerowsecurity` in `pg_class`, or control query leakage.
  - **HTTP Endpoints:**
    * `GET /api/v1/accounts`, `POST /api/v1/accounts`, `GET /api/v1/accounts/{id}`, `PATCH /api/v1/accounts/{id}`, `POST /api/v1/accounts/{id}/archive`, `GET /api/v1/accounts/{id}/balance`.
    * `GET /api/v1/accounts/{id}/cards`, `POST /api/v1/accounts/{id}/cards`, `GET /api/v1/cards/{id}`, `PATCH /api/v1/cards/{id}`, `POST /api/v1/cards/{id}/close`.
  - **Operational Bootstrap:**
    * `cmd/api/main.go` implemented with `GET /health` (liveness), `GET /ready` (readiness with DB pool ping), and graceful OS signal shutdown (`SIGINT`/`SIGTERM`).
  - **All test suites pass:**
    * `go test -p 1 -race -count=1 ./...` passes cleanly across all packages.
    * `python3 tests/security/test_security_suite.py` passes 70/70 assertions.
- **Acceptance Criteria:** Met. Accounts and cards management fully operational, multi-tenant verified, and tested.

---

## Stage 2: Ingestion Engine, Deduplication & Job Worker

> **Objective:** Build the resilient data ingestion pipeline, deduplication engine, and PostgreSQL-backed async job queue.

### Task 2.1: `BankConnector` Abstraction & Mock/Fixture Adapter
- **Scope:** Implement the provider-independent `BankConnector` interface (`FetchAccounts`, `FetchCards`, `FetchBalances`, `FetchTransactions`) defined in `architecture.md`. In Stage 2, ingestion is tested and verified using versioned empirical contract fixtures and mock connectors; production bank connectors (T-Bank, Alfa-Bank, Sberbank) plug in asynchronously via Stage 0B tracks without altering the ingestion engine.
- **Files:** `internal/connector/connector.go`, `internal/connector/mock/mock.go`.
- **Integration Tests:**
  - End-to-end sync simulation against recorded discovery fixtures.
  - Error classification: distinguish temporary network failures, rate limiting, and auth expirations via `SyncError`.
- **Acceptance Criteria:** Ingestion pipeline cleanly consumes normalized canonical events from the connector abstraction.

### Task 2.2: Ingestion Pipeline & Raw Payload Store
- **Scope:** Implement atomic transaction ingestion. Save exact raw JSON into `raw_bank_payloads` and execute natural key / synthetic fingerprint deduplication into `bank_transactions`. Automatically provision default `accounting_entries` (1:1 unsplit).
- **Files:** `internal/transaction/ingest.go`, `internal/transaction/dedup.go`.
- **Unit & Integration Tests:**
  - Ingest identical batch twice: verify exactly 0 duplicate rows in `bank_transactions` and `accounting_entries`.
  - Disambiguate identical same-day transactions via `fingerprint_sequence`.
  - Ingesting a 0.00 RUB card verification hold succeeds without constraint failure (`operation_type = 'card_check'`).
- **Acceptance Criteria:** Idempotency verified under concurrent ingestion runs.

### Task 2.3: Lifecycle State Transition Manager
- **Scope:** Transition bank transactions from `pending` (hold) to `posted` (settled), `cancelled`, or `refund`. Update debit amounts and exchange rates upon final settlement. Link refunds to original transactions via `related_bank_transaction_id`.
- **Files:** `internal/transaction/lifecycle.go`.
- **Unit Tests:**
  - Card hold of 1,000 RUB matched with subsequent settled transaction of 1,050 RUB: status becomes `posted` with settled amount 1,050 RUB and single record preserved. Unsplit accounting entry updates amount to 1,050 RUB.
  - Split transaction hold settlement drift: preserves user categories and flags drift for review.
  - Explicit bank cancellation (status=FAILED) voids hold and excludes accounting entry.
  - Disappearance from sync is NOT treated as cancellation unless 14-day fully paginated window completes without the item.
  - Merchant refund creates a separate `bank_transaction` (`operation_type = 'refund'`) with positive amount, linked to original purchase category.
- **Acceptance Criteria:** Zero double-counting of authorizations and clearing settlements.

### Task 2.4: PostgreSQL-Backed Job Queue (`worker_jobs`)
- **Scope:** Implement transactional background worker queue using `claim_next_worker_job(queue_name, worker_id, lock_duration)`.
  - Schema: `worker_jobs` with `state` (`available`, `running`, `completed`, `failed`, `discarded`), `locked_by`, `locked_until`, `attempts`, `max_attempts` (default 5), and `payload JSONB`.
  - Role separation: `family_queue_definer` owns claiming function with `rls_worker_jobs_claim_*` (`USING (true)`).
  - Concurrency: `FOR UPDATE SKIP LOCKED` guarantees conflict-free concurrent claiming.
  - Lease recovery: Stalled jobs where `state = 'running' AND locked_until < NOW()` are automatically reclaimed.
  - Retry semantics: Failed jobs increment `attempts`, calculate exponential backoff (`scheduled_at = NOW() + 2^attempts * 10s`), and transition back to `available`. Jobs reaching `max_attempts` transition to `discarded` (dead-lettering) with `last_error`.
- **Files:** `internal/queue/worker.go`, `internal/queue/job.go`.
- **Unit & Integration Tests:**
  - Multiple concurrent worker instances process distinct jobs without race conditions.
  - Failed job increments attempt counter and applies backoff.
  - Expired lock lease is reclaimed by another worker after timeout.
- **Acceptance Criteria:** Resilient asynchronous job processing with zero Redis dependency.

---

## Stage 3: Categorization Engine & Conservative Transfer Matcher

> **Objective:** Deliver automated classification rules and pairing of internal account movements and credit card repayments with zero false positives.
> **Schema Migrations:** [`migrations/000026_stage3_categorization_and_transfer_matching.up.sql`](file:///Volumes/work/work/go/family-finance/migrations/000026_stage3_categorization_and_transfer_matching.up.sql) & [`migrations/000027_stage3_1_audit_remediation.up.sql`](file:///Volumes/work/work/go/family-finance/migrations/000027_stage3_1_audit_remediation.up.sql) (version `27`, `dirty = false`; `security_invoker = true` RLS views; zero `SECURITY DEFINER`, zero `BYPASSRLS`, zero RLS policy drift; Stage 3.1 audit report: [`docs/audits/STAGE_3_1_INDEPENDENT_AUDIT.md`](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_3_1_INDEPENDENT_AUDIT.md)).

### Task 3.1: Deterministic Categorization Rule Engine [IMPLEMENTED & VERIFIED]
- **Scope:** Evaluate incoming accounting entries against the ordered rule hierarchy:
  0. Manual category protection (`category_source = 'manual'` is never overwritten automatically; enforced in Go, SQL `WHERE`, and PostgreSQL `BEFORE UPDATE` trigger `trg_accounting_entries_category_guard` for `family_worker`).
  1. User-specific rules (`scope = 'user'`).
  2. Family merchant/counterparty rules (`merchant_name_exact`, `merchant_name_contains`).
  3. Family MCC code rules & conservative ISO 18245 MCC defaults (strict provenance check: trusted `bank_api` / `statement_file` only; missing/invalid/untrusted MCC safely ignored).
  4. Family `description_regex` / `amount_range` rules & conservative Russian/English merchant keyword rules (debit purchases only).
  5. Fallback: Uncategorized (`category_id = NULL`, `category_source = 'fallback'`).
- **Files:** [`internal/categorizer/models.go`](file:///Volumes/work/work/go/family-finance/internal/categorizer/models.go), [`internal/categorizer/rules.go`](file:///Volumes/work/work/go/family-finance/internal/categorizer/rules.go), [`internal/categorizer/engine.go`](file:///Volumes/work/work/go/family-finance/internal/categorizer/engine.go), [`internal/categorizer/service.go`](file:///Volumes/work/work/go/family-finance/internal/categorizer/service.go), [`internal/categorizer/engine_test.go`](file:///Volumes/work/work/go/family-finance/internal/categorizer/engine_test.go), [`internal/categorizer/service_integration_test.go`](file:///Volumes/work/work/go/family-finance/internal/categorizer/service_integration_test.go), [`docs/categorization.md`](file:///Volumes/work/work/go/family-finance/docs/categorization.md).
- **Verification Status:** **PASSED** (unit, adversarial, PostgreSQL 16 integration, RLS isolation, concurrent `-race`; 1,000 transactions categorized in `1.72ms` < `10ms` SLA).
- **Deferred to Stage 4:** REST HTTP endpoints (`/rules`, `/categories`) and automatic background worker job hookup.

### Task 3.2: Conservative Multi-Tier Transfer Matcher Engine [IMPLEMENTED & VERIFIED]
- **Scope:** Implement conservative pairing algorithm between reciprocal outflows and inflows:
  - **Tier 1:** Exact amount, opposite signs, same currency, $\Delta t \le 30\text{ min}$, distinct family accounts, **MANDATORY reciprocal semantic transfer evidence** (SBP reciprocal, credit card repayment, or intra-bank own-account transfer), zero competing ambiguous candidates $\rightarrow$ Auto-confirm (`auto_confirmed`, `transfer_match_id` linked non-destructively).
  - **Tier 2:** Inter-bank delay up to 72h (2A), currency-aware integer fee variance (2B), unverified transfer evidence (2C), or ambiguous multi-candidate downgrade $\rightarrow$ Suggest (`suggested`) for 1-click review without altering real expenses until confirmed.
  - **Tier 3:** Manual user pairing (`ManualLink`, including cross-currency transfers with explicit user confirmation).
  - **Non-Destructive Linkage:** Preserves original `category_id`, `user_comment`, and `classification` when matched and unlinked.
  - **Symmetric Rejection & Atomic 5-Step Rejection Flow:** `RejectMatch` locks accounts & match, records symmetric rejection in `transfer_rejections`, unlinks `accounting_entries.transfer_match_id`, sets `status = 'rejected'`, and writes `audit_logs`.
  - **DB Integrity Guards:** `trg_immutability_transfer_endpoints`, `trg_accounting_entry_transfer_match_deferred`, and Migration `000026` `trg_transfer_matches_integrity_guard` (cross-endpoint 1:N exclusivity, terminal rejected protection, confirmed-match worker guard) + JSONB `match_explanation`.
- **Files:** [`internal/transfermatch/models.go`](file:///Volumes/work/work/go/family-finance/internal/transfermatch/models.go), [`internal/transfermatch/rules.go`](file:///Volumes/work/work/go/family-finance/internal/transfermatch/rules.go), [`internal/transfermatch/matcher.go`](file:///Volumes/work/work/go/family-finance/internal/transfermatch/matcher.go), [`internal/transfermatch/rules_test.go`](file:///Volumes/work/work/go/family-finance/internal/transfermatch/rules_test.go), [`internal/transfermatch/matcher_integration_test.go`](file:///Volumes/work/work/go/family-finance/internal/transfermatch/matcher_integration_test.go).
- **Verification Status:** **PASSED** (TC-TR-01 through TC-TR-10, cross-family RLS isolation, rollback atomicity, duplicate/reversal/refund defense, and cross-package concurrent `-race` with zero deadlocks).
- **Deferred to Stage 4:** REST HTTP endpoints (`/transfers/suggested`, `/transfers/{match_id}/confirm`, `/transfers/{match_id}/reject`, `/transfers/manual-link`) and automatic post-sync worker scheduling.

### Task 3.3: Credit Card Repayment Specializer [IMPLEMENTED & VERIFIED]
- **Scope:** Specialized transfer matching where destination account is of type `credit_card` and funding source is a non-credit account. Sets `is_credit_card_repayment = TRUE` on `transfer_matches` and strictly excludes card annual/service fees and interest charges from transfer matching so they remain real expenses.
- **Files:** [`internal/transfermatch/credit_card.go`](file:///Volumes/work/work/go/family-finance/internal/transfermatch/credit_card.go), [`internal/transfermatch/rules_test.go`](file:///Volumes/work/work/go/family-finance/internal/transfermatch/rules_test.go), [`internal/transfermatch/matcher_integration_test.go`](file:///Volumes/work/work/go/family-finance/internal/transfermatch/matcher_integration_test.go).
- **Verification Status:** **PASSED** (`TC-TR-03_CreditCardRepayment`, `CreditCardAnnualFeeExcluded`, and PG16 real-expense exclusion proof).

---

## Stage 4: Analytics Engine, REST API & Deployment

> **Objective:** Expose high-speed analytics queries, REST endpoints according to OpenAPI 3.1 (Two-Layer API with stable `TransactionView` identity), audit logging, and Docker Compose deployment.

### Task 4.1: Cash Flows, Real Expenses & Net Worth Analytics
- **Scope:** High-performance SQL queries calculating:
  - Operating Cash Flows (Inflows vs Outflows).
  - True Family Consumption (Expenses net of refunds and internal transfers).
  - Net Worth & Debt Positions (handling `NULL` balance values cleanly).
  - Attribution breakdown: Partner A spend vs Partner B spend vs Shared Household.
- **Files:** `internal/analytics/service.go`, `internal/analytics/repository.go`.
- **Integration Tests:**
  - Test scenario with 100 transactions (including refunds, transfers, and credit card debt repayments): verify mathematical equality between cash change and $\text{Income} - \text{Expenses} + \Delta\text{Debt}$.
- **Acceptance Criteria:** Summary analytics queries return in under 20ms on 100k transactions.

### Task 4.2: REST API Endpoints & Chi Router Integration (Two-Layer API)
- **Scope:** Complete HTTP handlers for all endpoints specified in `api.yaml`.
  - Expose `TransactionView` with stable identity (`view_id`, `bank_transaction_id`, `primary_entry_id`, `entries`).
  - Querying by `view_id`, `bank_transaction_id`, or `entry_id` returns the complete split group.
  - Implement `PATCH /transactions/entries/{id}` for mutating accounting entries.
  - Implement `POST /transactions/entries/{id}/split` for splitting accounting entries.
  - Implement `POST /connections/pair` for sidecar token exchange.
- **Files:** `cmd/api/main.go`, `internal/api/router.go`, `internal/api/handlers/*.go`.
- **Integration Tests:**
  - End-to-end API testing covering Auth, Accounts, Transactions, Splits, Transfers, Categories, and Analytics.
  - RFC 7807 error format validation on bad inputs.
- **Acceptance Criteria:** 100% compliance with `api.yaml`.

### Task 4.3: Audit Trail & Data Sanitation Middleware
- **Scope:** Record all manual category updates, transfer confirmations, and balance reconciliations in `audit_logs`. Implement logger middleware redacting card PANs, auth tokens, and passwords.
- **Files:** `internal/audit/logger.go`, `internal/api/middleware/audit.go`.
- **Unit Tests:**
  - Inspect log output during auth and transaction endpoints: confirm no PANs, tokens, or credentials appear in logs.
- **Acceptance Criteria:** Complete change audit trail visible via API.

### Task 4.4: Docker Compose, Caddyfile & Deployment Automation
- **Scope:** Production-ready `Dockerfile` (multi-stage Go build) and `docker-compose.yml` orchestrating API, Worker, PostgreSQL 16, and Caddy with automated HTTPS.
- **Files:** `Dockerfile`, `docker-compose.yml`, `Caddyfile`, `scripts/backup.sh`.
- **Integration Tests:**
  - `docker compose up -d` boots all services with clean healthchecks.
  - Automated database backup script verifies dump and restore integrity.
- **Acceptance Criteria:** Single-command local deployment operational.

---

## Stage 5A: T-Bank Read-Only Importer Foundation

> **Objective:** Production-oriented read-only integration with T-Bank Personal OpenAPI/protocol, canonical domain mapping, currency exponent validation, and idempotency guarantees.

- **Scope:**
  * Canonical mapping from T-BankIB operations to canonical `BankTransaction` and `Account`.
  * Explicit ISO-4217 minor-unit exponent mapping without floating-point conversion.
  * Append-only raw payload storage with transport header redaction.
  * Double-entry ledger integration with idempotent external transaction hash deduplication.

---

## Stage 5B: Bank Connection Setup, Authorization & Initial Validation

> **Objective:** User-facing connection lifecycle management, automated validation report engine, and embedded diagnostic UI.

- **Scope:**
  * Connection state machine: `created` -> `authenticating` -> `connected` -> `validation_pending` -> `validating` -> `validation_passed` -> `active` (and terminal `disconnected`).
  * Non-destructive dry-run validation engine testing authentication, accounts, balances, transactions, and tenant isolation without ledger writes.
  * Durable validation report persistence in `public.bank_validation_reports`.

---

## Stage 5B.1: Security, Authorization & Sync Gate Remediation

> **Objective:** Remediate credential handoff security, separate validation from initial import authorization, enforce atomic fencing, and lock down lifecycle transitions.

### Task 5B.1.1: Removal of Insecure Credential Handoff (P0)
- **Scope:** Strip raw cookie/session token DTO fields and plaintext fallbacks. Fail closed when encryption keys are missing or invalid (500). Reject raw bearer tokens (`cookies`, `psid`, `wses`, `session_data`, `credentials`) with 400 Bad Request. Return 501 Not Implemented for retail banks (`tbank_personal`) until local browser automation is certified.
- **Security Invariants:** Zero plaintext credentials persisted in database or emitted in API/log outputs.

### Task 5B.1.2: Separation of Validation from Initial Import Approval (P0)
- **Scope:** Introduce explicit user approval (`POST /connections/{id}/approve-initial-import`) tracked in durable table `public.bank_initial_import_approvals` under tenant RLS.
- **Security Invariants:** Passing validation alone cannot trigger financial sync. Approval requires exact match with current `session_version`, `credential_hash`, and passing validation report. Invalidate active approvals on reauthentication, credential rotation, or validation failure.

### Task 5B.1.3: Atomic Mutual Exclusion & Distributed Fencing (P0)
- **Scope:** Add `fencing_token`, `active_operation_type`, and `initial_import_completed_at` to `public.bank_connections` (Migration 000012). Validation and sync acquire exclusive leases; concurrent sync or validation attempts are rejected. Stale worker writes fail closed.

### Task 5B.1.4: Strict Credential Hash & State Machine CAS (P1)
- **Scope:** Require non-empty 64-hex SHA-256 digests on connections and reports, verified with constant-time comparison (`subtle.ConstantTimeCompare`). Terminal `disconnected` state cannot be resurrected.
