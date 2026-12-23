package parser

import (
	"errors"
	"fmt"
	"net/http"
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

// IsTransient reports whether a fetch error is worth retrying later:
// transport-level failures and 5xx/408/429 statuses are transient. Every other
// status (404, 403, a redirect cap we stopped at) is permanent for backfill
// purposes and should retire via the attempt counter.
func IsTransient(err error) bool {
	var fe *FetchError
	if errors.As(err, &fe) {
		return fe.Status >= 500 || fe.Status == http.StatusRequestTimeout || fe.Status == http.StatusTooManyRequests
	}
	return true
}
