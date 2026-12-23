import { assertEquals } from "@std/assert";
import { handler } from "./index.ts";
import { withSupabaseEnv } from "../_shared/test-helpers.ts";
import { clearCache } from "../_shared/memory-cache.ts";
import { setFetchImpl } from "../_shared/supabase-proxy.ts";

Deno.test("GET success with 24h cache", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    setFetchImpl((_input: string | URL | Request, _init?: RequestInit) => {
      return Promise.resolve(
        new Response('[{"id":"1","name":"Technology","slug":"technology"}]', {
          status: 200,
        }),
      );
    });

    const req = new Request("http://localhost/api-categories");
    const res = await handler(req);

    assertEquals(res.status, 200);
    assertEquals(
      res.headers.get("Cache-Control"),
      "public, max-age=86400",
    );
    assertEquals(res.headers.get("Content-Type"), "application/json");
  });
});

Deno.test("non-GET returns 405", async () => {
  clearCache();
  const req = new Request("http://localhost/api-categories", {
    method: "POST",
  });
  const res = await handler(req);
  assertEquals(res.status, 405);
  const body = await res.json();
  assertEquals(body.error, "Method not allowed");
});

Deno.test("OPTIONS returns CORS 204", async () => {
  clearCache();
  const req = new Request("http://localhost/api-categories", {
    method: "OPTIONS",
  });
  const res = await handler(req);
  assertEquals(res.status, 204);
  assertEquals(res.headers.get("Access-Control-Allow-Origin"), "*");
});

Deno.test("error returns 500", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    setFetchImpl((_input: string | URL | Request, _init?: RequestInit) => {
      return Promise.reject(new Error("network error"));
    });

    const req = new Request("http://localhost/api-categories");
    const res = await handler(req);

    assertEquals(res.status, 500);
    const body = await res.json();
    assertEquals(body.error, "Internal server error");
  });
});

Deno.test("serves from cache on second request", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    let fetchCount = 0;
    setFetchImpl((_input: string | URL | Request, _init?: RequestInit) => {
      fetchCount++;
      return Promise.resolve(
        new Response('[{"id":"1","name":"Technology","slug":"technology"}]', {
          status: 200,
        }),
      );
    });

    const req1 = new Request("http://localhost/api-categories");
    const res1 = await handler(req1);
    assertEquals(res1.status, 200);
    assertEquals(fetchCount, 1);

    const req2 = new Request("http://localhost/api-categories");
    const res2 = await handler(req2);
    assertEquals(res2.status, 200);
    assertEquals(fetchCount, 1, "expected no additional fetch for cached response");
  });
});

Deno.test("oversized request URI returns 414", async () => {
  clearCache();
  const big = "x".repeat(5000);
  const req = new Request(`http://localhost/api-categories?id=${big}`);
  const res = await handler(req);
  assertEquals(res.status, 414);
});

Deno.test("upstream error is masked and the real status is reported", async () => {
  await withSupabaseEnv(async () => {
    clearCache();
    setFetchImpl(() =>
      Promise.resolve(
        new Response('{"message":"column "x" does not exist","code":"42703"}', { status: 400 }),
      )
    );
    const res = await handler(new Request("http://localhost/api-categories?nocache=mask"));
    assertEquals(res.status, 400);
    const body = await res.json();
    assertEquals(body.error, "upstream error");
    assertEquals(body.code, undefined);
  });
});

Deno.test("206 forwards Content-Range and is not cached", async () => {
  await withSupabaseEnv(async () => {
    let upstreamCalls = 0;
    clearCache();
    setFetchImpl(() => {
      upstreamCalls++;
      return Promise.resolve(
        new Response('[{"id":"1","name":"World","slug":"world"}]', {
          status: 206,
          headers: { "Content-Range": "0-0/42" },
        }),
      );
    });
    const res = await handler(new Request("http://localhost/api-categories?limit=1"));
    assertEquals(res.status, 206);
    assertEquals(res.headers.get("Content-Range"), "0-0/42");

    // A partial page must not be replayed from cache as a complete 200.
    const res2 = await handler(new Request("http://localhost/api-categories?limit=1"));
    assertEquals(res2.status, 206);
    assertEquals(upstreamCalls, 2);
  });
});
