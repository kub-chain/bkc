// Copyright 2015 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package fetcher

import (
	"errors"
	"math/rand"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/common/prque"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/trie"
)

// Ported from the legacy production go-ethereum fork to support PoSA private
// networks under the post-merge geth-17 base. Mainline post-merge networks
// drive block propagation through the engine API and do not run this code.

const (
	lightTimeout = time.Millisecond // Time allowance before an announced header is explicitly requested

	// An announced hash used to wait arriveTimeout (500ms) plus gatherSlack
	// (100ms) before the header was requested, then another round trip for the
	// body. On a 1s chain a hash-only peer therefore finished at 0.7-0.9s and
	// met block N+1 before N was imported. The wait is cut to 150ms/50ms so the
	// two round trips still fit inside a single slot.
	arriveTimeout = 150 * time.Millisecond // Time allowance before an announced block is explicitly requested
	gatherSlack   = 50 * time.Millisecond  // Interval used to collate almost-expired announces with fetches
	fetchTimeout  = 5 * time.Second        // Maximum allotted time to return an explicitly requested block
)

const (
	maxUncleDist = 7   // Maximum allowed backward distance from the chain head
	maxQueueDist = 32  // Maximum allowed distance from the chain head to queue
	hashLimit    = 256 // Maximum number of unique blocks or headers a peer may have announced
	blockLimit   = 64  // Maximum number of unique blocks a peer may have delivered
	heldLimit    = 32  // Maximum number of blocks held until one built on them arrives

	heldSizeLimit = 64 * 1024 * 1024 // Maximum total size of the held blocks
	maxFutureWait = 30               // Maximum seconds to wait for the timestamp of a block, as in core
)

var (
	blockAnnounceInMeter   = metrics.NewRegisteredMeter("eth/fetcher/block/announces/in", nil)
	blockAnnounceOutTimer  = metrics.NewRegisteredTimer("eth/fetcher/block/announces/out", nil)
	blockAnnounceDropMeter = metrics.NewRegisteredMeter("eth/fetcher/block/announces/drop", nil)
	blockAnnounceDOSMeter  = metrics.NewRegisteredMeter("eth/fetcher/block/announces/dos", nil)

	blockBroadcastInMeter   = metrics.NewRegisteredMeter("eth/fetcher/block/broadcasts/in", nil)
	blockBroadcastOutTimer  = metrics.NewRegisteredTimer("eth/fetcher/block/broadcasts/out", nil)
	blockBroadcastDropMeter = metrics.NewRegisteredMeter("eth/fetcher/block/broadcasts/drop", nil)
	blockBroadcastDOSMeter  = metrics.NewRegisteredMeter("eth/fetcher/block/broadcasts/dos", nil)

	headerFetchMeter = metrics.NewRegisteredMeter("eth/fetcher/block/headers", nil)
	bodyFetchMeter   = metrics.NewRegisteredMeter("eth/fetcher/block/bodies", nil)

	headerFilterInMeter  = metrics.NewRegisteredMeter("eth/fetcher/block/filter/headers/in", nil)
	headerFilterOutMeter = metrics.NewRegisteredMeter("eth/fetcher/block/filter/headers/out", nil)
	bodyFilterInMeter    = metrics.NewRegisteredMeter("eth/fetcher/block/filter/bodies/in", nil)
	bodyFilterOutMeter   = metrics.NewRegisteredMeter("eth/fetcher/block/filter/bodies/out", nil)
)

// errTerminated is reused from tx_fetcher.go (same package).

// HeaderRetrievalFn is a callback type for retrieving a header from the local chain.
type HeaderRetrievalFn func(common.Hash) *types.Header

// blockRetrievalFn is a callback type for retrieving a block from the local chain.
type blockRetrievalFn func(common.Hash) *types.Block

// headerRequesterFn is a callback type for sending a header retrieval request.
type headerRequesterFn func(common.Hash, chan *eth.Response) (*eth.Request, error)

// bodyRequesterFn is a callback type for sending a body retrieval request.
type bodyRequesterFn func([]common.Hash, chan *eth.Response) (*eth.Request, error)

// headerVerifierFn is a callback type to verify a block's header for fast propagation.
type headerVerifierFn func(header *types.Header) error

// headersVerifierFn is a callback type to verify a contiguous run of headers whose
// first parent is in the local chain.
type headersVerifierFn func(headers []*types.Header) error

// blockBroadcasterFn is a callback type for broadcasting a block to connected peers.
type blockBroadcasterFn func(block *types.Block, propagate bool)

// chainHeightFn is a callback type to retrieve the current chain height.
type chainHeightFn func() uint64

// headersInsertFn is a callback type to insert a batch of headers into the local chain.
type headersInsertFn func(headers []*types.Header) (int, error)

