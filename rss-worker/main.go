// Package main provides the entry point for the Pulse RSS Worker.
//
// The worker fetches RSS feeds from configured sources, parses articles,
// enriches them with og:image and content extraction, and stores them
// in Supabase. It supports several commands:
//
//   - Default: Fetch all active RSS feeds and insert new articles
//   - cleanup: Remove articles older than the retention period
//   - backfill-images: Fetch og:image for articles missing high-res images
//   - backfill-content: Extract full content for articles missing content
//
// Usage:
//
//	go run .                  # Run RSS fetch
//	go run . cleanup          # Clean old articles
//	go run . backfill-images  # Backfill missing images
//	go run . backfill-content # Backfill missing content
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/pulsefeed/rss-worker/internal/config"
	"github.com/pulsefeed/rss-worker/internal/database"
	"github.com/pulsefeed/rss-worker/internal/logger"
	"github.com/pulsefeed/rss-worker/internal/models"
	"github.com/pulsefeed/rss-worker/internal/parser"
)

// randRead is crypto/rand.Read indirected through a package variable so the
// failure-fallback branch of newRunID is testable.
var randRead = rand.Read

// newRunID returns a short hex ID (8 chars) for correlating all log lines
// emitted by a single worker invocation. Falls back to a timestamp if
// crypto/rand fails.
func newRunID() string {
	var b [4]byte
	if _, err := randRead(b[:]); err != nil {
		return fmt.Sprintf("ts-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// Named constants for timeouts, limits, and worker counts.
const (
	fetchTimeout           = 10 * time.Minute
	ogImageBackfillTimeout = 30 * time.Minute
	ogImageBackfillLimit   = 500
	ogImageBackfillWorkers = 5
	contentBackfillTimeout = 60 * time.Minute
	contentBackfillLimit   = 200
	contentBackfillWorkers = 3
	// bookkeepingTimeout bounds writes that must survive SIGTERM or a fetch
	// timeout: source fetch state, the fetch log, backfill attempt bumps, and
	// queued flushes. Created after collection, so the fetch itself cannot
	// consume the budget. Longer than the HTTP client's own 30s timeout so a
	// hung request can be retried instead of the deadline expiring with it.
	bookkeepingTimeout = 60 * time.Second
)

// runConfig carries the env-derived runtime knobs for the fetch and backfill
// commands. Values are threaded in rather than held in package globals so
// tests can inject their own without mutating shared state.
type runConfig struct {
	parserRateLimit         parser.RateLimit
	backfillMaxAttempts     int
	backfillCooldownHours   int
	circuitFailureThreshold int
	circuitBaseBackoffHours int
	circuitMaxBackoffHours  int
}

// newRunConfig derives a runConfig from the validated environment config.
func newRunConfig(cfg *config.Config) runConfig {
	return runConfig{
		parserRateLimit:         parser.RateLimit{RPS: cfg.HostRateLimitRPS, Burst: cfg.HostRateLimitBurst},
		backfillMaxAttempts:     cfg.BackfillMaxAttempts,
		backfillCooldownHours:   cfg.BackfillCooldownHours,
		circuitFailureThreshold: cfg.CircuitFailureThreshold,
		circuitBaseBackoffHours: cfg.CircuitBaseBackoffHours,
		circuitMaxBackoffHours:  cfg.CircuitMaxBackoffHours,
	}
}

// Store abstracts the database operations used by the worker commands.
// This allows testing with mock implementations and decouples main from
// the concrete database.Client type.
type Store interface {
	GetActiveSources(ctx context.Context) ([]models.Source, error)
	InsertArticles(ctx context.Context, articles []*models.Article) (inserted int, skipped int, err error)
	BatchUpdateSourceFetchState(ctx context.Context, updates []database.SourceFetchState) error
	CreateFetchLog(ctx context.Context) (*models.FetchLog, error)
	UpdateFetchLog(ctx context.Context, log *models.FetchLog) error
	CleanupOldArticles(ctx context.Context, daysToKeep int) (int, error)
	CleanupOldFetchLogs(ctx context.Context, daysToKeep int) (int, error)
	CleanupOldImageURLs(ctx context.Context, daysToKeep int) (int, error)
	CleanupOldContent(ctx context.Context, daysToKeep int) (int, error)
	GetArticlesNeedingOGImage(ctx context.Context, limit, maxAttempts, cooldownHours, maxAgeDays int) ([]database.ArticleForBackfill, error)
	BatchUpdateArticleImages(ctx context.Context, updates []database.ImageUpdate) error
	GetArticlesNeedingContent(ctx context.Context, limit, maxAttempts, cooldownHours, maxAgeDays int) ([]database.ArticleForContentBackfill, error)
	BatchUpdateArticleContent(ctx context.Context, updates []database.ContentUpdate) error
	BumpBackfillAttempts(ctx context.Context, urlHashes []string, kind string) error
	StampBackfillCooldown(ctx context.Context, urlHashes []string, kind string) error
}

// nextCircuitOpenUntil returns the time the circuit should stay open after
// `failures` consecutive failures, or nil when the circuit should remain closed
// (failures below threshold, or the caller passed a non-positive base/threshold).
//
// Math: for failures >= threshold, delay = base * 2^(failures - threshold),
// capped at maxHours. At threshold → base; +1 → 2*base; +2 → 4*base; …
func nextCircuitOpenUntil(now time.Time, failures, threshold, baseHours, maxHours int) *time.Time {
	if failures < threshold || threshold <= 0 || baseHours <= 0 {
		return nil
	}
	exp := failures - threshold
	// Cap the shift so the exponent cannot grow unbounded.
	// (`exp` is already non-negative because of the `failures < threshold` guard above.)
	const maxShift = 30
	if exp > maxShift {
		exp = maxShift
	}
	// int64 arithmetic keeps `baseHours << exp` safe even where int is 32-bit.
	delay := int64(baseHours) << exp
	if maxHours > 0 && delay > int64(maxHours) {
		delay = int64(maxHours)
	}
	t := now.Add(time.Duration(delay) * time.Hour)
	return &t
}

// buildSourceFetchState derives the next persisted state for a source from its
// previous state and the outcome of the current fetch. Pure function — callers
// pass `now` so tests can assert exact timestamps.
func buildSourceFetchState(source models.Source, result models.FetchResult, now time.Time, rc runConfig) database.SourceFetchState {
	state := database.SourceFetchState{ID: source.ID}

	if result.Error == nil {
		// Success (including 304): reset circuit, record fresh validators,
		// stamp last_fetched_at so the adaptive interval advances.
		state.ConsecutiveFailures = 0
		state.CircuitOpenUntil = nil
		if result.ETag != "" {
			v := result.ETag
			state.ETag = &v
		}
		if result.LastModified != "" {
			v := result.LastModified
			state.LastModified = &v
		}
		state.LastFetchedAt = &now
		return state
	}

	// Failure: increment counter, maybe trip the circuit. Preserve existing
	// validators so a transient error doesn't force a full refetch on recovery.
	// Don't stamp last_fetched_at — keeping the old value lets the adaptive
	// interval still retry on the normal cadence.
	state.ConsecutiveFailures = source.ConsecutiveFailures + 1
	state.CircuitOpenUntil = nextCircuitOpenUntil(
		now,
		state.ConsecutiveFailures,
		rc.circuitFailureThreshold,
		rc.circuitBaseBackoffHours,
		rc.circuitMaxBackoffHours,
	)
	state.ETag = source.ETag
	state.LastModified = source.LastModified
	return state
}

// backfillConfig holds parameters for a generic backfill operation.
type backfillConfig[T any] struct {
	name          string
	kind          string // "image" or "content" - passed to BumpBackfillAttempts
	timeout       time.Duration
	limit         int
	maxAttempts   int
	cooldownHours int
	maxWorkers    int
	fetch         func(ctx context.Context, limit, maxAttempts, cooldownHours int) ([]T, error)
	process       func(ctx context.Context, item T) backfillResult
	hashOf        func(item T) string
	bumpAttempts  func(ctx context.Context, hashes []string, kind string) error
	// stampCooldown stamps the retry cooldown for transient failures WITHOUT
	// charging an attempt (migration 040). nil disables it.
	stampCooldown func(ctx context.Context, hashes []string, kind string) error
}

// backfillResult is the per-item outcome of a backfill process step. The
// attempt counter advances only for backfillNoUpdate: transient failures get
// a cooldown stamp without charging an attempt (migration 040), so a
// publisher that always answers 5xx/429 or stalls still advances the cooldown
// and stops crowding the candidate set.
type backfillResult int

const (
	// backfillUpdated: an update was queued; no attempt charged.
	backfillUpdated backfillResult = iota
	// backfillNoUpdate: processed but nothing changed, or the page is
	// permanently unavailable; the attempt counter advances so the item
	// eventually retires.
	backfillNoUpdate
	// backfillRetryLater: the item could not be processed this run because
	// its source's byte budget is exhausted; no attempt charged and no
	// cooldown stamped, it stays a candidate for the next run with a fresh
	// budget.
	backfillRetryLater
	// backfillCooldown: the item failed transiently (5xx/429/timeout/stall).
	// No attempt charged, but last_attempt_at is stamped so the candidate
	// query honors its cooldown instead of reselecting it immediately.
	backfillCooldown
)

// backfillOutcome carries the per-item result out of the worker pool so the
// caller can tell which articles were attempted-but-failed and persist an
// attempt bump for them.
type backfillOutcome struct {
	result backfillResult
	hash   string // url_hash of the attempted item; "" when skipped by cancel
}

// runBackfill executes a generic backfill operation: fetch items, then process
// them concurrently with a worker pool. Returns an error if fetching items fails.
// The baseCtx is derived from the top-level signal-aware context so SIGTERM
// propagates into worker goroutines and in-flight HTTP requests.
func runBackfill[T any](baseCtx context.Context, cfg backfillConfig[T]) error {
	logger.Infof("Starting %s backfill", cfg.name)

	ctx, cancel := context.WithTimeout(baseCtx, cfg.timeout)
	defer cancel()

	items, err := cfg.fetch(ctx, cfg.limit, cfg.maxAttempts, cfg.cooldownHours)
	if err != nil {
		return fmt.Errorf("failed to get items for %s backfill: %w", cfg.name, err)
	}

	logger.Infof("Found %d items needing %s backfill", len(items), cfg.name)

	if len(items) == 0 {
		logger.Infof("No items need %s backfill", cfg.name)
		return nil
	}

	numWorkers := min(cfg.maxWorkers, len(items))
	work := make(chan T, numWorkers*2)
	results := make(chan backfillOutcome, numWorkers*2)
	var wg sync.WaitGroup

	for range numWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range work {
				select {
				case <-ctx.Done():
					// Skipped due to cancellation: empty hash so we don't
					// penalize the article for a shutdown we caused.
					results <- backfillOutcome{result: backfillNoUpdate, hash: ""}
					return
				default:
					results <- backfillOutcome{
						result: cfg.process(ctx, item),
						hash:   cfg.hashOf(item),
					}
				}
			}
		}()
	}

	// Producer runs in its own goroutine so the results consumer (the main
	// loop below) can drain results concurrently with item enqueueing. If
	// they shared a goroutine, the consumer wouldn't start until the
	// producer finished — and the producer can't finish while workers
	// are blocked pushing to a full results channel. That deadlock was the
	// reason the original implementation stalled after exactly 3 worker
	// cycles per goroutine (work_buffer + results_buffer + one stuck push).
	go func() {
		for _, item := range items {
			select {
			case work <- item:
			case <-ctx.Done():
			}
		}
		close(work)
	}()

	go func() {
		wg.Wait()
		close(results)
	}()

	var updatedCount, skippedCount int
	var failedHashes []string
	var cooldownHashes []string
	for r := range results {
		if r.result == backfillUpdated {
			updatedCount++
		} else {
			skippedCount++
			if r.hash != "" {
				switch r.result {
				case backfillNoUpdate:
					failedHashes = append(failedHashes, r.hash)
				case backfillCooldown:
					cooldownHashes = append(cooldownHashes, r.hash)
				}
			}
		}
	}

	// Persist one attempt per failed article so the next run honors the
	// cooldown and eventually gives up once max_attempts is reached. Uses a
	// detached context: a cancelled run's ctx must not discard the bumps.
	if len(failedHashes) > 0 && cfg.bumpAttempts != nil {
		persistCtx, cancelPersist := bookkeepingContext(baseCtx)
		defer cancelPersist()
		if err := cfg.bumpAttempts(persistCtx, failedHashes, cfg.kind); err != nil {
			logger.Warnf("Failed to bump %s backfill attempts: %v", cfg.name, err)
		}
	}

	// Stamp the cooldown for transient failures without charging an attempt.
	// Without this, a publisher that always answers 5xx/429 or stalls never
	// advances last_attempt_at and stays a permanent candidate (the query is
	// LIMIT-bounded with no ORDER BY), crowding out every other article.
	if len(cooldownHashes) > 0 && cfg.stampCooldown != nil {
		persistCtx, cancelPersist := bookkeepingContext(baseCtx)
		defer cancelPersist()
		if err := cfg.stampCooldown(persistCtx, cooldownHashes, cfg.kind); err != nil {
			logger.Warnf("Failed to stamp %s backfill cooldown: %v", cfg.name, err)
		}
	}

	logger.Infof("%s backfill complete: updated=%d, skipped=%d", cfg.name, updatedCount, skippedCount)
	return nil
}

func main() {
	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		logger.Fatalf("Failed to load config: %v", err)
	}

	// Defence-in-depth: scrub the service-role key from the environment so a
	// future bug that exec's a subprocess (or anything that dumps env to
	// logs) can't leak it. cfg.SupabaseKey already holds the live value.
	// On Linux/macOS, Unsetenv with a non-empty name cannot return an error.
	_ = os.Unsetenv("SUPABASE_SERVICE_ROLE_KEY")

	// Apply env-driven per-host rate limit and propagate backfill / circuit
	// knobs through one config bundle instead of package globals.
	rc := newRunConfig(cfg)

	// Initialize components
	var db Store = database.NewClient(cfg)
	rssParser := parser.New(rc.parserRateLimit)

	// Signal-aware root context: SIGINT/SIGTERM cancels in-flight work so
	// GitHub Actions cancellations or runner rotations exit cleanly.
	baseCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Determine command and tag every log line in this run with the same ID
	// so operators can correlate events across goroutines and structured
	// exports (LOG_FORMAT=json).
	command := "fetch"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	runID := newRunID()
	logger.With("run_id", runID, "command", command).Info("run_started")

	switch command {
	case "fetch":
		// Main fetch process below.
	case "cleanup":
		runCleanup(baseCtx, db, cfg)
		return
	case "backfill-images":
		if err := runOGImageBackfill(baseCtx, db, cfg.ImagePruneDays, rc); err != nil && !errors.Is(err, context.Canceled) {
			logger.Fatalf("Image backfill failed: %v", err)
		}
		return
	case "backfill-content":
		if err := runContentBackfill(baseCtx, db, cfg.ContentPruneDays, rc); err != nil && !errors.Is(err, context.Canceled) {
			logger.Fatalf("Content backfill failed: %v", err)
		}
		return
	default:
		logger.Fatalf("unknown command %q: expected fetch, cleanup, backfill-images, or backfill-content", command)
		return
	}

	// Run the main fetch process
	if err := runFetch(baseCtx, db, rssParser, cfg.MaxConcurrent, rc); err != nil && !errors.Is(err, context.Canceled) {
		logger.Fatalf("Fetch failed: %v", err)
	}

	logger.With("run_id", runID, "command", command).Info("run_completed")
}

