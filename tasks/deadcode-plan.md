# Dead-code / Redundancy Cleanup Plan (2026-12-12)

Method: 3 report-only subagents (Go, Deno, SQL/CI) + main-thread verification of every
"definitely dead" claim against actual callers, plus `deadcode` and `staticcheck U1000/U1001/U1002`.

## Tier 1: Safe removals (no behavior change)

### Go (`rss-worker/`)
- [ ] G1. Remove `models.Category` type (internal/models/models.go:139-145). No references anywhere.
- [ ] G2. Remove wire-only `Source` fields never read: `WebsiteURL`, `LogoURL`, `IsActive`,
      `CircuitOpenUntil` (models.go:23,24,27,39). PostgREST `select=*` extra JSON keys are ignored by
      the decoder; active/circuit filtering is enforced server-side. Trim the now-misleading
      circuit-breaker comment.
- [ ] G3. Remove `Article.ID` field (models.go:97). Never set, never read, `omitempty`.
- [ ] G4. Remove `database.ArticleForBackfill.ThumbnailURL` field + `thumbnail_url` from the
      `select` in `GetArticlesNeedingOGImage` (supabase.go:586,637). `processOGImageBackfill`
      reads only URLHash/URL/ImageURL.
- [ ] G5. Remove `database.ArticleForContentBackfill.Content` field + `content` from the `select`
      in `GetArticlesNeedingContent` (supabase.go:594,685). `processContentBackfill` reads only
      URLHash/URL/Source/SourceID. Bonus: no longer transfers the content blob for nothing.
- [ ] G6. `enrichWithOGImages`/`enrichWithContent` return `enrichStats` but every caller discards it
      (parser.go:368,442; callers parser.go:246,249 + 7 tests). Change to no return value; keep
      `enrichStats` for the completion logs.
- [ ] G7. Fix stale comment in `.golangci.yml:18` referencing non-existent `CompleteFetchLog`.

### Deno (`supabase/functions/`)
- [ ] D1. `checkConditionalRequest` (etag.ts:55-69) builds a 304 Response that its only production
      caller (api-articles) discards in favor of building its own CORS-carrying 304. Simplify the
      helper to a boolean predicate and update its tests.

### CI / scripts
- [ ] C1. Remove unused step id `claude-review` (.github/workflows/claude-code-review.yml:76).
- [ ] C2. Remove unused default results path in `scripts/check-endpoints.sh:39` (all 3 callers
      pass an explicit arg). Low value; optional.

## Tier 2: Redundancy consolidation (optional, low risk)

- [ ] R1. Duplicate `ISO6391_RE` in `_shared/supabase-proxy.ts:119` and `api-search/index.ts:42`:
      export once, import in both.
- [ ] R2. Move hardcoded `CACHE_CONTROL` (api-source-health/index.ts:77) and `no-store`
      (api-health/index.ts:32) into the `_shared/cache.ts` `CacheDurations` registry.
- [ ] R3. Unify the three `= 50` batch-size constants (main.go:601, main.go:716, supabase.go:109).
- [ ] R4. Genericize the near-identical `flushImageUpdates`/`flushContentUpdates` (main.go:696,844).
- [ ] R5. `Makefile`: add missing `deploy-source-health` target (gap, not dead code).
- [ ] R6. Remove `isSlugFilter` export (supabase-proxy.ts:157): only tested, never wired into any
      endpoint; update the doc reference in `isSingleSlugEqFilter` and its tests.

## Tier 3: Deferred (needs production evidence / policy decision)

- DB indexes: `idx_articles_category_id` (001:145, no read-path filter) and `idx_articles_language`
  (007:27, strict prefix of `idx_articles_language_published`). Drop only after checking
  `pg_stat_user_indexes` on prod; needs a new migration, not a code edit.
- `ExtractedContent.Content`/`.Excerpt` (content.go:38,40): test-referenced but never read in
  production. Verify intent before removing.
- `tasks/todo.md`: tracked agent scratch file from a prior session; removal is a policy call.
- Unnecessarily exported constants (`MaxValidatorLen`, `MaxFeedBodyBytes`, `HashURL`): tests
  reference them; leave.
- `determineMediaType` `""` branch, `isAcceptableOGImage` wrapper, `SanitizeContent` seam,
  `httputil.NewClient`, `SetAllowLoopback`, logger test helpers: intentional/test seams. Keep.

## Review (2026-12-12)

Applied Tier 1 + Tier 2. Net: 19 files, +108/-196 lines.

### Applied
- **G1-G3** `models.Category`, `Source.{WebsiteURL,LogoURL,IsActive,CircuitOpenUntil}`, `Article.ID` removed.
  `GetActiveSources` filters `is_active`/circuit server-side; removed fields were wire-only.
- **G4-G5** `ArticleForBackfill.ThumbnailURL` + `thumbnail_url` select, `ArticleForContentBackfill.Content`
  + `content` select removed. Neither field was read by the backfill processors; content backfill no
  longer transfers the blob it discards.
- **G6** `enrichWithOGImages`/`enrichWithContent` now return nothing (all callers discarded the value).
- **G7** `.golangci.yml` noctx comment now names the real functions (CreateFetchLog, CleanupOldArticles, doWithRetry).
- **D1** `checkConditionalRequest` simplified to a boolean predicate; api-articles already built its own CORS 304.
- **C1** Unused `id: claude-review` step id removed.
- **R1** `ISO6391_RE` exported once from `_shared/supabase-proxy.ts`, reused by api-search.
- **R2** `SOURCE_HEALTH` and `HEALTH` added to `CacheDurations`; api-source-health and api-health now use
  the registry (identical header values).
- **R3** Three `= 50` constants unified into exported `database.BatchSize`.
- **R4** `flushImageUpdates`/`flushContentUpdates` replaced by generic `flushUpdates[T]`.
- **R5** `make deploy-source-health` target added (+ help + docs/development.md).
- **R6** `isSlugFilter` removed (test-only export; api-source-health uses the stricter `isSingleSlugEqFilter`).

### Kept deliberately (with reasons)
- **C2** `check-endpoints.sh` default results path: it is a documented human-facing CLI default, not
  caller-dead code. Removing it would only make manual runs require an argument.
- `httputil.NewClient` (AGENTS.md-mandated constructor), `SetAllowLoopback`, `lookupIP` seam,
  `database.jsonMarshal` seam, `main.randRead` seam, logger `SetLevel/SetOutput/Reinit`,
  `parser.SanitizeContent`, `determineMediaType` `""` branch, `isAcceptableOGImage` wrapper:
  test seams / mandated API / defensive guards. `deadcode` confirms these are the only
  production-unreachable symbols.
- Tier 3 (index drops, `ExtractedContent.Content/Excerpt`, tasks/todo.md policy): deferred as planned.

### Verification
- `go test -race -coverprofile ./...` - all 7 packages pass, 100% statements.
- `go vet ./...`, `gofmt -l .` - clean.
- `deadcode .` - only the intended test seams remain.
- `deno test` - 162 passed, 0 failed.
- `deno fmt --check`, `deno lint` - clean.
- Deno coverage - 97.9% lines / 98.6% branches (floor 90%).
- `npx js-yaml .github/workflows/claude-code-review.yml` - valid.
