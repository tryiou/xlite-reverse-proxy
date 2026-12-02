// reverse_proxy.go
// Reverse proxy for handling 'cc-daemon' requests, extracting 'coin' and 'method' parameters,
// transforming requests for EXR syntax, and relaying them to a valid server in the list.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/valyala/fastjson"
)

// relayTag builds a consistent context tag stamped on every retry-sequence line.
// All slots are rendered at fixed widths (empty coin becomes "-") so every tag is
// exactly the same length and the closing bracket aligns across lines.
// serverID < 0 means the target server is not yet known for this attempt.
func relayTag(ip, coin, method string) string {
	if coin == "" {
		coin = "-"
	}
	return fmt.Sprintf("[IP: %-15.15s coin: %-10s method: %-18s]", ip, coin, method)
}

// sourceField returns a fixed-width 10-char source descriptor (leading space
// included) so every message body starts at the same column.
func sourceField(source string) string {
	return fmt.Sprintf(" %-9s", source)
}

// serverTag returns the fixed-width source field for the target server (blank
// when the target server is not known).
func serverTag(serverID int) string {
	if serverID < 0 {
		return sourceField("")
	}
	return sourceField(fmt.Sprintf("server[%d]", serverID))
}

// logRelayError logs a relay/retry failure carrying full client+server context.
func logRelayError(tag, operation string, serverID int, err error) {
	logPrefixed(LogPrefixRevProxy, " %s%s %s failed: %v", tag, serverTag(serverID), operation, err)
}

// writeGenericErrorResponse writes a generic error response to the client while logging detailed error internally
func writeGenericErrorResponse(w http.ResponseWriter, status int, genericMsg string, operation string, err error) {
	logPrefixed(LogPrefixError, " %s: %v", operation, err)
	w.WriteHeader(status)
	response := fastjson.MustParse(fmt.Sprintf(`{"error": "%s"}`, genericMsg))
	_ = WriteJSONResponse(w, response)
}

// writeServerErrorResponse writes a server error response with generic message to client
func writeServerErrorResponse(w http.ResponseWriter, operation string, err error) {
	writeGenericErrorResponse(w, HTTPStatusServiceUnavailable, ErrorMessageServiceUnavailable, operation, err)
}

// writeServerErrorResponseQuiet writes the generic 503 body WITHOUT logging.
// The retry loop already emitted the detailed, contextualized failure/summary line.
func writeServerErrorResponseQuiet(w http.ResponseWriter, operation string, err error) {
	w.WriteHeader(HTTPStatusServiceUnavailable)
	response := fastjson.MustParse(fmt.Sprintf(`{"error": "%s"}`, ErrorMessageServiceUnavailable))
	_ = WriteJSONResponse(w, response)
}

// writeBadRequestResponse writes a bad request error response
func writeBadRequestResponse(w http.ResponseWriter, operation string, err error) {
	logPrefixed(LogPrefixError, " %s: %v", operation, err)
	w.WriteHeader(HTTPStatusBadRequest)
	response := fastjson.MustParse(fmt.Sprintf(`{"error": "%s"}`, ErrorMessageBadRequest))
	_ = WriteJSONResponse(w, response)
}

// writeNotFoundResponse writes a not found error response
func writeNotFoundResponse(w http.ResponseWriter) {
	logPrefixed(LogPrefixError, " "+ErrorMessageNotFound)
	w.WriteHeader(HTTPStatusNotFound)
	response := fastjson.MustParse(fmt.Sprintf(`{"error": "%s"}`, ErrorMessageNotFound))
	_ = WriteJSONResponse(w, response)
}

func logCachedRequest(tag string, start time.Time) {
	elapsed := time.Since(start)
	logPrefixed(LogPrefixRevProxy, " %s%s relayed OK, "+LogExecTimerFormat, tag, sourceField("cache"), formatDuration(elapsed))
}

func writeResponseChecked(w http.ResponseWriter, resp *fastjson.Value) error {
	if err := WriteJSONResponse(w, resp); err != nil {
		logPrefixed(LogPrefixError, " writing response: %v", err)
		return err
	}
	return nil
}

