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
--     each item and the source inserts zero rows forever. (A future
--     enhancement could fall back to a validated enclosure URL when <link>
--     is unusable; that changes URL handling/dedup and needs tests plus a
--     THREAT_MODEL.md check.)
--
-- Slugs are pinned explicitly (rather than derived from a data query) so the
-- audit trail states exactly which sources this flips and why. Re-run on a
-- restored backup is idempotent: already-inactive rows match nothing, so the
-- UPDATE affects no rows and the notice reports zero.
--
-- The reset of consecutive_failures / circuit_open_until mirrors migration
-- 041: these rows are deactivated here, and 041 already ran before them, so
-- without it they would keep a frozen counter that would not start clean on
-- reactivation. The etag/last_modified clear matches 041 too.

DO $$
DECLARE
    deactivated TEXT[];
BEGIN
    WITH updated AS (
        UPDATE public.sources s
        SET
            is_active            = false,
            consecutive_failures = 0,
            circuit_open_until   = NULL,
            etag                 = NULL,
            last_modified        = NULL,
            updated_at           = NOW()
        WHERE s.slug IN ('ted-en-espanol', 'startalk', 'science-vs', 'bill-simmons')
          AND s.is_active = true
        RETURNING s.name
    )
    SELECT array_agg(name ORDER BY name)
    INTO deactivated
    FROM updated;

    RAISE NOTICE 'Migration 042: deactivated % source(s): %',
        COALESCE(array_length(deactivated, 1), 0),
        COALESCE(array_to_string(deactivated, ', '), '(none)');
END $$;