// runFetch executes the main RSS feed fetching process. It retrieves all active
// sources from the database, processes them concurrently (limited by maxConcurrent),
// and inserts new articles. Progress and results are logged to the fetch_logs table.
//
// Individual source failures are logged but do not cause the function to return
// an error. The function only returns an error for critical failures such as
// being unable to retrieve the source list.
func runFetch(baseCtx context.Context, db Store, rssParser *parser.Parser, maxConcurrent int, rc runConfig) error {
	ctx, cancel := context.WithTimeout(baseCtx, fetchTimeout)
	defer cancel()

	// Create fetch log
	fetchLog, err := db.CreateFetchLog(ctx)
	if err != nil {
		logger.Warnf("Failed to create fetch log: %v", err)
		// Continue anyway, logging is not critical
		fetchLog = &models.FetchLog{
			StartedAt: time.Now(),
			Status:    "running",
			Errors:    []string{},
		}
	}

	// Get active sources
	sources, err := db.GetActiveSources(ctx)
	if err != nil {
		fetchLog.Status = "failed"
		fetchLog.Errors = append(fetchLog.Errors, fmt.Sprintf("Failed to get sources: %v", err))
		persistCtx, cancelPersist := bookkeepingContext(baseCtx)
		defer cancelPersist()
		if logErr := db.UpdateFetchLog(persistCtx, fetchLog); logErr != nil {
			logger.Warnf("Failed to update fetch log: %v", logErr)
		}
		return fmt.Errorf("failed to get sources: %w", err)
	}

	logger.Infof("📡 Found %d sources due for fetch", len(sources))

	// Process sources concurrently with a semaphore
	results := make(chan models.FetchResult, len(sources))
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, maxConcurrent)

	for _, source := range sources {
		wg.Add(1)
		go func(s models.Source) {
			defer wg.Done()
			semaphore <- struct{}{}        // Acquire
			defer func() { <-semaphore }() // Release
			defer func() {
				if r := recover(); r != nil {
					results <- models.FetchResult{
						Source: s,
						Error:  fmt.Errorf("panic in processSource: %v", r),
					}
				}
			}()

			result := processSource(ctx, db, rssParser, s)
			results <- result
		}(source)
	}

	// Close results channel when all goroutines complete
	go func() {
		wg.Wait()
		close(results)
	}()

	// Collect results
	var totalFetched, totalInserted, totalSkipped int
	var errors []string
	var fetchStateUpdates []database.SourceFetchState
	now := time.Now().UTC()

	for result := range results {
		fetchLog.SourcesProcessed++
		totalFetched += result.ArticlesFetched
		totalInserted += result.ArticlesInserted
		totalSkipped += result.ArticlesSkipped

		sourceLog := logger.With(
			"source_id", result.Source.ID,
			"source_name", result.Source.Name,
			"fetched", result.ArticlesFetched,
			"inserted", result.ArticlesInserted,
			"skipped", result.ArticlesSkipped,
			"not_modified", result.NotModified,
		)
		if result.Error != nil {
			errMsg := fmt.Sprintf("%s: %v", result.Source.Name, result.Error)
			errors = append(errors, errMsg)
			// The run was cancelled or timed out: the source did not fail, so
			// leave its stored state alone. Check the run's context, not the
			// error: a per-request timeout on a live run is a real failure.
			if ctx.Err() != nil {
				sourceLog.Warn("source_interrupted", "err", result.Error.Error())
				continue
			}
			sourceLog.Error("source_failed",
				"err", result.Error.Error(),
				"consecutive_failures", result.Source.ConsecutiveFailures+1,
			)
		} else if result.NotModified {
			sourceLog.Info("source_not_modified")
		} else {
			sourceLog.Info("source_succeeded")
		}

		// Persist per-source state for every finished source (success or
		// failure) so the circuit breaker counter advances/resets and cache
		// validators are captured or preserved.
		fetchStateUpdates = append(fetchStateUpdates, buildSourceFetchState(result.Source, result, now, rc))
	}

	// Detached, bounded contexts: these writes must land even if the fetch
	// timed out or SIGTERM cancelled ctx, otherwise every source's cache
	// validators and circuit counters are dropped and the fetch log stays
	// "running". Each write gets its own budget so one slow or hung request
	// cannot consume the deadline for the rest.
	if len(fetchStateUpdates) > 0 {
		stateCtx, cancelState := bookkeepingContext(baseCtx)
		err := db.BatchUpdateSourceFetchState(stateCtx, fetchStateUpdates)
		cancelState()
		if err != nil {
			logger.Warnf("Failed to batch update source fetch state: %v", err)
		}
	}

	// Update fetch log
	fetchLog.ArticlesFetched = totalFetched
	fetchLog.ArticlesInserted = totalInserted
	fetchLog.ArticlesSkipped = totalSkipped
	fetchLog.Errors = errors
	fetchLog.Status = "completed"
	if len(errors) > 0 {
		if fetchLog.SourcesProcessed == len(errors) {
			fetchLog.Status = "failed"
		} else {
			fetchLog.Status = "partial_failure"
		}
	}

	if fetchLog.ID != "" {
		logCtx, cancelLog := bookkeepingContext(baseCtx)
		err := db.UpdateFetchLog(logCtx, fetchLog)
		cancelLog()
		if err != nil {
			logger.Warnf("Failed to update fetch log: %v", err)
		}
	}

	// Print summary
	logger.Infof("📊 Summary: sources=%d, fetched=%d, inserted=%d, skipped=%d, errors=%d",
		fetchLog.SourcesProcessed, totalFetched, totalInserted, totalSkipped, len(errors))

	return nil
}

