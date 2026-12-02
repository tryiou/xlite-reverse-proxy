// Package main contains the logic for the xlite-reverse-proxy.
// This file, servers.go, is responsible for managing the list of backend servers,
// performing health checks, and calculating consensus on the data they provide.
// This includes consensus on block heights, transaction fees, and block hashes
// to ensure the data served by the proxy is reliable and consistent.

package main

import (
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fastjson"
)

// AddServer adds a new server to the list of servers managed by the proxy.
// It assigns a unique ID to the server and initializes its data structures.
// This function is safe for concurrent use.
func (servers *Servers) AddServer(s *Server) int {
	locks.servers.Lock()
	defer locks.servers.Unlock()

	locks.urlToID.Lock()
	defer locks.urlToID.Unlock()

	if servers.Slice == nil {
		servers.Slice = []*Server{}
	}
	// Create URL-ID map if needed
	if servers.urlToID == nil {
		servers.urlToID = make(map[string]int)
	}

	// Check if URL exists in map and assign stored ID
	if id, exists := servers.urlToID[s.url]; exists {
		s.id = id
	} else {
		// New server: find next available ID
		maxID := 0
		for _, server := range servers.Slice {
			if server.id > maxID {
				maxID = server.id
			}
		}
		s.id = maxID + 1
		servers.urlToID[s.url] = s.id
	}

	servers.Slice = append(servers.Slice, s)
	s.getfees = getDefaultJSONResponse()
	s.getheights = getDefaultJSONResponse()
	s.coinsMap = make(map[string]Coin)
	s.hashesStorage = make(map[string]map[int]string)
	return s.id
}

// RemoveServer removes a server from the list of managed servers.
// This function is safe for concurrent use.
func (servers *Servers) RemoveServer(server *Server) {
	locks.servers.Lock()
	defer locks.servers.Unlock()

	locks.urlToID.Lock()
	defer locks.urlToID.Unlock()

	for i, srv := range servers.Slice {
		if srv == server {
			servers.Slice = append(servers.Slice[:i], servers.Slice[i+1:]...)

			// Remove URL from map to allow new ID assignment.
			delete(servers.urlToID, server.url)

			break
		}
	}
}

// GetServerByID retrieves a server by its unique ID.
// It returns the server and a boolean indicating if the server was found.
func (servers *Servers) GetServerByID(id int) (Server, bool) {
	for _, server := range servers.Slice {
		if server.id == id {
			return *server, true
		}
	}
	return Server{}, false
}

// GetServerByURL retrieves a server by its URL.
// It returns the server and a boolean indicating if the server was found.
func (servers *Servers) GetServerByURL(url string) (*Server, bool) {
	for _, server := range servers.Slice {
		if server.url == url {
			return server, true
		}
	}
	return nil, false
}

// UpdateGlobalFees calculates the consensus for transaction fees across all healthy servers.
// The result is stored in `servers.GlobalFees` and used to serve cached fee requests.
func (servers *Servers) UpdateGlobalFees() {
	feeCountsPerCoin := make(map[string]map[string]int)

	for _, server := range servers.Slice {
		for coin, coinObj := range server.coinsMap {
			//fmt.Println(reflect.TypeOf(coinObj.fee), coinObj.fee)
			if coinObj.fee == 0 {
				continue
			}
			valueTruncated := math.Floor(coinObj.fee*1e8) / 1e8
			valueStr := strconv.FormatFloat(valueTruncated, 'f', -1, 64)
			coinFeeIdentifier := coin + ":" + valueStr
			if _, ok := feeCountsPerCoin[coin]; !ok {
				feeCountsPerCoin[coin] = make(map[string]int)
			}
			feeCountsPerCoin[coin][coinFeeIdentifier]++
		}
	}
	consensusFees := calculateConsensusFees(feeCountsPerCoin)
	servers.GlobalFees = consensusFees
}

func (s *Server) updateCoinWithNewBlock(coinStr string, heightInt int, coinMap *Coin) (blockHash string, timeDiff float64, cached bool) {
	getBlockHash, err := s.server_GetBlockHash(coinStr, heightInt)
	if err != nil {
		logPrefixed(fmt.Sprintf(LogPrefixServer, s.id), "_Failed to get block hash for %s at height %d: %v", coinStr, heightInt, err)
		coinMap.getBlockHash = ""
		coinMap.timeDiff = InvalidTimeDiffValue
		return "", 0, false
	}

	if getBlockHash == "" {
		logPrefixed(fmt.Sprintf(LogPrefixServer, s.id), "_Empty block hash for %s at height %d", coinStr, heightInt)
		coinMap.getBlockHash = ""
		coinMap.timeDiff = InvalidTimeDiffValue
		return "", 0, false
	}

	// Use BlockCacheService to retrieve or fetch block data
	cacheService := &BlockCacheService{}
	blockData, cached, err := cacheService.GetOrFetch(s, coinStr, getBlockHash, heightInt)
	if err != nil {
		logPrefixed(fmt.Sprintf(LogPrefixServer, s.id), " Couldn't fetch block data for %s: %s: %v", coinStr, getBlockHash, err)
		coinMap.getBlockHash = ""
		coinMap.timeDiff = InvalidTimeDiffValue
		return "", 0, false
	}

	// Update coin with new block data
	coinMap.getBlockHash = blockData.BlockHash
	valid := true
	if blockData.timeDiff < float64(globalConfig.GetConfig().MaxBlockTimeDiff) {
		coinMap.timeDiff = blockData.timeDiff
	} else {
		coinMap.timeDiff = InvalidTimeDiffValue
		valid = false
	}

	if valid {
		return blockData.BlockHash, blockData.timeDiff, cached
	}
	return blockData.BlockHash, InvalidTimeDiffValue, cached
}

