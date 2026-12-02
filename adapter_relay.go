// adapter_relay.go
// The relay half of the compatibility layer.
//
// The released xlite-daemon posts {"method","params":[TICKER, ...]} to the
// proxy and reads the answer with its own parser. A current service node does
// not speak that vocabulary: the chain answers bare results on
// /xr/<TICKER>/xrget*, and the index answers ElectrumX on /xrs/adapter. This
// file performs the per-method translation and renders the answer the client
// expects, without changing what the backend supplied.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/valyala/fastjson"
)

const (
	// historyRowCap is the row count the released client's history service
	// returned per address. The index reports every script change, so the cap
	// is applied here to keep the answer the same size it always was.
	historyRowCap = 100
	// txFetchBatch is how many transaction bodies one /xr call carries.
	txFetchBatch = 64
)

// serveAdapterRequest translates one legacy request into the calls a current
// service node answers, and renders the response the released client reads.
func serveAdapterRequest(server *Server, requestData *RequestData) (*fastjson.Value, error) {
	coin := requestData.Coin
	switch requestData.Method {
	case "getblockcount":
		return chainEnvelope(server, coin, "xrgetblockcount")

	case "getblockhash":
		height, err := paramAt(requestData, 1)
		if err != nil {
			return nil, err
		}
		return chainEnvelope(server, coin, "xrgetblockhash", height)

	case "getblock":
		hash, err := paramAt(requestData, 1)
		if err != nil {
			return nil, err
		}
		return chainEnvelope(server, coin, "xrgetblock", hash, 1)

	case "getrawmempool":
		verbose, err := paramAt(requestData, 1)
		if err != nil {
			return nil, err
		}
		return chainEnvelope(server, coin, "xrgetrawmempool", boolParam(verbose))

	case "sendrawtransaction":
		rawTx, err := paramAt(requestData, 1)
		if err != nil {
			return nil, err
		}
		return chainEnvelope(server, coin, "xrsendtransaction", rawTx)

	case "getrawtransaction", "gettransaction":
		txid, err := paramAt(requestData, 1)
		if err != nil {
			return nil, err
		}
		verbose := true
		if len(requestData.Params) > 2 {
			verbose = boolParam(requestData.Params[2])
		}
		return bridgeEnvelope(server, coin, "blockchain.transaction.get", txid, verbose)

	case "getutxos":
		return serveUtxos(server, requestData)

	case "gethistory":
		return serveHistory(server, requestData)

	default:
		return nil, fmt.Errorf("method %s has no adapter translation", requestData.Method)
	}
}

// paramAt reads a positional parameter, or fails when the client omitted it.
func paramAt(requestData *RequestData, index int) (interface{}, error) {
	if len(requestData.Params) <= index {
		return nil, fmt.Errorf("method %s needs parameter %d", requestData.Method, index)
	}
	return requestData.Params[index], nil
}

// chainEnvelope calls the chain surface and wraps the bare result in the
// {"result","error"} envelope the client reads.
func chainEnvelope(server *Server, coin, method string, arguments ...interface{}) (*fastjson.Value, error) {
	result, failure, err := chainCallResult(server, coin, method, arguments...)
	if err != nil {
		return nil, err
	}
	if failure != nil {
		return failure, nil
	}
	return envelope(result), nil
}

