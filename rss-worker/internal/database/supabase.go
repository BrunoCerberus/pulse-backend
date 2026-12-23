// Package database provides a client for interacting with the Supabase REST API.
//
// The client handles all database operations including:
//   - Fetching RSS sources
//   - Inserting and updating articles with deduplication via URL hash
//   - Managing fetch logs for monitoring
//   - Cleanup of old articles
//   - Backfill operations for images and content
//
// All operations use the Supabase REST API directly via HTTP, authenticated
// with the service role key for full read/write access.
package database

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/pulsefeed/rss-worker/internal/config"
	"github.com/pulsefeed/rss-worker/internal/httputil"
	"github.com/pulsefeed/rss-worker/internal/logger"
	"github.com/pulsefeed/rss-worker/internal/models"
)

const (
	maxRetries    = 3
	retryBaseWait = 500 * time.Millisecond

	// requestTimeout bounds a single bookkeeping request. It must exceed the
	// HTTP client's own timeout (30s) so a hung request can time out and be
	// retried instead of the context expiring at the same instant.
	requestTimeout = 60 * time.Second
)

// jsonMarshal is json.Marshal indirected through a package variable so tests
// can swap in a failing stub to exercise the defensive err-branches that are
// otherwise unreachable given the statically-typed payloads (see *_test.go).
var jsonMarshal = json.Marshal

// Client handles all Supabase database operations via the REST API.
// It maintains an HTTP client with a 30-second timeout for all requests.
type Client struct {
	baseURL    string       // Supabase REST API base URL (e.g., https://xxx.supabase.co/rest/v1)
	apiKey     string       // Supabase service role key for authentication
	httpClient *http.Client // HTTP client with configured timeout
}

// NewClient creates a new Supabase client.
//
// The HTTP client is configured to REFUSE redirects (maxRedirects = 0). The
// client authenticates with the service-role key in both Authorization and the
// custom `apikey` header (setHeaders). Go strips Authorization on a cross-host
// redirect but FORWARDS custom headers like `apikey`, so following a redirect
// to an attacker- or typo-controlled host would leak the crown-jewel key.
// PostgREST never legitimately 3xx-redirects, so refusing is safe: a redirect
// surfaces as a non-2xx status the callers already treat as an error.
func NewClient(cfg *config.Config) *Client {
	return &Client{
		baseURL:    cfg.SupabaseURL + "/rest/v1",
		apiKey:     cfg.SupabaseKey,
		httpClient: httputil.NewClientWithRedirectLimit(30*time.Second, 0),
	}
}

// GetActiveSources retrieves all active RSS sources with embedded category info.
// Uses PostgREST embedding to include category name and slug.
// Filters out sources that aren't due for fetching based on their fetch_interval_hours.
// Also skips sources whose circuit breaker is open (migration 019): the PostgREST
// `or=(circuit_open_until.is.null,circuit_open_until.lt.{now})` filter keeps only
// sources with no trip or whose cool-off window has elapsed.
func (c *Client) GetActiveSources(ctx context.Context) ([]models.Source, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	url := fmt.Sprintf(
		"%s/sources?is_active=eq.true&select=*,categories(name,slug)&or=(circuit_open_until.is.null,circuit_open_until.lt.%s)",
		c.baseURL, now,
	)

	var allSources []models.Source
	if err := c.call(ctx, http.MethodGet, url, nil, "failed to get sources", okStatus(http.StatusOK), nil, &allSources); err != nil {
		return nil, err
	}

	// Filter to sources due for fetching
	sources := make([]models.Source, 0, len(allSources))
	for _, s := range allSources {
		if s.ShouldFetch() {
			sources = append(sources, s)
		}
	}

	return sources, nil
}

// ImageUpdate holds a url_hash and image_url pair for batch image updates.
type ImageUpdate struct {
	URLHash  string `json:"url_hash"`
	ImageURL string `json:"image_url"`
}

// BatchSize is the chunk size for PostgREST batch writes (article inserts
// and backfill flushes). 50 keeps the JSON payload comfortably under
// PostgREST/Supabase limits.
const BatchSize = 50

