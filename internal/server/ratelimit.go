package server

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/ratelimit"
)

func startsTurn(body []byte) bool {
	peek, err := peekEnvelope(body)
	if err != nil {
		return false
	}
	return peek.Method == methodSendMessage || peek.Method == methodSendStreamingMessage
}

func admitTurn(w http.ResponseWriter, r *http.Request, limiter *ratelimit.Limiter, principal auth.Principal, route string) bool {
	wait, ok := limiter.Allow(r.Context(), principal.Subject, route)
	if ok {
		return true
	}
	writeTooManyRequests(w, wait)
	return false
}

func writeTooManyRequests(w http.ResponseWriter, wait time.Duration) {
	seconds := ratelimit.RetryAfterSeconds(wait)
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeJSON(w, http.StatusTooManyRequests, map[string]string{
		"error": fmt.Sprintf("Too many chat requests, try again in %d seconds", seconds),
	})
}
