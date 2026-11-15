package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/valyala/fastjson"
)

func (s *Server) pruneHashStorage() {
	for _, storage := range s.hashesStorage {
		if len(storage) <= MaxHashStorageLength {
			continue
		}
		heights := make([]int, 0, len(storage))
		for height := range storage {
			heights = append(heights, height)
		}
		sort.Sort(sort.Reverse(sort.IntSlice(heights)))
		for i := MaxHashStorageLength; i < len(heights); i++ {
			delete(storage, heights[i])
		}
	}
}

func (s *Server) setDefaultResponses() {
	s.ping = 0
	s.coinsMap = make(map[string]Coin)
	s.getfees = getDefaultJSONResponse()
	s.getheights = getDefaultJSONResponse()
}

// Add atomic helper methods
func (s *Server) setPing(value int) {
	atomic.StoreInt64(&s.ping, int64(value))
}

func (s *Server) getPing() int {
	return int(atomic.LoadInt64(&s.ping))
}

// server_GetPing probes a backend and records whether it answered.
//
// A legacy node answers the ping method on /xrs; a current node has no such
// route and is probed through the index bridge instead, where server.ping is
// the ElectrumX handshake's own liveness call.
func (s *Server) server_GetPing() error {
	if s.adapter {
		return s.pingAdapter()
	}

	payloadMethod := "ping"
	payloadParams := []interface{}{}

	// Use 5-second timeout for ping requests
	response, err := s.makeHTTPRequest(http.MethodPost, payloadMethod, payloadParams, 5)
	if err != nil {
		s.setDefaultResponses()
		return NewServerError(s.id, "ping", err)
	}

	jsonResp, err := parseJSON(response)
	if err != nil {
		s.setDefaultResponses()
		return NewServerError(s.id, "parse JSON", err)
	}

	result := jsonResp.Get("result")
	if result == nil {
		s.setPing(PingFailureValue)
		s.setDefaultResponses()
		return NewServerError(s.id, "ping", fmt.Errorf("missing result field"))
	}

	if result.Type() == fastjson.TypeNumber && result.GetInt() == PingSuccessValue {
		s.setPing(PingSuccessValue)
	} else {
		s.setPing(PingFailureValue)
		logServerError(s.id, "ping", fmt.Errorf("returned non-success value: %d", result.GetInt()))
	}
	return nil
}

// pingAdapter probes a current service node through the index bridge. The
// bridge has no all-coin route, so the probe names one coin the node serves;
// the answer proves the node and its index are reachable.
func (s *Server) pingAdapter() error {
	ticker := s.sampleCoin()
	if ticker == "" {
		s.setDefaultResponses()
		return NewServerError(s.id, "ping", fmt.Errorf("no coin to probe"))
	}
	request := adapterRequest{JSONRPC: "2.0", ID: 1, Method: "server.ping", Params: []interface{}{}}
	body, err := adapterBatchBody(ticker, []adapterRequest{request})
	if err != nil {
		s.setDefaultResponses()
		return NewServerError(s.id, "ping", err)
	}
	response, err := postBody(s, AdapterBridgePath, body)
	if err != nil {
		s.setDefaultResponses()
		return NewServerError(s.id, "ping", err)
	}
	results, err := adapterResults(response)
	if err != nil {
		s.setDefaultResponses()
		return NewServerError(s.id, "ping", err)
	}
	if _, ok := results[1]; !ok {
		s.setPing(PingFailureValue)
		s.setDefaultResponses()
		return NewServerError(s.id, "ping", fmt.Errorf("index did not answer"))
	}
	s.setPing(PingSuccessValue)
	return nil
}

// sampleCoin returns one coin the node is known to serve, in a stable order so
// the probe does not wander between coins.
func (s *Server) sampleCoin() string {
	coins := s.sortedCoins()
	if len(coins) == 0 {
		return ""
	}
	return coins[0]
}

