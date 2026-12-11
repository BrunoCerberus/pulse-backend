-- Migration 039: cap search_articles result_offset (issue #145, L1)
--
-- `search_articles` (036) clamps `result_offset` below at 0 but leaves the
-- upper bound open: `api-search`'s `parseOffset` forwarded any non-negative
-- integer, so `offset=3000000000` (> INT max) came back as a raw Postgres
-- out-of-range error (SQLSTATE 22003), and a 3s `statement_timeout`
-- cancellation surfaced the 57014 body. Two fixes ship together:
--
--   1) SQL cap (this migration). `OFFSET LEAST(GREATEST(..., 0), 10000)`
--      clamps the offset to [0, 10000]. The cap must live here: anon holds
--      EXECUTE on `search_articles`, so an Edge-only cap would be bypassable.
--      Cost-wise this is hardening, not an amplifier - `ts_rank` is not
--      index-backed, so every matching row is ranked regardless of offset;
--      the dominant cost (query breadth) is already reachable at offset=0
--      and bounded by the 3s timeout.
--   2) Edge cap (api-search `parseOffset`) + generic error masking for
--      non-2xx RPC responses, closing the 22003 overflow path before it
--      reaches PostgREST and keeping the "proxy narrows, never widens"
--      uniformity the other endpoints hold.
--
-- The signature is unchanged (CREATE OR REPLACE), so the 036 REVOKE/GRANT
-- boundary and every caller (iOS "load more", api-search) are untouched.

CREATE OR REPLACE FUNCTION public.search_articles(
    search_query TEXT,
    result_limit INT DEFAULT 20,
    search_language TEXT DEFAULT NULL,
    result_offset INT DEFAULT 0
)
RETURNS TABLE (
    id UUID,
    title TEXT,
    summary TEXT,
    content TEXT,
    url TEXT,
    image_url TEXT,
    thumbnail_url TEXT,
    author TEXT,
    published_at TIMESTAMPTZ,
    language VARCHAR(5),
    source_id UUID,
    category_id UUID,
    source_name TEXT,
    source_slug TEXT,
    category_name TEXT,
    category_slug TEXT,
    media_type TEXT,
    media_url TEXT,
    media_duration INT,
    media_mime_type TEXT
) AS $$
BEGIN
    IF search_query IS NULL
       OR pg_catalog.length(search_query) = 0
       OR pg_catalog.length(search_query) > 200 THEN
        RETURN;
    END IF;

    RETURN QUERY
    SELECT a.id,
           a.title,
           a.summary,
           a.content,
           a.url,
           a.image_url,
           a.thumbnail_url,
           a.author::TEXT,
           a.published_at,
           a.language,
           a.source_id,
           a.category_id,
           a.source_name::TEXT,
           a.source_slug::TEXT,
           a.category_name::TEXT,
           a.category_slug::TEXT,
           a.media_type::TEXT,
           a.media_url,
           a.media_duration,
           a.media_mime_type::TEXT
    FROM public.articles a
    WHERE a.search_vector @@ pg_catalog.plainto_tsquery('english', search_query)
      AND (search_language IS NULL OR a.language = search_language)
    ORDER BY pg_catalog.ts_rank(
                 a.search_vector,
                 pg_catalog.plainto_tsquery('english', search_query)
             ) DESC,
             a.published_at DESC
    LIMIT LEAST(result_limit, 100)
    OFFSET LEAST(GREATEST(COALESCE(result_offset, 0), 0), 10000);
END;
$$ LANGUAGE plpgsql
   STABLE
   SECURITY DEFINER
   SET search_path = ''
   SET statement_timeout = '3s';

-- Grants persist across CREATE OR REPLACE (they are attached to the function
-- signature, not its definition), so the 036 REVOKE/GRANT boundary is
-- preserved as-is: EXECUTE to anon/authenticated/service_role only.