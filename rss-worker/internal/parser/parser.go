// Package parser provides RSS/Atom feed parsing and article enrichment.
//
// The parser uses gofeed for feed parsing and enriches articles with:
//   - og:image extraction for high-resolution header images (5 concurrent workers)
//   - Content extraction via go-readability for full article text (3 concurrent workers)
//
// The enrichment is performed in parallel with worker pools to balance
// throughput against server load.
package parser

import (
	"context"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/mmcdole/gofeed"
	"github.com/pulsefeed/rss-worker/internal/httputil"
	"github.com/pulsefeed/rss-worker/internal/logger"
	"github.com/pulsefeed/rss-worker/internal/models"
	"golang.org/x/net/idna"
)

// Parser handles RSS/Atom feed parsing and article enrichment.
// It combines gofeed for parsing with custom extractors for images and content.
type Parser struct {
	// fp is set per ParseFeed call so concurrent goroutines don't share the
	// gofeed.Parser's lazily-initialized translator fields. The shared HTTP
	// client is reused via the fpClient field.
	fpClient         *http.Client
	ogExtractor      *OGImageExtractor // Extracts og:image from article pages
	contentExtractor *ContentExtractor // Extracts article text via readability
}

// DefaultHostRPS and DefaultHostBurst are the per-host rate limits used when
// a RateLimit leaves a field at zero.
const (
	DefaultHostRPS   = 2.0
	DefaultHostBurst = 5

	// MaxFeedBodyBytes caps the RSS feed response body to prevent a hostile
	// publisher from streaming gigabytes of XML and exhausting memory. 50 MB
	// is generous — real feeds top out below 1 MB.
	MaxFeedBodyBytes = 50 << 20

	// MaxArticlesPerFeed and MaxFeedBytes bound what one feed can add to the
	// database per fetch. The body cap above bounds worker memory, not rows: a
	// 50 MB feed of tiny items, each with a fresh link, would insert hundreds of
	// thousands of rows in one run, and a few full-content items per run could
	// fill the free-tier quota (500 MB) that took the project down in April
	// 2026. Real feeds list well under 100 items and a 2-hour fetch window adds
	// a handful of new ones, so neither bound touches legitimate input in
	// practice; when they do bind, the newest items win.
	MaxArticlesPerFeed = 100
	MaxFeedBytes       = 2 << 20

	// MaxValidatorLen caps the ETag / Last-Modified a feed's response can make
	// us store on its sources row and resend on every fetch. Go's client admits
	// up to 10 MB of response headers; real validators are a quoted hash or a
	// 29-byte HTTP date.
	MaxValidatorLen = 1024

	// Per-field length caps (in runes). Anything longer is silently
	// truncated. Caps the DB-bloat amplification factor a single hostile
	// item can produce.
	maxTitleLen   = 500
	maxSummaryLen = 4096
	maxContentLen = 200_000
	maxAuthorLen  = 200
	maxURLLen     = 2048
)

// RateLimit holds the per-host throttling applied to every HTTP client a
// Parser builds. Zero values fall back to DefaultHostRPS / DefaultHostBurst,
// so callers that do not care about politeness can pass RateLimit{}.
type RateLimit struct {
	RPS   float64
	Burst int
}

func (r RateLimit) rps() float64 {
	if r.RPS <= 0 {
		return DefaultHostRPS
	}
	return r.RPS
}

func (r RateLimit) burst() int {
	if r.Burst <= 0 {
		return DefaultHostBurst
	}
	return r.Burst
}

// newRateLimitTransport builds a rate-limited transport with the SSRF-safe
// dialer inside. One transport is created per fetch type (feed, og:image,
// content) so each type keeps its own per-host budget: sharing a single bucket
// across the three would let a slow og:image queue delay feed and content
// requests on the same host, and the 10s og:image client timeout would expire
// waiting for a token.
func newRateLimitTransport(rl RateLimit) *httputil.RateLimitingTransport {
	return httputil.NewRateLimitingTransport(nil, rl.rps(), rl.burst())
}

// newClient builds an HTTP client on a shared transport through the approved
// httputil factory, keeping the per-client timeout and the SSRF redirect cap.
// Sharing one transport across clients enforces per-host politeness once.
func newClient(timeout time.Duration, maxRedirects int, t *httputil.RateLimitingTransport) *http.Client {
	return httputil.NewClientWithTransport(timeout, t, maxRedirects)
}

// EffectiveContentCap returns the effective per-article content cap (in runes)
// given an optional per-source override. A nil or non-positive perSource value
// falls through to the global maxContentLen ceiling. A positive perSource is
// clamped to MIN(perSource, maxContentLen) so a misconfigured large value
// (e.g. a typo'd UPDATE setting a source to 50_000_000) cannot escape the
// global ceiling that defends against memory exhaustion from a hostile feed.
//
// Exported so the backfill path (main.processContentBackfill) can apply the
// same clamp the initial-parse path applies; sharing this function keeps the
// two cutoffs from drifting.
func EffectiveContentCap(perSource *int) int {
	if perSource == nil || *perSource <= 0 {
		return maxContentLen
	}
	if *perSource < maxContentLen {
		return *perSource
	}
	return maxContentLen
}

// SanitizeContent is the exported entry point used by callers outside the
// parser package (notably main.processContentBackfill) so backfill writes
// receive the same control-char / bidi-codepoint stripping + rune-count
// truncation as the initial-parse writes. Pass maxRunes = 0 to skip
// truncation. Param name matches sanitizeText's `max` convention and avoids
// shadowing the Go builtin cap().
func SanitizeContent(s string, maxRunes int) string {
	return sanitizeText(s, maxRunes)
}