// getBlockHashAdapter reads one coin's block hash from the chain surface. The
// route answers the bare hex string, which the consensus code reads directly.
func (s *Server) getBlockHashAdapter(coin string, height int) (string, error) {
	if height == InvalidHeightValue {
		logServerError(s.id, "getblockhash failed", fmt.Errorf("invalid height %d", height))
		return "", nil
	}
	result, failure, err := chainCallResult(s, coin, "xrgetblockhash", height)
	if err != nil {
		logServerError(s.id, "getblockhash failed", err)
		return "", NewServerError(s.id, "getblockhash", fmt.Errorf("coin %s height %d: %w", coin, height, err))
	}
	if failure != nil {
		return "", NewServerError(s.id, "getblockhash", fmt.Errorf("coin %s height %d: %s", coin, height, errorMessageOf(failure.Get(JSONFieldError))))
	}
	if result.Type() != fastjson.TypeString {
		return "", NewServerError(s.id, "getblockhash", fmt.Errorf("coin %s height %d: invalid result type", coin, height))
	}
	return string(result.GetStringBytes()), nil
}

// getBlockAdapter reads one block from the chain surface and returns its
// result object, the shape the consensus code reads.
func (s *Server) getBlockAdapter(coin string, blockHash string) (*fastjson.Value, error) {
	result, failure, err := chainCallResult(s, coin, "xrgetblock", blockHash, 1)
	if err != nil {
		logServerError(s.id, "getblock failed", err)
		return nil, NewServerError(s.id, "getblock", fmt.Errorf("coin %s: %w", coin, err))
	}
	if failure != nil {
		return nil, NewServerError(s.id, "getblock", fmt.Errorf("coin %s: %s", coin, errorMessageOf(failure.Get(JSONFieldError))))
	}
	if result.Type() != fastjson.TypeObject {
		return nil, NewServerError(s.id, "getblock", fmt.Errorf("coin %s: invalid result type", coin))
	}
	return result, nil
}

// getHeightsAdapter reads every coin's index tip from a current service node.
//
// The bridge is ticker-scoped, so one call cannot span coins and the tip is
// read one coin per call. The reply is assembled into the same
// {"result":{COIN:height}} shape a legacy node answers with, so the consensus
// and health machinery above needs no adapter-specific branch.
func (s *Server) getHeightsAdapter() (*fastjson.Value, error) {
	coins := s.sortedCoins()
	if len(coins) == 0 {
		return getDefaultJSONResponse(), nil
	}

	arena := &fastjson.Arena{}
	result := arena.NewObject()
	answered := 0
	var lastErr error
	for _, coin := range coins {
		height, err := s.adapterHeight(coin)
		if err != nil {
			lastErr = err
			result.Set(coin, arena.NewNull())
			continue
		}
		result.Set(coin, arena.NewNumberInt(height))
		answered++
	}
	if answered == 0 {
		return getDefaultJSONResponse(), fmt.Errorf("server[%d] %s: %w", s.id, ErrorMessageGetHeightsFailed, lastErr)
	}

	object := arena.NewObject()
	object.Set(JSONFieldResult, result)
	object.Set(JSONFieldError, arena.NewNull())
	return object, nil
}

// getFeesAdapter reads every coin's relay fee from a current service node.
// Like the tip, the fee is per coin on the bridge.
func (s *Server) getFeesAdapter() (*fastjson.Value, error) {
	coins := s.sortedCoins()
	if len(coins) == 0 {
		return getDefaultJSONResponse(), nil
	}

	arena := &fastjson.Arena{}
	result := arena.NewObject()
	answered := 0
	var lastErr error
	for _, coin := range coins {
		fee, err := s.adapterFee(coin)
		if err != nil {
			lastErr = err
			result.Set(coin, arena.NewNull())
			continue
		}
		result.Set(coin, arena.NewNumberFloat64(fee))
		answered++
	}
	if answered == 0 {
		return getDefaultJSONResponse(), fmt.Errorf("server[%d] %s: %w", s.id, ErrorMessageGetFeesFailed, lastErr)
	}

	object := arena.NewObject()
	object.Set(JSONFieldResult, result)
	object.Set(JSONFieldError, arena.NewNull())
	return object, nil
}

// adapterHeight reads one coin's index tip. The bridge answers the header the
// index subscribes to, whose height is the tip the index has processed.
func (s *Server) adapterHeight(coin string) (int, error) {
	request := adapterRequest{JSONRPC: "2.0", ID: 1, Method: "blockchain.headers.subscribe", Params: []interface{}{}}
	body, err := adapterBatchBody(coin, []adapterRequest{request})
	if err != nil {
		return 0, err
	}
	response, err := postBody(s, AdapterBridgePath, body)
	if err != nil {
		return 0, err
	}
	results, err := adapterResults(response)
	if err != nil {
		return 0, err
	}
	header, ok := results[1]
	if !ok || header.Type() != fastjson.TypeObject {
		return 0, fmt.Errorf("no header for %s", coin)
	}
	height := intField(header, "height")
	if height <= 0 {
		return 0, fmt.Errorf("no height for %s", coin)
	}
	return height, nil
}

