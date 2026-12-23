package parser

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	readability "github.com/go-shiori/go-readability"
	"github.com/pulsefeed/rss-worker/internal/logger"
)

// maxReadabilityElems caps the number of element tags go-readability will score
// (it counts elements via GetElementsByTagName(doc, "*"), excluding text/comment
// nodes). The 5 MB body LimitReader bounds memory, but readability's scoring
// passes are super-linear in element count, so a deeply-nested ~hundreds-of-KB
// page could pin a content worker for ~100s (no OOM, but it burns the backfill
// budget and Actions minutes). 100K elements is far above any real article yet
// bounds the pathological case; readability returns an error past this, handled
// below.
const maxReadabilityElems = 100_000

// ContentExtractor fetches and extracts article content from web pages
type ContentExtractor struct {
	client *http.Client
}

// NewContentExtractor creates a new extractor with its own rate-limited
// transport. Parser.New shares one transport across its clients; use this
// constructor only when an extractor is built standalone.
func NewContentExtractor(rl RateLimit) *ContentExtractor {
	return &ContentExtractor{client: newClient(15*time.Second, 3, newRateLimitTransport(rl))}
}

// ExtractedContent holds the extracted article data from go-readability.
type ExtractedContent struct {
	Content     string // HTML content with article markup preserved
	TextContent string // Plain text version with HTML tags stripped
	Excerpt     string // Short summary extracted from meta description or first paragraph
}

// ExtractContent fetches the article page and extracts the main content.
// A non-200 response returns a *FetchError carrying the status; use
// IsTransient to tell retryable failures (5xx) from permanent ones (404).
func (e *ContentExtractor) ExtractContent(ctx context.Context, articleURL string) (*ExtractedContent, error) {
	// NewRequestWithContext parses the URL internally; reuse req.URL for
	// readability below so we don't parse the same string twice.
	req, err := http.NewRequestWithContext(ctx, "GET", articleURL, nil)
	if err != nil {
		return nil, err
	}
	parsedURL := req.URL

	// Set headers to avoid being blocked
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; PulseFeed/1.0; +https://pulsefeed.app)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := e.client.Do(req)
	if err != nil {
		logger.Debugf("[CONTENT-HTTP] Request failed for %s: %v", articleURL, err)
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body) // drain body to enable connection reuse
		logger.Debugf("[CONTENT-HTTP] Non-200 status %d for %s", resp.StatusCode, articleURL)
		return nil, &FetchError{URL: articleURL, Status: resp.StatusCode}
	}

	// Limit response body to 5MB to prevent OOM from oversized pages
	limitedBody := io.LimitReader(resp.Body, 5*1024*1024)

	// Use go-readability to extract the article content, bounding the node
	// count so a pathological DOM can't pin the worker (see maxReadabilityElems).
	rp := readability.NewParser()
	rp.MaxElemsToParse = maxReadabilityElems
	article, err := rp.Parse(limitedBody, parsedURL)
	if err != nil {
		_, _ = io.Copy(io.Discard, limitedBody) // drain remaining body to enable connection reuse
		logger.Debugf("[CONTENT] Readability failed for %s: %v", articleURL, err)
		return nil, err
	}

	// Clean up the content
	content := strings.TrimSpace(article.Content)
	textContent := strings.TrimSpace(article.TextContent)
	excerpt := strings.TrimSpace(article.Excerpt)

	// Skip if content is too short (likely extraction failed)
	if len(textContent) < 100 {
		logger.Debugf("[CONTENT] Content too short for %s (len=%d)", articleURL, len(textContent))
		return nil, nil
	}

	return &ExtractedContent{
		Content:     content,
		TextContent: textContent,
		Excerpt:     excerpt,
	}, nil
}

// ExtractTextContent is a convenience method that returns just the plain text content
func (e *ContentExtractor) ExtractTextContent(ctx context.Context, articleURL string) (string, error) {
	extracted, err := e.ExtractContent(ctx, articleURL)
	if err != nil {
		return "", err
	}
	if extracted == nil {
		return "", nil
	}
	return extracted.TextContent, nil
}
