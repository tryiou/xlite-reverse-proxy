package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fastjson"
)

func setupRelayTestConfig(t *testing.T) {
	t.Helper()
	oldConfig, oldClient := globalConfig.config, globalConfig.client
	t.Cleanup(func() {
		globalConfig.config = oldConfig
		globalConfig.client = oldClient
	})
	globalConfig.config = &Config{
		AcceptedMethods: []string{"getblockcount"},
		AcceptedPaths:   []string{"/"},
		HttpTimeout:     5,
		RateLimit:       100,
	}
	globalConfig.client = &http.Client{Timeout: 5 * time.Second}
}

// The same consensus pool feeds both backend modes, so a normal relay must
// reach the legacy server and the adapter server rather than pinning one.
func TestRelayDistributesAcrossLegacyAndAdapter(t *testing.T) {
	setupRelayTestConfig(t)

	var legacyCalls, adapterCalls int32
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&legacyCalls, 1)
		if r.URL.Path != "/xrs/getblockcount" {
			t.Errorf("legacy path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"result":123,"error":null}`))
	}))
	defer legacy.Close()

	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&adapterCalls, 1)
		if r.URL.Path != "/xr/BTC/xrgetblockcount" {
			t.Errorf("adapter path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`123`))
	}))
	defer adapter.Close()

	servers := &Servers{
		Slice: []*Server{
			{id: 1, url: legacy.URL, exr: true},
			{id: 2, url: adapter.URL, adapter: true, coins: []string{"BTC"}},
		},
		GlobalCoinServerIDs: fastjson.MustParse(`{"BTC":{"ids":[1,2]}}`),
	}

	const requests = 40
	for i := 0; i < requests; i++ {
		rd := &RequestData{Method: "getblockcount", Params: []interface{}{"BTC"}, Ip: "1.2.3.4", Coin: "BTC"}
		req, err := http.NewRequest(http.MethodPost, "http://proxy/", strings.NewReader(`{"method":"getblockcount","params":["BTC"]}`))
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		_, err = relayWithRetry(rec, req, servers, relayOptions{
			Coin:        "BTC",
			RequestData: rd,
			MaxRetries:  RetryAttemptsDefault,
			Picker: func(exclude ...int) (int, error) {
				return servers.GetRandomValidServerID("BTC", exclude...)
			},
			Attempt: relayAttemptForServer,
			Count:   func() int { return servers.GetServerCountForCoin("BTC") },
		})
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if !strings.Contains(rec.Body.String(), `"result":123`) {
			t.Fatalf("request %d: unexpected body %q", i, rec.Body.String())
		}
	}

	legacyN, adapterN := atomic.LoadInt32(&legacyCalls), atomic.LoadInt32(&adapterCalls)
	if legacyN == 0 || adapterN == 0 {
		t.Fatalf("traffic not distributed: legacy=%d adapter=%d", legacyN, adapterN)
	}
	if legacyN+adapterN != requests {
		t.Fatalf("total calls = %d, want %d", legacyN+adapterN, requests)
	}
	t.Logf("legacy=%d adapter=%d", legacyN, adapterN)
}

// A 429 from an adapter server must back off on that server, then fall
// through to a legacy server in the same coin's pool.
func TestRelay429OnAdapterFallsBackToLegacy(t *testing.T) {
	setupRelayTestConfig(t)

	var adapterCalls, legacyCalls int32
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&adapterCalls, 1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer adapter.Close()
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&legacyCalls, 1)
		_, _ = w.Write([]byte(`{"result":7,"error":null}`))
	}))
	defer legacy.Close()

	servers := &Servers{Slice: []*Server{
		{id: 1, url: legacy.URL, exr: true},
		{id: 2, url: adapter.URL, adapter: true, coins: []string{"BTC"}},
	}}
	rd := &RequestData{Method: "getblockcount", Params: []interface{}{"BTC"}, Ip: "1.2.3.4", Coin: "BTC"}
	req, _ := http.NewRequest(http.MethodPost, "http://proxy/", strings.NewReader(`{"method":"getblockcount","params":["BTC"]}`))
	rec := httptest.NewRecorder()

	_, err := relayWithRetry(rec, req, servers, relayOptions{
		Coin: "BTC", RequestData: rd, MaxRetries: RetryAttemptsDefault,
		Picker: func(exclude ...int) (int, error) {
			if len(exclude) > 0 && exclude[0] == 2 {
				return 1, nil
			}
			return 2, nil // force the adapter first, deterministically
		},
		Attempt: relayAttemptForServer,
		Count:   func() int { return 2 },
	})
	if err != nil {
		t.Fatalf("relay failed: %v", err)
	}
	if got := atomic.LoadInt32(&adapterCalls); got != Relay429MaxRetries+1 {
		t.Errorf("adapter calls = %d, want %d", got, Relay429MaxRetries+1)
	}
	if got := atomic.LoadInt32(&legacyCalls); got != 1 {
		t.Errorf("legacy calls = %d, want 1", got)
	}
	if !strings.Contains(rec.Body.String(), `"result":7`) {
		t.Errorf("unexpected body %q", rec.Body.String())
	}
}

