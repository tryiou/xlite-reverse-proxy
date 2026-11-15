// adapter_history.go
// The wallet's own history classification, for the released xlite-daemon.
//
// The index answers one row per script change: {tx_hash, height}. The released
// client reads a wallet row per movement instead — address, amount, category,
// fee, the addresses that funded it — and only the wallet knows which scripts
// it owns, so the classification cannot live in the index.
//
// The rules are the ones the deployed history service used, so a migration
// changes no row:
//
//   - an owned output of a transaction the wallet did not fund is a receive;
//   - a foreign output funded by our inputs is a send capped by what we supplied;
//   - an own output the wallet funded is change, and produces no row;
//   - the fee is sum(vout) - sum(vin), attached once to the largest send;
//   - same-address send/receive pairs are netted;
//   - a pure self-transfer is a single send of 0 carrying the miner fee.

package main

import (
	"math"
	"sort"
	"strconv"

	"github.com/valyala/fastjson"
)

const (
	// minSpendsToCompare is the row count below which netting is skipped.
	minSpendsToCompare = 2
	// categorySend and categoryReceive are the two row categories the client reads.
	categorySend    = "send"
	categoryReceive = "receive"
)

// txRef is one index history entry: a transaction and the height it landed at.
type txRef struct {
	TxID   string
	Height int
}

// walletView is the address being read plus every script hash the wallet owns.
//
// Ownership is decided by script hash, never by address spelling: a node may
// report cashaddr while the wallet holds the legacy form, and both are the same
// script.
type walletView struct {
	address      string
	addressHashX string
	owned        map[string]bool
}

// historyContext is one transaction's classification state.
type historyContext struct {
	tx           *fastjson.Value
	height       int
	view         walletView
	transactions map[string]*fastjson.Value

	rowIDs map[string]bool
	rows   []historyRow

	totalForeignInput float64
	totalOwnInput     float64
	totalWalletInput  float64
	runningOwnInput   float64
	sending           bool
	walletInput       bool
	fees              float64

	biggestForeignAmount  float64
	biggestForeignAddress string

	// inputAddresses is every address that funded the transaction, in the order
	// the inputs appear. The client reads it as from_addresses on each row.
	inputAddresses []string
	seenInputs     map[string]bool

	// primaryFunder is the lowest address among the wallet's inputs; it owns the
	// self-transfer row so one transaction produces exactly one.
	primaryFunder string
}

// materialiseHistory renders one address's rows from its own history and the
// transaction bodies those entries name.
func materialiseHistory(
	address string,
	addressHashX string,
	owned map[string]bool,
	refs []txRef,
	transactions map[string]*fastjson.Value,
) []historyRow {
	if addressHashX == "" {
		return nil
	}
	view := walletView{address: address, addressHashX: addressHashX, owned: owned}

	rows := []historyRow{}
	processed := make(map[string]bool)
	for _, reference := range refs {
		if processed[reference.TxID] {
			continue
		}
		processed[reference.TxID] = true

		tx := transactions[reference.TxID]
		if tx == nil {
			continue
		}
		rows = append(rows, classify(tx, reference.Height, view, transactions)...)
	}
	return rows
}

func classify(
	tx *fastjson.Value,
	blockHeight int,
	view walletView,
	transactions map[string]*fastjson.Value,
) []historyRow {
	context := &historyContext{
		tx:           tx,
		height:       blockHeight,
		view:         view,
		transactions: transactions,
		rowIDs:       make(map[string]bool),
		seenInputs:   make(map[string]bool),
	}
	scanInputs(context)
	addForeignOutputs(context)
	addOwnOutputs(context)
	attachFee(context)
	consolidate(context)
	addSelfTransfer(context)
	return context.rows
}

// scanInputs sums what the transaction consumed, split into the address being
// read, the rest of the wallet, and everything else.
func scanInputs(context *historyContext) {
	for _, input := range arrayOf(context.tx, "vin") {
		if input.Type() != fastjson.TypeObject {
			continue
		}
		previous := previousOutput(input, context.transactions)
		if previous == nil {
			continue
		}
		previousHashX := outputHashX(previous)
		if previousHashX == "" {
			continue
		}
		amount := amountOf(previous)
		if previousHashX == context.view.addressHashX {
			context.totalOwnInput += amount
		} else {
			context.totalForeignInput += amount
		}
		if context.view.owned[previousHashX] {
			context.walletInput = true
			context.totalWalletInput += amount
			if funder := outputAddress(previous); funder != "" {
				context.recordWalletInput(funder)
			}
		}
		// Every funding address is recorded, owned or not, in the order the
		// inputs appear: the client reads from_addresses as the other side of
		// the movement.
		if funder := outputAddress(previous); funder != "" && !context.seenInputs[funder] {
			context.seenInputs[funder] = true
			context.inputAddresses = append(context.inputAddresses, funder)
		}
	}
	// The wallet, not the single address being read, is what funds a send: a
	// transaction may spend from several owned addresses and the row is
	// published once for the transaction, so capping per address would report
	// only that address's share and lose the rest of the debit.
	if context.totalOwnInput > 0 {
		context.runningOwnInput = context.totalWalletInput
	}
	context.sending = context.totalOwnInput > 0
	context.fees = (context.totalForeignInput + context.totalOwnInput) * -1
}

