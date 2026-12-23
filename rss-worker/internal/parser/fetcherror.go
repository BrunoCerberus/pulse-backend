package parser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/pulsefeed/rss-worker/internal/httputil"
)

// FetchError is the error an extractor returns for a non-200 fetch. It carries
// the HTTP status so callers can tell transient failures (5xx, 408, 429) from
// permanent ones (404, 403, a redirect cap) and decide whether a retry is
// worth charging an article's backfill budget for.
type FetchError struct {
	URL    string
	Status int
}

func (e *FetchError) Error() string {
	return fmt.Sprintf("fetch %s: status %d", e.URL, e.Status)
}

// IsTransient reports whether a fetch error is worth retrying later.
//
// Only known-transient failures are retryable: context cancellation/deadline,
// net timeouts, connection resets, and 5xx/408/429 statuses. Everything else -
// deterministic policy and parse failures (SSRF blocked by policy, readability
// limits), TLS/DNS failures, malformed URLs, and unknown errors - is treated as
// permanent and retires via the backfill attempt counter. Defaulting unknown
// errors to permanent is deliberate: charging an attempt is recoverable, while
// retrying a permanently refused URL five times just wastes the budget.
//
// Accepted trade-off: a publisher that always stalls or always answers 5xx/429
// is retried without an attempt charge, so those rows never advance the
// cooldown and keep reappearing in the candidate set until the prune window
// ages them out. The candidate query is limit-bounded, which caps how much
// such a publisher can crowd out others, and the prune window bounds the
// lifetime. Charging per-request timeouts instead would retire them faster
// but would also burn the budget on one-off network blips during a healthy
// run.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	// SSRF policy refusals are deterministic: retrying cannot change the
	// verdict, so check this first.
	if errors.Is(err, httputil.ErrBlockedByPolicy) {
		return false
	}
	// Cancellation/deadline is a shutdown, not a server failure.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var fe *FetchError
	if errors.As(err, &fe) {
		return fe.Status >= 500 || fe.Status == http.StatusRequestTimeout || fe.Status == http.StatusTooManyRequests
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// Connection resets are transient (server-side hiccup). syscall.ECONNRESET
	// is Unix-only, so match portably via the message.
	if strings.Contains(err.Error(), "connection reset") {
		return true
	}
	return false
}
