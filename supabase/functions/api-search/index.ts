/**
 * Search API Endpoint
 *
 * Full-text search across articles via PostgreSQL's tsvector indexing.
 * Calls the `search_articles` RPC which performs ranked full-text search.
 *
 * ## Query Parameters
 * - `q` - search query (required; length-capped at MAX_QUERY_LEN)
 * - `limit` - results to return (default 20, max 100, min 1)
 * - `offset` - results to skip, for pagination (default 0, capped at 10000;
 *   mirrors the SQL OFFSET cap in migration 039). Offsets past the cap return
 *   an empty page (end of results) without a DB round-trip, so clients can
 *   stop paging on an empty array instead of seeing page 10000-10019 replayed
 * - `language` - ISO 639-1 content language (e.g. `en`); omitted or
 *   malformed means "all languages"
 *
 * ## Response
 * JSON array of matching articles ranked by relevance. Empty array for
 * empty/whitespace/oversized queries and for offsets past the cap. Unsuccessful
 * upstream responses get a generic `{"error":"upstream error"}` body (status
 * preserved); 200 responses pass through unchanged.
 *
 * ## Caching
 * Cache-Control: 1 minute, private (per-query results must not linger in
 * shared caches; see `_shared/cache.ts`).
 *
 * @module api-search
 */
import { corsHeaders, handleCors } from "../_shared/cors.ts";
import { CacheDurations, cacheHeaders } from "../_shared/cache.ts";
import { jsonError, jsonResponse, methodGuard } from "../_shared/http.ts";
import { fetchFromRpc, ISO6391_RE, isUpstreamSuccess } from "../_shared/supabase-proxy.ts";

export const MAX_QUERY_LEN = 200;
const DEFAULT_LIMIT = 20;
const MAX_LIMIT = 100;
const MIN_LIMIT = 1;
// Mirrors the SQL OFFSET cap in migration 039. Capping here as well keeps
// values above INT max (which PostgREST answers with SQLSTATE 22003) from
// ever reaching the database, even though anon could call the RPC directly.
const MAX_OFFSET = 10000;

function parseLimit(raw: string | null): number {
  const parsed = parseInt(raw ?? "", 10);
  if (!Number.isFinite(parsed)) return DEFAULT_LIMIT;
  return Math.min(Math.max(parsed, MIN_LIMIT), MAX_LIMIT);
}

/**
 * Parses `offset`, clamped to MAX_OFFSET. `pastCap` is true when the caller
 * paged past the cap: such a request is "end of results", not "replay page
 * 10000-10019", so it gets an empty page rather than a repeat. The SQL
 * function enforces the same semantics (LIMIT 0), so a direct RPC call
 * behaves the same way.
 */
function parseOffset(raw: string | null): { value: number; pastCap: boolean } {
  const parsed = parseInt(raw ?? "", 10);
  if (!Number.isFinite(parsed) || parsed < 0) return { value: 0, pastCap: false };
  return { value: Math.min(parsed, MAX_OFFSET), pastCap: parsed > MAX_OFFSET };
}

/**
 * Content-language filter. Anything that isn't a bare ISO 639-1 code is
 * dropped to `null` (= all languages) rather than rejected: the value also
 * lands in the response cache key, so free-form junk here would let a caller
 * mint unlimited distinct entries.
 */
function parseLanguage(raw: string | null): string | null {
  return raw !== null && ISO6391_RE.test(raw) ? raw : null;
}

export async function handler(req: Request): Promise<Response> {
  const corsResponse = handleCors(req);
  if (corsResponse) return corsResponse;

  const notAllowed = methodGuard(req);
  if (notAllowed) return notAllowed;

  try {
    const requestUrl = new URL(req.url);
    const query = (requestUrl.searchParams.get("q") || "").trim();
    const limit = parseLimit(requestUrl.searchParams.get("limit"));
    const rawOffset = requestUrl.searchParams.get("offset");
    const offsetInfo = parseOffset(rawOffset);
    const language = parseLanguage(requestUrl.searchParams.get("language"));

    const emptyPage = () =>
      jsonResponse("[]", 200, {
        ...corsHeaders,
        ...cacheHeaders(CacheDurations.SEARCH),
        "Content-Type": "application/json",
      });

    // Reject empty AND oversized queries with an empty result set - same
    // shape as the iOS app already handles, no error path needed. Offsets
    // past the cap get the same empty page: end of results, never a repeat.
    //
    // This endpoint deliberately does NOT call `tooLong`: the 414 guard caps
    // the whole query string, which would answer oversized *non-Latin* `q`
    // (multi-byte, so it trips the cap far earlier) with a 414 instead of the
    // documented empty page. The `q` length cap below already bounds the only
    // field that reaches the DB.
    if (!query || query.length > MAX_QUERY_LEN || offsetInfo.pastCap) {
      return emptyPage();
    }

    const result = await fetchFromRpc("search_articles", {
      search_query: query,
      result_limit: limit,
      search_language: language,
      result_offset: offsetInfo.value,
    });

    // Mask any unsuccessful upstream response with a generic JSON body, like
    // the other endpoints: the RPC is anon-GRANTed (so nothing is widened),
    // but its raw PostgREST error shape (SQLSTATE, schema names) must not
    // become the endpoint's contract. 200 responses pass through unchanged.
    if (!isUpstreamSuccess(result.status)) {
      return jsonError(result.status, "upstream error", corsHeaders);
    }

    return jsonResponse(result.data, result.status, {
      ...corsHeaders,
      ...cacheHeaders(CacheDurations.SEARCH),
      "Content-Type": "application/json",
    });
  } catch (error) {
    console.error("Error searching articles:", error);
    return jsonError(500, "Internal server error", corsHeaders);
  }
}

if (import.meta.main) {
  Deno.serve(handler);
}
