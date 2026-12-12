# Development

Local development, build/run commands, testing, and the repository layout.
For first-time project setup (Supabase, secrets, deploy) see
[setup.md](setup.md).

## Local Development

```bash
# Required
export SUPABASE_URL="https://your-project.supabase.co"
export SUPABASE_SERVICE_ROLE_KEY="your-service-role-key"

# Optional
export LOG_LEVEL=INFO                   # DEBUG, INFO (default), WARN, ERROR, FATAL
export LOG_FORMAT=text                  # text (default) or json (for log aggregators)
export HOST_RATE_LIMIT_RPS=2.0          # per-host requests/sec for RSS/og:image/content
export HOST_RATE_LIMIT_BURST=5          # per-host burst allowance
export BACKFILL_MAX_ATTEMPTS=3          # retries before an article is excluded from backfill
export BACKFILL_COOLDOWN_HOURS=24       # min gap between backfill attempts on the same article
export CIRCUIT_FAILURE_THRESHOLD=5      # consecutive fetch failures before the circuit trips
export CIRCUIT_BASE_BACKOFF_HOURS=1     # initial cool-off window on trip; doubles per additional failure
export CIRCUIT_MAX_BACKOFF_HOURS=24     # cap on the exponential circuit backoff
export IMAGE_PRUNE_DAYS=3               # age (days) past which image_url/thumbnail_url are nulled by daily cleanup; must be >0 and <= 7 (ArticleRetentionDays)
export CONTENT_PRUNE_DAYS=2             # age (days) past which articles.content is nulled by daily cleanup; same bounds as IMAGE_PRUNE_DAYS

# Run the worker
make run

# Run cleanup
make cleanup

# Or without Make:
cd rss-worker && go run .
cd rss-worker && go run . cleanup
```

`IMAGE_PRUNE_DAYS` and `CONTENT_PRUNE_DAYS` are validated at startup (must be
`> 0` and `<= ArticleRetentionDays`, which is `7`); the worker exits with an
error otherwise.

## Make Commands

Run `make help` to see all available commands:

```bash
# Testing
make test              # Run all tests (Go + Deno)
make test-go           # Run Go tests
make test-go-cover     # Run Go tests with coverage
make test-go-race      # Run Go tests with race detector
make test-deno         # Run Deno Edge Function tests
make fuzz              # Fuzz every target (30s each; FUZZTIME=5m to extend)

# Build & Run
make build             # Build the RSS worker binary
make run               # Run the RSS worker (fetch feeds)
make cleanup           # Daily purge: articles + fetch_logs older than 7 days; NULLs image URLs (>3d) and content (>2d)
make backfill-images   # Fetch og:images for articles missing images
make backfill-content  # Extract content for articles

# Supabase Functions
make deploy            # Deploy all Edge Functions
make deploy-categories # Deploy api-categories
make deploy-sources    # Deploy api-sources
make deploy-articles   # Deploy api-articles
make deploy-search     # Deploy api-search
make deploy-health     # Deploy api-health
make deploy-source-health Deploy api-source-health
make functions-serve   # Run Edge Functions locally

# Utilities
make clean             # Remove build artifacts
```

The `make deploy*` targets deploy to the project you linked with
`supabase link`. Supabase CLI v3 (CI pins 3.4.0) asks before every hosted
deploy, and pressing Enter declines. There is no per-function target for
`api-source-health`; `make deploy` (all functions) covers it.

## Testing

Unit tests cover the Go packages and Deno Edge Functions. The hostile-input
packages (`internal/parser`, `internal/httputil`) require **100% exact statement
coverage**; everything outside that tier has a **98%** floor, measured on its own
statements so the exact tier can't subsidise it. `test.yml` sums the profile's
own counts instead of trusting the rounded `go tool cover -func` display.

```bash
make test           # All tests
make test-go-cover  # Go with coverage report
make test-deno      # Deno Edge Function tests
make fuzz           # Every fuzz target, 30s each
```

