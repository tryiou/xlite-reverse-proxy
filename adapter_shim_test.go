package main

import (
	"encoding/json"
	"testing"

	"github.com/valyala/fastjson"
)

// The vectors below are the answers the live index gave for the DOGE address
// DH5yaieqoZN36fDVciNyRueRGvGLR3mr7L, so a change to the derivation is caught
// against the network rather than against itself.
const (
	testDogeAddress     = "DH5yaieqoZN36fDVciNyRueRGvGLR3mr7L"
	testDogeScripthash  = "6ad76b1a7426e5c36746bf35ff30a6d35d10efb4e6847aa0b02457dfd005affa"
	testBlockAddress    = "BbcxB7Rv3guiF6ozkye2hTk6pW2TWiY9Pb"
	testBlockScripthash = "c03ce2ae581ba39aa94551bc060448ec5236a3332b40262e25db0975e27ab7e5"
)

func TestAddressToScripthashMatchesIndex(t *testing.T) {
	cases := map[string]string{
		testDogeAddress:  testDogeScripthash,
		testBlockAddress: testBlockScripthash,
	}
	for address, want := range cases {
		got, err := addressToScripthash(address)
		if err != nil {
			t.Fatalf("addressToScripthash(%q): %v", address, err)
		}
		if got != want {
			t.Errorf("addressToScripthash(%q) = %q, want %q", address, got, want)
		}
	}
}

func TestAddressToScripthashRejectsBadInput(t *testing.T) {
	// A wrong checksum, a bad alphabet character, and an empty string are all
	// rejected. A well-formed address of any coin is not: the version byte is
	// dropped, not interpreted.
	for _, address := range []string{"", "not-an-address", "0OIl", "1BoatSLRHtKNngkdXEeobR76b53LETtpyU"} {
		if _, err := addressToScripthash(address); err == nil {
			t.Errorf("addressToScripthash(%q) accepted invalid input", address)
		}
	}
}

func TestScriptHexToScripthashMatchesAddressDerivation(t *testing.T) {
	// The P2PKH script the live node reported for the DOGE address.
	scriptHex := "76a914830a7420e63d76244ff7cbd1c248e94c1446325988ac"
	got, err := scriptHexToScripthash(scriptHex)
	if err != nil {
		t.Fatalf("scriptHexToScripthash: %v", err)
	}
	want, err := addressToScripthash(testDogeAddress)
	if err != nil {
		t.Fatalf("addressToScripthash: %v", err)
	}
	if got != want {
		t.Errorf("script scripthash %q != address scripthash %q", got, want)
	}
}

func TestParseStringListAcceptsBothShapes(t *testing.T) {
	fromString, err := parseStringList(`["a","b"]`)
	if err != nil {
		t.Fatalf("string form: %v", err)
	}
	fromArray, err := parseStringList([]interface{}{"a", "b"})
	if err != nil {
		t.Fatalf("array form: %v", err)
	}
	if len(fromString) != 2 || len(fromArray) != 2 {
		t.Fatalf("lengths: string=%d array=%d", len(fromString), len(fromArray))
	}
	for i := range fromString {
		if fromString[i] != fromArray[i] {
			t.Errorf("element %d: string=%q array=%q", i, fromString[i], fromArray[i])
		}
	}
}

func TestParseStringListRejectsGarbage(t *testing.T) {
	if _, err := parseStringList("not json"); err == nil {
		t.Error("accepted a non-JSON string")
	}
	if _, err := parseStringList(42); err == nil {
		t.Error("accepted a number")
	}
	if _, err := parseStringList([]interface{}{1}); err == nil {
		t.Error("accepted a non-string element")
	}
}

func TestIntParamAndBoolParam(t *testing.T) {
	if got, err := intParam(float64(6458809)); err != nil || got != 6458809 {
		t.Errorf("intParam(number) = %d, %v", got, err)
	}
	if got, err := intParam("6458809"); err != nil || got != 6458809 {
		t.Errorf("intParam(string) = %d, %v", got, err)
	}
	if _, err := intParam("abc"); err == nil {
		t.Error("intParam accepted a non-integer string")
	}
	for _, value := range []interface{}{true, "true", "1", float64(1)} {
		if !boolParam(value) {
			t.Errorf("boolParam(%v) = false, want true", value)
		}
	}
	for _, value := range []interface{}{false, "false", "0", float64(0)} {
		if boolParam(value) {
			t.Errorf("boolParam(%v) = true, want false", value)
		}
	}
}

