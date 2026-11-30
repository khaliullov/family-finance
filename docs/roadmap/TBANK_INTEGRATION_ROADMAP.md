# T-Bank Integration Roadmap & Cross-Repository Audit

- **Scope:** `github.com/khaliullov/family-finance` and `github.com/khaliullov/tbank-capture`
- **Audit Date:** 2026-11-30
- **Audit Mode:** Strictly read-only repository, SQL migration, test, and protocol-evidence assessment
- **Target Product Goal:** Fully autonomous T-Bank Personal Client written in Go retrieving and synchronizing family financial data without requiring a permanently running browser, while preserving CSV import as a first-class fallback and executing all ingestion through a shared normalization, validation, deduplication, and immutable ledger pipeline.

---

## A. Executive Summary

- **Overall Integration Maturity:**
  - **Stage A (CSV Import — `tbank_csv_v1`):** **~85–90% Production-Ready (as standalone import)**, backed by extensive parsing, money-precision, staging/approval/override, and PostgreSQL 16 tests. Blocked from safe combined use alongside online sync due to **cross-path deduplication divergence** and missing OpenAPI schemas (`PATCH /imports/{id}/rows/{row_id}` absent from `docs/openapi/v1.yaml`).
  - **Stage B (Playwright Capture — `tbank-capture`):** **~70% Complete as Passive Discovery Collector / 0% Complete as Financial Sync Integration.** Persistent Chromium context, XHR/fetch filtering, credential sanitization, bounded queues, schema inference, and Telegram control work and pass unit tests. However, `tbank-capture` has **zero runtime bridge** to `family-finance`, **no `page.on('request')` listener** (leaving query parameter values, date formats, pagination contracts, and client headers unverified), and a false-positive pagination heuristic.
  - **Stage C (Standalone Go Client — `internal/connector/tbank` + `personal`):** **~35–40% Complete (Scaffold & `httptest`/PG16 Foundations Only).** Low-level `utls` TLS dialer, encrypted `Session`, `DBSessionStore` (CAS), `DBAuthAttemptStore`, `operations`/`accounts_light_ib` GETs, `PersonalConnector`, and `worker_jobs`/`SyncGate` pipelines exist, **but cannot run against live T-Bank today** due to unverified auth/MFA/pagination/headers contracts, intentional `501` auth lockouts, unwired session/auth stores, a runtime `ProviderCode` mismatch (`"tbank_personal"` vs `"tbank"`), missing `family_worker` DB column `UPDATE` grants in `Validator`, `DialTLSContext` bypassing `http.Transport.Proxy`, and incomplete card/balance mapping.
- **What Already Works:**
  1. End-to-end encrypted CSV statement upload, UTF-8 BOM / Windows-1251 parsing, `int64` minor-unit conversion (`domain.ParseMoney`), staging, row edits, owner approval (`approved_batch_revision` CAS), `SECURITY DEFINER` lifecycle overrides (`000024`–`000025`), and promotion into `bank_transactions` + `accounting_entries` (`internal/statement/`).
  2. Standalone passive Playwright browser observer & schema generator (`github.com/khaliullov/tbank-capture`) with `launchPersistentContext`, XHR/Fetch + domain/auth-path filters, bounded non-blocking queues, and Telegram status/report controls.
  3. PG16 database schema (`000001`–`000029`), `FORCE RLS`, `worker_jobs` claim/lease loop (`internal/queue/`), canonical `ORDER BY accounts.id ASC FOR UPDATE` ingestion & transfer matching (`internal/transaction/`, `internal/transfermatch/`), AES-256-GCM encryption (`internal/crypto/`), and `SyncGate` fail-closed guards.
- **Biggest Blockers:**
  1. **No verified request/auth/pagination network contract (Stage 0B.1 open):** Query parameter formats, pagination cursor/offset mechanics, required client headers (`x-app-version`, device fingerprints, CSRF tokens), pending-hold JSON payloads, and interactive/MFA login flows remain `UNKNOWN` or `HYPOTHESIS`.
  2. **Broken runtime wiring in `family-finance`:** `Service.SyncConnection` (`internal/transaction/service.go:239`) looks up `"tbank_personal"` while `PersonalConnector.ProviderCode()` returns `"tbank"`; `Validator.finalizeReport` (`internal/transaction/validator.go:681-733`) updates `000011` columns without `family_worker` `UPDATE` grants and discards the error; `DBSessionStore` and `tgRouter` are unwired dead code at runtime; `HandleAuthSession` returns `501` for live providers.
  3. **Cross-source double-counting hazard:** `statement.ComputeImportFingerprint` and `transaction.ComputeFingerprint` compute incompatible hashes, CSV rows lack `external_id`/`card_id`, `IngestBatch` lacks alias/fuzzy/settlement matching against CSV rows, and `IngestBatch` inserts `cancelled` operations directly into `accounting_entries` while ignoring `OperationType`.
- **Estimated Distance to Final Objective:** Moderate-to-high engineering effort across **6 strictly sequential stages (Stages 7.1–7.6)**: `Stage 7.1` (CSV & shared pipeline/dedup fixes) -> `Stage 7.2` (Playwright passive request/protocol discovery gate) -> `Stage 7.3` (Playwright authenticated sync bridge) -> `Stage 7.4` (Standalone Go client completion) -> `Stage 7.5` (3-way parity & shadow verification) -> `Stage 7.6` (cutover off permanent browser dependency & production hardening).

---

## B. Repository Baseline

### B.1 `github.com/khaliullov/family-finance` (`/Volumes/work/work/go/family-finance`)
- **Branch & Remote:** `master` tracking `origin/master`
- **Verified `HEAD` SHA:** `4ee15a1d87f37182a1acfb4a863c2fe452882d59` (`docs(audit): record Stage 4.4 independent adversarial audit report`)
- **Working Tree Status (pre-audit):** Clean (`git status --short` empty; `go.mod` specifies `go 1.27.4`, PostgreSQL `16.16`, `schema_migrations` at `29`, `dirty = false`)
- **Recent Relevant Commits:**
  - `4ee15a1` `docs(audit): record Stage 4.4 independent adversarial audit report`
  - `bcfdd14` `fix(api): remediate Stage 4.4 deferred P3 audit findings`
  - `3395c26` `fix(api,db): remediate Stage 4.3 adversarial audit findings` (Migrations `000028`–`000029`)
  - `da45af5` `fix(categorizer,transfermatch): close Stage 3.3 final release-gate P1 findings`
  - `c6ca1eb` / `c3f839c` Stage 6B statement ingestion & `tbank_csv_v1` parser (`000013`–`000025`)
  - `234d7b7` / `69e65f0` / `cf2a6e4` Stage 5B.1 bank auth/sync security hardening (`000012`)
  - `05a9c8e` Stage 5B validation & UI (`000011`); `3d40aae`..`dd85d4a` Stage 5A T-Bank personal client & auth store (`000010`)
- **Relevant Packages:** `cmd/api`, `internal/domain`, `internal/crypto`, `internal/database`, `internal/statement`, `internal/connector`, `internal/connector/tbank`, `internal/connector/tbank/personal`, `internal/transaction`, `internal/queue`, `internal/categorizer`, `internal/transfermatch`, `internal/telegram`, `internal/api`
- **Documentation References:** `docs/backlog.md`, `docs/discovery_tbank.md`, `docs/tbank-personal-connector-spec.md`, `docs/statement_ingestion.md`, `docs/openapi/v1.yaml`, `docs/audits/STAGE_6B_FORMAL_CLOSURE.md`, `docs/audits/STAGE_3_3_FINAL_RELEASE_GATE.md`, `docs/audits/STAGE_4_4_INDEPENDENT_ADVERSARIAL_AUDIT.md`

### B.2 `github.com/khaliullov/tbank-capture` (`/Volumes/work/work/go/tbank-capture`)
- **Branch & Remote:** `master` tracking `origin/master`
- **Verified `HEAD` SHA:** `3b125d6a43e6365d4fbaa3140e04407af756f100` (`feat(security): harden business domain auth filtering and add security audit report`)
- **Working Tree Status (pre-audit):** Clean (`git status --short` empty; `go.mod` specifies `go 1.27.0`, `playwright-go v0.4802.0`, `telebot.v3 v3.3.8`)
- **Recent Relevant Commits:**
  - `3b125d6` `feat(security): harden business domain auth filtering and add security audit report`
  - `24f2794` `other enhancements`
  - `a6c250a` `some enhancements`
  - `23e6d58` `added .env support`
  - `09e996f` / `fc83699` / `d602f8b` / `66d8e40` CR fixes & initial commit
