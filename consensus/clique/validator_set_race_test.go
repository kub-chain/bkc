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

package clique

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/clique/contract"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/internal/ethapi/override"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

// The validator-set contract moves from ValidatorContract (V1) to
// ValidatorContractV2 (V2) at ChaophrayaBangkokBlock. Work on a block before
// the switch (a trace that re-executes an old block, a header check during
// sync) runs at the same time as work on the head block. Each of them has to
// read the contract in force at its own block.
var (
	raceValidatorSetV1   = common.HexToAddress("0x00000000000000000000000000000000000000a1")
	raceValidatorSetV2   = common.HexToAddress("0x00000000000000000000000000000000000000a2")
	raceStakeStorage     = common.HexToAddress("0x5500000000000000000000000000000000000055")
	raceSwitchBlock      = big.NewInt(100)
	selGetValidators     = string(crypto.Keccak256([]byte("getValidators(uint256)"))[:4])
	selStakeStorage      = string(crypto.Keccak256([]byte("stakeManagerStorage()"))[:4])
	selSuperNode         = string(crypto.Keccak256([]byte("superNode()"))[:4])
	raceValidatorSetRead = map[string]string{selGetValidators: "getValidators", selStakeStorage: "stakeManagerStorage"}
)

// recordedCall is one eth_call the contract client made: the state it read
// (the parent hash of the block being worked on) and the contract it called.
type recordedCall struct {
	at     common.Hash
	to     common.Address
	method string
}

// recordingEthAPI answers the validator-set reads spanExtra makes from Basel
// on and records where each one went. onCall, if set, runs inside the first
// read made at the given parent hash: it stands in for another block being
// worked on in the gap between two reads.
type recordingEthAPI struct {
	mu        sync.Mutex
	calls     []recordedCall
	hookAt    common.Hash
	onCall    func()
	hookFired bool
}

func (r *recordingEthAPI) Call(_ context.Context, args ethapi.TransactionArgs, blockNrOrHash *rpc.BlockNumberOrHash, _ *override.StateOverride, _ *override.BlockOverrides) (hexutil.Bytes, error) {
	if args.To == nil || args.Data == nil || len(*args.Data) < 4 || blockNrOrHash == nil || blockNrOrHash.BlockHash == nil {
		return nil, errors.New("unexpected call")
	}
	at, sel := *blockNrOrHash.BlockHash, string((*args.Data)[:4])

	r.mu.Lock()
	if method, ok := raceValidatorSetRead[sel]; ok {
		r.calls = append(r.calls, recordedCall{at: at, to: *args.To, method: method})
	}
	var hook func()
	if r.onCall != nil && !r.hookFired && at == r.hookAt {
		r.hookFired, hook = true, r.onCall
	}
	r.mu.Unlock()
	if hook != nil {
		hook()
	}

	switch sel {
	case selGetValidators:
		addrs, _ := abi.NewType("address[]", "", nil)
		uints, _ := abi.NewType("uint256[]", "", nil)
		addr3, _ := abi.NewType("address[3]", "", nil)
		return abi.Arguments{{Type: addrs}, {Type: uints}, {Type: addr3}}.Pack(
			[]common.Address{common.HexToAddress("0x1000000000000000000000000000000000000001")},
			[]*big.Int{big.NewInt(100)},
			[3]common.Address{{0x51}, {0x61}, {0x71}},
		)
	case selStakeStorage:
		return common.LeftPadBytes(raceStakeStorage.Bytes(), 32), nil
	case selSuperNode:
		return common.LeftPadBytes(common.HexToAddress("0x7000000000000000000000000000000000000007").Bytes(), 32), nil
	}
	return nil, errors.New("unexpected method")
}

// callsAt returns the validator-set reads made at the given parent hash.
func (r *recordingEthAPI) callsAt(at common.Hash) []recordedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []recordedCall
	for _, c := range r.calls {
		if c.at == at {
			out = append(out, c)
		}
	}
	return out
}