// reverseProxy starts a reverse proxy server on the specified port.
func reverseProxyHandler(servers *Servers) http.HandlerFunc {
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		// Check if the request path is in the acceptedPaths list first
		if !isPathAccepted(req.URL.Path) {
			writeNotFoundResponse(rw)
			return
		}

		requestData, err := extractRequestData(req)
		if err != nil {
			writeBadRequestResponse(rw, "extractRequestData", err)
			return
		}

		startTimer := time.Now()

		switch {
		case req.URL.Path == "/servers" || requestData.Method == "servers":
			if servers.GlobalCoinServerIDs == nil {
				writeServerErrorResponse(rw, "servers endpoint", fmt.Errorf("global coin server IDs not available"))
				return
			}
			response := servers.GlobalCoinServerIDs
			if err := writeResponseChecked(rw, response); err != nil {
				return
			}
			logCachedRequest(relayTag(requestData.Ip, "", requestData.Method), startTimer)
			return

		case req.URL.Path == "/heights" || req.URL.Path == "/height" || requestData.Method == "heights" || requestData.Method == "height":
			if servers.GlobalHeights == nil {
				writeServerErrorResponse(rw, "heights endpoint", fmt.Errorf("global heights not available"))
				return
			}
			response := servers.GlobalHeights
			if err := writeResponseChecked(rw, response); err != nil {
				return
			}
			logCachedRequest(relayTag(requestData.Ip, "", requestData.Method), startTimer)
			return

		case req.URL.Path == "/fees" || requestData.Method == "fees":
			if servers.GlobalFees == nil {
				writeServerErrorResponse(rw, "fees endpoint", fmt.Errorf("global fees not available"))
				return
			}
			response := servers.GlobalFees
			if err := writeResponseChecked(rw, response); err != nil {
				return
			}
			logCachedRequest(relayTag(requestData.Ip, "", requestData.Method), startTimer)
			return

		case req.URL.Path == "/ping" || requestData.Method == "ping":
			response := fastjson.MustParse(JSONResponsePingSuccess)
			if err := writeResponseChecked(rw, response); err != nil {
				return
			}
			elapsedTimer := time.Since(startTimer)
			logPrefixed(LogPrefixRevProxy, " %s%s relayed OK, "+LogExecTimerFormat,
				relayTag(requestData.Ip, "", requestData.Method), serverTag(-1), formatDuration(elapsedTimer))
			return

		default:
			if !isMethodAccepted(requestData.Method) {
				writeNotFoundResponse(rw)
				return
			}

			coin, err := extractCoin(requestData)
			if err != nil {
				writeBadRequestResponse(rw, "extractCoin", err)
				return
			}
			requestData.Coin = coin

			server, err := relayWithRetry(rw, req, servers, relayOptions{
				Coin:        coin,
				RequestData: &requestData,
				MaxRetries:  RetryAttemptsDefault,
				Picker: func(exclude ...int) (int, error) {
					return servers.GetRandomValidServerID(coin, exclude...)
				},
				Attempt: relayAttemptForServer,
				Count:   func() int { return servers.GetServerCountForCoin(coin) },
			})
			if err != nil {
				writeServerErrorResponseQuiet(rw, "relayWithRetry", err)
				return
			}

			logRequest(*server, &requestData, req.URL, startTimer)
		}
	})

}

func reverseProxy(port int, servers *Servers) {
	logPrefixed(LogPrefixRevProxy, " ReverseProxy started, Listening on %d", port)

	srv := &http.Server{
		Addr:     ":" + strconv.Itoa(port),
		Handler:  limit(reverseProxyHandler(servers)),
		ErrorLog: log.New(logger.Writer(), "", log.LstdFlags),
	}

	err := srv.ListenAndServe()
	if err != nil {
		logPrefixed(LogPrefixError, " reverseProxy: %v", err)
		os.Exit(1)
	}
}

// parseRetryAfterHeader parses a Retry-After header value.
// Supports both integer seconds (e.g. "120") and HTTP-date formats.
// Returns a fallback delay if parsing fails.  No cap is applied here;
// capping is the caller's responsibility (see computeRelay429Backoff).
func parseRetryAfterHeader(header string) time.Duration {
	if header == "" {
		return Relay429BaseDelay
	}
	// Try integer seconds first
	if seconds, err := strconv.Atoi(header); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	// Try HTTP-date format
	if t, err := time.Parse(time.RFC1123, header); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return Relay429BaseDelay
}

// computeRelay429Backoff calculates the exponential backoff delay for a 429 retry.
// It uses the maximum of the backend's Retry-After hint and the computed
// exponential delay, capped at maxDelay.  ±20% jitter is applied within the cap
// to prevent thundering-herd collisions across concurrent clients.
func computeRelay429Backoff(attempt int, retryAfter time.Duration, baseDelay, maxDelay time.Duration) time.Duration {
	// Exponential component: base * 2^(attempt-1)
	expDelay := baseDelay * time.Duration(1<<(attempt-1))

	// Use the larger of the backend's hint and our exponential backoff
	delay := expDelay
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay > maxDelay {
		delay = maxDelay
	}

	// Apply ±20% jitter, clamped so the result never exceeds the cap
	jitter := float64(delay) * 0.2
	jitterOffset := time.Duration((rand.Float64()*2 - 1) * jitter)
	delay += jitterOffset
	if delay > maxDelay {
		delay = maxDelay
	}
	if delay < 0 {
		delay = 0
	}

	return delay
}

