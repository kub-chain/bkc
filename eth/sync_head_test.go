// Copyright 2026 The go-ethereum Authors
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
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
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

// TestCheckHead checks the total difficulty a peer announces against the head
// it serves before the syncer targets it: exactly, when the head's parent is
// known, and against the most a chain of that length can weigh otherwise.
func TestCheckHead(t *testing.T) {
	// The fake ethash accepts any seal.
	gspec := &core.Genesis{Config: params.TestChainConfig, Difficulty: big.NewInt(1)}
	db := rawdb.NewMemoryDatabase()
	chain, err := core.NewBlockChain(db, gspec, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, ethash.NewFaker(), 4, nil)
	if _, err := chain.InsertChain(blocks); err != nil {
		t.Fatal(err)
	}
	cs := &chainSyncer{handler: &handler{chain: chain, database: db}}

	// The block after the local head: its parent is known.
	head := chain.CurrentBlock()
	next := &types.Header{
		ParentHash: head.Hash(),
		Number:     new(big.Int).Add(head.Number, common.Big1),
		GasLimit:   head.GasLimit,
		Time:       head.Time + 10,
		BaseFee:    head.BaseFee,
	}
	next.Difficulty = chain.Engine().CalcDifficulty(chain, next.Time, head)
	exact := new(big.Int).Add(chain.GetTd(head.Hash(), head.Number.Uint64()), next.Difficulty)
	if target, err := cs.checkHead(nil, next, exact, false); err != nil || target != next {
		t.Errorf("exact td: have target %v err %v, want the head", target, err)
	}
	if _, err := cs.checkHead(nil, next, new(big.Int).Add(exact, common.Big1), false); err == nil {
		t.Error("td above the parent's plus the head's difficulty accepted")
	}
	// The weight adds up, but the header itself is invalid.
	bad := types.CopyHeader(next)
	bad.Difficulty = new(big.Int).Add(next.Difficulty, common.Big1)
	if _, err := cs.checkHead(nil, bad, new(big.Int).Add(exact, common.Big1), false); err == nil {
		t.Error("invalid head accepted")
	}

	// A head whose parent is unknown: at most 2 per block over genesis.
	far := &types.Header{ParentHash: common.Hash{0x01}, Number: big.NewInt(1000), Difficulty: big.NewInt(2)}
	limit := big.NewInt(1 + 2*1000)
	if _, err := cs.checkHead(newFakeSource("unlinked", far), far, limit, false); err == nil {
		t.Error("head with a parent not on the local chain accepted")
	}
	if _, err := cs.checkHead(nil, far, new(big.Int).Add(limit, common.Big1), false); err == nil {
		t.Error("td above what 1000 blocks can weigh accepted")
	}
}

// fakeSource serves headers out of a fixed set, like a peer would.
type fakeSource struct {
	id      string
	headers map[common.Hash]*types.Header
}

func newFakeSource(id string, headers ...*types.Header) *fakeSource {
	s := &fakeSource{id: id, headers: make(map[common.Hash]*types.Header)}
	for _, h := range headers {
		s.headers[h.Hash()] = h
	}
	return s
}

func (s *fakeSource) ID() string { return s.id }

func (s *fakeSource) ancestors(hash common.Hash, amount int) ([]*types.Header, error) {
	var out []*types.Header
	for h, ok := s.headers[hash]; ok && len(out) < amount; h, ok = s.headers[h.ParentHash] {
		out = append(out, h)
	}
	return out, nil
}

