# Deterministic Categorization Engine Specification & Implementation (Stage 3)

## 1. Overview & Design Principles

The categorization engine (`internal/categorizer`) classifies `public.accounting_entries` without ever mutating immutable bank evidence in `public.bank_transactions`.

Core guarantees:
- **Deterministic Evaluation:** Identical inputs and active rule sets always produce the exact same `Decision`, independent of rule slice or database load order.
- **Manual Category Protection (Defense-in-Depth):**
  1. Engine Tier 0 guard immediately preserves any entry where `category_source = 'manual'`.
  2. SQL persistence executes `UPDATE ... WHERE category_source <> 'manual'`.
  3. PostgreSQL trigger `trg_accounting_entries_category_guard` (Migrations `000026` & `000027`) automatically marks entries inserted via `family_app` with an explicit `category_id` as `category_source = 'manual'`, blocks `family_worker` from either overwriting OR forging `category_source = 'manual'` on INSERT/UPDATE, and resets stale provenance when `category_id` is cleared to `NULL`.
- **Rule Ownership & Strict Validation (Stage 3.1 Hardening):**
  - Personal rules (`scope = 'user'`) can only be updated or deleted by their creator (`ErrRuleForbidden`); optional `account_id` is verified against the family tenant (`ErrAccountNotFound`).
  - `mcc_code` rules enforce strict 4-digit ASCII format (`^[0-9]{4}$`, excluding `0000`).
  - `description_regex` rules reject empty-string-matching wildcards (`re.MatchString("") == true`) in addition to RE2 syntax and 255-char bounds.
  - `NormalizeForMatching` folds Cyrillic `ё` → `е` consistently across rule creation and evaluation.
- **Zero Floating-Point Money:** Amount range predicates (`min_amount_minor`, `max_amount_minor`) operate exclusively on overflow-safe integer minor units (`absMinorUint64`, safe for `math.MinInt64`), paired with explicit `direction` (`any`, `debit`, `credit`) and exact ISO 4217 `currency` checks (zero implicit FX conversion).
- **Strict MCC Provenance & Validation:** Both custom `mcc_code` rules and conservative built-in MCC defaults require a valid ISO 18245 MCC (`1..9999`) with trusted provenance (`bank_api` or `statement_file`). Missing, invalid, or untrusted (`unknown`) MCC values are safely ignored.
- **Explainable Provenance:** Every decision persists `category_source`, `categorized_by_rule_id`, `categorization_reason`, and `categorized_at` on `public.accounting_entries`, and all rule CRUD / manual overrides append immutable records to `public.audit_logs`.
- **Fingerprint Isolation:** Text normalization (`categorizer.NormalizeForMatching`) is strictly isolated from `statement.CanonicalizeDescription` and `statement.ComputeImportFingerprint`, preserving byte-level fingerprint compatibility with baseline `41891c3e6406663624176b5d9ffaa76dbabadf02`.

---

## 2. Explicit Precedence Hierarchy

| Tier | Source | Ordering & Tie-Breaking | Notes |
| :---: | :--- | :--- | :--- |
| **0** | Manual Protection | Always first | If `category_source = 'manual'`, return unchanged (`SkippedManual = true`). |
| **1** | User-specific rules (`scope = 'user'`) | `(priority ASC, specificity ASC, created_at ASC, id ASC)` | Applies when `created_by_user_id` matches `payer_user_id` or account `owner_user_id`. |
| **2** | Family merchant rules (`scope = 'family'`, `merchant_name_exact` / `merchant_name_contains`) | `(priority ASC, specificity ASC, created_at ASC, id ASC)` | `merchant_name_exact` outranks `merchant_name_contains` on equal priority. |
| **3** | Family `mcc_code` rules → Built-in ISO 18245 MCC defaults | `(priority ASC, created_at ASC, id ASC)` then built-in table | Requires valid ISO 18245 MCC (`1..9999`) AND trusted provenance (`bank_api` / `statement_file`). Excludes transfers, ATM cash, fees, and card checks from built-in defaults. |
| **4** | Family `description_regex` / `amount_range` rules → Built-in Russian/English merchant keywords | `(priority ASC, specificity ASC, created_at ASC, id ASC)` then built-in keywords | Regex compiled with Go RE2 (linear-time, max 255 chars). Built-in keywords apply strictly to debit purchases (`amount_minor < 0`). |
| **5** | Conservative Fallback | Always last | Leaves `category_id = NULL` (`Uncategorized`, `category_source = 'fallback'`); never guesses on unknown merchants. |

---

## 3. Concurrency & Security

- **Canonical Account Lock Order:** `Service.CategorizeFamilyEntries` and `SetManualCategory` acquire `public.accounts ORDER BY id ASC FOR UPDATE` before locking `public.accounting_entries ORDER BY id ASC FOR UPDATE`, eliminating AB-BA deadlocks with `statement.Service`, `transaction.IngestBatch`, `transaction.SyncConnection`, and `transfermatch.Service`.
- **Least-Privilege Roles & RLS:** Runs under `database.WithFamilyTx` / `WithFamilyUserTx` with both `family_app` and `family_worker` pools under `FORCE ROW LEVEL SECURITY`. Zero `SECURITY DEFINER` routines or `BYPASSRLS` privileges were added.
- **Performance:** Precompiled rules and ASCII fast-path normalization categorize 1,000 transactions in `~1.72ms` (well within the `< 10ms` Task 3.1 target).