// chainCallResult performs one chain call and classifies its answer.
//
// The chain surface answers a bare result on success, its own JSON-RPC
// envelope when the coin daemon refused the call, and the proxy's {code,error}
// object when the proxy itself could not reach the coin. All three are read
// here so every caller sees one shape.
func chainCallResult(server *Server, coin, method string, arguments ...interface{}) (*fastjson.Value, *fastjson.Value, error) {
	body, err := chainCall(arguments...)
	if err != nil {
		return nil, nil, err
	}
	response, err := postBody(server, ChainPathPrefix+coin+"/"+method, body)
	if err != nil {
		return nil, nil, err
	}
	parsed, err := parseChainResponse(response)
	if err != nil {
		return nil, nil, err
	}
	if parsed.Type() != fastjson.TypeObject {
		return parsed, nil, nil
	}
	// The coin daemon's own refusal arrives as a JSON-RPC envelope. fastjson
	// reports a null member as absent, so the envelope is detected by the
	// presence of both keys rather than by a non-nil value.
	if parsed.Exists(JSONFieldResult) && parsed.Exists(JSONFieldError) {
		failure := parsed.Get(JSONFieldError)
		if failure != nil && failure.Type() != fastjson.TypeNull {
			return nil, envelopeError(errorCodeOf(failure), errorMessageOf(failure)), nil
		}
		return parsed.Get(JSONFieldResult), nil, nil
	}
	// The proxy's own failure arrives as {code,error}.
	if parsed.Exists(JSONFieldCode) {
		return nil, envelopeError(parsed.GetInt(JSONFieldCode), stringField(parsed, JSONFieldError)), nil
	}
	return parsed, nil, nil
}

// errorCodeOf reads a JSON-RPC error's code, defaulting to a generic failure.
func errorCodeOf(failure *fastjson.Value) int {
	if failure.Type() == fastjson.TypeObject {
		if code := failure.Get(JSONFieldCode); code != nil {
			return code.GetInt()
		}
	}
	return -1
}

// errorMessageOf reads a JSON-RPC error's message.
func errorMessageOf(failure *fastjson.Value) string {
	if failure.Type() == fastjson.TypeObject {
		return stringField(failure, "message")
	}
	if failure.Type() == fastjson.TypeString {
		return string(failure.GetStringBytes())
	}
	return "backend error"
}

// parseChainResponse reads a chain route's answer.
//
// The chain surface answers bare results: an object or array is JSON, while a
// count or a block hash is written as a bare scalar with no quoting. Both forms
// are read here so a caller sees one value either way.
func parseChainResponse(body []byte) (*fastjson.Value, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty response")
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return parseJSON(trimmed)
	}
	arena := &fastjson.Arena{}
	text := string(trimmed)
	if number, err := strconv.ParseInt(text, 10, 64); err == nil {
		return arena.NewNumberInt(int(number)), nil
	}
	return arena.NewString(strings.Trim(text, `"`)), nil
}

// bridgeEnvelope forwards one ElectrumX request through the index bridge and
// wraps the index's result in the client's envelope.
func bridgeEnvelope(server *Server, coin, method string, params ...interface{}) (*fastjson.Value, error) {
	request := adapterRequest{JSONRPC: "2.0", ID: 1, Method: method, Params: params}
	body, err := adapterBatchBody(coin, []adapterRequest{request})
	if err != nil {
		return nil, err
	}
	response, err := postBody(server, AdapterBridgePath, body)
	if err != nil {
		return nil, err
	}
	results, err := adapterResults(response)
	if err != nil {
		return nil, err
	}
	result, ok := results[1]
	if !ok {
		return envelopeError(-5, "no information available"), nil
	}
	return envelope(result), nil
}
func serveUtxos(server *Server, requestData *RequestData) (*fastjson.Value, error) {
	addresses, err := addressParams(requestData)
	if err != nil {
		return nil, err
	}
	requests, err := scripthashRequests(addresses, "blockchain.scripthash.listunspent")
	if err != nil {
		return nil, err
	}
	results, err := bridgeBatch(server, requestData.Coin, requests)
	if err != nil {
		return nil, err
	}

	rows := []utxoRow{}
	for index, address := range addresses {
		rows = append(rows, renderUtxos(address, results[index+1])...)
	}

	arena := &fastjson.Arena{}
	object := arena.NewObject()
	object.Set("utxos", rowsToValue(arena, rows))
	return object, nil
}

