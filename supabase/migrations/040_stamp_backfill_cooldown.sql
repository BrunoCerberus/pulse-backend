-- Migration 040: stamp a backfill cooldown WITHOUT charging an attempt.
--
-- The worker classifies 5xx/429/timeout/stall fetches as transient (retryable)
-- and skips charging them an attempt, which is correct for a one-off blip. But
-- a publisher that ALWAYS answers 5xx/429 or stalls would then never advance
-- last_attempt_at, so it stays a permanent candidate: the backfill candidate
-- query is LIMIT-bounded with no ORDER BY, so those rows can fill every batch
-- and starve the rest of the backfill (the content run already hits its 200-row
-- limit daily).
--
-- This RPC stamps last_attempt_at (the cooldown the candidate query filters on)
-- WITHOUT incrementing the attempt counter. Transient failures therefore still
-- get their cooldown, but only a non-transient outcome (or a permanent error)
-- advances the counter toward retirement.
--
-- Mirrors bump_backfill_attempts' shape: the migration-033 caller gate, the
-- service_role-only GRANT boundary, and the 10k batch cap (C-BATCHCAP).

CREATE OR REPLACE FUNCTION public.stamp_backfill_cooldown(url_hashes TEXT[], kind TEXT)
RETURNS INTEGER AS $$
DECLARE
    updated_count INTEGER;
    jwt_role TEXT := NULLIF(pg_catalog.current_setting('request.jwt.claims', true), '');
BEGIN
    IF NOT (
        (jwt_role IS NOT NULL AND (jwt_role::jsonb ->> 'role') = 'service_role')
        OR SESSION_USER = 'postgres'
    ) THEN
        RAISE EXCEPTION 'access denied for session_user=%, jwt_role=%',
            SESSION_USER, COALESCE(jwt_role, '<unset>');
    END IF;
    IF pg_catalog.array_length(url_hashes, 1) > 10000 THEN
        RAISE EXCEPTION 'too many url_hashes: max 10000';
    END IF;
    IF kind = 'image' THEN
        WITH updated AS (
            UPDATE public.articles
            SET image_backfill_last_attempt_at = pg_catalog.now()
            WHERE url_hash = ANY(url_hashes)
            RETURNING 1
        )
        SELECT pg_catalog.count(*) INTO updated_count FROM updated;
    ELSIF kind = 'content' THEN
        WITH updated AS (
            UPDATE public.articles
            SET content_backfill_last_attempt_at = pg_catalog.now()
            WHERE url_hash = ANY(url_hashes)
            RETURNING 1
        )
        SELECT pg_catalog.count(*) INTO updated_count FROM updated;
    ELSE
        RAISE EXCEPTION 'unknown backfill kind: %', kind;
    END IF;
    RETURN updated_count;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER SET search_path = '';

REVOKE ALL ON FUNCTION public.stamp_backfill_cooldown(TEXT[], TEXT) FROM PUBLIC, anon, authenticated;
GRANT EXECUTE ON FUNCTION public.stamp_backfill_cooldown(TEXT[], TEXT) TO service_role;