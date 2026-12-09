# Operations Runbook

Guide for monitoring, troubleshooting, and maintaining the Pulse Backend.

## Monitoring

### Fetch Logs

> Since migration 027, `fetch_logs` is fully revoked from `anon` /
> `authenticated`. Run these queries from the Supabase dashboard (Table
> Editor / SQL editor, which connects as a privileged role) or with the
> service-role key, never from the public REST surface.

Check recent fetch operations in Supabase Table Editor or via SQL:

```sql
-- Last 10 fetch runs
SELECT
    started_at,
    completed_at,
    status,
    sources_processed,
    articles_inserted,
    articles_skipped,
    errors
FROM fetch_logs
ORDER BY started_at DESC
LIMIT 10;
```

```sql
-- Failed fetches in last 24 hours
SELECT * FROM fetch_logs
WHERE status = 'failed'
  AND started_at > NOW() - INTERVAL '24 hours'
ORDER BY started_at DESC;
```

### GitHub Actions

View workflow runs:
1. Go to Repository → Actions tab
2. Check `fetch-rss.yml` for RSS fetching (every 2 hours)
3. Check `cleanup.yml` for article cleanup (daily at 3 AM UTC)
4. Check `backfill.yml` for og:image + content backfill (daily at 04:30 UTC;
   manual `workflow_dispatch` accepts `kind: both|images|content`)
5. Check `watchdog.yml` for source-health alerts (hourly, fails the
   job + sends GitHub email when `circuit_open` / `stale` /
   `high_failure` cross thresholds defined inline, when DB size passes 60% of
   quota, or when the latest successful source fetch is more than 180 minutes
   old). The watchdog reads DB size itself through `get_db_size_bytes` and its
   public logs show only `db_quota` ok / over / error / n/a; see the exact size
   in the Supabase dashboard. `error` (the RPC refused the key, the function
   is gone, or the response was 401/403/404) fails the job; `n/a` (timeout or
   5xx) only warns.
6. Check `deploy.yml` for production deploys — gated by the
   `production` GitHub Environment (required-reviewer approval,
   master-only); deploys pause for human approval in the Actions UI.
   See [ci-cd.md](ci-cd.md) for the full ordered pipeline.
7. If a scheduled workflow silently stops running, check `keepalive.yml`
   (monthly): GitHub disables crons after 60 days without a commit, and
   keepalive resets that inactivity timer.

### Key Metrics to Monitor

| Metric | Normal Range | Alert Threshold |
|--------|--------------|-----------------|
| Articles inserted per run | 5-50 | 0 for 3+ consecutive runs |
| Sources processed | Varies per run: only active sources due under `fetch_interval_hours` (2h default, 6h for some categories), so 6h sources join every third run | 0 on a scheduled run |
| Errors per run | 0-2 | > 5 |
| Fetch duration | 1-3 minutes | > 10 minutes |
| Latest successful fetch age | < 2 hours | > 180 minutes |
| Circuit-open / stale / high-failure source counts | Low single digits | Watchdog fails the job past its inline thresholds in `watchdog.yml` (currently 8 / 27 / 15) |

---

## Common Issues

### Issue: No Articles Being Inserted

**Symptoms:** `articles_inserted = 0` for multiple consecutive runs

**Possible Causes:**
1. RSS feeds haven't updated (normal for quiet periods)
2. All articles are duplicates (normal)
3. Feed URLs changed or became invalid
4. Network issues with RSS sources

**Resolution:**
1. Check `errors` column in fetch_logs for specific failures
2. Manually test feed URLs: `curl -I <feed_url>`
3. Run manual fetch to see detailed logs:
   ```bash
   cd rss-worker && go run .
   ```

---

### Issue: GitHub Action Failing

**Symptoms:** Red X on workflow runs

**Resolution:**
1. Click on failed run to see logs
2. Common causes:
   - Secret expired (regenerate `SUPABASE_SERVICE_ROLE_KEY`)
   - Go build failure (check go.mod dependencies)
   - Timeout (increase timeout in workflow YAML)

---

### Issue: Missing og:images

**Symptoms:** Articles have low-quality or missing images

**Resolution:**
Run image backfill manually:
```bash
cd rss-worker
go run . backfill-images
```

This fetches og:image from article pages for up to 500 articles per run.

---

### Issue: Missing Article Content

**Symptoms:** `content` field is NULL for many articles

**Resolution:**
Run content backfill manually:
```bash
cd rss-worker
go run . backfill-content
```

This extracts full text using go-readability for up to 200 articles per run.

---

### Issue: Duplicate Articles

**Symptoms:** The same article appears more than once in the feed

**Possible Causes:**
The system deduplicates on a SHA-256 `url_hash` with a `UNIQUE` constraint. A
source that publishes the *same* article under *different* URLs (e.g. tracking
parameters, or `/amp` variants) defeats hash-based dedup.

**Resolution:**
1. Check whether the source emits varying URLs for one story
2. The `url_hash` column enforces uniqueness, so identical URLs are already
   collapsed at insert time — only genuinely distinct URLs slip through
