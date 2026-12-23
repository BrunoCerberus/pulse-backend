/**
 * Categories API Endpoint
 *
 * Returns the list of news categories (rarely changes).
 *
 * ## Query Parameters
 * - `id` (UUID equality)
 * - `order` (only `display_order|name|slug.asc|desc`)
 *
 * ## Response
 * JSON array of `{ id, name, slug }`.
 *
 * ## Caching
 * Cache-Control: 24 hours (public). Plus 1 hour in-memory cache.
 *
 * @module api-categories
 */
import { corsHeaders, handleCors } from "../_shared/cors.ts";
import { CacheDurations, cacheHeaders } from "../_shared/cache.ts";
import { corsJsonHeaders, jsonError, jsonResponse, methodGuard } from "../_shared/http.ts";
import {
  buildCacheKey,
  fetchFromSupabase,
  isCacheableResult,
  isUpstreamSuccess,
  isUuidFilter,
  type ProxyConfig,
  tooLong,
} from "../_shared/supabase-proxy.ts";
import { getCached, setCached } from "../_shared/memory-cache.ts";

const config: ProxyConfig = {
  table: "categories",
  allowedParams: ["id", "order"],
  defaultSelect: "id,name,slug",
  allowedOrderColumns: ["display_order", "name", "slug"],
  paramValidators: {
    id: isUuidFilter,
  },
};

const CACHE_TTL_MS = 60 * 60 * 1000; // 1 hour

export async function handler(req: Request): Promise<Response> {
  const corsResponse = handleCors(req);
  if (corsResponse) return corsResponse;

  const notAllowed = methodGuard(req);
  if (notAllowed) return notAllowed;

  const oversized = tooLong(req, corsHeaders);
  if (oversized) return oversized;

  try {
    const cacheKey = buildCacheKey("categories", req, config);
    const cached = getCached(cacheKey);
    const ok = corsJsonHeaders(cacheHeaders(CacheDurations.CATEGORIES));

    if (cached !== null) {
      return jsonResponse(cached, 200, ok);
    }

    const result = await fetchFromSupabase(req, config);

    // Mask unsuccessful upstream responses instead of echoing the raw
    // PostgREST body (SQLSTATE, column/table hints) under a hardcoded 200.
    if (!isUpstreamSuccess(result.status)) {
      return jsonError(result.status, "upstream error", corsHeaders);
    }

    // Cache 200 only - see the note in api-sources: a cached 206 would replay
    // as a complete result without its `Content-Range`.
    if (result.status === 200 && isCacheableResult(result.data)) {
      setCached(cacheKey, result.data, CACHE_TTL_MS);
    }

    const headers: Record<string, string> = { ...ok };
    if (result.contentRange) {
      // Tells the caller how much of the collection this page covers; without
      // it a 206 is indistinguishable from a complete result.
      headers["Content-Range"] = result.contentRange;
    }

    return jsonResponse(result.data, result.status, headers);
  } catch (error) {
    console.error("Error fetching categories:", error);
    return jsonError(500, "Internal server error", corsHeaders);
  }
}

if (import.meta.main) {
  Deno.serve(handler);
}
