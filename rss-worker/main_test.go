package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pulsefeed/rss-worker/internal/config"
	"github.com/pulsefeed/rss-worker/internal/database"
	"github.com/pulsefeed/rss-worker/internal/httputil"
	"github.com/pulsefeed/rss-worker/internal/logger"
	"github.com/pulsefeed/rss-worker/internal/models"
	"github.com/pulsefeed/rss-worker/internal/parser"
)

// TestMain gives the test binary a "run main() instead of tests" mode, keyed
// off the RSS_WORKER_TEST_MAIN env var. Subprocess tests re-invoke the test
// binary with that var set to exercise main() and runCleanup's Fatalf path.
//
// SetAllowLoopback(true) is enabled for both the test process and any
// re-entered subprocess so httptest.Server (127.0.0.1) is reachable. The
// production binary never executes TestMain, so the default (loopback
// blocked) holds in production.
func TestMain(m *testing.M) {
	httputil.SetAllowLoopback(true)
	switch os.Getenv("RSS_WORKER_TEST_MAIN") {
	case "main":
		// Strip -test.* flags from os.Args so main() only sees its own args.
		filtered := []string{os.Args[0]}
		for _, a := range os.Args[1:] {
			if strings.HasPrefix(a, "-test.") {
				continue
			}
			filtered = append(filtered, a)
		}
		os.Args = filtered
		main()
		return // unreached if main Fatalf's
	case "runCleanup":
		// Run runCleanup with a failing store so Fatalf's os.Exit(1) fires.
		runCleanup(context.Background(), &mockStore{cleanupErr: errors.New("forced")}, &config.Config{ArticleRetentionDays: 30, ImagePruneDays: 3, ContentPruneDays: 2})
		return
	}
	defer httputil.SetAllowLoopback(false)
	os.Exit(m.Run())
}

func newTestDBClient(server *httptest.Server) *database.Client {
	cfg := &config.Config{
		SupabaseURL: server.URL,
		SupabaseKey: "test-api-key",
	}
	return database.NewClient(cfg)
}

// --- processOGImageBackfill tests ---

// captureQueue returns a queue closure that appends to a shared slice the
// caller can inspect after the run.
func captureQueue() (func(database.ImageUpdate), *[]database.ImageUpdate) {
	var queued []database.ImageUpdate
	return func(u database.ImageUpdate) { queued = append(queued, u) }, &queued
}

func TestProcessOGImageBackfill_Success(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/new-og.jpg"></head></html>`))
	}))
	defer webServer.Close()

	ogExtractor := parser.NewOGImageExtractor(parser.RateLimit{})
	article := database.ArticleForBackfill{
		URLHash: "hash-1",
		URL:     webServer.URL,
	}
	queue, queued := captureQueue()

	result := processOGImageBackfill(context.Background(), ogExtractor, article, queue)

	if result != backfillUpdated {
		t.Errorf("expected backfillUpdated (queued), got %v", result)
	}
	if len(*queued) != 1 || (*queued)[0].URLHash != "hash-1" || (*queued)[0].ImageURL != "https://example.com/new-og.jpg" {
		t.Errorf("expected one ImageUpdate for hash-1, got %+v", *queued)
	}
}

func TestProcessOGImageBackfill_NoOGImage(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><title>No OG</title></head></html>`))
	}))
	defer webServer.Close()

	ogExtractor := parser.NewOGImageExtractor(parser.RateLimit{})
	article := database.ArticleForBackfill{
		URLHash: "hash-1",
		URL:     webServer.URL,
	}
	queue, queued := captureQueue()

	result := processOGImageBackfill(context.Background(), ogExtractor, article, queue)

	if result != backfillNoUpdate {
		t.Errorf("expected backfillNoUpdate (no og:image), got %v", result)
	}
	if len(*queued) != 0 {
		t.Errorf("expected no updates queued, got %+v", *queued)
	}
}

func TestProcessOGImageBackfill_SameImage(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/same.jpg"></head></html>`))
	}))
	defer webServer.Close()

	ogExtractor := parser.NewOGImageExtractor(parser.RateLimit{})
	existingImage := "https://example.com/same.jpg"
	article := database.ArticleForBackfill{
		URLHash:  "hash-1",
		URL:      webServer.URL,
		ImageURL: &existingImage,
	}
	queue, queued := captureQueue()

	result := processOGImageBackfill(context.Background(), ogExtractor, article, queue)

	if result != backfillNoUpdate {
		t.Errorf("expected backfillNoUpdate (same image), got %v", result)
	}
	if len(*queued) != 0 {
		t.Errorf("expected no updates queued, got %+v", *queued)
	}
}

func TestProcessOGImageBackfill_ExtractError(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer webServer.Close()

	ogExtractor := parser.NewOGImageExtractor(parser.RateLimit{})
	article := database.ArticleForBackfill{
		URLHash: "hash-1",
		URL:     webServer.URL,
	}
	queue, queued := captureQueue()

	result := processOGImageBackfill(context.Background(), ogExtractor, article, queue)

	if result != backfillCooldown {
		t.Errorf("expected backfillCooldown (500 is transient), got %v", result)
	}
	if len(*queued) != 0 {
		t.Errorf("expected no updates queued, got %+v", *queued)
	}
}

// A run that was cancelled (SIGTERM or timeout) must defer in-progress pages
// without stamping a cooldown: a 24h cooldown could make the next daily run
// skip pages that never actually failed.
func TestProcessOGImageBackfill_CancelledRunDefers(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer webServer.Close()

	ogExtractor := parser.NewOGImageExtractor(parser.RateLimit{})
	article := database.ArticleForBackfill{
		URLHash: "hash-1",
		URL:     webServer.URL,
	}
	queue, _ := captureQueue()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // SIGTERM before the fetch starts

	if got := processOGImageBackfill(ctx, ogExtractor, article, queue); got != backfillRetryLater {
		t.Errorf("cancelled run: got %v, want backfillRetryLater", got)
	}
}

// Table test for the shared backfill error classifier: only the run's own
// cancellation defers, while a per-request client timeout or any transient
// failure still gets the cooldown.
func TestClassifyBackfillFetchError(t *testing.T) {
	// A stalled server whose handler returns when the request is cancelled, so
	// closing the server does not hang.
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer webServer.Close()

	// ~50ms client timeout: the request times out while the run context is live.
	client := httputil.NewRateLimitedClient(50*time.Millisecond, 100.0, 10, 0)
	_, timeoutErr := client.Get(webServer.URL)
	if timeoutErr == nil {
		t.Fatal("expected a client timeout, got nil")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // SIGTERM before the fetch starts

	for _, tt := range []struct {
		name string
		ctx  context.Context
		err  error
		want backfillResult
	}{
		{"cancelled run defers", ctx, errors.New("anything"), backfillRetryLater},
		{"client timeout on a live run cools down", context.Background(), timeoutErr, backfillCooldown},
		{"500 FetchError cools down", context.Background(), &parser.FetchError{URL: "https://example.com", Status: 500}, backfillCooldown},
		{"permanent error retires", context.Background(), errors.New("readability: too many elements to parse"), backfillNoUpdate},
	} {
		t.Run(tt.name, func(t *testing.T) {
			articleLog := logger.With("kind", "og_image")
			if got := classifyBackfillFetchError(tt.ctx, articleLog, tt.err); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// --- flushUpdates (image path) tests ---

func TestFlushImageUpdates_BatchesAndCallsRPC(t *testing.T) {
	db := &mockStore{}
	// 120 updates → expect 3 batches: 50, 50, 20.
	updates := make([]database.ImageUpdate, 120)
	for i := range updates {
		updates[i] = database.ImageUpdate{URLHash: fmt.Sprintf("h-%d", i), ImageURL: "u"}
	}

	if err := flushUpdates(context.Background(), updates, db.BatchUpdateArticleImages); err != nil {
		t.Fatalf("flushUpdates error: %v", err)
	}
	if got := len(db.batchedImages); got != 120 {
		t.Errorf("batched count = %d, want 120", got)
	}
}

func TestFlushImageUpdates_EmptyIsNoop(t *testing.T) {
	db := &mockStore{batchImagesErr: errors.New("should not be called")}
	if err := flushUpdates(context.Background(), nil, db.BatchUpdateArticleImages); err != nil {
		t.Errorf("flushUpdates(nil) error: %v", err)
	}
	if len(db.batchedImages) != 0 {
		t.Errorf("expected no RPC call on empty input, got %+v", db.batchedImages)
	}
}

func TestFlushImageUpdates_PropagatesBatchError(t *testing.T) {
	db := &mockStore{batchImagesErr: errors.New("boom")}
	err := flushUpdates(context.Background(), []database.ImageUpdate{{URLHash: "h-1", ImageURL: "u"}}, db.BatchUpdateArticleImages)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

// --- processContentBackfill tests ---

// captureContentQueue returns a queue closure that appends to a shared slice
// the caller can inspect after the run.
func captureContentQueue() (func(string, database.ContentUpdate) bool, *[]database.ContentUpdate) {
	var queued []database.ContentUpdate
	return func(_ string, u database.ContentUpdate) bool { queued = append(queued, u); return true }, &queued
}

func TestProcessContentBackfill_Success(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head><title>Article</title></head><body><article><p>This is the full article content that is definitely long enough to be extracted by the readability parser. It needs to be well over one hundred characters to pass the length threshold check.</p></article></body></html>`))
	}))
	defer webServer.Close()

	contentExtractor := parser.NewContentExtractor(parser.RateLimit{})
	article := database.ArticleForContentBackfill{
		URLHash: "hash-1",
		URL:     webServer.URL,
	}
	queue, queued := captureContentQueue()

	result := processContentBackfill(context.Background(), contentExtractor, article, queue)

	if result != backfillUpdated {
		t.Errorf("expected backfillUpdated (queued), got %v", result)
	}
	if len(*queued) != 1 || (*queued)[0].URLHash != "hash-1" || (*queued)[0].Content == "" {
		t.Errorf("expected one ContentUpdate for hash-1 with non-empty content, got %+v", *queued)
	}
}

func TestProcessContentBackfill_EmptyContent(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><body><p>Short.</p></body></html>`))
	}))
	defer webServer.Close()

	contentExtractor := parser.NewContentExtractor(parser.RateLimit{})
	article := database.ArticleForContentBackfill{
		URLHash: "hash-1",
		URL:     webServer.URL,
	}
	queue, queued := captureContentQueue()

	result := processContentBackfill(context.Background(), contentExtractor, article, queue)

	if result != backfillNoUpdate {
		t.Errorf("expected backfillNoUpdate (empty content), got %v", result)
	}
	if len(*queued) != 0 {
		t.Errorf("expected no updates queued, got %+v", *queued)
	}
}

func TestProcessContentBackfill_ExtractError(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer webServer.Close()

	contentExtractor := parser.NewContentExtractor(parser.RateLimit{})
	article := database.ArticleForContentBackfill{
		URLHash: "hash-1",
		URL:     webServer.URL,
	}
	queue, queued := captureContentQueue()

	result := processContentBackfill(context.Background(), contentExtractor, article, queue)

	if result != backfillCooldown {
		t.Errorf("expected backfillCooldown (500 is transient), got %v", result)
	}
	if len(*queued) != 0 {
		t.Errorf("expected no updates queued on extract error, got %+v", *queued)
	}
}

// A run that was cancelled (SIGTERM or timeout) must defer in-progress pages
// without stamping a cooldown: a 24h cooldown could make the next daily run
// skip pages that never actually failed.
func TestProcessContentBackfill_CancelledRunDefers(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer webServer.Close()

	contentExtractor := parser.NewContentExtractor(parser.RateLimit{})
	article := database.ArticleForContentBackfill{
		URLHash: "hash-1",
		URL:     webServer.URL,
	}
	queue, _ := captureContentQueue()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // SIGTERM before the fetch starts

	if got := processContentBackfill(ctx, contentExtractor, article, queue); got != backfillRetryLater {
		t.Errorf("cancelled run: got %v, want backfillRetryLater", got)
	}
}

// TestProcessContentBackfill_AppliesPerSourceCap exercises the article.Source
// branch added by PR 4: when PostgREST embedded a small max_content_length
// override for the article's source, backfilled content gets clamped to that
// cap before being queued — mirroring the initial-parse path's behaviour so
// the two writers can't diverge on what's stored.
func TestProcessContentBackfill_AppliesPerSourceCap(t *testing.T) {
	// Build an article body whose extracted text comfortably exceeds the
	// per-source cap so we can observe truncation.
	body := `<html><head><title>Article</title></head><body><article><p>` +
		strings.Repeat("alpha ", 500) +
		`</p></article></body></html>`
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(body))
	}))
	defer webServer.Close()

	cap := 200
	contentExtractor := parser.NewContentExtractor(parser.RateLimit{})
	article := database.ArticleForContentBackfill{
		URLHash: "hash-capped",
		URL:     webServer.URL,
		Source:  &database.EmbeddedSourceCap{MaxContentLength: &cap},
	}
	queue, queued := captureContentQueue()

	if got := processContentBackfill(context.Background(), contentExtractor, article, queue); got != backfillUpdated {
		t.Fatalf("expected processContentBackfill to return backfillUpdated, got %v", got)
	}
	if len(*queued) != 1 {
		t.Fatalf("expected 1 queued update, got %d", len(*queued))
	}
	if got := len([]rune((*queued)[0].Content)); got != cap {
		t.Errorf("content rune length = %d, want %d (clamped to per-source cap)", got, cap)
	}
}

