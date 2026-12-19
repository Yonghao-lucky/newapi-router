package common

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// NonStreamTimeout is an opt-in limit in seconds across all relay attempts.
var NonStreamTimeout int
var ErrNonStreamTimeout = errors.New("non-streaming relay timed out")

type nonStreamDeadlineKey struct{}

// WithNonStreamDeadline is called once after the client protocol is parsed.
// Reuse its deadline on retries, even when an adapter changes the upstream mode.
func WithNonStreamDeadline(req *http.Request, stream bool) (*http.Request, context.CancelFunc) {
	if NonStreamTimeout <= 0 || stream {
		return req, nil
	}
	ctx, cancel := context.WithTimeoutCause(req.Context(), time.Duration(min(NonStreamTimeout, 86400))*time.Second, ErrNonStreamTimeout)
	return req.WithContext(context.WithValue(ctx, nonStreamDeadlineKey{}, true)), cancel
}

func HasNonStreamDeadline(req *http.Request) bool {
	return req != nil && req.Context().Value(nonStreamDeadlineKey{}) == true
}
