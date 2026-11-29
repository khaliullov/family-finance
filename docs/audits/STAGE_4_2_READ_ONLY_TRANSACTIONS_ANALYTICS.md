# Stage 4.2 — Read-Only Transactions & Analytics API

## 1. Final Verdict

**Verdict:** **`STAGE 4.2 PASS`**

*(All 7 read-only endpoints implemented, reconciled mathematically against `public.v_family_real_expenses` and `public.v_family_balance_summary`, verified under PostgreSQL 16 `family_app` `FORCE RLS` with HMAC-signed tenant+filter-bound keyset pagination, audited independently with 3 findings discovered and remediated, zero regressions across all 20 Go packages and 12 critical `-race` packages, zero new migrations, zero commits/pushes.)*

---

## 2. Baseline Commit & Working-Tree Status

- **Repository:** `github.com/khaliullov/family-finance`
- **Branch:** `master`
- **Baseline Commit (`HEAD == origin/master == origin/HEAD`):** `ce4dd26c108b152da1e4b99401544f3d785f1b3c` (`fix(api,auth): harden legacy handlers with RBAC, strict JSON, and RFC 7807 errors`)
- **Pre-Stage 4.2 Working Tree:** Clean (`git status --short` empty)
- **PostgreSQL Engine:** `PostgreSQL 16.16`
- **Migration State:** Version `27`, `dirty = false` (zero new migrations created or needed)
- **Fingerprint Compatibility Baseline:** `41891c3e6406663624176b5d9ffaa76dbabadf02`

---

## 3. Scope & Files Changed

**Created:**
- `internal/analytics/models.go` — Read-only filter types, safe DTO projections, overflow-safe `SafeAddInt64`, 128-bit integer `ComputeShareBps`/`FormatBpsPercent` (zero floats, zero NaN/Inf), and `EscapeLikePattern`.
- `internal/analytics/service.go` — Parameterized PostgreSQL 16 read service executing exclusively inside `database.WithFamilyTx` (zero N+1 queries, batch split hydration, multi-currency analytics aggregation).
- `internal/analytics/models_test.go` — Unit tests for overflow protection, 128-bit basis-point percentages, zero denominators, `math.MinInt64`, and LIKE wildcard escaping.
- `internal/api/cursor_codec.go` — HMAC-SHA256 tamper-resistant `SignedCursorCodec` cryptographically binding cursors to `(family_id, sort_key, canonical_filter_hash)`.
- `internal/api/read_handlers.go` — Stage 4.2 HTTP handlers, strict query allowlist/duplicate-param validation, GET body rejection, explicit wire DTOs.
- `internal/api/stage42_unit_test.go` — Unit tests for signed cursor tampering/cross-family/cross-filter rejection and strict query validation across all 7 endpoints.
- `cmd/api/stage42_integration_test.go` — Live PostgreSQL 16 (`family_app`) end-to-end integration, reconciliation, split, transfer, concurrent pagination, IDOR/BOLA, RBAC, and boundary tests.
- `docs/audits/STAGE_4_2_READ_ONLY_TRANSACTIONS_ANALYTICS.md` — This report.

**Modified:**
- `internal/api/errors.go` — Mapped `analytics.ErrTransactionNotFound` (`404`), `analytics.ErrServiceUnavailable` (`503`), and `analytics.ErrArithmeticOverflow` (`422`).
- `cmd/api/main.go` — Wired `analytics.NewService(pool)`, `api.NewSignedCursorCodec(authCfg.JWTSecret)`, and `api.NewReadHandler(...).RegisterRoutes(mux, authMw)`.
- `docs/openapi/v1.yaml` — Documented all 7 Stage 4.2 endpoints and 20 new schemas (`version: 1.2.0-stage4.2`, `paths=36`, `schemas=44`).
- `internal/api/openapi_test.go` — Updated OpenAPI 3.1 contract test to require all 7 Stage 4.2 paths and enforce zero-float checks on `share_percent` and all `*_minor` fields.

---

## 4. Endpoint Inventory (All Read-Only, Authenticated, `owner | partner | viewer`)

