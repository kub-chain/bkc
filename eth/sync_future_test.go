package eth

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
)

// TestSyncFutureHeads checks that peers whose heads are ahead of the local clock
// do not keep a node from syncing with the peers behind them, however many they
// are, also when the peer behind them was put last itself, before or after them.
func TestSyncFutureHeads(t *testing.T) {
	gspec := &core.Genesis{Config: params.TestChainConfig, Difficulty: big.NewInt(1), Timestamp: uint64(time.Now().Unix()) - 1000}
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, ethash.NewFullFaker(), 10, func(i int, b *core.BlockGen) { b.SetDifficulty(common.Big1) })

	for _, tt := range []struct {
		started bool
		last    []byte // peers put last beforehand, in this order; 1 is the good one
	}{
		{started: false},
		{started: true},
		{started: false, last: []byte{1}},
		{started: true, last: []byte{1}},
		{started: false, last: []byte{2, 3, 4, 5, 6, 7, 8, 9, 1}},
		{started: true, last: []byte{2, 3, 4, 5, 6, 7, 8, 9, 1}},
	} {
		db := rawdb.NewMemoryDatabase()
		chain, err := core.NewBlockChain(db, gspec, clockEngine{longExtraEngine{ethash.NewFullFaker()}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer chain.Stop()
		if _, err := chain.InsertChain(blocks[:3]); err != nil {
			t.Fatal(err)
		}
		h, err := newHandler(&handlerConfig{Database: db, Chain: chain, TxPool: newTestTxPool(), Network: 1, Sync: ethconfig.FullSync})
		if err != nil {
			t.Fatal(err)
		}
		cs := &chainSyncer{handler: h}
		local := blocks[3].Header()
		localTd := big.NewInt(5)

		// A peer that serves the given headers on top of the local head.
		add := func(id byte, headers []*types.Header) {
			app, net := p2p.MsgPipe()
			t.Cleanup(func() { app.Close(); net.Close() })
			peer := eth.NewPeer(eth.ETH69, p2p.NewPeerPipe(enode.ID{id}, "", nil, app), app, nil, nil)
			t.Cleanup(peer.Close)
			go eth.Handle((*ethHandler)(h), peer)
			go func() {
				for {
					msg, err := net.ReadMsg()
					if err != nil {
						return
					}
					var req eth.GetBlockHeadersPacket
					if msg.Code == eth.GetBlockHeadersMsg && msg.Decode(&req) == nil {
						out := []*types.Header{}
						for i, h := range headers {
							if req.Origin.Hash != (common.Hash{}) && h.Hash() != req.Origin.Hash || req.Origin.Hash == (common.Hash{}) && h.Number.Uint64() != req.Origin.Number {
								continue
							}
							for n := 0; n < int(req.Amount) && i >= 0 && i < len(headers); n++ {
								out = append(out, headers[i])
								if req.Reverse {
									i--
								} else {
									i++
								}
							}
							break
						}
						p2p.Send(net, eth.BlockHeadersMsg, []any{req.RequestId, out})
					}
					var breq eth.GetBlockBodiesPacket
					if msg.Code == eth.GetBlockBodiesMsg && msg.Decode(&breq) == nil {
						p2p.Send(net, eth.BlockBodiesMsg, []any{breq.RequestId, make([]eth.BlockBody, len(breq.GetBlockBodiesRequest))})
					}
					msg.Discard()
				}
			}()
			head := headers[len(headers)-1]
			peer.SetHead(head.Hash(), weigh(localTd, headers))
			if err := h.peers.registerPeer(peer, nil); err != nil {
				t.Fatal(err)
			}
			if id == 1 {
				if err := h.downloader.RegisterPeer(peer.ID(), eth.ETH69, peer); err != nil {
					t.Fatal(err)
				}
			}
		}
		var real []*types.Header
		for _, b := range blocks[4:] {
			real = append(real, b.Header())
		}
		var all []*types.Header
		for _, b := range blocks {
			all = append(all, b.Header())
		}
		add(1, all)
		h.peers.peer(enode.ID{1}.String()).SetHead(real[len(real)-1].Hash(), weigh(localTd, real))
		if !tt.started {
			if _, err := chain.InsertChain(blocks[3:4]); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := h.downloader.BeaconSync(local, nil); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 250 && (chain.CurrentBlock().Number.Uint64() != 4 || h.downloader.Synchronising()); i++ {
				time.Sleep(20 * time.Millisecond)
			}
			cs.skeletonStarted = true
		}
		for id := byte(2); id < 2+2*maxSyncCandidates; id++ {
			var fake []*types.Header
			parent := local
			for i := 0; i < 20; i++ {
				f := &types.Header{ParentHash: parent.Hash(), Number: new(big.Int).Add(parent.Number, common.Big1), Difficulty: common.Big2, GasLimit: parent.GasLimit, Time: uint64(time.Now().Unix()) + 1000 + uint64(i), Extra: []byte{id}}
				fake = append(fake, f)
				parent = f
			}
			add(id, fake)
		}

		for _, id := range tt.last {
			cs.tryLast(enode.ID{id}.String())
		}
		reached := 0
		for call := 1; call <= 12 && reached == 0; call++ {
			cs.startSync()
			for i := 0; i < 10 && reached == 0; i++ {
				if s := h.downloader.SkeletonHead(); s != nil && s.Hash() == real[len(real)-1].Hash() {
					reached = call
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if reached == 0 || reached > 3 {
			t.Errorf("skeleton started %v, put last %v: real head targeted at call %d (0: never), want 3 at most", tt.started, tt.last, reached)
		}
	}
}