// updateCoinData updates the coin map for a single server.
// It fetches block hashes for new block heights, calculates block time differences,
// and caches relevant block data. It also populates fee information.
func (s *Server) updateCoinData() error {
	heightsObj := s.getheights.Get("result")
	if heightsObj == nil || heightsObj.Type() != fastjson.TypeObject {
		s.coinsMap = make(map[string]Coin)
		return nil
	}

	obj, err := heightsObj.Object()
	if err != nil {
		logPrefixed(fmt.Sprintf(LogPrefixServerHeights, s.id), ", error with heights object: %v", err)
		s.coinsMap = make(map[string]Coin)
		return err
	}

	obj.Visit(func(coin []byte, height *fastjson.Value) {
		coinStr := string(coin)
		heightInt := -1
		if height.String() != JSONNullString {
			var err error
			heightInt, err = height.Int()
			if err != nil {
				logPrefixed(fmt.Sprintf(LogPrefixServer, s.id), " updateCoinData: error parsing height for coin %s: %v", coinStr, err)
				heightInt = InvalidHeightValue
			}
		}

		coinMap := s.coinsMap[coinStr]
		if coinMap.getBlockCount != heightInt {
			coinMap.getBlockCount = heightInt
			if heightInt > 0 {
				blockHash, timeDiff, cached := s.updateCoinWithNewBlock(coinStr, heightInt, &coinMap)
				if blockHash != "" {
					if s.hashesStorage[coinStr] == nil {
						s.hashesStorage[coinStr] = make(map[int]string)
					}
					s.hashesStorage[coinStr][heightInt] = blockHash
					logPrefixed(fmt.Sprintf(LogPrefixServer, s.id),
						" New_Block %-5s | height: %9d | hash: %-25.25s... | timediff: %9.2fs | cached: %t",
						coinStr, heightInt, blockHash, timeDiff, cached)
				}
			} else {
				coinMap.getBlockHash = ""
				coinMap.timeDiff = InvalidTimeDiffValue
			}
			s.coinsMap[coinStr] = coinMap
		}
	})

	// Update fee information
	feesObj := s.getfees.Get("result")
	if feesObj != nil && feesObj.Type() == fastjson.TypeObject {
		obj, err := feesObj.Object()
		if err != nil {
			logPrefixed(fmt.Sprintf(LogPrefixServer, s.id), " updateCoinData: error with fees object: %v", err)
			return err
		}
		obj.Visit(func(coin []byte, fee *fastjson.Value) {
			coinStr := string(coin)
			if fee != nil && fee.Type() == fastjson.TypeNumber {
				feeFloat, err := fee.Float64()
				if err == nil {
					coinMap := s.coinsMap[coinStr]
					coinMap.fee = feeFloat
					s.coinsMap[coinStr] = coinMap
				}
			}
		})
		s.pruneHashStorage()
	}
	return nil
}

// updateCoinDataForAllServers iterates through all servers and updates their
// respective coin data, including block counts, block hashes, and fees.
func (servers *Servers) updateCoinDataForAllServers() {
	for _, server := range servers.Slice {
		if err := server.updateCoinData(); err != nil {
			logPrefixed(fmt.Sprintf(LogPrefixServerError, server.id), " failed to update coin data: %v", err)
		}
	}
}

// UpdateGlobalHeights calculates the consensus for block heights across all healthy servers.
// It determines the most common block height for each coin and identifies which servers
// are in consensus. The results are stored in `servers.GlobalHeights` and `servers.GlobalCoinServerIDs`.
func (servers *Servers) UpdateGlobalHeights() {
	// 1. Build a map of heights for each coin from all servers.
	heightsMap, err := buildCoinHeightsMap(servers)
	if err != nil {
		logPrefixed(LogPrefixServers, " error extracting results: %v", err)
		servers.GlobalHeights = getDefaultJSONResponse()
		servers.GlobalCoinServerIDs = getEmptyJSONResponse()
		return
	}

	// 2. Compute the most common height range for each coin.
	mostCommonHeightsRanges := computeMostCommonHeightRanges(heightsMap)

	// 3. Calculate the consensus ratio for each coin's height.
	ratioMap := calculateRatio(heightsMap, mostCommonHeightsRanges)

	// 4. Find servers that are within the consensus height range.
	commonHeightServers := findServersInConsensusHeightRange(servers, mostCommonHeightsRanges, ratioMap)

	// 5. Create the JSON response for servers in consensus.
	commonHeightServersJSON, err := createCommonHeightServersJSON(commonHeightServers)
	if err != nil {
		logPrefixed(LogPrefixError, " creating JSON for common height servers: %v", err)
		servers.GlobalHeights = getDefaultJSONResponse()
		servers.GlobalCoinServerIDs = getEmptyJSONResponse()
		return
	}

	// 6. Create the global heights JSON response.
	globalHeightsJSON, err := createGlobalHeightsJSON(mostCommonHeightsRanges)
	if err != nil {
		logPrefixed(LogPrefixError, " creating JSON for GGet heights: %v", err)
		servers.GlobalHeights = getDefaultJSONResponse()
		servers.GlobalCoinServerIDs = getEmptyJSONResponse()
		return
	}
	servers.GlobalHeights = globalHeightsJSON

	// 7. Sort the coin server IDs map alphabetically by coin.
	sortedGlobalCoinServerIDsJSON, err := sortGlobalCoinServerIDs(commonHeightServersJSON)
	if err != nil {
		logPrefixed(LogPrefixServers, " error sorting coins map: %v", err)
		servers.GlobalCoinServerIDs = getEmptyJSONResponse()
	}
	servers.GlobalCoinServerIDs = sortedGlobalCoinServerIDsJSON

	// 9. Find and remove servers with non-consensus block hashes.
	nonConsensusServersMap := FindServersFailingHashConsensus(servers)
	if len(nonConsensusServersMap) > 0 {
		logPrefixed(LogPrefixServers, " nonConsensusServersMap = %v", nonConsensusServersMap)
		servers.removeNonConsensusServersFromGlobalList(nonConsensusServersMap)
	}
}

