-- Migration 041: reset stale fetch state on inactive sources
--
-- Migration 023 deactivated ~20 dead sources but left their fetch-state columns
-- untouched. Those rows keep their last `consecutive_failures` count (many at
-- the 14-failure ceiling) and an open `circuit_open_until`, even though the
-- worker no longer fetches them at all.
--
-- Two consequences:
--   1. `api-source-health` counts every source toward `high_failure_count`
--      and `circuit_open_count`, so these frozen rows inflate the watchdog
--      metrics with sources that are deliberately off-fleet.
--   2. If one is ever reactivated, its stale counter starts it near the circuit
--      threshold instead of at zero.
--
-- Resetting the counters on inactive rows is safe: they are not fetched, so
-- nothing observes the change, and a reactivation begins from a clean state.
-- Active sources are untouched.

-- Validators are cleared too: the worker replays them on every fetch, so a
-- reactivated source must start from a full fetch. A retained ETag could make
-- the server answer 304, which is logged as a zero-article success until the
-- publisher changes the feed.
UPDATE public.sources
SET
    consecutive_failures = 0,
    circuit_open_until   = NULL,
    etag                 = NULL,
    last_modified        = NULL,
    updated_at           = NOW()
WHERE is_active = false;
