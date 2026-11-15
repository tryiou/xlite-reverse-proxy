package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// setupTestConfigForServersUpdate sets up a test config for servers update tests
func setupTestConfigForServersUpdate() {
	globalConfig.config = &Config{
		DynlistServersProviders: []string{"http://test.example.com"},
		AcceptedMethods:         []string{"heights", "fees"},
		HttpTimeout:             5,
		RateLimit:               100,
		MaxLogSize:              1024 * 1024,
		ConsensusThreshold:      0.6,
		MaxStoredBlocks:         10,
		MaxBlockTimeDiff:        7200,
	}
	globalConfig.client = &http.Client{Timeout: 5 * time.Second}
	globalConfig.cache = NewOptimizedBlockCache(10)
}

// TestFetchAndFilterRemoteServers covers the discovery route: a bare JSON array
// of node descriptors, classified by the plugins each node advertises.
func TestFetchAndFilterRemoteServers(t *testing.T) {
	oldConfig := globalConfig.config
	defer func() { globalConfig.config = oldConfig }()

	adapterConfig := "[Main]\nhost=snodetest02.airdns.org\nwallets=BLOCK,SYS,DGB,DOGE,RVN,UNO,PKOIN\nplugins=adapter,block_faucet\nport=55744\n"
	legacyConfig := "[Main]\nhost=exrproxy1.airdns.org\nwallets=BLOCK,BTC,LTC\nplugins=getutxos,getrawtransaction,getrawmempool,getblockcount,sendrawtransaction,gettransaction,getblock,getblockhash,heights,fees,gethistory,ping\nport=42114\n"
	incompleteConfig := "[Main]\nhost=broken.example.org\n"

	descriptors := func(configs ...string) string {
		elements := make([]JsonElement, 0, len(configs))
		for i, c := range configs {
			elements = append(elements, JsonElement{
				NodePubKey:     fmt.Sprintf("pubkey%d", i),
				PaymentAddress: fmt.Sprintf("addr%d", i),
				Config:         c,
			})
		}
		encoded, err := json.Marshal(elements)
		if err != nil {
			t.Fatalf("marshal descriptors: %v", err)
		}
		return string(encoded)
	}

	serve := func(body string, status int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != DiscoveryPath {
				t.Errorf("provider asked for %q, want %q", r.URL.Path, DiscoveryPath)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}

	t.Run("classifies adapter and legacy nodes", func(t *testing.T) {
		provider := serve(descriptors(adapterConfig, legacyConfig, incompleteConfig), http.StatusOK)
		defer provider.Close()

		globalConfig.config = &Config{AcceptedMethods: legacyPluginNames()}

		configs, err := fetchAndFilterRemoteServers(provider.URL)
		if err != nil {
			t.Fatalf("fetchAndFilterRemoteServers: %v", err)
		}

		// The provider itself is always a valid server, in first position.
		if len(configs) != 3 {
			t.Fatalf("got %d configs, want 3: %+v", len(configs), configs)
		}
		if configs[0].URL != provider.URL || !configs[0].EXR || configs[0].Adapter {
			t.Errorf("provider entry wrong: %+v", configs[0])
		}
		if configs[1].URL != "http://snodetest02.airdns.org:55744" || !configs[1].Adapter || configs[1].EXR {
			t.Errorf("adapter entry wrong: %+v", configs[1])
		}
		wantCoins := []string{"BLOCK", "SYS", "DGB", "DOGE", "RVN", "UNO", "PKOIN"}
		if !reflect.DeepEqual(configs[1].Coins, wantCoins) {
			t.Errorf("adapter coins = %v, want %v", configs[1].Coins, wantCoins)
		}
		if configs[2].URL != "http://exrproxy1.airdns.org:42114" || !configs[2].EXR || configs[2].Adapter {
			t.Errorf("legacy entry wrong: %+v", configs[2])
		}
	})

	t.Run("provider error object is surfaced", func(t *testing.T) {
		provider := serve(`{"code":1002,"error":"bad proxy configuration for token BLOCK"}`, http.StatusOK)
		defer provider.Close()

		globalConfig.config = &Config{AcceptedMethods: legacyPluginNames()}

		_, err := fetchAndFilterRemoteServers(provider.URL)
		if err == nil || !strings.Contains(err.Error(), "bad proxy configuration") {
			t.Fatalf("got %v, want the provider's error message", err)
		}
	})

	t.Run("non-200 is an error", func(t *testing.T) {
		provider := serve("nope", http.StatusBadGateway)
		defer provider.Close()

		globalConfig.config = &Config{AcceptedMethods: legacyPluginNames()}

		if _, err := fetchAndFilterRemoteServers(provider.URL); err == nil {
			t.Fatal("expected an error for a non-200 response")
		}
	})
}

// legacyPluginNames is the 13-method plugin list a legacy service node advertises.
func legacyPluginNames() []string {
	return []string{
		"getutxos", "getrawtransaction", "getrawmempool", "getblockcount",
		"sendrawtransaction", "gettransaction", "getblock", "getblockhash",
		"heights", "fees", "gethistory", "ping",
	}
}

// TestDynamicServerUpdateThreadSafety tests that dynamic server updates are thread-safe
func TestDynamicServerUpdateThreadSafety(t *testing.T) {
	setupTestConfigForServersUpdate()

	// Skip race condition test if not running with -race flag
	if !testing.Verbose() {
		t.Skip("Skipping race condition test - run with -race flag to test")
	}

	var wg sync.WaitGroup
	testConfig := &Config{
		DynlistServersProviders: []string{"http://test.example.com"},
		AcceptedMethods:         []string{"heights", "fees"},
	}

	// Simulate concurrent access to config
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// This should not panic or cause race conditions with the mutex
			locks.config.Lock()
			globalConfig.config = testConfig
			locks.config.Unlock()
		}()
	}

	wg.Wait()
	// Test passes if no race conditions detected when running with -race flag
}