// New creates a new Parser. Each fetch type (feed, og:image, content) gets its
// own rate-limited transport, so per-host politeness is enforced per type: a
// slow queue for one type never delays the others, and the bounded og:image
// client timeout is not consumed waiting for a token. The three budgets together
// still cap the total request rate against any single publisher.
func New(rl RateLimit) *Parser {
	return &Parser{
		fpClient:         newClient(30*time.Second, 5, newRateLimitTransport(rl)),
		ogExtractor:      &OGImageExtractor{client: newClient(10*time.Second, 3, newRateLimitTransport(rl))},
		contentExtractor: &ContentExtractor{client: newClient(15*time.Second, 3, newRateLimitTransport(rl))},
	}
}

// newGofeedParser returns a gofeed.Parser with all translator fields
// pre-populated to avoid the lazy-init data race when the parser is shared
// across goroutines. Each ParseFeed call instantiates its own gofeed.Parser
// since gofeed's internal state is not safe for concurrent use beyond this.
func newGofeedParser(client *http.Client) *gofeed.Parser {
	fp := gofeed.NewParser()
	fp.AtomTranslator = &gofeed.DefaultAtomTranslator{}
	fp.RSSTranslator = &gofeed.DefaultRSSTranslator{}
	fp.JSONTranslator = &gofeed.DefaultJSONTranslator{}
	fp.Client = client
	return fp
}

// ParseResult carries the articles extracted from a feed plus the conditional-GET
// validators the worker should persist for the next fetch. NotModified is true
// when the origin returned 304 — in that case Articles is empty and ETag /
// LastModified hold the validator to keep sending (the parser falls back to the
// source's existing validator if the 304 response doesn't echo one).
type ParseResult struct {
	Articles     []*models.Article
	ETag         string
	LastModified string
	NotModified  bool
}

// ParseFeed fetches and parses an RSS feed with conditional-GET support.
//
// Unlike gofeed's built-in ParseURLWithContext, this does the HTTP call
// explicitly so it can:
//   - attach If-None-Match / If-Modified-Since from the source's stored
//     validators, and
//   - inspect the status code to short-circuit on 304 Not Modified, returning
//     NotModified=true without touching the body, and
//   - wrap the body in io.LimitReader so a hostile feed can't exhaust memory
//     by streaming gigabytes of XML inside the request timeout.
//
// The shared rate-limited client (set in New()) is reused so per-host
// throttling still applies. A fresh gofeed.Parser is allocated per call to
// avoid the lazy-translator data race.
func (p *Parser) ParseFeed(ctx context.Context, source models.Source) (*ParseResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.FeedURL, nil)
	if err != nil {
		return nil, err
	}
	if etag := storedValidator(source.ETag); etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lm := storedValidator(source.LastModified); lm != "" {
		req.Header.Set("If-Modified-Since", lm)
	}
	// Some publishers reject no-User-Agent requests; match what gofeed
	// would have sent by default.
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "pulse-rss-worker/1.0 (+gofeed)")
	}

	resp, err := p.fpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		// RFC 7232: the server MAY omit ETag/Last-Modified on 304. When it
		// does, preserve what we sent so the next run still benefits from
		// the conditional GET.
		etag := validator(resp.Header.Get("ETag"))
		if etag == "" {
			etag = storedValidator(source.ETag)
		}
		lm := validator(resp.Header.Get("Last-Modified"))
		if lm == "" {
			lm = storedValidator(source.LastModified)
		}
		return &ParseResult{NotModified: true, ETag: etag, LastModified: lm}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("feed fetch failed: %s", resp.Status)
	}

	// Cap body size to defend against memory exhaustion from a hostile feed.
	body := io.LimitReader(resp.Body, MaxFeedBodyBytes)
	fp := newGofeedParser(p.fpClient)
	feed, err := fp.Parse(body)
	if err != nil {
		return nil, err
	}

	// Cap is invariant per ParseFeed call — computed once and threaded into
	// both the per-item path (itemToArticle) and the enrichment workers.
	// `now` is likewise fixed per call so every item shares one instant.
	contentCap := EffectiveContentCap(source.MaxContentLength)
	now := time.Now()

	articles := make([]*models.Article, 0, len(feed.Items))

	for _, item := range feed.Items {
		article := p.itemToArticle(item, source, contentCap, now)
		if article != nil {
			articles = append(articles, article)
		}
	}
	// Capped before enrichment so it also bounds the og:image / content
	// fetches a feed can trigger.
	articles = capNewest(articles, MaxArticlesPerFeed)

	// Fetch og:images in parallel for high-resolution header images
	p.enrichWithOGImages(ctx, articles)

	// Extract content for articles that don't have it from RSS.
	p.enrichWithContent(ctx, articles, contentCap)

	// Budgeted after enrichment, once every article's stored size is known.
	articles = fitByteBudget(articles, MaxFeedBytes)

	return &ParseResult{
		Articles:     articles,
		ETag:         validator(resp.Header.Get("ETag")),
		LastModified: validator(resp.Header.Get("Last-Modified")),
	}, nil
}

// validator returns v, or "" when it is longer than MaxValidatorLen. Dropped,
// not truncated: a truncated validator can never match.
func validator(v string) string {
	if len(v) > MaxValidatorLen {
		return ""
	}
	return v
}

// storedValidator applies the same cap to a validator read back from the
// sources row, so one stored before the cap existed is no longer resent and
// is cleared on the next successful fetch.
func storedValidator(v *string) string {
	if v == nil {
		return ""
	}
	return validator(*v)
}

