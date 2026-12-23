# Setup Guide

End-to-end setup for a fresh Pulse Backend deployment: Supabase project,
database migrations, API keys, GitHub Actions, and Edge Functions.

For the repository layout and local-dev workflow, see
[development.md](development.md). For the CI/CD and deploy pipeline details, see
[ci-cd.md](ci-cd.md).

## 1. Create Supabase Project

1. Go to [supabase.com](https://supabase.com) and create a free account
2. Create a new project (remember your database password)
3. Wait for the project to initialize (~2 minutes)

## 2. Run Database Migrations

In the Supabase Dashboard, go to **SQL Editor** and run the migrations in order.
(In CI/CD these are applied automatically by `supabase db push --remote` — see
[ci-cd.md](ci-cd.md).)

- `supabase/migrations/001_initial_schema.sql` - Core schema
- `supabase/migrations/002_add_media_support.sql` - Podcast/video support
- `supabase/migrations/003_add_podcast_video_sources.sql` - Curated sources
- `supabase/migrations/004_update_articles_with_source_view.sql` - Expose media fields in API
- `supabase/migrations/005_fix_security_issues.sql` - Harden RLS, view, and function security
- `supabase/migrations/006_add_composite_indexes.sql` - Composite indexes for query performance
- `supabase/migrations/007_add_language_support.sql` - Language column on sources & articles
- `supabase/migrations/008_add_pt_es_sources.sql` - Portuguese & Spanish RSS sources
- `supabase/migrations/009_add_more_pt_es_sources.sql` - More PT & ES sources
- `supabase/migrations/010_add_pt_es_podcasts_videos.sql` - PT & ES podcasts, videos, politics
- `supabase/migrations/011_revoke_cleanup_from_anon.sql` - Restrict cleanup function to service role only
- `supabase/migrations/012_add_content_to_search_vector.sql` - Include content in full-text search
- `supabase/migrations/013_drop_fetch_interval_minutes.sql` - Remove unused column
- `supabase/migrations/014_add_batch_image_update_rpc.sql` - Batch image update RPC
- `supabase/migrations/015_add_fetch_interval_hours.sql` - Adaptive fetch frequency
- `supabase/migrations/016_denormalize_articles.sql` - Denormalize source/category into articles
- `supabase/migrations/017_backfill_denormalized_articles.sql` - Backfill denormalized columns
- `supabase/migrations/018_add_backfill_tracking.sql` - Attempt counters + cooldown RPC for image/content backfills
- `supabase/migrations/019_add_source_fetch_state_columns.sql` - `etag`, `last_modified`, `consecutive_failures`, `circuit_open_until` on sources
- `supabase/migrations/020_add_source_health_infra.sql` - `batch_update_source_fetch_state` RPC + `source_health` view
- `supabase/migrations/021_batch_cleanup_old_articles.sql` - Batch `cleanup_old_articles` + per-function `statement_timeout` to avoid 57014 timeouts
- `supabase/migrations/022_add_db_size_rpc.sql` - `get_db_size_bytes` RPC for DB-size watchdog
- `supabase/migrations/023_inactivate_dead_sources.sql` - Data cleanup: flip `is_active=false` on long-dead/never-produced sources
- `supabase/migrations/024_strip_content_from_search_vector.sql` - Drop `content` from `search_vector` to shrink the GIN index
- `supabase/migrations/025_drop_unused_indexes.sql` - Drop indexes with `idx_scan=0` to cut write amplification
- `supabase/migrations/026_add_batch_content_update_rpc.sql` - `batch_update_article_content` RPC for batched content backfill
- `supabase/migrations/027_security_hardening.sql` - Multi-finding hardening: `search_articles` explicit projection + 200-char input cap + 3s statement_timeout; SECURITY DEFINER funcs rebuilt with `search_path = ''` and in-function role check; column-level GRANT on `articles` (anon loses `url_hash` + backfill state); `articles_with_source` recreated with explicit projection; `source_health` + `get_db_size_bytes` revoked from anon (Edge Function uses service role internally); defence-in-depth REVOKE on `fetch_logs`
- `supabase/migrations/028_search_articles_explicit_casts.sql` - Hotfix consolidation: replace `pg_catalog.least` with bare `LEAST` + add `::TEXT` casts on the VARCHAR(N) columns in `search_articles` RETURNS TABLE
- `supabase/migrations/029_compress_articles_content_lz4.sql` - Switch `articles.content` TOAST compression from `pglz` to `lz4` (Supabase PG build supports `--with-lz4`); affects new writes only — existing rows rewrite naturally over the 7-day cleanup cycle, no `VACUUM FULL` (free-tier has no maintenance window)
- `supabase/migrations/030_add_source_max_content_length.sql` - Optional per-source content length cap (`sources.max_content_length INT`, default NULL = use global). Worker clamps to `MIN(this, global maxContentLen)` at both the initial-parse site and the content backfill site — a misconfigured large value can't escape the global ceiling.
- `supabase/migrations/031_prune_old_image_urls_rpc.sql` - `prune_old_image_urls(days_to_keep)` SECURITY DEFINER RPC: batched (5000/loop) NULL of `image_url` + `thumbnail_url` on articles older than `IMAGE_PRUNE_DAYS` (default 3). `IS NOT NULL` guard skips already-pruned rows. Called as a non-fatal third step in `runCleanup`; `GetArticlesNeedingOGImage` gets a matching age filter so the backfill workflow won't re-fetch what was just nulled. Uses `request.jwt.claims->>'role'` caller gate (CURRENT_USER is dead inside SECURITY DEFINER; SESSION_USER is always `authenticator` for PostgREST).
- `supabase/migrations/032_prune_old_content_rpc.sql` - `prune_old_content(days_to_keep)` SECURITY DEFINER RPC: same shape as 031, nulls `articles.content` past `CONTENT_PRUNE_DAYS` (default 2). iOS detail view falls back to summary via `SupabaseModels.swift`'s `descriptionAndContent` mapper.
- `supabase/migrations/033_fix_security_definer_caller_gate.sql` - Replaces the dead `CURRENT_USER` caller check in all five SECURITY DEFINER write functions from migration 027 (`batch_update_article_images`, `batch_update_article_content`, `bump_backfill_attempts`, `batch_update_source_fetch_state`, `cleanup_old_articles`) with the working JWT-claim pattern from migrations 031/032. `CURRENT_USER` resolves to the definer (postgres) inside SECURITY DEFINER, so the check was always passing regardless of caller. Defence-in-depth against a future GRANT regression; GRANT was and remains the actual security boundary.
- `supabase/migrations/034_restrict_sources_columns.sql` - Closes a gap migration 027 left open: the `sources` BASE TABLE still had Supabase's default full-column anon SELECT, so anon could read operational/circuit-breaker columns (`feed_url`, `etag`, `consecutive_failures`, `circuit_open_until`, etc.) directly via PostgREST even though `source_health` and the `api-sources` Edge Function already restricted them. REVOKEs table-level SELECT from anon/authenticated and re-GRANTs only the public column set (`id, name, slug, website_url, logo_url, category_id, language, is_active`); `service_role` keeps full access.
- `supabase/migrations/035_restrict_sources_categories_writes.sql` - Defence-in-depth write REVOKE on `sources` + `categories`: writes were already blocked by RLS (no permissive write policy since migration 005), but unlike `articles`/`fetch_logs` these two tables lacked the belt-and-suspenders table-level write REVOKE. REVOKEs `INSERT/UPDATE/DELETE` from `PUBLIC, anon, authenticated` so an RLS-disable regression can't hand anon write access; `service_role` grant is re-asserted explicitly. Asserted by `security_invariants.sql` INVARIANT 9.
- `supabase/migrations/036_search_articles_language_offset.sql` - `search_articles` gains `search_language` (ISO 639-1; NULL = all languages, so existing two-argument callers keep today's behaviour) + `result_offset`, replacing the two-argument signature outright (PostgREST resolves RPCs by argument name — an overload would be an ambiguity waiting to 300): search now honours the app's user-selected language, and iOS "load more" gets real pagination instead of re-fetching page 1. Same hardening as 027: `search_path = ''`, 3s `statement_timeout`, EXECUTE to anon/authenticated/service_role only.
- `supabase/migrations/037_restrict_articles_writes.sql` - Gives `articles` the table-level write REVOKE that 035 gave `sources`/`categories`: 027's column-level grants on `articles` were SELECT-only, so anon/authenticated still held Supabase's default `INSERT/UPDATE/DELETE/TRUNCATE` and RLS was the only write barrier on the table whose URLs every iOS client opens. Also revokes `TRUNCATE` (which RLS never applies to) on `sources`/`categories`. `service_role` write grant re-asserted. Asserted by `security_invariants.sql` INVARIANT 9.
- `supabase/migrations/038_add_slug_published_indexes.sql` - Adds `(category_slug, published_at DESC)` and `(source_slug, published_at DESC)` indexes on `articles`. The API filters on these denormalized slug columns (016), never on `category_id`/`source_id`, so 006's composites went unused (025 dropped the category one) and category pages fell back to scanning by date. A 1000-user load test pushed those past anon's 3s `statement_timeout` (SQLSTATE 57014 → HTTP 500).
- `supabase/migrations/039_cap_search_offset.sql` - Caps `search_articles`'s `result_offset` at `[0, 10000]` in SQL (issue #145, L1). The lower bound was clamped (036) but the upper was open, so a deep offset was forwarded verbatim; offsets past the cap return an empty page (end of results) instead of replaying page 10000-10019. `api-search` answers past-cap offsets with the same empty page and masks non-2xx RPC bodies with the generic error like every other endpoint (L5). Asserted by `security_invariants.sql` INVARIANT 17.
- `supabase/migrations/040_stamp_backfill_cooldown.sql` - Adds `stamp_backfill_cooldown(url_hashes TEXT[], kind TEXT)`: stamps `*_last_attempt_at` (the retry cooldown the candidate query filters on) WITHOUT incrementing the attempt counter. Transient backfill failures (5xx/429/timeout/stall) are retried without charging an attempt, so a publisher that always fails would otherwise never advance its cooldown and could fill every LIMIT-bounded candidate batch. The RPC mirrors `bump_backfill_attempts`'s caller gate (033), service_role-only GRANT boundary, and 10k batch cap (C-BATCHCAP). Asserted by `security_invariants.sql` INVARIANT 3/4/16.
- `supabase/migrations/041_reset_inactive_source_state.sql` - Resets `consecutive_failures`/`circuit_open_until` and clears `etag`/`last_modified` on inactive sources. Migration 023 deactivated dead sources but left their fetch state frozen, so those rows still counted toward `api-source-health`'s `high_failure_count`/`circuit_open_count`. Clearing validators ensures a reactivated source starts from a full fetch instead of replaying a 304. Active sources are untouched.
- `supabase/migrations/042_deactivate_unusable_feeds.sql` - Deactivates four sources that can never produce articles: `ted-en-espanol` (last episode 2023) and `startalk`/`science-vs`/`bill-simmons` (feeds carry no usable `<link>`, so `itemToArticle` rejects every item). Also resets their fetch state (counters, circuit, validators), mirroring 041, since 041 already ran before them.

This creates:
- `categories` table with 10 categories (including Podcasts & Videos)
- `sources` table with 136 feeds (articles, podcasts, YouTube channels) — see [content-sources.md](content-sources.md) for the full catalog
- `articles` table with full-text search and media fields
- `fetch_logs` table for monitoring
- Row Level Security policies
- Helper functions

See [database-schema.md](database-schema.md) for the full schema reference.

## 3. Get Your API Keys

In Supabase Dashboard → **Settings** → **API**:

| Key | Purpose | Where to Use |
|-----|---------|--------------|
| **Project URL** | API base URL | iOS app + Go worker |
| **anon (public)** | Read-only access | iOS app |
| **service_role** | Full access | Go worker only (keep secret!) |

## 4. Set Up GitHub Repository

```bash
cd ~/pulse-backend
git init
git add .
git commit -m "Initial commit: Pulse backend"

# Create repo on GitHub, then:
git remote add origin git@github.com:YOUR_USERNAME/pulse-backend.git
git push -u origin master
```

## 5. Configure GitHub Secrets

Two scopes:

**Repo secrets** (Settings → Secrets and variables → Actions):

| Secret Name | Used by |
|-------------|---------|
| `SUPABASE_URL` | `fetch-rss.yml`, `cleanup.yml`, `backfill.yml`, `watchdog.yml` |
| `SUPABASE_SERVICE_ROLE_KEY` | `fetch-rss.yml`, `cleanup.yml`, `backfill.yml` (worker writes), and `watchdog.yml` for its direct `get_db_size_bytes` call only (it never sends the key to an Edge Function). |

**`production` Environment secrets** (Settings → Environments → New environment "production"):

| Secret Name | Used by |
|-------------|---------|
| `SUPABASE_ACCESS_TOKEN` | `deploy.yml` |
| `SUPABASE_PROJECT_REF` | `deploy.yml` |
| `SUPABASE_DB_PASSWORD` | `deploy.yml` (the pre-deploy `supabase db dump --remote` and `supabase db push --remote`; from Supabase dashboard → Project Settings → Database). If absent, the deploy fails before any migration runs or function ships. |
| `BACKUP_ENCRYPTION_KEY` | `deploy.yml` (passphrase, e.g. `openssl rand -base64 32`, that encrypts the pre-deploy schema+data dump before it is uploaded as the `pre-deploy-backup-<sha>` artifact). If absent, the deploy fails: the dump contains service-role-only columns and must never be uploaded in the clear. |

Configure the `production` Environment with **required reviewers** (yourself) and
**deployment branches: master only**. This gates every deploy on a human approval
click in the Actions UI and scopes the deploy secrets so they can't be
exfiltrated from unrelated workflows. `deploy.yml` also reads the repo-scope
`SUPABASE_URL` for its post-deploy api-health smoke test.

## 6. Enable GitHub Actions

The workflows are already configured (full table in [ci-cd.md](ci-cd.md)):

- `fetch-rss.yml` - Runs every 2 hours
- `cleanup.yml` - Runs daily at 3 AM UTC
- `backfill.yml` - og:image + content backfill daily at 04:30 UTC (manual `workflow_dispatch` accepts `kind: both|images|content`)
- `watchdog.yml` - Source-health and DB-quota check hourly (fails the job + emails on circuit/stale/high-failure/DB-quota or fetch-freshness breaches)
- `migrations-ci.yml` - Runs on every PR/push to `master` (an internal path
  filter decides what actually executes): schema changes (`supabase/migrations/**`,
  `supabase/config.toml`, `supabase/tests/**`) boot the local Supabase stack,
  apply all migrations from scratch, `supabase db lint`, then run the SQL
  security-invariant assertions; function changes (or `scripts/check-endpoints.sh`
  edits) additionally run the six-endpoint contract job against the migrated
  stack. `workflow_dispatch` force-runs both jobs.
- `lint-meta.yml` - `actionlint` (+ shellcheck on run-blocks) over all workflows on PR/push

Go to the **Actions** tab and enable workflows if prompted.

## 7. Deploy Edge Functions

Two paths:

**Manual (first deploy):**

```bash
# Install Supabase CLI
brew install supabase/tap/supabase

# Login and link project
supabase login
supabase link --project-ref YOUR_PROJECT_REF

# Deploy all functions (CLI v3 asks you to confirm; Enter means No)
supabase functions deploy
```

CI pins the Supabase CLI to **3.4.0** (the `version:` input on every
`supabase/setup-cli` step in `deploy.yml` and `migrations-ci.yml`). In v3,
commands like `db push` and `db dump` target the **local** stack unless you
pass `--remote` (the linked project), and every change to a hosted project
asks first, or needs `--yes` when nothing can answer.

**Automated (after the `production` Environment is set up):** any merge to
`master` touching `supabase/migrations/**`, `supabase/functions/**`, or
`supabase/config.toml` queues a deploy in `deploy.yml`. A preflight job first
waits for the required CI checks to pass on that exact commit (fails closed),
then the deploy job pauses on the "Waiting" step until a maintainer clicks
**Approve and deploy** in the Actions UI, then runs under `set -e`:
(1) **encrypted pre-deploy backup** - dumps schema + data, encrypts with
`BACKUP_ENCRYPTION_KEY`, and uploads the `pre-deploy-backup-<sha>` artifact
(30-day retention); the deploy fails if `SUPABASE_DB_PASSWORD` or
`BACKUP_ENCRYPTION_KEY` is unset; (2) **apply migrations** via
`supabase db push --yes --remote`, after a `--dry-run` (functions never ship
without their migrations); (3) **deploy Edge Functions** via
`supabase functions deploy --yes --remote=<ref>`; (4) **api-health wait** that
curls `${SUPABASE_URL}/functions/v1/api-health` with retries and expects
`{"status":"ok"}`; (5) **full six-endpoint contract suite** via
`scripts/check-endpoints.sh`. A failed migration aborts before functions deploy.
If a `staging` Environment is configured (`STAGING_ENABLED=true` repo variable
+ `STAGING_SUPABASE_*` secrets), the whole migrate/deploy/contract path runs
there first; otherwise it is skipped and production proceeds unchanged.

The Edge Functions provide a caching layer for the iOS app with Cache-Control
headers. They also enforce request guards (column whitelist, `limit` clamp, `q`
length cap, URL length cap, oversized-value drop) documented in
[api-reference.md](api-reference.md).

## 8. Test the Worker

Trigger a manual run:
1. Go to **Actions** → **Fetch RSS Feeds**
2. Click **Run workflow**
3. Check the logs to see articles being fetched

## 9. Verify in Supabase

Go to **Table Editor** → **articles** to see the fetched articles.

---

**Next steps:** [Local development & repo layout](development.md) ·
[API reference](api-reference.md) · [iOS integration](ios-integration.md) ·
[Operations runbook](operations-runbook.md)
