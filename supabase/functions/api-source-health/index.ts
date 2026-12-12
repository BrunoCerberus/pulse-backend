/**
 * Source Health API Endpoint
 *
 * Exposes per-source fetch health plus an aggregate summary so the watchdog
 * workflow (and future dashboards) can detect silently-degraded feeds.
 *
 * It answers anyone (`verify_jwt = false`) and reads as service_role, so
 * everything it returns is public. It does not report database size:
 * migration 027 revoked that from anon because it tells an attacker filling
 * the database how close the quota is. The watchdog reads the size itself
 * through the service-role-only `get_db_size_bytes` RPC.
 *
 * Reads from the `source_health` view (migration 020) — `security_invoker = on`
 * so it inherits the caller's RLS. The Edge Function calls upstream with
 * the service-role key (not anon), so the watchdog gets the full fleet
 * view while still being callable with `verify_jwt = false`.
 *
 * ## Response shape
 * ```
 * {
 *   "fetched_at": "ISO-8601",
 *   "summary":  { "total": N, "active": N, "circuit_open_count": N,
 *                 "high_failure_count": N, "stale_count": N,
 *                 "latest_successful_fetch_at": "ISO-8601" | null,
 *                 "fetch_age_minutes": N | null },
 *   "sources":  [SourceHealthRow, ...]
 * }
 * ```
 *
 * `high_failure_count` = sources with consecutive_failures ≥ 3 but circuit
 * not yet open. `stale_count` = active sources with no article in 7 days
 * and circuit still closed. `latest_successful_fetch_at` is the newest
 * `last_fetched_at` among active sources, ignoring values more than
 * `FUTURE_SKEW_MS` ahead of now so a skewed clock can't pin
 * `fetch_age_minutes` at 0.
 *
 * ## Caching
 * Cache-Control: 60s public. Health doesn't need to be perfectly fresh.
 *
 * @module api-source-health
 */
import { corsHeaders, handleCors } from "../_shared/cors.ts";
import {
  buildCacheKey,
  buildProxyUrl,
  isBooleanEqFilter,
  isSingleSlugEqFilter,
  isSingleUuidEqFilter,
  isUpstreamSuccess,
  type ProxyConfig,
  tooLong,
} from "../_shared/supabase-proxy.ts";
import { getCached, setCached } from "../_shared/memory-cache.ts";
import { CacheDurations, cacheHeaders } from "../_shared/cache.ts";

// This endpoint runs upstream as service_role (see privilegedHeaders), so
// validating the filter values keeps a malformed id/slug from costing a
// service-role DB round-trip and from minting a unique cache key. Each filter
// takes a single `eq.` value: `neq.` / `in.(…)` match most of the fleet, and a
// random value per request would make every one an uncached full-fleet query.
// A rejected filter is dropped, so the request falls back to the cached
// unfiltered view. Safe to validate strictly: api-source-health is called by
// the watchdog / dashboards, not the iOS app.
const config: ProxyConfig = {
  table: "source_health",
  allowedParams: ["id", "slug", "is_active", "order"],
  defaultSelect:
    "id,name,slug,is_active,consecutive_failures,circuit_open_until,circuit_open,last_fetched_at,most_recent_article_at,articles_last_24h",
  allowedOrderColumns: ["name", "slug", "consecutive_failures", "last_fetched_at"],
  paramValidators: {
    id: isSingleUuidEqFilter,
    slug: isSingleSlugEqFilter,
    is_active: isBooleanEqFilter,
  },
};

const CACHE_TTL_MS = 60 * 1000;
const HIGH_FAILURE_THRESHOLD = 3;
const STALE_MS = 7 * 24 * 60 * 60 * 1000;
// Tolerated clock skew on `last_fetched_at` before the value is treated as
// bogus. Mirrors the parser's C-CLAMP handling of skewed dates: without this,
// one row stamped in the future becomes the fleet maximum and pins
// `fetch_age_minutes` at 0 forever, silently disabling the watchdog's
// freshness alarm during a total ingestion stall.
const FUTURE_SKEW_MS = 60 * 60 * 1000;

interface SourceHealthRow {
  id: string;
  name: string;
  slug: string;
  is_active: boolean;
  consecutive_failures: number;
  circuit_open: boolean;
  circuit_open_until: string | null;
  last_fetched_at: string | null;
  most_recent_article_at: string | null;
  articles_last_24h: number;
}

interface HealthSummary {
  total: number;
  active: number;
  circuit_open_count: number;
  high_failure_count: number;
  stale_count: number;
  latest_successful_fetch_at: string | null;
  fetch_age_minutes: number | null;
}

function privilegedHeaders(): { url: string; headers: Record<string, string> } | null {
  // `source_health` is now revoked from anon (migration 027). The Edge
  // Function authenticates upstream as service_role so the watchdog can
  // get the full fleet view while api-source-health stays callable with
  // `verify_jwt = false`.
  const supabaseUrl = Deno.env.get("SUPABASE_URL");
  const serviceKey = Deno.env.get("SUPABASE_SERVICE_ROLE_KEY");
  if (!supabaseUrl || !serviceKey) return null;
  return {
    url: supabaseUrl,
    headers: {
      apikey: serviceKey,
      Authorization: `Bearer ${serviceKey}`,
      "Content-Type": "application/json",
      Prefer: "count=estimated",
    },
  };
}