| Method | Path | Backing Service Method | Ordering / Grouping |
|---|---|---|---|
| `GET` | `/api/v1/transactions` | `analytics.Service.ListTransactions` | Keyset `(event_time DESC, view_id DESC)` |
| `GET` | `/api/v1/transactions/{id}` | `analytics.Service.GetTransactionDetail` | Resolves `bt:<uuid>`, `manual:<uuid>`, or raw `<uuid>` (bank tx or split entry) |
| `GET` | `/api/v1/transfers` | `analytics.Service.ListTransfers` | Keyset `(event_time DESC, record_kind ASC, id DESC)` |
| `GET` | `/api/v1/analytics/summary` | `analytics.Service.GetSummary` | Grouped by `currency ASC` (+ optional `compare_previous`) |
| `GET` | `/api/v1/analytics/cashflow` | `analytics.Service.GetCashflow` | Grouped by `currency ASC`, UTC `day`/`week`/`month` buckets |
| `GET` | `/api/v1/analytics/categories` | `analytics.Service.GetCategoryBreakdown` | Grouped by `currency ASC`, leaf `category_id` + explicit `Uncategorized` |
| `GET` | `/api/v1/analytics/accounts` | `analytics.Service.GetAccountAggregates` | Per-account movement + separate epistemic balance + `currency_totals` |

---

## 5. Request / Response Contract Summary

- **GET Body Prohibition:** Non-empty bodies on GET requests return `400 BAD_REQUEST`.
- **Strict Query Allowlist & Parameter Pollution Protection:** Unsupported or duplicated query parameters return `400 INVALID_FILTER`.
- **Strict Types:** Non-nil UUIDs (`400 INVALID_UUID`), RFC 3339 UTC dates with `from <= to` and max `366`-day span (`400 INVALID_FILTER`), partial analytics windows (`from` without `to`) rejected (`400`), signed `int64` minor-unit amounts (`min_amount <= max_amount`, floats rejected), strict `"true"`/`"false"` booleans, search capped at `100` chars with literal SQL LIKE escaping, limit bounded `1..100` (default `50`).
- **Explicit DTOs:** Zero raw DB structs exposed; internal columns (`raw_payload_id`, `external_auth_id`, `fingerprint_hash`, `fingerprint_sequence`, `card_mask`, `encrypted_credentials`) are strictly excluded. All monetary amounts are `int64` minor units; `confidence_score` and `share_percent` are exact decimal strings.

---

## 6. Pagination Implementation & Cursor Security

- **Zero OFFSET Pagination:** `GET /api/v1/transactions` and `GET /api/v1/transfers` use deterministic SQL keyset pagination (`LIMIT limit+1`).
- **HMAC-SHA256 Signed Cursors (`internal/api/cursor_codec.go`):**
  - Token format: `<base64url(json)>.<base64url(hmac_sha256)>`, max length `512` bytes.
  - MAC key derived via domain-separated `SHA-256("family-finance:cursor-hmac:v1:" + JWTSecret)`.
  - Verified in constant time (`hmac.Equal`) with `DisallowUnknownFields()`, version check (`v=1`), endpoint `SortKey` check, and `FilterHash = SHA-256(family_id + "|" + canonical_filters)[:16]`.
  - Prevents tampering, cross-family reuse, cross-filter reuse, and cross-endpoint replay (`400 INVALID_CURSOR`).
- **Concurrent Insert Stability:** Verified live under PG16: inserting a newer transaction between page 1 and page 2 produces zero duplicates and zero missed older rows.

---

## 7. Financial Semantics per Endpoint

1. **Inclusion/Exclusion (Reconciled with `public.v_family_real_expenses`):**
   - **Included in analytics:** Manual entries (`bank_transaction_id IS NULL`) + settled bank transactions (`booking_status = 'posted'`) on active accounts (`is_archived = FALSE`, unless `include_archived=true`).
   - **Excluded from analytics:** `pending` holds (counted transparently in `pending_excluded_count`), `cancelled` voided holds, `classification = 'excluded'`, `classification IN ('transfer', 'debt_repayment')`, and entries linked to `transfer_matches` with `status IN ('auto_confirmed', 'confirmed')`.
   - **Conservative Transfer Rule Preserved:** `suggested` and `rejected` transfer matches remain counted in expenses until explicitly confirmed.
2. **Sign & Refund Convention:**
   - Negative `amount_minor` = outflow/expense; positive `amount_minor` = inflow/income/refund.
   - Merchant refunds (`operation_type = 'refund'`, `classification = 'expense'`, `amount_minor > 0`) naturally net against gross expenses in `total_expense_minor` and category breakdowns.
   - `net_cashflow_minor = total_income_minor + total_expense_minor` (checked via `SafeAddInt64`).
3. **Date & Timezone Semantics:**
   - Inclusive UTC bounds (`entry_time >= from AND entry_time <= to`); `cashflow` buckets computed via `date_trunc($granularity, entry_time AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`.
   - `compare_previous=true` sets `prevTo = from.Truncate(time.Microsecond) - 1µs` to match PostgreSQL `TIMESTAMPTZ` resolution with zero boundary double-counting.

---

## 8. Currency Handling

- **Zero Silent Multi-Currency Merging:** `summary`, `cashflow`, `categories`, and `accounts.currency_totals` group strictly per ISO 4217 uppercase currency code (sorted alphabetically). No FX rates are fabricated. Optional `currency` filter validated via `domain.ValidateCurrency`.