// capNewest keeps the limit newest articles by PublishedAt, in feed order.
// Newest rather than first: some feeds (notably podcast back catalogues) list
// oldest-first, and a head cut would then drop every new item forever.
func capNewest(articles []*models.Article, limit int) []*models.Article {
	if len(articles) <= limit {
		return articles
	}
	keep := make([]bool, len(articles))
	for _, i := range newestFirst(articles)[:limit] {
		keep[i] = true
	}
	return keepMarked(articles, keep)
}

// fitByteBudget bounds the total storedBytes of articles to budget, spending
// it newest-first. An article that does not fit is stored without its content
// if that is enough (the content backfill can fill it in later), and dropped
// otherwise. Output is in feed order. Older items are usually ones already
// stored (the insert skips them as duplicates), so when the budget binds on a
// real feed it costs nothing.
func fitByteBudget(articles []*models.Article, budget int) []*models.Article {
	total := 0
	for _, a := range articles {
		total += storedBytes(a)
	}
	if total <= budget {
		return articles
	}
	keep := make([]bool, len(articles))
	// Work on a copy so the input articles are never mutated: a stripped
	// article is a distinct value, and callers that retain the original
	// slice (tests, future reuse) must not see content silently deleted.
	stored := make([]*models.Article, len(articles))
	copy(stored, articles)
	for _, i := range newestFirst(articles) {
		a := stored[i]
		size := storedBytes(a)
		if size > budget && a.Content != nil {
			clone := *a
			clone.Content = nil
			size -= len(*a.Content)
			stored[i] = &clone
		}
		if size > budget {
			continue
		}
		budget -= size
		keep[i] = true
	}
	return keepMarked(stored, keep)
}

// storedBytes is the publisher-controlled text an article adds to its row.
func storedBytes(a *models.Article) int {
	n := len(a.Title) + len(a.URL)
	for _, s := range []*string{a.Summary, a.Content, a.Author, a.ImageURL, a.ThumbnailURL, a.MediaURL} {
		if s != nil {
			n += len(*s)
		}
	}
	return n
}

// newestFirst returns article indices ordered by PublishedAt, newest first;
// ties keep feed order.
func newestFirst(articles []*models.Article) []int {
	order := make([]int, len(articles))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(x, y int) bool {
		return articles[order[x]].PublishedAt.After(articles[order[y]].PublishedAt)
	})
	return order
}

// keepMarked returns the articles whose keep flag is set, in their original order.
func keepMarked(articles []*models.Article, keep []bool) []*models.Article {
	out := make([]*models.Article, 0, len(articles))
	for i, a := range articles {
		if keep[i] {
			out = append(out, a)
		}
	}
	return out
}

// enrichStats holds success/failure counts from an enrichment pass.
type enrichStats struct {
	Success int
	Failed  int
}

// enrichmentPoolOptions configures runEnrichmentPool.
type enrichmentPoolOptions struct {
	// maxWorkers is the maximum number of concurrent workers.
	maxWorkers int
	// snapshot captures an article's target field before process runs.
	snapshot func(*models.Article) *string
	// process fetches and assigns the enrichment for one article.
	process func(context.Context, *models.Article)
}

// runEnrichmentPool fans articles across up to maxWorkers goroutines and
// counts how many had their target field changed by process. Articles left
// unprocessed when ctx is cancelled count as neither success nor failure.
// Callers must skip empty slices: both enrichment passes do so before calling.
func runEnrichmentPool(ctx context.Context, articles []*models.Article, opts enrichmentPoolOptions) enrichStats {
	numWorkers := min(opts.maxWorkers, len(articles))

	work := make(chan *models.Article, opts.maxWorkers*2)
	var wg sync.WaitGroup
	var success, failed atomic.Int32

	for range numWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for article := range work {
				select {
				case <-ctx.Done():
					return
				default:
					before := opts.snapshot(article)
					opts.process(ctx, article)
					if opts.snapshot(article) != before {
						success.Add(1)
					} else {
						failed.Add(1)
					}
				}
			}
		}()
	}

	for _, article := range articles {
		select {
		case work <- article:
		case <-ctx.Done():
		}
	}
	close(work)

	wg.Wait()
	return enrichStats{Success: int(success.Load()), Failed: int(failed.Load())}
}

// enrichWithOGImages fetches og:image for each article in parallel.
// Uses a worker pool to avoid overwhelming servers.
func (p *Parser) enrichWithOGImages(ctx context.Context, articles []*models.Article) {
	logger.Infof("[OG] Starting og:image enrichment for %d articles", len(articles))

	if len(articles) == 0 {
		logger.Debugf("[OG] No articles to process")
		return
	}

	stats := runEnrichmentPool(ctx, articles, enrichmentPoolOptions{
		maxWorkers: 5,
		snapshot:   func(article *models.Article) *string { return article.ImageURL },
		process:    p.fetchOGImageForArticle,
	})
	logger.Infof("[OG] Completed og:image enrichment: success=%d, failed=%d", stats.Success, stats.Failed)
}

// fetchOGImageForArticle fetches the og:image for a single article
func (p *Parser) fetchOGImageForArticle(ctx context.Context, article *models.Article) {
	ogImage, err := p.ogExtractor.ExtractOGImage(ctx, article.URL)
	if err != nil {
		logger.Debugf("[OG] ERROR fetching %s: %v", article.URL, err)
		return
	}

	if ogImage != "" {
		// Only update if og:image is different from the RSS thumbnail
		if article.ThumbnailURL == nil || ogImage != *article.ThumbnailURL {
			article.ImageURL = &ogImage
			logger.Debugf("[OG] SUCCESS %s -> %s", article.URL, ogImage)
		} else {
			logger.Debugf("[OG] SAME as thumbnail for %s", article.URL)
		}
	} else {
		logger.Debugf("[OG] NOT FOUND for %s", article.URL)
	}
}

