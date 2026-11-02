// Copyright 2021 The go-ethereum Authors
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

package eip1559

import (
	"encoding/binary"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// copyConfig does a _shallow_ copy of a given config. Safe to set new values, but
// do not use e.g. SetInt() on the numbers. For testing only
func copyConfig(original *params.ChainConfig) *params.ChainConfig {
	return &params.ChainConfig{
		ChainID:                 original.ChainID,
		HomesteadBlock:          original.HomesteadBlock,
		DAOForkBlock:            original.DAOForkBlock,
		DAOForkSupport:          original.DAOForkSupport,
		EIP150Block:             original.EIP150Block,
		EIP155Block:             original.EIP155Block,
		EIP158Block:             original.EIP158Block,
		ByzantiumBlock:          original.ByzantiumBlock,
		ConstantinopleBlock:     original.ConstantinopleBlock,
		PetersburgBlock:         original.PetersburgBlock,
		IstanbulBlock:           original.IstanbulBlock,
		MuirGlacierBlock:        original.MuirGlacierBlock,
		BerlinBlock:             original.BerlinBlock,
		LondonBlock:             original.LondonBlock,
		TerminalTotalDifficulty: original.TerminalTotalDifficulty,
		Ethash:                  original.Ethash,
		Clique:                  original.Clique,
	}
}

func config() *params.ChainConfig {
	config := copyConfig(params.TestChainConfig)
	config.LondonBlock = big.NewInt(5)
	return config
}

// configWithElasticity is config with the elasticity pinned, in per-mille.
// copyConfig leaves the EIP-1559 fields zero, so config() alone runs at the
// chain default, which on this chain is an elasticity of 1250 -- a gas target
// of 80% of the gas limit.
func configWithElasticity(elasticity uint64) *params.ChainConfig {
	config := config()
	config.ElasticityMultiplier = elasticity
	return config
}

// TestBlockGasLimits tests the gasLimit checks for blocks both across
// the EIP-1559 boundary and post-1559 blocks
func TestBlockGasLimits(t *testing.T) {
	initial := new(big.Int).SetUint64(params.InitialBaseFee)

	for i, tc := range []struct {
		pGasLimit uint64
		pNum      int64
		gasLimit  uint64
		ok        bool
	}{
		// Transitions from non-london to london. KIP-1559 does not rescale the
		// gas limit by the elasticity at the fork, so the usual per-block bound
		// applies (parent/1024).
		{10000000, 4, 10000000, true},  // No change
		{10000000, 4, 10009764, true},  // Upper limit
		{10000000, 4, 10009765, false}, // Upper +1
		{10000000, 4, 9990236, true},   // Lower limit
		{10000000, 4, 9990235, false},  // Lower limit -1
		// London to London
		{20000000, 5, 20000000, true},
		{20000000, 5, 20019530, true},  // Upper limit
		{20000000, 5, 20019531, false}, // Upper limit +1
		{20000000, 5, 19980470, true},  // Lower limit
		{20000000, 5, 19980469, false}, // Lower limit -1
		{40000000, 5, 40039061, true},  // Upper limit
		{40000000, 5, 40039062, false}, // Upper limit +1
		{40000000, 5, 39960939, true},  // lower limit
		{40000000, 5, 39960938, false}, // Lower limit -1
	} {
		parent := &types.Header{
			GasUsed:  tc.pGasLimit / 2,
			GasLimit: tc.pGasLimit,
			BaseFee:  initial,
			Number:   big.NewInt(tc.pNum),
		}
		header := &types.Header{
			GasUsed:  tc.gasLimit / 2,
			GasLimit: tc.gasLimit,
			BaseFee:  initial,
			Number:   big.NewInt(tc.pNum + 1),
		}
		err := VerifyEIP1559Header(config(), parent, header)
		if tc.ok && err != nil {
			t.Errorf("test %d: Expected valid header: %s", i, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("test %d: Expected invalid header", i)
		}
	}
}

// TestElasticityChangeKeepsGasLimit checks that an elasticity set by governance
// after London does not rescale the gas limit: whatever the elasticity, a block
// keeps the usual per-block bound around its parent's gas limit.
func TestElasticityChangeKeepsGasLimit(t *testing.T) {
	initial := new(big.Int).SetUint64(params.InitialBaseFee)
	parent := &types.Header{GasLimit: 60_000_000, GasUsed: 30_000_000, BaseFee: initial, Number: big.NewInt(10)}
	for _, elasticity := range []uint64{1000, 1250, 2000, 4000} {
		for _, tc := range []struct {
			gasLimit uint64
			ok       bool
		}{
			{60_000_000, true},
			{60_058_592, true},  // Upper limit
			{60_058_593, false}, // Upper limit +1
			{59_941_408, true},  // Lower limit
			{59_941_407, false}, // Lower limit -1
			{60_000_000 * 2, false},
			{60_000_000 / 2, false},
		} {
			header := &types.Header{GasLimit: tc.gasLimit, Number: big.NewInt(11)}
			header.BaseFee = CalcBaseFee(configWithElasticity(elasticity), parent)
			err := VerifyEIP1559Header(configWithElasticity(elasticity), parent, header)
			if tc.ok && err != nil {
				t.Errorf("elasticity %d, gas limit %d: expected valid header: %v", elasticity, tc.gasLimit, err)
			}
			if !tc.ok && err == nil {
				t.Errorf("elasticity %d, gas limit %d: expected invalid header", elasticity, tc.gasLimit)
			}
		}
	}
}

// TestGasTarget checks the per-mille gas target, including the elasticities a
// header's vanity can carry that the contract would never allow.
func TestGasTarget(t *testing.T) {
	tests := []struct {
		gasLimit, elasticity, want uint64
	}{
		{90_000_000, 1000, 90_000_000},         // 1: target = limit
		{90_000_000, 1250, 72_000_000},         // 1.25: 80%
		{90_000_000, 2000, 45_000_000},         // 2: half
		{90_000_000, 3000, 30_000_000},         // 3: a third
		{90_000_000, 0, 72_000_000},            // zero takes the default
		{10, 3000, 3},                          // rounds down
		{1, 1_000_000, 1},                      // never zero
		{math.MaxUint64, 1000, math.MaxUint64}, // no overflow in the product
		{math.MaxUint64, 1, math.MaxUint64},    // saturates
		{math.MaxUint64 / 1000, 1, math.MaxUint64 / 1000 * 1000},
	}
	for i, tc := range tests {
		if have := GasTarget(tc.gasLimit, tc.elasticity); have != tc.want {
			t.Errorf("test %d: GasTarget(%d, %d) = %d, want %d", i, tc.gasLimit, tc.elasticity, have, tc.want)
		}
	}
}

// TestCalcBaseFee assumes all blocks are 1559-blocks
func TestCalcBaseFee(t *testing.T) {
	tests := []struct {
		elasticity      uint64
		parentBaseFee   int64
		parentGasLimit  uint64
		parentGasUsed   uint64
		expectedBaseFee int64
	}{
		// At an elasticity of 1000 (1) the target is the whole gas limit, so a
		// block can never exceed it: the base fee only ever falls, and it cannot
		// fall below the configured floor, so in practice it does not move.
		{1000, params.InitialBaseFee, 20000000, 20000000, params.InitialBaseFee}, // usage == target
		{1000, params.InitialBaseFee, 20000000, 10000000, params.InitialBaseFee}, // below target, held at the floor
		// At an elasticity of 1250 (1.25) the target is 80% of the limit, 16M, so
		// a full block raises the fee: 30 gwei * (20M-16M)/16M / 100.
		{1250, params.InitialBaseFee, 20000000, 16000000, params.InitialBaseFee}, // usage == target
		{1250, params.InitialBaseFee, 20000000, 10000000, params.InitialBaseFee}, // below target, held at the floor
		{1250, params.InitialBaseFee, 20000000, 20000000, 30075000000},           // full block
		// At an elasticity of 2000 (2) the target is half the limit, so a block
		// past it raises the fee: 30 gwei * (11M-10M)/10M / 100.
		{2000, params.InitialBaseFee, 20000000, 10000000, params.InitialBaseFee}, // usage == target
		{2000, params.InitialBaseFee, 20000000, 9000000, params.InitialBaseFee},  // below target, held at the floor
		{2000, params.InitialBaseFee, 20000000, 11000000, 30030000000},           // above target
	}
	for i, test := range tests {
		parent := &types.Header{
			Number:   common.Big32,
			GasLimit: test.parentGasLimit,
			GasUsed:  test.parentGasUsed,
			BaseFee:  big.NewInt(test.parentBaseFee),
		}
		if have, want := CalcBaseFee(configWithElasticity(test.elasticity), parent), big.NewInt(test.expectedBaseFee); have.Cmp(want) != 0 {
			t.Errorf("test %d: have %d  want %d, ", i, have, want)
		}
	}
}

// TestFloorChangeTakesEffectAtOnce checks that the block carrying a new base fee
// floor starts from that floor, whichever way it moved, and that the following
// blocks move from it at 1/denominator again.
func TestFloorChangeTakesEffectAtOnce(t *testing.T) {
	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(params.GWei)) }
	vanity := func(floor *big.Int) []byte {
		extra := make([]byte, 32+65)
		floor.FillBytes(extra[:16])
		return extra
	}
	tests := []struct {
		parentFloor, floor, parentBaseFee *big.Int
		parentGasUsed                     uint64
		want                              *big.Int
	}{
		{gwei(90), gwei(30), gwei(90), 0, gwei(30)},                            // floor lowered: drop to it at once
		{gwei(30), gwei(90), gwei(35), 0, gwei(90)},                            // floor raised
		{gwei(30), gwei(40), gwei(80), 20_000_000, gwei(40)},                   // floor raised below a loaded base fee
		{gwei(30), gwei(30), gwei(90), 0, big.NewInt(89_100_000_000)},          // unchanged floor: -1% (D=100)
		{gwei(30), gwei(30), gwei(90), 20_000_000, big.NewInt(90_900_000_000)}, // unchanged floor: +1%
	}
	for i, tc := range tests {
		cfg := config()
		cfg.Clique = &params.CliqueConfig{Period: 3, Epoch: 30000}
		p := EIP1559Config{ElasticityMultiplier: 2000, BaseFee: tc.floor, BaseFeeChangeDenominator: 100}
		parent := &types.Header{
			Number:   common.Big32,
			GasLimit: 20_000_000,
			GasUsed:  tc.parentGasUsed,
			BaseFee:  tc.parentBaseFee,
			Extra:    vanity(tc.parentFloor),
		}
		if have := CalcBaseFeeWithParams(cfg, p, parent); have.Cmp(tc.want) != 0 {
			t.Errorf("test %d: have %v want %v", i, have, tc.want)
		}
	}
}

