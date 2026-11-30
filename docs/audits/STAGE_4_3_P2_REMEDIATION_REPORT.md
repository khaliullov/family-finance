# Stage 4.3 — P2 Remediation Report (`ADV-001` through `ADV-005`)

**Remediation Date:** 2026-11-30  
**Target:** Stage 4.3 Independent Adversarial Audit P2 Findings (`FINDING-4.3-ADV-001` .. `005`)  
**Repository / Branch:** `master` (HEAD before remediation: `24e78aa61cd864611da080a1282225b4cae59af7`; Stage 4.3 commit: `3f2993d0ad18e33c186de22796274c7f0b93d57a`)  
**Database Engine & Migration State:** PostgreSQL `16.16` (`aarch64-unknown-linux-musl`), `schema_migrations` upgraded cleanly `28 -> 29` (`dirty = false`)  
**Audit Status:** Implementation & verification complete; **Stage 4.3 remains `CONDITIONAL PASS` pending independent adversarial re-audit**. (`P3` findings `ADV-006`–`ADV-008` were excluded from this P2 remediation scope.)

> [!NOTE]
> **Post-Commit Closure Cross-Reference (2026-11-30, `ADV-008`):**
> Following creation of this report, the Stage 4.3 P2 remediation was committed & pushed at `3395c26c43ff4dd12004b5e46267e729e0b7d319` (`master...origin/master`), independently re-audited with verdict **`PASS`** for `ADV-001`–`ADV-005`, and followed by Stage 4.4 P3 remediation (`ADV-006`–`ADV-008`) documented in [STAGE_4_4_P3_REMEDIATION_REPORT.md](file:///Volumes/work/work/go/family-finance/docs/audits/STAGE_4_4_P3_REMEDIATION_REPORT.md).

---

## 1. Protected Files Integrity Verification

All protected files and prior migrations (`000001`–`000028`) remain unmodified. Verified SHA-256 digests match the pre-remediation baseline identically:

| File | SHA-256 Digest | Status |
| :--- | :--- | :--- |
| [go.mod](file:///Volumes/work/work/go/family-finance/go.mod) | `c6d8414f1e7bbfa2be862e197b13e3406e4d2773e87747d6737c17b0858735d4` | Unchanged |
| [go.sum](file:///Volumes/work/work/go/family-finance/go.sum) | `e9d5ceee89218574aab0585333caccc22fffe7f476a2ba577d8be5190172141d` | Unchanged |
| [internal/transaction/dedup.go](file:///Volumes/work/work/go/family-finance/internal/transaction/dedup.go) | `c19f18ddee05ff0d30bd9efa7e5e582062ffdc09bbcb737b940045716185a9a9` | Unchanged |
| [internal/categorizer/engine.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/engine.go) | `58900393027eebc79908740f389b4982e849b1a720bb0201ac4df4d77d13a4c9` | Unchanged |
| [internal/categorizer/rules.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/rules.go) | `5585a7b719bb6845aa876b45332aac77d46a6c5195b33e49256627c6c2292a69` | Unchanged |
| [internal/categorizer/models.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/models.go) | `8f9df88270ce8e1fdbe82f2c6c3b6a1291eb0dea066a133f00f791699d5a9b54` | Unchanged |
| [internal/transfermatch/rules.go](file:///Volumes/work/work/go/family-finance/internal/transfermatch/rules.go) | `88b73398bdbb3bef393ba40ced48899c56e9fcc1b62ec66b1c9345eb3d9b2d1e` | Unchanged |
| [internal/transfermatch/credit_card.go](file:///Volumes/work/work/go/family-finance/internal/transfermatch/credit_card.go) | `f0bb6dc412f591b973bf42ef26d69d4c30af4eef6996382d52d0cc2f218367c6` | Unchanged |
| [internal/transfermatch/models.go](file:///Volumes/work/work/go/family-finance/internal/transfermatch/models.go) | `556fc02f6d1eb717fcc984b8f100f4cacac98191a6acabf1b50424d291a12707` | Unchanged |

---

## 2. Finding-by-Finding Remediation Summary

### 2.1 `FINDING-4.3-ADV-004` (Highest Priority) — Authorization Checks Before Idempotency Replay
- **Root Cause:** `IdempotencyStore.Execute` returned cached 2xx responses (or `409 IDEMPOTENCY_CONFLICT`) immediately upon matching an unexpired `(family_id, user_id, route_key, key_hash)` tuple without re-evaluating live role, membership, or resource ownership.
- **Remediation:**
  - Updated [IdempotencyStore.Execute](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go#L377-L517) to require a non-nil `authorizeReplay ReplayAuthorizer` callback. Inside the Level 0 advisory-locked transaction, `authorizeReplay(tx, storedStatus, cachedBody)` runs **before** checking `storedReqHash != requestHash` or returning cached responses, preventing both cached DTO disclosure and key-existence probing on revoked privileges.
  - Added live authorization helpers in [internal/api/mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go) (`resolveLivePrincipalTx` querying `public.family_members` inside the active `tx`, plus `AuthorizeCreateRuleReplayTx`, `AuthorizeCreateManualTransactionReplayTx`, `AuthorizeBankTxSplitsReplayTx`, `AuthorizeTransferMatchReplayTx`, `AuthorizeManualLinkTransferReplayTx`, and `AuthorizeCreateCategoryReplayTx`), verifying live membership, role (`owner`/`partner`/`viewer`), account ownership (`CanMutatePersonalResource`), payer attribution, and created/target resource state against both the request and cached response payload without introducing extra row locks.
  - Wired all 8 idempotent handlers in [internal/api/mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go) to pass resource-aware `ReplayAuthorizer` callbacks.

### 2.2 `FINDING-4.3-ADV-005` — Deterministic Restoration of Original Split Transaction State (`000029`)
- **Root Cause:** `RemoveTransactionSplitsTx` guessed restoration attributes from `existing[0]` (`ORDER BY id ASC`), overwriting original `classification`, `payer_user_id`, `beneficiary_type`, `entry_time`, `user_comment`, and categorization metadata non-deterministically.
- **Remediation:**
  - Added reversible migration [000029_stage4_3_p2_remediation.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000029_stage4_3_p2_remediation.up.sql) / [000029_stage4_3_p2_remediation.down.sql](file:///Volumes/work/work/go/family-finance/migrations/000029_stage4_3_p2_remediation.down.sql) creating `public.bank_transaction_split_baselines` (`family_admin` owner, `FORCE ROW LEVEL SECURITY`, `family_app` `SELECT`/`INSERT`/`DELETE` only with zero `UPDATE`, zero `family_worker`/`PUBLIC` privileges, `trg_immutability_split_baselines`, family-scoped composite FKs with `ON DELETE CASCADE` on `bank_transactions` and `ON DELETE SET NULL` on payer/category/rule).
  - Registered `bank_transaction_split_baselines` in `tenantTables`, `ValidatePoolSecurity`, `ValidateWorkerPoolSecurity`, and `getExpectedRLSPolicies` in [internal/database/pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go).
  - Updated [ReplaceTransactionSplitsTx](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go) to persist exact pre-split attributes on first unsplit-to-split transition (`ON CONFLICT (bank_transaction_id) DO NOTHING`), preserving immutability across repeated split replacements.
  - Updated [RemoveTransactionSplitsTx](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go) (obeying Level 1 -> Level 2 -> Level 4 lock ordering, using plain `SELECT` on baseline under `account FOR UPDATE` so `family_app` needs zero `UPDATE` privilege) to deterministically restore `classification`, `payer_user_id`, `beneficiary_type`, `entry_time`, `user_comment`, and original categorization (applying Tier 5 conservative fallback `'fallback'` / `category_id = NULL` only when the original category was subsequently archived or deleted, and clearing deleted rule references), then deleting the consumed baseline atomically in the same transaction. Legacy splits lacking a baseline return `409 Conflict` with `code = "SPLIT_BASELINE_MISSING"` without mutating entries or audit logs.

### 2.3 `FINDING-4.3-ADV-001` — Bounded Worker Cleanup for Expired Idempotency Keys (`000029`, Option A)
- **Root Cause:** Expired keys in `public.idempotency_keys` were only evicted lazily on same-key reuse, causing monotonic growth in production.
- **Remediation:**
  - Migration [000029_stage4_3_p2_remediation.up.sql](file:///Volumes/work/work/go/family-finance/migrations/000029_stage4_3_p2_remediation.up.sql) defines `queue_sec.purge_expired_idempotency_keys(p_limit INT DEFAULT 100)` (`SECURITY DEFINER`, owned by `family_queue_definer`, `SET search_path = pg_catalog, public, pg_temp`, batch clamped to `1..1000`, `ORDER BY expires_at ASC LIMIT v_limit FOR UPDATE OF ik SKIP LOCKED`, `REVOKE ALL FROM PUBLIC`/`family_app`, `GRANT EXECUTE TO family_worker`) backed by narrow `family_queue_definer` grants (`SELECT, UPDATE (id), DELETE`) and expired-only RLS policies (`rls_idempotency_keys_cleanup_select`, `rls_idempotency_keys_cleanup_delete`, and `rls_idempotency_keys_cleanup_lock` with `USING (expires_at <= NOW()) WITH CHECK (FALSE)`).
  - `family_worker` retains zero direct table privileges on `public.idempotency_keys`. Startup validators ([internal/database/pool.go](file:///Volumes/work/work/go/family-finance/internal/database/pool.go)) verify function privileges (checking `pg_proc`/`pg_namespace` directly so `family_app` and `PUBLIC` cannot receive hidden `EXECUTE`), worker `EXECUTE`, zero worker table grants, and exact RLS policies.
  - Added `IdempotencyCleanupScheduler` in [internal/api/idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go#L569-L688) and wired it into [cmd/api/main.go](file:///Volumes/work/work/go/family-finance/cmd/api/main.go) (`Start(workerCtx)` / graceful `Stop()`).

### 2.4 `FINDING-4.3-ADV-002` — Categorization Rule Validation Bounds & `SQLSTATE 22001`
- **Root Cause:** Rule creation/updates lacked `1..10000` priority checks and non-regex `<= 255` `match_value` length checks; `MapDomainError` did not map PostgreSQL `SQLSTATE 22001` (`string_data_right_truncation`).
- **Remediation:**
  - Enforced `MinRulePriority = 1`, `MaxRulePriority = 10000`, and `MaxRuleMatchValueRunes = 255` in [internal/categorizer/service.go](file:///Volumes/work/work/go/family-finance/internal/categorizer/service.go) (`buildNewRule`, `buildUpdatedRule`) without touching protected `internal/categorizer/rules.go`.
  - Updated `createRuleHTTPRequest.Priority` to `*int` in [internal/api/mutation_handlers.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_handlers.go) (`HandleCreateRule`) and added matching `FieldError` 422 checks in `UpdateRule` ([internal/api/mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go)) so explicit `0`, negative, `> 10000`, empty, or `> 255`-rune inputs deterministically return `422 Unprocessable Entity` with zero DB/audit mutations.
  - Mapped PostgreSQL `SQLSTATE 22001` to `422 Unprocessable Entity` in [internal/api/errors.go](file:///Volumes/work/work/go/family-finance/internal/api/errors.go).

### 2.5 `FINDING-4.3-ADV-003` — OpenAPI Error-Code Enum Parity & `SYSTEM_CATEGORY_IMMUTABLE`
- **Root Cause:** `docs/openapi/v1.yaml` `ProblemDetails.properties.code.enum` omitted `DUPLICATE_KEY`, `METHOD_NOT_ALLOWED`, `NOT_IMPLEMENTED`, and Stage 4.3 error codes; `UpdateCategory`/`ArchiveCategory` returned generic `FORBIDDEN` instead of `SYSTEM_CATEGORY_IMMUTABLE`.
- **Remediation:**
  - Added `ForbiddenWithCode` and `AllProblemCodes()` in [internal/api/idempotency.go](file:///Volumes/work/work/go/family-finance/internal/api/idempotency.go); updated `UpdateCategory` and `ArchiveCategory` in [internal/api/mutation_service.go](file:///Volumes/work/work/go/family-finance/internal/api/mutation_service.go) to return `ForbiddenWithCode(CodeSystemCategoryImmutable, ...)`.
  - Synchronized all 30 codes in [docs/openapi/v1.yaml](file:///Volumes/work/work/go/family-finance/docs/openapi/v1.yaml) `ProblemDetails.properties.code.enum` and added documented `400`/`403` path responses.
  - Added automated contract drift enforcement in [TestOpenAPIV1ProblemCodesMatchCodebase](file:///Volumes/work/work/go/family-finance/internal/api/openapi_test.go).

---

## 3. Verification Results (Observed After Final Code Edits)

- `gofmt -l .`: empty output (exit 0)
- `go vet ./...`: passed (exit 0)
- `git diff --check`: clean (exit 0)
- `ruby -ryaml -e "YAML.safe_load(File.read('docs/openapi/v1.yaml'), permitted_classes: [], aliases: false); puts 'YAML OK'"`: `YAML OK`
- `schema_migrations` (`family_finance_migration_test` on PostgreSQL `16.16`): `29,false`
- `go test -race -count=1 -p 1 ./...`: all 20 packages passed (`cmd/api` 15.816s, `internal/database` 11.753s, `internal/api` 3.542s, `internal/categorizer` 2.385s, `internal/transfermatch` 2.479s, and all remaining 15 packages passed with zero skips and zero failures).