// chainInsertFn is a callback type to insert a batch of blocks into the local chain.
type chainInsertFn func(types.Blocks) (int, error)

// peerDropFn is a callback type for dropping a peer detected as malicious.
type peerDropFn func(id string)

// blockAnnounce is the hash notification of the availability of a new block in
// the network.
type blockAnnounce struct {
	hash   common.Hash   // Hash of the block being announced
	number uint64        // Number of the block being announced (0 = unknown)
	header *types.Header // Header of the block partially reassembled
	time   time.Time     // Timestamp of the announcement

	origin string // Identifier of the peer originating the notification

	fetchHeader headerRequesterFn // Fetcher function to retrieve the header of an announced block
	fetchBodies bodyRequesterFn   // Fetcher function to retrieve the body of an announced block
}

// headerFilterTask represents a batch of headers needing fetcher filtering.
type headerFilterTask struct {
	peer    string
	headers []*types.Header
	time    time.Time
}

// bodyFilterTask represents a batch of block bodies (transactions, uncles, withdrawals)
// needing fetcher filtering.
type bodyFilterTask struct {
	peer         string
	transactions [][]*types.Transaction
	uncles       [][]*types.Header
	withdrawals  [][]*types.Withdrawal
	time         time.Time
}

// blockOrHeaderInject represents a scheduled import operation.
type blockOrHeaderInject struct {
	origin string

	header *types.Header // Used for light-mode fetcher which only cares about header.
	block  *types.Block  // Used for normal-mode fetcher which imports full block.
}

func (inject *blockOrHeaderInject) number() uint64 {
	if inject.header != nil {
		return inject.header.Number.Uint64()
	}
	return inject.block.NumberU64()
}

func (inject *blockOrHeaderInject) hash() common.Hash {
	if inject.header != nil {
		return inject.header.Hash()
	}
	return inject.block.Hash()
}

// BlockFetcher accumulates block announcements from various peers and schedules
// them for retrieval.
type BlockFetcher struct {
	light bool // light-mode (header-only) fetcher

	notify chan *blockAnnounce
	inject chan *blockOrHeaderInject

	headerFilter chan chan *headerFilterTask
	bodyFilter   chan chan *bodyFilterTask

	done chan common.Hash
	quit chan struct{}

	// Announce states
	announces  map[string]int                   // Per peer announce counts to prevent memory exhaustion
	announced  map[common.Hash][]*blockAnnounce // Announced blocks, scheduled for fetching
	fetching   map[common.Hash]*blockAnnounce   // Announced blocks, currently fetching
	fetched    map[common.Hash][]*blockAnnounce // Blocks with headers fetched, scheduled for body retrieval
	completing map[common.Hash]*blockAnnounce   // Blocks with headers, currently body-completing

	// Block cache
	queue  *prque.Prque[int64, *blockOrHeaderInject] // Queue of import operations (block-number sorted)
	queues map[string]int                            // Per peer block counts to prevent memory exhaustion
	queued map[common.Hash]*blockOrHeaderInject      // Set of already queued blocks (for de-dup)

	// Held blocks, see HoldBlocks
	hold          func(*types.Header) bool              // Whether to hold a block, nil to hold none
	verifyHeaders headersVerifierFn                     // Verify the headers of held blocks and the one built on them
	held          *lru.Cache[common.Hash, *types.Block] // Verified blocks waiting for one built on them

	// Callbacks
	getHeader      HeaderRetrievalFn  // Retrieve a header from the local chain
	getBlock       blockRetrievalFn   // Retrieve a block from the local chain
	verifyHeader   headerVerifierFn   // Verify a block's header
	broadcastBlock blockBroadcasterFn // Broadcast a block to peers
	chainHeight    chainHeightFn      // Retrieve the current chain height
	insertHeaders  headersInsertFn    // Insert a batch of headers
	insertChain    chainInsertFn      // Insert a batch of blocks
	dropPeer       peerDropFn         // Drop a misbehaving peer

	// Testing hooks
	announceChangeHook func(common.Hash, bool)
	queueChangeHook    func(common.Hash, bool)
	fetchingHook       func([]common.Hash)
	completingHook     func([]common.Hash)
	importedHook       func(*types.Header, *types.Block)
}