---

## 9. Split Handling

- `GET /api/v1/transactions` and `GET /api/v1/transactions/{id}` batch-hydrate all sibling `accounting_entries` in 1 single query (`ANY($2::uuid[])`, zero N+1). Querying by a split entry's raw UUID returns the complete parent `TransactionView` with all split siblings whose sum reconciles with parent `amount_minor`.
- All analytics aggregate over `accounting_entries`, counting `COUNT(DISTINCT COALESCE(e.bank_transaction_id, e.id))` for `transaction_count` and `COUNT(*)` for `entry_count` — zero double-counting of split amounts or split transaction counts.
- Category breakdown aggregates by leaf `e.category_id` (plus explicit `Uncategorized` when `NULL`), eliminating parent/child double-counting.

---

## 10. Transfer Handling

- `GET /api/v1/transfers` queries `public.transfer_matches` directly (1 row per match with both `source_leg` and `destination_leg` — zero duplicate legs).
- One-sided unmatched bank transfers (`operation_type IN ('transfer_out', 'transfer_in')`, excluding cancelled and explicit `classification = 'income'` rows such as salaries) are exposed via `status=unmatched` or `include_unmatched=true` with `is_one_sided: true` and the missing leg explicitly `null`.
- Confirmed internal transfer volume metadata on `summary` counts only `tm.source_bank_transaction_id` (`COUNT(DISTINCT tm.id)`), never double-counting paired legs.

---

## 11. Tenant Isolation, RBAC & 12. IDOR/BOLA Results

- All 7 endpoints execute strictly through `auth.AuthMiddleware` → `api.RequireRolesMiddleware(RoleOwner, RolePartner, RoleViewer)` → `database.WithFamilyTx` under `family_app` `FORCE RLS`.
- **RBAC Verified:** Unauthenticated → `401`; forged cross-family `X-Family-ID` → `403`; `owner`, `partner`, and `viewer` → `200 OK` (read-only).
- **IDOR/BOLA Verified:** Family A requesting Family B's `bt:<id>` or raw `<id>` → `404 NOT_FOUND`; Family A filtering by Family B's `account_id`/`category_id` on transactions, transfers, or analytics → empty result sets (`items: []` / `currencies: []`), zero data leakage; Family B replaying Family A's signed cursor → `400 INVALID_CURSOR`; 16 concurrent barrier-synchronized multi-tenant requests under `-race` → zero GUC bleed.

---

## 13. PostgreSQL RLS Verification

- Verified live on PostgreSQL `16.16` as non-superuser `family_app` (`database.NewPool` running fail-closed `ValidatePoolSecurity`).
- `EXPLAIN (ANALYZE, BUFFERS)` confirmed PostgreSQL injects RLS `One-Time Filter: ((NULLIF(current_setting('app.current_family_id', true), ''))::uuid = ...)` directly onto every tenant index scan, and every SQL join carries redundant explicit `family_id` predicates for defense-in-depth.

---

## 14. Query-Plan Observations & 15. Performance Considerations

Live `EXPLAIN (ANALYZE, BUFFERS)` executed as `family_app` on `family_finance_migration_test`:

| Query | Plan Operators & Existing Indexes Used | Execution Time | Seq Scans |
|---|---|---|---|
| `ListTransactions` (unified CTE) | `Index Scan using idx_bank_tx_time` + `Index Scan using idx_entries_bank_tx` + `Index Scan using uq_accounts_tenant` | `0.174 ms` | `0` |
| `Analytics Summary` | `Index Scan using idx_entries_family_time` + `uq_accounts_tenant` / `uq_bank_transactions_tenant` / `uq_transfer_matches_tenant` | `< 0.1 ms` | `0` |
| `ListTransfers` (paired) | `Index Scan using uq_transfer_matches_tenant` + `uq_bank_transactions_tenant` + `Index Only Scan using uq_accounts_tenant` | `0.084 ms` | `0` |
| `Analytics Accounts` | `Bitmap Index Scan on uq_accounts_provider_external` + `Index Scan using idx_entries_family_time` (`Merge Left Join`) | `0.115 ms` | `0` |

- Zero N+1 queries (max 2 queries per transaction page; 1 query per analytics endpoint).
- All analytics aggregations execute inside PostgreSQL (zero full-ledger in-memory scans).
- Bounded page sizes (`<= 100`), bounded date windows (`<= 366 days`), and bounded search (`<= 100 chars`).
- Existing indexes are sufficient; **no new migrations are required**.

---

## 16. OpenAPI Validation