// RemoveServerFromGlobalCoinList removes a specific server ID from a coin's list of valid servers.
// This is typically called when a server fails a health check or request.
func (servers *Servers) RemoveServerFromGlobalCoinList(coin string, id int) {
	locks.consensus.Lock()
	defer locks.consensus.Unlock()

	if servers.GlobalCoinServerIDs == nil {
		return
	}
	coinInfo := servers.GlobalCoinServerIDs.Get(coin)
	if coinInfo == nil {
		return
	}
	ids := coinInfo.Get("ids")
	if ids == nil || ids.Type() != fastjson.TypeArray {
		return
	}

	idsArray := ids.GetArray()
	newIdsValues := make([]*fastjson.Value, 0, len(idsArray))
	var updatedIDsForLog []int
	idFound := false

	for _, idValue := range idsArray {
		serverID, _ := idValue.Int()
		if serverID != id {
			newIdsValues = append(newIdsValues, idValue)
			updatedIDsForLog = append(updatedIDsForLog, serverID)
		} else {
			idFound = true
		}
	}

	if !idFound {
		return // ID was not in the list.
	}

	// Create a new fastjson.Array with the updated IDs.
	newArrayValue := fastjson.MustParse("[]")
	for i, v := range newIdsValues {
		newArrayValue.SetArrayItem(i, v)
	}

	// Update the "ids" field in coinInfo.
	coinInfo.Set("ids", newArrayValue)
	logPrefixed(LogPrefixServers, " Removed ID %d from coin '%s' IDs: %v", id, coin, updatedIDsForLog)
}

// removeNonConsensusServersFromGlobalList removes server IDs from the global list for a given coin
// if they are part of a non-consensus group. It also cleans up the coin data from the affected servers.
func (servers *Servers) removeNonConsensusServersFromGlobalList(nonConsensusMap map[string][]int) {
	locks.consensus.Lock()
	defer locks.consensus.Unlock()

	gCoinsIDs := servers.GlobalCoinServerIDs
	for coin, serverIDs := range nonConsensusMap {
		coinInfo := gCoinsIDs.Get(coin)
		if coinInfo != nil {
			ids := coinInfo.Get("ids")
			if ids != nil && ids.Type() == fastjson.TypeArray {
				updatedIDs := make([]*fastjson.Value, 0)
				idsArray := ids.GetArray()
				for _, idValue := range idsArray {
					serverID, _ := idValue.Int()
					if !slices.Contains(serverIDs, serverID) {
						updatedIDs = append(updatedIDs, idValue)
					}
				}

				// Create a new fastjson.Array with the updated IDs.
				newIDsValue := fastjson.MustParse("[]")
				for i, v := range updatedIDs {
					newIDsValue.SetArrayItem(i, v)
				}

				coinInfo.Set("ids", newIDsValue)
				logPrefixed(LogPrefixServers, " Updated 'ids' array for coin: %s %v", coin, newIDsValue)

				// Delete the non-consensus coin(s) from each affected server's coinMap.
				// This operation doesn't need the servers lock since we're only modifying individual server data
				for _, serverID := range serverIDs {
					if server, exists := servers.GetServerByID(serverID); exists {
						logPrefixed(fmt.Sprintf(LogPrefixServerError, server.id), " Removing %s from coinMap", coin)
						delete(server.coinsMap, coin)
					}
				}
			}
		}
	}
}

// GetServerCountForCoin returns the number of servers configured for a coin.
// Returns 0 if the coin is not found or has no servers.
func (servers *Servers) GetServerCountForCoin(coin string) int {
	coinObj := servers.GlobalCoinServerIDs.GetObject(coin)
	if coinObj == nil {
		return 0
	}
	idsArray := coinObj.Get("ids")
	if idsArray == nil {
		return 0
	}
	return len(idsArray.GetArray())
}