// NewBlockFetcher creates a block fetcher to retrieve blocks based on hash announcements.
func NewBlockFetcher(light bool, getHeader HeaderRetrievalFn, getBlock blockRetrievalFn, verifyHeader headerVerifierFn, broadcastBlock blockBroadcasterFn, chainHeight chainHeightFn, insertHeaders headersInsertFn, insertChain chainInsertFn, dropPeer peerDropFn) *BlockFetcher {
	return &BlockFetcher{
		light:          light,
		notify:         make(chan *blockAnnounce),
		inject:         make(chan *blockOrHeaderInject),
		headerFilter:   make(chan chan *headerFilterTask),
		bodyFilter:     make(chan chan *bodyFilterTask),
		done:           make(chan common.Hash),
		quit:           make(chan struct{}),
		announces:      make(map[string]int),
		announced:      make(map[common.Hash][]*blockAnnounce),
		fetching:       make(map[common.Hash]*blockAnnounce),
		fetched:        make(map[common.Hash][]*blockAnnounce),
		completing:     make(map[common.Hash]*blockAnnounce),
		queue:          prque.New[int64, *blockOrHeaderInject](nil),
		queues:         make(map[string]int),
		queued:         make(map[common.Hash]*blockOrHeaderInject),
		getHeader:      getHeader,
		getBlock:       getBlock,
		verifyHeader:   verifyHeader,
		broadcastBlock: broadcastBlock,
		chainHeight:    chainHeight,
		insertHeaders:  insertHeaders,
		insertChain:    insertChain,
		dropPeer:       dropPeer,
	}
}

// Start boots up the announcement-based synchroniser.
func (f *BlockFetcher) Start() {
	go f.loop()
}

// Stop terminates the synchroniser, cancelling all pending operations.
func (f *BlockFetcher) Stop() {
	close(f.quit)
}

// Notify announces the fetcher of the potential availability of a new block.
func (f *BlockFetcher) Notify(peer string, hash common.Hash, number uint64, time time.Time,
	headerFetcher headerRequesterFn, bodyFetcher bodyRequesterFn) error {
	block := &blockAnnounce{
		hash:        hash,
		number:      number,
		time:        time,
		origin:      peer,
		fetchHeader: headerFetcher,
		fetchBodies: bodyFetcher,
	}
	select {
	case f.notify <- block:
		return nil
	case <-f.quit:
		return errTerminated
	}
}

// Enqueue tries to fill gaps in the fetcher's future import queue.
func (f *BlockFetcher) Enqueue(peer string, block *types.Block) error {
	op := &blockOrHeaderInject{
		origin: peer,
		block:  block,
	}
	select {
	case f.inject <- op:
		return nil
	case <-f.quit:
		return errTerminated
	}
}

// FilterHeaders extracts all the headers that were explicitly requested by the
// fetcher, returning those that should be handled differently.
func (f *BlockFetcher) FilterHeaders(peer string, headers []*types.Header, time time.Time) []*types.Header {
	log.Trace("Filtering headers", "peer", peer, "headers", len(headers))

	filter := make(chan *headerFilterTask)
	select {
	case f.headerFilter <- filter:
	case <-f.quit:
		return nil
	}
	select {
	case filter <- &headerFilterTask{peer: peer, headers: headers, time: time}:
	case <-f.quit:
		return nil
	}
	select {
	case task := <-filter:
		return task.headers
	case <-f.quit:
		return nil
	}
}

// FilterBodies extracts the block bodies explicitly requested by the fetcher,
// returning those that should be handled differently.
func (f *BlockFetcher) FilterBodies(peer string, transactions [][]*types.Transaction, uncles [][]*types.Header, withdrawals [][]*types.Withdrawal, time time.Time) ([][]*types.Transaction, [][]*types.Header, [][]*types.Withdrawal) {
	log.Trace("Filtering bodies", "peer", peer, "txs", len(transactions), "uncles", len(uncles))

	filter := make(chan *bodyFilterTask)
	select {
	case f.bodyFilter <- filter:
	case <-f.quit:
		return nil, nil, nil
	}
	select {
	case filter <- &bodyFilterTask{peer: peer, transactions: transactions, uncles: uncles, withdrawals: withdrawals, time: time}:
	case <-f.quit:
		return nil, nil, nil
	}
	select {
	case task := <-filter:
		return task.transactions, task.uncles, task.withdrawals
	case <-f.quit:
		return nil, nil, nil
	}
}