// TestCalcBaseFeeReadsParentVanity checks that on clique after London,
// CalcBaseFee prices the child with the parameters in the parent's vanity and
// ignores the ones in the chain config.
func TestCalcBaseFeeReadsParentVanity(t *testing.T) {
	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(params.GWei)) }
	extra := make([]byte, 32+65)
	gwei(30).FillBytes(extra[0:16])
	binary.BigEndian.PutUint64(extra[16:24], 2000)
	binary.BigEndian.PutUint64(extra[24:32], 100)

	cfg := config()
	cfg.Clique = &params.CliqueConfig{Period: 3, Epoch: 30000}
	cfg.BaseFee = gwei(500) // must not be used
	cfg.ElasticityMultiplier = 8000
	cfg.BaseFeeChangeDenominator = 8

	parent := &types.Header{
		Number:   common.Big32,
		GasLimit: 20_000_000,
		GasUsed:  20_000_000, // twice the target at elasticity 2
		BaseFee:  gwei(90),
		Extra:    extra,
	}
	want := big.NewInt(90_900_000_000) // +1% at D=100
	if have := CalcBaseFee(cfg, parent); have.Cmp(want) != 0 {
		t.Errorf("have %v want %v", have, want)
	}
	if have := HeaderParams(cfg, parent); have.BaseFee.Cmp(gwei(30)) != 0 || have.ElasticityMultiplier != 2000 || have.BaseFeeChangeDenominator != 100 {
		t.Errorf("header params: have %+v", have)
	}
}