// updateRequestHeaders updates the request headers for the origin server.
func updateRequestHeaders(req *http.Request, server *Server, requestData RequestData) error {
	originServerURL, err := url.Parse(server.url)
	if err != nil {
		return fmt.Errorf("failed to parse origin server URL: %w", err)
	}

	if server.exr {
		req, err = transformRequestToEXRSyntax(req, server.url, requestData)
		if err != nil {
			return fmt.Errorf("failed to transform request to EXR syntax: %w", err)
		}
	}

	req.Host = originServerURL.Host
	req.URL.Host = originServerURL.Host
	req.URL.Scheme = originServerURL.Scheme
	req.RequestURI = ""
	req.Header.Set(HeaderAcceptEncoding, ContentEncodingGzip)

	// A non-exr legacy backend expects the original JSON-RPC body. The
	// inbound body was consumed by extractRequestData, so replay the saved
	// bytes on every attempt instead of reading an exhausted reader.
	if !server.exr && len(requestData.RawBody) > 0 {
		req.Body = io.NopCloser(bytes.NewReader(requestData.RawBody))
	}

	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return fmt.Errorf("failed to read request body: %w", err)
		}
		req.Body = io.NopCloser(bytes.NewBuffer(body))
		req.ContentLength = int64(len(body))
	}

	return nil
}

// handleOriginServerResponse sends the request to the origin server, parses the response,
// and returns it. The caller is responsible for writing the response to the client.
func handleOriginServerResponse(req *http.Request, server *Server) (*fastjson.Value, error) {
	originServerResponse, err := sendRequestToOriginServer(req, server.id)
	if err != nil {
		return nil, fmt.Errorf("failed to send request to origin server: %w", err)
	}

	responseBody, err := decompressResponseBody(originServerResponse)
	if err != nil {
		return nil, fmt.Errorf("failed to decompress response body: %v", err)
	}

	orgResponse, err := parseAndNormalizeResponse(responseBody, server)
	if err != nil {
		return nil, fmt.Errorf("failed to parse and normalize response: %v", err)
	}

	return orgResponse, nil
}

// extractCoin extracts the coin parameter from the request.
func extractCoin(requestData RequestData) (string, error) {
	if len(requestData.Params) == 0 {
		return "", errors.New(ErrorMessageMissingCoinParam)
	}
	coin, ok := requestData.Params[0].(string)
	if !ok {
		return "", errors.New(ErrorMessageInvalidCoinType)
	}
	return coin, nil
}

// decompressResponseBody decompresses the response body based on the content encoding.
func decompressResponseBody(response *http.Response) ([]byte, error) {
	contentEncoding := response.Header.Get(HeaderContentEncoding)
	switch contentEncoding {
	case ContentEncodingGzip:
		return decompressGzip(response.Body)
	case ContentEncodingDeflate:
		return decompressDeflate(response.Body)
	case "":
		return io.ReadAll(response.Body)
	default:
		return nil, fmt.Errorf("unsupported compression algorithm: %s", contentEncoding)
	}
}

// extractRequestData extracts the method, parameters, and client IP from the request.
func extractRequestData(req *http.Request) (RequestData, error) {
	// Validate HTTP request first
	validator := &Validator{}
	validator.ValidateHTTPRequest(req)

	if validator.HasErrors() {
		return RequestData{}, validator.Validate()
	}

	buf, err := io.ReadAll(req.Body)
	if err != nil {
		return RequestData{}, fmt.Errorf("failed to read request body: %w", err)
	}

	var requestData RequestData

	switch req.Method {
	case http.MethodGet:
		// For GET requests, extract method from path
		requestData.Method = strings.TrimPrefix(req.URL.Path, "/")
		requestData.Params = []interface{}{}
		requestData.Path = req.URL.Path

		// Extract and validate IP for GET requests
		ip, err := extractAndValidateIP(req)
		if err != nil {
			return RequestData{}, err
		}
		requestData.Ip = ip

	case http.MethodPost:
		if err := json.Unmarshal(buf, &requestData); err != nil {
			return RequestData{}, fmt.Errorf("failed to parse request JSON: %w", err)
		}
		requestData.RawBody = buf
		requestData.Path = req.URL.Path

		// Extract and validate IP for POST requests
		ip, err := extractAndValidateIP(req)
		if err != nil {
			return RequestData{}, err
		}
		requestData.Ip = ip

		// Validate request data for POST requests
		validator = &Validator{}
		validator.ValidateRequestData(requestData)

		if validator.HasErrors() {
			return RequestData{}, validator.Validate()
		}
	}

	return requestData, nil
}