// loop is the main fetcher loop.
func (f *BlockFetcher) loop() {
	var (
		fetchTimer    = time.NewTimer(0)
		completeTimer = time.NewTimer(0)
	)
	<-fetchTimer.C
	<-completeTimer.C
	defer fetchTimer.Stop()
	defer completeTimer.Stop()

	for {
		// Clean up any expired block fetches
		for hash, announce := range f.fetching {
			if time.Since(announce.time) > fetchTimeout {
				f.forgetHash(hash)
			}
		}
		// Import any queued blocks that could potentially fit
		height := f.chainHeight()
		f.trimHeld(height)
		for !f.queue.Empty() {
			op, _ := f.queue.Pop()
			hash := op.hash()
			if f.queueChangeHook != nil {
				f.queueChangeHook(hash, false)
			}
			number := op.number()
			if number > height+1 && len(f.heldAncestors(op.block)) == 0 {
				f.queue.Push(op, -int64(number))
				if f.queueChangeHook != nil {
					f.queueChangeHook(hash, true)
				}
				break
			}
			if (number+maxUncleDist < height) || (f.light && f.getHeader(hash) != nil) || (!f.light && f.getBlock(hash) != nil) {
				f.forgetBlock(hash)
				continue
			}
			if f.light {
				f.importHeaders(op.origin, op.header)
			} else {
				f.importBlocks(op.origin, op.block)
			}
		}
		// Wait for an outside event
		select {
		case <-f.quit:
			return

		case notification := <-f.notify:
			blockAnnounceInMeter.Mark(1)

			count := f.announces[notification.origin] + 1
			if count > hashLimit {
				log.Debug("Peer exceeded outstanding announces", "peer", notification.origin, "limit", hashLimit)
				blockAnnounceDOSMeter.Mark(1)
				break
			}
			if notification.number == 0 {
				break
			}
			if dist := int64(notification.number) - int64(f.chainHeight()); dist < -maxUncleDist || dist > maxQueueDist {
				log.Debug("Peer discarded announcement", "peer", notification.origin, "number", notification.number, "hash", notification.hash, "distance", dist)
				blockAnnounceDropMeter.Mark(1)
				break
			}
			if _, ok := f.fetching[notification.hash]; ok {
				break
			}
			if _, ok := f.completing[notification.hash]; ok {
				break
			}
			f.announces[notification.origin] = count
			f.announced[notification.hash] = append(f.announced[notification.hash], notification)
			if f.announceChangeHook != nil && len(f.announced[notification.hash]) == 1 {
				f.announceChangeHook(notification.hash, true)
			}
			if len(f.announced) == 1 {
				f.rescheduleFetch(fetchTimer)
			}

		case op := <-f.inject:
			blockBroadcastInMeter.Mark(1)
			if f.light {
				continue
			}
			f.enqueue(op.origin, nil, op.block)

		case hash := <-f.done:
			f.forgetHash(hash)
			f.forgetBlock(hash)

		case <-fetchTimer.C:
			request := make(map[string][]common.Hash)

			for hash, announces := range f.announced {
				timeout := arriveTimeout - gatherSlack
				if f.light {
					timeout = 0
				}
				if time.Since(announces[0].time) > timeout {
					announce := announces[rand.Intn(len(announces))]
					f.forgetHash(hash)

					if (f.light && f.getHeader(hash) == nil) || (!f.light && f.getBlock(hash) == nil) {
						request[announce.origin] = append(request[announce.origin], hash)
						f.fetching[hash] = announce
					}
				}
			}
			for peer, hashes := range request {
				log.Trace("Fetching scheduled headers", "peer", peer, "list", hashes)

				fetchHeader, hashes := f.fetching[hashes[0]].fetchHeader, hashes
				go func(peer string) {
					if f.fetchingHook != nil {
						f.fetchingHook(hashes)
					}
					for _, hash := range hashes {
						headerFetchMeter.Mark(1)
						go func(hash common.Hash) {
							resCh := make(chan *eth.Response)

							req, err := fetchHeader(hash, resCh)
							if err != nil {
								return
							}
							defer req.Close()

							timeout := time.NewTimer(2 * fetchTimeout)
							defer timeout.Stop()
							select {
							case res := <-resCh:
								res.Done <- nil
								f.FilterHeaders(peer, *res.Res.(*eth.BlockHeadersRequest), time.Now().Add(res.Time))
							case <-timeout.C:
							}
						}(hash)
					}
				}(peer)
			}
			f.rescheduleFetch(fetchTimer)

		case <-completeTimer.C:
			request := make(map[string][]common.Hash)

			for hash, announces := range f.fetched {
				announce := announces[rand.Intn(len(announces))]
				f.forgetHash(hash)

				if f.getBlock(hash) == nil {
					request[announce.origin] = append(request[announce.origin], hash)
					f.completing[hash] = announce
				}
			}
			for peer, hashes := range request {
				log.Trace("Fetching scheduled bodies", "peer", peer, "list", hashes)

				if f.completingHook != nil {
					f.completingHook(hashes)
				}
				fetchBodies := f.completing[hashes[0]].fetchBodies
				bodyFetchMeter.Mark(int64(len(hashes)))

				go func(peer string, hashes []common.Hash) {
					resCh := make(chan *eth.Response)

					req, err := fetchBodies(hashes, resCh)
					if err != nil {
						return
					}
					defer req.Close()

					timeout := time.NewTimer(2 * fetchTimeout)
					defer timeout.Stop()
					select {
					case res := <-resCh:
						res.Done <- nil

						txs, uncles, withdrawals, err := unpackBlockBodies(*res.Res.(*eth.BlockBodiesResponse))
						if err != nil {
							log.Debug("Failed to unpack block bodies", "peer", peer, "err", err)
							return
						}
						f.FilterBodies(peer, txs, uncles, withdrawals, time.Now())
					case <-timeout.C:
					}
				}(peer, hashes)
			}
			f.rescheduleComplete(completeTimer)

		case filter := <-f.headerFilter:
			var task *headerFilterTask
			select {
			case task = <-filter:
			case <-f.quit:
				return
			}
			headerFilterInMeter.Mark(int64(len(task.headers)))

			unknown, incomplete, complete, lightHeaders := []*types.Header{}, []*blockAnnounce{}, []*types.Block{}, []*blockAnnounce{}
			for _, header := range task.headers {
				hash := header.Hash()

				if announce := f.fetching[hash]; announce != nil && announce.origin == task.peer && f.fetched[hash] == nil && f.completing[hash] == nil && f.queued[hash] == nil {
					if header.Number.Uint64() != announce.number {
						log.Trace("Invalid block number fetched", "peer", announce.origin, "hash", header.Hash(), "announced", announce.number, "provided", header.Number)
						f.dropPeer(announce.origin)
						f.forgetHash(hash)
						continue
					}
					if f.light {
						if f.getHeader(hash) == nil {
							announce.header = header
							lightHeaders = append(lightHeaders, announce)
						}
						f.forgetHash(hash)
						continue
					}
					if f.getBlock(hash) == nil {
						announce.header = header
						announce.time = task.time

						if header.EmptyBody() {
							log.Trace("Block empty, skipping body retrieval", "peer", announce.origin, "number", header.Number, "hash", header.Hash())

							block := types.NewBlockWithHeader(header)
							if header.WithdrawalsHash != nil {
								// Post-Shanghai bodies carry an (empty) withdrawals list; keep it so the
								// block is stored with the same encoding as one received in full.
								block = block.WithBody(types.Body{Withdrawals: []*types.Withdrawal{}})
							}
							block.ReceivedAt = task.time

							complete = append(complete, block)
							f.completing[hash] = announce
							continue
						}
						incomplete = append(incomplete, announce)
					} else {
						log.Trace("Block already imported, discarding header", "peer", announce.origin, "number", header.Number, "hash", header.Hash())
						f.forgetHash(hash)
					}
				} else {
					unknown = append(unknown, header)
				}
			}
			headerFilterOutMeter.Mark(int64(len(unknown)))
			select {
			case filter <- &headerFilterTask{headers: unknown, time: task.time}:
			case <-f.quit:
				return
			}
			for _, announce := range incomplete {
				hash := announce.header.Hash()
				if _, ok := f.completing[hash]; ok {
					continue
				}
				f.fetched[hash] = append(f.fetched[hash], announce)
				if len(f.fetched) == 1 {
					f.rescheduleComplete(completeTimer)
				}
			}
			for _, announce := range lightHeaders {
				f.enqueue(announce.origin, announce.header, nil)
			}
			for _, block := range complete {
				if announce := f.completing[block.Hash()]; announce != nil {
					f.enqueue(announce.origin, nil, block)
				}
			}

		case filter := <-f.bodyFilter:
			var task *bodyFilterTask
			select {
			case task = <-filter:
			case <-f.quit:
				return
			}
			bodyFilterInMeter.Mark(int64(len(task.transactions)))
			blocks := []*types.Block{}
			if len(f.completing) > 0 {
				for i := 0; i < len(task.transactions) && i < len(task.uncles); i++ {
					var (
						matched   = false
						uncleHash common.Hash
						txnHash   common.Hash
					)
					for hash, announce := range f.completing {
						if f.queued[hash] != nil || announce.origin != task.peer {
							continue
						}
						if uncleHash == (common.Hash{}) {
							uncleHash = types.CalcUncleHash(task.uncles[i])
						}
						if uncleHash != announce.header.UncleHash {
							continue
						}
						if txnHash == (common.Hash{}) {
							txnHash = types.DeriveSha(types.Transactions(task.transactions[i]), trie.NewStackTrie(nil))
						}
						if txnHash != announce.header.TxHash {
							continue
						}
						matched = true
						if f.getBlock(hash) == nil {
							body := types.Body{
								Transactions: task.transactions[i],
								Uncles:       task.uncles[i],
							}
							if i < len(task.withdrawals) {
								body.Withdrawals = task.withdrawals[i]
							}
							block := types.NewBlockWithHeader(announce.header).WithBody(body)
							block.ReceivedAt = task.time
							blocks = append(blocks, block)
						} else {
							f.forgetHash(hash)
						}
					}
					if matched {
						task.transactions = append(task.transactions[:i], task.transactions[i+1:]...)
						task.uncles = append(task.uncles[:i], task.uncles[i+1:]...)
						if i < len(task.withdrawals) {
							task.withdrawals = append(task.withdrawals[:i], task.withdrawals[i+1:]...)
						}
						i--
						continue
					}
				}
			}
			bodyFilterOutMeter.Mark(int64(len(task.transactions)))
			select {
			case filter <- task:
			case <-f.quit:
				return
			}
			for _, block := range blocks {
				if announce := f.completing[block.Hash()]; announce != nil {
					f.enqueue(announce.origin, nil, block)
				}
			}
		}
	}
}