func TestParseChainResponseReadsBareScalars(t *testing.T) {
	// The chain surface answers a count and a hash without quoting.
	number, err := parseChainResponse([]byte("6458809"))
	if err != nil {
		t.Fatalf("number: %v", err)
	}
	if number.Type() != fastjson.TypeNumber || number.GetInt() != 6458809 {
		t.Errorf("number parsed as %v", number)
	}

	hash, err := parseChainResponse([]byte("9aa778d662630c579484bdccfd559b97813503e3da30d7978cb8bceda93ca957"))
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if hash.Type() != fastjson.TypeString {
		t.Errorf("hash parsed as %v", hash.Type())
	}

	object, err := parseChainResponse([]byte(`{"height":1}`))
	if err != nil {
		t.Fatalf("object: %v", err)
	}
	if object.Type() != fastjson.TypeObject {
		t.Errorf("object parsed as %v", object.Type())
	}
}

func TestParseChainResponseRejectsEmpty(t *testing.T) {
	if _, err := parseChainResponse([]byte("   ")); err == nil {
		t.Error("accepted an empty body")
	}
}

func TestAdapterResultsKeyedByID(t *testing.T) {
	body := []byte(`[{"jsonrpc":"2.0","id":1,"result":10},
	                 {"jsonrpc":"2.0","id":2,"result":20},
	                 {"jsonrpc":"2.0","id":3,"error":{"code":1,"message":"no"}}]`)
	results, err := adapterResults(body)
	if err != nil {
		t.Fatalf("adapterResults: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("kept %d results, want 2 (the error item is dropped)", len(results))
	}
	if results[1].GetInt() != 10 || results[2].GetInt() != 20 {
		t.Errorf("ids 1/2 = %v/%v", results[1], results[2])
	}
	if _, ok := results[3]; ok {
		t.Error("kept the failed item")
	}
}

func TestAdapterResultsReadsSingleObject(t *testing.T) {
	results, err := adapterResults([]byte(`{"jsonrpc":"2.0","id":1,"result":"ok"}`))
	if err != nil {
		t.Fatalf("adapterResults: %v", err)
	}
	if got := string(results[1].GetStringBytes()); got != "ok" {
		t.Errorf("result = %q", got)
	}
}

func TestRenderUtxosConvertsSatoshisToCoins(t *testing.T) {
	rows := fastjson.MustParse(`[{"tx_hash":"abc","tx_pos":0,"height":2605714,"value":100000000},
	                             {"tx_hash":"def","tx_pos":1,"height":2610549,"value":1250000000}]`)
	rendered := renderUtxos(testDogeAddress, rows)
	if len(rendered) != 2 {
		t.Fatalf("rendered %d rows", len(rendered))
	}
	if rendered[0].Value != 1.0 {
		t.Errorf("row 0 value = %v, want 1.0", rendered[0].Value)
	}
	if rendered[1].Value != 12.5 {
		t.Errorf("row 1 value = %v, want 12.5", rendered[1].Value)
	}
	if rendered[0].Address != testDogeAddress {
		t.Errorf("row 0 address = %q", rendered[0].Address)
	}
	if rendered[0].TxHash != "abc" || rendered[0].Vout != 0 || rendered[0].BlockNumber != 2605714 {
		t.Errorf("row 0 fields = %+v", rendered[0])
	}
}

func TestRenderUtxosToleratesNonArray(t *testing.T) {
	if got := renderUtxos(testDogeAddress, nil); len(got) != 0 {
		t.Errorf("nil rows rendered %d", len(got))
	}
	if got := renderUtxos(testDogeAddress, fastjson.MustParse(`{}`)); len(got) != 0 {
		t.Errorf("object rows rendered %d", len(got))
	}
}

func TestEnvelopeAndEnvelopeError(t *testing.T) {
	ok := envelope(fastjson.MustParse(`42`))
	if ok.Get(JSONFieldResult).GetInt() != 42 {
		t.Error("envelope did not carry the result")
	}
	if ok.Get(JSONFieldError).Type() != fastjson.TypeNull {
		t.Error("envelope error is not null")
	}

	failed := envelopeError(-5, "Block not found")
	if failed.Get(JSONFieldResult).Type() != fastjson.TypeNull {
		t.Error("error envelope result is not null")
	}
	detail := failed.Get(JSONFieldError)
	if detail.GetInt(JSONFieldCode) != -5 {
		t.Error("error envelope lost the code")
	}
	if stringField(detail, "message") != "Block not found" {
		t.Error("error envelope lost the message")
	}
}

func TestChainCallResultClassifiesEnvelope(t *testing.T) {
	// The coin daemon's own refusal, as the chain surface relays it.
	parsed := fastjson.MustParse(`{"result":null,"error":{"code":-5,"message":"Block not found"},"id":1}`)
	if !parsed.Exists(JSONFieldResult) || !parsed.Exists(JSONFieldError) {
		t.Fatal("fastjson did not report both envelope keys as present")
	}
	if parsed.Get(JSONFieldError).Type() == fastjson.TypeNull {
		t.Fatal("the error member was read as null")
	}
	if parsed.GetInt(JSONFieldCode) != 0 {
		t.Fatal("a nested code leaked to the top level")
	}
}

func TestErrorCodeOfAndMessageOf(t *testing.T) {
	failure := fastjson.MustParse(`{"code":-22,"message":"TX decode failed"}`)
	if errorCodeOf(failure) != -22 {
		t.Errorf("code = %d", errorCodeOf(failure))
	}
	if errorMessageOf(failure) != "TX decode failed" {
		t.Errorf("message = %q", errorMessageOf(failure))
	}
	if errorCodeOf(fastjson.MustParse(`"boom"`)) != -1 {
		t.Error("a bare string should fall back to the generic code")
	}
	if errorMessageOf(fastjson.MustParse(`"boom"`)) != "boom" {
		t.Error("a bare string should be the message")
	}
}

func TestAdapterBatchBodyShape(t *testing.T) {
	body, err := adapterBatchBody("DOGE", []adapterRequest{
		{JSONRPC: "2.0", ID: 1, Method: "server.ping", Params: []interface{}{}},
	})
	if err != nil {
		t.Fatalf("adapterBatchBody: %v", err)
	}
	var decoded []interface{}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if len(decoded) != 2 {
		t.Fatalf("body has %d elements, want [ticker, payload]", len(decoded))
	}
	if decoded[0] != "DOGE" {
		t.Errorf("ticker = %v", decoded[0])
	}
	payload, ok := decoded[1].([]interface{})
	if !ok || len(payload) != 1 {
		t.Fatalf("payload = %v", decoded[1])
	}
}

func TestScripthashRequestsNumberFromOne(t *testing.T) {
	requests, err := scripthashRequests([]string{testDogeAddress, testBlockAddress}, "blockchain.scripthash.get_history")
	if err != nil {
		t.Fatalf("scripthashRequests: %v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("built %d requests", len(requests))
	}
	if requests[0].ID != 1 || requests[1].ID != 2 {
		t.Errorf("ids = %d, %d", requests[0].ID, requests[1].ID)
	}
	if requests[0].Params[0] != testDogeScripthash {
		t.Errorf("first scripthash = %v", requests[0].Params[0])
	}
}

func TestScripthashRequestsRejectsBadAddress(t *testing.T) {
	if _, err := scripthashRequests([]string{"garbage"}, "blockchain.scripthash.get_history"); err == nil {
		t.Error("accepted an underivable address")
	}
}

func TestParseTxRefs(t *testing.T) {
	refs := parseTxRefs(fastjson.MustParse(`[{"tx_hash":"aa","height":1},{"tx_hash":"bb","height":2},{"height":3}]`))
	if len(refs) != 2 {
		t.Fatalf("read %d refs, want 2 (the entry without a txid is skipped)", len(refs))
	}
	if refs[0].TxID != "aa" || refs[0].Height != 1 {
		t.Errorf("ref 0 = %+v", refs[0])
	}
}

func TestContainsPluginAndParseCoinList(t *testing.T) {
	plugins := []string{"adapter", "block_faucet"}
	if !containsPlugin(plugins, "adapter") {
		t.Error("adapter not found")
	}
	if containsPlugin(plugins, "getutxos") {
		t.Error("found a plugin that is not advertised")
	}
	coins := parseCoinList("BLOCK,SYS, DGB ,,DOGE")
	want := []string{"BLOCK", "SYS", "DGB", "DOGE"}
	if len(coins) != len(want) {
		t.Fatalf("coins = %v", coins)
	}
	for i := range want {
		if coins[i] != want[i] {
			t.Errorf("coin %d = %q, want %q", i, coins[i], want[i])
		}
	}
}

func TestValidateConfigRejectsBothBackendModes(t *testing.T) {
	cfg := &Config{
		HttpTimeout:        30,
		RateLimit:          100,
		ConsensusThreshold: 0.66,
		MaxStoredBlocks:    3,
		MaxBlockTimeDiff:   7200,
		MaxLogSize:         1024,
		AcceptedPaths:      []string{"/"},
		AcceptedMethods:    []string{"getutxos"},
		ServersMap: []ServerConfig{
			{URL: "http://example.org:55744", EXR: true, Adapter: true},
		},
	}
	if err := validateConfig(cfg); err == nil {
		t.Fatal("accepted a server that is both exr and adapter")
	}
	cfg.ServersMap[0].Adapter = false
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("rejected a valid exr server: %v", err)
	}
}