// newValidatorSetSwitchEngine returns an engine whose validator-set contract
// switches from V1 to V2 at raceSwitchBlock, backed by the real contract
// client, plus a span-boundary header on each side of the switch.
func newValidatorSetSwitchEngine(t *testing.T, api *recordingEthAPI) (engine *Clique, before, after *types.Header) {
	t.Helper()
	config := &params.ChainConfig{
		ChainID:                big.NewInt(25925),
		ChaophrayaBlock:        big.NewInt(0),
		ChaophrayaBangkokBlock: raceSwitchBlock,
		BaselBlock:             &params.BaselConfig{Block: big.NewInt(0), Period: 2, SuperNode: common.HexToAddress("0x7000000000000000000000000000000000000007")},
		Clique: &params.CliqueConfig{
			Period: 3, Epoch: 200, Span: 200,
			ValidatorContract:   raceValidatorSetV1,
			ValidatorContractV2: raceValidatorSetV2,
		},
	}
	client, err := contract.New(config, api)
	if err != nil {
		t.Fatalf("contract client: %v", err)
	}
	engine = New(config, rawdb.NewMemoryDatabase(), nil, client)
	before = &types.Header{Number: big.NewInt(49), ParentHash: common.Hash{0x01}}
	after = &types.Header{Number: big.NewInt(299), ParentHash: common.Hash{0x02}}
	if engine.getValidatorContract(before) != raceValidatorSetV1 || engine.getValidatorContract(after) != raceValidatorSetV2 {
		t.Fatalf("fixture: switch block does not split the two headers")
	}
	return engine, before, after
}

// checkReads fails the test if any validator-set read made for header went to
// a contract other than want.
func checkReads(t *testing.T, api *recordingEthAPI, name string, header *types.Header, want common.Address) {
	t.Helper()
	calls := api.callsAt(header.ParentHash)
	if len(calls) == 0 {
		t.Fatalf("%s block %d: no validator-set reads recorded", name, header.Number)
	}
	wrong := make(map[string]int)
	for _, c := range calls {
		if !bytes.Equal(c.to.Bytes(), want.Bytes()) {
			wrong[c.method+"() went to "+c.to.Hex()]++
		}
	}
	for what, n := range wrong {
		t.Errorf("%s block %d: %d of %d reads: %s, want %s", name, header.Number, n, len(calls), what, want.Hex())
	}
}

// TestValidatorSetReadUsesOwnBlock works on a head block after the switch and,
// between two of its reads, on a block before the switch, as a trace of an old
// block does. Every read for the head block has to go to V2 and every read for
// the old block to V1.
func TestValidatorSetReadUsesOwnBlock(t *testing.T) {
	api := &recordingEthAPI{}
	engine, before, after := newValidatorSetSwitchEngine(t, api)

	api.hookAt = after.ParentHash
	api.onCall = func() {
		if _, err := engine.spanExtra(before); err != nil {
			t.Errorf("old block: %v", err)
		}
	}
	if _, err := engine.spanExtra(after); err != nil {
		t.Fatalf("head block: %v", err)
	}
	if !api.hookFired {
		t.Fatal("old block was never worked on")
	}
	checkReads(t, api, "head", after, raceValidatorSetV2)
	checkReads(t, api, "old", before, raceValidatorSetV1)
}

// TestValidatorSetReadConcurrent works on blocks on both sides of the switch
// from separate goroutines, as block import and trace RPCs do. Run it with
// -race: the validator-set address must not be state the two share.
func TestValidatorSetReadConcurrent(t *testing.T) {
	api := &recordingEthAPI{}
	engine, before, after := newValidatorSetSwitchEngine(t, api)

	const rounds = 200
	var wg sync.WaitGroup
	for _, h := range []*types.Header{before, after} {
		wg.Add(1)
		go func(h *types.Header) {
			defer wg.Done()
			for range rounds {
				if _, err := engine.spanExtra(h); err != nil {
					t.Errorf("block %d: %v", h.Number, err)
					return
				}
			}
		}(h)
	}
	wg.Wait()
	checkReads(t, api, "head", after, raceValidatorSetV2)
	checkReads(t, api, "old", before, raceValidatorSetV1)
}