// processSource fetches and processes a single RSS source. Parses the feed
// with conditional-GET validators, inserts new articles, and passes back the
// response ETag/Last-Modified + NotModified flag so runFetch can persist the
// per-source state (circuit breaker + cache validators) in a batch update.
//
// A 304 Not Modified response is a success (NotModified=true, zero articles,
// nil Error) — the caller resets the circuit and re-records the validators.
func processSource(ctx context.Context, db Store, rssParser *parser.Parser, source models.Source) models.FetchResult {
	result := models.FetchResult{Source: source}

	parseResult, err := rssParser.ParseFeed(ctx, source)
	if err != nil {
		result.Error = fmt.Errorf("parse error: %w", err)
		return result
	}

	result.ETag = parseResult.ETag
	result.LastModified = parseResult.LastModified
	result.NotModified = parseResult.NotModified

	if parseResult.NotModified {
		// Nothing new to insert; still a successful fetch.
		return result
	}

	result.ArticlesFetched = len(parseResult.Articles)

	// InsertArticles detaches each request with its own bounded context (see
	// its doc comment), so this context is only the run's: a cancelled run must
	// not discard the parsed feed, and each request gets a fresh 60s limit
	// with no overall budget. Inserts are deduped by url_hash, so a retry next
	// run is safe.
	inserted, skipped, err := db.InsertArticles(ctx, parseResult.Articles)
	result.ArticlesInserted = inserted
	result.ArticlesSkipped = skipped
	if err != nil {
		result.Error = fmt.Errorf("insert error (partial): %w", err)
	}

	return result
}