// And the mirror case: legacy rate limit, adapter fallback.
func TestRelay429OnLegacyFallsBackToAdapter(t *testing.T) {
	setupRelayTestConfig(t)

	var legacyCalls, adapterCalls int32
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&legacyCalls, 1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer legacy.Close()
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&adapterCalls, 1)
		_, _ = w.Write([]byte(`456`))
	}))
	defer adapter.Close()

	servers := &Servers{Slice: []*Server{
		{id: 1, url: legacy.URL, exr: true},
		{id: 2, url: adapter.URL, adapter: true, coins: []string{"BTC"}},
	}}
	rd := &RequestData{Method: "getblockcount", Params: []interface{}{"BTC"}, Ip: "1.2.3.4", Coin: "BTC"}
	req, _ := http.NewRequest(http.MethodPost, "http://proxy/", strings.NewReader(`{"method":"getblockcount","params":["BTC"]}`))
	rec := httptest.NewRecorder()

	_, err := relayWithRetry(rec, req, servers, relayOptions{
		Coin: "BTC", RequestData: rd, MaxRetries: RetryAttemptsDefault,
		Picker: func(exclude ...int) (int, error) {
			if len(exclude) > 0 && exclude[0] == 1 {
				return 2, nil
			}
			return 1, nil
		},
		Attempt: relayAttemptForServer,
		Count:   func() int { return 2 },
	})
	if err != nil {
		t.Fatalf("relay failed: %v", err)
	}
	if got := atomic.LoadInt32(&legacyCalls); got != Relay429MaxRetries+1 {
		t.Errorf("legacy calls = %d, want %d", got, Relay429MaxRetries+1)
	}
	if got := atomic.LoadInt32(&adapterCalls); got != 1 {
		t.Errorf("adapter calls = %d, want 1", got)
	}
	if !strings.Contains(rec.Body.String(), `"result":456`) {
		t.Errorf("unexpected body %q", rec.Body.String())
	}
}

// Consensus ids already drop evicted servers; backoff closes the remaining
// window before the next consensus rebuild.
func TestRelayPickerSkipsBackoffAndAllBackoffFails(t *testing.T) {
	servers := &Servers{
		Slice:               []*Server{{id: 1}, {id: 2, nextRetryAt: time.Now().Add(time.Hour)}},
		GlobalCoinServerIDs: fastjson.MustParse(`{"BTC":{"ids":[1,2]}}`),
	}
	for i := 0; i < 30; i++ {
		id, err := servers.GetRandomValidServerID("BTC")
		if err != nil {
			t.Fatalf("pick %d: %v", i, err)
		}
		if id != 1 {
			t.Fatalf("picked %d, want 1 (server 2 is in backoff)", id)
		}
	}
	servers.Slice[0].nextRetryAt = time.Now().Add(time.Hour)
	if _, err := servers.GetRandomValidServerID("BTC"); !errors.Is(err, ErrNoServerForCoin) {
		t.Fatalf("all backoff: got %v, want ErrNoServerForCoin", err)
	}
}

// A non-exr legacy backend expects the original JSON-RPC body on every
// attempt, not the exhausted inbound reader.
func TestRelayNonExrLegacyKeepsBodyAcrossRetries(t *testing.T) {
	setupRelayTestConfig(t)

	raw := `{"method":"getblockcount","params":["BTC"]}`
	var calls int32
	var bodies []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"result":9,"error":null}`))
	}))
	defer backend.Close()

	servers := &Servers{Slice: []*Server{{id: 1, url: backend.URL}}}
	rd := &RequestData{Method: "getblockcount", Params: []interface{}{"BTC"}, Coin: "BTC", RawBody: []byte(raw)}
	req, _ := http.NewRequest(http.MethodPost, backend.URL, strings.NewReader(raw))
	rec := httptest.NewRecorder()

	_, err := relayWithRetry(rec, req, servers, relayOptions{
		Coin: "BTC", RequestData: rd, MaxRetries: RetryAttemptsDefault,
		Picker:  func(exclude ...int) (int, error) { return 1, nil },
		Attempt: relayAttemptForServer,
		Count:   func() int { return 1 },
	})
	if err != nil {
		t.Fatalf("relay failed: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("got %d calls, want 2", len(bodies))
	}
	for i, body := range bodies {
		if body != raw {
			t.Errorf("attempt %d body = %q, want %q", i, body, raw)
		}
	}
}

// Both relay paths emit the same typed errors so the retry state machine can
// classify 429 and 5xx without string matching.
func TestPostBodyClassifiesBackendStatus(t *testing.T) {
	setupRelayTestConfig(t)

	t.Run("429", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer backend.Close()
		_, err := postBody(&Server{id: 4, url: backend.URL}, "/x", []byte(`{}`))
		var rateLimitErr *RateLimitError
		if !errors.As(err, &rateLimitErr) {
			t.Fatalf("got %T, want *RateLimitError", err)
		}
		if rateLimitErr.ServerID != 4 || rateLimitErr.RetryAfter != 7*time.Second {
			t.Errorf("rate limit error = %+v", rateLimitErr)
		}
	})

	t.Run("500", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer backend.Close()
		_, err := postBody(&Server{id: 5, url: backend.URL}, "/x", []byte(`{}`))
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("got %T, want *HTTPError", err)
		}
		if httpErr.StatusCode != http.StatusInternalServerError {
			t.Errorf("status = %d", httpErr.StatusCode)
		}
	})
}