// serveHistory reads the wallet's history through the index, fetches the
// transaction bodies it names, and renders the wallet rows the client reads.
func serveHistory(server *Server, requestData *RequestData) (*fastjson.Value, error) {
	addresses, err := addressParams(requestData)
	if err != nil {
		return nil, err
	}
	requests, err := scripthashRequests(addresses, "blockchain.scripthash.get_history")
	if err != nil {
		return nil, err
	}
	results, err := bridgeBatch(server, requestData.Coin, requests)
	if err != nil {
		return nil, err
	}

	// The index answers one entry per script change; the wallet needs the
	// bodies to know what each movement means. The deployed history service
	// read the oldest hundred entries per address, so the cap is applied here,
	// before the bodies are fetched: reading the whole index would fetch
	// thousands of transactions to then discard most of them.
	perAddress := make([][]txRef, len(addresses))
	hashXByAddress := make([]string, len(addresses))
	needed := make(map[string]bool)
	for index, address := range addresses {
		hashX, err := addressToScripthash(address)
		if err != nil {
			return nil, err
		}
		hashXByAddress[index] = hashX

		refs := parseTxRefs(results[index+1])
		if len(refs) > historyRowCap {
			refs = refs[:historyRowCap]
		}
		perAddress[index] = refs
		for _, reference := range refs {
			needed[reference.TxID] = true
		}
	}

	transactions, err := fetchTransactions(server, requestData.Coin, needed)
	if err != nil {
		return nil, err
	}
	if err := fetchParents(server, requestData.Coin, transactions); err != nil {
		return nil, err
	}

	// Each address is classified against itself, not against the whole wallet.
	// The deployed history service answered one address per pass, so a transfer
	// between two of the wallet's own addresses is a send on the funding side
	// and a receive on the other — exactly what the released client reads.
	arena := &fastjson.Arena{}
	outer := arena.NewArray()
	for index, address := range addresses {
		owned := map[string]bool{hashXByAddress[index]: true}
		rows := materialiseHistory(address, hashXByAddress[index], owned, perAddress[index], transactions)
		outer.SetArrayItem(index, rowsToValue(arena, finaliseRows(rows)))
	}
	return outer, nil
}

// finaliseRows fills the fields the classification leaves to the render step.
func finaliseRows(rows []historyRow) []historyRow {
	sortHistoryRows(rows)
	for i := range rows {
		if rows[i].FromAddresses == nil {
			rows[i].FromAddresses = []string{}
		}
	}
	return rows
}

// addressParams reads the address list the client sends as the second parameter.
func addressParams(requestData *RequestData) ([]string, error) {
	if len(requestData.Params) < 2 {
		return nil, fmt.Errorf("method %s needs an address list", requestData.Method)
	}
	return parseStringList(requestData.Params[1])
}

// scripthashRequests builds one ElectrumX request per address, with ids that
// start at 1 so the answers can be matched back to the address list.
func scripthashRequests(addresses []string, method string) ([]adapterRequest, error) {
	requests := make([]adapterRequest, 0, len(addresses))
	for index, address := range addresses {
		hashX, err := addressToScripthash(address)
		if err != nil {
			return nil, err
		}
		requests = append(requests, adapterRequest{
			JSONRPC: "2.0",
			ID:      index + 1,
			Method:  method,
			Params:  []interface{}{hashX},
		})
	}
	return requests, nil
}

// bridgeBatch sends one batch through the index bridge and returns the results
// keyed by request id.
func bridgeBatch(server *Server, coin string, requests []adapterRequest) (map[int]*fastjson.Value, error) {
	body, err := adapterBatchBody(coin, requests)
	if err != nil {
		return nil, err
	}
	response, err := postBody(server, AdapterBridgePath, body)
	if err != nil {
		return nil, err
	}
	return adapterResults(response)
}

// parseTxRefs reads the index's history entries.
func parseTxRefs(value *fastjson.Value) []txRef {
	if value == nil || value.Type() != fastjson.TypeArray {
		return nil
	}
	refs := make([]txRef, 0, len(value.GetArray()))
	for _, entry := range value.GetArray() {
		if entry.Type() != fastjson.TypeObject {
			continue
		}
		txid := stringField(entry, "tx_hash")
		if txid == "" {
			continue
		}
		refs = append(refs, txRef{TxID: txid, Height: intField(entry, "height")})
	}
	return refs
}