- **Relevant Packages:** `cmd/tbank-capture`, `internal/config`, `internal/browser`, `internal/capture`, `internal/discovery`, `internal/telegram`
- **Documentation References:** `README.md`, `docs/README.md`, `docs/security-audit-report.md` (note: pre-fix captured session reports also exist gitignored under `data/discovery/reports/*.md`, `*.json`).

---

## C. CSV Readiness Assessment (`tbank_csv_v1`)

| Capability | Status | Evidence | Remaining Work |
| :--- | :--- | :--- | :--- |
| Format sniffing & registry (`tbank_csv_v1`) | **Implemented and tested** | `TBankCSVParser.Profile`/`Sniff` (`internal/statement/tbank_csv.go:51-103`), `NewDefaultParserRegistry` (`parser.go:20-24`), `TestTBankCSV_ValidReal122Rows_AndOFXCrossCheck` (`tbank_csv_test.go`). | None (caveat: Windows-1251 CSV exports omitting `"Имя счёта"` fail `Sniff`/`Parse` lines `98, 130`; document requirement or relax alias check only if legacy exports omit it). |
| Encoding & separator/quoting safety | **Implemented and tested** | UTF-8 BOM, UTF-8, Windows-1251 via `charmap.Windows1251`; `;` delimiter, `LazyQuotes=false`, 64 KiB record limiter (`tbank_csv.go:111-202, 639-678`); `TestTBankCSV_UTF8BOM`, `TestTBankCSV_Windows1251`, `TestTBankCSV_MalformedCSVQuoting`. | None for semicolon CSVs; T-Bank XLSX exports remain **Not implemented** (deferred `0B.4`). |
| Column & Tinkoff alias resolution | **Implemented and tested** | Order-independent lowercase normalization (`resolveColumns`, `tbank_csv.go:343-429`), Tinkoff/T-Bank aliases (`сумма платежа`, `категория`, `бонусы`, `учёт в аналитике`); `TestTBankCSV_ReorderedColumns`, `TestAudit_LegacyTinkoffSchema_HeaderAliases`. | Add contract test whenever T-Bank changes export headers. |
| Currencies & minor-unit math | **Implemented and tested** | `cleanAmountString` (`tbank_csv.go:629-635`) + `domain.ParseMoney`/`ValidateCurrency` (`internal/domain/money.go:44-196`), strict `int64`, currency match enforcement (`tbank_csv.go:450-453`); `TestTBankCSV_InvalidAmounts`, `TestTBankCSV_CurrencyMismatch`. | None. |
| MSK timestamps & status lifecycle | **Implemented and tested** | `02.01.2006 15:04:05` parsed in `Europe/Moscow` -> UTC (`tbank_csv.go:31, 434-438`); `OK/В обработке/Ошибка` mapped to `posted`/`pending`/`cancelled` (`469-480`); `TestTBankCSV_PendingOperations`, `TestIntegration_CancelledRowsCannotReachLedgerPromotion`. | None. |
| Operation types, zero checks & refunds | **Implemented and tested** | `ClassifyTBankOperation` (`tbank_csv.go:571-626`), zero-amount `card_check`, `analyticsFlag=="Нет"` guarded (`TestAudit_RefundClassification_AnalyticsFlagAloneCannotEstablishRefund`, `TestTBankCSV_ZeroAmountCardChecks`). | Review SBP description keyword parity (`"сбп"`) with `personal/mapper.go`. |
| Account selection & card association | **Implemented and tested** (with provenance gap) | Authoritative `Имя счёта` match before `CardMasks` fallback (`tbank_csv.go:227-264`, `TestAudit_AccountSelector_*`); `card_mask` (`^*[0-9]{4}$`) persisted. | `PromoteBatch` leaves `bank_transactions.card_id = NULL` (`service.go:1530-1547`) without resolving `card_mask` against `cards` when unique; CSV multi-account upload still requires 1 upload per target `account_id`. |
| Duplicate detection & alias/pending lifecycle | **Implemented and tested** (within CSV) / **Broken cross-source** | `MatchStagedRows` 4-priority engine (`internal/statement/dedup.go:1976-2546`), `bank_transaction_fingerprint_aliases` (`000017`–`000020`), `settle_pending_bank_transaction` / `cancel_pending_bank_transaction_atomic` (`000023`). | **Critical:** Incompatible with `transaction.ComputeFingerprint` and `IngestBatch`; same period imported via CSV and online sync causes double counting (Section F). |
| Balance reconciliation | **Implemented and tested** (unsupported by T-Bank CSV) | `EvaluateReconciliation` (`reconcile.go:31-114`), `statement_reconciliation_overrides` (`service.go:915-923`). Because T-Bank CSV omits opening/closing balances, `tbank_csv_v1` sets `IsReconcilable: false` (`tbank_csv.go:311-315`). | Non-blocking by design; balances come from manual account balance updates (`PATCH /accounts/{id}/balance`) or online sync. |
| Staging concurrency, overrides & security | **Implemented and tested** | `AcquireFamilyImportSlot` cap 2 (`concurrency.go:22-51`), `batch_revision` CAS revocation, `SECURITY DEFINER` `staged_lifecycle_overrides` (`000024`–`000025`), `STMT` AES-GCM AAD (`crypto/envelope.go`), `FORCE RLS`, 10 MiB cap (`handler.go:172`, `000013`). | Resolve `20 MiB` parser limit (`tbank_csv.go:24`) vs `10 MiB` DB/HTTP limit (`service.go:273`) documentation consistency; add upload-to-HTTP-API error/OpenAPI coverage. |
| OpenAPI contract parity (`docs/openapi/v1.yaml`) | **Partially implemented** | 8/11 handler routes exist as thin stubs in `v1.yaml:1792-1904` without request/response schemas. | **`PATCH /api/v1/imports/{id}/rows/{row_id}` is completely missing from `v1.yaml`**; aliases `/imports/upload` and `/imports/{id}/confirm` undocumented; add full multipart/JSON schemas. |

---

## D. Playwright Readiness Assessment (`tbank-capture`)

| Capability | Status | Evidence | Remaining Work |
| :--- | :--- | :--- | :--- |
| Persistent Chromium context & preflight | **Implemented and tested** (mocked preflight; no live browser test) | `Manager.Start` (`internal/browser/browser.go:46-92`), `DefaultPreflightChecker` (`preflight.go:1-295`), `Navigation.GotoURL` (`navigation.go`), unit tests in `browser_test.go`. | Add optional non-CI headless smoke test; use `ctx` in `Manager.Start`; keep user-controlled manual login exclusively. |
| Passive response observer (`OnResponse`) | **Implemented and tested** | `ResponseHandler.AttachContext` (`internal/capture/response_handler.go`), 8 workers, `response_handler_test.go`. | Add safe **`page.on('request')`** metadata observer recording **only** allowed query-parameter names/format shapes and non-secret request header names (`x-app-version`, etc.) — **never** `Cookie`, `Authorization`, OTPs, passwords, or request secret values. |
| Domain & auth-path filtering | **Implemented and tested** (post-session commit `3b125d6`) | `Filter.IsAllowedHost`, `EligibleResourceType` (`xhr`/`fetch`), `EligibleContentType` (`json`), 10 MB cap, `CheckEligiblePath` (`response_filter.go:62-179`), `response_filter_test.go:301-315`. | Fix `case "token":` (`response_filter.go:170-175`) so mid-path `/token/refresh` is also blocked; move `RecordObservation` after `CheckEligiblePath` (`response_handler.go:282`) so blocked auth hosts (`id.tbank.ru`) don't report `allowed: true`; clarify `docs/security-audit-report.md` (`*.tinkoff.ru` claim + remove committed chat ID + delete/regenerate stale pre-fix session reports in `data/discovery/`). |
| Credential sanitization & redaction | **Implemented and tested** (minor gaps) | `SanitizeCredentials` (`response_filter.go:282-372`), `NormalizedURL` query stripping, `AnalyzeJSON` drops all values (`schema.go:25-48`). | Respect `MAX_JSON_DEPTH` (`32`) instead of hardcoded `64` (`response_filter.go:315`); sanitize raw `err` in `response_handler.go:378`; harden `sanitizeWarning` (`collector.go:718-729`) for quoted URLs. |
| Bounded queues, backpressure & shutdown | **Implemented and tested** (with stop-race nuance) | `respQueue` (`256`, non-blocking drop -> `RecordQueueOverflow`), `Store.queue` (`128`, barrier flush `FlushSession` in `store.go:85-121`). `sess-756169c4` observed `queue_full: 12` safely without blocking browser. | Fix `StopSession` (`main.go:259-265`, `response_handler.go:162-171`) ordering so `collector.BeginStopping` prevents post-stop fallback matching `ActiveSession()`; check `active` in `enqueue`. |
| Schema inference & endpoint classification | **Implemented and tested** (has false positives) | `NormalizePath`, `BuildFingerprintID`, `AnalyzeJSON`, `Classifier.Classify` (`classifier.go:16-89`). | **Fix `hasPaginationSignal` (`collector.go:731-743`)** false positives triggered by `"total"`/`"count"` monetary fields; tighten `Classifier` so `/clientOffers`, CMS `/getResponse`, and `/simba.json` don't misclassify as transactions/accounts. |
| Telegram bot & reporting | **Implemented** (untested middleware/handlers) | `internal/telegram/bot.go` (`authMiddleware`, `/status`, `/diagnostics`, `/discovery_*`, `/report`), zero PII/paths leaked. | Add unit tests for `authMiddleware` and command handlers in `internal/telegram/`. |
| Integration with `family-finance` | **Not implemented** (100% disconnected) | Separate repos/modules; `family-finance` lacks `/connections/pair`, sidecar sync endpoints, or Playwright capture ingestion adapter; `HandleAuthSession` returns `501` (`handler.go:721-725`). | Design & implement fail-closed Stage 7.3 Playwright sync bridge (`local capture/sidecar` -> `CanonicalBankTransaction` -> shared ingestion pipeline). |