// enrichWithContent extracts full article content for articles that don't have it.
// contentCap is the effective per-source content length cap (runes) applied
// after extraction; passed in from ParseFeed so all workers use the same value.
func (p *Parser) enrichWithContent(ctx context.Context, articles []*models.Article, contentCap int) {
	var needsContent []*models.Article
	for _, article := range articles {
		if article.Content == nil || *article.Content == "" {
			needsContent = append(needsContent, article)
		}
	}

	if len(needsContent) == 0 {
		logger.Debugf("[CONTENT] All articles have content from RSS")
		return
	}

	logger.Infof("[CONTENT] Starting content extraction for %d articles", len(needsContent))

	stats := runEnrichmentPool(ctx, needsContent, enrichmentPoolOptions{
		maxWorkers: 3, // Lower than og:image since content extraction is heavier
		snapshot:   func(article *models.Article) *string { return article.Content },
		process:    func(ctx context.Context, article *models.Article) { p.fetchContentForArticle(ctx, article, contentCap) },
	})
	logger.Infof("[CONTENT] Completed content extraction: success=%d, failed=%d", stats.Success, stats.Failed)
}

// fetchContentForArticle extracts content for a single article. contentCap is
// the per-source-aware rune cap (already clamped to the global ceiling by
// EffectiveContentCap upstream).
func (p *Parser) fetchContentForArticle(ctx context.Context, article *models.Article, contentCap int) {
	content, err := p.contentExtractor.ExtractTextContent(ctx, article.URL)
	if err != nil {
		logger.Debugf("[CONTENT] ERROR fetching %s: %v", article.URL, err)
		return
	}

	if content != "" {
		content = sanitizeText(content, contentCap)
		article.Content = &content
		logger.Debugf("[CONTENT] SUCCESS %s (%d chars)", article.URL, len(content))
	} else {
		logger.Debugf("[CONTENT] NOT FOUND for %s", article.URL)
	}
}

// itemToArticle converts a gofeed.Item to our Article model.
// Returns nil if the item is missing a required field or has an unsafe URL.
// contentCap is the per-source-aware content rune ceiling, hoisted out of
// the per-item loop in ParseFeed since it's invariant across items. `now`
// is the same fixed instant used for every item in one ParseFeed call.
func (p *Parser) itemToArticle(item *gofeed.Item, source models.Source, contentCap int, now time.Time) *models.Article {
	if item.Title == "" {
		return nil
	}
	link := strings.TrimSpace(item.Link)
	if link == "" || !isSafeArticleURL(link) {
		return nil
	}
	link = canonicalizeURL(link)
	if len(link) > maxURLLen {
		return nil
	}

	article := models.NewArticle(
		sanitizeText(strings.TrimSpace(item.Title), maxTitleLen),
		link,
		source.ID,
		source.CategoryID,
		source.Language,
		clampPublishedDate(parsePublishedDate(item, now), now),
	)

	// Set denormalized source/category fields
	article.SourceName = &source.Name
	article.SourceSlug = &source.Slug
	if catName := source.CategoryName(); catName != "" {
		article.CategoryName = &catName
	}
	if catSlug := source.CategorySlug(); catSlug != "" {
		article.CategorySlug = &catSlug
	}

	// Summary/Description (truncated to first paragraph)
	if item.Description != "" {
		desc := cleanHTML(item.Description)
		desc = truncateToFirstParagraph(desc)
		desc = sanitizeText(desc, maxSummaryLen)
		article.Summary = &desc
	}

	// Content (if available) — clamped via the hoisted contentCap.
	if item.Content != "" {
		content := cleanHTML(item.Content)
		content = sanitizeText(content, contentCap)
		article.Content = &content
	}

	article.Author = extractAuthor(item)

	// Image: Use RSS image as thumbnail, og:image will be fetched later for full-size
	thumbnailURL := extractImageURL(item)
	if thumbnailURL != "" && isSafeMediaURL(thumbnailURL) {
		article.ThumbnailURL = &thumbnailURL
		// Also set ImageURL as fallback in case og:image fetch fails
		article.ImageURL = &thumbnailURL
	}

	extractMediaInfo(item, article)

	return article
}

// isSafeArticleURL accepts only http/https URLs with a non-empty host, no
// embedded userinfo, no control/bidi-override codepoints, and no host that a
// client resolves to a non-public address on its own (forbidden or obfuscated
// IP literal, localhost, mDNS) — judged as the client parses the host, see
// hostIsUnsafeForClient. This is a *storage* guard: unlike the worker's
// own fetch (protected at the dial layer by httputil.SafeTransport, which
// re-resolves and rejects forbidden IPs), these URLs are persisted and shipped
// to iOS clients, which then dereference them. So the same value must be safe
// to hand a client, not just safe for us to fetch.
//
// It is shared by every publisher-supplied URL sink — article link
// (itemToArticle), thumbnail / RSS-image / media (isSafeMediaURL), and og:image
// (isAcceptableOGImage) — so all four enforce one consistent policy.
func isSafeArticleURL(raw string) bool {
	// Invalid UTF-8 is refused outright. The URL is JSON-encoded for storage,
	// which rewrites invalid bytes to U+FFFD, so the checks below would judge a
	// different string from the one stored and served; and x/net/idna's
	// handling of invalid UTF-8 varies with its Unicode tables (chosen by Go
	// version), so the host check would too.
	if !utf8.ValidString(raw) || urlHasUnsafeRune(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Host == "" {
		return false
	}
	// Reject embedded userinfo: https://www.reuters.com@evil.example/ parses
	// with Host=evil.example but renders trusted-looking — a phishing / host
	// spoof once stored and shown to iOS.
	if u.User != nil {
		return false
	}
	// Reject hosts that reach a non-public address on the client without a
	// DNS answer we could vet — a client-side SSRF / internal-network-probe
	// vector once served to iOS.
	if hostIsUnsafeForClient(u.Hostname()) {
		return false
	}
	return true
}

// clientIDNA maps a host the way the WHATWG URL parser does ("domain to
// ASCII": UTS #46, non-transitional, CheckBidi + CheckJoiners on,
// CheckHyphens and UseSTD3ASCIIRules off). WebKit — iOS's URL parser — follows
// that spec, so this is the host the client will actually look up.
var clientIDNA = idna.New(
	idna.MapForLookup(),
	idna.BidiRule(),
	idna.Transitional(false),
	idna.StrictDomainName(false),
	idna.CheckHyphens(false),
)

// hostIsUnsafeForClient reports whether a client handed this URL host would
// reach a non-public address without consulting public DNS: a forbidden or
// obfuscated IP literal, or a name the device resolves itself.
//
// The checks run on the host as the client interprets it (clientHost), not on
// the raw string. Checking the raw string let `169.254.169.254.` (trailing
// root dot), `１６９．２５４．…` (fullwidth digits, which UTS #46 maps to
// ASCII), `localhost` and `[fe80::1%25en0]` through, although each reaches the
// same internal address once WebKit parses it.
func hostIsUnsafeForClient(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return httputil.IsForbiddenIP(ip)
	}
	h, ok := clientHost(host)
	if !ok {
		return true
	}
	return isLocalOnlyName(h) || hostIsForbiddenIPLiteral(h)
}