// fetchTransactions reads the bodies of the given transactions, in chunks.
func fetchTransactions(server *Server, coin string, txids map[string]bool) (map[string]*fastjson.Value, error) {
	transactions := make(map[string]*fastjson.Value, len(txids))
	ordered := make([]string, 0, len(txids))
	for txid := range txids {
		ordered = append(ordered, txid)
	}
	for start := 0; start < len(ordered); start += txFetchBatch {
		end := start + txFetchBatch
		if end > len(ordered) {
			end = len(ordered)
		}
		if err := fetchTransactionChunk(server, coin, ordered[start:end], transactions); err != nil {
			return nil, err
		}
	}
	return transactions, nil
}

// fetchParents reads the bodies of every output the given transactions spend,
// because an input carries neither value nor script.
func fetchParents(server *Server, coin string, transactions map[string]*fastjson.Value) error {
	parents := make(map[string]bool)
	for _, tx := range transactions {
		for _, input := range arrayOf(tx, "vin") {
			parent := stringField(input, "txid")
			if parent == "" || trimZeros(parent) == "" {
				continue
			}
			if transactions[parent] == nil {
				parents[parent] = true
			}
		}
	}
	if len(parents) == 0 {
		return nil
	}
	ordered := make([]string, 0, len(parents))
	for txid := range parents {
		ordered = append(ordered, txid)
	}
	for start := 0; start < len(ordered); start += txFetchBatch {
		end := start + txFetchBatch
		if end > len(ordered) {
			end = len(ordered)
		}
		if err := fetchTransactionChunk(server, coin, ordered[start:end], transactions); err != nil {
			return err
		}
	}
	return nil
}

// fetchTransactionChunk reads one chunk of transaction bodies into the map.
func fetchTransactionChunk(server *Server, coin string, txids []string, into map[string]*fastjson.Value) error {
	arguments := make([]interface{}, 0, len(txids))
	for _, txid := range txids {
		arguments = append(arguments, txid)
	}
	body, err := chainCall(arguments...)
	if err != nil {
		return err
	}
	response, err := postBody(server, ChainPathPrefix+coin+"/xrgettransactions", body)
	if err != nil {
		return err
	}
	parsed, err := parseJSON(response)
	if err != nil {
		return err
	}
	if parsed.Type() != fastjson.TypeArray {
		return fmt.Errorf("xrgettransactions answered %s, not an array", parsed.Type().String())
	}
	for _, tx := range parsed.GetArray() {
		if tx.Type() != fastjson.TypeObject {
			continue
		}
		txid := stringField(tx, "txid")
		if txid == "" {
			continue
		}
		into[txid] = tx
	}
	return nil
}

// rowsToValue renders the row slice as a JSON array.
func rowsToValue(arena *fastjson.Arena, rows interface{}) *fastjson.Value {
	encoded, err := json.Marshal(rows)
	if err != nil {
		return arena.NewArray()
	}
	value, err := fastjson.ParseBytes(encoded)
	if err != nil {
		return arena.NewArray()
	}
	return value
}

// postBody posts a JSON body to one of the service node's routes and returns
// the response body.
func postBody(server *Server, path string, body []byte) ([]byte, error) {
	client := globalConfig.GetClient()
	if client == nil {
		return nil, fmt.Errorf("HTTP client not initialized")
	}
	request, err := http.NewRequest(http.MethodPost, server.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request for %s: %w", path, err)
	}
	request.Header.Set(HeaderContentType, ContentTypeJSON)

	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", path, err)
	}
	defer closeQuietly(response.Body)

	if response.StatusCode != HTTPStatusOK {
		return nil, checkBackendResponse(response, server.id, "call "+path)
	}
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", path, err)
	}
	return payload, nil
}