// TestMinTip checks that on BKC (clique) the configured minimum gas price counts
// the base fee towards it after London, while elsewhere it stays the minimum tip.
func TestMinTip(t *testing.T) {
	gwei := func(n int64) *big.Int { return big.NewInt(n * params.GWei) }
	clique := config()
	clique.Clique = &params.CliqueConfig{Period: 3, Epoch: 30000}
	tests := []struct {
		config            *params.ChainConfig
		minPrice, baseFee *big.Int
		want              *big.Int
	}{
		{clique, gwei(25), gwei(30), gwei(0)},    // floor above the price: no tip needed
		{clique, gwei(25), gwei(25), gwei(0)},    // equal
		{clique, gwei(25), gwei(10), gwei(15)},   // floor below the price: the rest as tip
		{clique, gwei(25), nil, gwei(25)},        // before London: the price itself
		{config(), gwei(25), gwei(30), gwei(25)}, // not clique: upstream, a minimum tip
		{clique, nil, gwei(30), nil},             // unset price stays unset
	}
	for i, tc := range tests {
		have := MinTip(tc.config, tc.minPrice, tc.baseFee)
		if (have == nil) != (tc.want == nil) || (have != nil && have.Cmp(tc.want) != 0) {
			t.Errorf("test %d: have %v want %v", i, have, tc.want)
		}
	}
}