// runCleanup removes articles older than the specified retention period and
// prunes image URLs on stale-but-not-yet-deleted rows. It is called from
// `rss-worker cleanup` (cron daily).
//
// Steps, in order:
//  1. CleanupOldArticles — DELETE rows older than cfg.ArticleRetentionDays.
//     Fatal on error: if articles can't be deleted, the table grows
//     unbounded and the watchdog will alert.
//  2. CleanupOldFetchLogs — DELETE fetch_logs rows older than the same window.
//     Non-fatal: monitoring data, not load-bearing.
//  3. CleanupOldImageURLs — NULL out image_url + thumbnail_url on articles
//     older than cfg.ImagePruneDays. Non-fatal: storage reduction is best-
//     effort; failing here is a slope-of-growth concern, not a correctness
//     concern.
//
// If ctx is already cancelled (signal received before we start), skip cleanly.
func runCleanup(ctx context.Context, db Store, cfg *config.Config) {
	if err := ctx.Err(); err != nil {
		logger.Infof("Cleanup skipped: %v", err)
		return
	}

	logger.Infof("🧹 Running cleanup (keeping %d days of articles)", cfg.ArticleRetentionDays)

	deleted, err := db.CleanupOldArticles(ctx, cfg.ArticleRetentionDays)
	if err != nil {
		logger.Fatalf("Cleanup failed: %v", err)
	}

	logger.Infof("✅ Cleanup complete: deleted %d old articles", deleted)

	// Clean up old fetch logs (non-fatal on error)
	logsDeleted, err := db.CleanupOldFetchLogs(ctx, cfg.ArticleRetentionDays)
	if err != nil {
		logger.Warnf("Failed to cleanup old fetch logs: %v", err)
	} else {
		logger.Infof("🧹 Cleaned up %d old fetch logs", logsDeleted)
	}

	// Prune image URLs on articles older than ImagePruneDays (non-fatal).
	// The backfill candidate query uses the same cutoff so the worker won't
	// re-fetch og:images for articles whose URLs were just nulled here.
	imgPruned, err := db.CleanupOldImageURLs(ctx, cfg.ImagePruneDays)
	if err != nil {
		logger.Warnf("Failed to prune old image URLs: %v", err)
	} else {
		logger.Infof("🧹 Pruned image URLs on %d stale articles (>%dd)", imgPruned, cfg.ImagePruneDays)
	}

	// Prune article.content on articles older than ContentPruneDays (non-fatal).
	// DESTRUCTIVE to the iOS article-detail view for the affected age band —
	// iOS must handle NULL content gracefully (placeholder / "view on source" /
	// summary fallback). The backfill candidate query uses the same cutoff so
	// the worker doesn't re-extract content that was just nulled here.
	contentPruned, err := db.CleanupOldContent(ctx, cfg.ContentPruneDays)
	if err != nil {
		logger.Warnf("Failed to prune old content: %v", err)
	} else {
		logger.Infof("🧹 Pruned content on %d stale articles (>%dd)", contentPruned, cfg.ContentPruneDays)
	}
}

