// k6 load test: simulates concurrent app users browsing the public API.
//
// Usage: BASE_URL=https://<ref>.supabase.co/functions/v1 k6 run scripts/load-test.js
// Optional: PEAK_USERS (default 1000), RAMP (default 30s), HOLD (default 1m).
//
// Production runs on the free tier (500K Edge Function invocations/month), and
// one user session is ~5 requests per ~10s, so the defaults cost ~40K invocations.
// Aborts as soon as more than 5% of requests fail.

import http from "k6/http";
import { check, sleep } from "k6";

const BASE = __ENV.BASE_URL;
if (!BASE) throw new Error("BASE_URL is required, e.g. https://<ref>.supabase.co/functions/v1");

const PEAK = Number(__ENV.PEAK_USERS || 1000);
const SEARCH_TERMS = ["climate", "election", "ai", "economia", "football", "apple", "market", "saude"];
const ENDPOINTS = ["api-categories", "api-sources", "api-articles", "api-search"];

export const options = {
  scenarios: {
    users: {
      executor: "ramping-vus",
      startVUs: 0,
      stages: [
        { duration: __ENV.RAMP || "30s", target: PEAK },
        { duration: __ENV.HOLD || "1m", target: PEAK },
        { duration: "15s", target: 0 },
      ],
      gracefulRampDown: "10s",
    },
  },
  thresholds: {
    http_req_failed: [{ threshold: "rate<0.05", abortOnFail: true, delayAbortEval: "10s" }],
    http_req_duration: ["p(95)<2000"],
    ...Object.fromEntries(ENDPOINTS.map((n) => [`http_req_duration{name:${n}}`, ["p(95)<2000"]])),
  },
};

const req = (path, name) => ["GET", `${BASE}/${path}`, null, { tags: { name } }];
const ok = (res) =>
  check(res, { "status 2xx": (r) => r.status >= 200 && r.status < 300 }) ||
  console.warn(`FAIL status=${res.status} error_code=${res.error_code} ${res.request.url.split("/").pop()}`);
const think = () => sleep(2 + Math.random() * 3);

export default function () {
  const launch = http.batch([
    req("api-categories", "api-categories"),
    req("api-sources", "api-sources"),
    req("api-articles?limit=20&order=published_at.desc", "api-articles"),
  ]);
  launch.forEach(ok);
  think();

  ok(http.get(`${BASE}/api-articles?limit=20&offset=20&order=published_at.desc`, { tags: { name: "api-articles" } }));
  think();

  const categories = launch[0].status === 200 ? launch[0].json() : [];
  if (categories.length > 0) {
    const slug = categories[Math.floor(Math.random() * categories.length)].slug;
    ok(http.get(`${BASE}/api-articles?category_slug=eq.${slug}&limit=20&order=published_at.desc`, {
      tags: { name: "api-articles" },
    }));
    think();
  }

  if (Math.random() < 0.2) {
    const q = SEARCH_TERMS[Math.floor(Math.random() * SEARCH_TERMS.length)];
    ok(http.get(`${BASE}/api-search?q=${q}&limit=20`, { tags: { name: "api-search" } }));
    think();
  }
}