// InsertArticles inserts multiple articles in batches via POST with JSON arrays.
// Uses PostgREST's on_conflict=url_hash with ignore-duplicates to handle deduplication.
// After inserting, batch-updates image_url for any articles where og:image differs from thumbnail.
//
// Each batch (and the trailing image update) is a separate request with its own
// detached, bounded context: inserts are bookkeeping writes that must survive a
// cancelled run context, and one slow batch must not consume the deadline for
// the rest. Inserts are deduped by url_hash, so re-running is safe.
func (c *Client) InsertArticles(ctx context.Context, articles []*models.Article) (inserted int, skipped int, err error) {
	if len(articles) == 0 {
		return 0, 0, nil
	}

	// Build a set of all url_hashes being inserted
	allHashes := make(map[string]*models.Article, len(articles))
	for _, a := range articles {
		allHashes[a.URLHash] = a
	}

	// Insert in batches of BatchSize
	insertedHashes := make(map[string]struct{})
	var batchErrors []error
	for i := 0; i < len(articles); i += BatchSize {
		end := i + BatchSize
		if end > len(articles) {
			end = len(articles)
		}
		batch := articles[i:end]

		batchCtx, cancelBatch := detachContext(ctx)
		hashes, batchErr := c.insertArticleBatch(batchCtx, batch)
		cancelBatch()
		if batchErr != nil {
			logger.Errorf("[DB] Error inserting batch of %d articles: %v", len(batch), batchErr)
			batchErrors = append(batchErrors, fmt.Errorf("batch %d-%d: %w", i, end, batchErr))
			continue
		}
		for _, h := range hashes {
			insertedHashes[h] = struct{}{}
		}
	}

	inserted = len(insertedHashes)
	skipped = len(articles) - inserted

	// Batch-update image_url for skipped articles that have a better og:image
	var imageUpdates []ImageUpdate
	for _, article := range articles {
		if _, wasInserted := insertedHashes[article.URLHash]; wasInserted {
			continue
		}
		hasOGImage := article.ImageURL != nil && *article.ImageURL != "" &&
			(article.ThumbnailURL == nil || *article.ImageURL != *article.ThumbnailURL)
		if hasOGImage {
			imageUpdates = append(imageUpdates, ImageUpdate{
				URLHash:  article.URLHash,
				ImageURL: *article.ImageURL,
			})
		}
	}

	if len(imageUpdates) > 0 {
		updateCtx, cancelUpdate := detachContext(ctx)
		defer cancelUpdate()
		if updateErr := c.BatchUpdateArticleImages(updateCtx, imageUpdates); updateErr != nil {
			logger.Warnf("[DB] Failed to batch-update images: %v", updateErr)
		}
	}

	return inserted, skipped, errors.Join(batchErrors...)
}

// insertArticleBatch inserts a batch of articles and returns the url_hashes of newly inserted rows.
func (c *Client) insertArticleBatch(ctx context.Context, batch []*models.Article) ([]string, error) {
	url := fmt.Sprintf("%s/articles?on_conflict=url_hash&select=url_hash", c.baseURL)

	data, err := jsonMarshal(batch)
	if err != nil {
		return nil, err
	}

	var inserted []struct {
		URLHash string `json:"url_hash"`
	}
	err = c.call(ctx, http.MethodPost, url, data, "batch insert failed", okStatus(http.StatusCreated),
		[]map[string]string{{"Prefer": "resolution=ignore-duplicates,return=representation"}}, &inserted)
	if err != nil {
		return nil, err
	}

	hashes := make([]string, len(inserted))
	for i, row := range inserted {
		hashes[i] = row.URLHash
	}
	return hashes, nil
}

// BatchUpdateArticleImages updates image_url for multiple articles via RPC.
func (c *Client) BatchUpdateArticleImages(ctx context.Context, updates []ImageUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	return c.callRPC(ctx, "batch_update_article_images", map[string]interface{}{"updates": updates},
		"batch image update failed", okStatus(http.StatusOK), nil)
}