// rescheduleFetch resets the specified fetch timer to the next blockAnnounce timeout.
func (f *BlockFetcher) rescheduleFetch(fetch *time.Timer) {
	if len(f.announced) == 0 {
		return
	}
	if f.light {
		fetch.Reset(lightTimeout)
		return
	}
	earliest := time.Now()
	for _, announces := range f.announced {
		if earliest.After(announces[0].time) {
			earliest = announces[0].time
		}
	}
	fetch.Reset(arriveTimeout - time.Since(earliest))
}

// rescheduleComplete resets the specified completion timer to the next fetch timeout.
func (f *BlockFetcher) rescheduleComplete(complete *time.Timer) {
	if len(f.fetched) == 0 {
		return
	}
	earliest := time.Now()
	for _, announces := range f.fetched {
		if earliest.After(announces[0].time) {
			earliest = announces[0].time
		}
	}
	complete.Reset(gatherSlack - time.Since(earliest))
}

// enqueue schedules a new header or block import.
func (f *BlockFetcher) enqueue(peer string, header *types.Header, block *types.Block) {
	var (
		hash   common.Hash
		number uint64
	)
	if header != nil {
		hash, number = header.Hash(), header.Number.Uint64()
	} else {
		hash, number = block.Hash(), block.NumberU64()
	}
	count := f.queues[peer] + 1
	if count > blockLimit {
		log.Debug("Discarded delivered header or block, exceeded allowance", "peer", peer, "number", number, "hash", hash, "limit", blockLimit)
		blockBroadcastDOSMeter.Mark(1)
		f.forgetHash(hash)
		return
	}
	if dist := int64(number) - int64(f.chainHeight()); dist < -maxUncleDist || dist > maxQueueDist {
		log.Debug("Discarded delivered header or block, too far away", "peer", peer, "number", number, "hash", hash, "distance", dist)
		blockBroadcastDropMeter.Mark(1)
		f.forgetHash(hash)
		return
	}
	if _, ok := f.queued[hash]; !ok {
		op := &blockOrHeaderInject{origin: peer}
		if header != nil {
			op.header = header
		} else {
			op.block = block
		}
		f.queues[peer] = count
		f.queued[hash] = op
		f.queue.Push(op, -int64(number))
		if f.queueChangeHook != nil {
			f.queueChangeHook(hash, true)
		}
		log.Debug("Queued delivered header or block", "peer", peer, "number", number, "hash", hash, "queued", f.queue.Size())
	}
}