// runOGImageBackfill fetches og:image URLs for articles missing high-res
// images and writes them via a single batched RPC at the end of the run.
//
// Per-article extractions are concurrent via the generic backfill runner;
// each successful extraction enqueues an ImageUpdate to an in-memory slice
// rather than issuing a per-row PATCH. The slice is flushed in chunks of
// database.BatchSize after the worker pool drains - turning ~500
// single-row UPDATEs per run into ~10 RPC calls.
//
// imagePruneDays caps how old a candidate article can be. It must match
// cfg.ImagePruneDays (the same value runCleanup feeds into prune_old_image_
// urls) so the backfill candidate set and the prune cutoff stay in lockstep
// — otherwise the worker would re-fetch og:images for articles whose URLs
// were nulled by the daily prune.
func runOGImageBackfill(ctx context.Context, db Store, imagePruneDays int, rc runConfig) error {
	ogExtractor := parser.NewOGImageExtractor(rc.parserRateLimit)

	var (
		mu      sync.Mutex
		pending []database.ImageUpdate
	)
	queue := func(update database.ImageUpdate) {
		mu.Lock()
		pending = append(pending, update)
		mu.Unlock()
	}

	err := runBackfill(ctx, backfillConfig[database.ArticleForBackfill]{
		name:          "og:image",
		kind:          "image",
		timeout:       ogImageBackfillTimeout,
		limit:         ogImageBackfillLimit,
		maxAttempts:   rc.backfillMaxAttempts,
		cooldownHours: rc.backfillCooldownHours,
		maxWorkers:    ogImageBackfillWorkers,
		fetch: func(ctx context.Context, limit, maxAttempts, cooldownHours int) ([]database.ArticleForBackfill, error) {
			return db.GetArticlesNeedingOGImage(ctx, limit, maxAttempts, cooldownHours, imagePruneDays)
		},
		process: func(ctx context.Context, article database.ArticleForBackfill) backfillResult {
			return processOGImageBackfill(ctx, ogExtractor, article, queue)
		},
		hashOf:        func(a database.ArticleForBackfill) string { return a.URLHash },
		bumpAttempts:  db.BumpBackfillAttempts,
		stampCooldown: db.StampBackfillCooldown,
	})

	// Flush whatever was queued even if runBackfill errored or was canceled -
	// partial progress is more valuable than none. Articles whose writes fail
	// here keep `image_url IS NULL` and resurface in the next run's candidate
	// set, so there's no risk of permanent loss. flushUpdates gives each
	// batch its own detached, bounded context.
	if flushErr := flushUpdates(ctx, pending, db.BatchUpdateArticleImages); flushErr != nil {
		logger.Warnf("Failed to flush og:image updates (%d queued): %v", len(pending), flushErr)
	} else if len(pending) > 0 {
		logger.Infof("Flushed %d og:image updates", len(pending))
	}

	return err
}