---

## E. Standalone Go Client Assessment (`internal/connector/tbank` & `personal`)

| Component | Status | Evidence | Gaps & Dependencies |
| :--- | :--- | :--- | :--- |
| `PersonalHTTPClient` + `utls` TLS dialer (`tls.go`, `transport.go`) | **Implemented but insufficiently tested** (`tls`/`transport` lack unit tests & live `tbank.ru` test) | `HelloChrome_120`/`Firefox_120`/`Edge_106`, `ForceAttemptHTTP2`, 10 MB body limit, redirect origin check + cross-origin sensitive header strip (`transport.go:59-189`). | **`DialTLSContext` (`transport.go:77-79`) bypasses `http.Transport.Proxy`** for HTTPS CONNECT tunneling; zero `tls_test.go`/`transport_test.go`; browser compatibility (HTTP/2 settings, ALPN, header order, cookies, CSRF) unverified against live `tbank.ru`. |
| Request headers & cookies (`client.go:51-71`, `session.go`) | **Partially implemented (speculative)** | Static Chrome 120 headers; `Session` AES-256-GCM encrypted + `CookieJar`. | `x-app-version`, device fingerprints, `w-csrf-token` attachment (`transport.go` strips on redirect, `client.go` never sends it), and required headers are **HYPOTHESIS** (`docs/discovery_tbank.md:50`). |
| `DBSessionStore` & cookie persistence (`session_store.go`) | **Implemented and tested**, **UNWIRED at runtime** | `DBSessionStore` CAS versioning + `FOR UPDATE` tested (`TestDBSessionStore_PostgreSQL_CASConcurrency`). | **`PersonalConnector` (`connector.go:71-161`) takes `[]byte`, rotates cookies only in memory, and discards them**; `NewDBSessionStore` is called ONLY in tests! Must wire `SaveSession` back to `bank_connections` on cookie rotation/refresh. |
| `DBAuthAttemptStore` & Telegram OTP router (`auth_state.go`, `auth_store.go`, `internal/telegram/challenge.go`) | **Implemented and tested**, **UNWIRED dead code** | `000010` (`bank_auth_attempts` + `resolve_telegram_auth_challenge`/`consume_telegram_auth_challenge`), `TestDBAuthAttemptStore_PostgreSQL_FORCE_RLS`. `cmd/api/main.go:130-138` creates `authAttemptStore` & `tgRouter` and never uses them. | No webhook or `getUpdates` poller, no `/connections/{id}/auth/*` T-Bank flow (`HandleAuthSession` returns `501`), and upstream T-Bank interactive/MFA endpoints remain `UNKNOWN`. |
| `FetchAccounts` & `MapAccountItemToDTO` (`client.go:92-128`, `mapper.go:248-326`) | **Partially implemented (with bugs & schema drift)** | `GET /api/common/v1/accounts_light_ib` verified path; handles debit/credit/savings/deposit types. | Only reads singular `item.Card` (ignores `cards[]` array observed in real captures); **sets `MaskedPAN: item.Card.Name` instead of `value` (`mapper.go:316`)**; ignores `creditLimit`, `debtAmount`, `availableBalance`; synthetic `testdata/accounts_light_ib.json` mismatches real field structure. |
| `FetchAccountDetails` (`client.go:131-156`) | **Partially implemented, UNWIRED** | `GET /api/common/v1/account_details_ib` (`?account=<id>` is **HYPOTHESIS**). | Never called by `PersonalConnector.FetchAccounts`/`FetchBalances`; **skips `resp.ResultCode` auth/error check** (`150-155`). |
| `FetchTransactions` (`client.go:162-227`) & `MapOperationToCanonical` (`mapper.go:148-244`) | **Partially implemented (`httptest`-only; no pagination/dates)** | `GET /mybank/api/operations/timeline/public/legacy/v1/operations`, `json.Number` `ParseMoney`, `OK`/`WAITING`/`FAILED` mapping. | Rejects `params.Cursor != ""` (`ErrUnsupportedOperation`), sends zero date/pagination query params, returns `HasMore: false` -> **cannot perform incremental or multi-page historical sync**; ignores `operationId.value`, `brand.name`, and `amount.value` JSON number fixture parity; misses `JPY`/`KWD`/`BHD` in `supportedCurrencies` (`mapper.go:16-26`). |
| Connection `ProviderCode` & Worker `Validator` wiring | **Broken at runtime (2 P1 bugs)** | `transaction.Handler` creates `"tbank_personal"`; `PersonalConnector.ProviderCode()` returns `"tbank"`; `Validator` (`000011`) runs in `family_worker`. | 1. **`Service.SyncConnection` (`service.go:239`) fails on `"tbank_personal"`** because `"tbank_personal" -> "tbank"` mapping exists only in `validator.go:171`. 2. **`family_worker` lacks `UPDATE` grant on `last_validated_at`, `last_validation_status`, `last_validation_report_id`**, and `finalizeReport` (`validator.go:681`) swallows errors (`_ = database.WithFamilyTx(...)`). |
| Error classification, retry, rate limiting & circuit breaking | **Partially implemented (speculative)** | `handleHTTPError` (`401/403`, `429`, `5xx`), `ResultCode` `"AUTH"`/`"SESSION"`, `worker_jobs` exponential backoff. | T-Bank's real session-expiry/OTP/WAF responses are unverified (`discovery_tbank.md:57`); no per-connection rate limiter / `Retry-After` honor / jittered sync throttle exists in `PersonalClient`. |

---

## F. Shared Pipeline Assessment

### Current Pipeline Topology (Observed As-Built vs Target Concept)

```text
[CSV Upload: POST /imports]                    [Bank Sync: POST /connections/{id}/sync -> queue.Worker]
          │                                                       │
          ▼                                                       ▼
 internal/statement/tbank_csv.go               internal/connector/tbank/personal/mapper.go
   • Hash: statement.ComputeImportFingerprint    • Hash: transaction.ComputeFingerprint
   • ExternalID: nil                             • ExternalID: op.ID / op.AuthorizationID
   • Card: card_mask='*1234', card_id=nil        • Card: card_id=UUID, card_mask=nil
   • Cancelled: blocked from ledger              • Cancelled: NO block if external_id misses!
          │                                                       │
          ▼                                                       ▼
 internal/statement/dedup.go                   internal/transaction/ingest.go
   • 4-priority dedup + alias table              • Priority 1/2 external_id; Priority 3 exact hash only
   • Settlement/cancellation SECURITY DEFINER    • NO alias table, NO fuzzy/pending settlement check
   • Entry classification respects transfer_*    • Entry classification IGNORES OperationType (<0 expense, >0 income)
          │                                                       │
          └──────────────────────► PostgreSQL 16 ◄────────────────┘
                             bank_transactions + accounting_entries
                                         │
                                         ▼
                        internal/transfermatch + internal/analytics + internal/api
```