// --- flushUpdates (content path) tests ---

func TestFlushContentUpdates_BatchesAndCallsRPC(t *testing.T) {
	db := &mockStore{}
	// 120 updates → expect 3 batches: 50, 50, 20.
	updates := make([]database.ContentUpdate, 120)
	for i := range updates {
		updates[i] = database.ContentUpdate{URLHash: fmt.Sprintf("h-%d", i), Content: "body"}
	}

	if err := flushUpdates(context.Background(), updates, db.BatchUpdateArticleContent); err != nil {
		t.Fatalf("flushUpdates error: %v", err)
	}
	if got := len(db.batchedContent); got != 120 {
		t.Errorf("batched count = %d, want 120", got)
	}
}

func TestFlushContentUpdates_EmptyIsNoop(t *testing.T) {
	db := &mockStore{batchContentErr: errors.New("should not be called")}
	if err := flushUpdates(context.Background(), nil, db.BatchUpdateArticleContent); err != nil {
		t.Errorf("flushUpdates(nil) error: %v", err)
	}
	if len(db.batchedContent) != 0 {
		t.Errorf("expected no RPC call on empty input, got %+v", db.batchedContent)
	}
}

func TestFlushContentUpdates_PropagatesBatchError(t *testing.T) {
	db := &mockStore{batchContentErr: errors.New("boom")}
	err := flushUpdates(context.Background(), []database.ContentUpdate{{URLHash: "h-1", Content: "body"}}, db.BatchUpdateArticleContent)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

// --- processSource tests ---

func TestProcessSource_Success(t *testing.T) {
	var serverURL string

	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			rss := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Test Article</title>
      <link>%s/article/1</link>
    </item>
  </channel>
</rss>`, serverURL)
			w.Header().Set("Content-Type", "application/xml")
			w.Write([]byte(rss))
		default:
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/og.jpg"></head><body><article><p>Article content long enough for extraction to work properly and pass the minimum length threshold check.</p></article></body></html>`))
		}
	}))
	defer webServer.Close()
	serverURL = webServer.URL

	dbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			// Batch insert returns array of inserted url_hashes
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`[{"url_hash":"abc123"}]`))
		case "PATCH":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode([]interface{}{})
		}
	}))
	defer dbServer.Close()

	db := newTestDBClient(dbServer)
	rssParser := parser.New(parser.RateLimit{})

	source := models.Source{
		ID:       "src-1",
		Name:     "Test Source",
		Slug:     "test-source",
		FeedURL:  webServer.URL + "/feed",
		Language: "en",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result := processSource(ctx, db, rssParser, source)

	if result.Error != nil {
		t.Fatalf("processSource error: %v", result.Error)
	}
	if result.ArticlesFetched != 1 {
		t.Errorf("ArticlesFetched = %d, want 1", result.ArticlesFetched)
	}
	if result.ArticlesInserted != 1 {
		t.Errorf("ArticlesInserted = %d, want 1", result.ArticlesInserted)
	}
}

func TestProcessSource_ParseError(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not valid xml"))
	}))
	defer webServer.Close()

	dbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer dbServer.Close()

	db := newTestDBClient(dbServer)
	rssParser := parser.New(parser.RateLimit{})

	source := models.Source{
		ID:       "src-1",
		Name:     "Bad Source",
		FeedURL:  webServer.URL,
		Language: "en",
	}

	ctx := context.Background()
	result := processSource(ctx, db, rssParser, source)

	if result.Error == nil {
		t.Error("expected error for invalid feed")
	}
}

func TestProcessSource_InsertError(t *testing.T) {
	var serverURL string

	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			rss := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Test Article</title>
      <link>%s/article/1</link>
    </item>
  </channel>
</rss>`, serverURL)
			w.Header().Set("Content-Type", "application/xml")
			w.Write([]byte(rss))
		default:
			w.Write([]byte(`<html><head></head><body></body></html>`))
		}
	}))
	defer webServer.Close()
	serverURL = webServer.URL

	dbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			// Batch insert returns 400 error
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error": "bad request"}`))
		case "PATCH":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode([]interface{}{})
		}
	}))
	defer dbServer.Close()

	db := newTestDBClient(dbServer)
	rssParser := parser.New(parser.RateLimit{})

	source := models.Source{
		ID:       "src-1",
		Name:     "Error Source",
		Slug:     "error-source",
		FeedURL:  webServer.URL + "/feed",
		Language: "en",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result := processSource(ctx, db, rssParser, source)

	if result.ArticlesInserted != 0 {
		t.Errorf("ArticlesInserted = %d, want 0", result.ArticlesInserted)
	}
}

// --- mockStore for testing runFetch, runCleanup, and backfill wrappers ---

type mockStore struct {
	sources            []models.Source
	sourcesErr         error
	insertResult       int
	insertSkipped      int
	insertErr          error
	insertPanic        string // if non-empty, InsertArticles panics with this message
	fetchLog           *models.FetchLog
	fetchLogErr        error
	updateLogErr       error
	updateSourcesErr   error
	cleanupResult      int
	cleanupErr         error
	cleanupLogsResult  int
	cleanupLogsErr     error
	pruneImgResult     int
	pruneImgErr        error
	pruneContentResult int
	pruneContentErr    error
	ogArticles         []database.ArticleForBackfill
	ogArticlesErr      error
	contentArticles    []database.ArticleForContentBackfill
	contentErr         error
	batchImagesErr     error
	batchContentErr    error
	bumpErr            error

	// bumped captures calls to BumpBackfillAttempts keyed by kind - tests
	// assert we recorded the attempted url_hashes for failed articles.
	bumpedImage   []string
	bumpedContent []string

	// cooled captures calls to StampBackfillCooldown keyed by kind: transient
	// failures get a cooldown stamp without an attempt charge.
	cooledImage   []string
	cooledContent []string
	stampErr      error

	// batchedImages captures every ImageUpdate seen by BatchUpdateArticleImages
	// across all flush batches so tests can verify the backfill writes hit the
	// batch RPC instead of per-row PATCHes.
	batchedImages []database.ImageUpdate

	// batchedContent captures every ContentUpdate seen by
	// BatchUpdateArticleContent across all flush batches.
	batchedContent []database.ContentUpdate

	// fetchStateUpdates captures the final BatchUpdateSourceFetchState call
	// so tests can assert per-source circuit/ETag outcomes.
	fetchStateUpdates []database.SourceFetchState

	// ctxErr fields record ctx.Err() observed at each bookkeeping call, so
	// tests can assert the detached context survived SIGTERM / fetch timeout.
	fetchStateCtxErr   error
	updateLogCtxErr    error
	bumpCtxErr         error
	flushImageCtxErr   error
	flushContentCtxErr error

	// budget fields record the remaining deadline at each bookkeeping call, so
	// tests can assert each request got a budget longer than the client's 30s
	// timeout (so a hung request can be retried).
	fetchStateBudget time.Duration
	updateLogBudget  time.Duration

	// deadline fields record the context deadline at each bookkeeping call, so
	// tests can assert each persist write got its own budget instead of sharing
	// one.
	fetchStateDeadline time.Time
	updateLogDeadline  time.Time

	// insertEntered/insertProceed gate InsertArticles so a test can cancel
	// the run context while an insert is in flight.
	insertEntered chan struct{}
	insertProceed chan struct{}
}