// importHeaders inserts a header into the local chain on a goroutine.
func (f *BlockFetcher) importHeaders(peer string, header *types.Header) {
	hash := header.Hash()
	log.Debug("Importing propagated header", "peer", peer, "number", header.Number, "hash", hash)

	go func() {
		defer func() { f.done <- hash }()

		parent := f.getHeader(header.ParentHash)
		if parent == nil {
			log.Debug("Unknown parent of propagated header", "peer", peer, "number", header.Number, "hash", hash, "parent", header.ParentHash)
			return
		}
		if err := f.verifyHeader(header); err != nil && !errors.Is(err, consensus.ErrFutureBlock) {
			log.Debug("Propagated header verification failed", "peer", peer, "number", header.Number, "hash", hash, "err", err)
			f.dropPeer(peer)
			return
		}
		if _, err := f.insertHeaders([]*types.Header{header}); err != nil {
			log.Debug("Propagated header import failed", "peer", peer, "number", header.Number, "hash", hash, "err", err)
			return
		}
		if f.importedHook != nil {
			f.importedHook(header, nil)
		}
	}()
}

// HoldBlocks makes the fetcher hold the blocks that hold picks, instead of
// relaying and importing them. A held block is imported and relayed once a block
// built on it arrives and their headers verify together. It must be called before
// Start.
func (f *BlockFetcher) HoldBlocks(hold func(*types.Header) bool, verifyHeaders headersVerifierFn) {
	f.hold, f.verifyHeaders = hold, verifyHeaders
	f.held = lru.NewCache[common.Hash, *types.Block](heldLimit)
}

