package parser

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/pulsefeed/rss-worker/internal/logger"
)

// OGImageExtractor fetches og:image meta tags from article pages
type OGImageExtractor struct {
	client *http.Client
}

// NewOGImageExtractor creates a new extractor with its own rate-limited
// transport. Parser.New shares one transport across its clients; use this
// constructor only when an extractor is built standalone.
func NewOGImageExtractor(rl RateLimit) *OGImageExtractor {
	return &OGImageExtractor{client: newClient(10*time.Second, 3, newRateLimitTransport(rl))}
}

// ogImagePatterns are regex patterns to extract og:image from HTML
// Ordered by priority - try og:image first, then twitter:image as fallback
var ogImagePatterns = []*regexp.Regexp{
	// Standard og:image (various attribute orders)
	regexp.MustCompile(`(?i)<meta[^>]+property\s*=\s*["']og:image["'][^>]+content\s*=\s*["']([^"']+)["']`),
	regexp.MustCompile(`(?i)<meta[^>]+content\s*=\s*["']([^"']+)["'][^>]+property\s*=\s*["']og:image["']`),
	// og:image:url variant (some sites use this)
	regexp.MustCompile(`(?i)<meta[^>]+property\s*=\s*["']og:image:url["'][^>]+content\s*=\s*["']([^"']+)["']`),
	regexp.MustCompile(`(?i)<meta[^>]+content\s*=\s*["']([^"']+)["'][^>]+property\s*=\s*["']og:image:url["']`),
	// Twitter image as fallback
	regexp.MustCompile(`(?i)<meta[^>]+name\s*=\s*["']twitter:image["'][^>]+content\s*=\s*["']([^"']+)["']`),
	regexp.MustCompile(`(?i)<meta[^>]+content\s*=\s*["']([^"']+)["'][^>]+name\s*=\s*["']twitter:image["']`),
	// Twitter image:src variant
	regexp.MustCompile(`(?i)<meta[^>]+name\s*=\s*["']twitter:image:src["'][^>]+content\s*=\s*["']([^"']+)["']`),
	regexp.MustCompile(`(?i)<meta[^>]+content\s*=\s*["']([^"']+)["'][^>]+name\s*=\s*["']twitter:image:src["']`),
}

// ExtractOGImage fetches the article page and extracts the og:image URL.
//
// The fetch goes through SafeTransport so SSRF protection is enforced at the
// dial layer (cloud-metadata, RFC 1918, link-local, loopback are all
// rejected). The extracted URL is also re-validated lexically - IP literals
// in private ranges are rejected (so a third-party publisher's compromised
// page can't push iOS clients into probing internal addresses).
//
// A non-200 response returns a *FetchError carrying the status; use
// IsTransient to tell retryable failures (5xx) from permanent ones (404).
func (e *OGImageExtractor) ExtractOGImage(ctx context.Context, articleURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", articleURL, nil)
	if err != nil {
		return "", err
	}

	// Set a reasonable User-Agent to avoid being blocked
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; PulseFeed/1.0; +https://pulsefeed.app)")
	req.Header.Set("Accept", "text/html")

	resp, err := e.client.Do(req)
	if err != nil {
		logger.Debugf("[OG-HTTP] Request failed for %s: %v", articleURL, err)
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body) // drain body to enable connection reuse
		logger.Debugf("[OG-HTTP] Non-200 status %d for %s", resp.StatusCode, articleURL)
		return "", &FetchError{URL: articleURL, Status: resp.StatusCode}
	}

	// Read only the first 100KB to find meta tags (they're in <head>)
	limitedReader := io.LimitReader(resp.Body, 100*1024)
	body, err := io.ReadAll(limitedReader)
	if err != nil {
		return "", err
	}

	// Try each pattern to find og:image (use byte matching to avoid copying)
	for _, pattern := range ogImagePatterns {
		matches := pattern.FindSubmatch(body)
		if len(matches) > 1 {
			imageURL := strings.TrimSpace(string(matches[1]))
			if isAcceptableOGImage(imageURL) {
				return imageURL, nil
			}
		}
	}

	return "", nil // No og:image found
}

// isAcceptableOGImage validates an extracted og:image URL before it lands in
// the DB and propagates to iOS clients. It applies the SAME guard as every
// other publisher-supplied URL sink (article link, thumbnail, media) — see
// isSafeMediaURL: http(s) only, non-empty host, no userinfo, no control /
// bidi-override runes, the maxURLLen cap, and rejection of forbidden or
// obfuscated IP-literal hosts. Hostname resolution is still deferred to the
// actual fetch (by iOS / image proxies), which we can't control from here.
func isAcceptableOGImage(raw string) bool {
	return isSafeMediaURL(raw)
}