func (m *mockStore) GetActiveSources(_ context.Context) ([]models.Source, error) {
	return m.sources, m.sourcesErr
}

func (m *mockStore) InsertArticles(_ context.Context, articles []*models.Article) (int, int, error) {
	if m.insertPanic != "" {
		panic(m.insertPanic)
	}
	if m.insertEntered != nil {
		close(m.insertEntered)
		<-m.insertProceed
	}
	return m.insertResult, m.insertSkipped, m.insertErr
}

func (m *mockStore) BatchUpdateSourceFetchState(ctx context.Context, updates []database.SourceFetchState) error {
	m.fetchStateCtxErr = ctx.Err()
	if d, ok := ctx.Deadline(); ok {
		m.fetchStateBudget = time.Until(d)
		m.fetchStateDeadline = d
	}
	m.fetchStateUpdates = append(m.fetchStateUpdates, updates...)
	return m.updateSourcesErr
}

func (m *mockStore) CreateFetchLog(_ context.Context) (*models.FetchLog, error) {
	return m.fetchLog, m.fetchLogErr
}

func (m *mockStore) UpdateFetchLog(ctx context.Context, log *models.FetchLog) error {
	m.updateLogCtxErr = ctx.Err()
	if d, ok := ctx.Deadline(); ok {
		m.updateLogBudget = time.Until(d)
		m.updateLogDeadline = d
	}
	return m.updateLogErr
}

func (m *mockStore) CleanupOldArticles(_ context.Context, daysToKeep int) (int, error) {
	return m.cleanupResult, m.cleanupErr
}

func (m *mockStore) CleanupOldFetchLogs(_ context.Context, daysToKeep int) (int, error) {
	return m.cleanupLogsResult, m.cleanupLogsErr
}

func (m *mockStore) CleanupOldImageURLs(_ context.Context, daysToKeep int) (int, error) {
	return m.pruneImgResult, m.pruneImgErr
}

func (m *mockStore) CleanupOldContent(_ context.Context, daysToKeep int) (int, error) {
	return m.pruneContentResult, m.pruneContentErr
}

func (m *mockStore) GetArticlesNeedingOGImage(_ context.Context, limit, maxAttempts, cooldownHours, maxAgeDays int) ([]database.ArticleForBackfill, error) {
	return m.ogArticles, m.ogArticlesErr
}

func (m *mockStore) BatchUpdateArticleImages(ctx context.Context, updates []database.ImageUpdate) error {
	m.flushImageCtxErr = ctx.Err()
	m.batchedImages = append(m.batchedImages, updates...)
	return m.batchImagesErr
}

func (m *mockStore) GetArticlesNeedingContent(_ context.Context, limit, maxAttempts, cooldownHours, maxAgeDays int) ([]database.ArticleForContentBackfill, error) {
	return m.contentArticles, m.contentErr
}

func (m *mockStore) BatchUpdateArticleContent(ctx context.Context, updates []database.ContentUpdate) error {
	m.flushContentCtxErr = ctx.Err()
	m.batchedContent = append(m.batchedContent, updates...)
	return m.batchContentErr
}

func (m *mockStore) BumpBackfillAttempts(ctx context.Context, urlHashes []string, kind string) error {
	m.bumpCtxErr = ctx.Err()
	switch kind {
	case "image":
		m.bumpedImage = append(m.bumpedImage, urlHashes...)
	case "content":
		m.bumpedContent = append(m.bumpedContent, urlHashes...)
	}
	return m.bumpErr
}

func (m *mockStore) StampBackfillCooldown(_ context.Context, urlHashes []string, kind string) error {
	switch kind {
	case "image":
		m.cooledImage = append(m.cooledImage, urlHashes...)
	case "content":
		m.cooledContent = append(m.cooledContent, urlHashes...)
	}
	return m.stampErr
}

// --- runCleanup tests ---

func TestRunCleanup_Success(t *testing.T) {
	db := &mockStore{cleanupResult: 42, pruneImgResult: 7}
	// runCleanup calls log.Fatalf on error, so we only test the success path
	runCleanup(context.Background(), db, &config.Config{ArticleRetentionDays: 30, ImagePruneDays: 3, ContentPruneDays: 2})
	// If we reach here without panicking, the test passes
}

// --- runFetch tests ---

func TestRunFetch_Success(t *testing.T) {
	var serverURL string

	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			rss := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Test Article</title>
      <link>%s/article/1</link>
    </item>
  </channel>
</rss>`, serverURL)
			w.Header().Set("Content-Type", "application/xml")
			w.Write([]byte(rss))
		default:
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<html><head></head><body></body></html>`))
		}
	}))
	defer webServer.Close()
	serverURL = webServer.URL

	db := &mockStore{
		sources: []models.Source{
			{ID: "src-1", Name: "Test Source", FeedURL: webServer.URL + "/feed", Language: "en"},
		},
		fetchLog:     &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
		insertResult: 1,
	}

	rssParser := parser.New(parser.RateLimit{})
	err := runFetch(context.Background(), db, rssParser, 5, runConfig{})
	if err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
}

func TestRunFetch_GetSourcesError(t *testing.T) {
	db := &mockStore{
		sourcesErr: errors.New("db connection failed"),
		fetchLog:   &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
	}

	rssParser := parser.New(parser.RateLimit{})
	err := runFetch(context.Background(), db, rssParser, 5, runConfig{})
	if err == nil {
		t.Fatal("expected error from runFetch, got nil")
	}
	if !errors.Is(err, db.sourcesErr) {
		t.Errorf("expected wrapped error containing %q, got %q", db.sourcesErr, err)
	}
}

func TestRunFetch_CreateFetchLogError(t *testing.T) {
	db := &mockStore{
		sources:     []models.Source{},
		fetchLogErr: errors.New("log creation failed"),
	}

	rssParser := parser.New(parser.RateLimit{})
	// Should continue despite fetch log creation failure
	err := runFetch(context.Background(), db, rssParser, 5, runConfig{})
	if err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
}

func TestRunFetch_EmptySources(t *testing.T) {
	db := &mockStore{
		sources:  []models.Source{},
		fetchLog: &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
	}

	rssParser := parser.New(parser.RateLimit{})
	err := runFetch(context.Background(), db, rssParser, 5, runConfig{})
	if err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
}

func TestRunFetch_MultipleSources(t *testing.T) {
	var serverURL string

	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rss := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Feed</title>
    <item>
      <title>Article</title>
      <link>%s/article/%s</link>
    </item>
  </channel>
</rss>`, serverURL, r.URL.Path)
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(rss))
	}))
	defer webServer.Close()
	serverURL = webServer.URL

	db := &mockStore{
		sources: []models.Source{
			{ID: "src-1", Name: "Source 1", FeedURL: webServer.URL + "/feed1", Language: "en"},
			{ID: "src-2", Name: "Source 2", FeedURL: webServer.URL + "/feed2", Language: "en"},
		},
		fetchLog:     &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
		insertResult: 1,
	}

	rssParser := parser.New(parser.RateLimit{})
	// Use maxConcurrent=1 to avoid triggering gofeed's lazy-init race
	// (gofeed.Parser.httpClient() is not goroutine-safe on first use)
	err := runFetch(context.Background(), db, rssParser, 1, runConfig{})
	if err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
}

func TestRunFetch_SourceParseError(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not valid xml"))
	}))
	defer webServer.Close()

	db := &mockStore{
		sources: []models.Source{
			{ID: "src-1", Name: "Bad Source", FeedURL: webServer.URL, Language: "en"},
		},
		fetchLog: &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
	}

	rssParser := parser.New(parser.RateLimit{})
	// runFetch should succeed even if individual sources fail
	err := runFetch(context.Background(), db, rssParser, 5, runConfig{})
	if err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
	if len(db.fetchStateUpdates) != 1 || db.fetchStateUpdates[0].ConsecutiveFailures != 1 {
		t.Errorf("fetchStateUpdates = %+v, want one update with ConsecutiveFailures 1", db.fetchStateUpdates)
	}
}

func TestRunFetch_UpdateFetchLogError(t *testing.T) {
	db := &mockStore{
		sources:      []models.Source{},
		fetchLog:     &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
		updateLogErr: errors.New("log update failed"),
	}

	rssParser := parser.New(parser.RateLimit{})
	// Should complete without error despite log update failure
	err := runFetch(context.Background(), db, rssParser, 5, runConfig{})
	if err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
}

// Cancelling the run mid-flight (SIGTERM) must not discard the end-of-run
// bookkeeping: source fetch state and the fetch log are written with a
// detached context, so a timed-out or cancelled run still persists them. Only
// the source that finished gets a state update; the interrupted one keeps its
// stored state.
func TestRunFetch_PersistsStateAfterCancellation(t *testing.T) {
	var serverURL string
	stalled := make(chan struct{})
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/finished":
			rss := fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed</title><item><title>A</title><link>%s/article/1</link></item></channel></rss>`, serverURL)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(rss))
		case "/interrupted":
			close(stalled)
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer webServer.Close()
	serverURL = webServer.URL

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db := &mockStore{
		sources: []models.Source{
			{ID: "src-finished", Name: "Finished", FeedURL: webServer.URL + "/finished", Language: "en"},
			{ID: "src-interrupted", Name: "Interrupted", FeedURL: webServer.URL + "/interrupted", Language: "en", ConsecutiveFailures: 4},
		},
		fetchLog:      &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
		insertResult:  1,
		insertEntered: make(chan struct{}),
		insertProceed: make(chan struct{}),
	}

	done := make(chan error, 1)
	go func() { done <- runFetch(ctx, db, parser.New(parser.RateLimit{}), 5, runConfig{}) }()

	<-db.insertEntered
	<-stalled
	cancel() // SIGTERM with one source inserting and the other mid-fetch
	close(db.insertProceed)

	if err := <-done; err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
	if db.fetchStateCtxErr != nil {
		t.Errorf("BatchUpdateSourceFetchState called with cancelled ctx: %v", db.fetchStateCtxErr)
	}
	if db.updateLogCtxErr != nil {
		t.Errorf("UpdateFetchLog called with cancelled ctx: %v", db.updateLogCtxErr)
	}
	// Each persist write must get its own budget longer than the 30s HTTP
	// client timeout, so a hung request can be retried instead of the
	// deadline expiring with it.
	if db.fetchStateBudget <= 30*time.Second {
		t.Errorf("BatchUpdateSourceFetchState budget = %v, want > 30s", db.fetchStateBudget)
	}
	if db.updateLogBudget <= 30*time.Second {
		t.Errorf("UpdateFetchLog budget = %v, want > 30s", db.updateLogBudget)
	}
	// Each persist write must get its own budget: the UpdateFetchLog deadline
	// must be later than the BatchUpdateSourceFetchState one, so a hung source-
	// state request cannot consume the deadline meant for the fetch log.
	if !db.updateLogDeadline.After(db.fetchStateDeadline) {
		t.Errorf("UpdateFetchLog deadline %v is not later than BatchUpdateSourceFetchState deadline %v; the writes must not share one budget", db.updateLogDeadline, db.fetchStateDeadline)
	}
	if len(db.fetchStateUpdates) != 1 || db.fetchStateUpdates[0].ID != "src-finished" {
		t.Errorf("fetchStateUpdates = %+v, want only src-finished", db.fetchStateUpdates)
	}
}

