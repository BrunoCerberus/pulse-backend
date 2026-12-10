# Docs Crosscheck Audit (2026-12-09)

Goal: ensure every doc reflects the actual current state of the codebase.
Recent changes to verify against docs: #140 (slug/published indexes), #139 (api-articles memory cache + k6 load test), #137 (Supabase CLI 3.4.0), #136 (gosec/actionlint/zizmor bumps), #134 (api-source-health security), #133 (Azure WireServer + feed validator caps), #132 (per-feed write caps, article write revoke), #129 (cron jitter), #128 (Go 1.26.11).

## Audit areas (subagent fan-out, report-only)

- [x] **A. Database & migrations**: `docs/database-schema.md`, `docs/setup.md` (migration history), `docs/data-retention.md` vs all 38 migrations (esp. 037/038), views, functions, RLS/grants matrix, index list
- [x] **B. API & Edge Functions**: `docs/api-reference.md`, `docs/ios-integration.md` vs `supabase/functions/*` + `_shared` (params, clamps, cache headers, response shapes, #139 memory cache, #134 source-health behavior)
- [x] **C. Dev/CI/CD/README**: `docs/development.md`, `docs/setup.md`, `docs/ci-cd.md`, `README.md` vs Makefile, scripts/, workflows/, go.mod, deno.json (commands, env vars, workflow list, pinned versions)
- [x] **D. Security docs**: `THREAT_MODEL.md`, `SECURITY.md`, `PATCHING.md` vs code controls (C-BATCHCAP, C-WRITEREVOKE, C-CALLERGATE, SSRF/redirect, sanitization, #133/#134 changes)
- [x] **E. Ops & privacy docs**: `docs/operations-runbook.md`, `docs/privacy.md`, `docs/ropa.md`, `docs/{gdpr,lgpd,ccpa}-conformance.md`, `docs/content-sources.md` vs watchdog.yml, api-source-health, cleanup code, source seed counts

## Main-thread checks

- [x] AGENTS.md/CLAUDE.md claims: source count (136), cache table, coverage floors, Deno pin, migration range, script list

## Consolidation

- [x] Aggregate subagent findings, dedupe, verify each discrepancy against code myself
- [x] Apply doc fixes (only where docs are wrong; flag ambiguous cases to user)
- [x] Review section in this file

## Review (2026-12-09)

Method: 5 report-only subagents audited docs vs code; the main thread verified
every finding against the actual code/migrations/workflows before editing.
All fixes are uncommitted working-tree edits on master.

### Docs fixed

- `docs/database-schema.md`: added `sources.max_content_length`; fixed
  `fetch_interval_hours` type/default; corrected 4 denormalized `articles`
  column types; replaced dead `CURRENT_USER` gate description with the
  migration-033 JWT-claims caller gate; documented
  `cleanup_old_articles(days_to_keep INT DEFAULT 30)` (articles only) and the
  `prune_old_image_urls` / `prune_old_content` functions.
- `THREAT_MODEL.md`: 7 discrepancies fixed (fitByteBudget drop semantics,
  192.0.0.0/24 in C-SSRF, maxURLLen cap at sinks, C-SEARCHCAP whitespace is
  Edge-layer, C-FUZZ seeds status, generic-error-body scope, api-sources slug)
  plus api-source-health 206-rejection/clock-skew and EffectiveContentCap
  per-source clamp.
- `CLAUDE.md` (AGENTS.md is a symlink): control-ID list expanded to all 25
  IDs, grouped by layer.
- `docs/api-reference.md`: 4096 query-string cap; ETag on 200/206; LRU
  1024/16M + empty-`[]`-not-cached + memory-hit 206 replay; 206/Content-Range
  passthrough; api-source-health validated payloads + high_failure/stale
  definitions; new "Upstream errors" section; CORS OPTIONS 204.
- `docs/data-retention.md`: corrected fetch_logs purge mechanism (REST DELETE
  on `started_at`); added `articles.content` (2d) and image-URL (3d) prune
  rows; rewrote cleanup as runCleanup's 4 steps; added the 30-day encrypted
  pre-deploy backup artifact row and qualified "no long-term archives".
- `docs/ios-integration.md`: removed non-existent `source_logo_url` /
  `source_website_url` from both SupabaseArticle copies; removed non-anon
  `feed_url` from SupabaseSource; new section documenting the migration-034
  `sources` column restriction.
- `docs/setup.md`: added `BACKUP_ENCRYPTION_KEY` to the production secrets
  table; rewrote the deploy description as five stages (encrypted backup ->
  migrations -> functions -> api-health wait -> contract suite); corrected the
  migrations-ci summary (internal path filter, dispatch force-runs both jobs).
- `docs/development.md`: `make cleanup` description now includes image/content
  pruning; LOG_LEVEL list adds FATAL; repo tree adds THREAT_MODEL.md,
  PATCHING.md, `.github/actions/`; fuzz wording ("the fuzz workflow and
  `make fuzz`"); deno.json drops "/tasks"; pr-checks job list updated;
  load-test.js added; noted there is no `deploy-source-health` target.
- `docs/ci-cd.md`: added `ready_for_review` triggers; added "+ manual" to
  test/security/migrations-ci/lint-meta/privacy-conformance/scorecard;
  check-endpoints.sh added as a contract trigger.
- `docs/privacy.md`: fetch_logs column list corrected (no `run_id`); retention
  section now includes the 30-day encrypted pre-deploy artifacts.
- `docs/ropa.md`, `docs/ccpa-conformance.md`: anon-key wording corrected
  (public key, no end-user authentication); ROPA retention row includes the
  backup artifacts.
- `docs/lgpd-conformance.md`, `docs/gdpr-conformance.md`: pii-allowlist
  description now mentions the two non-mailbox literals.
- `docs/operations-runbook.md`: monitoring list adds backfill.yml and
  keepalive.yml (renumbered 1-7); db_quota error now includes 404; key-rotation
  section mentions staging Environment secrets; metrics table adds the
  circuit/stale/high-failure row; Fetch Logs notes the full anon revoke
  (migration 027); new Load Testing section; **fixed a real bug in the
  runbook**: "Reduce retention" suggested `cleanup_old_articles(14)`, which
  increases retention (default is 7); now `cleanup_old_articles(3)`.
- `.github/lgpd-gdpr-rules.toml`: replaced two dead workflow paths with
  `privacy-conformance.yml`.

### Code comments fixed (docs-as-code)

- `supabase/functions/api-search/index.ts`: cache header "public" -> private.
- `supabase/functions/api-articles/index.ts`: ETag "only for 200 OK" -> 200/206.
- `.github/workflows/security.yml`: go.mod pin 1.25.x -> 1.26.x.
- `.github/workflows/fuzz.yml`: "cron table" -> "workflow table".
- `.github/workflows/watchdog.yml`: removed unverifiable fleet-size numbers
  (~133 / 16 dead sources; migration 023 is data-driven) without asserting a
  new count.

### Verification

- Grep sweep: no leftover stale claims (`run_id`, "PITR only", "three ordered
  steps", `cleanup_old_articles(14)`, 1.25.x, dead toml paths, anon-key
  wording) anywhere in docs/, .github/, THREAT_MODEL.md, CLAUDE.md, README.md.
- Conformance invariants preserved: `docs/data-retention.md` still contains
  "7 days" (structural-integrity check) and `config.go` still has
  `ArticleRetentionDays: 7,` (operational-controls check).
- `deno fmt --check` + `deno lint` pass on both edited .ts files.
- Zero em/en dashes in all added lines (global style rule).
- 22 files changed, +324/-221, all uncommitted on master.

### Flagged, not changed (ambiguous)

- Watchdog fleet-size numbers could not be verified from the repo (migration
  023 is data-driven); reworded rather than asserting a number.
- `docs/content-sources.md` had no findings from any subagent; left as-is.

### Addendum: CI failure during PR (same branch, 2 extra commits)

First CI run failed Trivy Filesystem Scan (twice, including a rerun). Root
cause: trivy-action drops `--severity` when building the SARIF
(aquasecurity/trivy-action#309), so the exit-code gate fired on two
freshly published, not-yet-scored NVD CVEs in `golang.org/x/net v0.63.0`
(CVE-2026-97044, CVE-2026-97047, UNKNOWN severity, fixed in v0.64.0).
Reproduced locally with trivy 0.70.0 (the CI version) without the severity
filter. Fixes:

1. `fix(ci)`: `limit-severities-for-sarif: "true"` in security.yml so the
   gate actually enforces CRITICAL/HIGH as documented.
2. `chore(deps)`: bump `golang.org/x/net` to v0.64.0 (fixes both CVEs;
   build/vet/full test suite pass locally).

All 27 checks green afterwards.