export function summarize(rows: SourceHealthRow[]): HealthSummary {
  const now = Date.now();
  const staleCutoff = now - STALE_MS;
  const futureCutoff = now + FUTURE_SKEW_MS;
  let active = 0;
  let circuitOpenCount = 0;
  let highFailureCount = 0;
  let staleCount = 0;
  let latestSuccessfulFetchMs = 0;

  for (const r of rows) {
    if (r.is_active) {
      active++;
      const fetchedMs = r.last_fetched_at ? new Date(r.last_fetched_at).getTime() : 0;
      if (
        Number.isFinite(fetchedMs) && fetchedMs <= futureCutoff &&
        fetchedMs > latestSuccessfulFetchMs
      ) {
        latestSuccessfulFetchMs = fetchedMs;
      }
    }
    if (r.circuit_open) circuitOpenCount++;
    if (!r.circuit_open && r.consecutive_failures >= HIGH_FAILURE_THRESHOLD) {
      highFailureCount++;
    }
    if (r.is_active && !r.circuit_open) {
      const recent = r.most_recent_article_at ? new Date(r.most_recent_article_at).getTime() : 0;
      if (recent < staleCutoff) staleCount++;
    }
  }

  const latestSuccessfulFetchAt = latestSuccessfulFetchMs > 0
    ? new Date(latestSuccessfulFetchMs).toISOString()
    : null;
  const fetchAgeMinutes = latestSuccessfulFetchMs > 0
    ? Math.max(0, Math.floor((now - latestSuccessfulFetchMs) / 60_000))
    : null;

  return {
    total: rows.length,
    active,
    circuit_open_count: circuitOpenCount,
    high_failure_count: highFailureCount,
    stale_count: staleCount,
    latest_successful_fetch_at: latestSuccessfulFetchAt,
    fetch_age_minutes: fetchAgeMinutes,
  };
}

async function fetchSourceHealth(
  req: Request,
): Promise<{ status: number; data: string; contentRange: string | null } | null> {
  const priv = privilegedHeaders();
  if (!priv) return null;
  const targetUrl = buildProxyUrl(req, config);
  const response = await fetch(targetUrl, {
    method: "GET",
    headers: priv.headers,
  });
  const data = await response.text();
  return {
    status: response.status,
    data,
    contentRange: response.headers.get("content-range"),
  };
}

async function buildPayload(
  req: Request,
): Promise<
  { status: number; body: string; cacheable: boolean; contentRange?: string | null }
> {
  const result = await fetchSourceHealth(req);
  if (result === null) {
    return {
      status: 500,
      body: JSON.stringify({ error: "Service configuration missing" }),
      cacheable: false,
    };
  }
  if (!isUpstreamSuccess(result.status)) {
    // Do NOT echo the upstream body. This query runs as service_role against
    // source_health (revoked from anon by migration 027), so its raw PostgREST
    // error text / SQLSTATE would disclose internals an anonymous caller can't
    // reach directly (e.g. a malformed `id`/`slug` triggers a 22P02 cast error).
    // Preserve the status code; return a generic body.
    return {
      status: result.status,
      body: JSON.stringify({ error: "upstream error" }),
      cacheable: false,
    };
  }
  // A 206 means PostgREST truncated the rows. `summarize` over a subset
  // undercounts every field, and this endpoint feeds the watchdog — handing
  // back numbers that look complete invites a silent false "healthy" exactly
  // when the fleet has grown past the row cap. Refuse instead: no summary is
  // safer than a wrong one.
  if (result.status === 206) {
    return {
      status: 206,
      body: JSON.stringify({ error: "partial upstream result" }),
      cacheable: false,
      contentRange: result.contentRange,
    };
  }

  const rows: SourceHealthRow[] = JSON.parse(result.data);
  const payload = {
    fetched_at: new Date().toISOString(),
    summary: summarize(rows),
    sources: rows,
  };
  // Don't cache an empty fleet view: a caller rotating a valid-but-nonexistent
  // id/slug would otherwise mint a unique cache key per request and evict the
  // hot (unfiltered) watchdog entry from the bounded LRU.
  //
  // Nor a partial one. A 206 means PostgREST truncated the rows, so `summary`
  // is computed over a subset and describes less than the whole fleet —
  // caching that would serve a wrong total as if it were complete. The status
  // is propagated rather than flattened to 200 so callers can tell.
  return { status: 200, body: JSON.stringify(payload), cacheable: rows.length > 0 };
}

export async function handler(req: Request): Promise<Response> {
  const corsResponse = handleCors(req);
  if (corsResponse) return corsResponse;

  if (req.method !== "GET") {
    return new Response(JSON.stringify({ error: "Method not allowed" }), {
      status: 405,
      headers: { ...corsHeaders, "Content-Type": "application/json" },
    });
  }

  const oversized = tooLong(req, corsHeaders);
  if (oversized) return oversized;

  try {
    const cacheKey = buildCacheKey("source-health", req, config);
    const cached = getCached(cacheKey);
    if (cached) {
      return new Response(cached, {
        status: 200,
        headers: {
          ...corsHeaders,
          ...cacheHeaders(CacheDurations.SOURCE_HEALTH),
          "Content-Type": "application/json",
        },
      });
    }
    const { status, body, cacheable, contentRange } = await buildPayload(req);
    // 200 only: the cache keeps the body alone, so a cached partial result
    // would replay stripped of its status and `Content-Range`.
    if (status === 200 && cacheable) {
      setCached(cacheKey, body, CACHE_TTL_MS);
    }
    const headers: Record<string, string> = {
      ...corsHeaders,
      ...cacheHeaders(CacheDurations.SOURCE_HEALTH),
      "Content-Type": "application/json",
    };
    if (contentRange) {
      headers["Content-Range"] = contentRange;
    }
    return new Response(body, { status, headers });
  } catch (error) {
    console.error("Error fetching source health:", error);
    return new Response(
      JSON.stringify({ error: "Internal server error" }),
      {
        status: 500,
        headers: { ...corsHeaders, "Content-Type": "application/json" },
      },
    );
  }
}

if (import.meta.main) {
  Deno.serve(handler);
}
