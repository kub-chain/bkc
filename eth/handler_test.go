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

package eth

import (
	"maps"
	"math/big"
	"math/rand"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

var (
	// testKey is a private key to use for funding a tester account.
	testKey, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")

	// testAddr is the Ethereum address of the tester account.
	testAddr = crypto.PubkeyToAddress(testKey.PublicKey)
)

// testTxPool is a mock transaction pool that blindly accepts all transactions.
// Its goal is to get around setting up a valid statedb for the balance and nonce
// checks.
type testTxPool struct {
	pool map[common.Hash]*types.Transaction // Hash map of collected transactions

	txFeed event.Feed   // Notification feed to allow waiting for inclusion
	lock   sync.RWMutex // Protects the transaction pool
}

// newTestTxPool creates a mock transaction pool.
func newTestTxPool() *testTxPool {
	return &testTxPool{
		pool: make(map[common.Hash]*types.Transaction),
	}
}

// Has returns an indicator whether txpool has a transaction
// cached with the given hash.
func (p *testTxPool) Has(hash common.Hash) bool {
	p.lock.Lock()
	defer p.lock.Unlock()

	return p.pool[hash] != nil
}

// Get retrieves the transaction from local txpool with given
// tx hash.
func (p *testTxPool) Get(hash common.Hash) *types.Transaction {
	p.lock.Lock()
	defer p.lock.Unlock()
	return p.pool[hash]
}

// Get retrieves the transaction from local txpool with given
// tx hash.
func (p *testTxPool) GetRLP(hash common.Hash) []byte {
	p.lock.Lock()
	defer p.lock.Unlock()

	tx := p.pool[hash]
	if tx != nil {
		blob, _ := rlp.EncodeToBytes(tx)
		return blob
	}
	return nil
}

// GetMetadata returns the transaction type and transaction size with the given
// hash.
func (p *testTxPool) GetMetadata(hash common.Hash) *txpool.TxMetadata {
	p.lock.Lock()
	defer p.lock.Unlock()

	tx := p.pool[hash]
	if tx != nil {
		return &txpool.TxMetadata{
			Type: tx.Type(),
			Size: tx.Size(),
		}
	}
	return nil
}

// Add appends a batch of transactions to the pool, and notifies any
// listeners if the addition channel is non nil
func (p *testTxPool) Add(txs []*types.Transaction, sync bool) []error {
	p.lock.Lock()
	defer p.lock.Unlock()

	for _, tx := range txs {
		p.pool[tx.Hash()] = tx
	}
	p.txFeed.Send(core.NewTxsEvent{Txs: txs})
	return make([]error, len(txs))
}

// Pending returns all the transactions known to the pool
func (p *testTxPool) Pending(filter txpool.PendingFilter) (map[common.Address][]*txpool.LazyTransaction, int) {
	p.lock.RLock()
	defer p.lock.RUnlock()

	var count int
	batches := make(map[common.Address][]*types.Transaction)
	for _, tx := range p.pool {
		from, _ := types.Sender(types.HomesteadSigner{}, tx)
		batches[from] = append(batches[from], tx)
	}
	for _, batch := range batches {
		sort.Sort(types.TxByNonce(batch))
	}
	pending := make(map[common.Address][]*txpool.LazyTransaction)
	for addr, batch := range batches {
		for _, tx := range batch {
			pending[addr] = append(pending[addr], &txpool.LazyTransaction{
				Hash:      tx.Hash(),
				Tx:        tx,
				Time:      tx.Time(),
				GasFeeCap: uint256.MustFromBig(tx.GasFeeCap()),
				GasTipCap: uint256.MustFromBig(tx.GasTipCap()),
				Gas:       tx.Gas(),
				BlobGas:   tx.BlobGas(),
			})
			count++
		}
	}
	return pending, count
}

// SubscribeTransactions should return an event subscription of NewTxsEvent and
// send events to the given channel.
func (p *testTxPool) SubscribeTransactions(ch chan<- core.NewTxsEvent, reorgs bool) event.Subscription {
	return p.txFeed.Subscribe(ch)
}

// FilterType should check whether the pool supports the given type of transactions.
func (p *testTxPool) FilterType(kind byte) bool {
	switch kind {
	case types.LegacyTxType, types.AccessListTxType, types.DynamicFeeTxType, types.BlobTxType, types.SetCodeTxType:
		return true
	}
	return false
}

// testHandler is a live implementation of the Ethereum protocol handler, just
// preinitialized with some sane testing defaults and the transaction pool mocked
// out.
type testHandler struct {
	db      ethdb.Database
	chain   *core.BlockChain
	txpool  *testTxPool
	handler *handler
}

// newTestHandler creates a new handler for testing purposes with no blocks.
func newTestHandler(mode ethconfig.SyncMode) *testHandler {
	return newTestHandlerWithBlocks(0, mode)
}

// newTestHandlerWithBlocks creates a new handler for testing purposes, with a
// given number of initial blocks.
func newTestHandlerWithBlocks(blocks int, mode ethconfig.SyncMode) *testHandler {
	// Create a database pre-initialize with a genesis block
	db := rawdb.NewMemoryDatabase()
	gspec := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc:  types.GenesisAlloc{testAddr: {Balance: big.NewInt(1000000)}},
	}
	chain, _ := core.NewBlockChain(db, gspec, ethash.NewFaker(), nil)

	_, bs, _ := core.GenerateChainWithGenesis(gspec, ethash.NewFaker(), blocks, nil)
	if _, err := chain.InsertChain(bs); err != nil {
		panic(err)
	}
	txpool := newTestTxPool()

	handler, _ := newHandler(&handlerConfig{
		Database:   db,
		Chain:      chain,
		TxPool:     txpool,
		Network:    1,
		Sync:       mode,
		BloomCache: 1,
	})
	handler.Start(1000)

	return &testHandler{
		db:      db,
		chain:   chain,
		txpool:  txpool,
		handler: handler,
	}
}