### Concrete Shared-Pipeline Defects & Incompatibilities
1. **Duplicated & Divergent Normalization (`tbank_csv.go` vs `personal/mapper.go`):**
   - Refund logic differs (`"отмена"`/`"reversal"` + `analyticsFlag=="Нет"` in CSV vs `"возврат"`/`"refund"` in connector).
   - Transfer logic differs (`"сбп"` matched in connector `ClassifyOperation` vs category `"Переводы"` in CSV; `"Бонусы"`/`"Проценты"` mapped to `transfer_in` in CSV).
   - Currency support differs (`internal/domain/money.go` supports `JPY`/`KWD`/`BHD`, which CSV inherits, whereas `personal/mapper.go:16-26` `supportedCurrencies` omits them).
2. **Incompatible Transaction Identity Hashes (`statement/dedup.go` vs `transaction/dedup.go`):**
   - `statement.ComputeImportFingerprint` hashes `accountID|status|clearingTime(SettledTime||TransactionTime)|amount|currency|CanonicalizeDescription(rawDesc)`.
   - `transaction.ComputeFingerprint` hashes `accountID|TransactionTime|amount|currency|TrimSpace(rawDesc)` (no status, ignores `SettledTime`, case/whitespace sensitive).
   - Combined with CSV setting `RawDescription = Описание + " - " + Сообщение` while online sync sets `RawDescription = op.Description`, **the same T-Bank operation produces two unrelated hashes**.
3. **Guaranteed Cross-Source Double Counting & Missing Alias Integration:**
   - **CSV -> Online Sync:** `IngestBatch` checks `external_id`, `external_auth_id`, and exact `transaction.ComputeFingerprint` only (`internal/transaction/ingest.go:230-592`). Since CSV rows have `external_id = NULL` and a different fingerprint, **online sync re-inserts every previously imported CSV transaction**.
   - **Online Sync -> CSV:** CSV Priority 1/2 misses (`external_id = nil`, hash mismatch). CSV Priority 4 fuzzy check (`dedup.go:2505`) filters `AND raw_description != $5`, so when `Сообщение` is empty and descriptions match, **even fuzzy review misses and CSV auto-promotes a duplicate row**.
   - `IngestBatch` never reads or writes `bank_transaction_fingerprint_aliases` (`000017`).
4. **Online Sync `cancelled` Row & `transfer` Classification Divergence:**
   - Statement ingestion blocks `cancelled` rows from ledger creation (`chk_staged_cancelled_no_commit`, only updating existing `pending` holds). `IngestBatch` Priority 3 (`ingest.go:471-592`) inserts unmatched `cancelled` operations as `accounting_entries` (`expense`/`income`).
   - Statement promotion maps `transfer_in`/`transfer_out` `OperationType` to `accounting_entries.classification = 'transfer'`; `IngestBatch` (`ingest.go:560-568`) ignores `OperationType` and maps any negative amount to `'expense'` and positive to `'income'`.
5. **Card & Provenance Asymmetry:**
   - CSV records `card_mask` with `card_id = NULL`; connector sets `card_id` with `card_mask = NULL`. Neither populates both or cross-resolves safely.
   - However, both preserve raw evidence provenance: `statement_documents` (STMT AES-GCM) for CSV, `raw_bank_payloads` (sanitized JSONB + BYTEA) for connector.
6. **Lock-Order & Concurrency Compatibility (Good Foundation):**
   - Both paths respect canonical `accounts ORDER BY id ASC FOR UPDATE` locking (`statement/service.go:1318`, `transaction/service.go:301`, `transfermatch/matcher.go`), and `internal/queue` enforces DB connection fencing tokens (`000007`/`000012`).

---

## G. Protocol Discovery Inventory

*(Zero secrets, cookies, authorization headers, tokens, or PII included.)*

| Contract / Feature | Evidence | Confidence | Missing Information |
| :--- | :--- | :--- | :--- |
| **Interactive Auth / Login** (`/auth/step`, `/auth/pin`, `/preidentity/*`, OpenID/SSO) | Excluded by `tbank-capture/internal/capture/response_filter.go:116-179`; `testdata/README.md:56-57`. | **UNKNOWN** | Exact step sequence, payloads, CSRF/anti-bot checks, cryptographic/PKCE parameters, device attestation. |
| **MFA / SMS / Push Challenge Protocol** | `docs/discovery_tbank.md:7`, `internal/connector/tbank/personal/auth_state.go` + Telegram router exist only for local challenge orchestration. | **UNKNOWN** | Real T-Bank challenge creation/poll/submit endpoints, retry/cooldown limits, push vs SMS formats. |
| **Session Cookies & CSRF (`sessionId`, `psid`, `wses`, `wuid`, `w-csrf-token`)** | Referenced in `docs/tbank-personal-connector-spec.md:350`, `handler.go:696`, `transport.go:110-111`; never captured (`OnResponse`-only, cookie headers stripped/not recorded). | **HYPOTHESIS** | Actual cookie names, domains/paths, expiration TTLs, CSRF header requirements on GET vs POST, cookie rotation semantics. |
| **Session Health Check (`GET /api/common/v1/session_status` / `/session/validate`)** | Paths observed in pre-fix `tbank-capture` reports (`report-sess-756169c4.md`, `spec.md:341`), bodies excluded. | **HYPOTHESIS** | Request query params, HTTP/JSON contract indicating alive vs expired vs challenge-required. |
| **TLS / uTLS & HTTP/2 Fingerprint** | `tls.go:95-105` (`HelloChrome_120`); tested only against HTTP `httptest.NewServer`. | **HYPOTHESIS** | Whether `utls.HelloChrome_120` + `net/http` `http2` frame/header order passes live T-Bank WAF/anti-bot checks under repeated polling. |
| **Required HTTP Request Headers** (`x-app-version`, `User-Agent`, `Referer`, device headers) | `client.go:63-68` guesses Chrome 120 headers; `tbank-capture` lacks `OnRequest` (`docs/discovery_tbank.md:50`). | **HYPOTHESIS** | Exact required non-secret headers/client versions expected by `/api/common/v1/*` and `/mybank/api/*`. |
| **Accounts List (`GET /api/common/v1/accounts_light_ib`)** | Real captures (`sess-5b208342`, `sess-756169c4`) confirm URL `fetch` `200`, `payload[]` with `id`, `name`, `accountType`, `status`, `moneyAmount`, `creditLimit`, `card`, `cards[]`. | **PARTIALLY VERIFIED** | Query params (if any), full enum values for `accountType`/`status`, multi-currency / joint / closed account edge cases (`models.go` omits `cards[]`/`creditLimit`/`debtAmount`). |
| **Account Details (`GET /api/common/v1/account_details_ib`)** | Captured in `sess-5b208342` & `sess-756169c4` (`authorizationsAmount`, `creditLimit`). `client.go:134` sends `?account=<id>`. | **PARTIALLY VERIFIED** | Verified query param name (`account` vs path/other), mapping to available vs current vs credit debt balance. |
| **Card Discovery** | Real `/accounts_light_ib` schema includes `cards[]` (`id`, `value` `*1234`, `name`, `paymentSystem`, `status`, `primary`). No separate cards endpoint verified. | **PARTIALLY VERIFIED** | Full enum of card `status` & `paymentSystem`; whether virtual/supplementary cards appear elsewhere. |
| **Transaction History (`GET /mybank/api/operations/timeline/public/legacy/v1/operations`)** | Captured across 7–9 calls (`0.95` confidence): `payload[]` with `operationId.{source,value}`, `amount.value` (**JSON number**), `amount.currency`, `operationTime.milliseconds`, `debitingTime.milliseconds`, `status`, `mcc`, `merchant`, `category`. | **PARTIALLY VERIFIED** | Live `WAITING` pending holds (`debitingTime: null`), `refund` linkage fields, foreign-currency vs account-currency pair fields, authorization IDs across pending->posted transitions. |
| **Pagination & Date Filtering** | `tbank-capture` never captures query values; `IsPaginated` on `/operations` was false-positived by `total`/`count` substrings (`collector.go:731-743`); `discovery_tbank.md:47-49`. | **UNKNOWN** | Exact query parameter names (`start`/`end`/`from`/`to`/`cursor`/`limit`/`account`), timestamp unit (ms vs ISO), maximum page/window size, end-of-stream termination. |
| **Incremental Synchronization** | `bank_connections.sync_cursor` (`000006`) + `SyncParams.Cursor` exist in Go, unused in `PersonalClient.FetchTransactions`. | **UNKNOWN** | Watermark semantics (lookback window around `operationTime` vs `debitingTime` + pending overlap), server cursor support vs bounded time-slice polling. |
| **Statements (`GET /api/common/v1/statements`)** | Captured (`0.70`): returns `payload[]` with `period.{start,end}.milliseconds`, `periodStartBalance`, `periodEndBalance`, `balance`, `billedDebt`. | **PARTIALLY VERIFIED** | Request params, statement reconciliation suitability vs account closing balances. |
| **Error Classification & Rate Limiting** | Real capture `sess-756169c4` observed HTTP `400`, `401`, `404`, `429` on `www.tbank.ru`; body structures for errors/rate limits uncaptured (`discovery_tbank.md:57`). | **HYPOTHESIS** | Exact `401`/`403`/`429` JSON error payloads, `Retry-After` headers, soft JSON `resultCode` expiry/OTP codes. |

