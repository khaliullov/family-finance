# Bank Data Ingestion & T-Bank Technical Discovery Plan

## 1. Executive Summary & Regulatory Reality

In consumer financial accounting within the Russian banking ecosystem (and specifically T-Bank / Tinkoff), there is a fundamental architectural reality:
1. **Public Developer APIs (T-API / Tinkoff Open API):** These officially target **Corporate / Business accounts** (`Т-Бизнес` / SME / Sole Proprietorships). They require corporate API tokens, corporate contracts, and webhooks geared toward merchant acquiring and corporate treasury. **Retail / Personal cards and debit accounts are NOT exposed via public developer OAuth2/REST APIs.**
2. **Retail Online Banking (`Т-Банк Онлайн`):** Access to personal banking is gated behind multi-factor authentication (SMS/Push OTP, session cookies, dynamic device fingerprints, and fraud-detection telemetry).
3. **CBR Open Banking Status:** The Central Bank of Russia (CBR) and FinTech Association Open API standards for retail Account Information Services (AIS) remain in pilot phases and require commercial financial licensing.

Therefore, building a self-hosted personal family accounting system **must not rely on an assumption of official retail personal API keys**. A multi-modal ingestion strategy is mandatory.

---

## 2. Ingestion Strategy Decision Matrix

| Ingestion Path | Feasibility for Retail T-Bank | Setup Complexity for Partners | Maintenance Burden | Security & Credential Hygiene | Production Role |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Path A: Official Business T-API** | ❌ **Inapplicable** to personal debit/credit accounts. | Low (API Token) | Very Low | High (Official Scoped Token) | Optional secondary module for self-employed/ИП transactions. |
| **Path B: Local Browser-Context Bridge (`tbank-capture`)** | ⚠️ **High Technical Feasibility / Requires Live Contract Discovery Gate** (reusing authenticated Chromium session). | Medium (Partner logs in once via browser UI; session persisted locally). | Medium (Vulnerable to web-app client changes). | **High** (Zero password/OTP storage; runs on local machine/Docker; same-origin read-only GET requests). | **Primary Automated Path for Retail T-Bank (Subject to Stage 0B.1 Connector Gate)**. |
| **Path C: FinTech Aggregators / Open Banking / OFD e-Receipts** | ⚠️ **Limited / Future** (Aggregators require corporate licensing or screen scraping; OFD gives receipt items, not balances). | High | High (External dependency) | Moderate | Deferred (Out of scope for MVP). |
| **Path D: Bank Statement Import (CSV / XLSX / 1C)** | ✅ **High Reliability Offline Baseline** (Native export from mobile app or web banking). | Very Low (Download & drag-and-drop file). | Very Low (Standard tabular format; requires regression tests for header changes). | **Maximum** (Zero credentials exchanged; offline parsing). | **Baseline Fallback & Offline Ingestion (Deferred Stage 0B.4)**. |

---

## 3. Authoritative Audit of T-Bank Discovery Evidence

Based on session `sess-20261122T145129Z-5b208342` from `tbank-capture` (1,677 observed responses, 587 eligible JSON responses, 85 endpoint fingerprints):

### 3.1 Observed Request/Response Facts (Strictly Verified from Session Logs)
- **Primary Operations Endpoint:** `GET /mybank/api/operations/timeline/public/legacy/v1/operations` (Classification confidence: 0.95).
- **Accounts & Details Endpoints:**
  - `GET /api/common/v1/accounts_light_ib`
  - `GET /api/common/v1/account_details_ib`
