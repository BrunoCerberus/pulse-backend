/**
 * Shared test utilities for Edge Function tests: Supabase env setup/restore,
 * fetch mocking, and the env-override wrapper. Endpoint-specific helpers
 * (response rows, URL capture) stay local to each test file.
 *
 * @module test-helpers
 */
import { clearCache } from "./memory-cache.ts";
import { clearInflight } from "./inflight.ts";
import { resetEnvImpl, resetFetchImpl } from "./supabase-proxy.ts";

export const TEST_SUPABASE_URL = "https://test.supabase.co";
export const TEST_SUPABASE_ANON_KEY = "test-anon-key";
export const TEST_SUPABASE_SERVICE_ROLE_KEY = "test-service-key";

/** Env vars to capture/restore around a test that uses the anon path. */
export const ANON_ENV_NAMES = ["SUPABASE_URL", "SUPABASE_ANON_KEY"];

/** Env vars to capture/restore around a test that uses the service path. */
export const SERVICE_ENV_NAMES = [
  "SUPABASE_URL",
  "SUPABASE_SERVICE_ROLE_KEY",
];

/** Sets the test Supabase env (anon and service-role keys). */
export function setupEnv(): void {
  Deno.env.set("SUPABASE_URL", TEST_SUPABASE_URL);
  Deno.env.set("SUPABASE_ANON_KEY", TEST_SUPABASE_ANON_KEY);
  Deno.env.set("SUPABASE_SERVICE_ROLE_KEY", TEST_SUPABASE_SERVICE_ROLE_KEY);
}

/** Restores captured env values; undefined entries are deleted. */
export function restoreEnv(
  originals: Record<string, string | undefined>,
): void {
  for (const [k, v] of Object.entries(originals)) {
    if (v === undefined) Deno.env.delete(k);
    else Deno.env.set(k, v);
  }
}

/** Fetch stub returning `data` with `status`/`headers`. */
export function makeMockFetch(
  data: string,
  status = 200,
  headers?: Record<string, string>,
) {
  return (_input: string | URL | Request, _init?: RequestInit) =>
    Promise.resolve(new Response(data, { status, headers: headers ?? {} }));
}

/** Runs `fn` with overridden env vars, restoring the originals afterwards. */
export function withEnv(
  env: Record<string, string | undefined>,
  fn: () => void | Promise<void>,
): () => Promise<void> {
  return async () => {
    const originals: Record<string, string | undefined> = {};
    for (const k of Object.keys(env)) {
      originals[k] = Deno.env.get(k);
    }
    try {
      for (const [k, v] of Object.entries(env)) {
        if (v === undefined) Deno.env.delete(k);
        else Deno.env.set(k, v);
      }
      await fn();
    } finally {
      restoreEnv(originals);
    }
  };
}

/**
 * Runs one handler test in a clean environment: clears the in-memory cache and
 * inflight dedup map, sets the test Supabase env, captures/restores
 * `SUPABASE_URL` + the keys in `envNames`, and restores `globalThis.fetch`,
 * the fetch seam, and the env seam afterwards.
 */
export async function withSupabaseEnv(
  fn: () => void | Promise<void>,
  envNames: string[] = ANON_ENV_NAMES,
): Promise<void> {
  clearCache();
  clearInflight();
  const originals: Record<string, string | undefined> = {};
  for (const name of envNames) {
    originals[name] = Deno.env.get(name);
  }
  setupEnv();
  const originalFetch = globalThis.fetch;
  try {
    await fn();
  } finally {
    globalThis.fetch = originalFetch;
    resetFetchImpl();
    resetEnvImpl();
    restoreEnv(originals);
  }
}