// Sources the run never got to must not move towards an open circuit: with the
// run already cancelled, no source is contacted, so none may be charged. The
// fetch log still records them.
func TestRunFetch_CancelledRunDoesNotChargeSources(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %s after cancellation", r.URL.Path)
	}))
	defer webServer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	fetchLog := &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}}
	db := &mockStore{
		sources: []models.Source{
			{ID: "src-1", Name: "One", FeedURL: webServer.URL + "/one", Language: "en", ConsecutiveFailures: 4},
			{ID: "src-2", Name: "Two", FeedURL: webServer.URL + "/two", Language: "en"},
		},
		fetchLog: fetchLog,
	}

	if err := runFetch(ctx, db, parser.New(parser.RateLimit{}), 1, runConfig{}); err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
	if len(db.fetchStateUpdates) != 0 {
		t.Errorf("fetchStateUpdates = %+v, want none", db.fetchStateUpdates)
	}
	if fetchLog.Status != "failed" || len(fetchLog.Errors) != 2 {
		t.Errorf("fetch log status = %q with %d errors, want failed with 2", fetchLog.Status, len(fetchLog.Errors))
	}
}

// The early-exit path (GetActiveSources failed) must also write the fetch log
// with a detached context, so a cancelled run still records "failed".
func TestRunFetch_EarlyExitPersistsFetchLogAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	db := &mockStore{
		sourcesErr: errors.New("db connection failed"),
		fetchLog:   &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
	}

	if err := runFetch(ctx, db, parser.New(parser.RateLimit{}), 5, runConfig{}); err == nil {
		t.Fatal("expected error from runFetch, got nil")
	}
	if db.updateLogCtxErr != nil {
		t.Errorf("UpdateFetchLog called with cancelled ctx: %v", db.updateLogCtxErr)
	}
}

// bookkeepingContext must produce a live, bounded context even when the base
// is already cancelled.
func TestBookkeepingContext_SurvivesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	defer cancel()

	persistCtx, cancelPersist := bookkeepingContext(ctx)
	defer cancelPersist()

	if err := persistCtx.Err(); err != nil {
		t.Errorf("persist ctx err = %v, want nil", err)
	}
	deadline, ok := persistCtx.Deadline()
	if !ok {
		t.Fatal("persist ctx has no deadline")
	}
	if d := time.Until(deadline); d <= 0 || d > bookkeepingTimeout {
		t.Errorf("persist ctx deadline = %v away, want in (0, %v]", d, bookkeepingTimeout)
	}
}