- **Statements Endpoint:** `GET /api/common/v1/statements`
- **Investments Endpoints:** `GET /mybank/api/investbox/account/all`, `GET /mybank/api/invest-portfolio/portfolios/accounts`.
- **Response Payloads & Field Names:**
  - Operations payload includes: `id`, `operationId`, `authorizationId`, `account`, `amount.value`, `amount.currency`, `accountAmount.value`, `accountAmount.currency`, `operationTime.milliseconds`, `debitingTime.milliseconds`, `merchant.name`, `brand.name`, `mcc`, `category`, `spendingCategory`, `subcategory`, `status`, `analytics.status`, `cashback`, `cashbackAmount`, `payment`, `refund`, `loyaltyBonus`, `loyaltyPayment`, `cardNumber`.
  - Timestamps are represented as integer milliseconds since Unix epoch (`*.milliseconds`).
  - Account responses contain nested `cards[]` with `id`, `name`, `paymentSystem`, `status`, `isVirtual`, `primary`.
  - Credit accounts contain `creditLimit`, `debtAmount`, `debtBalance`, `currentMinimalPayment`, `lastStatementDate`, `nextStatementDate`.

### 3.2 Inferred Behavior (Plausible Hypotheses from Data)
- **Card-to-Account Relationship:** Cards are nested under account records in `accounts_light_ib`, confirming that cards are access instruments rather than distinct balance-holding accounts.
- **Credit vs. Debit Model:** The presence of `creditLimit` and `debtAmount` on credit accounts confirms that T-Bank represents credit cards as credit facilities rather than negative debit balances.

### 3.3 Unverified Assumptions (Explicitly Unproven in Discovery Report)
- ⚠️ **Pagination Mechanism:** While the operations endpoint was observed 9 times with varying payload lengths, **actual query pagination is NOT proven**. The variations could stem from different account IDs or time buckets. Whether pagination uses page numbers (`page`/`size`), offset/limit (`offset`/`limit`), or an opaque cursor/pointer string (`cursor`/`pointer`) is an **unverified assumption**.
- ⚠️ **Date Filtering Query Parameters:** While the web banking UI allows users to select date ranges, whether the backend endpoint accepts temporal filters, and what those query parameter names are (`start`/`end` vs `from`/`to` vs `fromDate`/`toDate`), is an **unverified assumption**.
- ⚠️ **Date Parameter Formats:** Whether date filters expect Unix milliseconds (`1700000000000`) or ISO strings (`YYYY-MM-DD`) is **unverified**.
- ⚠️ **Required Request Headers:** Whether internal bank microservices require specific client headers (e.g. `x-app-version`, device fingerprint hashes, or specific `Accept` headers) is **unverified**.
- ⚠️ **Statement Endpoint Semantics:** Whether `/statements` returns structured JSON summaries or links to downloadable PDF statements is **unverified**.

### 3.4 Live Verification Status & Stage 7.2-B Manual Walkthrough Protocol (`PENDING_MANUAL_DISCOVERY`)

Stage 7.2-A implemented the passive, value-redacted `RequestObserver` (`page.on('request')`) and security/lifecycle hardening in `khaliullov/tbank-capture`, verified offline against unit tests, canary injection suites, and real headless Chromium + `httptest` simulations. **However, no live authenticated T-Bank session has been run yet.** All live request query parameters, date encodings, pagination cursors/limits, required client headers, live `WAITING` holds, and `401`/`403`/`429` error shapes remain **`UNKNOWN` / `HYPOTHESIS`** until the user performs a manual authenticated walkthrough:

1. Start `tbank-capture` locally in visible Chromium mode (`HEADLESS=false`, `DISCOVERY_RAW_CAPTURE=false`) — no agent automation touches login, OTP, MFA, PIN, or CAPTCHA.
2. Authenticate manually in the Chromium window.
3. Send `/discovery_start` in Telegram from your authorized private chat after login completes.
4. Browse manually: accounts portfolio, card views, operations feed, scroll/page through history, change date filters, and inspect statements (including any pending/`WAITING` holds if present).
5. Send `/discovery_stop` to flush barriers and generate the redacted Markdown/JSON report under `./data/discovery/reports/`.
6. Review the generated `request_signatures` and endpoint schemas before clearing any Stage 7.3 Go connector work.

> [!IMPORTANT]
> **Scoping & Non-Blocking Rule:** No coding agent shall write hardcoded production query parameter builders or pagination loops for live T-Bank operations until live `request_signatures` are empirically captured during the manual walkthrough above (`Stage 7.2-B`).
> **However, this gate is strictly NON-BLOCKING for Stage 0A (Core Financial Foundation) and Stage 1 (Core Domain & Database).** Core domain development, two-layer ledger modeling, and consistency tests proceed independently using versioned empirical fixtures and mock connectors.

