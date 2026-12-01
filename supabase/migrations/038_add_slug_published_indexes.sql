-- Migration 038: index the slug filters /api-articles actually uses
--
-- The app filters articles by the denormalized `category_slug` / `source_slug`
-- columns (migration 016), ordered by published_at DESC. Neither column has
-- ever been indexed: migration 006's composites are on `category_id` /
-- `source_id`, which the API never filters on. That is why 025 saw
-- idx_scan = 0 on idx_articles_category_published and dropped it.
--
-- Without an index, `category_slug = $1 ORDER BY published_at DESC LIMIT n`
-- walks idx_articles_published_at and discards other categories' rows (or
-- seq-scans and sorts), and PostgREST's count=estimated adds an exact count
-- over the filtered set. A 1000-user load test (2026-12-01) pushed these past
-- anon's 3s statement_timeout: 24 x SQLSTATE 57014, surfaced as 51 HTTP 500s
-- from /api-articles, all on category-filtered pages.
--
-- Plain CREATE INDEX (not CONCURRENTLY): migrations run in a transaction. The
-- build briefly blocks writes to articles, which only the worker makes, every
-- two hours.

CREATE INDEX IF NOT EXISTS idx_articles_category_slug_published
    ON public.articles (category_slug, published_at DESC);

CREATE INDEX IF NOT EXISTS idx_articles_source_slug_published
    ON public.articles (source_slug, published_at DESC);