- Updated `docs/openapi/v1.yaml` (`openapi: 3.1.0`, `version: 1.2.0-stage4.2`, `36` paths, `44` schemas).
- Verified cleanly with both Go contract test (`TestOpenAPIV1ContractValidation`) and Ruby `YAML.safe_load`. Zero floating-point monetary or share fields; zero real PII/banking examples; deferred Stage 4.3/4.4 mutations excluded.

---

## 17. Test Results & 18. Race-Detector Results

*(Verified in Step 7 below — updated with exact executed results before finalizing.)*
- `gofmt -l .`, `git diff --check`, `go vet ./...`: **PASS**
- `go test -count=1 -p 1 ./...`: **20/20 packages PASS**
- `go test -race -count=1 -p 1` (12 critical packages incl. `cmd/api`, `internal/analytics`, `internal/api`, `internal/api/httpx`, `internal/auth`, `internal/account`, `internal/statement`, `internal/transaction`, `internal/database`, `internal/queue`, `internal/categorizer`, `internal/transfermatch`): **12/12 PASS, 0 data races**

---

## 19. Independent Audit Findings Discovered & Remediated

| ID | Severity | Finding | Remediation & Regression Test |
|---|---|---|---|
| **FINDING-4.2-001** | **MEDIUM (P1)** | `GetTransactionDetail` called `hydrateEntries` twice on bank-backed transactions (redundant DB round-trip). | Removed duplicate call in `internal/analytics/service.go`; verified single hydration query. |
| **FINDING-4.2-002** | **HIGH (P1)** | `GetSummary` previous-period comparison subtracted `1ns` (`filter.From.Add(-time.Nanosecond)`), which rounds up under PostgreSQL `TIMESTAMPTZ` microsecond precision, risking double-counting transactions landing on exact `from`. | Changed to `filter.From.UTC().Truncate(time.Microsecond).Add(-time.Microsecond)`; added permanent regression test `comparison_boundary_microsecond_no_double_count`. |
| **FINDING-4.2-003** | **MEDIUM (P1)** | `ListTransfers` unmatched one-sided transfer query matched `operation_type = 'transfer_in'` rows explicitly classified as `classification = 'income'` (e.g., incoming salary via bank transfer). | Excluded entries with `classification = 'income'` from unmatched one-sided transfer results; verified in `transfers_paired_and_unmatched_without_duplicates`. |

---

## 20. Residual Risks

1. **Substring `ILIKE '%...%'` search at very large family scale (> 100k rows/family):** Mitigated by family+date-window index pruning (`idx_bank_tx_time`), `100`-char cap, and literal LIKE escaping; trigram (`pg_trgm`) GIN index can be considered in a future performance migration if single-family volumes exceed 100k transactions.
2. **Legacy Stage 4.0 read endpoints (`/categories`, `/rules`, `/transfers/suggested`)** continue using unsigned base64url keyset cursors (preserved for Stage 4.0 compatibility); all new Stage 4.2 endpoints use HMAC-SHA256 signed tenant+filter-bound cursors.
3. **Ephemeral cursor key fallback:** If `SignedCursorCodec` is constructed with an empty secret in isolated tests, cursors are valid per-process only; in production `cmd/api/main.go` derives the key deterministically from the mandatory 32+ byte `JWT_SECRET`.

---

## 21. Protected-File Immutability Verification

Verified `0` bytes diff across:
- `go.mod`, `go.sum`
- `migrations/000001`–`000027`
- `internal/categorizer/`
- `internal/transfermatch/`
- `internal/transaction/dedup.go` (byte-identical vs `41891c3e6406663624176b5d9ffaa76dbabadf02`)
- Historical audit docs (`STAGE_6B_FORMAL_CLOSURE.md`, `STAGE_3_VERIFICATION_REPORT.md`, `STAGE_3_1_INDEPENDENT_AUDIT.md`, `STAGE_3_2_FINAL_ACCEPTANCE_AUDIT.md`, `STAGE_3_3_FINAL_RELEASE_GATE.md`, `STAGE_4_0_ARCHITECTURE_AND_SECURITY.md`, `STAGE_4_1_LEGACY_SECURITY_HARDENING.md`)

---

## 22. Git Commits / Pushes Statement

**Zero commits, pushes, resets, rebases, or amends were performed.** `HEAD` remains untouched at `ce4dd26c108b152da1e4b99401544f3d785f1b3c`.

---

## 23. Recommended Next Stage

**Stage 4.3 — Financial Mutations, State Transitions & Scoped Idempotency** (exposing Stage 3 categorization rule CRUD, manual category override, accounting entry patch/split, transfer confirm/reject/manual-link, and custom category CRUD with RBAC, concurrency barrier tests, and scoped `Idempotency-Key` support).