// heldAncestors returns the held blocks that link block to the local chain, oldest
// first. It returns none if the parent is in the chain or the link is incomplete.
func (f *BlockFetcher) heldAncestors(block *types.Block) types.Blocks {
	if f.hold == nil || block == nil {
		return nil
	}
	var ancestors types.Blocks
	for f.getBlock(block.ParentHash()) == nil {
		parent, ok := f.held.Get(block.ParentHash())
		if !ok {
			return nil
		}
		ancestors = append(ancestors, parent)
		block = parent
	}
	slices.Reverse(ancestors)
	return ancestors
}

// verifyRun verifies the headers of block and of the held ancestors below it.
func (f *BlockFetcher) verifyRun(ancestors types.Blocks, block *types.Block) error {
	headers := make([]*types.Header, 0, len(ancestors)+1)
	for _, b := range ancestors {
		headers = append(headers, b.Header())
	}
	return f.verifyHeaders(append(headers, block.Header()))
}

// holdBlock keeps a block with a valid header until one built on it arrives.
// Only verified blocks are held, so that a peer cannot push them out with others.
func (f *BlockFetcher) holdBlock(peer string, block *types.Block, ancestors types.Blocks) error {
	hash := block.Hash()
	if f.held.Contains(hash) {
		return nil
	}
	if len(ancestors) == 0 && f.getBlock(block.ParentHash()) == nil {
		log.Debug("Unknown parent of propagated block", "peer", peer, "number", block.Number(), "hash", hash, "parent", block.ParentHash())
		return nil
	}
	if err := f.verifyRun(ancestors, block); err != nil {
		log.Debug("Propagated block verification failed", "peer", peer, "number", block.Number(), "hash", hash, "err", err)
		if !errors.Is(err, consensus.ErrFutureBlock) {
			f.dropPeer(peer)
		}
		return err
	}
	log.Debug("Holding propagated block", "peer", peer, "number", block.Number(), "hash", hash)
	f.held.Add(hash, block)
	f.trimHeld(f.chainHeight())
	return nil
}

// trimHeld drops the held blocks that are too far below the chain head to be
// imported, and the least recently used ones above heldSizeLimit.
func (f *BlockFetcher) trimHeld(height uint64) {
	if f.held == nil || f.held.Len() == 0 {
		return
	}
	var size uint64
	hashes := f.held.Keys() // least recently used first
	for _, hash := range slices.Backward(hashes) {
		block, ok := f.held.Peek(hash)
		if !ok {
			continue // imported in the meantime
		}
		if block.NumberU64()+maxUncleDist < height || size+block.Size() > heldSizeLimit {
			f.held.Remove(hash)
			continue
		}
		size += block.Size()
	}
}

// importHeld imports and relays the held ancestors of a block that the chain has
// been built on. If it returns no error, the block itself can be imported next.
func (f *BlockFetcher) importHeld(peer string, ancestors types.Blocks, block *types.Block) error {
	if err := f.verifyRun(ancestors, block); err != nil {
		log.Debug("Propagated block verification failed", "peer", peer, "number", block.Number(), "hash", block.Hash(), "err", err)
		if !errors.Is(err, consensus.ErrFutureBlock) {
			f.dropPeer(peer)
		}
		return err
	}
	for _, b := range ancestors {
		f.held.Remove(b.Hash())
	}
	if _, err := f.insertChain(ancestors); err != nil {
		log.Debug("Held block import failed", "number", ancestors[0].Number(), "count", len(ancestors), "err", err)
		return err
	}
	// Peers that hold blocks too need these before the one built on them.
	for _, b := range ancestors {
		f.broadcastBlock(b, true)
	}
	return nil
}

// finish ends the handling of a held block, or of one built on held blocks, with
// the given outcome. A block ahead of the local clock is queued again once its
// timestamp has passed. It counts as queued until then, so a peer can have no
// more than blockLimit of them waiting.
func (f *BlockFetcher) finish(peer string, block *types.Block, err error) {
	now := time.Now()
	retry := errors.Is(err, consensus.ErrFutureBlock) && block.Time() <= uint64(now.Unix())+maxFutureWait
	if retry {
		timer := time.NewTimer(time.Unix(int64(block.Time()), 0).Sub(now))
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-f.quit:
			return
		}
	}
	select {
	case f.done <- block.Hash():
	case <-f.quit:
		return
	}
	if retry {
		f.Enqueue(peer, block)
	}
}