// close tears down the handler and all its internal constructs.
func (b *testHandler) close() {
	b.handler.Stop()
	b.chain.Stop()
}

func TestBroadcastChoice(t *testing.T) {
	self := enode.HexID("1111111111111111111111111111111111111111111111111111111111111111")
	choice49 := newBroadcastChoice(self, [16]byte{1})
	choice50 := newBroadcastChoice(self, [16]byte{1})

	// Create test peers and random tx sender addresses.
	rand := rand.New(rand.NewSource(33))
	txsenders := make([]common.Address, 400)
	for i := range txsenders {
		rand.Read(txsenders[i][:])
	}
	peers := createTestPeers(rand, 50)
	defer closePeers(peers)

	// Evaluate choice49 first.
	expectedCount := 7 // sqrt(49)
	var chosen49 = make([]map[*ethPeer]struct{}, len(txsenders))
	for i, txSender := range txsenders {
		set := choice49.choosePeers(peers[:49], txSender)
		chosen49[i] = maps.Clone(set)

		// Sanity check choices. Here we check that the function selects different peers
		// for different transaction senders.
		if len(set) != expectedCount {
			t.Fatalf("choice49 produced wrong count %d, want %d", len(set), expectedCount)
		}
		if i > 0 && maps.Equal(set, chosen49[i-1]) {
			t.Errorf("choice49 for tx %d is equal to tx %d", i, i-1)
		}
	}

	// Evaluate choice50 for the same peers and transactions. It should always yield more
	// peers than choice49, and the chosen set should be a superset of choice49's.
	for i, txSender := range txsenders {
		set := choice50.choosePeers(peers[:50], txSender)
		if len(set) < len(chosen49[i]) {
			t.Errorf("for tx %d, choice50 has less peers than choice49", i)
		}
		for p := range chosen49[i] {
			if _, ok := set[p]; !ok {
				t.Errorf("for tx %d, choice50 did not choose peer %v, but choice49 did", i, p.ID())
			}
		}
	}
}

