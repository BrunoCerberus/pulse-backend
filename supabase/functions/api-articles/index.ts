/**
 * Articles API Endpoint
 *
 * Returns a paginated list of articles from the `articles_with_source` view.
 *
 * ## Query Parameters
 * - `limit` (default 100, max 100)
 * - `offset` (pagination)
 * - `source_slug` (e.g., `source_slug=eq.bbc-news`)
 * - `category_slug` (e.g., `category_slug=eq.technology`)
 * - `language` (e.g., `language=eq.en`)
 * - `media_type` (e.g., `media_type=eq.podcast`)
 * - `published_at` (e.g., `published_at=gte.2024-01-01`)
 * - `order` (only `published_at.asc|desc[.nullsfirst|.nullslast]`)
 * - `id` (e.g., `id=eq.<uuid>`)
 *
 * ## Response
 * JSON array of article objects with fields:
 * - `id`, `title`, `summary`, `url`, `image_url`
 * - `published_at`, `language`, `source_name`, `source_slug`, `category_name`, `category_slug`
 * - `media_type`, `media_url`, `media_duration`, `media_mime_type`
 *
 * Single-article requests (`?id=eq.<uuid>`) additionally return `content`,
 * `thumbnail_url` and `author` — the article-detail payload. See
 * `DETAIL_SELECT` for why those columns stay off the list response.
 *
 * ## Caching
 * - Cache-Control: 15 min fresh, 30 min stale-while-revalidate
 * - ETag/304 supported, but only for successful (200/206) upstream responses
 * - 5 min in-memory cache; concurrent misses for the same query share one
 *   upstream request, so a burst of identical app launches costs one DB query
 *
 * @module api-articles
 */
import { corsHeaders, handleCors } from "../_shared/cors.ts";
import { CacheDurations, cacheHeaders } from "../_shared/cache.ts";
import { corsJsonHeaders, jsonError, jsonResponse, methodGuard } from "../_shared/http.ts";
import { checkConditionalRequest, generateETag } from "../_shared/etag.ts";
import { getCached, setCached } from "../_shared/memory-cache.ts";
import { deleteInflight, getInflight, setInflight } from "../_shared/inflight.ts";
import {
  buildCacheKey,
  fetchFromSupabase,
  isCacheableResult,
  isLanguageFilter,
  isSingleUuidEqFilter,
  isUpstreamSuccess,
  isUuidFilter,
  type ProxyConfig,
  type ProxyResult,
  tooLong,
} from "../_shared/supabase-proxy.ts";

const LIST_SELECT =
  "id,title,summary,url,image_url,published_at,language,source_name,source_slug,category_name,category_slug,media_type,media_url,media_duration,media_mime_type";

/**
 * Article-detail projection. `content` is the full extracted body (up to 200K
 * runes before compression), so it must never ride along on a 100-row list
 * response — that's why `LIST_SELECT` omits it. The client's own `select`
 * param is always discarded by the proxy (column-leak guard), so a detail
 * fetch has to be recognised server-side: exactly the `?id=eq.<uuid>` shape.
 *
 * Note `content` is NULL for articles older than the prune window
 * (migration 032); clients must fall back to `summary`.
 */
const DETAIL_SELECT = `${LIST_SELECT},content,thumbnail_url,author`;

const config: ProxyConfig = {
  table: "articles_with_source",
  allowedParams: [
    "id",
    "source_slug",
    "category_slug",
    "language",
    "media_type",
    "order",
    "limit",
    "offset",
    "published_at",
  ],
  defaultSelect: LIST_SELECT,
  defaultLimit: 100,
  maxLimit: 100,
  allowedOrderColumns: ["published_at"],
  paramValidators: {
    id: isUuidFilter,
    language: isLanguageFilter,
  },
};

const detailConfig: ProxyConfig = { ...config, defaultSelect: DETAIL_SELECT };

/**
 * Only `id=eq.<uuid>` means "fetch one article" → detail projection.
 *
 * Deliberately stricter than `paramValidators.id`: `isUuidFilter` accepts any
 * operator, so `id=in.(…100 uuids)` or `id=neq.<uuid>` would otherwise return
 * the full `content` body for up to `limit` rows — the multi-row heavy payload
 * this split exists to prevent. Those shapes stay valid filters; they just get
 * the list projection.
 */
