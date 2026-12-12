import { assert, assertEquals, assertStringIncludes } from "@std/assert";
import { handler, MAX_QUERY_LEN } from "./index.ts";

function setupEnv() {
  Deno.env.set("SUPABASE_URL", "https://test.supabase.co");
  Deno.env.set("SUPABASE_ANON_KEY", "test-anon-key");
}

function tearDownEnv(origUrl?: string, origKey?: string) {
  if (origUrl) Deno.env.set("SUPABASE_URL", origUrl);
  else Deno.env.delete("SUPABASE_URL");
  if (origKey) Deno.env.set("SUPABASE_ANON_KEY", origKey);
  else Deno.env.delete("SUPABASE_ANON_KEY");
}

Deno.test("GET with query returns results", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  try {
    setupEnv();
    globalThis.fetch = (_input: string | URL | Request, _init?: RequestInit) =>
      Promise.resolve(
        new Response('[{"id":"1","title":"Match"}]', { status: 200 }),
      );
    const req = new Request("http://localhost/api-search?q=test&limit=10");
    const res = await handler(req);
    assertEquals(res.status, 200);
    assertStringIncludes(res.headers.get("Cache-Control") ?? "", "max-age=60");
    const body = await res.json();
    assertEquals(body.length, 1);
    assertEquals(body[0].title, "Match");
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("empty query returns empty array without hitting upstream", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let fetchCalled = false;
  try {
    setupEnv();
    globalThis.fetch = (_input: string | URL | Request, _init?: RequestInit) => {
      fetchCalled = true;
      return Promise.resolve(new Response("[]", { status: 200 }));
    };
    const req = new Request("http://localhost/api-search?q=");
    const res = await handler(req);
    assertEquals(res.status, 200);
    assertEquals(await res.json(), []);
    assertEquals(fetchCalled, false);
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("oversized query (> MAX_QUERY_LEN) returns empty array without upstream call", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let fetchCalled = false;
  try {
    setupEnv();
    globalThis.fetch = (_input: string | URL | Request, _init?: RequestInit) => {
      fetchCalled = true;
      return Promise.resolve(new Response("[]", { status: 200 }));
    };
    const huge = "a".repeat(MAX_QUERY_LEN + 1);
    const req = new Request(`http://localhost/api-search?q=${huge}`);
    const res = await handler(req);
    assertEquals(res.status, 200);
    assertEquals(await res.json(), []);
    assertEquals(fetchCalled, false);
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("limit capped at 100", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let capturedBody: string | undefined;
  try {
    setupEnv();
    globalThis.fetch = async (
      input: string | URL | Request,
      init?: RequestInit,
    ) => {
      if (init?.body) capturedBody = init.body as string;
      else if (input instanceof Request) capturedBody = await input.text();
      return new Response("[]", { status: 200 });
    };
    const req = new Request("http://localhost/api-search?q=test&limit=500");
    await handler(req);
    assertEquals(JSON.parse(capturedBody!).result_limit, 100);
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("limit clamped to MIN (1)", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let capturedBody: string | undefined;
  try {
    setupEnv();
    globalThis.fetch = async (
      input: string | URL | Request,
      init?: RequestInit,
    ) => {
      if (init?.body) capturedBody = init.body as string;
      else if (input instanceof Request) capturedBody = await input.text();
      return new Response("[]", { status: 200 });
    };
    const req = new Request("http://localhost/api-search?q=test&limit=-5");
    await handler(req);
    assertEquals(JSON.parse(capturedBody!).result_limit, 1);
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("NaN limit falls back to default 20", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let capturedBody: string | undefined;
  try {
    setupEnv();
    globalThis.fetch = async (
      input: string | URL | Request,
      init?: RequestInit,
    ) => {
      if (init?.body) capturedBody = init.body as string;
      else if (input instanceof Request) capturedBody = await input.text();
      return new Response("[]", { status: 200 });
    };
    const req = new Request("http://localhost/api-search?q=test&limit=abc");
    await handler(req);
    assertEquals(JSON.parse(capturedBody!).result_limit, 20);
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("non-GET returns 405", async () => {
  const req = new Request("http://localhost/api-search", { method: "POST" });
  const res = await handler(req);
  assertEquals(res.status, 405);
  const body = await res.json();
  assertEquals(body.error, "Method not allowed");
});

Deno.test("OPTIONS returns CORS 204", async () => {
  const req = new Request("http://localhost/api-search", { method: "OPTIONS" });
  const res = await handler(req);
  assertEquals(res.status, 204);
  assertEquals(res.headers.get("Access-Control-Allow-Origin"), "*");
});

Deno.test("missing env returns 500", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  try {
    Deno.env.delete("SUPABASE_URL");
    Deno.env.delete("SUPABASE_ANON_KEY");
    const req = new Request("http://localhost/api-search?q=test");
    const res = await handler(req);
    assertEquals(res.status, 500);
    const body = await res.json();
    assertEquals(body.error, "Internal server error");
  } finally {
    if (originalUrl) Deno.env.set("SUPABASE_URL", originalUrl);
    if (originalKey) Deno.env.set("SUPABASE_ANON_KEY", originalKey);
  }
});

Deno.test("valid language is forwarded to the RPC", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let capturedBody: string | undefined;
  try {
    setupEnv();
    globalThis.fetch = async (
      input: string | URL | Request,
      init?: RequestInit,
    ) => {
      if (init?.body) capturedBody = init.body as string;
      else if (input instanceof Request) capturedBody = await input.text();
      return new Response("[]", { status: 200 });
    };
    const req = new Request("http://localhost/api-search?q=test&language=pt");
    await handler(req);
    assertEquals(JSON.parse(capturedBody!).search_language, "pt");
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("malformed language falls back to all languages", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let capturedBody: string | undefined;
  try {
    setupEnv();
    globalThis.fetch = async (
      input: string | URL | Request,
      init?: RequestInit,
    ) => {
      if (init?.body) capturedBody = init.body as string;
      else if (input instanceof Request) capturedBody = await input.text();
      return new Response("[]", { status: 200 });
    };
    const req = new Request("http://localhost/api-search?q=test&language=pt-BR");
    await handler(req);
    assertEquals(JSON.parse(capturedBody!).search_language, null);
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("offset is forwarded and negatives clamp to 0", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let capturedBody: string | undefined;
  const capture = async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    if (init?.body) capturedBody = init.body as string;
    else if (input instanceof Request) capturedBody = await input.text();
    return new Response("[]", { status: 200 });
  };
  try {
    setupEnv();
    globalThis.fetch = capture;
    await handler(new Request("http://localhost/api-search?q=test&offset=40"));
    assertEquals(JSON.parse(capturedBody!).result_offset, 40);

    await handler(new Request("http://localhost/api-search?q=test&offset=-5"));
    assertEquals(JSON.parse(capturedBody!).result_offset, 0);

    await handler(new Request("http://localhost/api-search?q=test"));
    assertEquals(JSON.parse(capturedBody!).result_offset, 0);
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("offset at MAX_OFFSET is forwarded; past cap returns empty page without upstream call", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let capturedBody: string | undefined;
  let fetchCalled = false;
  const capture = async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    fetchCalled = true;
    capturedBody = undefined;
    if (init?.body) capturedBody = init.body as string;
    else if (input instanceof Request) capturedBody = await input.text();
    return new Response("[]", { status: 200 });
  };
  try {
    setupEnv();
    globalThis.fetch = capture;

    // Exactly at the cap: forwarded to the RPC (SQL clamps OFFSET to the
    // same value).
    await handler(new Request("http://localhost/api-search?q=test&offset=10000"));
    assertEquals(JSON.parse(capturedBody!).result_offset, 10000);

    // Past the cap: end of results. No fetch, no SQLSTATE 22003 path, and no
    // replay of rows 10000-10019.
    fetchCalled = false;
    await handler(new Request("http://localhost/api-search?q=test&offset=10020"));
    assertEquals(fetchCalled, false);

    fetchCalled = false;
    const res = await handler(
      new Request("http://localhost/api-search?q=test&offset=3000000000"),
    );
    assertEquals(fetchCalled, false);
    assertEquals(res.status, 200);
    assertEquals(await res.json(), []);
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("upstream error body is masked, status preserved, response not cached", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  let cancelled = false;
  const leakyBody = new ReadableStream({
    start(controller) {
      controller.enqueue(new TextEncoder().encode("PostgREST body"));
      controller.close();
    },
    cancel() {
      cancelled = true;
    },
  });
  try {
    setupEnv();
    globalThis.fetch = () =>
      Promise.resolve(
        new Response(leakyBody, {
          status: 400,
        }),
      );
    const res = await handler(
      new Request("http://localhost/api-search?q=test"),
    );
    assertEquals(res.status, 400);
    const body = await res.json();
    assertEquals(body.error, "upstream error");
    assert(!JSON.stringify(body).includes("22003"));
    assert(!JSON.stringify(body).includes("integer out of range"));
    // The unread upstream body must be released, not left pending.
    assert(cancelled);
    // Like the other endpoints: errors carry no Cache-Control.
    assertEquals(res.headers.get("Cache-Control"), null);
    assertEquals(res.headers.get("Access-Control-Allow-Origin"), "*");
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});

Deno.test("upstream 500 is masked with a generic body", async () => {
  const originalUrl = Deno.env.get("SUPABASE_URL");
  const originalKey = Deno.env.get("SUPABASE_ANON_KEY");
  const originalFetch = globalThis.fetch;
  try {
    setupEnv();
    globalThis.fetch = () =>
      Promise.resolve(
        new Response("PostgREST error: relation does not exist", { status: 500 }),
      );
    const res = await handler(new Request("http://localhost/api-search?q=test"));
    assertEquals(res.status, 500);
    assertEquals((await res.json()).error, "upstream error");
  } finally {
    globalThis.fetch = originalFetch;
    tearDownEnv(originalUrl, originalKey);
  }
});