// Cancelling after the feed is parsed but before the insert returns must not
// discard the articles: processSource hands the run context to InsertArticles,
// which detaches each request itself (covered by
// TestInsertArticles_SurvivesCancelledContext), so the insert still completes.
func TestProcessSource_InsertSurvivesCancellation(t *testing.T) {
	var serverURL string
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rss := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Test Article</title>
      <link>%s/article/1</link>
    </item>
  </channel>
</rss>`, serverURL)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(rss))
	}))
	defer webServer.Close()
	serverURL = webServer.URL

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db := &mockStore{
		insertResult:  1,
		insertEntered: make(chan struct{}),
		insertProceed: make(chan struct{}),
	}
	source := models.Source{ID: "src-1", Name: "Test Source", FeedURL: webServer.URL + "/feed", Language: "en"}

	done := make(chan models.FetchResult, 1)
	go func() { done <- processSource(ctx, db, parser.New(parser.RateLimit{}), source) }()

	<-db.insertEntered
	cancel() // SIGTERM after parse, while the insert is in flight
	close(db.insertProceed)

	result := <-done
	if result.Error != nil {
		t.Errorf("expected insert to succeed despite cancellation, got %v", result.Error)
	}
	if result.ArticlesInserted != 1 {
		t.Errorf("ArticlesInserted = %d, want 1", result.ArticlesInserted)
	}
}

// --- nextCircuitOpenUntil tests (circuit breaker math) ---

func TestNextCircuitOpenUntil(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		failures  int
		threshold int
		base      int
		max       int
		wantNil   bool
		wantHours int
	}{
		{"below threshold returns nil", 4, 5, 1, 24, true, 0},
		{"at threshold uses base", 5, 5, 1, 24, false, 1},
		{"one over threshold doubles", 6, 5, 1, 24, false, 2},
		{"two over quadruples", 7, 5, 1, 24, false, 4},
		{"three over is 8x", 8, 5, 1, 24, false, 8},
		{"capped at max", 15, 5, 1, 24, false, 24},
		{"zero threshold is disabled", 5, 0, 1, 24, true, 0},
		{"zero base is disabled", 5, 5, 0, 24, true, 0},
		{"huge exponent does not overflow", 200, 5, 1, 24, false, 24},
		{"large base at shift cap does not overflow", 35, 5, 20, 24, false, 24},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := nextCircuitOpenUntil(now, c.failures, c.threshold, c.base, c.max)
			if c.wantNil {
				if got != nil {
					t.Errorf("want nil, got %v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("want non-nil, got nil")
			}
			want := now.Add(time.Duration(c.wantHours) * time.Hour)
			if !got.Equal(want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}

// --- buildSourceFetchState tests ---

func TestBuildSourceFetchState_SuccessResetsCircuit(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	oldETag := `"old"`
	source := models.Source{
		ID:                  "src-1",
		ETag:                &oldETag,
		ConsecutiveFailures: 3,
	}
	result := models.FetchResult{
		Source:       source,
		ETag:         `"new"`,
		LastModified: "Mon, 01 Jan 2026 12:00:00 GMT",
	}

	state := buildSourceFetchState(source, result, now, runConfig{})

	if state.ConsecutiveFailures != 0 {
		t.Errorf("failures = %d, want 0", state.ConsecutiveFailures)
	}
	if state.CircuitOpenUntil != nil {
		t.Errorf("CircuitOpenUntil = %v, want nil", state.CircuitOpenUntil)
	}
	if state.ETag == nil || *state.ETag != `"new"` {
		t.Errorf("ETag = %v, want \"new\"", state.ETag)
	}
	if state.LastFetchedAt == nil || !state.LastFetchedAt.Equal(now) {
		t.Errorf("LastFetchedAt = %v, want %v", state.LastFetchedAt, now)
	}
}

func TestBuildSourceFetchState_FailurePreservesETagAndIncrements(t *testing.T) {
	rc := runConfig{circuitFailureThreshold: 2, circuitBaseBackoffHours: 1, circuitMaxBackoffHours: 24}

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	preserved := `"keep-me"`
	source := models.Source{
		ID:                  "src-1",
		ETag:                &preserved,
		ConsecutiveFailures: 1, // +1 → 2 trips the threshold
	}
	result := models.FetchResult{
		Source: source,
		Error:  errors.New("network error"),
	}

	state := buildSourceFetchState(source, result, now, rc)

	if state.ConsecutiveFailures != 2 {
		t.Errorf("failures = %d, want 2", state.ConsecutiveFailures)
	}
	if state.CircuitOpenUntil == nil {
		t.Fatal("CircuitOpenUntil = nil, want circuit trip")
	}
	want := now.Add(1 * time.Hour)
	if !state.CircuitOpenUntil.Equal(want) {
		t.Errorf("CircuitOpenUntil = %v, want %v", state.CircuitOpenUntil, want)
	}
	if state.ETag == nil || *state.ETag != `"keep-me"` {
		t.Errorf("ETag = %v, want preserved \"keep-me\"", state.ETag)
	}
	if state.LastFetchedAt != nil {
		t.Errorf("LastFetchedAt = %v, want nil (failures don't stamp)", state.LastFetchedAt)
	}
}

func TestBuildSourceFetchState_NotModifiedCountsAsSuccess(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	// NotModified is just a successful fetch with no new articles. The
	// parser already populated the validator (possibly falling back to the
	// source's existing one) so the builder just records it.
	source := models.Source{ID: "src-1", ConsecutiveFailures: 3}
	result := models.FetchResult{
		Source:      source,
		NotModified: true,
		ETag:        `"v1"`,
	}

	state := buildSourceFetchState(source, result, now, runConfig{})

	if state.ConsecutiveFailures != 0 {
		t.Errorf("failures = %d, want 0 (304 is success)", state.ConsecutiveFailures)
	}
	if state.ETag == nil || *state.ETag != `"v1"` {
		t.Errorf("ETag = %v, want \"v1\"", state.ETag)
	}
	if state.LastFetchedAt == nil {
		t.Error("LastFetchedAt should be stamped on 304")
	}
}

// --- runBackfill tests ---

func TestRunBackfill_Success(t *testing.T) {
	var processed atomic.Int32
	var bumped []string
	cfg := backfillConfig[string]{
		name:       "test",
		kind:       "image",
		timeout:    5 * time.Second,
		limit:      10,
		maxWorkers: 2,
		fetch: func(_ context.Context, limit, maxAttempts, cooldownHours int) ([]string, error) {
			return []string{"a", "b", "c"}, nil
		},
		process: func(ctx context.Context, item string) backfillResult {
			processed.Add(1)
			if item != "b" {
				return backfillUpdated
			}
			return backfillNoUpdate // "b" fails permanently (charged)
		},
		hashOf: func(s string) string { return s },
		bumpAttempts: func(_ context.Context, hashes []string, kind string) error {
			bumped = append(bumped, hashes...)
			return nil
		},
	}

	if err := runBackfill(context.Background(), cfg); err != nil {
		t.Fatalf("runBackfill returned error: %v", err)
	}

	if got := processed.Load(); got != 3 {
		t.Errorf("processed = %d, want 3", got)
	}
	// Only "b" failed, so only it should be bumped.
	if len(bumped) != 1 || bumped[0] != "b" {
		t.Errorf("bumped = %v, want [b]", bumped)
	}
}

// TestRunBackfill_TransientStampsCooldownWithoutCharging covers the
// migration-040 cooldown path: a transient failure (backfillCooldown) must be
// stamped for cooldown but NOT charged an attempt, while a permanent failure
// (backfillNoUpdate) is charged. A publisher that always answers 5xx/429 or
// stalls therefore advances last_attempt_at (so it stops crowding the
// LIMIT-bounded candidate query) without retiring after max_attempts.
func TestRunBackfill_TransientStampsCooldownWithoutCharging(t *testing.T) {
	var bumped, cooled []string
	cfg := backfillConfig[string]{
		name:       "test",
		kind:       "content",
		timeout:    5 * time.Second,
		limit:      10,
		maxWorkers: 2,
		fetch: func(_ context.Context, limit, maxAttempts, cooldownHours int) ([]string, error) {
			return []string{"permanent", "transient"}, nil
		},
		process: func(_ context.Context, item string) backfillResult {
			if item == "permanent" {
				return backfillNoUpdate
			}
			return backfillCooldown
		},
		hashOf: func(s string) string { return s },
		bumpAttempts: func(_ context.Context, hashes []string, kind string) error {
			bumped = append(bumped, hashes...)
			return nil
		},
		stampCooldown: func(_ context.Context, hashes []string, kind string) error {
			cooled = append(cooled, hashes...)
			return nil
		},
	}

	if err := runBackfill(context.Background(), cfg); err != nil {
		t.Fatalf("runBackfill returned error: %v", err)
	}
	if len(bumped) != 1 || bumped[0] != "permanent" {
		t.Errorf("bumped = %v, want [permanent]", bumped)
	}
	if len(cooled) != 1 || cooled[0] != "transient" {
		t.Errorf("cooled = %v, want [transient]", cooled)
	}
}

func TestRunBackfill_FetchError(t *testing.T) {
	cfg := backfillConfig[string]{
		name:       "test",
		timeout:    5 * time.Second,
		limit:      10,
		maxWorkers: 2,
		fetch: func(_ context.Context, limit, maxAttempts, cooldownHours int) ([]string, error) {
			return nil, errors.New("fetch failed")
		},
		process: func(ctx context.Context, item string) backfillResult {
			t.Error("process should not be called on fetch error")
			return backfillNoUpdate
		},
		hashOf: func(s string) string { return s },
	}

	err := runBackfill(context.Background(), cfg)
	if err == nil {
		t.Fatal("expected error from runBackfill, got nil")
	}
}

func TestRunBackfill_EmptyItems(t *testing.T) {
	cfg := backfillConfig[int]{
		name:       "empty",
		timeout:    5 * time.Second,
		limit:      10,
		maxWorkers: 2,
		fetch: func(_ context.Context, limit, maxAttempts, cooldownHours int) ([]int, error) {
			return []int{}, nil
		},
		process: func(ctx context.Context, item int) backfillResult {
			t.Error("process should not be called for empty items")
			return backfillNoUpdate
		},
		hashOf: func(i int) string { return "" },
	}

	if err := runBackfill(context.Background(), cfg); err != nil {
		t.Fatalf("runBackfill returned error: %v", err)
	}
}

func TestRunBackfill_MoreWorkersThanItems(t *testing.T) {
	cfg := backfillConfig[string]{
		name:       "few-items",
		timeout:    5 * time.Second,
		limit:      100,
		maxWorkers: 10,
		fetch: func(_ context.Context, limit, maxAttempts, cooldownHours int) ([]string, error) {
			return []string{"only-one"}, nil
		},
		process: func(ctx context.Context, item string) backfillResult {
			return backfillUpdated
		},
		hashOf: func(s string) string { return s },
	}

	if err := runBackfill(context.Background(), cfg); err != nil {
		t.Fatalf("runBackfill returned error: %v", err)
	}
}

// TestRunBackfill_NoDeadlockBeyondChannelCapacity is the regression for a
// producer-consumer deadlock that capped real-world throughput at exactly
// 3 worker cycles per run (~20 items for 5 workers, ~12 for 3 workers).
//
// Before the fix the producer pushed items synchronously on the main
// goroutine; the consumer that drained `results` ran after the producer.
// Workers blocked on a full results channel; the producer blocked on a
// full work channel; the consumer never started. Everything stalled
// until ctx expired.
//
// To trigger it we need items > work_buffer + results_buffer + maxWorkers
// (i.e. more than 3 × maxWorkers). 100 items with 5 workers is well over
// that, and every item must actually be observed by `process` — that's
// what the per-item counter asserts.
func TestRunBackfill_NoDeadlockBeyondChannelCapacity(t *testing.T) {
	const total = 100
	const workers = 5
	items := make([]int, total)
	for i := range items {
		items[i] = i
	}

	var processed atomic.Int64
	cfg := backfillConfig[int]{
		name:       "deadlock-regression",
		timeout:    10 * time.Second,
		limit:      total,
		maxWorkers: workers,
		fetch: func(_ context.Context, limit, maxAttempts, cooldownHours int) ([]int, error) {
			return items, nil
		},
		process: func(ctx context.Context, item int) backfillResult {
			processed.Add(1)
			return backfillUpdated
		},
		hashOf: func(i int) string { return fmt.Sprintf("h-%d", i) },
	}

	// Generous-but-not-infinite timeout. The full run should finish in
	// well under a second on this hardware; tests that fail by hanging
	// here would have hit the 10s ctx cap pre-fix.
	done := make(chan error, 1)
	go func() { done <- runBackfill(context.Background(), cfg) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runBackfill returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("runBackfill deadlocked (processed only %d/%d items)", processed.Load(), total)
	}

	if got := processed.Load(); int(got) != total {
		t.Errorf("processed = %d, want %d (deadlock truncates this to ~3*workers)", got, total)
	}
}

// --- runOGImageBackfill tests ---

func TestRunOGImageBackfill_EmptyList(t *testing.T) {
	db := &mockStore{
		ogArticles: []database.ArticleForBackfill{},
	}
	if err := runOGImageBackfill(context.Background(), db, 3, runConfig{}); err != nil {
		t.Fatalf("runOGImageBackfill returned error: %v", err)
	}
}

func TestRunOGImageBackfill_FetchError(t *testing.T) {
	db := &mockStore{
		ogArticlesErr: errors.New("db error"),
	}
	if err := runOGImageBackfill(context.Background(), db, 3, runConfig{}); err == nil {
		t.Fatal("expected error from runOGImageBackfill, got nil")
	}
}

// A transient 5xx must not burn an article's backfill budget: the item stays a
// candidate for the next run.
func TestRunOGImageBackfill_TransientDoesNotBump(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer webServer.Close()

	db := &mockStore{ogArticles: []database.ArticleForBackfill{
		{URLHash: "hash-1", URL: webServer.URL},
	}}
	if err := runOGImageBackfill(context.Background(), db, 3, runConfig{}); err != nil {
		t.Fatalf("runOGImageBackfill: %v", err)
	}
	if len(db.bumpedImage) != 0 {
		t.Errorf("bumped %v, want none for a transient 500", db.bumpedImage)
	}
	if len(db.batchedImages) != 0 {
		t.Errorf("queued %d image updates, want 0", len(db.batchedImages))
	}
}

// A permanent 404 is charged, so a dead article eventually retires.
func TestRunOGImageBackfill_PermanentBumps(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer webServer.Close()

	db := &mockStore{ogArticles: []database.ArticleForBackfill{
		{URLHash: "hash-1", URL: webServer.URL},
	}}
	if err := runOGImageBackfill(context.Background(), db, 3, runConfig{}); err != nil {
		t.Fatalf("runOGImageBackfill: %v", err)
	}
	if len(db.bumpedImage) != 1 || db.bumpedImage[0] != "hash-1" {
		t.Errorf("bumped %v, want [hash-1]", db.bumpedImage)
	}
}

// Cancelling after the item is queued must not discard the flush: the write
// goes through a detached context, so the queued image update still lands.
func TestRunOGImageBackfill_FlushSurvivesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><meta property="og:image" content="https://cdn.example.com/i.jpg"></head><body></body></html>`))
		// Cancel after the extractor has had time to parse and queue the
		// update, so the end-of-run flush must use a detached context.
		go func() {
			time.Sleep(200 * time.Millisecond)
			cancel()
		}()
	}))
	defer webServer.Close()

	db := &mockStore{ogArticles: []database.ArticleForBackfill{
		{URLHash: "hash-1", URL: webServer.URL},
	}}

	done := make(chan error, 1)
	go func() { done <- runOGImageBackfill(ctx, db, 3, runConfig{}) }()

	if err := <-done; err != nil {
		t.Fatalf("runOGImageBackfill: %v", err)
	}
	if db.flushImageCtxErr != nil {
		t.Errorf("flush called with cancelled ctx: %v", db.flushImageCtxErr)
	}
	if len(db.batchedImages) != 1 {
		t.Errorf("batchedImages = %d, want 1", len(db.batchedImages))
	}
}

// --- runContentBackfill tests ---

func TestRunContentBackfill_EmptyList(t *testing.T) {
	db := &mockStore{
		contentArticles: []database.ArticleForContentBackfill{},
	}
	if err := runContentBackfill(context.Background(), db, 2, runConfig{}); err != nil {
		t.Fatalf("runContentBackfill returned error: %v", err)
	}
}