---

## H. Security & Reliability Assessment

1. **Credential & Session Protection:**
   - **Strong foundations:** `family-finance` forbids client-supplied cookies/tokens/passwords/OTP on `HandleAuthSession` (`400`, `handler.go:689-710`), restricts credentials at rest to AES-256-GCM encrypted `BYTEA` (`crypto/aes.go`), enforces Argon2id/raw 32-byte keys (`crypto.ParseMasterKey`), redacts `Session.String()`, and scrubs `Authorization`/`Cookie`/`X-CSRF-Token`/`w-csrf-token` on cross-origin redirects (`transport.go:108-115`).
   - **Gaps:** `DBSessionStore` is unwired so updated/rotated cookies aren't saved back securely; `tbank-capture` persistent Chrome profile (`data/browser-profile/`) stores plaintext Chromium cookies on host disk (`0700` dir, gitignored), making strict host-user isolation mandatory during Stage B discovery/sync.
2. **Tenant Isolation & Least-Privilege PostgreSQL Roles:**
   - All tenant tables enforce `FORCE ROW LEVEL SECURITY` (`app.current_family_id`), composite `(family_id, ...)` FKs, and split roles (`family_app`, `family_worker`, `family_queue_definer`, `family_auth_definer`, `family_auth_verifier`).
   - **Concrete DB Privilege Bug (`000011` + `validator.go:681-733`):** `family_worker` runs `ProcessBankValidationJob` -> `Validator.finalizeReport` and attempts to `UPDATE bank_connections (last_validated_at, last_validation_status, last_validation_report_id)` without column grants, while `finalizeReport` discards the SQL error. Needs Migration `000030` + fail-closed error propagation.
3. **Logging & Redaction Hygiene:**
   - `family-finance` (`tbank_personal_integration_test.go`, `connector_test.go`) verifies no credential leaks in `Session.String()` and error sanitizers; `raw_bank_payloads` strips transport headers.
   - `tbank-capture` prevents value capture via `AnalyzeJSON`, **but** has 4 minor hardening items: `response_handler.go:378` raw error log, `collector.go:718-729` URL regex gaps, `response_filter.go:170-175` trailing-only `token` match & `282` order vs `RecordObservation`, plus `docs/security-audit-report.md` inaccuracies and an active numeric `TELEGRAM_CHAT_ID` committed in documentation (`docs/security-audit-report.md:69`).
4. **Data Retention:**
   - `staged_bank_transactions` and `statement_documents` preserve audit trails cleanly; `raw_bank_payloads` (`000001`) is append-only immutable. For `tbank-capture`, discovery reports must remain strictly ephemeral/gitignored (`data/discovery/`).
5. **Concurrency, Retry Safety & Idempotency:**
   - `bank_connections` fencing (`sync_version`, `active_sync_token`, `sync_locked_until`, `fencing_token`, `000007`/`000012`), `queue_sec.claim_next_worker_job` (`FOR UPDATE SKIP LOCKED`, heartbeat renewal), canonical `accounts ORDER BY id ASC FOR UPDATE` locks, and single-tx commit guarantees provide strong concurrency safety once `IngestBatch` cross-source deduplication is fixed.
   - `personal/mapper.go` batch validation fails fast cleanly on corrupt rows (`TestBatchMapping_FailFast`), preventing partial sync checkpoints (`TestPersonalConnector_IncompleteRetrieval_BlocksSyncCheckpoint`), **however** `IngestBatch` lacks a `cancelled`-entry gate and transaction/alias dedup parity.
6. **Failure Recovery, Rate Limiting & Bank Compatibility:**
   - `queue.Worker` handles crash recovery via lease expiration and exponential backoff (`CalculateBackoff`).
   - **Missing safeguards for live T-Bank:** No per-connection jittered scheduler/rate limiter, `Retry-After` handling, or HTTPS proxy support with `DialTLSContext` (`transport.go:77-79` silently drops `http.Transport.Proxy` for TLS!). Also `SyncConnection` aborts on `"tbank_personal"` provider name mismatch (`service.go:239`).

---

## I. Implementation Roadmap

### Stage Numbering Alignment
Existing repo history occupies Stages `0A`, `0B` (`0B.1`–`0B.4`), `1`, `2`, `3` (`3.0`–`3.3`), `4` (`4.0`–`4.4`), `5A`, `5B` (`5B.1`), and `6B` (`6B.2`–`6B.25`), with SQL migrations up to `000029`. To avoid collisions, this roadmap defines **Stage 7 (`7.1`–`7.6`)**, explicitly satisfying prior deferred gates `Stage 0B.1` and `Stage 5A/5B.1`, with new SQL migrations starting at `000030`.

---

### Stage 7.1 — CSV Fallback Completion & Shared Pipeline Dedup Unification *(Implemented in Working Tree; Pending Independent Audit — see [STAGE_7_1_IMPLEMENTATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_7_1_IMPLEMENTATION_REPORT.md))*
1. **Objective:** Make CSV import a rock-solid user-facing fallback and eliminate cross-source double counting, cancelled-entry leakage, and OpenAPI drift before any online T-Bank sync runs.
2. **Scope:** Harden `internal/statement` (`tbank_csv_v1` edge cases, optional `card_mask -> card_id` unique lookup, OpenAPI `/imports` schemas + `PATCH /imports/{id}/rows/{row_id}`), unify shared normalization/classification rules (`internal/domain` or `internal/transaction`/`internal/statement` shared normalizer), unify cross-source dedup (`IngestBatch` + `statement/dedup.go` + `bank_transaction_fingerprint_aliases` + `cancelled` guard + `OperationType` -> `'transfer'` classification), and fix `Service.SyncConnection` `"tbank_personal"` provider lookup + Migration `000030` (`family_worker` `UPDATE` grants for `bank_connections` validation columns + `finalizeReport` error check).
3. **Existing Dependencies:** Migrations `000001`–`000029`; protected financial/ledger triggers (`trg_split_sum_entries_deferred`, `trg_bank_tx_*`, `bank_transaction_split_baselines`). *(Preserve protected files/hashes where constrained; extract shared normalization only into non-conflicting helpers or coordinate authorized edits cleanly.)*
4. **Packages & Components Likely to Change:** `internal/statement/{tbank_csv.go,dedup.go,service.go}`, `internal/transaction/{ingest.go,service.go,validator.go,dedup.go}`, `internal/connector/tbank/{connector.go,personal/mapper.go}`, `migrations/000030_*`, `docs/openapi/v1.yaml`, `internal/api/openapi_test.go`.
5. **Required Implementation Work:**
   - Extract shared T-Bank/bank canonical normalization & operation classification helper used by both `tbank_csv_v1` and `tbank/personal/mapper.go` (aligning `"сбп"`, refunds, bonuses/interest, `card_check`, minor units, and `NormalizeCurrencyCode` with `domain.ValidateCurrency`).
   - Add cross-source deduplication so CSV `PromoteBatch` and connector `IngestBatch` inspect canonical descriptions (`CanonicalizeDescription`) and `bank_transaction_fingerprint_aliases` symmetrically (blocking CSV -> Sync and Sync -> CSV duplicates, and preventing `raw_description == st.RawDescription` from bypassing fuzzy review).
   - Enforce `cancelled` hold handling in `IngestBatch` matching `statement`: never insert unmatched `cancelled` ops as active `expense`/`income` ledger rows; map `transfer_in`/`transfer_out` `OperationType` consistently to `'transfer'` (or deterministic transfer candidate parity).
   - Fix `Service.SyncConnection` provider resolution (`"tbank_personal" -> "tbank"` / align `ProviderCode()`), add Migration `000030` granting `family_worker` `UPDATE` on `(last_validated_at, last_validation_status, last_validation_report_id)` and fix `Validator.finalizeReport` error handling.
   - Complete `docs/openapi/v1.yaml` paths & schemas for all 11 statement routes including `PATCH /api/v1/imports/{id}/rows/{row_id}` and resolve `20 MiB` vs `10 MiB` parser limit consistency.