// paramsEngine is a clique engine whose StakeManager schedule holds params for
// the next block; ok false stands for a read that failed.
type paramsEngine struct {
	consensus.Engine
	params *consensus.EIP1559Params
	ok     bool
}

func (e *paramsEngine) NextEIP1559Params(consensus.ChainHeaderReader, *types.Header) (*consensus.EIP1559Params, bool) {
	return e.params, e.ok
}

// TestCalcNextBaseFee checks that the next base fee follows the parameters the
// engine reads for the next block, so a floor raised by governance shows on the
// block before it takes effect, and that it is CalcBaseFee when the engine
// cannot read them.
func TestCalcNextBaseFee(t *testing.T) {
	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(params.GWei)) }
	extra := make([]byte, 32+65)
	gwei(30).FillBytes(extra[0:16])
	binary.BigEndian.PutUint64(extra[16:24], 2000)
	binary.BigEndian.PutUint64(extra[24:32], 100)

	cfg := config()
	cfg.Clique = &params.CliqueConfig{Period: 3, Epoch: 30000}
	parent := &types.Header{Number: common.Big32, GasLimit: 20_000_000, BaseFee: gwei(30), Extra: extra}
	raised := &consensus.EIP1559Params{ElasticityMultiplier: 2000, BaseFee: gwei(50), BaseFeeChangeDenominator: 100}

	if have := CalcNextBaseFee(cfg, &paramsEngine{params: raised, ok: true}, nil, parent); have.Cmp(gwei(50)) != 0 {
		t.Errorf("raised floor: have %v want %v", have, gwei(50))
	}
	if have, want := CalcNextBaseFee(cfg, &paramsEngine{ok: false}, nil, parent), CalcBaseFee(cfg, parent); have.Cmp(want) != 0 {
		t.Errorf("failed read: have %v want CalcBaseFee %v", have, want)
	}
	if have, want := CalcNextBaseFee(cfg, nil, nil, parent), CalcBaseFee(cfg, parent); have.Cmp(want) != 0 {
		t.Errorf("no engine: have %v want CalcBaseFee %v", have, want)
	}
}