3. If a source is a repeat offender, consider deactivating it (see
   [Deactivating a Source](#deactivating-a-source))

---

### Issue: Database Growing Too Large

**Symptoms:** Approaching Supabase row limits

**Resolution:**
1. Reduce retention period temporarily (the daily default is 7 days; a
   smaller value deletes more):
   ```sql
   SELECT cleanup_old_articles(3);  -- Keep only 3 days
   ```
2. Run cleanup manually:
   ```bash
   cd rss-worker && go run . cleanup
   ```
3. Check for sources producing excessive articles and consider deactivating

---

## Manual Operations

### Adding a New RSS Source

1. Insert via Supabase Table Editor or SQL:
   ```sql
   INSERT INTO sources (name, slug, feed_url, website_url, category_id, language, is_active)
   VALUES (
       'Source Name',
       'source-slug',
       'https://example.com/feed.xml',
       'https://example.com',
       (SELECT id FROM categories WHERE slug = 'technology'),
       'en',
       true
   );
   ```

2. Trigger manual fetch to verify:
   - GitHub Actions → fetch-rss → Run workflow

### Deactivating a Source

```sql
UPDATE sources SET is_active = false WHERE slug = 'source-slug';
```

### Running Manual Cleanup

```bash
# Via GitHub Actions
# Go to Actions → cleanup.yml → Run workflow

# Or locally
cd rss-worker
export SUPABASE_URL="https://xxx.supabase.co"
export SUPABASE_SERVICE_ROLE_KEY="your-key"
go run . cleanup
```

### Clearing Fetch Logs

```sql
-- Keep only last 7 days of logs
DELETE FROM fetch_logs WHERE started_at < NOW() - INTERVAL '7 days';
```

> **Note:** As of the latest update, fetch log cleanup is automated as part of the daily cleanup job.

---

## Emergency Procedures

### Rollback Bad Data

If corrupted articles were inserted:

```sql
-- Find articles from specific time range
SELECT id, title, created_at
FROM articles
WHERE created_at BETWEEN '2024-01-15 10:00:00' AND '2024-01-15 11:00:00';

-- Delete if confirmed
DELETE FROM articles
WHERE created_at BETWEEN '2024-01-15 10:00:00' AND '2024-01-15 11:00:00';
```

### Disable All Fetching

1. Disable GitHub Actions workflow:
   - Repository → Actions → fetch-rss → ... → Disable workflow

2. Or set all sources inactive:
   ```sql
   UPDATE sources SET is_active = false;
   ```

### Regenerate Supabase Keys

The watchdog never sends the service-role key to `api-source-health` (it did
before migration 027 / the matching Edge Function update). It uses the key only
for its direct `get_db_size_bytes` call.

1. Supabase Dashboard → Settings → API → Regenerate Service Role key.
2. Update the **repository** secret `SUPABASE_SERVICE_ROLE_KEY`
   (Settings → Secrets and variables → Actions). The scheduled workflows read
   this one: `fetch-rss.yml`, `cleanup.yml`, `backfill.yml` and `watchdog.yml`.
   The `production` Environment holds a second copy that no current workflow
   reads; keep it in step or remove it.
3. If the deploy token was rotated too, update `SUPABASE_ACCESS_TOKEN` in the
   `production` Environment.
4. The `api-source-health` Edge Function reads
   `SUPABASE_SERVICE_ROLE_KEY` from the Supabase project's auto-injected
   env, so no Edge Function redeploy is needed after a rotation in the
   Supabase dashboard.
5. Check the next watchdog run. If the repository secret still holds the old
   key, it fails with `db_quota=error` (HTTP 401, 403, or 404) rather than passing.
6. If the optional `staging` Environment is enabled (repo variable
   `STAGING_ENABLED=true`), update its `STAGING_SUPABASE_*` secret copies too
   (see [ci-cd.md](ci-cd.md)'s Secrets section), or deploys to staging will
   keep using the old key.

Rotate proactively after merging the security-hardening PR for the first
time, since the previous key spent ≥ one cycle in the Authorization
header of watchdog requests and is potentially visible in Supabase
function logs.

---

## Scaling Considerations

### Approaching Free Tier Limits

Supabase free tier limits:
- 500 MB database size
- 2 GB bandwidth/month
- 50,000 monthly active users

**Mitigations:**
1. Reduce article retention: `cleanup_old_articles(3)` (the daily default is 7)
2. Reduce fetch frequency (edit workflow cron)
3. Deactivate low-value sources
4. Upgrade to Pro tier ($25/month)

### High Traffic Scenarios

Edge Functions handle caching automatically:
- Articles: 15 min cache + 30 min stale-while-revalidate
- Categories/Sources: Long cache (1-24 hours)

For higher traffic:
1. Increase cache durations in `_shared/cache.ts`
2. Add CDN in front of Supabase (Cloudflare, etc.)
3. Consider read replicas (Supabase Pro feature)

### Load Testing

`scripts/load-test.js` (k6) simulates concurrent app users browsing the
deployed API:

```bash
BASE_URL="https://<ref>.supabase.co/functions/v1" k6 run scripts/load-test.js
```

Defaults: 1000 peak users, 30s ramp, 1m hold (~5 requests per user per 10s),
which costs roughly 40K Edge Function invocations, about 8% of the free
tier's monthly quota. The run aborts as soon as more than 5% of requests
fail. Knobs: `PEAK_USERS`, `RAMP`, `HOLD` (all documented in the script
header). Run it deliberately, not casually.