// addForeignOutputs emits a send per foreign output, capped by what we supplied.
func addForeignOutputs(context *historyContext) {
	for _, output := range arrayOf(context.tx, "vout") {
		if output.Type() != fastjson.TypeObject {
			continue
		}
		amount := amountOf(output)
		context.fees += amount

		outputAddress := outputAddress(output)
		if outputAddress == "" || context.view.owned[outputHashX(output)] {
			continue
		}
		if context.runningOwnInput <= math.SmallestNonzeroFloat64 {
			continue
		}
		if amount > context.biggestForeignAmount {
			context.biggestForeignAmount = amount
			context.biggestForeignAddress = outputAddress
		}
		adjusted := math.Min(context.runningOwnInput, amount)
		context.runningOwnInput -= adjusted
		context.addRow(outputAddress, -adjusted, categorySend, output)
	}
}

// addOwnOutputs emits a receive only for a transaction the wallet did not fund.
// An own output of a funded transaction is change: the send rows already carry
// the whole debit, so a receive for it would overstate the balance movement.
func addOwnOutputs(context *historyContext) {
	if context.walletInput {
		return
	}
	for _, output := range arrayOf(context.tx, "vout") {
		if output.Type() != fastjson.TypeObject {
			continue
		}
		if outputHashX(output) != context.view.addressHashX {
			continue
		}
		context.addRow(context.view.address, amountOf(output), categoryReceive, output)
	}
}

// attachFee puts the miner fee on the largest send, once.
func attachFee(context *historyContext) {
	if !context.sending || context.fees >= 0 {
		return
	}
	biggest := context.biggestForeignAddress
	if biggest == "" {
		return
	}
	for i := range context.rows {
		row := &context.rows[i]
		if row.Address == biggest && row.Category == categorySend {
			row.Fee = truncate(context.fees)
			return
		}
	}
}

// consolidate nets a send and a receive on the same address into one row.
func consolidate(context *historyContext) {
	if len(context.rows) < minSpendsToCompare {
		return
	}
	removed := make(map[int]bool)
	for i := range context.rows {
		if removed[i] {
			continue
		}
		send := firstOf(context.rows, removed, context.rows[i].Address, categorySend)
		receive := firstOf(context.rows, removed, context.rows[i].Address, categoryReceive)
		if send < 0 || receive < 0 {
			continue
		}
		if math.Abs(context.rows[send].Amount)-context.rows[receive].Amount > -math.SmallestNonzeroFloat64 {
			context.rows[send].Amount += context.rows[receive].Amount
			context.rows[send].Fee += context.rows[receive].Fee
			removed[receive] = true
		} else {
			context.rows[receive].Amount += context.rows[send].Amount
			context.rows[receive].Fee += context.rows[send].Fee
			removed[send] = true
		}
		if len(context.rows)-len(removed) < minSpendsToCompare {
			break
		}
	}
	kept := make([]historyRow, 0, len(context.rows))
	for i, row := range context.rows {
		if removed[i] {
			continue
		}
		if math.Abs(row.Amount) <= math.SmallestNonzeroFloat64 {
			continue
		}
		kept = append(kept, row)
	}
	context.rows = kept
}

// firstOf returns the index of the first unremoved row with the address and
// category, or -1.
func firstOf(rows []historyRow, removed map[int]bool, address, category string) int {
	for i := range rows {
		if removed[i] {
			continue
		}
		if rows[i].Address == address && rows[i].Category == category {
			return i
		}
	}
	return -1
}