6. **Security Requirements:** Zero weakening of `FORCE RLS`, `staged_lifecycle_overrides`, or `bank_transaction_split_baselines`; maintain `family_worker` strict column-level grants only (`000030`).
7. **Unit Tests:** Cross-source fingerprint equivalence tests; CSV<->Connector classifier parity tests; `IngestBatch` cancelled-row & `OperationType='transfer_out'` unit tests; `Validator` error propagation unit tests; OpenAPI spec completeness test.
8. **Integration Tests (PG16):** `CSV upload -> promote -> Online Sync (mock/fixture) same period` -> **0 duplicates**; `Online Sync -> CSV upload same period` -> **0 new committed rows**; `family_worker` executing full `ProcessBankValidationJob` updating `last_validated_at` / `last_validation_report_id` under PG16 least privilege.
9. **Adversarial Tests:** Overlapping exports with differing `Сообщение` comments or MSK-vs-UTC boundary timestamps; `cancelled` operation imported via `IngestBatch` without prior pending hold; malformed/oversized 10 MiB+1 CSV upload; unauthorized `PATCH /imports/{id}/rows/{row_id}` (`viewer`/`partner`/cross-family).
10. **Acceptance Criteria:** 0 double-counted entries in both directions (CSV<->Sync); `Validator` succeeds under `family_worker` role in PG16; OpenAPI covers 100% of statement routes; all `internal/statement`, `internal/transaction`, `internal/api` tests pass with `-race`.
11. **Independent Audit Criteria:** Verify PG16 `family_worker` column privileges (`information_schema.column_privileges`), verify cross-source fixture replay produces identical `bank_transactions` and `accounting_entries` counts and sums, confirm zero regressions in Stage 4.x/6B/3 invariants.
12. **Out of Scope:** Live `tbank.ru` HTTP calls, Playwright bridge, interactive T-Bank authentication/MFA, XLSX parsers.

---

### Stage 7.2 — Passive Protocol Discovery Gate via Playwright (Closing Stage `0B.1`)
1. **Objective:** Safely extend `tbank-capture` to capture verified non-secret request contracts (query parameter names/formats, pagination, date filtering, required client headers, pending-hold & error shapes) from user-authorized browser sessions without capturing secrets.
2. **Scope:** Harden `tbank-capture` filtering/sanitization/stop-order bugs; implement strictly redacted `page.on('request')` metadata observation; fix pagination & classifier heuristics; execute live user-assisted discovery sessions; capture redacted fixtures covering pagination, date ranges, `pending`/`WAITING` holds, `creditLimit`/`cards[]`, `account_details_ib`, `statements`, and session-expiry (`401`/`403`/`resultCode`).
3. **Existing Dependencies:** Stage 7.1 shared contract clarity; user manually authenticates in persistent Chromium browser (`tbank-capture`).
4. **Packages & Components Likely to Change:** `tbank-capture/internal/capture/{response_handler.go,response_filter.go,request_observer.go}`, `tbank-capture/internal/discovery/{models.go,schema.go,classifier.go,collector.go,report.go}`, `tbank-capture/cmd/tbank-capture/main.go`, `tbank-capture/internal/telegram/bot_test.go`, `family-finance/docs/discovery_tbank.md`, `family-finance/docs/tbank-personal-connector-spec.md`.
5. **Required Implementation Work:**
   - Implement passive `OnRequest` observer capturing **only**: HTTP method, normalized URL path, sorted query **parameter key names + value type classification** (e.g. `epoch_ms`, `iso_date`, `uuid`, `int`, `cursor_len_N`, **never raw query values**), and an explicit allowlist of non-secret request header **names** (e.g. `accept`, `content-type`, `x-app-version`, `x-requested-with` — **strictly excluding `cookie`, `authorization`, `x-csrf-token`, tokens, fingerprints**).
   - Fix `tbank-capture` gaps found in audit: fix `CheckEligiblePath` (`case "token":` prefix & post-check ordering vs `RecordObservation`), honor `MAX_JSON_DEPTH`, sanitize raw body-read/warning errors, fix `StopSession` shutdown order, fix `hasPaginationSignal` false positives on `"total"`/`"count"`, and refine `Classifier` rules (`/clientOffers`, `/getResponse`, `/simba.json`).
   - Add `telegram/bot_test.go` middleware & handler tests and smoke CLI checks.
   - Conduct user-authenticated passive browser walkthrough covering: account list, account details, card details, operations scroll/pagination/date-filter, pending hold (`WAITING`), statement list, and natural idle session expiration (`401`/`403`/`session_status`).
   - Document verified contracts cleanly in `docs/discovery_tbank.md` and `docs/tbank-personal-connector-spec.md` with sanitized fixtures (`testdata/*.json` aligned to real JSON types, e.g., numeric `amount.value`, `cards[]`).
6. **Security Requirements:**
   - **Never** log or store passwords, OTPs, cookies, `Authorization`, `X-CSRF-Token`, session IDs, or full raw financial JSON payloads.
   - **Never** automate CAPTCHA, MFA/OTP, or anti-bot bypasses; **never** send synthetic active probes from `tbank-capture`.
7. **Unit Tests:** `request_observer_test.go` proving sensitive headers & query parameter values never enter discovery structs/logs/reports; `response_filter_test.go` for `/token/refresh`, depth `32`, `RecordObservation` ordering; `collector_test.go` for pagination signal accuracy; `telegram/bot_test.go` RBAC & command tests.
8. **Integration Tests:** Simulated multi-page/date-filtered `httptest` browser capture verifying redacted report schema + query-key capture + bounded queue backpressure & zero secret leakage.
9. **Adversarial Tests:** Inject fake `Cookie`, `Authorization`, `psid`, `wses`, `token=secret` in query params/headers/URLs/errors and assert `0` bytes survive sanitization into logs, JSON reports, or Markdown reports.
10. **Acceptance Criteria:** Pagination, date filters, pending hold payload, `cards[]` & `account_details_ib` query param, required client headers, and session-timeout schema are all elevated from `UNKNOWN`/`HYPOTHESIS` to **`VERIFIED`** in `docs/discovery_tbank.md` without committing any secrets.
11. **Independent Audit Criteria:** Inspect gitignored/sanitized generated report schemas + diffs confirming zero secret leakage, fixed filter ordering, and reproducible verified endpoint matrix.
12. **Out of Scope:** Sending Playwright data to `family-finance` (Stage 7.3), implementing standalone Go login/sync (Stage 7.4).

---

### Stage 7.3 — Playwright Operational Sync Bridge (Intermediate Stage B Integration)
1. **Objective:** Make Playwright-backed synchronization operational as an intermediate workflow using a user-authenticated browser session, feeding captured financial data directly through the shared `family-finance` canonical ingestion pipeline.
2. **Scope:** Design and build a tenant-authenticated, replay-safe bridge between user-operated `tbank-capture` (local sidecar running authenticated Chromium session triggered manually/explicitly by user) and `family-finance` (`POST /api/v1/connections/{id}/sync` or paired sidecar ingestion path), wiring `bank_connections` (`pairing_secret_hash` / `api_key_hash` from `000001`), `Validator`, and `IngestBatch` while enforcing `SyncGate` and manual-auth boundaries.
3. **Existing Dependencies:** Stages 7.1 & 7.2; existing schema tables `bank_connections` (`000001`, `000011`, `000012`), `bank_validation_reports`, `bank_initial_import_approvals`, `SyncGate`, `crypto.ParseMasterKey`.
4. **Packages & Components Likely to Change:** `tbank-capture/cmd/tbank-capture/` + new `tbank-capture/internal/syncbridge/` (or explicit export/push mode), `family-finance/internal/transaction/{handler.go,service.go,validator.go,ui.html}`, `family-finance/docs/openapi/v1.yaml`, optional `migrations/000031_*` (if paired bridge tokens/job states need schema extensions).
5. **Required Implementation Work:**
   - Decide & implement secure local sidecar pairing contract (`POST /api/v1/connections/pair` or mutual authenticated local bridge): user manually authenticates in local Chromium (`tbank-capture`), reviews/initiates read-only sync batch, which pushes **structured/redacted canonical T-Bank JSON** (or validated API responses, never raw browser cookies into `family-finance` unless scoped encrypted session is explicitly authorized) over scoped API key bound to `(family_id, bank_connection_id, authorized_by_user_id)` through the exact `Validator` -> `approve-initial-import` -> `IngestBatch` pipeline.
   - Ensure strict separation: Playwright only observes passive GET endpoints (`accounts_light_ib`, `account_details_ib`, `operations`) or executes explicitly user-triggered same-origin read-only fetches inside the authenticated page context—zero automated credential typing, CAPTCHA solving, or MFA bypassing.
   - Wire `ui.html` and OpenAPI for Playwright/bridge connection status, validation report viewing, and initial-import approval.
