// adapter_shim.go
// The compatibility layer for the released xlite-daemon.
//
// The released client speaks one vocabulary: GET /height and GET /fees for the
// whole wallet, and POST / with {"method","params":[TICKER, ...]} for the 13
// legacy method names. A current service node speaks a different one: the
// ElectrumX index over /xrs/adapter (ticker-scoped, scripthash-based) and the
// chain over /xr/<TICKER>/xrget* (bare results).
//
// This file owns the translation between the two. It never reshapes what the
// index answers beyond what the released client's own parser reads, and it
// never invents a value the backend did not supply.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/valyala/fastjson"
)

// base58Alphabet is the Bitcoin Base58 alphabet, shared by every coin the
// released client serves.
const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// p2pkhPrefix and p2pkhSuffix bracket the 20-byte hash160 of a pay-to-public-key-hash
// output. The scripthash is derived from the script, so the address's version
// byte never enters the computation and no per-coin table is needed.
var (
	p2pkhPrefix = []byte{0x76, 0xa9, 0x14}
	p2pkhSuffix = []byte{0x88, 0xac}
)

// addressToScripthash converts a Base58Check address to the ElectrumX wire
// scripthash: sha256(scriptPubKey), reversed, hex.
//
// The version byte is dropped, not interpreted: a P2PKH script is the same
// three-prefix / twenty-byte / one-suffix shape on every coin, so a wrong or
// unknown prefix cannot change the answer.
func addressToScripthash(address string) (string, error) {
	payload, err := base58CheckDecode(address)
	if err != nil {
		return "", err
	}
	if len(payload) != 21 {
		return "", fmt.Errorf("address %q is not a 21-byte P2PKH payload", address)
	}
	script := make([]byte, 0, 25)
	script = append(script, p2pkhPrefix...)
	script = append(script, payload[1:]...)
	script = append(script, p2pkhSuffix...)

	return scriptToScripthash(script)
}

// scriptToScripthash converts a scriptPubKey to the ElectrumX wire scripthash:
// sha256(script), reversed, hex.
func scriptToScripthash(script []byte) (string, error) {
	if len(script) == 0 {
		return "", fmt.Errorf("empty script")
	}
	sum := sha256.Sum256(script)
	reversed := sum[:]
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	return hex.EncodeToString(reversed), nil
}

// scriptHexToScripthash converts a scriptPubKey hex string to its scripthash.
func scriptHexToScripthash(scriptHex string) (string, error) {
	script, err := hex.DecodeString(scriptHex)
	if err != nil {
		return "", fmt.Errorf("scriptPubKey is not hex: %w", err)
	}
	return scriptToScripthash(script)
}

// outputAddress reads the address a transaction output pays, in the daemon's
// own spelling. A coin that reports cashaddr still answers here; the address is
// only ever compared with the wallet's own list, never re-encoded.
func outputAddress(output *fastjson.Value) string {
	script := output.Get("scriptPubKey")
	if script == nil || script.Type() != fastjson.TypeObject {
		return ""
	}
	if addresses := script.Get("addresses"); addresses != nil && addresses.Type() == fastjson.TypeArray {
		items := addresses.GetArray()
		if len(items) > 0 && items[0].Type() == fastjson.TypeString {
			return string(items[0].GetStringBytes())
		}
	}
	if address := script.Get("address"); address != nil && address.Type() == fastjson.TypeString {
		return string(address.GetStringBytes())
	}
	return ""
}

// outputHashX reads an output's scripthash, preferring the script itself so a
// spelling difference between the node and the wallet cannot split one script
// into two.
func outputHashX(output *fastjson.Value) string {
	script := output.Get("scriptPubKey")
	if script == nil || script.Type() != fastjson.TypeObject {
		return ""
	}
	if hexValue := script.Get("hex"); hexValue != nil && hexValue.Type() == fastjson.TypeString {
		if hashX, err := scriptHexToScripthash(string(hexValue.GetStringBytes())); err == nil {
			return hashX
		}
	}
	if address := outputAddress(output); address != "" {
		if hashX, err := addressToScripthash(address); err == nil {
			return hashX
		}
	}
	return ""
}

// base58CheckDecode decodes a Base58Check string and verifies its checksum,
// returning the version byte plus payload without the trailing 4 checksum bytes.
func base58CheckDecode(text string) ([]byte, error) {
	raw, err := base58Decode(text)
	if err != nil {
		return nil, err
	}
	if len(raw) < 5 {
		return nil, fmt.Errorf("address %q is too short", text)
	}
	body, checksum := raw[:len(raw)-4], raw[len(raw)-4:]
	sum := sha256.Sum256(body)
	sum = sha256.Sum256(sum[:])
	for i := 0; i < 4; i++ {
		if checksum[i] != sum[i] {
			return nil, fmt.Errorf("address %q has a bad checksum", text)
		}
	}
	return body, nil
}

