# Dead-code / Redundancy Cleanup Plan (2026-12-12)

Method: 3 report-only subagents (Go, Deno, SQL/CI) + main-thread verification of every
"definitely dead" claim against actual callers, plus `deadcode` and `staticcheck U1000/U1001/U1002`.

## Tier 1: Safe removals (no behavior change)

### Go (`rss-worker/`)
- [x] G1. Remove `models.Category` type. No references anywhere.
- [x] G2. Remove wire-only `Source` fields never read: `WebsiteURL`, `LogoURL`, `IsActive`,
      `CircuitOpenUntil`. PostgREST `select=*` extra JSON keys are ignored by the decoder;
      active/circuit filtering is enforced server-side. Trimmed the circuit-breaker comment.
- [x] G3. Remove `Article.ID` field. Never set, never read, `omitempty`.
- [x] G4. Remove `database.ArticleForBackfill.ThumbnailURL` field + `thumbnail_url` from the
      `select` in `GetArticlesNeedingOGImage`. `processOGImageBackfill` reads only
      URLHash/URL/ImageURL.
- [x] G5. Remove `database.ArticleForContentBackfill.Content` field + `content` from the `select`
      in `GetArticlesNeedingContent`. `processContentBackfill` reads only URLHash/URL/Source/SourceID.
- [x] G6. `enrichWithOGImages`/`enrichWithContent` returned `enrichStats` but every caller discarded
      it. Changed to no return value; `enrichStats` is still used for completion logs.
- [x] G7. Fixed stale `.golangci.yml` noctx comment (named a nonexistent `CompleteFetchLog`).

### Deno (`supabase/functions/`)
- [x] D1. `checkConditionalRequest` simplified to a boolean predicate; its 304 Response was
      discarded by its only production caller (api-articles builds its own CORS 304). Tests
      updated; api-articles' 304 test now also asserts the ETag header and empty body.

### CI / scripts
- [ ] C1. ~~Remove unused step id `claude-review`~~ REVERTED in review: editing the file makes
      `claude-code-action` refuse to run (self-lock), so the PR lost its automated review.
      Left for a separate PR.
- [ ] C2. `scripts/check-endpoints.sh` default results path: KEPT as the human-facing CLI default.

## Tier 2: Redundancy consolidation (applied)

- [x] R1. Duplicate `ISO6391_RE` in `_shared/supabase-proxy.ts` and `api-search/index.ts`:
      exported once, imported in both.
- [x] R2. Moved hardcoded `CACHE_CONTROL` (api-source-health) and `no-store` (api-health) into
      the `_shared/cache.ts` `CacheDurations` registry (`SOURCE_HEALTH`, `HEALTH`).
- [x] R3. Unified the three `= 50` batch-size constants into exported `database.BatchSize`.
- [x] R4. Replaced `flushImageUpdates`/`flushContentUpdates` with a generic `flushUpdates[T]`.
- [x] R5. `Makefile`: added `deploy-source-health` target (+ `.PHONY`, help, docs/development.md).
- [x] R6. Removed `isSlugFilter` export: only tested, never wired into any endpoint;
      updated the doc reference in `isSingleSlugEqFilter` and its tests.

## Tier 3: Deferred (needs production evidence / policy decision)

- DB indexes: `idx_articles_category_id` (no read-path filter) and `idx_articles_language`
  (strict prefix of `idx_articles_language_published`). Drop only after checking
  `pg_stat_user_indexes` on prod; needs a new migration, not a code edit.
- `ExtractedContent.Content`/`.Excerpt` (content.go): test-referenced but never read in
  production. Verify intent before removing.
- `tasks/todo.md`: tracked agent scratch file from a prior session; removal is a policy call.
- Unnecessarily exported constants (`MaxValidatorLen`, `MaxFeedBodyBytes`, `HashURL`): tests
  reference them; leave.
- `determineMediaType` `""` branch, `isAcceptableOGImage` wrapper, `SanitizeContent` seam,
  `httputil.NewClient`, `SetAllowLoopback`, logger test helpers: intentional/test seams. Keep.

## Follow-up bugs found in review (not fixed in this PR)

- `GetArticlesNeedingOGImage` filter `image_url.eq.thumbnail_url` compares against the literal
  string "thumbnail_url", not the row's thumbnail column; low-res images are never re-fetched.
  Needs a server-side fix (view/RPC) - PostgREST cannot compare two columns in a filter.
- `checkConditionalRequest` uses exact ETag string matching; a proxy that weakens the ETag
  (`W/` prefix) never matches, so clients always get the full body. Needs a gateway test.

## Review (2026-12-12)

Applied Tier 1 + Tier 2. Net: 20 files, +211/-200 lines.

### Applied
- **G1-G3** `models.Category`, `Source.{WebsiteURL,LogoURL,IsActive,CircuitOpenUntil}`, `Article.ID` removed.
- **G4-G5** Backfill struct fields + select columns removed; content backfill no longer transfers
  the blob it discards.
- **G6** `enrichWithOGImages`/`enrichWithContent` now return nothing.
- **G7** `.golangci.yml` noctx comment reworded without the stale function list.
- **D1** `checkConditionalRequest` is now a boolean predicate; 304 ETag/body coverage moved into
  the api-articles test.
- **R1-R6** as listed above.

### Kept deliberately (with reasons)
- **C2** `check-endpoints.sh` default results path: documented human-facing CLI default.
- `httputil.NewClient` (AGENTS.md-mandated constructor), `SetAllowLoopback`, `lookupIP` seam,
  `database.jsonMarshal` seam, `main.randRead` seam, logger `SetLevel/SetOutput/Reinit`,
  `parser.SanitizeContent`, `determineMediaType` `""` branch, `isAcceptableOGImage` wrapper:
  test seams / mandated API / defensive guards. `deadcode` confirms these are the only
  production-unreachable symbols.
- **C1** workflow step id removal: reverted to keep the self-locking `claude-review` job green.
- Tier 3 (index drops, `ExtractedContent.Content/Excerpt`, tasks/todo.md policy): deferred.

### Verification
- `go test -race -coverprofile ./...` - all 7 packages pass, 100% statements.
- `go vet ./...`, `gofmt -l .` - clean.
- `deadcode .` - only the intended test seams remain.
- `deno test` - all tests pass.
- `deno fmt --check`, `deno lint` - clean.
- Deno coverage - 97.9% lines / 98.6% branches (floor 90%).
- `npx js-yaml .github/workflows/claude-code-review.yml` - valid.