// TestCheckHeadUnknownParent checks that a head whose parent the node lacks
// becomes a sync target only once it is tied to the local chain by headers the
// announcing peer links down to it and that verify, and that a head too far
// ahead for that is taken only from a trusted peer.
func TestCheckHeadUnknownParent(t *testing.T) {
	gspec := &core.Genesis{Config: params.TestChainConfig, Difficulty: big.NewInt(1)}
	db := rawdb.NewMemoryDatabase()
	chain, err := core.NewBlockChain(db, gspec, ethash.NewFaker(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()

	// The remote chain is longer than maxHeadVerifyGap; the node has its first 4.
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, ethash.NewFaker(), maxHeadVerifyGap+100, nil)
	if _, err := chain.InsertChain(blocks[:4]); err != nil {
		t.Fatal(err)
	}
	cs := &chainSyncer{handler: &handler{chain: chain, database: db}}

	remote := make([]*types.Header, len(blocks))
	for i, b := range blocks {
		remote[i] = b.Header()
	}
	localTd := new(big.Int).Set(chain.GetTd(chain.CurrentBlock().Hash(), chain.CurrentBlock().Number.Uint64()))
	src := newFakeSource("src", remote...)

	// A head within reach: remote block 40, linked and verified through the
	// announcing peer, is the target itself.
	near := remote[39]
	td := weigh(localTd, remote[4:40])
	if target, err := cs.checkUnlinkedHead(src, near, td, false); err != nil || target != near {
		t.Errorf("real head: have target %v err %v, want the head", target, err)
	}
	if _, err := cs.checkUnlinkedHead(src, near, new(big.Int).Add(td, common.Big1), false); err == nil {
		t.Error("real head with an inflated td accepted")
	}

	// A head with a parent not on the local chain: the peer cannot link it.
	unlinked := types.CopyHeader(near)
	unlinked.ParentHash = common.Hash{0x01}
	if _, err := cs.checkUnlinkedHead(newFakeSource("unlinked", unlinked), unlinked, td, false); err == nil {
		t.Error("head with a parent not on the local chain accepted")
	}

	// A chain that links, but whose headers do not verify.
	invalid := make([]*types.Header, len(remote))
	for i, h := range remote {
		invalid[i] = types.CopyHeader(h)
	}
	invalid[20].Difficulty = new(big.Int).Add(invalid[20].Difficulty, common.Big1)
	for i := 21; i < len(invalid); i++ {
		invalid[i].ParentHash = invalid[i-1].Hash()
	}
	if _, err := cs.checkUnlinkedHead(newFakeSource("invalid", invalid...), invalid[39], weigh(localTd, invalid[4:40]), false); err == nil {
		t.Error("linked chain with an invalid header accepted")
	}

	// A peer that serves ancestors which do not link.
	broken := newFakeSource("broken", remote...)
	delete(broken.headers, remote[30].Hash())
	broken.headers[remote[30].Hash()] = remote[29]
	if _, err := cs.checkUnlinkedHead(broken, near, td, false); err == nil {
		t.Error("head over a broken link accepted")
	}

	// A head too far ahead to link is the target if a trusted peer announced
	// it, and refused, without pulling headers, if an untrusted one did.
	head := remote[len(remote)-1]
	headTd := weigh(localTd, remote[4:])
	if target, err := cs.checkUnlinkedHead(src, head, headTd, true); err != nil || target != head {
		t.Errorf("far head from a trusted peer: have target %v err %v, want the head", target, err)
	}
	if _, err := cs.checkUnlinkedHead(src, head, headTd, false); !errors.Is(err, errUntrustedFarHead) {
		t.Errorf("far head from an untrusted peer: have err %v, want %v", err, errUntrustedFarHead)
	}
	farUnlinked := &types.Header{ParentHash: common.Hash{0x02}, Number: big.NewInt(4 + maxHeadVerifyGap + 1), Difficulty: big.NewInt(2)}
	if _, err := cs.checkUnlinkedHead(newFakeSource("unlinked", farUnlinked), farUnlinked, big.NewInt(1000), false); !errors.Is(err, errUntrustedFarHead) {
		t.Errorf("far unlinked head from an untrusted peer: have err %v, want %v", err, errUntrustedFarHead)
	}
	// A trusted peer does not lift the checks on a head within reach.
	if _, err := cs.checkUnlinkedHead(newFakeSource("unlinked", unlinked), unlinked, td, true); err == nil {
		t.Error("near head with a parent not on the local chain accepted from a trusted peer")
	}
}

// TestSyncPassOver checks that a peer passed over stays connected yet is not
// a sync candidate for syncPenalty.
func TestSyncPassOver(t *testing.T) {
	cs := &chainSyncer{handler: &handler{}}
	cs.passOver("a")
	if !cs.isPenalized("a") || cs.isPenalized("b") {
		t.Fatal("pass-over not applied to the right peer")
	}
}

// TestSyncPenalty checks that a peer whose head failed its check is passed
// over for syncPenalty, also after it reconnects under the same ID.
func TestSyncPenalty(t *testing.T) {
	cs := &chainSyncer{handler: &handler{}}
	if cs.isPenalized("a") {
		t.Fatal("unknown peer penalized")
	}
	cs.penalize("a")
	if !cs.isPenalized("a") || cs.isPenalized("b") {
		t.Fatal("penalty not applied to the right peer")
	}
	cs.penalized["a"] = time.Now().Add(-time.Second)
	if cs.isPenalized("a") {
		t.Fatal("expired penalty still applies")
	}
}

// TestSyncVouched checks when an untrusted peer's head too far ahead to verify
// is taken: not while a trusted peer is connected, but with no trusted nodes
// configured or none of them connected, as before.
func TestSyncVouched(t *testing.T) {
	app, net := p2p.MsgPipe()
	defer app.Close()
	defer net.Close()
	peer := eth.NewPeer(eth.ETH69, p2p.NewPeerPipe(enode.ID{1}, "", nil, app), app, nil, nil)
	defer peer.Close()

	online := true
	cs := &chainSyncer{handler: &handler{}, trustedOnline: func() bool { return online }}
	if cs.vouched(peer) {
		t.Error("untrusted peer vouched for while a trusted peer is connected")
	}
	online = false
	if !cs.vouched(peer) {
		t.Error("peer not vouched for with no trusted peer connected")
	}
	online = true
	cs.handler.noTrusted = true
	if !cs.vouched(peer) {
		t.Error("peer not vouched for without trusted nodes configured")
	}
	// Without the hook, an empty peer set has no trusted peer connected.
	if !(&chainSyncer{handler: &handler{}}).vouched(peer) {
		t.Error("peer not vouched for with no peers connected")
	}
}

// TestSyncTrustedFirst checks that trusted peers are tried before the others,
// each group keeping its heaviest-first order, and that the order is left as
// it is without trusted peers.
func TestSyncTrustedFirst(t *testing.T) {
	peers := make([]*eth.Peer, 5)
	for i := range peers {
		app, net := p2p.MsgPipe()
		defer app.Close()
		defer net.Close()
		peers[i] = eth.NewPeer(eth.ETH69, p2p.NewPeerPipe(enode.ID{byte(i)}, "", nil, app), app, nil, nil)
		defer peers[i].Close()
	}
	ids := func(ps []*eth.Peer) []byte {
		out := make([]byte, len(ps))
		for i, p := range ps {
			out[i] = p.Node().ID()[0]
		}
		return out
	}
	tests := []struct {
		trusted []byte
		want    []byte
	}{
		{trusted: nil, want: []byte{0, 1, 2, 3, 4}},
		{trusted: []byte{3}, want: []byte{3, 0, 1, 2, 4}},
		{trusted: []byte{4, 1}, want: []byte{1, 4, 0, 2, 3}},
		{trusted: []byte{0, 1, 2, 3, 4}, want: []byte{0, 1, 2, 3, 4}},
	}
	for _, tt := range tests {
		trusted := make(map[byte]bool)
		for _, id := range tt.trusted {
			trusted[id] = true
		}
		got := slices.Clone(peers) // heaviest first: 0, 1, 2, 3, 4
		moveFirst(got, func(p *eth.Peer) bool { return trusted[p.Node().ID()[0]] })
		if !slices.Equal(ids(got), tt.want) {
			t.Errorf("trusted %v: order %v, want %v", tt.trusted, ids(got), tt.want)
		}
	}
}

// TestStrictTip checks where a run of headers is cut: at the last one accepted
// by strict that links to the first, keeping the ones below it in any form.
func TestStrictTip(t *testing.T) {
	loose := make(map[common.Hash]bool)
	run := func(forms string) []*types.Header {
		var out []*types.Header
		for i, f := range forms {
			h := &types.Header{Number: big.NewInt(int64(i + 10)), Difficulty: big.NewInt(2), Extra: []byte(forms)}
			if i > 0 {
				h.ParentHash = out[i-1].Hash()
			}
			loose[h.Hash()] = f == 'l'
			out = append(out, h)
		}
		return out
	}
	strict := func(h *types.Header) bool { return !loose[h.Hash()] }
	for forms, want := range map[string]int{"": 0, "s": 1, "l": 0, "ls": 2, "sl": 1, "lls": 3, "lsl": 2, "ll": 0, "slsl": 3} {
		if have := len(strictTip(run(forms), strict)); have != want {
			t.Errorf("%q: kept %d headers, want %d", forms, have, want)
		}
	}
	// A header that does not link to the one below it does not count.
	unlinked := append(run("l"), run("ss")[1])
	if have := len(strictTip(unlinked, strict)); have != 0 {
		t.Errorf("unlinked: kept %d headers, want 0", have)
	}
}

// TestFetchHead checks that a peer's head comes with the headers above it, up to
// maxHeadersAboveHead of them, in a single request.
func TestFetchHead(t *testing.T) {
	const height = 2 * maxHeadersAboveHead
	full := newTestHandlerWithBlocks(height, ethconfig.FullSync)
	defer full.close()

	app, net := p2p.MsgPipe()
	defer app.Close()
	defer net.Close()
	local := eth.NewPeer(eth.ETH69, p2p.NewPeerPipe(enode.ID{1}, "", nil, app), app, nil, nil)
	remote := eth.NewPeer(eth.ETH69, p2p.NewPeerPipe(enode.ID{2}, "", nil, net), net, full.txpool, nil)
	defer local.Close()
	defer remote.Close()
	go eth.Handle((*ethHandler)(full.handler), local)
	go eth.Handle((*ethHandler)(full.handler), remote)

	for _, tt := range []struct{ number, want uint64 }{{1, 1 + maxHeadersAboveHead}, {height - 2, 3}, {height, 1}} {
		headers, err := fetchHead(local, full.chain.GetCanonicalHash(tt.number))
		if err != nil {
			t.Fatalf("head %d: %v", tt.number, err)
		}
		if uint64(len(headers)) != tt.want {
			t.Errorf("head %d: %d headers, want %d", tt.number, len(headers), tt.want)
		}
		for i, h := range headers {
			if h.Hash() != full.chain.GetCanonicalHash(tt.number+uint64(i)) {
				t.Errorf("head %d: wrong header at %d", tt.number, i)
			}
		}
	}
	if _, err := fetchHead(local, common.Hash{1}); err == nil {
		t.Error("head unknown to the peer: no error")
	}
}

// TestSyncSlowClock checks that headers ahead of the local clock neither count
// against the peer that serves them nor keep the ones below them from being
// used, both for extending the skeleton and for a new sync target.
func TestSyncSlowClock(t *testing.T) {
	// Blocks are 10 seconds apart, and ethash takes them up to 15 seconds ahead:
	// block 6 is the last one that is not from the future.
	gspec := &core.Genesis{Config: params.TestChainConfig, Difficulty: big.NewInt(1), Timestamp: uint64(time.Now().Unix()) - 50}
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, ethash.NewFaker(), 10, nil)
	valid := make([]*types.Header, len(blocks))
	for i, b := range blocks {
		valid[i] = b.Header()
	}
	invalid := slices.Clone(valid)
	invalid[5] = types.CopyHeader(valid[5])
	invalid[5].Difficulty = new(big.Int).Add(valid[5].Difficulty, common.Big1)

	tests := []struct {
		name     string
		local    int // blocks the node has
		served   []*types.Header
		extended bool
		head     uint64 // skeleton head afterwards
		dropped  bool
		target   uint64 // sync target for the head of the served chain, 0 for none
	}{
		{name: "all usable", local: 4, served: valid[:6], extended: true, head: 6, target: 6},
		{name: "some ahead", local: 4, served: valid, extended: true, head: 6, target: 6},
		{name: "all ahead", local: 6, served: valid, head: 6},
		{name: "invalid", local: 4, served: invalid[:6], head: 4, dropped: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			chain, err := core.NewBlockChain(db, gspec, ethash.NewFaker(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer chain.Stop()
			if _, err := chain.InsertChain(blocks[:tt.local]); err != nil {
				t.Fatal(err)
			}
			h, err := newHandler(&handlerConfig{Database: db, Chain: chain, TxPool: newTestTxPool(), Network: 1, Sync: ethconfig.FullSync})
			if err != nil {
				t.Fatal(err)
			}
			h.Start(1000)
			defer h.Stop()
			if err := h.downloader.BeaconSync(valid[tt.local-1], nil); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 100 && h.downloader.SkeletonHead() == nil; i++ {
				time.Sleep(20 * time.Millisecond)
			}

			// The peer answers header requests by number out of the served chain.
			app, net := p2p.MsgPipe()
			defer app.Close()
			defer net.Close()
			peer := eth.NewPeer(eth.ETH69, p2p.NewPeerPipe(enode.ID{1}, "", nil, app), app, nil, nil)
			defer peer.Close()
			go eth.Handle((*ethHandler)(h), peer)
			go func() {
				for {
					msg, err := net.ReadMsg()
					if err != nil {
						return
					}
					var req eth.GetBlockHeadersPacket
					if msg.Code == eth.GetBlockHeadersMsg && msg.Decode(&req) == nil {
						p2p.Send(net, eth.BlockHeadersMsg, []any{req.RequestId, tt.served[min(req.Origin.Number-1, uint64(len(tt.served))):]})
					}
					msg.Discard()
				}
			}()

			cs := &chainSyncer{handler: h}
			if have := cs.extendSkeleton(peer, true); have != tt.extended {
				t.Errorf("extended: %v, want %v", have, tt.extended)
			}
			if have := h.downloader.SkeletonHead().Number.Uint64(); have != tt.head {
				t.Errorf("skeleton head %d, want %d", have, tt.head)
			}
			if have := cs.isPenalized(peer.ID()); have != tt.dropped {
				t.Errorf("peer dropped: %v, want %v", have, tt.dropped)
			}

			// The same chain, with its head as the sync target.
			head := tt.served[len(tt.served)-1]
			td := weigh(chain.GetTd(blocks[tt.local-1].Hash(), uint64(tt.local)), tt.served[tt.local:])
			target, err := cs.checkUnlinkedHead(newFakeSource("src", tt.served...), head, td, false)
			switch {
			case tt.target == 0 && err == nil:
				t.Errorf("target %d, want none", target.Number)
			case tt.target != 0 && err != nil:
				t.Errorf("no target: %v, want %d", err, tt.target)
			case tt.target != 0 && target.Number.Uint64() != tt.target:
				t.Errorf("target %d, want %d", target.Number, tt.target)
			}
		})
	}
}

// clockEngine is a fake engine whose only check is that a header is not ahead of
// the clock.
type clockEngine struct{ longExtraEngine }

func (clockEngine) VerifyHeader(chain consensus.ChainHeaderReader, header *types.Header) error {
	if header.Time > uint64(time.Now().Unix()) {
		return consensus.ErrFutureBlock
	}
	return nil
}

func (e clockEngine) VerifyHeaders(chain consensus.ChainHeaderReader, headers []*types.Header) (chan<- struct{}, <-chan error) {
	results := make(chan error, len(headers))
	for _, h := range headers {
		results <- e.VerifyHeader(chain, h)
	}
	return make(chan struct{}), results
}

// TestSyncSlowClockStrictSeal checks that a header ahead of the local clock does
// not count as built on the ones below it: without it, they have to end in a seal
// in strict form.
func TestSyncSlowClockStrictSeal(t *testing.T) {
	config := *params.TestChainConfig
	config.Clique = &params.CliqueConfig{Period: 1, Epoch: 30000}
	gspec := &core.Genesis{Config: &config, Difficulty: big.NewInt(1), ExtraData: make([]byte, 32+20+65)}
	db := rawdb.NewMemoryDatabase()
	chain, err := core.NewBlockChain(db, gspec, clockEngine{longExtraEngine{ethash.NewFullFaker()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	cs := &chainSyncer{handler: &handler{chain: chain, database: db}}

	// s: seal in strict form, l: not in strict form, S: strict and ahead of the clock.
	for forms, want := range map[string]int{"s": 1, "sls": 3, "slS": 1, "sllS": 1, "slsS": 3, "ssSs": 2, "lS": 0, "S": 0} {
		var headers []*types.Header
		parent := chain.Genesis().Header()
		for _, f := range forms {
			h := &types.Header{ParentHash: parent.Hash(), Number: new(big.Int).Add(parent.Number, common.Big1), Difficulty: big.NewInt(2), Extra: make([]byte, 32+65)}
			if f == 'l' {
				h.Extra[32+32] = 0xf0
			}
			if f == 'S' {
				h.Time = uint64(time.Now().Unix()) + 100
			}
			headers = append(headers, h)
			parent = h
		}
		have, err := cs.usableHeaders(headers)
		if len(have) != want || errors.Is(err, consensus.ErrFutureBlock) != (want == 0) {
			t.Errorf("%s: %d headers and error %v, want %d", forms, len(have), err, want)
		}
		head := headers[len(headers)-1]
		target, err := cs.checkUnlinkedHead(newFakeSource("src", headers...), head, weigh(common.Big1, headers), false)
		if want == 0 && !errors.Is(err, consensus.ErrFutureBlock) {
			t.Errorf("%s: target %v and error %v, want none", forms, target, err)
		}
		if want > 0 && target != headers[want-1] {
			t.Errorf("%s: target %v and error %v, want header %d", forms, target, err, want)
		}
	}
}