func TestRunContentBackfill_FetchError(t *testing.T) {
	db := &mockStore{
		contentErr: errors.New("db error"),
	}
	if err := runContentBackfill(context.Background(), db, 2, runConfig{}); err == nil {
		t.Fatal("expected error from runContentBackfill, got nil")
	}
}

// A transient 5xx must not burn an article's backfill budget: the item stays a
// candidate for the next run.
func TestRunContentBackfill_TransientDoesNotBump(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer webServer.Close()

	db := &mockStore{contentArticles: []database.ArticleForContentBackfill{
		{URLHash: "hash-1", URL: webServer.URL},
	}}
	if err := runContentBackfill(context.Background(), db, 2, runConfig{}); err != nil {
		t.Fatalf("runContentBackfill: %v", err)
	}
	if len(db.bumpedContent) != 0 {
		t.Errorf("bumped %v, want none for a transient 500", db.bumpedContent)
	}
	if len(db.batchedContent) != 0 {
		t.Errorf("queued %d content updates, want 0", len(db.batchedContent))
	}
}

// A permanent 404 is charged, so a dead article eventually retires.
func TestRunContentBackfill_PermanentBumps(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer webServer.Close()

	db := &mockStore{contentArticles: []database.ArticleForContentBackfill{
		{URLHash: "hash-1", URL: webServer.URL},
	}}
	if err := runContentBackfill(context.Background(), db, 2, runConfig{}); err != nil {
		t.Fatalf("runContentBackfill: %v", err)
	}
	if len(db.bumpedContent) != 1 || db.bumpedContent[0] != "hash-1" {
		t.Errorf("bumped %v, want [hash-1]", db.bumpedContent)
	}
}

// --- newRunID tests ---

func TestNewRunID(t *testing.T) {
	id := newRunID()
	// Normal path: 4 random bytes → 8 hex chars.
	if len(id) != 8 {
		t.Errorf("len(newRunID()) = %d, want 8", len(id))
	}
	// Two consecutive calls should differ with overwhelming probability.
	if id == newRunID() {
		t.Error("expected distinct IDs across calls")
	}
}

func TestNewRunConfig(t *testing.T) {
	cfg := &config.Config{
		HostRateLimitRPS:        4.5,
		HostRateLimitBurst:      7,
		BackfillMaxAttempts:     9,
		BackfillCooldownHours:   12,
		CircuitFailureThreshold: 3,
		CircuitBaseBackoffHours: 2,
		CircuitMaxBackoffHours:  48,
	}

	rc := newRunConfig(cfg)

	if rc.parserRateLimit.RPS != 4.5 || rc.parserRateLimit.Burst != 7 {
		t.Errorf("parserRateLimit = %+v, want {RPS: 4.5, Burst: 7}", rc.parserRateLimit)
	}
	if rc.backfillMaxAttempts != 9 || rc.backfillCooldownHours != 12 {
		t.Errorf("backfill knobs = (%d, %d), want (9, 12)", rc.backfillMaxAttempts, rc.backfillCooldownHours)
	}
	if rc.circuitFailureThreshold != 3 || rc.circuitBaseBackoffHours != 2 || rc.circuitMaxBackoffHours != 48 {
		t.Errorf("circuit knobs = (%d, %d, %d), want (3, 2, 48)",
			rc.circuitFailureThreshold, rc.circuitBaseBackoffHours, rc.circuitMaxBackoffHours)
	}
}

// --- runCleanup additional tests ---

func TestRunCleanup_CtxAlreadyCancelled(t *testing.T) {
	db := &mockStore{
		cleanupErr: errors.New("should not be called"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Must return cleanly without invoking CleanupOldArticles; otherwise
	// the mock's error would trigger log.Fatalf and blow up the test.
	runCleanup(ctx, db, &config.Config{ArticleRetentionDays: 30, ImagePruneDays: 3, ContentPruneDays: 2})
}

func TestRunCleanup_CleanupFetchLogsError(t *testing.T) {
	db := &mockStore{
		cleanupResult:  10,
		cleanupLogsErr: errors.New("fetch log cleanup failed"),
	}
	// CleanupOldFetchLogs error is non-fatal (warn-only). Should complete.
	runCleanup(context.Background(), db, &config.Config{ArticleRetentionDays: 30, ImagePruneDays: 3, ContentPruneDays: 2})
}

// TestRunCleanup_PruneImageURLsError covers the image-prune non-fatal warn
// branch added in PR 5: a failure from CleanupOldImageURLs must not abort
// runCleanup (storage reduction is best-effort).
func TestRunCleanup_PruneImageURLsError(t *testing.T) {
	db := &mockStore{
		cleanupResult: 10,
		pruneImgErr:   errors.New("prune failed"),
	}
	runCleanup(context.Background(), db, &config.Config{ArticleRetentionDays: 30, ImagePruneDays: 3, ContentPruneDays: 2})
}

// TestRunCleanup_PruneContentError covers the content-prune non-fatal warn
// branch added in PR 6: a failure from CleanupOldContent must not abort
// runCleanup (storage reduction is best-effort, same rationale as image
// prune; the iOS impact of the failure is "users keep seeing content for
// one extra day", not data loss).
func TestRunCleanup_PruneContentError(t *testing.T) {
	db := &mockStore{
		cleanupResult:   10,
		pruneContentErr: errors.New("content prune failed"),
	}
	runCleanup(context.Background(), db, &config.Config{ArticleRetentionDays: 30, ImagePruneDays: 3, ContentPruneDays: 2})
}

// --- processSource NotModified branch ---

func TestProcessSource_NotModified(t *testing.T) {
	feedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Conditional-GET: worker sends If-None-Match with the stored ETag.
		// Reply 304 so ParseFeed returns NotModified=true.
		if r.Header.Get("If-None-Match") == "" {
			t.Error("expected If-None-Match header")
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer feedServer.Close()

	dbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("DB should not be called on 304, got %s %s", r.Method, r.URL.Path)
	}))
	defer dbServer.Close()

	db := newTestDBClient(dbServer)
	rssParser := parser.New(parser.RateLimit{})
	etag := `"v1"`
	source := models.Source{
		ID:       "src-1",
		Name:     "Test",
		FeedURL:  feedServer.URL,
		Language: "en",
		ETag:     &etag,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result := processSource(ctx, db, rssParser, source)
	if result.Error != nil {
		t.Fatalf("processSource error: %v", result.Error)
	}
	if !result.NotModified {
		t.Error("expected NotModified=true")
	}
	if result.ArticlesFetched != 0 {
		t.Errorf("ArticlesFetched = %d, want 0", result.ArticlesFetched)
	}
}

// --- runFetch additional branches ---

func TestRunFetch_BatchUpdateStateError(t *testing.T) {
	feedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not valid xml")) // force per-source error
	}))
	defer feedServer.Close()

	db := &mockStore{
		sources: []models.Source{
			{ID: "src-1", Name: "S1", FeedURL: feedServer.URL, Language: "en"},
		},
		fetchLog:         &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
		updateSourcesErr: errors.New("batch state update failed"),
	}

	// Should complete despite BatchUpdateSourceFetchState error (warn-only).
	if err := runFetch(context.Background(), db, parser.New(parser.RateLimit{}), 1, runConfig{}); err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
	if len(db.fetchStateUpdates) == 0 {
		t.Error("expected fetch state updates to be attempted")
	}
}

func TestRunFetch_PartialFailure(t *testing.T) {
	var serverURL string
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good":
			rss := fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Good</title><item><title>A</title><link>%s/a</link></item></channel></rss>`, serverURL)
			w.Header().Set("Content-Type", "application/xml")
			w.Write([]byte(rss))
		default:
			w.Write([]byte("not valid xml")) // source that fails
		}
	}))
	defer webServer.Close()
	serverURL = webServer.URL

	db := &mockStore{
		sources: []models.Source{
			{ID: "src-good", Name: "Good", FeedURL: webServer.URL + "/good", Language: "en"},
			{ID: "src-bad", Name: "Bad", FeedURL: webServer.URL + "/bad", Language: "en"},
		},
		fetchLog:     &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
		insertResult: 1,
	}

	if err := runFetch(context.Background(), db, parser.New(parser.RateLimit{}), 1, runConfig{}); err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
	if len(db.fetchStateUpdates) != 2 {
		t.Errorf("fetchStateUpdates = %d, want 2", len(db.fetchStateUpdates))
	}
}

// --- runBackfill additional branches ---

func TestRunBackfill_BumpAttemptsError(t *testing.T) {
	cfg := backfillConfig[string]{
		name:       "test",
		kind:       "image",
		timeout:    5 * time.Second,
		limit:      10,
		maxWorkers: 2,
		fetch: func(_ context.Context, limit, maxAttempts, cooldownHours int) ([]string, error) {
			return []string{"a"}, nil
		},
		process: func(ctx context.Context, item string) backfillResult {
			return backfillNoUpdate // force a permanent failure so bumpAttempts is called
		},
		hashOf: func(s string) string { return s },
		bumpAttempts: func(_ context.Context, hashes []string, kind string) error {
			return errors.New("bump failed")
		},
	}

	// Warn-only: bumpAttempts error must not propagate to caller.
	if err := runBackfill(context.Background(), cfg); err != nil {
		t.Fatalf("runBackfill returned error: %v", err)
	}
}

// --- runBackfill: worker hits ctx.Done() between items ---

func TestRunBackfill_CtxCancelledDuringProcessing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	cfg := backfillConfig[int]{
		name:       "ctx-cancel",
		kind:       "image",
		timeout:    5 * time.Second,
		limit:      10,
		maxWorkers: 1, // single worker for deterministic ordering
		fetch: func(_ context.Context, limit, maxAttempts, cooldownHours int) ([]int, error) {
			return []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, nil
		},
		process: func(ctx context.Context, item int) backfillResult {
			if item == 1 {
				cancel()
				// Give cancellation a moment to propagate so the worker's
				// next select reliably observes ctx.Done().
				time.Sleep(20 * time.Millisecond)
			}
			return backfillUpdated
		},
		hashOf:       func(i int) string { return "" },
		bumpAttempts: func(_ context.Context, hashes []string, kind string) error { return nil },
	}

	if err := runBackfill(ctx, cfg); err != nil {
		t.Fatalf("runBackfill returned error: %v", err)
	}
}

// --- runOGImageBackfill with real articles exercises the process closure ---

func TestRunOGImageBackfill_ProcessesArticles(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/og.jpg"></head></html>`))
	}))
	defer webServer.Close()

	db := &mockStore{
		ogArticles: []database.ArticleForBackfill{
			{URLHash: "hash-1", URL: webServer.URL},
		},
	}

	if err := runOGImageBackfill(context.Background(), db, 3, runConfig{}); err != nil {
		t.Fatalf("runOGImageBackfill returned error: %v", err)
	}
	// Successful extraction must flow through the batch RPC, not per-row PATCH.
	if len(db.batchedImages) != 1 || db.batchedImages[0].URLHash != "hash-1" {
		t.Errorf("expected one batched update for hash-1, got %+v", db.batchedImages)
	}
}

