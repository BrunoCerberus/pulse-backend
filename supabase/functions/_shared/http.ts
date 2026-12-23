/**
 * Shared JSON response helpers for Edge Function handlers.
 *
 * Centralizes the response shapes every endpoint must produce so a change to
 * the error contract (status code, body, CORS headers) happens in one place
 * instead of being copy-pasted across every handler.
 *
 * @module http
 */
import { corsHeaders } from "./cors.ts";

/**
 * Headers for a JSON response: CORS plus any caller-supplied extras, with
 * Content-Type always set last so a caller cannot accidentally override it.
 */
export function corsJsonHeaders(
  ...extra: Array<Record<string, string>>
): Record<string, string> {
  const merged: Record<string, string> = { ...corsHeaders };
  for (const headers of extra) Object.assign(merged, headers);
  merged["Content-Type"] = "application/json";
  return merged;
}

/** A JSON error response with the standard `{ error }` body. */
export function jsonError(
  status: number,
  message: string,
  baseHeaders: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify({ error: message }), {
    status,
    headers: { ...baseHeaders, "Content-Type": "application/json" },
  });
}

/** A JSON response with caller-controlled status and headers. */
export function jsonResponse(
  data: string,
  status: number,
  headers: Record<string, string>,
): Response {
  return new Response(data, { status, headers });
}

/** 405 response for a non-allowed method, or null when allowed. */
export function methodGuard(req: Request, allowed = "GET"): Response | null {
  if (req.method !== allowed) {
    return jsonError(405, "Method not allowed", corsHeaders);
  }
  return null;
}