function configFor(req: Request): ProxyConfig {
  const id = new URL(req.url).searchParams.get("id");
  return id !== null && isSingleUuidEqFilter(id) ? detailConfig : config;
}

const CACHE_TTL_MS = 5 * 60 * 1000;

interface ArticlesPage extends ProxyResult {
  etag: string;
}

/**
 * Caches the whole upstream result, not just the body: nearly every list page
 * is a 206 whose `Content-Range` must replay with it (the reason
 * `api-sources` refuses to cache 206s). The ETag is cached too, so a hit
 * skips re-hashing a ~100 KB body.
 *
 * Stored as `status\ncontentRange\netag\nbody`: slicing three header lines off
 * is cheap, where a JSON envelope would re-escape and re-parse the whole body
 * on every hit. Only the body can contain newlines, and it comes last.
 */
function encodePage(page: ArticlesPage): string {
  return `${page.status}\n${page.contentRange ?? ""}\n${page.etag}\n${page.data}`;
}

function decodePage(entry: string): ArticlesPage {
  const a = entry.indexOf("\n");
  const b = entry.indexOf("\n", a + 1);
  const c = entry.indexOf("\n", b + 1);
  return {
    status: Number(entry.slice(0, a)),
    contentRange: entry.slice(a + 1, b) || null,
    etag: entry.slice(b + 1, c),
    data: entry.slice(c + 1),
  };
}

function loadArticles(req: Request, cfg: ProxyConfig): Promise<ArticlesPage> {
  const key = buildCacheKey("articles", req, cfg);
  const cached = getCached(key);
  if (cached !== null) return Promise.resolve(decodePage(cached));

  let pending = getInflight<ArticlesPage>(key);
  if (!pending) {
    pending = fetchFromSupabase(req, cfg)
      .then(async (result) => {
        if (!isUpstreamSuccess(result.status)) return { ...result, etag: "" };
        const page = { ...result, etag: await generateETag(result.data) };
        if (isCacheableResult(result.data)) {
          setCached(key, encodePage(page), CACHE_TTL_MS);
        }
        return page;
      })
      .finally(() => deleteInflight(key));
    setInflight(key, pending);
  }
  return pending;
}

export async function handler(req: Request): Promise<Response> {
  const corsResponse = handleCors(req);
  if (corsResponse) return corsResponse;

  const notAllowed = methodGuard(req);
  if (notAllowed) return notAllowed;

  const oversized = tooLong(req, corsHeaders);
  if (oversized) return oversized;

  // A malformed `id` is dropped by the proxy's validator, which would turn a
  // single-article lookup into an unfiltered list - and the client takes the
  // first row, i.e. silently the wrong article. Answer with an empty set.
  // Uses the permissive `isUuidFilter` on purpose: it mirrors exactly what
  // `paramValidators.id` will accept, so this fires for the values that would
  // actually be dropped. Shapes like `in.(...)` survive validation and stay
  // honest filters - they just don't get the detail projection.
  const rawId = new URL(req.url).searchParams.get("id");
  if (rawId !== null && rawId !== "" && !isUuidFilter(rawId)) {
    return jsonResponse(
      "[]",
      200,
      corsJsonHeaders(
        cacheHeaders(CacheDurations.ARTICLES),
      ),
    );
  }

  try {
    const result = await loadArticles(req, configFor(req));

    // ETag/304 only on success - never cache or echo error bodies (which would
    // pin clients to a stale error state on `If-None-Match` replay, and may
    // leak PostgREST schema details). All unsuccessful upstream responses are
    // returned with a generic JSON error body.
    if (!isUpstreamSuccess(result.status)) {
      return jsonError(result.status, "upstream error", corsHeaders);
    }

    const etag = result.etag;
    if (checkConditionalRequest(req, etag)) {
      return new Response(null, {
        status: 304,
        headers: corsJsonHeaders(
          cacheHeaders(CacheDurations.ARTICLES),
          { ETag: etag },
        ),
      });
    }

    const headers: Record<string, string> = corsJsonHeaders(
      cacheHeaders(CacheDurations.ARTICLES),
      { ETag: etag },
    );
    if (result.contentRange) {
      headers["Content-Range"] = result.contentRange;
    }

    return jsonResponse(result.data, result.status, headers);
  } catch (error) {
    console.error("Error fetching articles:", error);
    return jsonError(500, "Internal server error", corsHeaders);
  }
}
if (import.meta.main) {
  Deno.serve(handler);
}
