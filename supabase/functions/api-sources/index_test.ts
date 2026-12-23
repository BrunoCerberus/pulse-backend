import { assertEquals } from "@std/assert";
import { handler } from "./index.ts";
import { makeMockFetch, withSupabaseEnv } from "../_shared/test-helpers.ts";
import { clearCache } from "../_shared/memory-cache.ts";
import { setFetchImpl } from "../_shared/supabase-proxy.ts";

Deno.test("GET success with 1h cache", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    setFetchImpl((_input: string | URL | Request, _init?: RequestInit) => {
      return Promise.resolve(
        new Response('[{"id":"1","name":"BBC News","slug":"bbc-news"}]', {
          status: 200,
        }),
      );
    });

    const req = new Request("http://localhost/api-sources");
    const res = await handler(req);

    assertEquals(res.status, 200);
    assertEquals(
      res.headers.get("Cache-Control"),
      "public, max-age=3600",
    );
    assertEquals(res.headers.get("Content-Type"), "application/json");
  });
});

Deno.test("non-GET returns 405", async () => {
  clearCache();
  const req = new Request("http://localhost/api-sources", { method: "PUT" });
  const res = await handler(req);
  assertEquals(res.status, 405);
  const body = await res.json();
  assertEquals(body.error, "Method not allowed");
});

Deno.test("OPTIONS returns CORS 204", async () => {
  clearCache();
  const req = new Request("http://localhost/api-sources", {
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

    const req = new Request("http://localhost/api-sources");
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
        new Response('[{"id":"1","name":"BBC News","slug":"bbc-news"}]', {
          status: 200,
        }),
      );
    });

    const req1 = new Request("http://localhost/api-sources");
    const res1 = await handler(req1);
    assertEquals(res1.status, 200);
    assertEquals(fetchCount, 1);

    const req2 = new Request("http://localhost/api-sources");
    const res2 = await handler(req2);
    assertEquals(res2.status, 200);
    assertEquals(fetchCount, 1, "expected no additional fetch for cached response");
  });
});

Deno.test("junk query params do not inflate cache (canonical key)", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    let fetchCount = 0;
    setFetchImpl((_input: string | URL | Request, _init?: RequestInit) => {
      fetchCount++;
      // Non-empty body so the (cacheable) result is actually cached; the point
      // here is that junk params collapse to one canonical key, not skip-cache.
      return Promise.resolve(new Response('[{"id":"x"}]', { status: 200 }));
    });

    // Three requests with different junk params — same canonical request.
    await handler(new Request("http://localhost/api-sources?junk=a"));
    await handler(new Request("http://localhost/api-sources?junk=b"));
    await handler(new Request("http://localhost/api-sources?evil=c"));
    assertEquals(fetchCount, 1);
  });
});

Deno.test("empty result sets are not cached (eviction-thrash guard)", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    let fetchCount = 0;
    setFetchImpl((_input: string | URL | Request, _init?: RequestInit) => {
      fetchCount++;
      return Promise.resolve(new Response("[]", { status: 200 }));
    });

    // A non-matching filter returns []; it must NOT be cached, so a repeat
    // re-fetches rather than minting a permanent cache entry per junk value.
    await handler(new Request("http://localhost/api-sources?slug=eq.nope-1"));
    await handler(new Request("http://localhost/api-sources?slug=eq.nope-1"));
    assertEquals(fetchCount, 2);
  });
});

Deno.test("invalid filter values are dropped before the upstream query", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    let lastUrl = "";
    setFetchImpl((input: string | URL | Request, _init?: RequestInit) => {
      lastUrl = String(input);
      return Promise.resolve(new Response('[{"id":"x"}]', { status: 200 }));
    });

    // A non-UUID id and a non-boolean is_active must be dropped, not forwarded.
    await handler(
      new Request("http://localhost/api-sources?id=not.a.uuid&is_active=eq.maybe"),
    );
    assertEquals(lastUrl.includes("id="), false, "malformed id must be dropped");
    assertEquals(
      lastUrl.includes("is_active="),
      false,
      "malformed is_active must be dropped",
    );

    // A well-formed id is forwarded.
    await handler(
      new Request(
        "http://localhost/api-sources?id=eq.11111111-1111-1111-1111-111111111111",
      ),
    );
    assertEquals(lastUrl.includes("id=eq.11111111"), true, "valid id must be forwarded");
  });
});