6. **Security Requirements:** Scoped pairing token hashed (`SHA-256`) at rest (`000001` `pairing_secret_hash`/`api_key_hash`), constant-time validation, per-partner personal connection authorization (`CanMutatePersonalResource` so Partner A cannot hijack Partner B's bridge connection), strict `DecodeStrictJSON` + payload size caps, strip `Cookie`/`Authorization` headers before storing `raw_bank_payloads`, `FORCE RLS` enforced.
7. **Unit Tests:** Pairing secret TTL/hash verification, RBAC partner isolation on pair/sync push, sidecar payload schema validation, `SyncGate` initial approval enforcement.
8. **Integration Tests:** End-to-end local mock bridge -> `family-finance` `POST /connections/pair` -> `ValidateConnection` (`family_worker`) -> `approve-initial-import` -> `IngestBatch` -> verify `accounts`, `cards`, `bank_transactions`, `accounting_entries`, `raw_bank_payloads` (zero cookie strings), followed by CSV overlap -> **0 duplicates**.
9. **Adversarial Tests:** Stolen/replayed expired pairing token; Partner A pushing into Partner B's connection (`403`); forged `account` currency/balance tampering; injecting `Cookie`/`psid`/`sessionid` in pushed headers (`stripped` or rejected).
10. **Acceptance Criteria:** User can manually sign into T-Bank in `tbank-capture`, trigger validation + initial import approval + incremental sync into `family-finance`, re-sync without duplicates, and run `transfermatch` + analytics accurately.
11. **Independent Audit Criteria:** Verify no passwords/OTPs/browser cookies leak into DB/logs/OpenAPI, verify zero automated auth/CAPTCHA bypass, verify cross-source CSV + Playwright parity on real-shape fixture payloads.
12. **Out of Scope:** Autonomous headless Go session renewal without Chromium (Stage 7.4); dropping Playwright operational support (Stage 7.6).

---

### Stage 7.4 — Standalone Go T-Bank Personal Client (`Stage 5C` / `Stage C`)
1. **Objective:** Complete `internal/connector/tbank/personal` and supporting `internal/transaction` / `cmd/api` / `cmd/worker` runtime wiring so T-Bank synchronization runs natively in Go using verified endpoints, pagination, incremental cursors, encrypted session/cookie persistence, and safe interactive auth orchestration.
2. **Scope:** Fix all Stage C structural gaps identified in Section E: `models.go`/`mapper.go` (`cards[]`, `value` PAN masks, `creditLimit`, `debtAmount`, numeric/string JSON parity, `FetchAccountDetails` `ResultCode`), pagination + date-window incremental `FetchTransactions`, proxy-aware `utls` transport + verified request headers/CSRF, runtime `DBSessionStore` cookie rotation persistence, per-connection rate limiting/`Retry-After`/error mapping, live auth/challenge wiring (`DBAuthAttemptStore` + Telegram challenge consumer + API auth endpoints or session handoff mechanism), and dedicated worker CLI/runtime separation decision (`cmd/worker` vs `cmd/api`).
3. **Existing Dependencies:** Stage 7.2 verified protocol contracts (mandatory gate before hardcoding query params/headers/auth endpoints); Stages 7.1 & 7.3; `migrations/000010`, `000011`, `000012`, `000030`.
4. **Packages & Components Likely to Change:** `internal/connector/connector.go`, `internal/connector/tbank/connector.go`, `internal/connector/tbank/personal/*`, `internal/transaction/{handler.go,service.go,validator.go,ui.html}`, `internal/telegram/challenge.go`, `cmd/api/main.go` (and optional `cmd/worker/main.go`), `docs/openapi/v1.yaml`, optional `migrations/000032_*`.
5. **Required Implementation Work:**
   - Fix `models.go` & `mapper.go`: parse `cards[]` array (`value`, `paymentSystem`, `status`, `primary`, `cardDesign`), set `MaskedPAN` from normalized `card.value`, map `creditLimit`/`debtAmount`/`availableBalance`, call & validate `FetchAccountDetails` with `ResultCode` checks.
   - Implement verified `FetchTransactions` pagination loop & bounded date-window / `sync_cursor` incremental synchronization (with configurable overlap lookback e.g. `48h–72h` for `pending -> posted` settlements, paired with Stage 7.1 dedup/settlement guarantees).
   - Fix `transport.go`/`tls.go`: support HTTP/HTTPS/SOCKS proxy tunneling compatible with `utls` `DialTLSContext`; configure verified non-secret headers & CSRF rotation; wire `DBSessionStore.SaveSession` (via explicit session-update hook or `SessionStore` injected into `PersonalConnector`/`Service.SyncConnection`) with `session_version` / CAS concurrency so rotated cookies persist atomically in PostgreSQL!
   - Implement verified error classification (`401/403` & bank JSON codes -> `ErrAuthExpired` marking connection `requires_reauthentication` and alerting user, `429` honoring `Retry-After`, jittered per-connection rate limit).
   - Implement supported user-consented authentication/renewal workflow (per Stage 7.2 verified auth contracts — or explicit local-bridge session seeding without raw cookie paste in unauthenticated REST bodies), wiring `DBAuthAttemptStore` + `tgRouter` into real webhook/polling handlers instead of dead code in `cmd/api/main.go:130-138`.
   - Update `HandleListProviders` status cleanly once authentication & validation are operational.
6. **Security Requirements:** Zero plaintext credential logging; strict TLS `MinVersion: TLS12` and `InsecureSkipVerify: false`; redirect origin allowlist + sensitive header strip; per-family/per-user encryption isolation; CAS protection against concurrent auth vs sync clobbering `encrypted_credentials`.
7. **Unit Tests:** `tls_test.go` and `transport_test.go` (redirect limits, HTTPS downgrade block, cross-origin `Cookie`/`X-CSRF-Token` strip, HTTP CONNECT proxy + TLS handshake test); `client_test.go` pagination loop, `FetchAccountDetails` `ResultCode`, `429 Retry-After`, `401/403` invalidation; `mapper_test.go` for `cards[]` (`*1234`), `creditLimit`, JSON numeric `amount.value`.
8. **Integration Tests (PG16):** Full `AuthAttempt -> Active Session -> ValidateConnection (family_worker) -> Approve -> Incremental Sync (page 1 + page 2 + cookie rotation persisted via DBSessionStore) -> Second Sync overlapping lookback window -> Expired 401 transition to requires_reauthentication` verified against `httptest` TLS server emulating Stage 7.2 verified T-Bank contracts.
9. **Adversarial Tests:** Concurrent cookie rotation vs re-auth CAS conflict (`ErrSessionVersionConflict`), malicious `302` redirect to `evil.example` (blocked before leaking cookies), response >10 MiB (`body limit`), TLS downgrade / self-signed MITM cert rejection, partner A attempting to trigger auth/sync on partner B's connection (`403`).
10. **Acceptance Criteria:** Zero Chromium process needed during steady-state `FetchAccounts`/`FetchCards`/`FetchBalances`/`FetchTransactions`/incremental sync; rotated cookies persist across `worker`/process restarts; all unit, PG16 integration, and `-race` tests pass.
11. **Independent Audit Criteria:** Confirm every hardcoded header/query param/endpoint matches Stage 7.2 empirical captures; verify TLS/proxy security; verify cookie persistence across restart without secret leakage.
12. **Out of Scope:** Alfa-Bank / Sberbank connectors; automated CAPTCHA solving or anti-bot circumvention.

---

### Stage 7.5 — Cross-Source Parity & Shadow Validation
1. **Objective:** Prove quantitatively that Standalone Go Client sync (`Stage 7.4`), Playwright Capture sync (`Stage 7.3`), and CSV Import (`Stage 7.1`) produce identical ledger state, balances, transfer matches, and analytics totals for the same family accounts and date ranges.
2. **Scope:** Shadow comparison harness & automated parity tests comparing outputs from all 3 ingestion modes on identical T-Bank datasets (and user-controlled live dry-runs).
3. **Existing Dependencies:** Stages 7.1, 7.3, and 7.4; `internal/analytics`, `internal/transfermatch`.
4. **Packages & Components Likely to Change:** Test suites / parity harness packages (`internal/transaction/`, `internal/statement/`, `cmd/api/` parity tests, read-only shadow comparison tooling if needed).
5. **Required Implementation Work:**
   - Build automated 3-way parity suite feeding identical account history via (a) CSV, (b) Playwright-captured payload batch, and (c) Go PersonalClient mock/live-recorded fixtures, plus mixed ordering permutations (`CSV -> Go`, `Go -> CSV`, `Playwright -> Go`).
   - Verify exact equality across: `accounts` (`current_balance_minor`, `available_balance_minor`, `credit_limit_minor`, `debt_balance_minor`), `cards`, `bank_transactions` counts & sums, `pending -> posted` settlements, `pending -> cancelled` exclusions, `accounting_entries` classifications, `transfermatch` internal transfer pairings, and Stage 4.2 `/analytics/summary` & `/analytics/cashflow`.
   - Reconcile any edge-case description/timestamp/MCC formatting differences discovered during shadow runs.
6. **Security Requirements:** Shadow comparison uses tenant-isolated test/user contexts (`FORCE RLS`) and stores zero unredacted sensitive credentials.
7. **Unit Tests:** Cross-adapter canonical equivalence unit vectors (`tbank_operations_valid.csv` vs equivalent captured JSON operations).
8. **Integration Tests (PG16):** Permuted multi-source ingestion integration tests verifying zero duplicate `bank_transactions`, exact integer balance & analytics totals.
9. **Adversarial Tests:** Intentional 1–3 day `transaction_time` vs `posted_time` drift, dual currency (`RUB` account / `EUR` purchase), partial refunds, and overlapping CSV re-import after incremental Go sync.
10. **Acceptance Criteria:** 100% parity (0 count/amount/balance discrepancy, 0 duplicate rows, 0 double-counted internal transfers) across all 3 paths and mixed permutations.
11. **Independent Audit Criteria:** Independent re-execution of 3-way parity tests and analytics/ledger invariants under `-race` on PG16.
12. **Out of Scope:** Removing Playwright support (Stage 7.6).

---

### Stage 7.6 — Production Cutover Off Permanent Browser Dependency
1. **Objective:** Promote the Standalone Go T-Bank Personal Client to primary production sync mode, eliminate any requirement for a permanently running Chromium process, add operational observability/alerting/recovery, and execute final security & release-gate acceptance.
2. **Scope:** Production scheduling, configurable sync intervals & rate-limit backoff budgets, session-expiry notification hooks (e.g. Telegram/API status `requires_reauthentication`), graceful worker restart/recovery verification, documentation & runbooks, retaining Playwright optionally only for one-time initial login / manual recovery / future protocol regression checks, and keeping CSV import permanently enabled as offline fallback.
3. **Existing Dependencies:** Stage 7.5 parity sign-off.
4. **Packages & Components Likely to Change:** `cmd/api/main.go` (and/or dedicated `cmd/worker` runtime entry), `internal/queue/`, `internal/transaction/`, `internal/telegram/`, deployment/ops docs & `docs/openapi/v1.yaml`.
5. **Required Implementation Work:**
   - Add automated periodic sync scheduling (or configurable worker cron/poller obeying per-connection `sync_interval`, jitter, and bank rate-limit budgets without thundering herd).
   - Ensure session invalidation (`requires_reauthentication`) cleanly pauses scheduled sync without busy-looping retries and notifies the owning family member safely.
   - Verify process restart recovery (inflight `worker_jobs` lease expiry & fencing token takeover, `DBSessionStore` encrypted session resume without Chromium).
   - Update operational documentation marking Chromium as optional/recovery-only and CSV as permanent supported fallback.
6. **Security Requirements:** Fail-closed startup checks (`BANK_ENCRYPTION_KEY` mandatory when `ENABLE_TBANK=true`, `fixture`/`mock` blocked in `production`), strict separation of `family_app` and `family_worker`, zero secret exposure in metrics/logs/Telegram alerts.
7. **Unit Tests:** Periodic scheduler jitter/rate-limit bounds, `requires_reauthentication` pause behavior, production startup env guard tests.
8. **Integration Tests (PG16):** Full lifecycle soak / crash-restart test (`active` sync -> simulated SIGKILL mid-lease -> restart -> fencing takeover -> clean completion -> session expiry pause -> CSV fallback during expired session -> re-auth resume).
9. **Adversarial Tests:** Connection storm (`429` throttling) across multiple families verifying tenant isolation, bounded backoff, and non-blocking recovery.
10. **Acceptance Criteria:** Production binary runs continuous T-Bank account/card/transaction synchronization with **zero Chromium/Playwright runtime processes**, passes all tests & adversarial audits, and satisfies Section J Definition of Done.
11. **Independent Audit Criteria:** Full Stage 7 final independent adversarial audit covering live/recorded traffic parity, PG16 least privilege, crash safety, session lifecycle, and zero P0/P1/P2 findings.
12. **Out of Scope:** Alfa-Bank and Sberbank integrations (remain deferred to future Stages after T-Bank stabilization).

---

## J. Final Definition of Done (Production-Ready Autonomous T-Bank Integration)

T-Bank integration is ready for production only when **all** conditions below are empirically verified:

1. **Supported User Authentication:** User can connect T-Bank through a documented, user-consented authentication workflow (Stage 7.4; or authenticated recovery without bypassing CAPTCHA/MFA or accepting raw pasted session cookies on insecure endpoints).
2. **Account & Card Discovery:** Checking, credit card (`credit_limit_minor`, `debt_balance_minor`), savings, and deposit accounts plus all nested cards (`cards[]`, accurate masked PAN `*1234`, payment system, status) are discovered accurately.
3. **Automatic & Incremental Sync:** Transactions synchronize automatically on schedule via `queue.Worker` + standalone Go client using verified pagination and incremental window/cursor state (`sync_cursor`).
4. **Cross-Source & Repeat Deduplication:** Repeated syncs, overlapping lookback windows, and mixed CSV + Playwright + Go client imports on the same account/period create **zero duplicates**.
5. **Internal Transfer Integrity:** `transfermatch` + unified `OperationType` (`transfer_in`/`transfer_out`) rules ensure internal transfers between family accounts are never double-counted in expense/income totals.
6. **Reliable Balances & Reconciliation:** `accounts` current/available/debt balances and `accounts` monotonic timestamp rules reconcile deterministically against transactions and CSV fallback imports.
7. **Safe Session Expiration & Renewal:** HTTP `401`/`403` or bank `resultCode` session expiry transitions the connection safely to `requires_reauthentication`, halts retry loops, notifies the owning member, and persists rotated cookies via `DBSessionStore` with CAS protection.
8. **Crash & Restart Recovery:** Application restarts resume encrypted sessions from PostgreSQL and recover expired `worker_jobs` leases cleanly using `fencing_token` checks without partial mutations or duplicates.
9. **Tenant Isolation & Secret Hygiene:** PostgreSQL 16 `FORCE RLS`, per-member personal resource authorization (`CanMutatePersonalResource`), AES-256-GCM credential encryption, sanitized `raw_bank_payloads`, and redacted logs prevent cross-family leakage or secret exposure.
10. **Zero Permanent Browser Dependency:** Steady-state synchronization executes natively in Go (`family-finance`) with no continuously running Chromium/Playwright process.
11. **CSV Permanently Operational:** `tbank_csv_v1` import, staging, preview, review overrides, promotion, and OpenAPI docs remain 100% functional as offline fallback.
12. **Full Verification Gate:** All unit, PG16 integration, 3-way parity, `-race`, and independent security audits pass with zero unresolved P0/P1/P2 findings.