// GetRandomValidServerID selects a random, healthy server for a given coin from the list of
// servers that are in consensus. Optional excludeServerID(s) are filtered out before
// selection — used by the 429 retry logic to avoid re-picking a server that just
// exhausted its backoff budget.
func (servers *Servers) GetRandomValidServerID(coin string, excludeServerID ...int) (int, error) {
	coinObj := servers.GlobalCoinServerIDs.GetObject(coin)
	if coinObj == nil {
		return -1, fmt.Errorf("%w: %s", ErrCoinNotFound, coin)
	}
	coinArrayValue := coinObj.Get("ids")
	if coinArrayValue == nil {
		return -1, fmt.Errorf("%w: %s", ErrServerIDsArrayNotFound, coin)
	}
	coinArray, err := coinArrayValue.Array()
	if err != nil {
		return -1, err
	}
	coinArrayLen := len(coinArray)
	if coinArrayLen < 1 {
		return -1, fmt.Errorf("%w: %s (count: %d)", ErrNoServerForCoin, coin, coinArrayLen)
	}

	// Filter out excluded server IDs
	var validIDs []*fastjson.Value
	for _, idVal := range coinArray {
		id := idVal.GetInt()
		excluded := false
		for _, ex := range excludeServerID {
			if id == ex {
				excluded = true
				break
			}
		}
		if !excluded {
			validIDs = append(validIDs, idVal)
		}
	}

	if len(validIDs) == 0 {
		return -1, fmt.Errorf("%w: %s (all %d servers excluded)", ErrNoServerForCoin, coin, coinArrayLen)
	}

	// Consensus ids already exclude evicted servers. Also skip servers that
	// are inside their health-check backoff window, closing the gap until the
	// next consensus rebuild. Snapshot the pointers under the servers lock,
	// release it, then read backoff fields under backoffLock — never hold
	// both locks at once (evict acquires consensus -> servers -> backoffLock).
	wanted := make(map[int]struct{}, len(validIDs))
	for _, idVal := range validIDs {
		wanted[idVal.GetInt()] = struct{}{}
	}
	byID := make(map[int]*Server, len(wanted))
	locks.servers.RLock()
	for _, s := range servers.Slice {
		if _, ok := wanted[s.id]; ok {
			byID[s.id] = s
		}
	}
	locks.servers.RUnlock()

	healthy := make([]*fastjson.Value, 0, len(validIDs))
	for _, idVal := range validIDs {
		s, ok := byID[idVal.GetInt()]
		if ok {
			backoffLock.Lock()
			inBackoff := !s.nextRetryAt.IsZero() && time.Now().Before(s.nextRetryAt)
			backoffLock.Unlock()
			if inBackoff {
				continue
			}
		}
		healthy = append(healthy, idVal)
	}
	if len(healthy) == 0 {
		return -1, fmt.Errorf("%w: %s (all %d candidate servers unavailable)", ErrNoServerForCoin, coin, coinArrayLen)
	}

	// Create a private instance of rand.Rand with a custom seed
	seed := time.Now().UnixNano()
	source := rand.NewSource(seed)
	rng := rand.New(source)

	// Get a random index within the range of eligible IDs
	randomIndex := rng.Intn(len(healthy))

	// Pick the element at the random index
	randomValidServerID := healthy[randomIndex].GetInt()

	return randomValidServerID, nil
}

// backoffLock protects Server.consecutiveFailures and Server.nextRetryAt
// from concurrent access between the update goroutine and HTTP handler goroutines.
var backoffLock sync.Mutex

// computeBackoff returns the exponential backoff duration based on consecutive failures.
// Progression: 20s, 40s, 80s, 160s, 320s, capped at BackoffMaxInterval (5min).
func computeBackoff(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	backoff := BackoffBaseInterval * time.Duration(1<<(failures-1))
	if backoff > BackoffMaxInterval {
		backoff = BackoffMaxInterval
	}
	return backoff
}

// evict removes a server from global maps, clears its data, and applies exponential backoff.
func (server *Server) evict(servers *Servers, reason string) {
	logPrefixed(fmt.Sprintf(LogPrefixServerError, server.id), " %s, evicting", reason)
	for coin := range server.coinsMap {
		servers.RemoveServerFromGlobalCoinList(coin, server.id)
	}

	// Lock server data fields to prevent concurrent reads from HTTP handlers
	// Must be acquired AFTER consensus lock (in RemoveServerFromGlobalCoinList)
	// to maintain lock ordering: serversLock -> consensusLock
	locks.servers.Lock()
	server.coinsMap = make(map[string]Coin)
	server.getfees = getDefaultJSONResponse()
	server.getheights = getDefaultJSONResponse()
	locks.servers.Unlock()

	backoffLock.Lock()
	server.consecutiveFailures++
	server.nextRetryAt = time.Now().Add(computeBackoff(server.consecutiveFailures))
	backoffLock.Unlock()
}

// pingWithRetries attempts server_GetPing up to PingRetryAttempts times, returning
// nil on the first successful ping or the last error if all attempts fail.
func (s *Server) pingWithRetries() error {
	var err error
	for attempt := 1; attempt <= PingRetryAttempts; attempt++ {
		err = s.server_GetPing()
		if err == nil && s.getPing() == PingSuccessValue {
			return nil
		}
		if attempt < PingRetryAttempts {
			logPrefixed(fmt.Sprintf(LogPrefixServerError, s.id), " ping attempt %d/%d failed, retrying", attempt, PingRetryAttempts)
			time.Sleep(PingRetryDelay)
		}
	}
	return err
}