// addSelfTransfer emits one send of zero carrying the fee for a transaction that
// only moved the wallet's own coins, so the rows account for the coins consumed
// without claiming any value left the wallet.
func addSelfTransfer(context *historyContext) {
	if !context.walletInput || context.biggestForeignAddress != "" {
		return // not a self-transfer: value went to someone else
	}
	if context.fees >= 0 || context.view.address != context.primaryFunder {
		return
	}
	largest := largestOwnOutput(context)
	if largest == nil {
		return
	}
	address := outputAddress(largest)
	if address == "" {
		return
	}
	context.addRow(address, 0.0, categorySend, largest)
	for i := range context.rows {
		if context.rows[i].Category == categorySend && context.rows[i].Address == address {
			context.rows[i].Fee = truncate(context.fees)
		}
	}
}

// largestOwnOutput is the wallet output holding the most value: the one a
// reader can follow on chain.
func largestOwnOutput(context *historyContext) *fastjson.Value {
	var largest *fastjson.Value
	best := -1.0
	for _, output := range arrayOf(context.tx, "vout") {
		if output.Type() != fastjson.TypeObject {
			continue
		}
		if !context.view.owned[outputHashX(output)] {
			continue
		}
		if amount := amountOf(output); amount > best {
			best = amount
			largest = output
		}
	}
	return largest
}

// addRow appends one row, deduplicated by (txid, vout, category).
func (c *historyContext) addRow(address string, amount float64, category string, output *fastjson.Value) {
	vout := intField(output, "n")
	txid := stringField(c.tx, "txid")
	rowID := txid + ":" + itoa(vout) + ":" + category
	if c.rowIDs[rowID] {
		return
	}
	c.rowIDs[rowID] = true

	blockTime := intField(c.tx, "blocktime")
	time := intField(c.tx, "time")
	if time == 0 {
		time = blockTime
	}
	c.rows = append(c.rows, historyRow{
		Address:       address,
		TxID:          txid,
		BlockHash:     stringField(c.tx, "blockhash"),
		Vout:          vout,
		Amount:        truncate(amount),
		Confirmations: intField(c.tx, "confirmations"),
		BlockTime:     blockTime,
		Time:          time,
		Category:      category,
		FromAddresses: c.inputAddresses,
	})
}

// recordWalletInput keeps the lowest address among the wallet's inputs.
func (c *historyContext) recordWalletInput(address string) {
	if c.primaryFunder == "" || address < c.primaryFunder {
		c.primaryFunder = address
	}
}

// previousOutput resolves the output an input spends, from its parent body.
func previousOutput(input *fastjson.Value, transactions map[string]*fastjson.Value) *fastjson.Value {
	parentTxID := stringField(input, "txid")
	if parentTxID == "" || trimZeros(parentTxID) == "" {
		return nil // coinbase-style input
	}
	parent := transactions[parentTxID]
	if parent == nil {
		return nil
	}
	position := intField(input, "vout")
	outputs := arrayOf(parent, "vout")
	if position < 0 || position >= len(outputs) {
		return nil
	}
	return outputs[position]
}

// arrayOf reads an array member, tolerating a missing one.
func arrayOf(value *fastjson.Value, name string) []*fastjson.Value {
	member := value.Get(name)
	if member == nil || member.Type() != fastjson.TypeArray {
		return nil
	}
	return member.GetArray()
}

// amountOf reads an output's value in whole coins.
func amountOf(output *fastjson.Value) float64 {
	return floatField(output, "value")
}

// truncate rounds to the ten decimals the deployed history service rendered,
// via the decimal rendering rather than a scale multiplication: a large amount
// times 1e10 leaves float64's exact-integer range and the rounding would drift.
func truncate(value float64) float64 {
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(value, 'f', 10, 64), 64)
	if err != nil {
		return value
	}
	return rounded
}

// trimZeros reports whether a txid is all zeros, i.e. a coinbase placeholder.
func trimZeros(text string) string {
	out := make([]rune, 0, len(text))
	for _, character := range text {
		if character != '0' {
			out = append(out, character)
		}
	}
	return string(out)
}

// itoa renders a small non-negative integer without pulling in strconv's error
// surface for a value that cannot fail.
func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	digits := make([]byte, 0, 12)
	for value > 0 {
		digits = append(digits, byte('0'+value%10))
		value /= 10
	}
	if negative {
		digits = append(digits, '-')
	}
	for i, j := 0, len(digits)-1; i < j; i, j = i+1, j-1 {
		digits[i], digits[j] = digits[j], digits[i]
	}
	return string(digits)
}

// sortHistoryRows orders rows by the time the client sorts on, then by txid, so
// the answer is stable across passes.
func sortHistoryRows(rows []historyRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Time != rows[j].Time {
			return rows[i].Time < rows[j].Time
		}
		return rows[i].TxID < rows[j].TxID
	})
}
