/**
 * Bounded in-memory LRU TTL cache for Edge Functions.
 *
 * The previous implementation was an unbounded `Map`. Combined with the
 * proxy's incomplete cache-key canonicalization, an attacker could fill
 * the cache by sending requests with rotating junk query-string values.
 * This version caps total entries at MAX_ENTRIES and total cached string
 * length at MAX_CHARS (LRU eviction) on top of the existing TTL. The char
 * cap matters for `api-articles`, whose pages run to ~100 KB (list) or
 * several hundred KB (detail): 1024 of those would exhaust the isolate.
 *
 * Keys must be canonicalized by the caller (use `buildCacheKey` from
 * supabase-proxy.ts) so that junk params don't produce unique keys.
 *
 * @module memory-cache
 */

interface Entry {
  data: string;
  expiry: number;
}

const MAX_ENTRIES = 1024;
const MAX_CHARS = 16 * 1024 * 1024;
const cache = new Map<string, Entry>();
let totalChars = 0;

function remove(key: string): void {
  const entry = cache.get(key);
  if (entry) {
    totalChars -= entry.data.length;
    cache.delete(key);
  }
}

function evictOldest(): void {
  // Map insertion order is preserved; the first key is the oldest entry.
  const first = cache.keys().next().value;
  if (first !== undefined) {
    remove(first);
  }
}

export function getCached(key: string): string | null {
  const entry = cache.get(key);
  if (!entry) return null;
  if (Date.now() > entry.expiry) {
    remove(key);
    return null;
  }
  // LRU bump: re-insert to mark this entry as most-recently-used.
  cache.delete(key);
  cache.set(key, entry);
  return entry.data;
}

export function setCached(key: string, data: string, ttlMs: number): void {
  remove(key);
  if (data.length > MAX_CHARS) return;
  while (cache.size >= MAX_ENTRIES || totalChars + data.length > MAX_CHARS) {
    evictOldest();
  }
  cache.set(key, { data, expiry: Date.now() + ttlMs });
  totalChars += data.length;
}

export function clearCache(): void {
  cache.clear();
  totalChars = 0;
}

export function cacheSize(): number {
  return cache.size;
}

export function cachedChars(): number {
  return totalChars;
}

export const MAX_CACHE_ENTRIES = MAX_ENTRIES;
export const MAX_CACHE_CHARS = MAX_CHARS;