---

## 4. Multi-Partner Consent & Authentication Flow

In a two-partner family (`family_id`):
- **Partner A (e.g., User)** has personal accounts at T-Bank and Sber.
- **Partner B (e.g., Spouse)** has personal accounts at T-Bank and Alfa-Bank.
- Neither partner should know or share the other's banking master password or phone OTP.

```
       [Partner A Workstation]                       [Partner B Workstation]
                  │                                             │
      Logs into personal T-Bank web                 Logs into personal T-Bank web
                  │                                             │
      ┌───────────┴───────────┐                     ┌───────────┴───────────┐
      │  tbank-capture Runner │                     │  tbank-capture Runner │
      │  (Instance A)         │                     │  (Instance B)         │
      └───────────┬───────────┘                     └───────────┬───────────┘
                  │ Pairing Secret Exchange                     │ Pairing Secret Exchange
                  ▼                                             ▼
       ┌────────────────────────────────────────────────────────────────────────┐
       │             Family Finance Core Server (Modular Monolith)              │
       │                                                                        │
       │  Connection A (Owner: Partner A)         Connection B (Owner: Partner B│
       │  Status: Active                          Status: Active                │
       └────────────────────────────────────────────────────────────────────────┘
```

---

## 5. Sidecar Security & Protocol Specification

### 5.1 Single-Use Pairing Secret Exchange
1. **Creation:** A partner initiates connection creation in the Family Finance UI (`POST /api/v1/connections`).
2. **Generation:** The core server generates a cryptographically secure, 32-byte single-use pairing secret (`sec_pair_...`) with a **10-minute expiry time**.
3. **Storage:** The server stores an Argon2id hash of the pairing secret in `bank_connections.pairing_secret_hash`. The raw secret is shown once to the user in the UI.
4. **Exchange:** The partner inputs the pairing secret into their local `tbank-capture` runner configuration. The runner calls `POST /api/v1/connections/pair` over TLS.
5. **Issuance:** The core server verifies the secret, immediately NULLs `pairing_secret_hash` (preventing replay attacks), sets `bank_connections.status = 'active'`, and returns a unique, long-lived `ConnectionAPIKey`.
6. **Authorization:** All subsequent data sync pushes from the runner must include `Authorization: Bearer <ConnectionAPIKey>`.

### 5.2 Strict Credential Isolation Boundary
- **Prohibited Data Transmission:** The sidecar runner is **strictly forbidden** from sending:
  - Browser session cookies (`connect.sid`, etc.)
  - Authorization tokens (`Bearer ...`, `x-auth-token`)
  - User bank passwords, PINs, or SMS/Push OTPs
  - Full card numbers (PANs) or CVV/CVC codes
- **Allowed Data Transmission:** The sidecar runner transmits ONLY sanitized, normalized JSON payloads containing account metadata, masked PANs (`*1234`), balances, and transaction history.

### 5.3 Encryption at Rest & Key Rotation
- Sensitive bank connection configuration is encrypted in PostgreSQL using **AES-256-GCM**.
- **Envelope Format:** `v1:<12-byte-nonce>:<16-byte-auth-tag>:<ciphertext>`.
- The version prefix (`v1`) allows future master key rotation without service downtime: a background worker re-encrypts old records using the new key version (`v2`).

### 5.4 Worker Ingestion Behavior & Monotonic State Machine Compliance

The background sync daemon (`cmd/worker` running as role `family_worker`) ingests bank payloads and must strictly adhere to the database evidence state machine:

1. **Payload Status Disambiguation:**
   - **Authorization Hold (`pending`):** Observed with `authorizationId`, status indicated as hold/blocked, and `debitingTime` unset.
   - **Settled Operation (`posted`):** Observed with final `operationId`, `debitingTime.milliseconds` populated, and bank balance cleared.
   - **Voided/Expired Hold (`cancelled`):** Observed with authorization dropped or operation status `FAILED` without clearing.