// classifyBackfillFetchError maps a backfill extract failure to its result.
// Shared by the og:image and content backfills.
//
// A cancelled run (SIGTERM or timeout) defers without stamping a cooldown, so
// the next run is not skipped for 24h. The check is on the run's context, not
// the error: a normal per-request timeout still matches IsTransient and must
// get the cooldown.
func classifyBackfillFetchError(ctx context.Context, articleLog *slog.Logger, err error) backfillResult {
	if ctx.Err() != nil {
		articleLog.Info("backfill_run_cancelled", "err", err.Error())
		return backfillRetryLater
	}
	if parser.IsTransient(err) {
		articleLog.Info("backfill_transient", "err", err.Error())
		return backfillCooldown
	}
	articleLog.Info("backfill_fetch_error", "err", err.Error())
	return backfillNoUpdate
}

// processOGImageBackfill attempts to extract the og:image URL from a single
// article's webpage. If a valid image is found and differs from the current
// image, enqueues an ImageUpdate for the caller to batch-write later.
func processOGImageBackfill(ctx context.Context, ogExtractor *parser.OGImageExtractor, article database.ArticleForBackfill, queue func(database.ImageUpdate)) backfillResult {
	articleLog := logger.With("kind", "og_image", "url_hash", article.URLHash, "url", article.URL)

	ogImage, err := ogExtractor.ExtractOGImage(ctx, article.URL)
	if err != nil {
		return classifyBackfillFetchError(ctx, articleLog, err)
	}

	if ogImage == "" {
		articleLog.Debug("backfill_not_found")
		return backfillNoUpdate
	}

	// Only update if og:image is different from current image
	if article.ImageURL != nil && ogImage == *article.ImageURL {
		articleLog.Debug("backfill_same_image")
		return backfillNoUpdate
	}

	queue(database.ImageUpdate{
		URLHash:  article.URLHash,
		ImageURL: ogImage,
	})
	articleLog.Info("backfill_queued", "og_image", ogImage)
	return backfillUpdated
}