// adapterFee reads one coin's relay fee, in whole coins.
func (s *Server) adapterFee(coin string) (float64, error) {
	request := adapterRequest{JSONRPC: "2.0", ID: 1, Method: "blockchain.relayfee", Params: []interface{}{}}
	body, err := adapterBatchBody(coin, []adapterRequest{request})
	if err != nil {
		return 0, err
	}
	response, err := postBody(s, AdapterBridgePath, body)
	if err != nil {
		return 0, err
	}
	results, err := adapterResults(response)
	if err != nil {
		return 0, err
	}
	fee, ok := results[1]
	if !ok {
		return 0, fmt.Errorf("no fee for %s", coin)
	}
	value, err := fee.Float64()
	if err != nil {
		return 0, fmt.Errorf("fee for %s is not a number", coin)
	}
	return value, nil
}

// sortedCoins returns the coins this node serves, in a stable order.
//
// A current service node's coin list comes from its discovery config, because
// the index bridge is ticker-scoped and the proxy cannot ask it which coins
// exist. The consensus map is the fallback for a node whose list was not
// advertised.
func (s *Server) sortedCoins() []string {
	coins := make([]string, 0, len(s.coins))
	seen := make(map[string]bool, len(s.coins))
	for _, coin := range s.coins {
		if coin == "" || seen[coin] {
			continue
		}
		seen[coin] = true
		coins = append(coins, coin)
	}
	if len(coins) == 0 {
		for coin := range s.coinsMap {
			coins = append(coins, coin)
		}
	}
	sort.Strings(coins)
	return coins
}

func (s *Server) server_GetBlock(coin string, blockHash string) (*fastjson.Value, error) {
	if s.adapter {
		return s.getBlockAdapter(coin, blockHash)
	}

	payloadMethod := "getblock"
	payloadParams := []interface{}{coin, blockHash, "true"}

	response, err := s.makeHTTPRequest(http.MethodPost, payloadMethod, payloadParams)
	if err != nil {
		logServerError(s.id, "getblock failed", err)
		return nil, NewServerError(s.id, "getblock", fmt.Errorf("coin %s: %w", coin, err))
	}

	jsonResp, err := parseJSON(response)
	if err != nil {
		logServerError(s.id, "JSON parse failed", err)
		return nil, NewServerError(s.id, "parse JSON", fmt.Errorf("coin %s: %w", coin, err))
	}

	jsonError := jsonResp.Get("error")
	if jsonError.Type() != fastjson.TypeNull {
		errorMsg := jsonError.String()
		logServerError(s.id, "getblock failed", fmt.Errorf("coin %s: %s", coin, errorMsg))
		return nil, NewServerError(s.id, "getblock", fmt.Errorf("coin %s: %s", coin, errorMsg))
	}

	jsonResult := jsonResp.Get("result")
	if jsonResult.Type() != fastjson.TypeObject {
		logServerError(s.id, "getblock failed", fmt.Errorf("coin %s: invalid result type", coin))
		return nil, NewServerError(s.id, "getblock", fmt.Errorf("coin %s: invalid result type", coin))
	}

	return jsonResult, nil
}

func (s *Server) server_GetBlockHash(coin string, height int) (string, error) {
	if s.adapter {
		return s.getBlockHashAdapter(coin, height)
	}

	payloadMethod := "getblockhash"
	payloadParams := []interface{}{coin, height}

	if height == InvalidHeightValue {
		logServerError(s.id, "getblockhash failed", fmt.Errorf("invalid height %d", height))
		return "", nil
	}

	response, err := s.makeHTTPRequest(http.MethodPost, payloadMethod, payloadParams)
	if err != nil {
		logServerError(s.id, "getblockhash failed", err)
		return "", NewServerError(s.id, "getblockhash", fmt.Errorf("coin %s height %d: %w", coin, height, err))
	}

	jsonResp, err := parseJSON(response)
	if err != nil {
		logServerError(s.id, "JSON parse failed", err)
		return "", NewServerError(s.id, "parse JSON", fmt.Errorf("coin %s height %d: %w", coin, height, err))
	}

	jsonError := jsonResp.Get("error")
	if jsonError.Type() != fastjson.TypeNull {
		errorMsg := jsonError.String()
		logServerError(s.id, "getblockhash failed", fmt.Errorf("coin %s height %d: %s", coin, height, errorMsg))
		return "", NewServerError(s.id, "getblockhash", fmt.Errorf("coin %s height %d: %s", coin, height, errorMsg))
	}

	result := jsonResp.Get("result").String()
	if result == "" {
		logServerError(s.id, "getblockhash failed", fmt.Errorf("coin %s height %d: empty result", coin, height))
		return "", NewServerError(s.id, "getblockhash", fmt.Errorf("coin %s height %d: empty result", coin, height))
	}

	hash := removeNonPrintableChars(result)
	return hash, nil
}

