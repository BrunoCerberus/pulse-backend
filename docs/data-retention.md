---
last_reviewed: 2026-12-09
---

# Data Retention Policy — Pulse Backend

Pulse Backend retains every operational and content record for **7 days**.
After that, it is purged by a daily cleanup workflow. No long-term
archives are kept, with one narrow exception: every production deploy first
takes an encrypted full-database backup artifact that GitHub auto-expires
after 30 days (table below).

This is the operational backbone behind the conformance posture
documented in [`docs/privacy.md`](./privacy.md),
[`docs/lgpd-conformance.md`](./lgpd-conformance.md), and
[`docs/gdpr-conformance.md`](./gdpr-conformance.md).

## What is retained, and for how long

| Data                       | Retention period | Purge mechanism                                          |
|----------------------------|------------------|----------------------------------------------------------|
| `articles` rows            | 7 days           | `cleanup_old_articles(7)` Postgres function, called daily. |
| `articles.content`         | 2 days           | `prune_old_content(2)` RPC NULLs the field on older rows (rows themselves survive to day 7). |
| `articles.image_url` / `articles.thumbnail_url` | 3 days | `prune_old_image_urls(3)` RPC NULLs both fields on older rows. |
| `fetch_logs` rows          | 7 days           | Worker-issued REST `DELETE` filtered on `started_at` (there is no RPC for this table). |
| Backups (Supabase PITR)    | Provider-managed | Ephemeral; rolling window, not under maintainer control. |
| Pre-deploy DB backup artifacts | 30 days      | `deploy.yml` dumps schema + data before every production deploy, encrypts it with `BACKUP_ENCRYPTION_KEY`, and uploads it as the `pre-deploy-backup-<sha>` artifact; GitHub expires artifacts after 30 days. Contains the same public news data (plus service-role-only operational columns), no end-user personal data. |
| GitHub Actions logs        | 90 days (GitHub default) | Auto-purged by GitHub. Contain run summaries; no end-user data. |
| Edge Function in-memory cache | 1–60 minutes | TTL in `supabase/functions/_shared/memory-cache.ts`. Resets on Edge worker recycle. |

## Cleanup mechanism

1. `.github/workflows/cleanup.yml` runs daily at 03:00 UTC.
2. It invokes `./rss-worker cleanup`.
3. The Go worker's `runCleanup` (`rss-worker/main.go`) performs four steps:
   1. Calls the Supabase `cleanup_old_articles(days_to_keep)` RPC
      (migration 033), which deletes `articles` rows older than the
      threshold in 5,000-row batches (statement timeout 5 minutes).
      Fatal on error: an unbounded table trips the watchdog.
   2. Issues a direct PostgREST `DELETE /fetch_logs?started_at=lt.<cutoff>`
      for rows older than the same window (no RPC exists for this table).
      Non-fatal: monitoring data, not load-bearing.
   3. Calls `prune_old_image_urls(days_to_keep)` (migration 031), which
      NULLs `image_url` and `thumbnail_url` on articles older than
      `IMAGE_PRUNE_DAYS` (default 3). Non-fatal.
   4. Calls `prune_old_content(days_to_keep)` (migration 032), which
      NULLs `content` on articles older than `CONTENT_PRUNE_DAYS`
      (default 2). Non-fatal; the iOS client must handle NULL content
      gracefully for the affected age band.
4. `ArticleRetentionDays = 7` in `rss-worker/internal/config/config.go`
   is the canonical retention literal. The privacy conformance workflow asserts
   that this file contains the literal `7` and that this document
   contains the literal `7 days`.

## Why 7 days

Three drivers, in priority order:

1. **Data minimisation.** Retaining articles longer than necessary serves
   no operational purpose. The iOS client only displays recent news; the
   backend does not run analytics, training, or historical search over
   the article corpus.
2. **Cost.** The project runs on Supabase's free tier (500 MB database
   quota; watchdog alerts at 60% — see `.github/workflows/watchdog.yml`).
   Seven days keeps utilisation comfortably below the alert threshold.
3. **News relevance.** Articles older than a week are stale enough that
   the iOS client's UX assumes they will not appear. The cleanup window
   matches that UX assumption.

## Exceptions

None. There is no opt-out tier, no maintainer-only extended retention,
no per-source override. If a source publisher takes content down, it
will roll out of the index naturally within seven days. Note that
field-level pruning destroys data *earlier* than row deletion, never
later: `content` is NULLed after 2 days and image URLs after 3, while
the row itself survives the full 7-day window.

## Logs that fall outside this policy

- **GitHub Actions run logs** — retained per GitHub's default 90-day
  window. They contain run identifiers, source counts, error stacks, and
  similar operational signals. They do **not** contain end-user
  personal data because the system does not process any.
- **Supabase platform metrics / DB-level logs** — managed by Supabase
  per their platform policy. The maintainer does not configure
  application-level logging into these.

## Triggers for re-evaluation

Revisit this document if:

- The `ArticleRetentionDays` constant changes.
- A new table is added that warrants its own retention period.
- An external request (LGPD ANPD, GDPR supervisory authority) prompts a
  shorter or longer retention window.
- The Supabase plan changes such that storage cost is no longer a driver.

## Audit log

| Date       | Change                                                                                              |
|------------|-----------------------------------------------------------------------------------------------------|
| 2026-05-14 | Initial document drafted; codifies the 7-day window already implemented in code.                    |
| 2026-12-09 | Docs crosscheck: corrected the fetch_logs purge mechanism (REST DELETE on `started_at`, not the articles RPC); documented the `prune_old_image_urls` (3d) and `prune_old_content` (2d) stages. |