// flushUpdates writes queued updates in chunks of database.BatchSize,
// accumulating per-batch errors so one bad chunk doesn't drop the rest.
// Each batch gets its own detached, bounded context: one deadline must not
// cover the whole flush, and cancellation of the run context must not
// discard the queued work. `flush` is the batch RPC (image or content updates).
func flushUpdates[T any](ctx context.Context, updates []T, flush func(context.Context, []T) error) error {
	if len(updates) == 0 {
		return nil
	}
	var errs []error
	for i := 0; i < len(updates); i += database.BatchSize {
		end := i + database.BatchSize
		if end > len(updates) {
			end = len(updates)
		}
		batchCtx, cancelBatch := bookkeepingContext(ctx)
		err := flush(batchCtx, updates[i:end])
		cancelBatch()
		if err != nil {
			errs = append(errs, fmt.Errorf("batch %d-%d: %w", i, end, err))
		}
	}
	return errors.Join(errs...)
}

// bookkeepingContext detaches a bounded context from cancellation. Writes made
// with it (source fetch state, the fetch log, backfill attempt bumps, queued
// flushes) must complete even after SIGTERM or a fetch/backfill timeout, so
// they cannot inherit the cancelled base context.
func bookkeepingContext(baseCtx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(baseCtx), bookkeepingTimeout)
}