For load rehearsal against a deployed project, `scripts/load-test.js` (k6)
simulates concurrent app users: `BASE_URL=https://<ref>.supabase.co/functions/v1
k6 run scripts/load-test.js`. Its defaults (~1000 peak users) cost roughly
40K Edge Function invocations, so run it deliberately; knobs and the abort
threshold are documented in the script header.

Coverage is not robustness: 100% proves each line ran once, not that hostile
bytes leave it intact. The parsing and SSRF surfaces therefore carry **fuzz
targets** (`internal/parser/fuzz_test.go`, `internal/httputil/fuzz_test.go`)
that assert control invariants — no tag survives `cleanHTML`, `canonicalizeURL`
is a fixed point, a malformed-length IP is refused rather than treated as
routable. Add a target alongside any new code that consumes feed input; the
nightly fuzz workflow and `make fuzz` both discover `func FuzzXxx` by grep,
so neither needs an edit for a new target.
Seeds in `testdata/fuzz/` replay as ordinary subtests on every `go test`, so
commit a crasher as a seed in the same PR that fixes it.

CI runs the same suite plus golangci-lint and govulncheck on every push/PR —
see [ci-cd.md](ci-cd.md).

## Repository Layout

```
pulse-backend/
├── README.md                          # Landing page + documentation index
├── CLAUDE.md                          # Canonical agent guidance (Claude Code + any AGENTS.md tool)
├── AGENTS.md                          # → symlink to CLAUDE.md (vendor-neutral agents.md alias)
├── THREAT_MODEL.md                    # Security controls by ID (C-SSRF, C-LIMITS, …); keep current in the same PR
├── SECURITY.md                        # Vulnerability disclosure policy
├── PATCHING.md                        # Security-fix workflow (private advisory → release)
├── Makefile                           # Common commands (make help)
├── .gitignore
├── docs/
│   ├── setup.md                       # First-time setup walkthrough
│   ├── content-sources.md             # Full source catalog (136 feeds)
│   ├── development.md                 # This file
│   ├── ci-cd.md                       # Workflows, branch protection, security
│   ├── api-reference.md               # Edge Function endpoints + request guards
│   ├── database-schema.md             # Schema reference
│   ├── ios-integration.md             # iOS app integration guide
│   ├── operations-runbook.md          # Day-2 ops, monitoring + troubleshooting
│   ├── privacy.md                     # Overall privacy posture (no end-user PII)
│   ├── lgpd-conformance.md            # LGPD (Brazil) — position + guard rails
│   ├── gdpr-conformance.md            # GDPR (EU) — position + guard rails
│   ├── ccpa-conformance.md            # CCPA / CPRA (California) — position + guard rails
│   ├── ropa.md                        # Record of Processing Activities
│   └── data-retention.md              # 7-day retention policy
├── supabase/
│   ├── config.toml                    # Edge Functions config
│   ├── migrations/
│   │   └── 001_*.sql … 039_*.sql      # 39 ordered migrations — see setup.md for the annotated list
│   ├── functions/                     # Edge Functions (caching proxy)
│   │   ├── deno.json                  # Deno config (imports, lint, fmt)
│   │   ├── deno.lock                  # Deno dependency lockfile
│   │   ├── _shared/                   # cors, cache, etag, memory-cache, supabase-proxy + tests
│   │   ├── api-categories/            # Categories endpoint (24h cache)
│   │   ├── api-sources/               # Sources endpoint (1h cache)
│   │   ├── api-articles/              # Articles endpoint (15min + ETag + 5min memory)
│   │   ├── api-search/                # Search endpoint (1min private)
│   │   ├── api-health/                # Health check endpoint (no-store)
│   │   └── api-source-health/         # Per-source fetch health + summary (60s cache)
│   └── tests/                         # SQL security-invariant assertions (run by migrations-ci.yml)
├── rss-worker/
│   ├── go.mod                         # Go module definition
│   ├── go.sum                         # Go dependency checksums
│   ├── main.go                        # Entry point
│   ├── main_test.go                   # main package tests (100% coverage)
│   ├── .golangci.yml                  # golangci-lint config
│   └── internal/
│       ├── config/                    # Configuration + tests
│       ├── models/                    # Data models + tests
│       ├── parser/                    # RSS parsing + enrichment + tests + fuzz targets
│       ├── database/                  # Supabase client + tests (with retry logic)
│       ├── httputil/                  # HTTP transports: Shared + SSRF-safe + per-host rate limiting + fuzz targets
│       └── logger/                    # Structured logging with level support
├── scripts/
│   ├── check-endpoints.sh             # Shared 6-endpoint contract suite (migrations-ci contract job + deploy smoke test)
│   └── load-test.js                   # k6 concurrent-user load test (manual; costs Edge Function quota)
├── tasks/                             # Working notes / scratch (todo.md)
└── .github/
    ├── actions/                       # Composite actions: setup-go-worker (Go toolchain pin), ensure-ripgrep, 4 conformance-* steps
    ├── workflows/
    │   ├── fetch-rss.yml              # RSS fetch job (every 2 hours)
    │   ├── cleanup.yml                # Cleanup job (daily 3 AM UTC)
    │   ├── backfill.yml              # og:image + content backfill (daily 04:30 UTC)
    │   ├── test.yml                   # Unit tests (race+risk-tiered coverage) + lint + Deno tests (push/PR)
    │   ├── fuzz.yml                   # Extended nightly fuzzing, one matrix job per target
    │   ├── security.yml               # Secret scan, SAST, deps; post-merge/weekly SBOM
    │   ├── codeql.yml                 # CodeQL static analysis (push/PR + weekly)
    │   ├── pr-checks.yml              # PR-only: title, go.mod sync, migration format, THREAT_MODEL currency, dependency review
    │   ├── deploy.yml                 # Gated deploy: encrypted backup → migrations → functions → api-health + 6-endpoint contract suite
    │   ├── migrations-ci.yml          # Migrations from scratch + incremental + invariants; Edge Function contract tests
    │   ├── lint-meta.yml              # actionlint (+ shellcheck) + zizmor over all workflows
    │   ├── watchdog.yml               # Source health + DB-quota check hourly (fails job on degradation)
    │   ├── privacy-conformance.yml    # Unified LGPD + GDPR + CCPA guard rails
    │   ├── deno-deps.yml             # Weekly `deno outdated` → tracking issue (no Dependabot for Deno)
    │   ├── toolchain-freshness.yml   # Weekly pin freshness (gitleaks/gosec/actionlint/zizmor/Supabase CLI) → tracking issue
    │   ├── claude.yml                 # On-demand Claude Code agent (owner/members/collaborators)
    │   ├── claude-code-review.yml     # Claude PR review that approves/requests changes (trusted authors)
    │   ├── security-review.yml        # Advisory AI security review anchored to THREAT_MODEL.md
    │   ├── scorecard.yml              # OpenSSF Scorecard posture score (push/weekly)
    │   └── keepalive.yml              # Monthly: resets the 60-day inactivity timer on scheduled workflows
    ├── ISSUE_TEMPLATE/                # Bug + feature issue forms + config
    ├── pull_request_template.md       # Default PR description template
    ├── CODEOWNERS                     # Review ownership
    ├── lgpd-gdpr-rules.toml           # Custom gitleaks rules: CPF, CNPJ, IBAN, US SSN
    ├── pii-allowlist.txt              # Allowed email literals (maintainer + reserved domains)
    ├── zizmor.yml                     # zizmor config (self-repository off until actionlint accepts `$/`)
    └── dependabot.yml                 # Dependency updates (minor/patch grouped per ecosystem)
```