// UpdateAllServersData fetches the latest data (ping, heights, fees) from all registered servers concurrently.
// After all servers have been updated, it calculates the global consensus for heights and fees.
func (servers *Servers) UpdateAllServersData(wg *sync.WaitGroup) {
	// First, do concurrent ping requests with short timeout
	pingResults := make(chan struct {
		server *Server
		err    error
	}, len(servers.Slice))

	// Start ping goroutines, skip servers still in backoff period
	pingedCount := 0
	for _, server := range servers.Slice {
		backoffLock.Lock()
		skip := !server.nextRetryAt.IsZero() && time.Now().Before(server.nextRetryAt)
		backoffLock.Unlock()
		if skip {
			continue
		}
		pingedCount++
		wg.Add(1)
		go func(s *Server) {
			defer wg.Done()
			err := s.pingWithRetries()
			pingResults <- struct {
				server *Server
				err    error
			}{server: s, err: err}
		}(server)
	}

	healthyServers := make([]*Server, 0, pingedCount)
	pingFailedServers := make([]*Server, 0, pingedCount)
	for i := 0; i < pingedCount; i++ {
		result := <-pingResults
		if result.err == nil && result.server.ping == PingSuccessValue {
			healthyServers = append(healthyServers, result.server)
		} else {
			logPrefixed(fmt.Sprintf(LogPrefixServerError, result.server.id), " ping failed: %v", result.err)
			pingFailedServers = append(pingFailedServers, result.server)
		}
	}

	// Evict ping-failed servers with backoff
	for _, server := range pingFailedServers {
		server.evict(servers, "ping failed")
	}

	// Now update heights and fees concurrently for healthy servers
	heightsResults := make(chan struct {
		server  *Server
		heights *fastjson.Value
		err     error
	}, len(healthyServers))

	feesResults := make(chan struct {
		server *Server
		fees   *fastjson.Value
		err    error
	}, len(healthyServers))

	// Start concurrent heights requests
	for _, server := range healthyServers {
		wg.Add(1)
		go func(s *Server) {
			defer wg.Done()
			startTimer := time.Now()

			getheights, err := s.server_GetHeights_Concurrent()
			elapsedTimer := time.Since(startTimer)

			heightsResults <- struct {
				server  *Server
				heights *fastjson.Value
				err     error
			}{server: s, heights: getheights, err: err}

			if err != nil {
				logPrefixed(fmt.Sprintf(LogPrefixServerError, s.id), " getting heights: %v", err)
			} else {
				logPrefixed(fmt.Sprintf(LogPrefixServerHeights, s.id), " %v "+LogExecTimerFormat, getheights, formatDuration(elapsedTimer))
			}
		}(server)
	}

	// Start concurrent fees requests
	for _, server := range healthyServers {
		wg.Add(1)
		go func(s *Server) {
			defer wg.Done()

			getfees, err := s.server_GetFees_Concurrent()

			feesResults <- struct {
				server *Server
				fees   *fastjson.Value
				err    error
			}{server: s, fees: getfees, err: err}

			if err != nil {
				logPrefixed(fmt.Sprintf(LogPrefixServerError, s.id), " getting fees: %v", err)
			}
		}(server)
	}

	// Collect heights results and track errors
	serverHeightsErr := make(map[int]error, len(healthyServers))
	for i := 0; i < len(healthyServers); i++ {
		result := <-heightsResults
		result.server.getheights = result.heights
		serverHeightsErr[result.server.id] = result.err
	}

	// Collect fees results and track errors
	serverFeesErr := make(map[int]error, len(healthyServers))
	for i := 0; i < len(healthyServers); i++ {
		result := <-feesResults
		result.server.getfees = result.fees
		serverFeesErr[result.server.id] = result.err
	}

	// Evict servers only when BOTH heights and fees failed.
	// Only process servers that were actually pinged (present in error maps).
	// Servers skipped due to backoff or evicted by ping failure are absent
	// from these maps and must not have their backoff state modified.
	for _, server := range servers.Slice {
		heightsErr, inHeights := serverHeightsErr[server.id]
		feesErr, inFees := serverFeesErr[server.id]

		if !inHeights && !inFees {
			continue // server was not pinged (in backoff or ping-evicted)
		}

		heightsFailed := heightsErr != nil
		feesFailed := feesErr != nil

		if heightsFailed && feesFailed {
			server.evict(servers, fmt.Sprintf("heights and fees both failed: heights=%v fees=%v",
				heightsErr, feesErr))
		} else {
			// Partial or full success: reset backoff
			backoffLock.Lock()
			server.consecutiveFailures = 0
			server.nextRetryAt = time.Time{}
			backoffLock.Unlock()
		}
	}

	// After all servers are updated, calculate the global consensus state.
	servers.updateCoinDataForAllServers()
	servers.UpdateGlobalFees()
	servers.UpdateGlobalHeights()

	logPrefixed(LogPrefixServers, "Heights %v", servers.GlobalHeights)
	logPrefixed(LogPrefixServers, "Fees    %v", servers.GlobalFees)
	logPrefixed(LogPrefixServers, "Srv_IDs %v", servers.GlobalCoinServerIDs)
}

// buildCoinHeightsMap extracts block heights for each coin from all healthy servers
// and returns a map where each key is a coin ticker and the value is a slice of heights.
func buildCoinHeightsMap(servers *Servers) (map[string][]int, error) {
	heightsMap := make(map[string][]int)

	for _, server := range servers.Slice {
		for coin, coinObj := range server.coinsMap {
			// Only include data from healthy coins (valid height and acceptable time diff).
			if coinObj.getBlockCount > 0 && coinObj.timeDiff != InvalidTimeDiffValue {
				heightsMap[coin] = append(heightsMap[coin], coinObj.getBlockCount)
			}
		}
	}
	return heightsMap, nil
}

// BlockCacheService handles fetching and caching of block hashes
type BlockCacheService struct{}

