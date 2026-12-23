-- Migration 042: deactivate sources that can never produce articles
--
-- Manual investigation (2026-12-23) of the fleet's "stale" sources found four
-- that will never contribute an article, so keeping them active only inflates
-- the watchdog's stale_count and wastes fetch work:
--
--   * ted-en-espanol: last episode published 2023-02-23, ~3.5 years ago.
--     Genuinely dead.
--   * startalk, science-vs, bill-simmons: active podcasts, but their feeds
--     carry no usable article URL. Every <link> is a bare host without a
--     scheme (`siriusxm.com`) or absent entirely, so itemToArticle rejects
--     each item and the source inserts zero rows forever.
--
-- Slugs are pinned explicitly (rather than derived from a data query) so the
-- audit trail states exactly which sources this flips and why. Re-run on a
-- restored backup is idempotent: already-inactive rows match nothing, so the
-- UPDATE affects no rows and the notice reports zero.

WITH targets AS (
    SELECT unnest(ARRAY['ted-en-espanol', 'startalk', 'science-vs', 'bill-simmons']) AS slug
),
deactivated AS (
    UPDATE public.sources s
    SET
        is_active  = false,
        updated_at = NOW()
    FROM targets t
    WHERE s.slug = t.slug
      AND s.is_active = true
    RETURNING s.name
)
SELECT 'Migration 042: deactivated ' || count(*)::text || ' source(s): ' ||
       COALESCE(string_agg(name, ', ' ORDER BY name), '(none)')
FROM deactivated;
