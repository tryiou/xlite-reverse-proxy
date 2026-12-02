// relay.go
// The unified relay path. One retry loop serves every coin; the server's
// backend mode decides how an individual attempt is translated.

package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/valyala/fastjson"
)

// relayPicker returns a candidate server id for the coin, honouring any
// exclusions produced by the 429 retry state machine.
type relayPicker func(exclude ...int) (int, error)

// relayAttempt performs one backend call for a candidate server. It must be
// safe to call repeatedly for different servers within the same request.
type relayAttempt func(server *Server, req *http.Request, requestData *RequestData) (*fastjson.Value, error)

type relayOptions struct {
	Coin        string
	RequestData *RequestData
	MaxRetries  int
	Picker      relayPicker
	Attempt     relayAttempt
	Count       func() int
}

// relayWithRetry selects a random valid server, sends the request and handles
// the response. It owns the 429 backoff and failover state shared by the
// legacy and adapter relay paths. The response is written exactly once on
// success; the caller writes the error response when an error is returned.
func relayWithRetry(rw http.ResponseWriter, req *http.Request, servers *Servers, opts relayOptions) (*Server, error) {
	maxRetries := opts.MaxRetries
	if maxRetries <= 0 {
		return nil, fmt.Errorf("invalid retry configuration: maxRetries must be positive, got %d", maxRetries)
	}

	tag := relayTag(opts.RequestData.Ip, opts.Coin, opts.RequestData.Method)
	var lastError error
	var actualAttempts int
	var permanentStop bool

	// 429 backoff state: after a rate-limit response we retry the SAME server
	// with exponential backoff. When its per-server budget is exhausted the
	// next pick excludes it so a different server is tried.
	var rateLimitRetries int
	var rateLimitServerID int
	var reuseServerID int
	var excludeServerID int

	for i := 0; i < maxRetries; i++ {
		actualAttempts = i + 1

		var candidateID int
		var err error
		if reuseServerID > 0 {
			candidateID = reuseServerID
			reuseServerID = 0
			excludeServerID = 0
		} else if excludeServerID > 0 {
			candidateID, err = opts.Picker(excludeServerID)
			excludeServerID = 0
		} else {
			candidateID, err = opts.Picker()
		}
		if err != nil {
			lastError = err
			if errors.Is(err, ErrCoinNotFound) || errors.Is(err, ErrServerIDsArrayNotFound) || errors.Is(err, ErrNoServerForCoin) {
				logCoinNoServer(opts.Coin, tag, err)
				permanentStop = true
				break
			}
			logRelayError(tag, "getRandomValidServer", -1, fmt.Errorf("attempt %d/%d: %w", i+1, maxRetries, err))
			continue
		}

		locks.servers.RLock()
		server, exists := servers.GetServerByID(candidateID)
		locks.servers.RUnlock()

		if !exists {
			logRelayError(tag, "GetServerByID", candidateID, fmt.Errorf("attempt %d/%d: %w", i+1, maxRetries, fmt.Errorf(ErrorMessageServerIDNotFound, candidateID)))
			lastError = errors.New(ErrorMessageServerNotFound)
			continue
		}

		resp, err := opts.Attempt(&server, req, opts.RequestData)
		if err != nil {
			if strings.Contains(err.Error(), "context canceled") {
				bumpCanceledCount()
				return nil, err
			}

			lastError = err

			var rateLimitErr *RateLimitError
			if errors.As(err, &rateLimitErr) {
				// Server with no fallback gets a longer, more patient backoff.
				singleServer := opts.Count() <= 1
				baseDelay, maxDelay, retryBudget := Relay429BaseDelay, Relay429MaxDelay, Relay429MaxRetries
				if singleServer {
					baseDelay = Relay429SingleServerBaseDelay
					maxDelay = Relay429SingleServerMaxDelay
					retryBudget = Relay429SingleServerMaxRetries
				}

				if server.id == rateLimitServerID {
					rateLimitRetries++
				} else {
					rateLimitServerID = server.id
					rateLimitRetries = 1
				}

				if rateLimitRetries <= retryBudget {
					delay := computeRelay429Backoff(rateLimitRetries, rateLimitErr.RetryAfter, baseDelay, maxDelay)
					logPrefixed(LogPrefixRevProxy, " %s%s 429 rate limited, backoff %v (attempt %d/%d on server[%d])",
						tag, serverTag(server.id), delay, rateLimitRetries, retryBudget, server.id)
					time.Sleep(delay)
					reuseServerID = server.id
					continue
				}

				logPrefixed(LogPrefixRevProxy, " %s%s 429 retries exhausted on server[%d], trying another server",
					tag, serverTag(server.id), server.id)
				excludeServerID = server.id
				rateLimitRetries = 0
				rateLimitServerID = 0
				continue
			}

			var httpErr *HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode >= 400 && httpErr.StatusCode < 500 {
				logRelayError(tag, "relay attempt", server.id, fmt.Errorf("attempt %d/%d (4xx, stopping retries): %w", i+1, maxRetries, err))
				return nil, err
			}

			logRelayError(tag, "relay attempt", server.id, fmt.Errorf("attempt %d/%d: %w", i+1, maxRetries, err))
			continue
		}

		if err := WriteJSONResponse(rw, resp); err != nil {
			return nil, fmt.Errorf("failed to write response: %v", err)
		}
		return &server, nil
	}

	if permanentStop {
		return nil, fmt.Errorf("failed after %d/%d attempt(s) for coin %s: %w", actualAttempts, maxRetries, opts.Coin, lastError)
	}
	if lastError != nil {
		logPrefixed(LogPrefixRevProxy, " %s%s ALL RETRIES EXHAUSTED %d/%d, lastErr: %v", tag, serverTag(-1), actualAttempts, maxRetries, lastError)
		return nil, fmt.Errorf("failed after %d/%d attempt(s) for coin %s: %w", actualAttempts, maxRetries, opts.Coin, lastError)
	}
	logPrefixed(LogPrefixRevProxy, " %s%s ALL RETRIES EXHAUSTED %d/%d (no last error captured)", tag, serverTag(-1), actualAttempts, maxRetries)
	return nil, fmt.Errorf("failed after %d/%d attempt(s) for coin %s", actualAttempts, maxRetries, opts.Coin)
}