// GetOrFetch retrieves a block cache entry by coin+hash, fetching it if needed
func (s *BlockCacheService) GetOrFetch(server *Server, coin, hash string, height int) (*BlockCache, bool, error) {
	blockCacheKey := fmt.Sprintf("%s_%s", coin, hash)

	// Use optimized cache
	if existing, exists := globalConfig.GetCache().Get(blockCacheKey); exists {
		return existing, true, nil
	}
	blockData, err := s.FetchAndCacheBlock(server, coin, hash, height)
	if err != nil {
		return nil, false, err
	}
	globalConfig.GetCache().Add(blockCacheKey, blockData)
	return blockData, false, nil
}

// FetchAndCacheBlock fetches block data and stores it in cache
func (s *BlockCacheService) FetchAndCacheBlock(server *Server, coin, hash string, height int) (*BlockCache, error) {
	blockData, err := server.server_GetBlock(coin, hash)
	if err != nil {
		logPrefixed(fmt.Sprintf(LogPrefixServer, server.id), " Failed fetching block %s for coin %s: %v", hash, coin, err)
		return nil, err
	}

	timestamp, err := blockData.Get("time").Int64()
	if err != nil {
		logPrefixed(fmt.Sprintf(LogPrefixServer, server.id), " Invalid timestamp in block %s for coin %s: %v", hash, coin, err)
		return nil, err
	}

	blockTime := time.Unix(timestamp, 0)
	desktopTime := time.Now()
	newBlockData := &BlockCache{
		BlockHash: hash,
		timeDiff:  desktopTime.Sub(blockTime).Seconds(),
		cachedAt:  desktopTime, // Track when this was cached
	}

	return newBlockData, nil
}

// CollectBlockHashVotesForConsensusHeight gathers block hash "votes" from each server
// for the globally agreed-upon consensus height of each coin. If a server does not have
// the hash for the consensus height cached, it will attempt to fetch it.
// This function has a side-effect: it populates the `hashesStorage` for servers.
// It returns a map where keys are coin tickers, and values are maps of block hashes to
// the list of server IDs that reported that hash.
// e.g., {"BTC": {"0000...abc": [1, 3], "0000...def": [2]}}
func CollectBlockHashVotesForConsensusHeight(servers *Servers) map[string]map[string][]int {
	votes := make(map[string]map[string][]int)
	globalCoinServerIDs, err := servers.GlobalCoinServerIDs.Object()
	if err != nil || globalCoinServerIDs == nil {
		return votes
	}

	globalHeightsResult := servers.GlobalHeights.Get("result")
	if globalHeightsResult == nil {
		return votes
	}

	globalCoinServerIDs.Visit(func(coinBytes []byte, coinValue *fastjson.Value) {
		coin := string(coinBytes)
		consensusHeightValue := globalHeightsResult.Get(coin)
		if consensusHeightValue == nil {
			return // No consensus height for this coin.
		}
		consensusHeight, err := consensusHeightValue.Int()
		if err != nil {
			return // Invalid height format.
		}

		serverIDsValue := coinValue.Get("ids")
		if serverIDsValue == nil {
			return
		}
		serverIDs, err := serverIDsValue.Array()
		if err != nil {
			return
		}

		for _, idValue := range serverIDs {
			serverID, _ := idValue.Int()
			server, exists := servers.GetServerByID(serverID)
			if !exists {
				logPrefixed(LogPrefixServers, " Cannot find server with ID %d for coin %s", serverID, coin)
				continue
			}

			// Skip if no storage exists for this coin
			if server.hashesStorage[coin] == nil {
				continue
			}

			// Lazy fetch if missing hash
			currentHash := server.hashesStorage[coin][consensusHeight]
			if currentHash == "" {
				hash, err := server.server_GetBlockHash(coin, consensusHeight)
				if err != nil {
					logPrefixed(LogPrefixServers, " CollectBlockHashVotes: error from server_GetBlockHash for server %d, coin %s: %v", server.id, coin, err)
					currentHash = "" // Store empty to prevent re-fetch
				} else {
					currentHash = hash
				}
				server.hashesStorage[coin][consensusHeight] = currentHash
			}

			// Record vote if valid hash
			if currentHash != "" {
				if votes[coin] == nil {
					votes[coin] = make(map[string][]int)
				}
				votes[coin][currentHash] = append(votes[coin][currentHash], server.id)
			}
		}
	})

	return votes
}

// DetermineConsensusHashes analyzes the collected block hash votes to find the consensus hash
// for each coin. A consensus is reached if a single hash is reported by a ratio of servers
// that meets or exceeds `config.ConsensusThreshold`.
// Note: Since map iteration order is not guaranteed, if multiple hashes meet the threshold,
// the one that is processed first will be chosen. This behavior is preserved from the original implementation.
func DetermineConsensusHashes(votesPerCoin map[string]map[string][]int) map[string]string {
	consensusHashes := make(map[string]string)

	for coin, votesForHash := range votesPerCoin {
		// Calculate the total number of servers that submitted a valid hash for this coin.
		totalVotes := 0
		for _, serverIDs := range votesForHash {
			totalVotes += len(serverIDs)
		}

		if totalVotes == 0 {
			continue
		}

		// Find the first hash that meets the consensus threshold.
		for hash, serverIDsWithHash := range votesForHash {
			ratio := float64(len(serverIDsWithHash)) / float64(totalVotes)
			if ratio >= globalConfig.GetConfig().ConsensusThreshold {
				consensusHashes[coin] = hash
				break // Consensus found for this coin.
			}
		}
	}
	return consensusHashes
}