// runContentBackfill extracts full article content for articles that are
// missing the content field and writes the results via the batch RPC at
// the end of the run. Same queue/flush pattern as runOGImageBackfill —
// turns per-row PATCHes into one RPC per chunk.
//
// contentPruneDays caps how old a candidate article can be. It must match
// cfg.ContentPruneDays (the same value runCleanup feeds into prune_old_
// content) so the backfill candidate set and the prune cutoff stay in
// lockstep. Without this match, the worker would re-extract content from
// publishers for hundreds of articles per day whose content was just
// nulled by the daily prune — silently undoing the prune AND draining
// the per-host rate-limit budget.
//
// Each source gets the same per-run byte budget the fetch path applies
// (parser.MaxFeedBytes). Without it this path undoes that bound: the fetch
// path stores articles without content once a feed's budget is spent, and a
// hostile feed can also serve short pages at fetch time and huge ones here.
// An article refused for budget is deferred, not failed: it is not charged a
// backfill attempt, so a later run with a fresh budget can still fill it.
func runContentBackfill(ctx context.Context, db Store, contentPruneDays int, rc runConfig) error {
	contentExtractor := parser.NewContentExtractor(rc.parserRateLimit)

	var (
		mu       sync.Mutex
		pending  []database.ContentUpdate
		spent    = map[string]int{}
		deferred = map[string]bool{}
	)
	queue := func(sourceID string, update database.ContentUpdate) bool {
		mu.Lock()
		defer mu.Unlock()
		if spent[sourceID]+len(update.Content) > parser.MaxFeedBytes {
			deferred[update.URLHash] = true
			return false
		}
		spent[sourceID] += len(update.Content)
		pending = append(pending, update)
		return true
	}
	// Deferred items are reported backfillRetryLater and never reach
	// failedHashes, so no filtering is needed here.
	bumpFailures := func(ctx context.Context, hashes []string, kind string) error {
		return db.BumpBackfillAttempts(ctx, hashes, kind)
	}

	err := runBackfill(ctx, backfillConfig[database.ArticleForContentBackfill]{
		name:          "content",
		kind:          "content",
		timeout:       contentBackfillTimeout,
		limit:         contentBackfillLimit,
		maxAttempts:   rc.backfillMaxAttempts,
		cooldownHours: rc.backfillCooldownHours,
		maxWorkers:    contentBackfillWorkers,
		fetch: func(ctx context.Context, limit, maxAttempts, cooldownHours int) ([]database.ArticleForContentBackfill, error) {
			return db.GetArticlesNeedingContent(ctx, limit, maxAttempts, cooldownHours, contentPruneDays)
		},
		process: func(ctx context.Context, article database.ArticleForContentBackfill) backfillResult {
			return processContentBackfill(ctx, contentExtractor, article, queue)
		},
		hashOf:        func(a database.ArticleForContentBackfill) string { return a.URLHash },
		bumpAttempts:  bumpFailures,
		stampCooldown: db.StampBackfillCooldown,
	})

	// Flush whatever was queued even on error/cancel - same rationale as the
	// image backfill: partial progress beats none, and unflushed articles
	// resurface in the next run's candidate set naturally. flushUpdates
	// gives each batch its own detached, bounded context.
	if flushErr := flushUpdates(ctx, pending, db.BatchUpdateArticleContent); flushErr != nil {
		logger.Warnf("Failed to flush content updates (%d queued): %v", len(pending), flushErr)
	} else if len(pending) > 0 {
		logger.Infof("Flushed %d content updates", len(pending))
	}

	return err
}

// processContentBackfill uses go-readability to extract the main text content
// from a single article's webpage. If valid content is extracted, enqueues
// a ContentUpdate for the caller to batch-write later. queue refuses it once
// the article's source has spent its byte budget for the run; the caller then
// defers it (backfillRetryLater) rather than failing it.
//
// Applies parser.SanitizeContent with the per-source-aware effective cap so
// backfilled content matches what initial-parse writes would have stored -
// without this clamp the backfill path could silently insert arbitrarily
// large content from go-readability, bypassing the parser's defences.
func processContentBackfill(ctx context.Context, contentExtractor *parser.ContentExtractor, article database.ArticleForContentBackfill, queue func(sourceID string, update database.ContentUpdate) bool) backfillResult {
	articleLog := logger.With("kind", "content", "url_hash", article.URLHash, "url", article.URL)

	content, err := contentExtractor.ExtractTextContent(ctx, article.URL)
	if err != nil {
		return classifyBackfillFetchError(ctx, articleLog, err)
	}

	if content == "" {
		articleLog.Debug("backfill_not_found")
		return backfillNoUpdate
	}

	var perSourceCap *int
	if article.Source != nil {
		perSourceCap = article.Source.MaxContentLength
	}
	content = parser.SanitizeContent(content, parser.EffectiveContentCap(perSourceCap))

	if !queue(article.SourceID, database.ContentUpdate{URLHash: article.URLHash, Content: content}) {
		articleLog.Info("backfill_over_source_budget", "source_id", article.SourceID, "chars", len(content))
		return backfillRetryLater
	}
	articleLog.Info("backfill_queued", "chars", len(content))
	return backfillUpdated
}
