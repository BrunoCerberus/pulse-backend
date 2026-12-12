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
import { isUpstreamSuccess } from "../_shared/supabase-proxy.ts";

export const MAX_QUERY_LEN = 200;
const DEFAULT_LIMIT = 20;
const MAX_LIMIT = 100;
const MIN_LIMIT = 1;
// Mirrors the SQL OFFSET cap in migration 039. Capping here as well keeps
// values above INT max (which PostgREST answers with SQLSTATE 22003) from
// ever reaching the database, even though anon could call the RPC directly.
const MAX_OFFSET = 10000;

const ISO6391_RE = /^[a-z]{2}$/;

function parseLimit(raw: string | null): number {
  const parsed = parseInt(raw ?? "", 10);
  if (!Number.isFinite(parsed)) return DEFAULT_LIMIT;
  return Math.min(Math.max(parsed, MIN_LIMIT), MAX_LIMIT);
}

function parseOffset(raw: string | null): number {
  const parsed = parseInt(raw ?? "", 10);
  if (!Number.isFinite(parsed) || parsed < 0) return 0;
  return Math.min(parsed, MAX_OFFSET);
}

/**
 * True when the caller paged past MAX_OFFSET. Such a request is "end of
 * results", not "replay page 10000-10019": a client that stops paging on an
 * empty array would otherwise never stop on broad queries. The SQL function
 * enforces the same semantics (LIMIT 0), so a direct RPC call behaves the
 * same way.
 */
function isOffsetPastCap(raw: string | null): boolean {
  const parsed = parseInt(raw ?? "", 10);
  return Number.isFinite(parsed) && parsed > MAX_OFFSET;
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

  if (req.method !== "GET") {
    return new Response(JSON.stringify({ error: "Method not allowed" }), {
      status: 405,
      headers: { ...corsHeaders, "Content-Type": "application/json" },
    });
  }

  try {
    const supabaseUrl = Deno.env.get("SUPABASE_URL");
    const supabaseKey = Deno.env.get("SUPABASE_ANON_KEY");
    if (!supabaseUrl || !supabaseKey) {
      throw new Error("Supabase configuration missing");
    }

    const requestUrl = new URL(req.url);
    const query = (requestUrl.searchParams.get("q") || "").trim();
    const limit = parseLimit(requestUrl.searchParams.get("limit"));
    const rawOffset = requestUrl.searchParams.get("offset");
    const offset = parseOffset(rawOffset);
    const language = parseLanguage(requestUrl.searchParams.get("language"));

    const emptyPage = () =>
      new Response(JSON.stringify([]), {
        status: 200,
        headers: {
          ...corsHeaders,
          ...cacheHeaders(CacheDurations.SEARCH),
          "Content-Type": "application/json",
        },
      });

    // Reject empty AND oversized queries with an empty result set - same
    // shape as the iOS app already handles, no error path needed. Offsets
    // past the cap get the same empty page: end of results, never a repeat.
    if (!query || query.length > MAX_QUERY_LEN || isOffsetPastCap(rawOffset)) {
      return emptyPage();
    }

    const rpcUrl = `${supabaseUrl}/rest/v1/rpc/search_articles`;
    const response = await fetch(rpcUrl, {
      method: "POST",
      headers: {
        apikey: supabaseKey,
        Authorization: `Bearer ${supabaseKey}`,
        "Content-Type": "application/json",
      },
      body: JSON.stringify({
        search_query: query,
        result_limit: limit,
        search_language: language,
        result_offset: offset,
      }),
    });

    // Mask any unsuccessful upstream response with a generic JSON body, like
    // the other endpoints: the RPC is anon-GRANTed (so nothing is widened),
    // but its raw PostgREST error shape (SQLSTATE, schema names) must not
    // become the endpoint's contract. 200 responses pass through unchanged.
    if (!isUpstreamSuccess(response.status)) {
      // Release the unread body (and its connection) instead of leaving it
      // pending until GC - matters when searches time out under load.
      await response.body?.cancel().catch(() => {});
      return new Response(JSON.stringify({ error: "upstream error" }), {
        status: response.status,
        headers: { ...corsHeaders, "Content-Type": "application/json" },
      });
    }

    const data = await response.text();

    return new Response(data, {
      status: response.status,
      headers: {
        ...corsHeaders,
        ...cacheHeaders(CacheDurations.SEARCH),
        "Content-Type": "application/json",
      },
    });
  } catch (error) {
    console.error("Error searching articles:", error);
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
