# Threat Model

This is the authoritative threat model for Pulse Backend. It follows
[Shostack's four questions](https://shostack.org/resources/threat-modeling):
*what are we building, what can go wrong, what are we doing about it,* and
*did we do a good job.* It is committed to the repo and updated as the code
changes — when you add an entry point, a dependency, or a privileged code path,
update the relevant section here in the same PR.

It complements, and does not replace:

- [`SECURITY.md`](SECURITY.md) — vulnerability disclosure policy + triage rubric.
- [`docs/privacy.md`](docs/privacy.md) and the LGPD/GDPR/CCPA conformance docs —
  the data-protection posture (no end-user PII).
- [`PATCHING.md`](PATCHING.md) — how a confirmed finding gets fixed.

> **For automated reviewers (Claude Code and the security-review action):** treat
> every RSS feed, article page, and enclosure as **hostile, attacker-controlled
> input**. The 136 configured publishers are not trusted. Pay special attention
> to changes touching the SSRF-aware transport, the parser's input limits and
> sanitizers, the Edge Function request guards, and the Supabase
> `SECURITY DEFINER` / RLS / GRANT boundary. Do not treat this as a checklist —
> it is context for where the risk concentrates.

---

## 1. What are we building?

Pulse Backend is a self-hosted news-aggregation backend with no end-user
accounts. The data flow is one-directional:

```
                  ┌─────────────────── TRUST BOUNDARY ───────────────────┐
                  │  136 external RSS publishers (UNTRUSTED)              │
                  └───────────────────────┬──────────────────────────────┘
                                          │ RSS/Atom XML, article HTML,
                                          │ og:image HTML, media enclosures
                                          ▼
   GitHub Actions (scheduled) ──▶  Go RSS worker (rss-worker/)
                                   ├─ fetch via SSRF-aware transport
                                   ├─ parse (gofeed) + sanitize + cap
                                   ├─ enrich: og:image, full content
                                   └─ batch insert (service-role key)
                                          │
                  ┌─────────────────── TRUST BOUNDARY ───────────────────┐
                  │  Supabase / PostgreSQL                                │
                  │  RLS + column grants + SECURITY DEFINER functions     │
                  └───────────────────────┬──────────────────────────────┘
                                          │ anon-key reads through views
                                          ▼
                           Edge Functions (caching proxy, public)
                                          │ public, read-only HTTP
                                          ▼
                                   Pulse iOS app  (UNTRUSTED clients)
```

**Components:** the Go worker (`rss-worker/`), the PostgreSQL schema
(`supabase/migrations/`), the Deno/TypeScript Edge Functions
(`supabase/functions/`), and the GitHub Actions automation (`.github/workflows/`).

### Entry points (where untrusted data crosses a boundary)

| # | Entry point | Untrusted input | Reached by |
|---|-------------|-----------------|------------|
| E1 | RSS/Atom feed fetch | Feed XML body, HTTP redirect targets, response headers (ETag/Last-Modified) | `parser.ParseFeed` via the rate-limited SSRF-aware client |
| E2 | og:image enrichment | Article-page HTML `<head>`, the `og:image`/`twitter:image` URL | `parser` og:image extractor |
| E3 | Full-content enrichment | Article-page HTML body | `parser` content extractor (go-readability) |
| E4 | Media enclosures | Enclosure URL, MIME type, iTunes duration string | `itemToArticle` media extraction |
| E5 | Public Edge API | Query string + headers on `/api-articles`, `/api-search`, `/api-sources`, `/api-categories`, `/api-health`, `/api-source-health` | iOS app / any internet client |
| E6 | Supabase REST (anon key) | PostgREST query params, `.textSearch` against `articles_with_source` | iOS app / any internet client |
| E7 | CI / supply chain | Dependency updates, third-party GitHub Actions, fork-PR diffs/titles | Dependabot, contributors |

### Assets (what an attacker would want)

- **A1 — `SUPABASE_SERVICE_ROLE_KEY`** (full DB write). Lives only in GitHub
  Actions secrets and the worker's process env. **Highest-value asset.**
- **A2 — Database integrity.** `articles`, `sources` (incl. circuit-breaker
  state), `categories`, `fetch_logs`. No PII, but corruption/poisoning degrades
  the product and could push malicious URLs to iOS clients.
- **A3 — `CLAUDE_CODE_OAUTH_TOKEN` / `CLAUDE_API_KEY`** (CI review bots).
- **A4 — Availability** of the worker and the Edge API (free-tier quotas:
  Supabase DB size, GitHub Actions minutes).
- **A5 — Deploy credentials** (`SUPABASE_ACCESS_TOKEN`, `SUPABASE_PROJECT_REF`,
  `SUPABASE_DB_PASSWORD`) — scoped to the `production` GitHub Environment.

### Trust boundaries (what is trusted vs. not)

1. **Publisher content (E1–E4) is untrusted.** A feed can be hostile or a
   trusted publisher can be compromised. Everything ingested is adversarial.
2. **The public Edge API and anon-key DB surface (E5–E6) are untrusted
   callers.** Reads only; no caller is authenticated as a person.
3. **`anon` / `authenticated` Postgres roles are untrusted; `service_role` is
   trusted.** This is the load-bearing privilege boundary, enforced by
   GRANT/REVOKE + RLS, with `SECURITY DEFINER` + a JWT-claim caller gate as
   defence in depth.
4. **CI secrets are trusted; fork-PR contributions are not.** Fork PRs carry
   attacker-controlled diffs/titles/bodies and must never receive write-scoped
   tokens or run prompt-injection-susceptible bots.
5. **Supabase and GitHub are trusted subprocessors** (see `docs/ropa.md`).

---

## 2. What can go wrong?

Threats are organized by the entry point they exploit. The right-hand column
points to the mitigating control (see §3). "Cluster" tags group threats into
the vulnerability classes worth targeting during discovery.

### Against the worker's ingestion path (E1–E4)

| Threat | Cluster | Mitigation |
|--------|---------|------------|
| Feed/redirect points at `localhost`/RFC-1918/link-local/cloud-metadata to reach internal services (SSRF) | **SSRF** | C-SSRF |
| Hostile DNS rebinds between validation and connect (TOCTOU) | **SSRF** | C-SSRF |
| og:image URL coerces iOS clients to probe internal addresses | **SSRF** | C-OGIMG |
| Stored URL host the guard reads as public but the client parses as internal (`10.0.0.1.`, fullwidth digits, `localhost`, zone IDs) | **SSRF** | C-URLSAFE |
| Multi-gigabyte feed / page body exhausts worker memory (DoS) | **DoS** | C-LIMITS |
| One feed's item count / text volume fills the DB past the free-tier quota (project-wide outage) | **DoS** | C-LIMITS |
| Megabyte-sized ETag / Last-Modified header bloats the sources row and is resent on every fetch | **DoS** | C-LIMITS |
| Feed-supplied MIME type smuggles CRLF / extra headers | **Injection** | C-SANITIZE |
| Oversized/overflowing media duration corrupts numeric fields | **DoS** | C-SANITIZE |
| Control / bidi-override codepoints spoof rendering on iOS | **Injection** | C-SANITIZE |
| Malformed UTF-8 desyncs case-folded tag offsets → `<script>` body leaks or parse panics | **Injection**, **DoS** | C-SANITIZE, C-FUZZ |
| `javascript:`/`data:`/`file:` URLs propagate to clients | **Injection** | C-URLSAFE |
| Query-reorder / fragment tricks bypass dedup → duplicate flooding | **DoS** | C-CANON |
| Far-future `published_at` pins an article to the top forever | **Logic** | C-CLAMP |
| One hostile feed hammers a publisher through us (amplification) | **DoS** | C-RATELIMIT |
| Dead/hostile feed wastes every fetch cycle | **Availability** | C-CIRCUIT |

### Against the database (E5–E6, and the worker's writes)

| Threat | Cluster | Mitigation |
|--------|---------|------------|
| `anon` reads columns it should not see (`url_hash`, backfill state) | **Data exposure** | C-GRANT, C-VIEW |
| An anonymous Edge Function that reads as service_role hands back what anon was revoked from (DB size, the quota-timing signal) | **Data exposure** | C-VIEW |
| `search_path` hijack redirects a built-in inside a `SECURITY DEFINER` fn | **Privilege escalation** | C-DEFINER |
| `anon`/`authenticated` invokes a privileged write function | **Privilege escalation** | C-GRANT, C-CALLERGATE |
| Unbounded / pathological search query exhausts the DB (DoS) | **DoS** | C-SEARCHCAP |
| `SETOF articles` projection leaks future columns automatically | **Data exposure** | C-VIEW |
| Oversized batch RPC array amplifies per-call work | **DoS** | C-BATCHCAP |

### Against CI & supply chain (E7)

| Threat | Cluster | Mitigation |
|--------|---------|------------|
| Fork PR coerces a review bot into auto-approving via prompt injection | **Supply chain** | C-FORKGATE |
| Mutable action ref (`@main`) is repointed to malicious code | **Supply chain** | C-PIN |
| Over-broad workflow token is abused after a step is compromised | **Supply chain** | C-LEASTPRIV |
| Job token left in `.git/config` is read by a later step or by code it runs | **Supply chain** | C-NOCRED |
| A new workflow reintroduces template injection or an unpinned action | **Supply chain** | C-WFLINT |
| A vulnerable transitive dependency ships to production | **Supply chain** | C-DEPSCAN |
| A leaked secret lands in git history | **Secret exposure** | C-SECRETSCAN |
| A PR silently introduces PII processing | **Privacy** | C-CONFORMANCE |

### Clustered past vulnerability classes (from git history)

These have actually been found and fixed here, so discovery should keep
revisiting them — they are this codebase's recurring shapes:

- **SSRF / DNS-rebinding** — hardened in `internal/httputil` (resolve-once,
  dial-the-literal, redirect re-validation).
- **`SECURITY DEFINER` `search_path` escalation** — migration 027 rebuilt all
  five write functions with `SET search_path = ''` + fully-qualified refs.
- **Dead caller-gate (`CURRENT_USER` vs `SESSION_USER`)** — migration 033
  replaced an ineffective check with the working `request.jwt.claims` pattern.
- **Column leakage through a view** (`url_hash`) — migration 027 switched
  `articles_with_source` to an explicit projection and column-level grants.
- **Over-broad initial RLS** — migration 005 dropped anon write policies.
- **Parser abuse** — feed-supplied MIME CRLF, length/overflow, bidi/control
  codepoints; capped and sanitized in the parser.
- **Dependency CVEs** — e.g. the `golang.org/x/net` bumps caught by
  govulncheck/Dependabot.

---

## 3. What are we doing about it?

Each control is referenced by the tag used above. Locations name the file/symbol
rather than line numbers so this stays accurate as code moves.

### Worker / ingestion controls

- **C-SSRF** — `internal/httputil/transport.go`: `SafeTransport`'s
  `SecureDialContext` resolves the host once, rejects loopback / RFC-1918 /
  link-local (169.254/16) / multicast / unspecified IPs via `IsForbiddenIP`,
  then dials the resolved literal so DNS can't rebind. `IsForbiddenIP` also
  denies an explicit `forbiddenCIDRs` list the stdlib classifiers miss: the
  `0.0.0.0/8` "this host" block (whose `0.0.0.1` routes to localhost on Linux —
  `IsUnspecified()` only matches the single `0.0.0.0`), CGNAT (100.64/10), the
  NAT64 / 6to4 / Teredo IPv4↔IPv6 translation prefixes (which could otherwise
  wrap 169.254.169.254), the deprecated IPv4-compatible block (`::/96`, which
  wraps a v4 the way `::ffff:` does but isn't unwrapped by `Unmap`) and
  site-local block (`fec0::/10`), 6to4 relay anycast (192.88.99/24), reserved
  Class-E + limited-broadcast (240/4), benchmarking / documentation space,
  IETF protocol assignments (192.0.0.0/24), and
  Azure's WireServer (`168.63.129.16`): a public-looking address that answers
  only from inside an Azure VM, which is what a GitHub-hosted runner is.
  `ValidateSSRFTarget` pre-flights scheme + host. Redirects are re-validated.
- **C-OGIMG** — `internal/parser/ogimage.go`: `isAcceptableOGImage` delegates to
  the unified storage guard (`isSafeMediaURL` → `isSafeArticleURL`), so an
  og:image URL is rejected before storage if it has a non-`http(s)` scheme,
  empty host, control/bidi runes, userinfo, or a forbidden / obfuscated IP-literal
  host; the fetch itself also uses `SafeTransport`.
- **C-LIMITS** — body caps via `io.LimitReader`: feed body `MaxFeedBodyBytes`
  (50 MB), content extraction (5 MB), og:image `<head>` (100 KB); per-field rune
  caps (title 500 / summary 4096 / content 200K / author 200 / URL 2048). The
  content extractor also bounds go-readability's node count
  (`MaxElemsToParse = 100K`) so a pathological DOM can't pin a worker on the
  super-linear scoring passes within the byte cap. Per feed per fetch,
  `ParseFeed` keeps at most `MaxArticlesPerFeed` (100) articles — the newest
  by date, so oldest-first feeds still ingest new items — *before* enrichment,
  which also bounds the og:image / content fetches a feed can trigger, then
  `fitByteBudget` holds the feed's stored text to `MaxFeedBytes` (2 MB),
  newest-first, storing older items without content when that fits the
  remaining budget and dropping them when it does not. A per-source
  `sources.max_content_length` (migration 030) can only tighten the global
  content cap: `EffectiveContentCap` clamps it to MIN(per-source, global),
  so a misconfigured large value cannot escape the ceiling. The body cap bounds worker *memory*, not rows: without these, one
  50 MB feed of tiny items inserts hundreds of thousands of rows in a run. The
  content backfill (`runContentBackfill`) applies the same per-source budget,
  so serving short pages at fetch time and huge ones at backfill time can't
  route around it. The ETag / Last-Modified validators `ParseFeed` persists
  to the source's row (and resends as `If-None-Match` / `If-Modified-Since`)
  are dropped past `MaxValidatorLen` (1 KB); Go's client otherwise admits up
  to 10 MB of response headers. A stored validator over the cap is neither
  resent nor echoed back on a 304, so the next successful fetch clears it.
- **C-SANITIZE** — `internal/parser/parser.go`: `sanitizeText` strips C0/C1
  control + bidi-override codepoints; `sanitizeMIMEType` enforces a tight MIME
  regex (no CRLF); `parseDuration` bounds each part before combining (so the
  `hours*3600` multiply can't wrap to a bogus positive value) and `parseSafeInt`
  guards per-part overflow; duration capped at 24 h. `cleanHTML` →
  `removeTagWithContent` drops `<script>`/`<style>` blocks *with their
  contents*, matching tag names with `asciiIndexFold` — an ASCII-only,
  same-string scan. It must not locate tags in a `strings.ToLower` copy and
  then slice the original with those offsets: `ToLower` does not preserve byte
  length (invalid UTF-8 → U+FFFD is 1→3 bytes; U+023A/U+023E lowercase 2→3),
  so the two byte-spaces desync. That desync was a live bug — a feed carrying
  malformed UTF-8 before a `<style`/`<script` token either panicked the parse
  (slice bounds out of range) or let the tag body leak into article text.
  ASCII-only folding is also the correct tag-name rule: U+212A KELVIN SIGN must
  not fold into the `k` of a tag.
- **C-URLSAFE** — `isSafeArticleURL` is the single storage guard shared by all
  four publisher-URL sinks (article link, thumbnail, media via `isSafeMediaURL`,
  og:image via `isAcceptableOGImage`); the `maxURLLen` (2048) cap lives at the
  sinks, not in the guard itself: `isSafeMediaURL` adds it for media /
  thumbnail / og:image URLs, and `itemToArticle` length-checks the article
  link after canonicalization. It rejects non-`http(s)` schemes, empty
  hosts, control / bidi-override codepoints (`urlHasUnsafeRune`), **invalid
  UTF-8** (storage's JSON encoding would rewrite it to U+FFFD, so the guard
  would judge a different string from the one served, and x/net/idna's handling
  of it varies by Go version), **embedded userinfo** (`trusted.com@evil/` phishing spoof), and **any
  forbidden or obfuscated IP-literal host** — `hostIsForbiddenIPLiteral` runs
  `IsForbiddenIP` on canonical literals and decodes inet_aton decimal/hex/octal
  forms (`2852039166`, `0x7f000001`) that `net.ParseIP` misses but iOS
  `getaddrinfo` resolves, so a stored URL can't coerce a client into an internal
  probe. Hosts are judged **as the client parses them**
  (`hostIsUnsafeForClient` → `clientHost`): WHATWG/UTS #46 mapping (WebKit's
  parser — fullwidth digits and ideographic full stops become ASCII), one
  trailing root dot dropped (`169.254.169.254.`), zone-scoped / malformed
  bracket literals refused, and names public DNS can never answer refused
  (`isLocalOnlyName`: dotless names, `localhost`/`*.localhost`, `*.local`,
  `*.home.arpa`, `*.internal`). Checking the raw string let every one of those
  reach an internal address once iOS parsed it. (The worker's own fetch is
  guarded at the dial layer; this guards the value that is *served to iOS*.)
- **C-CANON** — `canonicalizeURL` drops the fragment, lowercases scheme/host,
  and sorts query parameters before SHA-256 hashing, so dedup can't be bypassed.
  Sorting splits the raw query on `&` only (not the lossy `url.Values` round-trip,
  which since Go 1.17 discards the whole query on a `;` — collapsing distinct
  articles to one `url_hash`).
- **C-CLAMP** — `clampPublishedDate` bounds `published_at` to `[now-10y, now+1h]`.
- **C-RATELIMIT** - `RateLimitingTransport` applies a per-host token bucket
  (default 2 rps / burst 5) to all user-content clients. One bucket per host
  **per fetch type** (feed, og:image, content): each fetcher builds its own
  limiter, so a slow queue for one type (e.g. og:image waiting on a publisher)
  never delays feed or content requests on the same host, and the bounded
  og:image client timeout is not consumed waiting for a token. The per-type
  budgets together still bound the total request rate against a single publisher.
  A wait the request deadline cannot satisfy is refused before any request is
  sent and surfaces as `ErrRateWait`; the worker classifies it as transient, so
  no backfill attempt is charged for a request that never left.
- **C-CIRCUIT** — per-source circuit breaker (`consecutive_failures`,
  `circuit_open_until`, exponential backoff capped at 24 h); open-circuit sources
  are excluded at the DB query layer.
  Errors collected after the run itself was cancelled or timed out are not
  counted, so a cut-off run cannot open the circuit of a healthy source.

### Database controls

- **C-GRANT** — column-level `GRANT SELECT` on `articles` exposes only the safe
  subset to `anon`/`authenticated`; `url_hash` and backfill state are
  service-role only. The same pattern restricts `sources` to its public set —
  operational / circuit-breaker columns are service-role only (migration 034).
  `fetch_logs` is fully revoked from anon.
- **C-VIEW** — `articles_with_source` is an explicit projection with
  `security_invoker=on`; `source_health` is revoked from anon (migration 027).
  `api-source-health` reads that view as service_role for any caller, so it
  returns only the fleet summary and per-source rows, never the DB size 027
  also revoked: that number tells an attacker filling the database how close
  the quota is. The watchdog reads it itself through the service-role-only
  `get_db_size_bytes` RPC, and its public Actions logs show only a status,
  never the size.
- **C-DEFINER** — every `SECURITY DEFINER` function pins `SET search_path = ''`
  with fully-qualified references (migration 027).
- **C-CALLERGATE** - all eight SECURITY DEFINER write functions (the five from
  027/033, the `prune_old_image_urls` / `prune_old_content` pair from 031/032,
  and `stamp_backfill_cooldown` from 040) check
  `request.jwt.claims->>'role'` for `service_role` (or a direct `postgres`
  session) - defence in depth behind the GRANT boundary.
- **C-SEARCHCAP** - `search_articles` rejects NULL, empty, and >200-char queries,
  runs under `statement_timeout = '3s'` with an explicit projection, and clamps
  `result_offset` to `[0, 10000]` (migration 039; offsets past the cap yield an
  empty page, not a replay of page 10000-10019). `api-search` mirrors the cap in
  `parseOffset` and answers past-cap offsets with the same empty page without a
  DB round-trip. Whitespace trimming (and the whitespace-only rejection) happens
  one layer up, in the `api-search` Edge Function.
- **C-BATCHCAP** - `bump_backfill_attempts` and `stamp_backfill_cooldown` reject
  arrays over 10K entries.
- **C-WRITEREVOKE** — `articles`/`sources`/`categories` carry a table-level
  `INSERT/UPDATE/DELETE/TRUNCATE` REVOKE (migrations 035 + 037) so the GRANT
  boundary, not just RLS, blocks anon/authenticated writes. `TRUNCATE` is
  included because RLS never applies to it. (Migration 027's column grants on
  `articles` were SELECT-only, so until 037 RLS was that table's only write
  barrier.)
- The SQL invariants in `supabase/tests/security_invariants.sql` (17 blocks)
  assert C-GRANT/C-VIEW/C-DEFINER/C-CALLERGATE/C-SEARCHCAP/C-BATCHCAP/C-WRITEREVOKE on every
  migration run - including the base-table `articles` column grant (not just the
  view), `search_articles`'s bounded projection, RLS on all four anon-reachable
  tables, `security_invoker=on` on the two views, behavioral tests for the
  offset cap (INVARIANT 17) and the batch array cap (INVARIANT 16), and a
  catalog check that the bounded RPCs keep their `statement_timeout` pins.

### CI / supply-chain controls

- **C-FORKGATE** — review bots run only for `OWNER`/`MEMBER`/`COLLABORATOR`
  PRs, and the on-demand `@claude` agent (`claude.yml`) runs only for comments,
  reviews and issues from those same author associations (its job `if:` checks
  `author_association` on every trigger); SARIF-upload steps skip on fork PRs.
- **C-PIN** — third-party actions are pinned to commit SHAs; scanner versions
  pinned via env; curl-installed binaries are SHA256-verified before extraction.
- **C-NOCRED** — every `actions/checkout` sets `persist-credentials: false`, so
  the job token is not left in `.git/config` for later steps (or the code they
  execute) to read.
- **C-WFLINT** — `zizmor` (in `lint-meta.yml`, a required check) audits every
  workflow and composite action for template injection, credential persistence,
  over-broad permissions, and unpinned actions. Two deliberate exceptions, each
  with its reason written next to it: `.github/zizmor.yml` turns off
  `self-repository`, because its `uses: $/…` fix is rejected by actionlint (the
  other half of the same required job) until an actionlint release accepts it;
  and `claude.yml` ignores `dangerous-triggers` on `issue_comment` inline,
  because C-FORKGATE limits that job to owner/member/collaborator comments.
- **C-LEASTPRIV** — workflows default to `contents: read`; jobs widen only as
  needed.
- **C-DEPSCAN** — govulncheck (PR + weekly), Trivy (vuln/secret/misconfig),
  Dependency Review on PRs, CodeQL (Go + TS, `security-extended` suite),
  Dependabot (Go + Actions), `deno-deps.yml` (Deno deps, which Dependabot does
  not cover), and SBOM generation on merged/scheduled/manual states.
- **C-SECRETSCAN** — gitleaks (full history) + TruffleHog (verified).
- **C-FUZZ** — Go fuzz targets cover the hostile-input surfaces the controls
  above are implemented in: `cleanHTML`, `sanitizeText`, `canonicalizeURL`,
  `isSafeArticleURL`/`isSafeMediaURL`, `parseDuration`,
  `truncateToFirstParagraph` (C-SANITIZE, C-URLSAFE, C-CANON) and
  `IsForbiddenIP`, `ValidateSSRFTarget` (C-SSRF). Targets assert control
  invariants, not merely absence of panics — e.g. no tag survives `cleanHTML`,
  no control/bidi codepoint survives `sanitizeText`, `canonicalizeURL` is a
  fixed point (dedup depends on it), and a malformed-length IP is refused
  rather than treated as routable. `fuzz.yml` runs a long nightly pass per
  target with a cached, compounding corpus. Minimized failing inputs must be
  committed under `testdata/fuzz/` and replay on every ordinary PR test run
  (none committed yet; every current seed is an inline `f.Add` corpus entry).
  This exists because statement coverage proves only that each line ran once —
  it does not prove hostile bytes leave it intact, and the first target written
  here found a C-SANITIZE bypass in 16 seconds.
- **C-CONFORMANCE** — the unified LGPD/GDPR/CCPA workflow bans PII patterns,
  enforces the table/column allowlists, retention literal, and RLS-still-on invariant.

---

## 4. Did we do a good job?

### Assumptions worth restating

- The `author` byline is public-record journalist attribution under the
  journalism exemption — **not** end-user PII (see `SECURITY.md` / `docs/`).
- The service-role key is only ever present in CI secrets and the worker
  process. If it leaks, **A1 is fully compromised** — rotate immediately. The
  Supabase HTTP client refuses redirects (`NewClientWithRedirectLimit(_, 0)`) so
  a 3xx to another host can't make Go forward the key in the custom `apikey`
  header (which, unlike `Authorization`, survives a cross-host redirect).
- Supabase enforces RLS and PostgREST sets `request.jwt.claims` per request.
- The worker handles **no inbound user requests** — there is no client-IP code
  path in `rss-worker/` (asserted by the privacy conformance workflow).
- **The Edge Functions are a *narrowing* proxy over a directly-reachable anon
  PostgREST surface** (the anon key is public). They can only reduce surface
   (forced `select`, length caps, order allow-list, limit cap), never widen it —
   so PostgREST operator-injection via forwarded params (`id=not.is.null`,
   `language=ilike.*`) is harmless **today** because every filterable column is
   already anon-`SELECT`able directly. **If this ever changes** — PostgREST locked
   behind the Edge layer, or anon column-grants tightened so the proxy becomes the
   *only* path to some data — `buildProxyUrl` must validate filter *values* (not
   just length), or operator-injection becomes a real disclosure/oracle vector.
   `ProxyConfig.paramValidators` exists for exactly this: endpoints validate their
   filter values so a malformed value is dropped before the upstream DB round-trip.
   All `supabase-proxy` endpoints return a **generic** error body for
   non-2xx upstream responses (status preserved), and so does `api-search`,
   which bypasses the proxy and calls the `search_articles` RPC directly: it
   masks non-2xx bodies with the same generic error (200 passes through, the
   RPC being anon-GRANTed so nothing widens) and releases the unread upstream
   body instead of leaving it pending, and caps `result_offset` in SQL
   (migration 039): offsets past the cap yield an empty page (end of results)
   at both the SQL and Edge layers.
   `api-source-health` accepts each of `id`/`slug`/`is_active`
   only as a single `eq.` value (it queries as service_role, and a `neq.` or
   `in.(…)` filter is a near-full fleet query that a fresh value per request
   would keep out of the cache),
   while the memory-cached public endpoints (`api-sources`, `api-articles`)
   validate UUIDs, booleans, and ISO 639-1 language codes (`api-sources`
   deliberately leaves `slug` unvalidated so a publisher-defined slug can
   never be silently dropped; junk-value cache thrash is neutralized by
   `isCacheableResult` below). Empty result sets
   are not cached (`isCacheableResult`), so a rotated non-matching filter can't thrash
   the bounded in-memory cache. The cache is bounded by both entry count (1024)
   and total cached characters (16M), so rotating `offset`/`id` across large
   `api-articles` pages evicts LRU entries instead of exhausting isolate
   memory. `api-source-health` additionally refuses partial (206) upstream
   results and ignores `last_fetched_at` values skewed into the future, so
   neither a truncated fleet page nor a skewed clock can distort the health
   summary.

### Residual risks (accepted)

- Cache flush: rotating non-empty `api-articles` queries (`offset`, `limit`,
  `published_at`) can LRU-evict the hot pages from that function's memory cache.
  Each Edge Function runs in its own isolate, so `api-categories`/`api-sources`
  entries can't be displaced, and every flushing request already costs the
  attacker an uncached DB query: the worst case is the pre-cache baseline, and a
  flushed hot page refills on its next request with one coalesced query.
- A compromised *trusted* publisher can serve malicious-but-well-formed content;
  we cap, sanitize, and SSRF-guard it but cannot vouch for editorial integrity.
- C-URLSAFE judges a stored URL's host *lexically*; it cannot judge what a
  client's resolver will answer. A public name whose DNS points inside
  (`127.0.0.1.nip.io`, a rebinding domain) or an unreserved LAN suffix
  (`.lan`, `.home`, `.corp`) still passes. That leaves a blind GET from the
  user's device, with no response read back, further gated by iOS ATS.
- C-LIMITS bounds a hostile feed, it does not exclude one: a feed that rotates
  its links can still add `MaxArticlesPerFeed` rows and `MaxFeedBytes` of
  text per fetch (plus the same per-source budget in the daily content
  backfill) until it is deactivated. The watchdog's DB-quota alarm is the
  detection backstop.
- Edge Functions run on Supabase's platform; we inherit its tenant isolation.
- LLM review bots are **not** hardened against prompt injection, hence the
  fork-gate; a malicious *trusted-author* PR is out of scope (single maintainer).

### Out of scope

- Memory-corruption / fuzzing harnesses — the worker is Go (memory-safe, race
  detector on in CI), the Edge Functions are Deno/TypeScript. There are no
  C/C++ targets, so ASAN/Firecracker-style sandboxes don't apply.
- End-user authentication, sessions, or PII handling — the product has none by
  design; introducing any requires updating the conformance docs first.

### How this document stays true

Update this file in the same PR when you: add an entry point or dependency;
add/alter a `SECURITY DEFINER` function, RLS policy, or GRANT; change the SSRF
transport or a parser limit; or add a workflow that handles secrets or fork
input. The `security-review` action appends this file to its audit prompt, so
keeping it current directly sharpens automated review.