// retryWithRandomValidServer keeps the legacy entry point used by tests and
// any callers outside the handler.
func retryWithRandomValidServer(rw http.ResponseWriter, req *http.Request, servers *Servers, coin string, requestData *RequestData, maxRetries int) (*Server, error) {
	return relayWithRetry(rw, req, servers, relayOptions{
		Coin:        coin,
		RequestData: requestData,
		MaxRetries:  maxRetries,
		Picker: func(exclude ...int) (int, error) {
			return servers.GetRandomValidServerID(coin, exclude...)
		},
		Attempt: legacyRelayAttempt,
		Count:   func() int { return servers.GetServerCountForCoin(coin) },
	})
}

// legacyRelayAttempt relays one request to a legacy service node.
func legacyRelayAttempt(server *Server, req *http.Request, requestData *RequestData) (*fastjson.Value, error) {
	if err := updateRequestHeaders(req, server, *requestData); err != nil {
		return nil, fmt.Errorf("updateRequestHeaders: %w", err)
	}
	return handleOriginServerResponse(req, server)
}

// relayAttemptForServer dispatches one attempt according to the backend mode.
// This is the only place where legacy and adapter paths diverge.
func relayAttemptForServer(server *Server, req *http.Request, requestData *RequestData) (*fastjson.Value, error) {
	if server.adapter {
		return serveAdapterRequest(server, requestData)
	}
	return legacyRelayAttempt(server, req, requestData)
}