// extractAndValidateIP extracts and validates the client IP from the request.
func extractAndValidateIP(req *http.Request) (string, error) {
	var ip string
	reqClientIP := req.Header.Get(HeaderXForwardedFor)

	if reqClientIP != "" {
		ips := strings.Split(reqClientIP, ",")
		ip = strings.TrimSpace(ips[0])
	} else {
		var err error
		ip, _, err = net.SplitHostPort(req.RemoteAddr)
		if err != nil {
			return "", fmt.Errorf("failed to extract client IP: %w", err)
		}
	}

	// Validate the extracted IP
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("invalid client IP address: %s", ip)
	}

	return ip, nil
}

// transformRequestToEXRSyntax transforms the request to EXR syntax.
func transformRequestToEXRSyntax(req *http.Request, serverURL string, requestData RequestData) (*http.Request, error) {
	exrURL := serverURL + "/xrs/" + requestData.Method
	parsedURL, err := url.Parse(exrURL)
	if err != nil {
		return nil, err
	}
	req.URL = parsedURL

	exrRequestBody, err := json.Marshal(requestData.Params)
	if err != nil {
		return nil, err
	}

	req.Body = io.NopCloser(bytes.NewBuffer(exrRequestBody))
	return req, nil
}

// checkBackendResponse classifies a non-200 backend response for both the
// legacy and adapter relay paths. It closes the body so callers can return
// immediately without leaking the connection.
func checkBackendResponse(resp *http.Response, serverID int, operation string) error {
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
		_ = resp.Body.Close()
		return NewRateLimitError(serverID, retryAfter, fmt.Errorf("%s: 429 Too Many Requests", operation))
	}
	_ = resp.Body.Close()
	return NewHTTPError(resp.StatusCode, operation, fmt.Errorf("unexpected status: %s", resp.Status))
}

// sendRequestToOriginServer sends the request to the origin server.
// serverID is passed through so that 429 responses can be wrapped in a
// RateLimitError carrying the Retry-After duration.
func sendRequestToOriginServer(req *http.Request, serverID int) (*http.Response, error) {
	client := globalConfig.GetClient()
	if client == nil {
		return nil, fmt.Errorf("HTTP client not initialized")
	}

	resp, err := client.Do(req)
	if err != nil {
		// Provide more specific error messages based on the error type
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			return nil, fmt.Errorf("request timeout: %w", err)
		}

		// Handle connection errors
		if strings.Contains(err.Error(), "connection refused") {
			return nil, fmt.Errorf("server connection refused: %w", err)
		}
		if strings.Contains(err.Error(), "no such host") {
			return nil, fmt.Errorf("DNS resolution failed for host: %w", err)
		}
		if strings.Contains(err.Error(), "too many open files") {
			return nil, fmt.Errorf("system resource limit reached: %w", err)
		}

		return nil, fmt.Errorf("failed to send request to server: %w", err)
	}

	if resp.StatusCode != HTTPStatusOK {
		return nil, checkBackendResponse(resp, serverID, "origin response")
	}

	return resp, nil
}

// parseAndNormalizeResponse parses and normalizes the response.
func parseAndNormalizeResponse(responseBody []byte, server *Server) (*fastjson.Value, error) {
	var parsedResponse *fastjson.Value
	var err error

	if len(responseBody) == 0 {
		parsedResponse = getDefaultJSONResponse()
	} else {
		parsedResponse, err = parseJSON(responseBody)
		if err != nil {
			return nil, err
		}

		if fastjson.Exists(parsedResponse.MarshalTo(nil), "code") && fastjson.Exists(parsedResponse.MarshalTo(nil), "error") {
			errorCode := parsedResponse.GetInt("code")
			errorMessage := parsedResponse.Get("error").String()
			return nil, fmt.Errorf("server[%d] code: %d error: %s", server.id, errorCode, errorMessage)
		}
	}

	return parsedResponse, nil
}

// logRequest logs the request details.
func logRequest(server Server, requestData *RequestData, reqURL *url.URL, startTimer time.Time) {
	elapsedTimer := time.Since(startTimer)
	logCoinRecovered(requestData.Coin)
	tag := relayTag(requestData.Ip, requestData.Coin, requestData.Method)
	logPrefixed(LogPrefixRevProxy, " %s%s relayed OK, "+LogExecTimerFormat, tag, serverTag(server.id), formatDuration(elapsedTimer))
}

// isPathAccepted checks if the request path is in the acceptedPaths list.
func isPathAccepted(path string) bool {
	cfg := globalConfig.GetConfig()
	for _, acceptedPath := range cfg.AcceptedPaths {
		if path == acceptedPath {
			return true
		}
	}
	return false
}

// isMethodAccepted checks if the request method is in the acceptedMethods list.
func isMethodAccepted(method string) bool {
	cfg := globalConfig.GetConfig()
	for _, acceptedMethod := range cfg.AcceptedMethods {
		if method == acceptedMethod {
			return true
		}
	}
	return false
}