// clientHost returns host as a WHATWG URL parser resolves it — UTS #46-mapped
// to lowercase ASCII, minus one trailing root dot (the WHATWG IPv4 parser
// drops it) — or ok=false for a host such a client cannot load, which is
// therefore never worth storing.
func clientHost(host string) (h string, ok bool) {
	// Canonical IPv6 literals were already handled by net.ParseIP; anything
	// else with ':' or '%' is a zone-scoped (fe80::1%en0) or malformed bracket
	// literal. A zone names a local interface, so it is never a public host.
	if strings.ContainsAny(host, ":%") {
		return "", false
	}
	ascii, err := clientIDNA.ToASCII(host)
	if err != nil {
		return "", false
	}
	return strings.TrimSuffix(ascii, "."), true
}

// isLocalOnlyName reports whether h (from clientHost) is a name public DNS
// can never answer, so it can only resolve to the user's device or network: a
// dotless name (search domains, LLMNR, mDNS; ICANN bars dotless public
// names), localhost and *.localhost (RFC 6761, loopback), *.local (RFC 6762,
// multicast DNS), *.home.arpa (RFC 8375, home networks) or *.internal
// (ICANN's private-use reservation). No publisher URL legitimately uses one.
func isLocalOnlyName(h string) bool {
	if !strings.Contains(h, ".") {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".home.arpa", ".internal"} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// hostIsForbiddenIPLiteral reports whether host (a url.Hostname() result) is an
// IP literal an SSRF-aware storage guard must refuse. It catches two cases the
// bare scheme/host lexical check misses:
//   - a canonical IP literal (dotted-quad IPv4 or IPv6) in a forbidden range
//     (httputil.IsForbiddenIP); and
//   - an obfuscated inet_aton-style IPv4 literal (decimal "2852039166", hex
//     "0x7f000001", octal "0177.0.0.1", short "a.b.c" forms) that net.ParseIP
//     does NOT recognize but iOS's getaddrinfo will. These are never legitimate
//     in a publisher URL, so any such literal is rejected outright.
func hostIsForbiddenIPLiteral(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return httputil.IsForbiddenIP(ip)
	}
	return obfuscatedIPv4(host) != nil
}

// obfuscatedIPv4 decodes host as a legacy inet_aton-style IPv4 literal, or
// returns nil if host is not one (e.g. a real DNS name, where at least one
// label fails to parse as a numeric part). net.ParseIP already handles the
// canonical dotted-quad form, so this only needs to cover the 1–4 part
// decimal/hex/octal encodings it rejects.
func obfuscatedIPv4(host string) net.IP {
	if host == "" {
		return nil
	}
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return nil
	}
	nums := make([]uint64, len(parts))
	for i, p := range parts {
		n, ok := parseIPv4Part(p)
		if !ok {
			return nil
		}
		nums[i] = n
	}
	// Accumulate in a uint64 (each term is range-checked first, so the value
	// never exceeds 32 bits) and split into octets with explicit & 0xFF masks.
	// Staying in uint64 + masking avoids narrowing conversions that would
	// otherwise trip gosec G115 (integer-overflow); the masks make each octet
	// provably in range.
	var addr uint64
	switch len(parts) {
	case 1: // a — whole 32-bit value
		if nums[0] > 0xFFFFFFFF {
			return nil
		}
		addr = nums[0]
	case 2: // a.b — a(8) . b(24)
		if nums[0] > 0xFF || nums[1] > 0xFFFFFF {
			return nil
		}
		addr = nums[0]<<24 | nums[1]
	case 3: // a.b.c — a(8).b(8).c(16)
		if nums[0] > 0xFF || nums[1] > 0xFF || nums[2] > 0xFFFF {
			return nil
		}
		addr = nums[0]<<24 | nums[1]<<16 | nums[2]
	default: // a.b.c.d
		for _, n := range nums {
			if n > 0xFF {
				return nil
			}
		}
		addr = nums[0]<<24 | nums[1]<<16 | nums[2]<<8 | nums[3]
	}
	return net.IPv4(
		byte((addr>>24)&0xFF),
		byte((addr>>16)&0xFF),
		byte((addr>>8)&0xFF),
		byte(addr&0xFF),
	)
}