// runOGImageBackfill still returns nil and logs a warning when the batch
// flush fails — the next run picks up unflushed articles naturally.
func TestRunOGImageBackfill_FlushErrorLogged(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html><head><meta property="og:image" content="https://example.com/og.jpg"></head></html>`))
	}))
	defer webServer.Close()

	db := &mockStore{
		ogArticles: []database.ArticleForBackfill{
			{URLHash: "hash-1", URL: webServer.URL},
		},
		batchImagesErr: errors.New("supabase 5xx"),
	}

	if err := runOGImageBackfill(context.Background(), db, 3, runConfig{}); err != nil {
		t.Fatalf("runOGImageBackfill should swallow flush errors, got %v", err)
	}
}

// --- runFetch NotModified + log branch ---

func TestRunFetch_SourceNotModified(t *testing.T) {
	feedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer feedServer.Close()

	etag := `"v1"`
	db := &mockStore{
		sources: []models.Source{
			{ID: "src-1", Name: "S1", FeedURL: feedServer.URL, Language: "en", ETag: &etag},
		},
		fetchLog: &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
	}

	if err := runFetch(context.Background(), db, parser.New(parser.RateLimit{}), 1, runConfig{}); err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
	// One source processed, fetch state should record NotModified success (failures reset).
	if len(db.fetchStateUpdates) != 1 {
		t.Fatalf("fetchStateUpdates = %d, want 1", len(db.fetchStateUpdates))
	}
	if db.fetchStateUpdates[0].ConsecutiveFailures != 0 {
		t.Errorf("failures = %d, want 0 on 304", db.fetchStateUpdates[0].ConsecutiveFailures)
	}
}

// --- runFetch: GetActiveSources error AND UpdateFetchLog error (both warn paths) ---

func TestRunFetch_GetSourcesErrorAndUpdateLogError(t *testing.T) {
	db := &mockStore{
		sourcesErr:   errors.New("db down"),
		fetchLog:     &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
		updateLogErr: errors.New("log update failed"),
	}

	err := runFetch(context.Background(), db, parser.New(parser.RateLimit{}), 5, runConfig{})
	if err == nil {
		t.Fatal("expected error from runFetch")
	}
}

// --- processContentBackfill: connection refused is permanent ---

func TestProcessContentBackfill_ExtractTransportError(t *testing.T) {
	// Closed server -> connection refused. Under the transient allowlist this
	// is permanent (not a timeout/reset), so the article is charged an
	// attempt and nothing is queued.
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachableURL := webServer.URL
	webServer.Close()

	contentExtractor := parser.NewContentExtractor(parser.RateLimit{})
	article := database.ArticleForContentBackfill{URLHash: "hash-1", URL: unreachableURL}
	queue, queued := captureContentQueue()

	if result := processContentBackfill(context.Background(), contentExtractor, article, queue); result != backfillNoUpdate {
		t.Errorf("expected backfillNoUpdate (permanent), got %v", result)
	}
	if len(*queued) != 0 {
		t.Errorf("expected no updates queued on extract error, got %+v", *queued)
	}
}

// --- processOGImageBackfill: connection refused is permanent ---

func TestProcessOGImageBackfill_ExtractTransportError(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachableURL := webServer.URL
	webServer.Close()

	ogExtractor := parser.NewOGImageExtractor(parser.RateLimit{})
	article := database.ArticleForBackfill{URLHash: "hash-1", URL: unreachableURL}
	queue, queued := captureQueue()

	if result := processOGImageBackfill(context.Background(), ogExtractor, article, queue); result != backfillNoUpdate {
		t.Errorf("expected backfillNoUpdate (permanent), got %v", result)
	}
	if len(*queued) != 0 {
		t.Errorf("expected no updates queued on extract error, got %+v", *queued)
	}
}

// --- runContentBackfill with real articles exercises the process closure ---

func TestRunContentBackfill_ProcessesArticles(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head><title>Article</title></head><body><article><p>This is the full article content that is definitely long enough to be extracted by the readability parser. It needs to be well over one hundred characters to pass the length threshold check.</p></article></body></html>`))
	}))
	defer webServer.Close()

	db := &mockStore{
		contentArticles: []database.ArticleForContentBackfill{
			{URLHash: "hash-1", URL: webServer.URL},
		},
	}

	if err := runContentBackfill(context.Background(), db, 2, runConfig{}); err != nil {
		t.Fatalf("runContentBackfill returned error: %v", err)
	}
	// Successful extraction must flow through the batch RPC.
	if len(db.batchedContent) != 1 || db.batchedContent[0].URLHash != "hash-1" {
		t.Errorf("expected one batched update for hash-1, got %+v", db.batchedContent)
	}
}

// runContentBackfill still returns nil and logs a warning when the batch
// flush fails — same partial-progress contract as the image backfill.
func TestRunContentBackfill_FlushErrorLogged(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head><title>Article</title></head><body><article><p>This is the full article content that is definitely long enough to be extracted by the readability parser. It needs to be well over one hundred characters to pass the length threshold check.</p></article></body></html>`))
	}))
	defer webServer.Close()

	db := &mockStore{
		contentArticles: []database.ArticleForContentBackfill{
			{URLHash: "hash-1", URL: webServer.URL},
		},
		batchContentErr: errors.New("supabase 5xx"),
	}

	if err := runContentBackfill(context.Background(), db, 2, runConfig{}); err != nil {
		t.Fatalf("runContentBackfill should swallow flush errors, got %v", err)
	}
}

// --- newRunID fallback path (via randRead injection) ---

func TestNewRunID_RandReadFallback(t *testing.T) {
	saved := randRead
	randRead = func(b []byte) (int, error) { return 0, errors.New("rand failed") }
	defer func() { randRead = saved }()

	id := newRunID()
	// Fallback format is "ts-<nanos>"; length varies but prefix is fixed.
	if !strings.HasPrefix(id, "ts-") {
		t.Errorf("fallback ID = %q, want prefix 'ts-'", id)
	}
}

// --- processSource panic recovery ---

// TestRunFetch_RecoversFromPanic covers the deferred recover in runFetch's
// per-source goroutine. A mockStore whose InsertArticles panics forces the
// recover to wrap the panic value as a FetchResult error.
func TestRunFetch_RecoversFromPanic(t *testing.T) {
	var serverURL string
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rss := fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>t</title><item><title>A</title><link>%s/a</link></item></channel></rss>`, serverURL)
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(rss))
	}))
	defer webServer.Close()
	serverURL = webServer.URL

	db := &mockStore{
		sources: []models.Source{
			{ID: "src-1", Name: "s1", FeedURL: webServer.URL, Language: "en"},
		},
		fetchLog:    &models.FetchLog{ID: "log-1", Status: "running", Errors: []string{}},
		insertPanic: "boom",
	}

	// runFetch should not propagate the panic — the recover wraps it into the
	// source's FetchResult.Error, which ends up in the fetch log's errors slice.
	if err := runFetch(context.Background(), db, parser.New(parser.RateLimit{}), 1, runConfig{}); err != nil {
		t.Fatalf("runFetch returned error: %v", err)
	}
	if len(db.fetchStateUpdates) != 1 {
		t.Fatalf("fetchStateUpdates = %d, want 1", len(db.fetchStateUpdates))
	}
	// The recovered panic should trip the failure counter.
	if db.fetchStateUpdates[0].ConsecutiveFailures == 0 {
		t.Error("expected failures > 0 after panic recovery")
	}
}

// --- runCleanup Fatalf via subprocess (keyed off RSS_WORKER_TEST_MAIN=runCleanup) ---

func TestRunCleanup_FatalfExits(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestRunCleanup_FatalfExits")
	cmd.Env = append(os.Environ(), "RSS_WORKER_TEST_MAIN=runCleanup")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected non-zero exit, got %v (stderr: %s)", err, stderr.String())
	}
	if code := exitErr.ExitCode(); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "Cleanup failed") {
		t.Errorf("stderr missing Cleanup failed; got %q", stderr.String())
	}
}

// --- main() via subprocess (keyed off RSS_WORKER_TEST_MAIN=main) ---

// supabaseMockHandler returns a handler that satisfies the minimal endpoints
// main()'s commands exercise: fetch log create/update, sources listing,
// articles backfill listings, cleanup RPC, and BatchUpdateSourceFetchState.
func supabaseMockHandler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/sources"):
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`[]`))
		case r.Method == "POST" && strings.Contains(r.URL.Path, "/fetch_logs"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`[{"id":"log-1","status":"running","errors":[]}]`))
		case strings.Contains(r.URL.Path, "/fetch_logs"):
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/rpc/cleanup_old_articles"):
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("0"))
		case strings.Contains(r.URL.Path, "/rpc/batch_update_source_fetch_state"):
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`0`))
		case strings.Contains(r.URL.Path, "/articles"):
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}
}

func runMainSubprocess(t *testing.T, args []string, env map[string]string) (string, string, int) {
	t.Helper()
	cmdArgs := append([]string{"-test.run=^$"}, args...)
	cmd := exec.Command(os.Args[0], cmdArgs...)
	cmd.Env = append(os.Environ(), "RSS_WORKER_TEST_MAIN=main")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exit := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exit = ee.ExitCode()
		} else {
			t.Fatalf("unexpected error type: %v", err)
		}
	}
	return stdout.String(), stderr.String(), exit
}