func (s *Server) server_GetFees() error {
	payloadMethod := "fees"
	payloadParams := []interface{}{}
	response, err := s.makeHTTPRequest(http.MethodPost, payloadMethod, payloadParams)
	if err != nil {
		s.getfees = getDefaultJSONResponse()
		logServerError(s.id, "getfees failed", err)
		return NewServerError(s.id, "getfees", err)
	}
	jsonResp, err := parseJSON(response)
	if err != nil {
		s.getfees = getDefaultJSONResponse()
		logServerError(s.id, "JSON parse failed", err)
		return NewServerError(s.id, "parse JSON", err)
	}
	s.getfees = jsonResp
	return nil
}

func (s *Server) server_GetFees_Concurrent() (*fastjson.Value, error) {
	if s.adapter {
		return s.getFeesAdapter()
	}

	payloadMethod := "fees"
	payloadParams := []interface{}{}
	response, err := s.makeHTTPRequest(http.MethodPost, payloadMethod, payloadParams)
	if err != nil {
		return getDefaultJSONResponse(), fmt.Errorf("server[%d] %s: %w", s.id, ErrorMessageGetFeesFailed, err)
	}
	jsonResp, err := parseJSON(response)
	if err != nil {
		return getDefaultJSONResponse(), fmt.Errorf("server[%d] %s: %w", s.id, ErrorMessageJSONParseFailed, err)
	}
	return jsonResp, nil
}

func (s *Server) server_GetHeights() error {
	if s.adapter {
		heights, err := s.getHeightsAdapter()
		if err != nil {
			s.getheights = getDefaultJSONResponse()
			logServerError(s.id, "getheights failed", err)
			return NewServerError(s.id, "getheights", err)
		}
		s.getheights = heights
		s.sortGetHeightsKeys()
		return nil
	}

	payloadMethod := "heights"
	payloadParams := []interface{}{}
	response, err := s.makeHTTPRequest(http.MethodPost, payloadMethod, payloadParams)
	if err != nil {
		s.getheights = getDefaultJSONResponse()
		logServerError(s.id, "getheights failed", err)
		return NewServerError(s.id, "getheights", err)
	}
	jsonResp, err := parseJSON(response)
	if err != nil {
		s.getheights = getDefaultJSONResponse()
		logServerError(s.id, "JSON parse failed", err)
		return NewServerError(s.id, "parse JSON", err)
	}
	s.getheights = jsonResp
	s.sortGetHeightsKeys()
	return nil
}

func (s *Server) server_GetHeights_Concurrent() (*fastjson.Value, error) {
	if s.adapter {
		return s.getHeightsAdapter()
	}

	payloadMethod := "heights"
	payloadParams := []interface{}{}
	response, err := s.makeHTTPRequest(http.MethodPost, payloadMethod, payloadParams)
	if err != nil {
		return getDefaultJSONResponse(), fmt.Errorf("server[%d] %s: %w", s.id, ErrorMessageGetHeightsFailed, err)
	}
	jsonResp, err := parseJSON(response)
	if err != nil {
		return getDefaultJSONResponse(), fmt.Errorf("server[%d] %s: %w", s.id, ErrorMessageJSONParseFailed, err)
	}
	return jsonResp, nil
}

func (s *Server) sortGetHeightsKeys() {
	if s.getheights != nil {
		resultObj := s.getheights.Get("result")
		if resultObj != nil && resultObj.Type() == fastjson.TypeObject {
			keys := make([]string, 0)
			resultObj.GetObject().Visit(func(key []byte, value *fastjson.Value) {
				keys = append(keys, string(key))
			})
			sort.Strings(keys)
			sortedResultObj := getEmptyJSONResponse()
			for _, key := range keys {
				value := resultObj.Get(key)
				sortedResultObj.Set(key, value)
			}
			s.getheights.Set("result", sortedResultObj)
		}
	}
}