// importBlocks inserts a block into the local chain on a goroutine.
func (f *BlockFetcher) importBlocks(peer string, block *types.Block) {
	hash := block.Hash()

	// The encoding allows the withdrawals list to be left out. Fill in the empty
	// list the header commits to, so the block is relayed and stored complete.
	if block.Withdrawals() == nil && block.Header().EmptyWithdrawalsHash() {
		block = block.WithWithdrawals([]*types.Withdrawal{})
	}
	ancestors := f.heldAncestors(block)
	if f.hold != nil && f.hold(block.Header()) {
		// Not on a goroutine: the block built on it may be next in the queue.
		err := f.holdBlock(peer, block, ancestors)
		go f.finish(peer, block, err)
		return
	}
	log.Debug("Importing propagated block", "peer", peer, "number", block.Number(), "hash", hash)
	go func() {
		if len(ancestors) > 0 {
			if err := f.importHeld(peer, ancestors, block); err != nil {
				f.finish(peer, block, err)
				return
			}
		}
		defer func() { f.done <- hash }()

		parent := f.getBlock(block.ParentHash())
		if parent == nil {
			log.Debug("Unknown parent of propagated block", "peer", peer, "number", block.Number(), "hash", hash, "parent", block.ParentHash())
			return
		}
		switch err := f.verifyHeader(block.Header()); {
		case err == nil:
			blockBroadcastOutTimer.UpdateSince(block.ReceivedAt)
			go f.broadcastBlock(block, true)
		case errors.Is(err, consensus.ErrFutureBlock):
			// Future block: don't fail, but don't propagate either.
		default:
			log.Debug("Propagated block verification failed", "peer", peer, "number", block.Number(), "hash", hash, "err", err)
			f.dropPeer(peer)
			return
		}
		if _, err := f.insertChain(types.Blocks{block}); err != nil {
			log.Debug("Propagated block import failed", "peer", peer, "number", block.Number(), "hash", hash, "err", err)
			return
		}
		blockAnnounceOutTimer.UpdateSince(block.ReceivedAt)
		go f.broadcastBlock(block, false)

		if f.importedHook != nil {
			f.importedHook(nil, block)
		}
	}()
}

// forgetHash removes all traces of a block announcement from the internal state.
func (f *BlockFetcher) forgetHash(hash common.Hash) {
	if announceMap, ok := f.announced[hash]; ok {
		for _, announce := range announceMap {
			f.announces[announce.origin]--
			if f.announces[announce.origin] <= 0 {
				delete(f.announces, announce.origin)
			}
		}
		delete(f.announced, hash)
		if f.announceChangeHook != nil {
			f.announceChangeHook(hash, false)
		}
	}
	if announce := f.fetching[hash]; announce != nil {
		f.announces[announce.origin]--
		if f.announces[announce.origin] <= 0 {
			delete(f.announces, announce.origin)
		}
		delete(f.fetching, hash)
	}
	for _, announce := range f.fetched[hash] {
		f.announces[announce.origin]--
		if f.announces[announce.origin] <= 0 {
			delete(f.announces, announce.origin)
		}
	}
	delete(f.fetched, hash)
	if announce := f.completing[hash]; announce != nil {
		f.announces[announce.origin]--
		if f.announces[announce.origin] <= 0 {
			delete(f.announces, announce.origin)
		}
		delete(f.completing, hash)
	}
}

// forgetBlock removes all traces of a queued block from the internal state.
func (f *BlockFetcher) forgetBlock(hash common.Hash) {
	if insert := f.queued[hash]; insert != nil {
		f.queues[insert.origin]--
		if f.queues[insert.origin] == 0 {
			delete(f.queues, insert.origin)
		}
		delete(f.queued, hash)
	}
}

// unpackBlockBodies converts the lazily-decoded eth.BlockBody list into
// concrete typed slices that the fetcher can match against announced headers.
func unpackBlockBodies(bodies []eth.BlockBody) ([][]*types.Transaction, [][]*types.Header, [][]*types.Withdrawal, error) {
	txs := make([][]*types.Transaction, len(bodies))
	uncles := make([][]*types.Header, len(bodies))
	withdrawals := make([][]*types.Withdrawal, len(bodies))
	for i := range bodies {
		t, err := bodies[i].Transactions.Items()
		if err != nil {
			return nil, nil, nil, err
		}
		u, err := bodies[i].Uncles.Items()
		if err != nil {
			return nil, nil, nil, err
		}
		txs[i] = t
		uncles[i] = u
		if bodies[i].Withdrawals != nil {
			w, err := bodies[i].Withdrawals.Items()
			if err != nil {
				return nil, nil, nil, err
			}
			withdrawals[i] = w
		}
	}
	return txs, uncles, withdrawals, nil
}