Deno.test("client cannot override select via query param", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    let capturedUrl = "";
    setFetchImpl((input: string | URL | Request, _init?: RequestInit) => {
      capturedUrl = input.toString();
      return Promise.resolve(new Response("[]", { status: 200 }));
    });
    const req = new Request("http://localhost/api-sources?select=*");
    await handler(req);
    const select = new URL(capturedUrl).searchParams.get("select");
    assertEquals(
      select,
      "id,name,slug,website_url,logo_url,category_id,language,is_active",
    );
  });
});

Deno.test("oversized request URI returns 414", async () => {
  clearCache();
  const big = "x".repeat(5000);
  const req = new Request(`http://localhost/api-sources?slug=${big}`);
  const res = await handler(req);
  assertEquals(res.status, 414);
});

Deno.test("invalid language filter value is dropped", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    let capturedUrl = "";
    setFetchImpl((input: string | URL | Request, _init?: RequestInit) => {
      capturedUrl = input.toString();
      return Promise.resolve(new Response('[{"id":"x"}]', { status: 200 }));
    });
    await handler(
      new Request("http://localhost/api-sources?language=eq.english"),
    );
    assertEquals(
      new URL(capturedUrl).searchParams.has("language"),
      false,
      "malformed language must be dropped",
    );
  });
});

Deno.test("valid language filter value is forwarded", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    let capturedUrl = "";
    setFetchImpl((input: string | URL | Request, _init?: RequestInit) => {
      capturedUrl = input.toString();
      return Promise.resolve(new Response('[{"id":"x"}]', { status: 200 }));
    });
    await handler(
      new Request("http://localhost/api-sources?language=eq.pt"),
    );
    assertEquals(
      new URL(capturedUrl).searchParams.get("language"),
      "eq.pt",
    );
  });
});

Deno.test("non-200 upstream masks error body", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    setFetchImpl(makeMockFetch(
      '{"message":"column \\"secret\\" does not exist"}',
      400,
    ));
    const req = new Request("http://localhost/api-sources");
    const res = await handler(req);
    assertEquals(res.status, 400);
    const body = await res.json();
    assertEquals(body.error, "upstream error");
  });
});

Deno.test("upstream 502 returns status, not 200", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    // Legacy behavior: old code always returned status 200 even on upstream errors.
    // Verify the fix: actual upstream status is propagated.
    setFetchImpl(makeMockFetch("Service Unavailable", 502));
    const req = new Request("http://localhost/api-sources");
    const res = await handler(req);
    assertEquals(res.status, 502);
    const body = await res.json();
    assertEquals(body.error, "upstream error");
  });
});

Deno.test("206 forwards Content-Range and is not cached", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    let upstreamCalls = 0;
    setFetchImpl(() => {
      upstreamCalls++;
      return Promise.resolve(
        new Response('[{"id":"1","name":"BBC","slug":"bbc"}]', {
          status: 206,
          headers: { "Content-Range": "0-0/900" },
        }),
      );
    });
    const res = await handler(new Request("http://localhost/api-sources"));
    assertEquals(res.status, 206);
    assertEquals(res.headers.get("Content-Range"), "0-0/900");

    // A partial page must not be replayed from cache as a complete 200.
    const res2 = await handler(new Request("http://localhost/api-sources"));
    assertEquals(res2.status, 206);
    assertEquals(upstreamCalls, 2);
  });
});

Deno.test("masked error response carries no Content-Range", async () => {
  clearCache();
  await withSupabaseEnv(async () => {
    setFetchImpl(() =>
      Promise.resolve(
        new Response('{"message":"boom"}', {
          status: 500,
          headers: { "Content-Range": "0-0/900" },
        }),
      )
    );
    const res = await handler(new Request("http://localhost/api-sources"));
    assertEquals(res.status, 500);
    assertEquals((await res.json()).error, "upstream error");
    // The body no longer contains those rows, so the range must not survive.
    assertEquals(res.headers.get("Content-Range"), null);
  });
});