func BenchmarkBroadcastChoice(b *testing.B) {
	b.Run("50", func(b *testing.B) {
		benchmarkBroadcastChoice(b, 50)
	})
	b.Run("200", func(b *testing.B) {
		benchmarkBroadcastChoice(b, 200)
	})
	b.Run("500", func(b *testing.B) {
		benchmarkBroadcastChoice(b, 500)
	})
}

// This measures the overhead of sending one transaction to N peers.
func benchmarkBroadcastChoice(b *testing.B, npeers int) {
	rand := rand.New(rand.NewSource(33))
	peers := createTestPeers(rand, npeers)
	defer closePeers(peers)

	txsenders := make([]common.Address, b.N)
	for i := range txsenders {
		rand.Read(txsenders[i][:])
	}

	self := enode.HexID("1111111111111111111111111111111111111111111111111111111111111111")
	choice := newBroadcastChoice(self, [16]byte{1})

	b.ResetTimer()
	for i := range b.N {
		set := choice.choosePeers(peers, txsenders[i])
		if len(set) == 0 {
			b.Fatal("empty result")
		}
	}
}

func createTestPeers(rand *rand.Rand, n int) []*ethPeer {
	peers := make([]*ethPeer, n)
	for i := range peers {
		var id enode.ID
		rand.Read(id[:])
		p2pPeer := p2p.NewPeer(id, "test", nil)
		ep := eth.NewPeer(eth.ETH69, p2pPeer, nil, nil, nil)
		peers[i] = &ethPeer{Peer: ep}
	}
	return peers
}

func closePeers(peers []*ethPeer) {
	for _, p := range peers {
		p.Close()
	}
}

// TestSelectBroadcastPeers verifies that every trusted peer receives a full
// block propagation, and that the square-root sample is drawn from the
// remaining peers on top of them rather than from the whole set.
func TestSelectBroadcastPeers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		peers     int
		trusted   int
		wantTotal int
	}{
		{name: "no peers", peers: 0, trusted: 0, wantTotal: 0},
		{name: "no trusted peers", peers: 16, trusted: 0, wantTotal: 4},
		{name: "all trusted peers", peers: 9, trusted: 9, wantTotal: 9},
		{name: "mixed", peers: 20, trusted: 4, wantTotal: 8}, // 4 trusted + sqrt(16)
		{name: "single trusted peer", peers: 1, trusted: 1, wantTotal: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			peers := make([]*ethPeer, tt.peers)
			isTrusted := make(map[*ethPeer]bool, tt.trusted)
			for i := range peers {
				peers[i] = new(ethPeer)
				if i < tt.trusted {
					isTrusted[peers[i]] = true
				}
			}
			transfer := selectBroadcastPeers(peers, func(p *ethPeer) bool { return isTrusted[p] })
			if len(transfer) != tt.wantTotal {
				t.Errorf("transfer size mismatch: have %d, want %d", len(transfer), tt.wantTotal)
			}
			selected := make(map[*ethPeer]bool, len(transfer))
			for _, peer := range transfer {
				if selected[peer] {
					t.Fatalf("peer selected twice")
				}
				selected[peer] = true
			}
			// Every trusted peer must be in the selection, and the sqrt sample
			// must come on top of them rather than out of their budget.
			for peer := range isTrusted {
				if !selected[peer] {
					t.Errorf("trusted peer not selected for propagation")
				}
			}
		})
	}
}

// longExtraEngine is a fake ethash that leaves room for a seal in the extra-data.
type longExtraEngine struct{ *ethash.Ethash }

func (longExtraEngine) VerifyHeader(consensus.ChainHeaderReader, *types.Header) error { return nil }