// Add context support to HTTP requests
func (s *Server) makeHTTPRequestWithContext(ctx context.Context, httpMethod, payloadMethod string, payloadParams []interface{}, timeoutSeconds ...int) ([]byte, error) {
	var (
		url     string
		payload string
	)

	cfg := globalConfig.GetConfig()

	// Use provided timeout or default from config
	timeout := cfg.HttpTimeout
	if len(timeoutSeconds) > 0 {
		timeout = timeoutSeconds[0]
	}

	// Validate server configuration
	if s.url == "" {
		return nil, NewServerError(s.id, "validate server config", fmt.Errorf("empty URL"))
	}

	if !s.exr {
		// DIRECT CALL TO PLUGIN_ADAPTER
		url = s.url
		payloadData := struct {
			Method string        `json:"method"`
			Params []interface{} `json:"params"`
		}{
			Method: payloadMethod,
			Params: payloadParams,
		}
		payloadBytes, err := json.Marshal(payloadData)
		if err != nil {
			return nil, NewServerError(s.id, "marshal payload", fmt.Errorf("method %s: %w", payloadMethod, err))
		}
		payload = string(payloadBytes)
	} else {
		// EXR NODE!
		url = s.url + "/xrs/" + payloadMethod
		payloadBytes, err := json.Marshal(payloadParams)
		if err != nil {
			return nil, NewServerError(s.id, "marshal payload", fmt.Errorf("EXR method %s: %w", payloadMethod, err))
		}
		payload = string(payloadBytes)
	}

	reqTimer := time.Now()

	// Validate URL format
	if !strings.Contains(url, "://") {
		return nil, NewServerError(s.id, "validate URL", fmt.Errorf("invalid URL format: %s", url))
	}

	req, err := http.NewRequestWithContext(ctx, httpMethod, url, strings.NewReader(payload))
	if err != nil {
		elapsed := time.Since(reqTimer)
		return nil, NewServerError(s.id, "create HTTP request", fmt.Errorf("url: %s, elapsed: %v: %w", url, elapsed, err))
	}

	req.Header.Set(HeaderContentType, ContentTypeJSON)

	// Use the determined timeout
	if ctx == context.Background() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
		defer cancel()
		req = req.WithContext(ctx)
	}

	client := globalConfig.GetClient()
	res, err := client.Do(req)
	if err != nil {
		elapsed := time.Since(reqTimer)

		// Provide specific error messages based on error type
		if netErr, ok := err.(net.Error); ok {
			if netErr.Timeout() {
				return nil, NewServerError(s.id, "HTTP request", fmt.Errorf("timeout after %v: %w", elapsed, err))
			}
			if netErr.Temporary() {
				return nil, NewServerError(s.id, "HTTP request", fmt.Errorf("temporary network error: %w", err))
			}
		}

		// Handle connection-specific errors
		if strings.Contains(err.Error(), "connection refused") {
			return nil, NewServerError(s.id, "HTTP request", fmt.Errorf("connection refused: %w", err))
		}
		if strings.Contains(err.Error(), "no such host") {
			return nil, NewServerError(s.id, "HTTP request", fmt.Errorf("DNS resolution failed: %w", err))
		}

		return nil, NewServerError(s.id, "HTTP request", err)
	}
	defer res.Body.Close()

	// Check HTTP status code
	if res.StatusCode != HTTPStatusOK {
		elapsed := time.Since(reqTimer)
		if res.StatusCode == http.StatusTooManyRequests {
			retryAfter := parseRetryAfterHeader(res.Header.Get("Retry-After"))
			return nil, NewRateLimitError(s.id, retryAfter, fmt.Errorf("status: %s, elapsed: %v", res.Status, elapsed))
		}
		return nil, NewHTTPError(res.StatusCode, "HTTP response", fmt.Errorf("status: %s, elapsed: %v", res.Status, elapsed))
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, NewServerError(s.id, "read response body", err)
	}

	return body, nil
}

func (s *Server) makeHTTPRequest(httpMethod, payloadMethod string, payloadParams []interface{}, timeoutSeconds ...int) ([]byte, error) {
	ctx := context.Background()
	return s.makeHTTPRequestWithContext(ctx, httpMethod, payloadMethod, payloadParams, timeoutSeconds...)
}