2. **Worker Database Mutation Rules:**
   - **New Operation:** Worker inserts a new row into `bank_transactions` (either `pending` or `posted`) and simultaneously creates the initial `accounting_entries` row within `WithFamilyTx(job.family_id)`.
   - **Pending Settlement (`pending` $\rightarrow$ `posted`):** When a previously recorded hold is matched by `external_auth_id`, the worker executes:
     ```sql
     UPDATE bank_transactions 
     SET booking_status = 'posted',
         posted_time = $1,            -- to_timestamp(debitingTime / 1000)
         account_amount_minor = $2,   -- finalized clearing debit
         external_id = $3,            -- operationId
         updated_at = NOW()
     WHERE id = $4 AND booking_status = 'pending';
     ```
     If `account_amount_minor` differs from the initial authorization (e.g. FX clearing variance or restaurant tip), the worker updates the corresponding unsplit `accounting_entries` row to maintain ledger balance.
   - **Hold Cancellation (`pending` $\rightarrow$ `cancelled`):** When an authorization hold expires or is voided:
     ```sql
     UPDATE bank_transactions 
     SET booking_status = 'cancelled',
         updated_at = NOW()
     WHERE id = $1 AND booking_status = 'pending';
     ```
     Settlement fields (`account_amount_minor`, `posted_time`, `external_id`) **must not** be updated during cancellation. The worker marks associated accounting entries as cancelled.
   - **Terminal State Deduplication (`posted` or `cancelled`):** If an incoming payload re-observes an already-posted or already-cancelled transaction, the worker **must skip** database updates (idempotent no-op). Any attempt to modify `account_amount_minor` or historical fields on a posted transaction will be rejected by `trg_bank_tx_immutable`.
   - **Immutable Fact Protection:** The worker has zero UPDATE permission on Category 1 immutable columns (`amount_minor`, `currency`, `account_id`, `raw_description`, `mcc`, `fingerprint_hash`, etc.). Any update touching these attributes is aborted by PostgreSQL triggers.

---

## 6. Stage 0B.1 Connector Gate: T-Bank Automated Sync Go / No-Go Decision Criteria

Before deploying automated background synchronization for T-Bank in production, the implementation team must pass the following Stage 0B.1 Gate:

```
[ Gate 0B.1a: Live Contract Capture & Verification ]
  ├── Verified: Actual query parameters for `/operations` captured via Playwright network listener.
  ├── Verified: Pagination boundary behavior tested (last page cursor vs empty list).
  └── Verified: Error codes on session timeout cleanly identified (HTTP 401 vs JSON status="FAILED").

[ Gate 0B.1b: Transport, uTLS & Security Hygiene ]
  ├── Transport: Evaluate uTLS-based client transport where technically appropriate for TLS fingerprint emulation.
  ├── Separation: uTLS is treated strictly as a transport concern, NOT an API compatibility guarantee.
  ├── Zero sensitive headers (cookies, auth tokens) in application logs.
  ├── PANs masked to last 4 digits in all models and payloads.
  └── AES-256-GCM encryption verified for stored sidecar pairing keys.

[ Gate 0B.1c: Versioned Fixtures & Tolerant Normalization ]
  ├── Treat observed request/response snapshots as versioned empirical evidence, NOT permanent authoritative contracts.
  ├── Normalization layer maps T-Bank DTOs to CanonicalBankTransaction without leaking provider schemas into core domain.
  └── End-to-end deduplication verified: repeated sync of identical operations yields zero duplicate rows in bank_transactions.
```

> [!NOTE]
> **Decoupled Architecture Rule:**
> 1. Passing Gate 0B.1 is **NOT** a prerequisite for Stage 1 (Core Domain & Database) or subsequent core financial engine development.
> 2. If Gate 0B.1 is delayed by bank anti-bot updates or session challenges, the core application functions completely via manual cash operations, test fixtures, and subsequent statement importers (Stage 0B.4), ensuring zero delivery downtime for the family accounting engine.