// parseIPv4Part parses one component of an inet_aton-style IPv4 literal,
// honoring the C base prefixes inet_aton accepts: "0x"/"0X" → hex, a leading
// "0" → octal, otherwise decimal. Returns (value, true) on success.
func parseIPv4Part(p string) (uint64, bool) {
	if p == "" {
		return 0, false
	}
	base := 10
	s := p
	switch {
	case len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X'):
		base, s = 16, s[2:]
	case len(s) >= 2 && s[0] == '0':
		base, s = 8, s[1:]
	}
	if s == "" { // bare "0x" / "0X" — treat the value as zero
		return 0, true
	}
	n, err := strconv.ParseUint(s, base, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// isSafeMediaURL is isSafeArticleURL plus a length cap. Thumbnail / enclosure
// URLs are stored verbatim and served to iOS, so — unlike the article link,
// which is canonicalized and length-checked in itemToArticle — they need their
// own maxURLLen ceiling here. Stops `javascript:`/`data:` URLs and oversized /
// control-char-bearing publisher URLs from propagating to clients.
func isSafeMediaURL(raw string) bool {
	return len(raw) <= maxURLLen && isSafeArticleURL(raw)
}

// urlHasUnsafeRune reports whether a stored URL contains a control character
// (C0/C1, including tab/newline which are illegal in URLs and enable header /
// URL spoofing) or a Unicode bidi-override codepoint (which can visually spoof
// the rendered URL on iOS). title/summary/content/author get the equivalent
// stripping via sanitizeText; URL fields, which must not be mutated, are
// rejected outright instead.
func urlHasUnsafeRune(raw string) bool {
	for _, r := range raw {
		if r == '\t' || r == '\n' || isControlOrBidi(r) {
			return true
		}
	}
	return false
}

// canonicalizeURL strips the fragment, lowercases scheme/host, and sorts the
// query so semantically-equivalent URLs hash to the same SHA-256. Returns the
// input untouched on parse error so dedup never silently widens.
func canonicalizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Fragment = ""
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Host != "" {
		u.Host = strings.ToLower(u.Host)
	}
	if u.RawQuery != "" {
		u.RawQuery = canonicalizeRawQuery(u.RawQuery)
	}
	return u.String()
}

// canonicalizeRawQuery sorts the &-separated parameters of a raw query string
// so semantically-equivalent URLs hash identically — WITHOUT the lossy
// url.Values round-trip. url.Values.Encode (via url.Query) silently DROPS the
// entire query when it contains a ';' (Go 1.17+ rejects ';' as a separator),
// which collapsed distinct articles like `?id=1;ref=x` and `?id=2;ref=x` to
// one url_hash and silently suppressed all but the first. Sorting the raw
// segments preserves every byte (including ';') while keeping dedup canonical.
func canonicalizeRawQuery(raw string) string {
	params := strings.Split(raw, "&")
	sort.Strings(params)
	return strings.Join(params, "&")
}

// parsePublishedDate extracts the publication date from a feed item,
// falling back to UpdatedParsed then `now`. `now` is injected so boundary
// behavior (clamp, fallback) is deterministic and testable.
func parsePublishedDate(item *gofeed.Item, now time.Time) time.Time {
	if item.PublishedParsed != nil {
		return *item.PublishedParsed
	}
	if item.UpdatedParsed != nil {
		return *item.UpdatedParsed
	}
	return now
}

// clampPublishedDate bounds the published_at to [10y ago, now+1h]. A
// far-future timestamp from a malicious feed would otherwise pin the article
// at the top of the feed forever; a far-past timestamp would skip cleanup.
func clampPublishedDate(t time.Time, now time.Time) time.Time {
	earliest := now.AddDate(-10, 0, 0)
	latest := now.Add(1 * time.Hour)
	if t.Before(earliest) {
		return earliest
	}
	if t.After(latest) {
		return latest
	}
	return t
}

// extractAuthor returns the author name from a feed item, or nil if unavailable.
func extractAuthor(item *gofeed.Item) *string {
	var name string
	if item.Author != nil && item.Author.Name != "" {
		name = item.Author.Name
	} else if len(item.Authors) > 0 && item.Authors[0].Name != "" {
		name = item.Authors[0].Name
	} else {
		return nil
	}
	sanitized := sanitizeText(name, maxAuthorLen)
	if sanitized == "" {
		return nil
	}
	return &sanitized
}

// extractMediaInfo populates the article's media fields from RSS enclosures.
func extractMediaInfo(item *gofeed.Item, article *models.Article) {
	media := extractMediaEnclosure(item)
	if media == nil {
		return
	}
	if !isSafeMediaURL(media.URL) {
		return
	}
	mimeType := sanitizeMIMEType(media.MIMEType)
	if mimeType == "" {
		return
	}
	// extractMediaEnclosure already filtered to audio/* or video/* prefixes,
	// so determineMediaType can't return "" here.
	mediaType := determineMediaType(mimeType)
	article.MediaType = &mediaType
	article.MediaURL = &media.URL
	article.MediaMIMEType = &mimeType
	if media.Duration > 0 {
		article.MediaDuration = &media.Duration
	}
}

// sanitizeMIMEType returns the MIME type if it matches a tight, header-safe
// pattern; otherwise returns the empty string. Stops CRLF / extra-header
// injection from a feed-supplied enclosure type.
var mimeTypePattern = regexp.MustCompile(`^[a-zA-Z0-9!#$&^_-]+/[a-zA-Z0-9.+!#$&^_-]+$`)

func sanitizeMIMEType(s string) string {
	s = strings.TrimSpace(s)
	if !mimeTypePattern.MatchString(s) {
		return ""
	}
	return s
}

// extractImageURL tries to find an image URL from the feed item
func extractImageURL(item *gofeed.Item) string {
	// Check media content
	if item.Image != nil && item.Image.URL != "" {
		return item.Image.URL
	}

	// Check enclosures (common for images)
	for _, enc := range item.Enclosures {
		if strings.HasPrefix(enc.Type, "image/") {
			return enc.URL
		}
	}

	// Check extensions (media:content, media:thumbnail)
	if ext, ok := item.Extensions["media"]; ok {
		if content, ok := ext["content"]; ok && len(content) > 0 {
			if url, ok := content[0].Attrs["url"]; ok {
				return url
			}
		}
		if thumb, ok := ext["thumbnail"]; ok && len(thumb) > 0 {
			if url, ok := thumb[0].Attrs["url"]; ok {
				return url
			}
		}
	}

	return ""
}

// brToNewline converts block-level HTML tags to newlines BEFORE the entity
// decoder runs (so that `&lt;br&gt;` doesn't accidentally become a newline).
// Also converts `&nbsp;` to a regular space — html.UnescapeString would
// otherwise produce U+00A0 (non-breaking space) which renders inconsistently.
var brToNewline = strings.NewReplacer(
	"<br>", "\n",
	"<br/>", "\n",
	"<br />", "\n",
	"<p>", "\n",
	"</p>", "\n",
	"<BR>", "\n",
	"<BR/>", "\n",
	"<BR />", "\n",
	"&nbsp;", " ",
	"&NBSP;", " ",
)

// multiNewline collapses 3+ consecutive newlines down to 2 in a single
// regex pass — replaces the previous O(n²) loop.
var multiNewline = regexp.MustCompile(`\n{3,}`)

// asciiEqualFold reports whether s equals lowerNeedle, folding ASCII A-Z only.
// Callers pass an already-lowercase needle; len(s) must be len(lowerNeedle).
func asciiEqualFold(s, lowerNeedle string) bool {
	for j := 0; j < len(lowerNeedle); j++ {
		c := s[j]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerNeedle[j] {
			return false
		}
	}
	return true
}

// asciiIndexFold returns the byte offset of the first ASCII-case-insensitive
// occurrence of lowerNeedle in s, or -1.
//
// This exists instead of `strings.Index(strings.ToLower(s), needle)` because
// ToLower does NOT preserve byte length: every invalid UTF-8 byte becomes
// U+FFFD (1 byte -> 3) and 'Ⱥ'/'Ⱦ' (U+023A/U+023E) lowercase 2 bytes -> 3. An
// offset found in the lowercased copy therefore does not address the same
// character in s. removeTagWithContent used to mix the two spaces, which let a
// feed carrying malformed UTF-8 before a <script>/<style> tag either panic
// (slice bounds out of range) or desync the scan so the tag body leaked into
// article text — a C-SANITIZE bypass. Matching ASCII-only is also the correct
// rule for HTML tag names: 'K' (U+212A) must not match the 'k' in a tag.
func asciiIndexFold(s, lowerNeedle string) int {
	for i := 0; i+len(lowerNeedle) <= len(s); i++ {
		if asciiEqualFold(s[i:i+len(lowerNeedle)], lowerNeedle) {
			return i
		}
	}
	return -1
}

// removeTagWithContent strips a given HTML tag and its contents (case-insensitive).
// For example, removeTagWithContent(s, "script") removes <script>...</script> blocks.
// Every offset below is in s's own byte space — see asciiIndexFold for why that
// matters.
func removeTagWithContent(s, tagName string) string {
	tag := strings.ToLower(tagName)
	openTag := "<" + tag
	closeTag := "</" + tag + ">"

	var result strings.Builder
	result.Grow(len(s))
	i := 0
	for i < len(s) {
		idx := asciiIndexFold(s[i:], openTag)
		if idx == -1 {
			result.WriteString(s[i:])
			break
		}
		// Check that the open tag is followed by '>' or whitespace (not a partial match)
		afterTag := i + idx + len(openTag)
		if afterTag < len(s) && s[afterTag] != '>' && s[afterTag] != ' ' && s[afterTag] != '\t' && s[afterTag] != '\n' && s[afterTag] != '/' {
			result.WriteString(s[i : i+idx+len(openTag)])
			i = afterTag
			continue
		}
		result.WriteString(s[i : i+idx])
		// Find closing tag
		closeIdx := asciiIndexFold(s[i+idx:], closeTag)
		if closeIdx == -1 {
			// No closing tag found, skip to end
			break
		}
		i = i + idx + closeIdx + len(closeTag)
	}
	return result.String()
}

// cleanHTML removes HTML tags, decodes entities, and normalizes whitespace.
//
// Pipeline:
//  1. Drop <script>/<style> blocks with contents.
//  2. Convert <br>/<p> tags to newlines (before entity decode so encoded
//     `&lt;br&gt;` doesn't become a newline).
//  3. Decode entities (named, numeric, hex). Uses html.UnescapeString which
//     catches `&#x3c;`/`&#60;` that the previous Replacer missed.
//  4. Strip remaining tags via a simple state machine.
//  5. Collapse runs of newlines via a single regex pass.
func cleanHTML(s string) string {
	s = removeTagWithContent(s, "script")
	s = removeTagWithContent(s, "style")
	s = brToNewline.Replace(s)
	s = html.UnescapeString(s)
	s = stripTags(s)
	s = multiNewline.ReplaceAllString(strings.TrimSpace(s), "\n\n")
	return s
}

// stripTags removes any remaining HTML angle-bracket spans. Not a real HTML
// parser — entity decoding has already happened so `<` only appears as a tag
// start. Quoted attribute values containing `>` are still mishandled, but
// they only affect content layout, not security (entities are gone).
func stripTags(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
			continue
		}
		if r == '>' {
			inTag = false
			continue
		}
		if !inTag {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sanitizeText strips control characters + bidi-override codepoints (which
// can be used for visual spoofing in iOS feed views), then truncates to max
// runes. Pass max=0 to skip truncation.
func sanitizeText(s string, max int) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isControlOrBidi(r) {
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if max > 0 {
		out = truncRunes(out, max)
	}
	return out
}

// isControlOrBidi reports whether r is a C0/C1 control char (except tab and
// newline, which are kept) or one of Unicode's bidirectional overrides
// (which can flip rendering order to spoof URLs in iOS rendering).
func isControlOrBidi(r rune) bool {
	switch r {
	case '\t', '\n':
		return false
	case 0x061C, // ALM (Arabic Letter Mark) — same implicit-mark family as LRM/RLM
		0x200E, 0x200F, // LRM, RLM
		0x202A, 0x202B, 0x202C, 0x202D, 0x202E, // bidi embedding/override
		0x2066, 0x2067, 0x2068, 0x2069: // bidi isolate
		return true
	}
	if r < 0x20 || r == 0x7f {
		return true
	}
	if r >= 0x80 && r <= 0x9f {
		return true
	}
	return false
}

// truncRunes returns the first max runes of s.
func truncRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// truncateToFirstParagraph limits text to the first paragraph ending with a period.
// This prevents summaries from being too long while ensuring complete sentences.
func truncateToFirstParagraph(s string) string {
	if s == "" {
		return s
	}

	// First check for paragraph break (double newline)
	if idx := strings.Index(s, "\n\n"); idx > 0 {
		s = s[:idx]
	}

	// Find the first sentence-ending period (followed by space or end of string)
	// We look for ". " to avoid cutting at abbreviations like "Dr." in the middle
	minLength := 30 // Minimum chars before we consider truncating at a period
	for i := minLength; i < len(s); i++ {
		if s[i] == '.' {
			// Check if this looks like end of sentence
			if i == len(s)-1 {
				// Period at end of string
				return s
			}
			if i+1 < len(s) && (s[i+1] == ' ' || s[i+1] == '\n') {
				// Period followed by space or newline - likely end of sentence
				return s[:i+1]
			}
		}
	}

	return s
}

// MediaEnclosure holds extracted media information from RSS enclosures
type MediaEnclosure struct {
	URL      string
	MIMEType string
	Duration int // seconds
}

// extractMediaEnclosure extracts the first audio or video enclosure from an RSS item
func extractMediaEnclosure(item *gofeed.Item) *MediaEnclosure {
	for _, enc := range item.Enclosures {
		if strings.HasPrefix(enc.Type, "audio/") || strings.HasPrefix(enc.Type, "video/") {
			return &MediaEnclosure{
				URL:      enc.URL,
				MIMEType: enc.Type,
				Duration: extractDuration(item),
			}
		}
	}
	return nil
}

// extractDuration extracts duration in seconds from iTunes namespace
// Supports both seconds format (3600) and HH:MM:SS format (1:00:00)
func extractDuration(item *gofeed.Item) int {
	if item.ITunesExt != nil && item.ITunesExt.Duration != "" {
		return parseDuration(item.ITunesExt.Duration)
	}
	return 0
}

// parseDuration converts iTunes duration string to seconds. Accepts:
//   - "3600" (plain seconds)
//   - "60:00" (MM:SS)
//   - "1:00:00" (HH:MM:SS)
//
// Returns 0 on parse failure. Caps the result at maxMediaDurationSeconds to
// prevent overflow when a hostile feed claims a gigayear-long podcast.
func parseDuration(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	parts := strings.Split(s, ":")
	var total int64
	switch len(parts) {
	case 1:
		total = parseSafeInt(parts[0])
	case 2:
		minutes := parseSafeInt(parts[0])
		seconds := parseSafeInt(parts[1])
		if minutes > maxMediaDurationSeconds || seconds > maxMediaDurationSeconds {
			return maxMediaDurationSeconds
		}
		total = minutes*60 + seconds
	case 3:
		hours := parseSafeInt(parts[0])
		minutes := parseSafeInt(parts[1])
		seconds := parseSafeInt(parts[2])
		if hours > maxMediaDurationSeconds || minutes > maxMediaDurationSeconds || seconds > maxMediaDurationSeconds {
			return maxMediaDurationSeconds
		}
		total = hours*3600 + minutes*60 + seconds
	default:
		return 0
	}
	// Each part is bounded above by maxMediaDurationSeconds before the
	// multiply/add, so total cannot overflow int64 (max ≈ 86400*3600 ≈ 3.1e8)
	// and is always ≥ 0 — no wrap to a bogus, attacker-chosen positive value.
	if total > maxMediaDurationSeconds {
		return maxMediaDurationSeconds
	}
	return int(total)
}

// maxMediaDurationSeconds caps duration at 24 hours — anything longer is
// almost certainly garbage. Bounds the int32 storage in the DB cleanly.
const maxMediaDurationSeconds = 24 * 3600

// parseSafeInt parses digits from s into int64 with overflow protection.
// Non-digit runes are ignored (matching the previous behavior). Returns 0 on
// overflow or empty input.
func parseSafeInt(s string) int64 {
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			continue
		}
		d := int64(c - '0')
		if n > (1<<62-d)/10 {
			return 0 // bail on overflow rather than wrapping
		}
		n = n*10 + d
	}
	return n
}

// determineMediaType returns "podcast" or "video" based on MIME type
func determineMediaType(mimeType string) string {
	if strings.HasPrefix(mimeType, "audio/") {
		return "podcast"
	}
	if strings.HasPrefix(mimeType, "video/") {
		return "video"
	}
	return ""
}