// FindServersFailingHashConsensus identifies servers that do not have the consensus block hash
// for a given coin. It orchestrates the process of collecting votes, determining consensus,
// and then finding the divergent servers.
// It returns a map where the key is the coin ticker and the value is a slice of
// server IDs that failed the hash consensus check.
func FindServersFailingHashConsensus(servers *Servers) map[string][]int {
	// 1. Collect block hash votes from all servers for the consensus height of each coin.
	// This step may also involve fetching and caching hashes if they are not already stored.
	votes := CollectBlockHashVotesForConsensusHeight(servers)

	// 2. Determine the consensus hash for each coin based on the votes.
	consensusHashes := DetermineConsensusHashes(votes)

	// 3. Identify servers that do not have the consensus hash in their storage for each coin.
	failingServers := make(map[string][]int)
	globalCoinServerIDs, err := servers.GlobalCoinServerIDs.Object()
	if err != nil || globalCoinServerIDs == nil {
		return failingServers
	}

	globalCoinServerIDs.Visit(func(coinBytes []byte, coinValue *fastjson.Value) {
		coin := string(coinBytes)
		consensusHash, hasConsensus := consensusHashes[coin]
		if !hasConsensus {
			return // No consensus was reached for this coin, so no servers can fail.
		}

		serverIDs, _ := coinValue.Get("ids").Array()
		for _, idValue := range serverIDs {
			serverID, _ := idValue.Int()
			server, exists := servers.GetServerByID(serverID)
			if !exists {
				continue
			}

			// A server fails consensus if the consensus hash is not present in its
			// hash storage for the given coin. Note that this checks against all hashes
			// stored for that coin on that server, not just the hash at the consensus height.
			// This is the original, intended behavior.
			if !isHashPresentInCoinStorage(server.hashesStorage[coin], consensusHash) {
				failingServers[coin] = append(failingServers[coin], server.id)
			}
		}
	})

	return failingServers
}

// isHashPresentInCoinStorage checks if a given hash exists in a server's hash storage for a specific coin.
// Importantly, it checks against all hashes stored for that coin, regardless of block height.
func isHashPresentInCoinStorage(storage map[int]string, hashToFind string) bool {
	for _, storedHash := range storage {
		if storedHash == hashToFind {
			return true
		}
	}
	return false
}

// buildHeightsJSON creates a JSON response for consensus heights using local arena
// to avoid race conditions with shared global pool resources.
func buildHeightsJSON(consensusData map[string]int) *fastjson.Value {
	// Use local arena to avoid global pool conflicts
	arena := &fastjson.Arena{}

	result := arena.NewObject()
	errNull := arena.NewNull()

	// Build main response object
	jsonObj := arena.NewObject()
	jsonObj.Set("result", result)
	jsonObj.Set("error", errNull)

	// Add sorted coins with int values (heights)
	sortedCoins := make([]string, 0, len(consensusData))
	for coin := range consensusData {
		sortedCoins = append(sortedCoins, coin)
	}
	sort.Strings(sortedCoins)

	for _, coin := range sortedCoins {
		result.Set(coin, arena.NewNumberInt(consensusData[coin]))
	}

	return jsonObj
}

// buildFeesJSON creates a JSON response for consensus fees using local arena
// to avoid race conditions with shared global pool resources.
func buildFeesJSON(consensusData map[string]float64) *fastjson.Value {
	// Use local arena to avoid global pool conflicts
	arena := &fastjson.Arena{}

	result := arena.NewObject()
	errNull := arena.NewNull()

	// Build main response object
	jsonObj := arena.NewObject()
	jsonObj.Set("result", result)
	jsonObj.Set("error", errNull)

	// Add sorted coins with float64 values (fees)
	sortedCoins := make([]string, 0, len(consensusData))
	for coin := range consensusData {
		sortedCoins = append(sortedCoins, coin)
	}
	sort.Strings(sortedCoins)

	for _, coin := range sortedCoins {
		result.Set(coin, arena.NewNumberFloat64(consensusData[coin]))
	}

	return jsonObj
}

func calculateConsensusFees(counts map[string]map[string]int) *fastjson.Value {
	consensusData := globalPool.GetMap()
	defer globalPool.PutMap(consensusData)

	for _, elementCounts := range counts {
		totalServers := 0
		for _, count := range elementCounts {
			totalServers += count
		}

		// Process each fee value for the coin
		for identifier, count := range elementCounts {
			if ratio := float64(count) / float64(totalServers); ratio >= globalConfig.GetConfig().ConsensusThreshold {
				parts := strings.Split(identifier, ":")
				value, err := strconv.ParseFloat(parts[1], 64)
				if err != nil {
					logPrefixed(LogPrefixServers, " Couldn't parse fee value %s: %v", parts[1], err)
					continue
				}
				consensusData[parts[0]] = value
			}
		}
	}

	// Convert map[string]interface{} to map[string]float64
	feesData := make(map[string]float64)
	for coin, value := range consensusData {
		switch v := value.(type) {
		case float64:
			feesData[coin] = v
		case int:
			feesData[coin] = float64(v)
		case int64:
			feesData[coin] = float64(v)
		}
	}
	return buildFeesJSON(feesData)
}