// base58Decode decodes a Base58 string to bytes, preserving leading zeros.
func base58Decode(text string) ([]byte, error) {
	if text == "" {
		return nil, fmt.Errorf("empty base58 string")
	}
	number := new(bigInt)
	for _, character := range text {
		index := strings.IndexRune(base58Alphabet, character)
		if index < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", character)
		}
		number.mulSmall(58)
		number.addSmall(index)
	}
	decoded := number.bytes()
	leading := 0
	for leading < len(text) && text[leading] == '1' {
		leading++
	}
	if leading == 0 {
		return decoded, nil
	}
	return append(make([]byte, leading), decoded...), nil
}

// bigInt is the smallest arbitrary-precision unsigned integer this file needs.
// It exists so the proxy carries no dependency for one base58 decode; the
// operations are schoolbook and the inputs are at most a few dozen bytes.
type bigInt struct {
	words []uint32 // little-endian base 2^32
}

func (b *bigInt) mulSmall(factor uint32) {
	carry := uint64(0)
	for i, word := range b.words {
		product := uint64(word)*uint64(factor) + carry
		b.words[i] = uint32(product)
		carry = product >> 32
	}
	for carry > 0 {
		b.words = append(b.words, uint32(carry))
		carry >>= 32
	}
}

func (b *bigInt) addSmall(addend int) {
	carry := uint64(addend)
	for i := 0; carry > 0; i++ {
		if i == len(b.words) {
			b.words = append(b.words, 0)
		}
		sum := uint64(b.words[i]) + carry
		b.words[i] = uint32(sum)
		carry = sum >> 32
	}
}

func (b *bigInt) bytes() []byte {
	if len(b.words) == 0 {
		return nil
	}
	out := make([]byte, 0, len(b.words)*4)
	for i := len(b.words) - 1; i >= 0; i-- {
		word := b.words[i]
		out = append(out, byte(word>>24), byte(word>>16), byte(word>>8), byte(word))
	}
	trimmed := 0
	for trimmed < len(out)-1 && out[trimmed] == 0 {
		trimmed++
	}
	return out[trimmed:]
}

// adapterRequest is one ElectrumX request as it crosses the bridge.
type adapterRequest struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      int           `json:"id"`
	Method  string        `json:"method"`
	Params  []interface{} `json:"params"`
}

// adapterBatchBody renders the bridge body for one ticker: [TICKER, [request...]].
func adapterBatchBody(ticker string, requests []adapterRequest) ([]byte, error) {
	body, err := json.Marshal([]interface{}{ticker, requests})
	if err != nil {
		return nil, fmt.Errorf("marshal adapter batch: %w", err)
	}
	return body, nil
}

// adapterResults reads the bridge answer for a batch, keyed by request id.
// The bridge returns the index's own response(s): one object for a single
// request, an array for a batch. An item that failed is absent from the map.
func adapterResults(body []byte) (map[int]*fastjson.Value, error) {
	parsed, err := parseJSON(body)
	if err != nil {
		return nil, err
	}
	results := make(map[int]*fastjson.Value)
	items := []*fastjson.Value{parsed}
	if parsed.Type() == fastjson.TypeArray {
		items = parsed.GetArray()
	}
	for _, item := range items {
		if item == nil || item.Type() != fastjson.TypeObject {
			continue
		}
		id := item.GetInt("id")
		if item.Get("error") != nil && item.Get("error").Type() != fastjson.TypeNull {
			continue
		}
		result := item.Get("result")
		if result == nil {
			continue
		}
		results[id] = result
	}
	return results, nil
}

// chainCall renders the bare arguments array a /xr/<TICKER>/xrget* call takes.
func chainCall(arguments ...interface{}) ([]byte, error) {
	body, err := json.Marshal(arguments)
	if err != nil {
		return nil, fmt.Errorf("marshal chain arguments: %w", err)
	}
	return body, nil
}

// envelope wraps a bare chain result in the {"result","error"} shape the
// released client's parser reads.
func envelope(result *fastjson.Value) *fastjson.Value {
	arena := &fastjson.Arena{}
	object := arena.NewObject()
	object.Set(JSONFieldResult, result)
	object.Set(JSONFieldError, arena.NewNull())
	return object
}

