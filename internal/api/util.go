package api

import (
	"context"
	"net/http"
	"time"
)

// contextWithTimeout bounds an outbound call made while serving a request.
func contextWithTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}