// createGlobalHeightsJSON creates a `fastjson.Value` object representing the global
// consensus on block heights for all coins. The keys are sorted alphabetically.
func createGlobalHeightsJSON(mostCommonHeightsRanges map[string][]int) (*fastjson.Value, error) {
	consensusData := globalPool.GetMap()
	defer globalPool.PutMap(consensusData)

	for coin, heights := range mostCommonHeightsRanges {
		minHeight := heights[0]
		for _, height := range heights[1:] {
			if height < minHeight {
				minHeight = height
			}
		}
		consensusData[coin] = minHeight
	}

	// Convert map[string]interface{} to map[string]int
	heightsData := make(map[string]int)
	for coin, value := range consensusData {
		switch v := value.(type) {
		case int:
			heightsData[coin] = v
		case int64:
			heightsData[coin] = int(v)
		case float64:
			heightsData[coin] = int(v)
		}
	}
	return buildHeightsJSON(heightsData), nil
}

// createCommonHeightServersJSON creates a `fastjson.Value` object that maps each coin
// to a list of server IDs that are in consensus for that coin's block height.
func createCommonHeightServersJSON(commonHeightServers map[string][]int) (*fastjson.Value, error) {
	type idStruct struct {
		IDs []int `json:"ids"`
	}
	result := make(map[string]idStruct)
	for k, v := range commonHeightServers {
		result[k] = idStruct{IDs: v}
	}
	return ParseToFastjson(result)
}

// calculateRatio computes the ratio of servers that agree on the most common height range
// for each coin. This is used to determine if a height consensus has been reached.
func calculateRatio(heightsMap map[string][]int, mostCommonHeightsRanges map[string][]int) map[string]float64 {
	ratioMap := make(map[string]float64)
	for key := range heightsMap {
		heightsLen := len(heightsMap[key])
		mostCommonLen := len(mostCommonHeightsRanges[key])

		ratio := float64(mostCommonLen) / float64(heightsLen)
		// Min ratio: config.ConsensusThreshold = 0.66 = 66.67 % servers agreeing on range
		if ratio >= globalConfig.GetConfig().ConsensusThreshold {
			ratioMap[key] = ratio
		} else {
			ratioMap[key] = 0
		}
	}
	return ratioMap
}

// findServersInConsensusHeightRange identifies which servers have a reported block height that
// falls within the consensus range for each coin.
func findServersInConsensusHeightRange(servers *Servers, mostCommonHeightsRanges map[string][]int, ratioMap map[string]float64) map[string][]int {
	commonHeightServers := make(map[string][]int)
	for _, server := range servers.Slice {
		for coin, coinObj := range server.coinsMap {
			if heights, ok := mostCommonHeightsRanges[coin]; ok {
				if slices.Contains(heights, coinObj.getBlockCount) {
					// Only include servers for coins that have reached consensus.
					if ratioMap[coin] >= globalConfig.GetConfig().ConsensusThreshold {
						commonHeightServers[coin] = append(commonHeightServers[coin], server.id)
					}
				}
			}
		}
	}
	return commonHeightServers
}

// computeMostCommonHeightRanges calculates the most frequently occurring range of block heights
// for each coin across all servers. A small tolerance is allowed to account for minor discrepancies.
func computeMostCommonHeightRanges(heightsMap map[string][]int) map[string][]int {
	tolerance := BlockHashToleranceRange

	mostCommonRanges := make(map[string][]int)
	for coinStr, heights := range heightsMap {
		sort.Ints(heights)
		counts := make(map[int]int)
		for _, value := range heights {
			counts[value]++
		}
		var mostCommonRange []int
		var mostCommonCount int
		for _, height := range heights {
			// Define a tolerance range around the current height.
			rangeStart := height - tolerance
			rangeEnd := height + tolerance
			rangeCount := countRangeValues(counts, rangeStart, rangeEnd)
			if rangeCount > mostCommonCount || (rangeCount == mostCommonCount && height > mostCommonRange[len(mostCommonRange)-1]) {
				mostCommonRange = getValuesInRange(heights, rangeStart, rangeEnd)
				mostCommonCount = rangeCount
			}
		}
		if len(mostCommonRange) > 0 {
			mostCommonRanges[coinStr] = mostCommonRange
		}
	}
	return mostCommonRanges
}

// countRangeValues is a helper to count how many values in a map fall within a given range.
func countRangeValues(counts map[int]int, start, end int) int {
	count := 0
	for i := start; i <= end; i++ {
		count += counts[i]
	}
	return count
}

// getValuesInRange is a helper to extract values from a slice that fall within a given range.
func getValuesInRange(values []int, start, end int) []int {
	var result []int
	for _, value := range values {
		if value >= start && value <= end {
			result = append(result, value)
		}
	}
	return result
}

// sortGlobalCoinServerIDs sorts the provided `fastjson.Value` object (which maps coins to server IDs)
// alphabetically by coin ticker.
func sortGlobalCoinServerIDs(coinsmapids *fastjson.Value) (*fastjson.Value, error) {
	obj, err := coinsmapids.Object()
	if err != nil {
		return nil, fmt.Errorf("failed to get object from fastjson value: %w", err)
	}

	keys := make([]string, 0, obj.Len())
	obj.Visit(func(key []byte, v *fastjson.Value) {
		keys = append(keys, string(key))
	})

	sort.Strings(keys)

	// Create a new sorted object.
	var p fastjson.Parser
	sortedVal, err := p.Parse(`{}`)
	if err != nil {
		return nil, err // Should not happen with a static string.
	}
	sortedObj := sortedVal.GetObject()

	for _, key := range keys {
		sortedObj.Set(key, obj.Get(key))
	}

	return sortedVal, nil
}