// envelopeError renders a failed call in the same envelope, with the error
// object the client checks for.
func envelopeError(code int, message string) *fastjson.Value {
	arena := &fastjson.Arena{}
	object := arena.NewObject()
	object.Set(JSONFieldResult, arena.NewNull())
	detail := arena.NewObject()
	detail.Set(JSONFieldCode, arena.NewNumberInt(code))
	detail.Set("message", arena.NewString(message))
	object.Set(JSONFieldError, detail)
	return object
}

// parseStringList reads the address list the released client sends as the
// second parameter. The client serialises it as a JSON string, so both the
// string and the already-decoded array are accepted.
func parseStringList(value interface{}) ([]string, error) {
	switch typed := value.(type) {
	case []interface{}:
		return toStringList(typed)
	case string:
		var decoded []interface{}
		if err := json.Unmarshal([]byte(typed), &decoded); err != nil {
			return nil, fmt.Errorf("address list is not JSON: %w", err)
		}
		return toStringList(decoded)
	default:
		return nil, fmt.Errorf("address list has unsupported type %T", value)
	}
}

func toStringList(values []interface{}) ([]string, error) {
	out := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("address list holds a non-string element %T", value)
		}
		out = append(out, text)
	}
	return out, nil
}

// intParam reads an integer parameter that may arrive as a number or a string,
// because the released client sends some of them stringified.
func intParam(value interface{}) (int, error) {
	switch typed := value.(type) {
	case float64:
		return int(typed), nil
	case int:
		return typed, nil
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err != nil {
			return 0, fmt.Errorf("parameter %q is not an integer", typed)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("parameter has unsupported type %T", value)
	}
}

// boolParam reads a boolean parameter that may arrive as a bool or the strings
// the released client uses ("true", "1").
func boolParam(value interface{}) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case float64:
		return typed != 0
	case string:
		trimmed := strings.TrimSpace(strings.ToLower(typed))
		return trimmed != "" && trimmed != "0" && trimmed != "false"
	default:
		return false
	}
}

// utxoRow is one unspent output in the shape the released client reads:
// txhash, vout, value, address, block_number.
type utxoRow struct {
	TxHash      string  `json:"txhash"`
	Vout        int     `json:"vout"`
	Value       float64 `json:"value"`
	Address     string  `json:"address"`
	BlockNumber int     `json:"block_number"`
}

// renderUtxos converts the index's scripthash.listunspent rows into the
// client's rows. The index answers {tx_hash, tx_pos, height, value} in
// satoshis; the client wants whole coins and the address it asked about.
func renderUtxos(address string, rows *fastjson.Value) []utxoRow {
	out := []utxoRow{}
	if rows == nil || rows.Type() != fastjson.TypeArray {
		return out
	}
	for _, row := range rows.GetArray() {
		if row.Type() != fastjson.TypeObject {
			continue
		}
		out = append(out, utxoRow{
			TxHash:      stringField(row, "tx_hash"),
			Vout:        intField(row, "tx_pos"),
			Value:       float64(intField(row, "value")) / 1e8,
			Address:     address,
			BlockNumber: intField(row, "height"),
		})
	}
	return out
}

// historyRow is one transaction row in the shape the released client reads.
type historyRow struct {
	Address   string  `json:"address"`
	TxID      string  `json:"txid"`
	BlockHash string  `json:"blockhash"`
	Vout      int     `json:"vout"`
	Amount    float64 `json:"amount"`
	// Confirmations is filled per address when the rows are rendered, because
	// the client computes it against the tip it currently holds.
	Confirmations int     `json:"confirmations"`
	BlockTime     int     `json:"blocktime"`
	Time          int     `json:"time"`
	Category      string  `json:"category"`
	Fee           float64 `json:"fee"`
	// FromAddresses is the other side of the movement: the foreign addresses
	// that funded a receive, or the wallet addresses that funded a send.
	FromAddresses []string `json:"from_addresses"`
}

// stringField reads a string member, tolerating a missing one.
func stringField(value *fastjson.Value, name string) string {
	member := value.Get(name)
	if member == nil || member.Type() != fastjson.TypeString {
		return ""
	}
	return string(member.GetStringBytes())
}

// intField reads an integer member, tolerating a missing or non-numeric one.
func intField(value *fastjson.Value, name string) int {
	member := value.Get(name)
	if member == nil {
		return 0
	}
	parsed, err := member.Int()
	if err != nil {
		return 0
	}
	return parsed
}

// floatField reads a numeric member, tolerating a missing or non-numeric one.
func floatField(value *fastjson.Value, name string) float64 {
	member := value.Get(name)
	if member == nil {
		return 0
	}
	parsed, err := member.Float64()
	if err != nil {
		return 0
	}
	return parsed
}