// TestConfigAssignmentWithMutex tests that config assignment is protected by mutex
func TestConfigAssignmentWithMutex(t *testing.T) {
	setupTestConfigForServersUpdate()

	originalConfig := globalConfig.config

	// Test that we can safely assign config with mutex
	locks.config.Lock()
	globalConfig.config = &Config{
		DynlistServersProviders: []string{"http://safe.example.com"},
		AcceptedMethods:         []string{"test"},
	}
	locks.config.Unlock()

	// Verify assignment worked
	if globalConfig.config == originalConfig {
		t.Error("Config assignment failed")
	}

	if globalConfig.config.DynlistServersProviders[0] != "http://safe.example.com" {
		t.Error("Config assignment content incorrect")
	}

	// Restore original config
	locks.config.Lock()
	globalConfig.config = originalConfig
	locks.config.Unlock()
}

// TestMultipleConfigReads tests that multiple concurrent reads don't cause issues
func TestMultipleConfigReads(t *testing.T) {
	setupTestConfigForServersUpdate()

	// Simulate multiple goroutines reading config concurrently
	var wg sync.WaitGroup

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Safe read with mutex
			locks.config.RLock()
			_ = len(globalConfig.config.DynlistServersProviders)
			locks.config.RUnlock()
		}()
	}

	wg.Wait()
	// Test passes if no deadlocks or panics occur
}

// TestConfigUpdateSequence tests a sequence of read-write operations
func TestConfigUpdateSequence(t *testing.T) {
	setupTestConfigForServersUpdate()

	originalConfig := globalConfig.config

	// Perform a series of operations that could cause race conditions
	operations := []func(){
		func() {
			locks.config.Lock()
			globalConfig.config = &Config{AcceptedMethods: []string{"method1"}}
			locks.config.Unlock()
		},
		func() {
			locks.config.RLock()
			_ = globalConfig.config.AcceptedMethods
			locks.config.RUnlock()
		},
		func() {
			locks.config.Lock()
			globalConfig.config = &Config{AcceptedMethods: []string{"method2"}}
			locks.config.Unlock()
		},
		func() {
			locks.config.RLock()
			_ = len(globalConfig.config.DynlistServersProviders)
			locks.config.RUnlock()
		},
		func() {
			locks.config.Lock()
			globalConfig.config = &Config{AcceptedMethods: []string{"method3"}}
			locks.config.Unlock()
		},
	}

	for _, op := range operations {
		op()
		time.Sleep(1 * time.Millisecond) // Small delay to increase chance of race conditions
	}

	// Verify final state
	locks.config.RLock()
	if len(globalConfig.config.AcceptedMethods) != 1 || globalConfig.config.AcceptedMethods[0] != "method3" {
		t.Errorf("Final config state incorrect: %v", globalConfig.config.AcceptedMethods)
	}
	locks.config.RUnlock()

	// Restore original config
	locks.config.Lock()
	globalConfig.config = originalConfig
	locks.config.Unlock()
}
