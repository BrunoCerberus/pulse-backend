/**
 * In-flight request deduplication for Edge Functions.
 *
 * A burst of identical requests (app launch, cache miss storm) would otherwise
 * issue one upstream query per request. `getInflight`/`setInflight`/
 * `deleteInflight` track pending promises keyed by cache key so concurrent
 * misses share a single fetch.
 *
 * `clearInflight` resets the map: `withSupabaseEnv` in test-helpers calls it
 * alongside `clearCache()` so no state leaks between tests.
 *
 * @module inflight
 */

const inflight = new Map<string, Promise<unknown>>();

export function getInflight<T>(key: string): Promise<T> | undefined {
  return inflight.get(key) as Promise<T> | undefined;
}

export function setInflight<T>(key: string, promise: Promise<T>): void {
  inflight.set(key, promise);
}

export function deleteInflight(key: string): void {
  inflight.delete(key);
}

export function clearInflight(): void {
  inflight.clear();
}
