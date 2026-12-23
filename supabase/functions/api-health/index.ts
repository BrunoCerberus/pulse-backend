/**
 * Health Check API Endpoint
 *
 * Minimal liveness probe. Returns `{ "status": "ok" }` when reachable.
 * The body intentionally contains no clock or version data so a probe
 * cannot be used to fingerprint the server.
 *
 * ## Caching
 * Cache-Control: no-store (never cached).
 *
 * @module api-health
 */
import { handleCors } from "../_shared/cors.ts";
import { CacheDurations, cacheHeaders } from "../_shared/cache.ts";
import { corsJsonHeaders, jsonResponse, methodGuard } from "../_shared/http.ts";

export function handler(req: Request): Response {
  const corsResponse = handleCors(req);
  if (corsResponse) return corsResponse;

  const notAllowed = methodGuard(req);
  if (notAllowed) return notAllowed;

  return jsonResponse(
    JSON.stringify({ status: "ok" }),
    200,
    corsJsonHeaders(cacheHeaders(CacheDurations.HEALTH)),
  );
}

if (import.meta.main) {
  Deno.serve(handler);
}