func TestMainBinary_DefaultFetch(t *testing.T) {
	server := httptest.NewServer(supabaseMockHandler(t))
	defer server.Close()

	_, stderr, exit := runMainSubprocess(t, nil, map[string]string{
		"SUPABASE_URL":              server.URL,
		"SUPABASE_SERVICE_ROLE_KEY": "test-key",
	})
	if exit != 0 {
		t.Errorf("exit = %d, want 0 (stderr: %s)", exit, stderr)
	}
	if !strings.Contains(stderr, "run_started") {
		t.Errorf("stderr missing run_started: %s", stderr)
	}
	if !strings.Contains(stderr, "run_completed") {
		t.Errorf("stderr missing run_completed: %s", stderr)
	}
}

func TestMainBinary_CleanupCommand(t *testing.T) {
	server := httptest.NewServer(supabaseMockHandler(t))
	defer server.Close()

	_, stderr, exit := runMainSubprocess(t, []string{"cleanup"}, map[string]string{
		"SUPABASE_URL":              server.URL,
		"SUPABASE_SERVICE_ROLE_KEY": "test-key",
	})
	if exit != 0 {
		t.Errorf("exit = %d, want 0 (stderr: %s)", exit, stderr)
	}
	if !strings.Contains(stderr, "Cleanup complete") {
		t.Errorf("stderr missing Cleanup complete: %s", stderr)
	}
}

func TestMainBinary_BackfillImagesCommand(t *testing.T) {
	server := httptest.NewServer(supabaseMockHandler(t))
	defer server.Close()

	_, stderr, exit := runMainSubprocess(t, []string{"backfill-images"}, map[string]string{
		"SUPABASE_URL":              server.URL,
		"SUPABASE_SERVICE_ROLE_KEY": "test-key",
	})
	if exit != 0 {
		t.Errorf("exit = %d, want 0 (stderr: %s)", exit, stderr)
	}
}

func TestMainBinary_BackfillContentCommand(t *testing.T) {
	server := httptest.NewServer(supabaseMockHandler(t))
	defer server.Close()

	_, stderr, exit := runMainSubprocess(t, []string{"backfill-content"}, map[string]string{
		"SUPABASE_URL":              server.URL,
		"SUPABASE_SERVICE_ROLE_KEY": "test-key",
	})
	if exit != 0 {
		t.Errorf("exit = %d, want 0 (stderr: %s)", exit, stderr)
	}
}

func TestMainBinary_UnknownCommandFailsFast(t *testing.T) {
	server := httptest.NewServer(supabaseMockHandler(t))
	defer server.Close()

	// A typo in the command must not fall through and run the full fetch.
	_, stderr, exit := runMainSubprocess(t, []string{"backfll-images"}, map[string]string{
		"SUPABASE_URL":              server.URL,
		"SUPABASE_SERVICE_ROLE_KEY": "test-key",
	})
	if exit != 1 {
		t.Errorf("exit = %d, want 1 (stderr: %s)", exit, stderr)
	}
	if !strings.Contains(stderr, "unknown command") {
		t.Errorf("stderr missing 'unknown command': %s", stderr)
	}
}

func TestMainBinary_ConfigLoadError(t *testing.T) {
	// No SUPABASE_URL / key → config.Load returns error → Fatalf → exit 1.
	_, stderr, exit := runMainSubprocess(t, nil, map[string]string{
		"SUPABASE_URL":              "",
		"SUPABASE_SERVICE_ROLE_KEY": "",
	})
	if exit != 1 {
		t.Errorf("exit = %d, want 1", exit)
	}
	if !strings.Contains(stderr, "Failed to load config") {
		t.Errorf("stderr missing 'Failed to load config': %s", stderr)
	}
}

func TestMainBinary_FetchError(t *testing.T) {
	// Server that always returns 500 on /sources → runFetch returns error → Fatalf → exit 1.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && strings.Contains(r.URL.Path, "/fetch_logs") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`[{"id":"log-1","status":"running","errors":[]}]`))
			return
		}
		if strings.Contains(r.URL.Path, "/fetch_logs") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// /sources → 500
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	_, stderr, exit := runMainSubprocess(t, nil, map[string]string{
		"SUPABASE_URL":              server.URL,
		"SUPABASE_SERVICE_ROLE_KEY": "test-key",
	})
	if exit != 1 {
		t.Errorf("exit = %d, want 1 (stderr: %s)", exit, stderr)
	}
	if !strings.Contains(stderr, "Fetch failed") {
		t.Errorf("stderr missing 'Fetch failed': %s", stderr)
	}
}

func TestMainBinary_BackfillImagesError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	_, stderr, exit := runMainSubprocess(t, []string{"backfill-images"}, map[string]string{
		"SUPABASE_URL":              server.URL,
		"SUPABASE_SERVICE_ROLE_KEY": "test-key",
	})
	if exit != 1 {
		t.Errorf("exit = %d, want 1 (stderr: %s)", exit, stderr)
	}
}

func TestMainBinary_BackfillContentError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	_, stderr, exit := runMainSubprocess(t, []string{"backfill-content"}, map[string]string{
		"SUPABASE_URL":              server.URL,
		"SUPABASE_SERVICE_ROLE_KEY": "test-key",
	})
	if exit != 1 {
		t.Errorf("exit = %d, want 1 (stderr: %s)", exit, stderr)
	}
}

// --- C-LIMITS: the content backfill shares the per-source byte budget ---

// The fetch path bounds what one feed stores per run, but the daily content
// backfill re-fetches every article stored without content and writes up to
// maxContentLen runes for each. Without the same per-source budget, a hostile
// feed defeats the fetch-path bound by serving short pages at fetch time and
// huge ones at backfill time.
func TestRunContentBackfill_EnforcesPerSourceByteBudget(t *testing.T) {
	const wantMaxSourceBytes = 2 << 20
	page := `<html><head><title>a</title></head><body><article><p>` +
		strings.Repeat("lorem ", 45_000) + // ~270 KB of text, clamped to 200K runes
		`</p></article></body></html>`
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(page))
	}))
	defer webServer.Close()

	fast := runConfig{parserRateLimit: parser.RateLimit{RPS: 10_000, Burst: 10_000}}

	var articles []database.ArticleForContentBackfill
	for i := 0; i < 15; i++ { // 15 × 200 KB ≈ 3 MB from one source
		articles = append(articles, database.ArticleForContentBackfill{
			URLHash: fmt.Sprintf("hash-%d", i),
			URL:     webServer.URL,
		})
	}
	db := &mockStore{contentArticles: articles}

	if err := runContentBackfill(context.Background(), db, 2, fast); err != nil {
		t.Fatalf("runContentBackfill: %v", err)
	}
	total := 0
	for _, u := range db.batchedContent {
		total += len(u.Content)
	}
	if len(db.batchedContent) == 0 {
		t.Fatal("budget starved the source entirely; expected some content to be written")
	}
	if total > wantMaxSourceBytes {
		t.Fatalf("backfill wrote %d bytes for one source, want <= %d", total, wantMaxSourceBytes)
	}
}

// The budget is per source, not per run: one hostile source exhausting its
// allowance must not starve the others.
func TestRunContentBackfill_BudgetIsPerSource(t *testing.T) {
	page := `<html><head><title>a</title></head><body><article><p>` +
		strings.Repeat("lorem ", 45_000) + `</p></article></body></html>`
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(page))
	}))
	defer webServer.Close()
	brokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 404 is permanent: unlike a transient 5xx, it is charged an attempt.
		w.WriteHeader(http.StatusNotFound)
	}))
	defer brokenServer.Close()

	fast := runConfig{parserRateLimit: parser.RateLimit{RPS: 10_000, Burst: 10_000}}

	var articles []database.ArticleForContentBackfill
	for _, src := range []string{"src-a", "src-b"} {
		for i := 0; i < 15; i++ {
			articles = append(articles, database.ArticleForContentBackfill{
				URLHash:  fmt.Sprintf("%s-%d", src, i),
				URL:      webServer.URL,
				SourceID: src,
			})
		}
	}
	// A genuine permanent extraction failure in the same run, to tell the two
	// apart from a transient budget refusal.
	articles = append(articles, database.ArticleForContentBackfill{
		URLHash: "src-a-broken", URL: brokenServer.URL, SourceID: "src-a",
	})
	db := &mockStore{contentArticles: articles}

	if err := runContentBackfill(context.Background(), db, 2, fast); err != nil {
		t.Fatalf("runContentBackfill: %v", err)
	}
	sourceOf := map[string]string{}
	for _, a := range articles {
		sourceOf[a.URLHash] = a.SourceID
	}
	perSource := map[string]int{}
	for _, u := range db.batchedContent {
		perSource[sourceOf[u.URLHash]] += len(u.Content)
	}
	for _, src := range []string{"src-a", "src-b"} {
		if perSource[src] == 0 || perSource[src] > parser.MaxFeedBytes {
			t.Errorf("%s wrote %d bytes, want 0 < n <= %d", src, perSource[src], parser.MaxFeedBytes)
		}
	}
	// A budget refusal is not the article's failure: charging it an attempt
	// would let a source's tail articles exhaust BACKFILL_MAX_ATTEMPTS on
	// budget alone and never get content, though a later run would fit them.
	// Real extraction failures are still charged.
	if got := strings.Join(db.bumpedContent, ","); got != "src-a-broken" {
		t.Errorf("bumped %q, want only the genuinely failed article src-a-broken", got)
	}
}

func TestProcessContentBackfill_RefusedByBudget(t *testing.T) {
	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head><title>Article</title></head><body><article><p>This is the full article content that is definitely long enough to be extracted by the readability parser. It needs to be well over one hundred characters to pass the length threshold check.</p></article></body></html>`))
	}))
	defer webServer.Close()

	var gotSource string
	refuse := func(sourceID string, _ database.ContentUpdate) bool { gotSource = sourceID; return false }
	article := database.ArticleForContentBackfill{URLHash: "hash-1", URL: webServer.URL, SourceID: "src-x"}

	if got := processContentBackfill(context.Background(), parser.NewContentExtractor(parser.RateLimit{}), article, refuse); got != backfillRetryLater {
		t.Errorf("expected backfillRetryLater when the queue refuses the update, got %v", got)
	}
	if gotSource != "src-x" {
		t.Errorf("queue got source %q, want src-x", gotSource)
	}
}