// TestNewBlockStrictSeal checks that a block from a peer is imported only with
// its seal in strict form, or once the chain has been built on it.
func TestNewBlockStrictSeal(t *testing.T) {
	config := *params.TestChainConfig
	config.Clique = &params.CliqueConfig{Period: 1, Epoch: 30000}
	gspec := &core.Genesis{Config: &config, Difficulty: big.NewInt(1), ExtraData: make([]byte, 32+20+65)}
	engine := longExtraEngine{ethash.NewFullFaker()}

	makeChain := func(s byte) []*types.Block {
		_, blocks, _ := core.GenerateChainWithGenesis(gspec, engine, 2, func(i int, b *core.BlockGen) {
			extra := make([]byte, 32+65)
			if i == 0 {
				extra[32+32] = s
			}
			b.SetExtra(extra)
		})
		return blocks
	}
	strict, loose := makeChain(0x01), makeChain(0xf0)

	db := rawdb.NewMemoryDatabase()
	chain, err := core.NewBlockChain(db, gspec, engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	h, err := newHandler(&handlerConfig{Database: db, Chain: chain, TxPool: newTestTxPool(), Network: 1, Sync: ethconfig.FullSync})
	if err != nil {
		t.Fatal(err)
	}
	h.Start(1000)
	defer h.Stop()

	has := func(b *types.Block) bool { return chain.HasBlock(b.Hash(), b.NumberU64()) }
	h.blockFetcher.Enqueue("peer", loose[0])
	h.blockFetcher.Enqueue("peer", strict[0])
	for i := 0; i < 100 && !has(strict[0]); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !has(strict[0]) {
		t.Fatal("block with a strict seal not imported")
	}
	time.Sleep(100 * time.Millisecond)
	if has(loose[0]) {
		t.Fatal("block without a strict seal imported")
	}
	h.blockFetcher.Enqueue("peer", loose[1])
	for i := 0; i < 100 && !has(loose[1]); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if head := chain.CurrentBlock().Hash(); head != loose[1].Hash() {
		t.Fatalf("head %x, want the block built on the one without a strict seal", head)
	}
}

// Tests that only blocks whose withdrawals match the header are propagated.
func TestBroadcastBlockWithdrawals(t *testing.T) {
	handler := newTestHandler(ethconfig.FullSync)
	defer handler.close()

	for _, tt := range []struct {
		name            string
		withdrawalsHash *common.Hash
		withdrawals     []*types.Withdrawal
		want            bool
	}{
		{"hash and empty list", &types.EmptyWithdrawalsHash, []*types.Withdrawal{}, true},
		{"hash and no list", &types.EmptyWithdrawalsHash, nil, false},
		{"hash and other list", &types.EmptyWithdrawalsHash, []*types.Withdrawal{{Index: 1}}, false},
		{"no hash and no list", nil, nil, true},
		{"no hash and empty list", nil, []*types.Withdrawal{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			local, remote := p2p.MsgPipe()
			defer local.Close()
			defer remote.Close()

			peer := eth.NewPeer(eth.ETH66, p2p.NewPeer(enode.ID{1}, "", nil), local, handler.txpool, handler.chain.Config())
			defer peer.Close()
			if err := handler.handler.peers.registerPeer(peer, nil); err != nil {
				t.Fatal(err)
			}
			defer handler.handler.peers.unregisterPeer(peer.ID())

			block := types.NewBlockWithHeader(&types.Header{
				ParentHash:      handler.chain.Genesis().Hash(),
				Number:          big.NewInt(1),
				Difficulty:      big.NewInt(1),
				WithdrawalsHash: tt.withdrawalsHash,
			}).WithBody(types.Body{Withdrawals: tt.withdrawals})
			handler.handler.BroadcastBlock(block, true)

			if have := peer.KnownBlock(block.Hash()); have != tt.want {
				t.Fatalf("block propagated: have %v, want %v", have, tt.want)
			}
		})
	}
}