// SourceFetchState is the per-source state persisted after each fetch cycle.
// Passed to BatchUpdateSourceFetchState so one RPC call can record different
// outcomes across sources: success with fresh ETag, success-304 with preserved
// ETag, or failure with incremented counter and possible circuit trip.
//
// Nil pointer fields serialize to JSON null, which jsonb_to_recordset interprets
// as NULL in the UPDATE - this is how a successful fetch with no ETag header
// (or a circuit that should close) clears the column.
type SourceFetchState struct {
	ID                  string     `json:"id"`
	ETag                *string    `json:"etag"`
	LastModified        *string    `json:"last_modified"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	CircuitOpenUntil    *time.Time `json:"circuit_open_until"`
	LastFetchedAt       *time.Time `json:"last_fetched_at"`
}

// BatchUpdateSourceFetchState calls the batch_update_source_fetch_state RPC
// (migration 020) to persist per-source state - cache validators, failure
// counter, and circuit cool-off - in a single round-trip.
func (c *Client) BatchUpdateSourceFetchState(ctx context.Context, updates []SourceFetchState) error {
	if len(updates) == 0 {
		return nil
	}
	return c.callRPC(ctx, "batch_update_source_fetch_state", map[string]interface{}{"updates": updates},
		"batch update source fetch state failed", okStatus(http.StatusOK), nil)
}

// CreateFetchLog creates a new fetch log entry. Uses callNoRetry: this is a
// non-idempotent POST, and a retry after a gateway 502/503/504 or a network
// error could leave a second "running" row that never completes. A single
// failed attempt is logged and the run proceeds without a fetch log.
func (c *Client) CreateFetchLog(ctx context.Context) (*models.FetchLog, error) {
	log := &models.FetchLog{
		StartedAt: time.Now().UTC(),
		Status:    "running",
		Errors:    []string{},
	}

	data, err := jsonMarshal(log)
	if err != nil {
		return nil, err
	}

	var logs []models.FetchLog
	err = c.callNoRetry(ctx, http.MethodPost, c.baseURL+"/fetch_logs", data, "failed to create fetch log",
		okStatus(http.StatusCreated), []map[string]string{{"Prefer": "return=representation"}}, &logs)
	if err != nil {
		return nil, err
	}

	if len(logs) == 0 {
		return nil, errors.New("no fetch log returned")
	}

	return &logs[0], nil
}

// UpdateFetchLog updates a fetch log with final results
func (c *Client) UpdateFetchLog(ctx context.Context, log *models.FetchLog) error {
	now := time.Now().UTC()
	log.CompletedAt = &now

	data, err := jsonMarshal(log)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/fetch_logs?id=eq.%s", c.baseURL, log.ID)
	return c.call(ctx, http.MethodPatch, url, data, "failed to update fetch log",
		okStatus(http.StatusOK, http.StatusNoContent), nil, nil)
}

// CleanupOldArticles removes articles older than the specified days
func (c *Client) CleanupOldArticles(ctx context.Context, daysToKeep int) (int, error) {
	var count int
	err := c.callRPCNoRetry(ctx, "cleanup_old_articles", map[string]int{"days_to_keep": daysToKeep},
		"failed to cleanup articles", okStatus(http.StatusOK), &count)
	return count, err
}

// isRetryable returns true for HTTP status codes that indicate a transient error.
func isRetryable(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests ||
		statusCode == http.StatusBadGateway ||
		statusCode == http.StatusServiceUnavailable ||
		statusCode == http.StatusGatewayTimeout
}

// doOnce issues exactly one HTTP request with no retry. Returned response
// body is left open for the caller.
func (c *Client) doOnce(ctx context.Context, method, url string, body []byte, extraHeaders []map[string]string) (*http.Response, error) {
	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		return nil, err
	}
	c.setHeaders(req)
	for _, headers := range extraHeaders {
		for k, v := range headers {
			req.Header.Set(k, v)
		}
	}

	return c.httpClient.Do(req)
}

// doWithRetry executes an HTTP request with exponential backoff retry for transient errors.
// Retries up to maxRetries times on 429/502/503/504 with 500ms, 1s, 2s delays.
// Optional extraHeaders are applied to each request attempt. Both the request
// and the backoff wait honor ctx, so cancellation (SIGTERM, fetch timeout)
// aborts the retry loop immediately instead of sleeping through it.
func (c *Client) doWithRetry(ctx context.Context, method, url string, body []byte, extraHeaders ...map[string]string) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		resp, err := c.doOnce(ctx, method, url, body, extraHeaders)
		if err != nil {
			lastErr = err
			if attempt < maxRetries && !sleepCtx(ctx, retryWait(attempt)) {
				return nil, ctx.Err()
			}
			continue
		}

		if !isRetryable(resp.StatusCode) {
			return resp, nil
		}

		// Drain and close body before retrying
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		lastErr = fmt.Errorf("retryable status: %s", resp.Status)

		if attempt < maxRetries {
			wait := retryWait(attempt)
			logger.Warnf("[DB] Retryable error %d on %s %s, retrying in %v", resp.StatusCode, method, url, wait)
			if !sleepCtx(ctx, wait) {
				return nil, ctx.Err()
			}
		}
	}
	return nil, fmt.Errorf("request failed after %d retries: %w", maxRetries, lastErr)
}

// retryWait returns the backoff delay for the given retry attempt index
// (0 = 500ms, 1 = 1s, 2 = 2s).
func retryWait(attempt int) time.Duration {
	return retryBaseWait * time.Duration(1<<uint(attempt))
}

// sleepCtx waits for d, returning false early if ctx is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// detachContext returns a context detached from cancellation, bounded by
// requestTimeout. Bookkeeping writes (article inserts and their batch updates)
// must survive a cancelled run context; each request gets its own budget so one
// hung request cannot consume the deadline for the rest of the write.
func detachContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
}

// okStatus returns a predicate accepting exactly the given status codes.
func okStatus(codes ...int) []int {
	return codes
}

// call issues an HTTP request via doWithRetry, validates the response status
// against expected, and decodes the body into target (nil discards it). desc
// prefixes error messages so operators can tell operations apart. extraHeaders
// are applied to every attempt.
func (c *Client) call(ctx context.Context, method, url string, body []byte, desc string, expected []int, extraHeaders []map[string]string, target any) error {
	resp, err := c.doWithRetry(ctx, method, url, body, extraHeaders...)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return validateResponse(resp, desc, expected, target)
}

// callNoRetry issues exactly one HTTP request, then validates and decodes it
// the same way call does. Use it for non-idempotent POSTs where a retry could
// duplicate the write.
func (c *Client) callNoRetry(ctx context.Context, method, url string, body []byte, desc string, expected []int, extraHeaders []map[string]string, target any) error {
	resp, err := c.doOnce(ctx, method, url, body, extraHeaders)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return validateResponse(resp, desc, expected, target)
}

// validateResponse checks the status against expected and decodes the body
// into target (nil discards it). The caller owns closing resp.Body.
func validateResponse(resp *http.Response, desc string, expected []int, target any) error {
	if !slices.Contains(expected, resp.StatusCode) {
		return fmt.Errorf("%s: %s - %s", desc, resp.Status, readErrorBody(resp))
	}
	if target != nil {
		if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
			return fmt.Errorf("decode %s response: %w", desc, err)
		}
	}
	return nil
}

// callRPC POSTs a JSON payload to a Supabase RPC function, with the same retry
// and status-validation behavior as call. target may be nil to discard the
// response body.
func (c *Client) callRPC(ctx context.Context, name string, payload any, desc string, expected []int, target any) error {
	data, err := jsonMarshal(payload)
	if err != nil {
		return fmt.Errorf("%s: %w", desc, err)
	}
	return c.call(ctx, http.MethodPost, c.baseURL+"/rpc/"+name, data, desc, expected, nil, target)
}

// callRPCNoRetry POSTs a JSON payload to a Supabase RPC function with exactly
// one HTTP request. Use it for RPCs that may take minutes server-side (the
// cleanup/prune batch loops) where a client-side retry would re-enter a query
// whose first attempt is still running.
func (c *Client) callRPCNoRetry(ctx context.Context, name string, payload any, desc string, expected []int, target any) error {
	data, err := jsonMarshal(payload)
	if err != nil {
		return fmt.Errorf("%s: %w", desc, err)
	}
	return c.callNoRetry(ctx, http.MethodPost, c.baseURL+"/rpc/"+name, data, desc, expected, nil, target)
}

// CleanupOldImageURLs nulls image_url + thumbnail_url on articles older than
// daysToKeep via the prune_old_image_urls RPC (migration 031). Returns the
// total row count touched across all batches.
//
// Storage win is gradual: PostgreSQL UPDATE creates dead tuples reclaimed
// only at the next VACUUM / row deletion. The full benefit shows up over the
// 7-day cleanup_old_articles cycle, not on this RPC call.
func (c *Client) CleanupOldImageURLs(ctx context.Context, daysToKeep int) (int, error) {
	var count int
	err := c.callRPCNoRetry(ctx, "prune_old_image_urls", map[string]int{"days_to_keep": daysToKeep},
		"failed to prune image URLs", okStatus(http.StatusOK), &count)
	return count, err
}

// CleanupOldContent nulls articles.content on rows older than daysToKeep via
// the prune_old_content RPC (migration 032). Returns total rows touched.
//
// DESTRUCTIVE to the iOS article-detail view for the affected age band -
// iOS reads articles_with_source directly and gets NULL content back for
// pruned rows. Must be paired with iOS-side fallback (placeholder / "View
// on source" link / summary-only render) before the daily cleanup invokes
// it in production.
func (c *Client) CleanupOldContent(ctx context.Context, daysToKeep int) (int, error) {
	var count int
	err := c.callRPCNoRetry(ctx, "prune_old_content", map[string]int{"days_to_keep": daysToKeep},
		"failed to prune content", okStatus(http.StatusOK), &count)
	return count, err
}

// CleanupOldFetchLogs removes fetch log entries older than the specified days.
// Uses Supabase REST API DELETE with date filter.
func (c *Client) CleanupOldFetchLogs(ctx context.Context, daysToKeep int) (int, error) {
	cutoff := time.Now().UTC().AddDate(0, 0, -daysToKeep).Format(time.RFC3339)
	url := fmt.Sprintf("%s/fetch_logs?started_at=lt.%s", c.baseURL, cutoff)

	var deleted []json.RawMessage
	err := c.call(ctx, http.MethodDelete, url, nil, "failed to cleanup fetch logs",
		okStatus(http.StatusOK), []map[string]string{{"Prefer": "return=representation"}}, &deleted)
	if err != nil {
		return 0, err
	}

	return len(deleted), nil
}

// setHeaders sets the required Supabase headers
func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("apikey", c.apiKey)
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
}

// readErrorBody reads and returns the response body as a string for error reporting.
// It silently handles read errors since this is only used in error paths.
func readErrorBody(resp *http.Response) string {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return string(body)
}

// ArticleForBackfill represents minimal article data needed for og:image backfill.
// Only the fields required for fetching images are included to minimize data
// transfer from the database.
type ArticleForBackfill struct {
	URLHash  string  `json:"url_hash"`  // SHA256 hash of URL, used as unique identifier
	URL      string  `json:"url"`       // Original article URL to fetch og:image from
	ImageURL *string `json:"image_url"` // Current image URL (may be low-res or nil)
}

// ArticleForContentBackfill represents minimal article data needed for content extraction.
// Only the fields required for fetching article content are included.
type ArticleForContentBackfill struct {
	URLHash string `json:"url_hash"` // SHA256 hash of URL, used as unique identifier
	URL     string `json:"url"`      // Original article URL to extract content from

	// SourceID keys the backfill's per-source byte budget (C-LIMITS).
	SourceID string `json:"source_id"`

	// Source is the PostgREST-embedded sub-object returned by
	// ?select=...,sources(max_content_length). Surfaces only the cap so the
	// backfill clamp can apply the same MIN(source-cap, global-cap) rule the
	// initial-parse path uses. nil if PostgREST omits the embed (e.g. when
	// the row's source_id resolves to a deleted source - defensive).
	// PostgREST resolves the embed via the articles→sources FK; the outer
	// select does not need to project source_id for the join to work.
	Source *EmbeddedSourceCap `json:"sources,omitempty"`
}

// EmbeddedSourceCap holds the minimal source projection embedded in
// ArticleForContentBackfill responses.
type EmbeddedSourceCap struct {
	MaxContentLength *int `json:"max_content_length"`
}

// GetArticlesNeedingOGImage retrieves articles that need og:image backfill
// (where image_url equals thumbnail_url, is null, or contains low-res indicators).
// Excludes articles whose attempt counter is at maxAttempts or whose last attempt
// was within cooldownHours - this prevents the worker from re-fetching dead URLs
// on every cron tick (see migration 018).
//
// maxAgeDays additionally excludes articles whose created_at is older than the
// prune cutoff (migration 031). Must match cfg.ImagePruneDays so the backfill
// candidate set and the prune cutoff stay in lockstep - otherwise the worker
// would re-fetch og:images for articles whose URLs were just nulled by prune.
// maxAgeDays <= 0 disables the age filter (used by tests that don't care).
func (c *Client) GetArticlesNeedingOGImage(ctx context.Context, limit, maxAttempts, cooldownHours, maxAgeDays int) ([]ArticleForBackfill, error) {
	cutoff := time.Now().UTC().Add(-time.Duration(cooldownHours) * time.Hour).Format(time.RFC3339)
	andClauses := fmt.Sprintf(
		"or(image_url.is.null,image_url.eq.thumbnail_url,image_url.like.*width=140*),image_backfill_attempts.lt.%d,or(image_backfill_last_attempt_at.is.null,image_backfill_last_attempt_at.lt.%s)",
		maxAttempts, cutoff,
	)
	if maxAgeDays > 0 {
		ageCutoff := time.Now().UTC().AddDate(0, 0, -maxAgeDays).Format(time.RFC3339)
		andClauses += ",created_at.gte." + ageCutoff
	}
	filter := "and=(" + andClauses + ")"
	url := fmt.Sprintf("%s/articles?select=url_hash,url,image_url&%s&limit=%d", c.baseURL, filter, limit)

	var articles []ArticleForBackfill
	if err := c.call(ctx, http.MethodGet, url, nil, "failed to get articles", okStatus(http.StatusOK), nil, &articles); err != nil {
		return nil, err
	}

	return articles, nil
}

// GetArticlesNeedingContent retrieves articles that need content backfill
// (where content is null or empty). Excludes articles that exhausted maxAttempts
// or had an attempt within cooldownHours (see migration 018).
//
// maxAgeDays additionally excludes articles older than the prune cutoff
// (migration 032). Must match cfg.ContentPruneDays so the backfill candidate
// set and the prune cutoff stay in lockstep - without this, backfill would
// re-extract content from publishers for hundreds of articles per day whose
// content was just nulled by prune, silently undoing the prune AND burning
// the per-host rate-limit budget. maxAgeDays <= 0 disables the filter
// (used by tests).
func (c *Client) GetArticlesNeedingContent(ctx context.Context, limit, maxAttempts, cooldownHours, maxAgeDays int) ([]ArticleForContentBackfill, error) {
	cutoff := time.Now().UTC().Add(-time.Duration(cooldownHours) * time.Hour).Format(time.RFC3339)
	andClauses := fmt.Sprintf(
		"or(content.is.null,content.eq.),content_backfill_attempts.lt.%d,or(content_backfill_last_attempt_at.is.null,content_backfill_last_attempt_at.lt.%s)",
		maxAttempts, cutoff,
	)
	if maxAgeDays > 0 {
		ageCutoff := time.Now().UTC().AddDate(0, 0, -maxAgeDays).Format(time.RFC3339)
		andClauses += ",created_at.gte." + ageCutoff
	}
	filter := "and=(" + andClauses + ")"
	url := fmt.Sprintf("%s/articles?select=url_hash,url,source_id,sources(max_content_length)&%s&limit=%d", c.baseURL, filter, limit)

	var articles []ArticleForContentBackfill
	if err := c.call(ctx, http.MethodGet, url, nil, "failed to get articles", okStatus(http.StatusOK), nil, &articles); err != nil {
		return nil, err
	}

	return articles, nil
}

// BumpBackfillAttempts increments the attempt counter and stamps last_attempt_at
// for all given url_hashes via the bump_backfill_attempts RPC (migration 018).
// kind selects which column pair is updated: "image" or "content".
//
// Call this with hashes of articles whose backfill attempt failed so they get
// excluded from the next run until the cooldown elapses.
func (c *Client) BumpBackfillAttempts(ctx context.Context, urlHashes []string, kind string) error {
	if len(urlHashes) == 0 {
		return nil
	}
	return c.callRPC(ctx, "bump_backfill_attempts", map[string]interface{}{"url_hashes": urlHashes, "kind": kind},
		"bump backfill attempts failed", okStatus(http.StatusOK), nil)
}

// StampBackfillCooldown stamps last_attempt_at (the retry cooldown) for the
// given url_hashes WITHOUT incrementing the attempt counter, via the
// stamp_backfill_cooldown RPC (migration 040). kind selects which column pair
// is updated: "image" or "content".
//
// Call this for articles whose fetch failed transiently (5xx/429/timeout): they
// should not burn an attempt, but they must still advance the cooldown so a
// persistently failing publisher stops filling the candidate query.
func (c *Client) StampBackfillCooldown(ctx context.Context, urlHashes []string, kind string) error {
	if len(urlHashes) == 0 {
		return nil
	}
	return c.callRPC(ctx, "stamp_backfill_cooldown", map[string]interface{}{"url_hashes": urlHashes, "kind": kind},
		"stamp backfill cooldown failed", okStatus(http.StatusOK), nil)
}

// ContentUpdate holds a url_hash and content pair for batch content updates.
type ContentUpdate struct {
	URLHash string `json:"url_hash"`
	Content string `json:"content"`
}

// BatchUpdateArticleContent updates the content field for multiple articles
// via the batch_update_article_content RPC (migration 026). Mirrors the
// shape of BatchUpdateArticleImages - turns the per-row PATCH in the
// content backfill loop into one round-trip per chunk.
func (c *Client) BatchUpdateArticleContent(ctx context.Context, updates []ContentUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	return c.callRPC(ctx, "batch_update_article_content", map[string]interface{}{"updates": updates},
		"batch content update failed", okStatus(http.StatusOK), nil)
}
